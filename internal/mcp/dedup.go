package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// respCache dedupes identical read-side responses within a session. When
// the same (op, argKey) is called twice with a byte-identical result, the
// second call returns a compact "already served at call #N" stub instead
// of re-emitting the payload — a wire-cost win when the model forgets it
// already read a def.
//
// Invalidation: any write op (edit/create/delete/rename/move/apply) clears
// the whole session cache; the next read is a clean miss and re-hydrates.
// Coarse but correct — after mutations, we can't cheaply reason about
// which reads are still valid, and false-clean stubs would be a
// correctness bug.
//
// History: this was originally shipped as #77 (22b70fa) and reverted in
// 43f5c7c because it *coincided* with a real bug (withUsage was silently
// stripping response bodies via StructuredContent). That bug was actually
// unrelated; #96 fixed it separately. Restored + extended per #152 to
// cover impact/overview/expand/methods on top of the original scope.
//
// Scope: read, outline, slice, read-file, file-defs, impact, overview,
// expand, methods, explain. Excluded: search (result varies with pattern
// — repeats are rare and args.Rank shifts output shape), similar (MinHash-
// sorted, ranking may drift), test (build output changes with each run).
type respCache struct {
	mu       sync.Mutex
	sessions map[*sdkmcp.ServerSession]*sessionCache
}

type sessionCache struct {
	seq             int64
	entries         map[string]cacheEntry
	starterInjected bool   // #203/#312: true after this TURN's first orient op has appended the starter bundle; reset per-turn by checkTurnBoundary, not session-lifetime-once
	turnToken       string // #209: last-seen turn-token; a change means a new turn started
	// lastQuestion is the captured .last-question text as of the last
	// checkTurnBoundary call. #328: a real bench trajectory
	// (prometheus-19184, v17 corpus) showed .turn-token bumping again
	// with the IDENTICAL captured question and no new user-role message
	// anywhere in the transcript -- Claude Code's UserPromptSubmit hook
	// re-fired within what is, from the harness's perspective, a single
	// continuous autonomous task. Treating every token change as a
	// genuine new turn made the #203/#312 starter bundle re-fire on the
	// same question, costing several extra KB for zero new information.
	// A turn only counts as "new" for starterInjected purposes if the
	// question text actually changed; the read/write circuit-breaker
	// counters still reset on any token change since a wider budget
	// there is harmless.
	lastQuestion    string
	readShapedCount int // #209: individual read-shaped calls made so far this turn
	// writeShapedCount tracks individual apply-batchable write calls (see
	// writeShapedOps) made so far this turn since the last reset --
	// drives writeBatchNudge's one-time suggestion to batch remaining
	// edits via op:"apply" instead of paying N separate auto-build costs.
	// Real v8 bench finding: defn invoked the Go toolchain (build/test)
	// 82% more often than files-mode across a 15-task corpus (178 vs 98)
	// because every individual write call auto-emits+builds on its own.
	writeShapedCount int
	// compactionEpoch is the last-seen value of .defn/.compaction-epoch,
	// bumped once per PreCompact hook fire (see checkCompactionEpoch).
	// cacheEntry.epoch and bodyServed's values are stamped with whatever
	// this was at creation time, so dedup/subsumption can tell how many
	// compactions have happened since -- a compaction can silently drop
	// content from the caller's actual working context even though this
	// server-side cache entry survives untouched.
	compactionEpoch int64
	bodyServed      map[string]int64 // #176/#227: name -> compaction epoch when its full body (read full:true) was served this session
	// pendingReadNames accumulates the resolved name of every nameable
	// read-shaped call (see nameableReadOps) since the last reset, so a
	// circuit-breaker block can auto-batch them via expand instead of
	// just refusing. Reset alongside readShapedCount.
	pendingReadNames []string
	// pendingBodyNames holds the subset of pendingReadNames that were
	// fetched via op:"read" (the one nameable op whose whole point is the
	// source body) this turn, so an auto-batch redirect through expand can
	// request "body" only for those specific names, not every name folded
	// into the batch. Originally a single bool (any read this turn => body
	// for ALL batched names); #279 found that silently dumped full source
	// for defs the model only ever outlined/searched (etcd-21620: 19KB of
	// unrequested bodies across 2 auto-batch calls). See #250 for the
	// original body-inclusion motivation.
	pendingBodyNames []string
	// lastTestRun caches op:"test"'s own response text, keyed by
	// testDedupKey (target-scoped, not response-content-scoped -- unlike
	// entries/cacheEntry, which dedup by comparing response BYTES after
	// the handler already ran). test's expensive part is the real `go
	// test` subprocess itself (seconds to low minutes on a real repo),
	// so dedup has to short-circuit BEFORE dispatching to the handler,
	// not after -- swapping in a cached response post-hoc (like every
	// other dedup'd op) would still pay the full subprocess cost.
	// Cleared wholesale by ANY write (see invalidate/invalidateNames):
	// unlike a read, which depends only on one def's own current body,
	// a test's pass/fail depends on an unbounded surface of code it
	// exercises, so scoping invalidation to "just the touched names"
	// the way invalidateNames does for reads isn't safe here -- any
	// determinable-or-not write invalidates every pending test result.
	lastTestRun map[string]string
	// readDowngraded records name -> compaction epoch when a bare
	// read(name) (no full:true) was auto-downgraded to the outline
	// projection (#184's auto-outline-on-large-body) this session. A
	// later bare read of the SAME name is a strong signal the caller
	// actually wants the body -- unlike the first read, which is far
	// more often exploratory (see readAutoOutlineThreshold's #174
	// receipt), a repeat ask for a def already shown to be large/complex
	// is not idle curiosity. See readDowngradedEpochsAgo/markReadDowngraded
	// and their use in handleGetDefinition. (#313: mode:"summary" is a
	// separate, explicit opt-in path -- no longer folded into this
	// silent-downgrade tracking.)
	readDowngraded map[string]int64
}

type cacheEntry struct {
	hash     string
	servedAt int64
	size     int
	epoch    int64 // compaction epoch active when this entry was created; see sessionCache.compactionEpoch
}

// dedupMinBytes is the smallest response size we bother deduping. #209:
// lowered from 512 -- the original floor let small repeated responses
// (e.g. the same auto-downgrade "outline shown" note served twice
// verbatim) slip past dedup entirely, so a model blindly retrying a
// call that told it nothing new got zero signal to stop. 200 stays
// safely under any real outline/read/impact payload while still well
// above the stub message's own size, so dedup is still always a wire-
// cost win, just with a much lower bar for when it kicks in.
const dedupMinBytes = 200

func newRespCache() *respCache {
	return &respCache{sessions: map[*sdkmcp.ServerSession]*sessionCache{}}
}

// dedupOpKey returns (op, argKey, true) if args.Op is a read-side op we
// should dedup. argKey is a compact canonical key that co-identifies the
// request within its op namespace. Returns ok=false for ops we don't cache.
func dedupOpKey(args codeParam) (string, string, bool) {
	switch args.Op {
	case "read":
		// #274-mining finding: Query activates #153's query-adaptive
		// narrowing (return only body statements matching a token) --
		// a full-body read followed by a query-scoped read of the same
		// def used to collide on one key, serving the stale full-body
		// stub for what should have been genuinely different, smaller
		// output. Confirmed live in a real trajectory (prometheus-18712).
		key := args.Name
		if args.Full {
			key += "|full"
		}
		if args.Query != "" {
			key += "|query:" + args.Query
		}
		if args.LineRange != "" {
			key += "|range:" + args.LineRange
		}
		return "read", key, true
	case "outline":
		return "outline", args.Name, true
	case "slice":
		if args.Index != 0 {
			return "slice", fmt.Sprintf("%s|%s|%d", args.Name, args.Slice, args.Index), true
		}
		return "slice", args.Name + "|" + args.Slice, true
	case "read-file":
		return "read-file", args.File, true
	case "file-defs":
		return "file-defs", args.File, true
	// 2026-08-04: search/find were exempt from dedup despite showing real
	// repeat patterns in a corpus read-locality analysis (e.g. the same
	// search pattern re-run, or find re-run on the same file, within one
	// session). Both are deterministic given the DB's current content, so
	// the same correctness argument as the other read-family ops applies.
	case "search":
		return "search", fmt.Sprintf("%s|%d|%v", args.Pattern, args.Limit, args.Rank), true
	case "find":
		return "find", fmt.Sprintf("%s|%d", args.File, args.Line), true
	// #152 extensions: structural / summary ops the model re-asks when
	// verifying a plan across turns. Same session-scoped dedup shape.
	case "impact":
		return "impact", args.Name, true
	case "overview":
		if args.File != "" {
			return "overview", "file:" + args.File, true
		}
		return "overview", "project", true
	case "expand":
		// Include array is order-sensitive; encoded verbatim.
		key := args.Name
		if len(args.Include) > 0 {
			key += "|" + fmt.Sprintf("%v", args.Include)
		}
		return "expand", key, true
	case "methods":
		return "methods", args.Name, true
	case "explain":
		// #186: explain(name:) and explain(question:) route to entirely
		// different handlers (legacy static-context vs the Sonnet Q&A
		// co-processor) and explain(question:) also accepts a multi-def
		// Names scope distinct from Name. Keying on Name alone (as if
		// every explain call were the legacy path) meant two different
		// questions about the same def, or the same question against two
		// different Names scopes, collided on one dedup key -- silently
		// defeating dedup for the question-driven path rather than ever
		// serving a wrong answer (dedup() still hashes the real response
		// before comparing), but interleaved explain-with-question calls
		// on the same def essentially never dedup. Match "context"'s
		// convention below: fold in every dimension the response actually
		// depends on.
		key := args.Name
		if len(args.Names) > 0 {
			key += "|" + fmt.Sprintf("%v", args.Names)
		}
		if args.Question != "" {
			key += "|" + args.Question
		}
		return "explain", key, true
	// 2026-08-05: context was defn's most expensive uncovered op --
	// potentially a top-N-defs outline + refs graph + Sonnet synthesis
	// bundle -- yet had zero dedup coverage. Confirmed against a real
	// transcript before adding this: 18 context calls in one session,
	// only 15 distinct questions, one exact question asked 4 times.
	// Keyed on the raw question text, same convention as search's
	// pattern -- exact match only, no normalization (no evidence yet of
	// near-duplicate-but-not-identical questions being common enough to
	// justify that extra complexity).
	case "context":
		return "context", args.Question, true
	}
	return "", "", false
}

// isWriteOp reports whether args.Op mutates the DB and should therefore
// invalidate the session's response cache on success.
func isWriteOp(op string) bool {
	switch op {
	case "edit", "insert", "create", "delete", "rename", "move", "apply",
		"insert-precondition", "replace-slice", "replace-hunk",
		"wrap-in-defer", "rename-param", "add-import", "insert-header", "patch",
		"sync", "resolve", "merge", "checkout", "commit", "merge-abort",
		"retarget-field-value":
		return true
	}
	return false
}

func (c *respCache) getSession(sess *sdkmcp.ServerSession) *sessionCache {
	sc := c.sessions[sess]
	if sc == nil {
		sc = &sessionCache{entries: map[string]cacheEntry{}}
		c.sessions[sess] = sc
	}
	return sc
}

// invalidate clears bodyServed/readDowngraded/lastTestRun -- state that
// short-circuits BEFORE a handler runs, so a stale entry there could
// serve a wrong answer without ever re-verifying it. #313: entries
// (the general op+argKey -> hash dedup) is deliberately NOT cleared
// here anymore -- dedup() only ever serves a cached stub after
// hash-comparing the freshly recomputed response against the old one,
// so it's already safe regardless of what happened in between; wiping
// it pre-emptively on every write was throwing away a real, safe
// dedup opportunity for the common case where a write doesn't actually
// change a given read's output (confirmed via a real prometheus-19017
// trajectory: the same overview(file:) call re-ran 3 times with
// unrelated creates in between, identical 847-byte output every time,
// none of it deduped).
func (c *respCache) invalidate(sess *sdkmcp.ServerSession) {
	if sess == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if sc, ok := c.sessions[sess]; ok {
		sc.bodyServed = nil
		sc.readDowngraded = nil
		sc.lastTestRun = nil
	}
}

func (c *respCache) dedup(sess *sdkmcp.ServerSession, op, argKey string, r *sdkmcp.CallToolResult) *sdkmcp.CallToolResult {
	if sess == nil || r == nil || r.IsError || len(r.Content) == 0 || stripped("dedup") {
		return r
	}
	tc, ok := r.Content[0].(*sdkmcp.TextContent)
	if !ok {
		return r
	}
	if len(tc.Text) < dedupMinBytes {
		return r
	}
	sum := sha256.Sum256([]byte(tc.Text))
	hash := hex.EncodeToString(sum[:8])

	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.getSession(sess)
	sc.seq++
	key := op + "|" + argKey
	if prev, hit := sc.entries[key]; hit && prev.hash == hash {
		// #227: a compaction can silently drop this content from the
		// caller's actual working context even though the entry survives
		// here (it lives in this server process, not the model's
		// context). Past staleEpochThreshold compactions since the entry
		// was created, don't bet on "they still have it" -- let the
		// already-computed real content (r) through instead of the stub.
		if sc.compactionEpoch-prev.epoch <= staleEpochThreshold {
			stub := fmt.Sprintf(
				"[cached: identical %s response already served in this session at call #%d (hash=%s, %d bytes saved). Nothing has changed since — no need to re-request. If you need a fresh read after external changes, call `code(op:\"sync\")` first. If the earlier response was an outline/size-only note, pass full:true to get the full body instead of repeating this call.]",
				op, prev.servedAt, hash, prev.size,
			)
			return textResult(stub)
		}
	}
	sc.entries[key] = cacheEntry{hash: hash, servedAt: sc.seq, size: len(tc.Text), epoch: sc.compactionEpoch}
	return r
}

// hasBodyServed is #176's cross-def context reuse: reports whether
// name's full body has already been served via read(full:true) in
// this session. Used to suppress a now-redundant outline() call --
// outline's signature+doc+callers/callees is a strict subset of what
// a full body read already includes, so re-deriving and
// re-transmitting it would be pure waste. Only read(full:true) marks
// this (see markBodyServed) -- a plain read() can be silently
// downgraded to summary or auto-outline (#174/#184), so it is not a
// reliable signal that the caller actually has the full body.
func (c *respCache) hasBodyServed(sess *sdkmcp.ServerSession, name string) bool {
	_, ok := c.bodyServedEpochsAgo(sess, name)
	return ok
}

// bodyServedEpochsAgo reports how many compactions have happened since
// name's full body was served via read(full:true) this session, and
// whether it was served at all (ok=false means never -- a normal miss
// for subsumption purposes). Callers use epochsAgo to decide whether
// suppressing a later outline/read/slice with a bare stub is still
// trustworthy (see staleEpochThreshold) or whether the claim has
// survived too many compactions to bet on.
func (c *respCache) bodyServedEpochsAgo(sess *sdkmcp.ServerSession, name string) (epochsAgo int64, ok bool) {
	if sess == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.sessions[sess]
	if sc == nil || sc.bodyServed == nil {
		return 0, false
	}
	epoch, hit := sc.bodyServed[name]
	if !hit {
		return 0, false
	}
	return sc.compactionEpoch - epoch, true
}

// markBodyServed records that name's full body was served this
// session. Cleared by invalidate() alongside dedup entries -- any
// write op means the def's shape could have changed.
func (c *respCache) markBodyServed(sess *sdkmcp.ServerSession, name string) {
	if sess == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.getSession(sess)
	if sc.bodyServed == nil {
		sc.bodyServed = map[string]int64{}
	}
	sc.bodyServed[name] = sc.compactionEpoch
}

// invalidateNames clears the bodyServed/readDowngraded entries anchored
// on the given names, plus lastTestRun (see invalidate's doc comment
// for why those three specifically -- they short-circuit BEFORE a
// handler runs, so staleness there is a real correctness risk). #313:
// this used to also delete every sc.entries key touched by the write
// (scoped here, full wipe in invalidate), including force-clearing
// search/context/overview|project unconditionally -- removed for the
// same reason as invalidate: dedup()'s own post-hoc hash comparison
// against the freshly recomputed response already makes that
// pre-emptive deletion redundant, and it was throwing away real dedup
// opportunities whenever a write didn't actually change a given read's
// output. files is no longer used (it only fed the removed file-keyed
// entries clearing) but the parameter stays -- the caller's
// writeTargets(args) already computes both, and callers passing the
// exact same two-tuple through with no adaptation matters more here
// than trimming an unused param.
func (c *respCache) invalidateNames(sess *sdkmcp.ServerSession, names, _ []string) {
	if sess == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc, ok := c.sessions[sess]
	if !ok {
		return
	}
	for _, name := range names {
		delete(sc.bodyServed, name)
		delete(sc.readDowngraded, name)
	}
	sc.lastTestRun = nil
}

// writeTargets returns the def names and files a write op is known to
// touch, so invalidate can be scoped to just those dedup/bodyServed
// entries instead of wiping the whole session cache on every mutation.
// ok=false means the op's blast radius can't be determined from args
// alone (sync/resolve/merge/checkout/commit/merge-abort -- rarer,
// structurally significant ops where a full invalidate is the safer
// default) or an apply batch contains an op this function doesn't
// recognize -- callers should fall back to a full invalidate in that case.
//
// Measured motivation (2026-08-04): a read-locality analysis of 257 real
// sessions on this repo found edits interleaved constantly with reads of
// OTHER, unrelated defs -- a blanket per-write invalidate was erasing the
// dedup benefit for all of them on every single mutation, not just the
// touched one.
func writeTargets(args codeParam) (names, files []string, ok bool) {
	switch args.Op {
	case "edit", "insert", "insert-precondition", "replace-slice",
		"replace-hunk", "wrap-in-defer", "rename-param", "patch":
		if args.Name == "" {
			return nil, nil, false
		}
		return []string{args.Name}, nil, true
	case "retarget-field-value":
		// args.Name here is the STRUCT TYPE name (typeName in
		// handleRetargetFieldValue), not the name of any def actually
		// mutated -- the real targets are every def, of ANY name, whose
		// body holds a matching composite literal, which isn't knowable
		// from args alone (only after tx.GetModuleDefinitions runs inside
		// the handler). Scoping to args.Name would invalidate a def
		// merely SHARING that name with the type (rare) while leaving the
		// actually-rewritten defs' stale bodyServed/dedup entries in
		// place -- same class of gap "rename" below guards against, for
		// the same reason. Report undeterminable so the caller falls back
		// to a full invalidate.
		return nil, nil, false
	case "delete":
		// #284: file:-only delete (no name) is the bulk "delete every def
		// in this file" path -- unlike the other name-scoped write ops
		// above, its blast radius is knowable from File alone even
		// without Name.
		if args.Name != "" {
			return []string{args.Name}, nil, true
		}
		if args.File == "" {
			return nil, nil, false
		}
		return nil, []string{args.File}, true
	case "rename":
		// Unlike the other name-scoped ops above, a rename's real blast
		// radius isn't just OldName/NewName -- handleRename also rewrites
		// every caller's body (astRename + UpsertDefinition) and, for a
		// type rename, every sibling method's receiver clause. None of
		// those names are knowable from args alone (they only exist after
		// tx.GetCallers/GetModuleDefinitions runs inside the handler), so
		// a scoped invalidate here would leave a caller's stale bodyServed
		// entry in place even though its source text just changed --
		// confirmed reachable: the bodyServed short-circuit in dedup.go is
		// not hash-gated, so a later read of that caller could report
		// "nothing has changed since" when it, in fact, has. Report the
		// blast radius as undeterminable so the caller falls back to a
		// full invalidate, same as sync/resolve/merge do.
		return nil, nil, false
	case "move":
		if args.Name == "" {
			return nil, nil, false
		}
		return []string{args.Name}, nil, true
	case "create", "add-import", "insert-header":
		if args.File == "" {
			return nil, nil, false
		}
		return nil, []string{args.File}, true
	case "apply":
		var allNames, allFiles []string
		for _, op := range args.Operations {
			switch op.Op {
			case "edit", "insert", "insert-precondition", "replace-slice",
				"replace-hunk", "wrap-in-defer", "rename-param", "delete",
				"patch":
				if op.Name == "" {
					return nil, nil, false
				}
				allNames = append(allNames, op.Name)
			case "retarget-field-value":
				// Same reasoning as the top-level "retarget-field-value"
				// case above -- op.Name is the struct type, not any def
				// actually touched.
				return nil, nil, false
			case "rename":
				// Same reasoning as the top-level "rename" case above --
				// a rename's real blast radius (rewritten callers, and for
				// type renames sibling method receivers) isn't knowable
				// from op.Name/op.NewName alone. Undetermined blast radius
				// for one op in the batch means the whole batch falls back
				// to a full invalidate.
				return nil, nil, false
			case "move":
				if op.Name == "" {
					return nil, nil, false
				}
				allNames = append(allNames, op.Name)
			case "create", "add-import", "insert-header":
				if op.File == "" {
					return nil, nil, false
				}
				allFiles = append(allFiles, op.File)
			default:
				return nil, nil, false
			}
		}
		return allNames, allFiles, true
	}
	return nil, nil, false
}

// staleEpochThreshold is how many compactions a cached "you already have
// this" claim survives before dedup/subsumption stop trusting it and
// either let real content through (dedup) or redirect to a richer,
// guaranteed-correct bundle instead of a stub (subsumption).
//
// 2026-08-05: raised from 1 to 4 after a real-data sweep
// (bench/cache-sim/sweep_stale_threshold.py) against 347 real repeat
// occurrences from a production transcript. Both known real failures
// (2026-08-04: a user-visible wrong answer, and a 3-extra-call
// workaround scramble) occurred at epoch_distance 5 and 54 -- 4 is the
// highest value that still avoids both, and it cuts repeat-related
// token cost ~44% versus the prior threshold=1 (193,214 -> 108,930
// tokens on the swept transcript). This is an evidence-bounded choice,
// not a proof of safety: "no confirmed failure at distance <=4" is an
// absence-of-evidence argument from a small sample (n=2 known
// failures), not confirmation that distance 2-4 is actually safe --
// risk plausibly increases smoothly with distance rather than stepping
// cleanly at some threshold. 4 is simply the tightest bound the direct
// evidence supports; revisit if a larger sample of real repeat-hits
// surfaces a failure below distance 5.
const staleEpochThreshold = 4

// testRunCached looks up a previously-recorded op:"test" response for
// key (see testDedupKey) in this session. ok=false means no cached
// run, or one that's since been invalidated by a write -- either way,
// the caller must run the real test.
func (c *respCache) testRunCached(sess *sdkmcp.ServerSession, key string) (string, bool) {
	if sess == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc, ok := c.sessions[sess]
	if !ok || sc.lastTestRun == nil {
		return "", false
	}
	resp, hit := sc.lastTestRun[key]
	return resp, hit
}

// recordTestRun stores response as the cached result for key (see
// testDedupKey) so an identical, immediately-repeated op:"test" call
// can skip the real subprocess. Only called after a genuinely
// successful run -- see the call site in handleCode.
func (c *respCache) recordTestRun(sess *sdkmcp.ServerSession, key, response string) {
	if sess == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.getSession(sess)
	if sc.lastTestRun == nil {
		sc.lastTestRun = map[string]string{}
	}
	sc.lastTestRun[key] = response
}

// testDedupKey builds the cache key for op:"test"'s pre-dispatch
// short-circuit. Two disjoint namespaces mirror handleCode's own
// test/name branch: a named-test reproduction (args.Test set) keys on
// the literal test name; a def-coverage run keys on the resolved
// target's own disambiguators. Real trajectory motivation
// (prometheus-12024, Opus): test(file:"scrape/scrape.go") immediately
// followed by test(name:"scrape") with no edit in between -- two
// calls, same effective target, no code change between them, yet the
// real `go test` subprocess ran twice (each 20-30s of real wall time).
func testDedupKey(args codeParam) string {
	if strings.TrimSpace(args.Test) != "" {
		return fmt.Sprintf("test:%s|%s|%s", args.Test, args.Module, args.File)
	}
	return fmt.Sprintf("name:%s|%s|%s|%s", args.Name, args.Receiver, args.Module, args.File)
}

// markReadDowngraded records that a bare read(name) was downgraded to
// a compact form (summary or auto-outline) this session. Mirrors
// markBodyServed's shape exactly -- see readDowngraded's doc comment
// on sessionCache for the rationale.
func (c *respCache) markReadDowngraded(sess *sdkmcp.ServerSession, name string) {
	if sess == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.getSession(sess)
	if sc.readDowngraded == nil {
		sc.readDowngraded = map[string]int64{}
	}
	sc.readDowngraded[name] = sc.compactionEpoch
}

// readDowngradedEpochsAgo reports how many compactions have happened
// since name's bare read was last downgraded this session, and
// whether it was ever downgraded at all. Mirrors bodyServedEpochsAgo's
// shape exactly.
func (c *respCache) readDowngradedEpochsAgo(sess *sdkmcp.ServerSession, name string) (epochsAgo int64, ok bool) {
	if sess == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sc := c.sessions[sess]
	if sc == nil || sc.readDowngraded == nil {
		return 0, false
	}
	epoch, hit := sc.readDowngraded[name]
	if !hit {
		return 0, false
	}
	return sc.compactionEpoch - epoch, true
}

// invalidateAll is invalidate across every live session. Used by
// background paths (the file watcher's incremental heal) that change
// the DB without a request -- and so without a session -- in hand.
// Without it, a def the watcher just re-ingested could still be
// short-circuited by a session's pre-heal bodyServed/readDowngraded
// entry, and the next query's own ensureFresh probe would find the
// tree already clean and never clear it.
func (c *respCache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sc := range c.sessions {
		sc.bodyServed = nil
		sc.readDowngraded = nil
		sc.lastTestRun = nil
	}
}
