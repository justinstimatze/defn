package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/justinstimatze/defn/internal/emit"
	"github.com/justinstimatze/defn/internal/goload"
	"github.com/justinstimatze/defn/internal/ingest"
	"github.com/justinstimatze/defn/internal/lint"
	mcpserver "github.com/justinstimatze/defn/internal/mcp"
	"github.com/justinstimatze/defn/internal/rank"
	"github.com/justinstimatze/defn/internal/resolve"
	"github.com/justinstimatze/defn/internal/store"
)

func init() {
	// Load config from defn.toml if present (simple key=value, no TOML parser needed).
	// Config file sets defaults; env vars take precedence.
	for _, name := range []string{"defn.toml", ".defn.toml"} {
		data, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
				continue
			}
			if idx := strings.Index(line, "="); idx > 0 {
				key := strings.TrimSpace(line[:idx])
				val := strings.TrimSpace(line[idx+1:])
				// Strip inline comments (# after value).
				if ci := strings.Index(val, " #"); ci >= 0 {
					val = strings.TrimSpace(val[:ci])
				}
				val = strings.Trim(val, "\"'")
				envKey := "DEFN_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
				if os.Getenv(envKey) == "" {
					os.Setenv(envKey, val)
				}
			}
		}
		break
	}
}

func getDBPath() string {
	if p := os.Getenv("DEFN_DB"); p != "" {
		logBackend("using DEFN_DB=" + p)
		return p
	}
	logBackend("using embedded .defn/")
	return ".defn"
}

// logBackend prints a one-line backend selection notice to stderr.
// Silenced by DEFN_QUIET=1.
func logBackend(msg string) {
	if os.Getenv("DEFN_QUIET") != "" {
		return
	}
	fmt.Fprintln(os.Stderr, "defn: "+msg)
}

// cmdInit sets up defn for a project (new OR existing). Writes
// CLAUDE.md, .mcp.json, .gitignore, .codex config, then ingests
// source. Idempotent — safe to run any time. `defn ingest` is an
// alias for this today: both do the same thing, both are safe on a
// bare project or a re-run. Advanced users who only want to refresh
// the DB (skip config writes) can run `defn ingest --reindex`
// instead of this command.
//
// noSummaries (--no-summaries) persists DEFN_LLM_OPS=0 into .mcp.json
// (#201) so every future session's spawned `defn serve` opts out of
// all LLM-backed ops (async summary backfill, op:explain question,
// op:context synthesis, overview/file/project narratives) without
// needing the env var set by hand each session.
func cmdInit(modulePath string, noSummaries bool) {
	// Operate from the target project dir so .defn/, .mcp.json, etc. all
	// resolve against modulePath rather than the caller's cwd -- except
	// the DB path itself when modulePath is a subtree of a larger
	// module scoped out on purpose (#14): resolveIngestDBPath anchors an
	// unset DEFN_DB's default to the invocation directory in that case,
	// not modulePath, so the DB doesn't silently relocate into the
	// scoped subtree.
	origCwd, _ := os.Getwd()
	absModulePath, err := filepath.Abs(modulePath)
	if err != nil {
		fatal(err)
	}
	dbPath := resolveIngestDBPath(origCwd, absModulePath)
	if err := os.Chdir(absModulePath); err != nil {
		fatal(err)
	}
	modulePath = absModulePath

	checkEmbeddedAvailable(dbPath)
	db, err := store.OpenBackend(dbPath)
	if err != nil {
		if isCorruptDBError(err) && !strings.Contains(dbPath, "@") {
			fatal(fmt.Errorf("%w\n\n.defn/ appears to be corrupted. run 'defn repair %s' to rebuild from source",
				err, modulePath))
		}
		fatal(err)
	}
	defer db.Close()

	fmt.Fprintf(os.Stderr, "ingesting %s...\n", modulePath)
	pkgs, err := goload.LoadAll(modulePath)
	if err != nil {
		fatal(err)
	}
	if err := ingest.IngestPackages(db, pkgs, modulePath); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "resolving references...\n")
	if err := resolve.ResolvePackages(db, pkgs, modulePath); err != nil {
		fatal(err)
	}

	hash, err := db.ComputeRootHash()
	if err != nil {
		fatal(err)
	}

	compactEmbedded(db, dbPath)

	mods, _ := db.ListModules()
	defs, _ := db.FindDefinitions("%")

	fmt.Fprintf(os.Stderr, "done. %d modules, %d definitions, root hash: %s\n",
		len(mods), len(defs), hash[:16])

	absDB, _ := filepath.Abs(dbPath)
	writeProjectConfig(absModulePath, defnBinaryPath(), absDB, noSummaries)

	fmt.Fprintln(os.Stderr, "start a new AI coding session in this directory to use defn.")
}

// defnClaudeMDSection returns the sentinel-bracketed defn block
// written into a project's CLAUDE.md by init/ingest. Sentinel markers
// let re-invocation replace this block in place. Content is
// deliberately assertive: chi-explore gap-decomp (#170) showed that
// each byte of accumulated tool_output costs ~30-50 tokens of
// downstream cache_read, so making outline the default reflex — not
// read — is the single biggest cost lever.
func defnClaudeMDSection() string {
	return `<!-- defn:begin -->
## Go code: use defn, not Read/Bash/Grep/Edit

This project is indexed in defn (` + "`.defn/`" + `). For any ` + "`.go`" + ` file, use the ` + "`code`" + ` MCP tool — **not** Read, Bash, Grep, or Edit. Those built-ins are reserved for non-Go files (yaml, json, md, sh, ` + "`go.mod`" + `, Dockerfile).

**This can be enforced at the harness level, not just requested — but isn't wired up automatically by init/ingest.** Copy ` + "`hooks/defn-go-guard.sh`" + ` from the defn repo into ` + "`hooks/`" + ` here and register it under ` + "`.claude/settings.json`" + `'s ` + "`PreToolUse`" + ` hooks (matcher ` + "`Read|Write|Edit|MultiEdit|Bash`" + `) to make it actually block ` + "`Read`" + `/` + "`Write`" + `/` + "`Edit`" + `/` + "`MultiEdit`" + ` on ` + "`.go`" + ` paths and Bash dumps (` + "`cat`" + `/` + "`head`" + `/` + "`tail`" + `/etc.) of ` + "`.go`" + ` files. Until installed, treat this section as a convention the model must self-enforce, not a guaranteed backstop. Once installed, escape hatch (rare, e.g. a known defn write-path bug): ` + "`touch ~/.claude-allow-go-edit`" + ` before the one blocked call you need — self-consuming, no manual removal needed.

**Do not ` + "`ls`" + ` and ` + "`Read`" + ` files by hand.** Start any Go task with ` + "`code(op:\"overview\")`" + ` to see the project shape, then drill in with ` + "`search`" + ` / ` + "`outline`" + ` / ` + "`impact`" + `.

**Reach for ` + "`outline`" + ` before ` + "`read`" + `.** ` + "`outline`" + ` returns the signature, doc, refs, and control-flow of a def — 5-10× smaller than the full body. It's enough to answer almost every "what does X do / how does Y work / where does Z fit" question. Only escalate to ` + "`read`" + ` (full body) when you're about to edit the def, or when outline was genuinely insufficient. A follow-up ` + "`read`" + ` costs nothing you haven't already committed to.

### By intent

- **Discover ("how does X work in this codebase")**: ` + "`code(op:\"context\", question:\"...\")`" + ` — server-side bundle: top-N relevant defs outlined + refs graph + Sonnet synthesis, all in ONE round-trip. Prefer this over 10-40 sequential search/read/impact calls when starting exploration. This is the single biggest lever for turn-1 discovery cost.
- **Explore individual defs**: ` + "`code(op:\"overview\")`" + `, ` + "`code(op:\"outline\", name:\"F\")`" + `, ` + "`code(op:\"search\", pattern:\"...\")`" + `, ` + "`code(op:\"impact\", name:\"F\")`" + `. Use when you know which def matters. For open-ended "how does X work" reach for context first.
- **Ask a specific question about a known def**: ` + "`code(op:\"explain\", name:\"F\", question:\"how does F handle X\")`" + ` — defn hands the source to a Sonnet co-processor and returns a synthesized paragraph answer with provenance. Accepts ` + "`names:[\"A\",\"B\"]`" + ` for multi-def scope. Requires ` + "`ANTHROPIC_API_KEY`" + ` on the serve.
- **Saturate context in one call**: ` + "`code(op:\"expand\", name:\"F\", include:[\"outline\",\"callers\"])`" + ` — one round-trip instead of read → impact → read. Prefer ` + "`expand`" + ` over multiple sequential ` + "`code`" + ` calls whenever you'd otherwise chain them. **Have several targets in mind at once? Use ` + "`names:[\"A\",\"B\",\"C\"]`" + ` instead of one ` + "`expand`" + ` per name** — round-trip *count* within a turn is the dominant session cost driver, not per-call size. Unresolvable names are skipped with a note rather than failing the whole call.
- **Read the full body**: ` + "`code(op:\"read\", name:\"F\")`" + ` — returns the body **plus** a compact "Related" footer (summary + top-3 callers + top-3 callees + semantic neighbors). One call gives you what would otherwise take 3-4 sequential ` + "`impact`" + `/` + "`outline`" + ` calls. Add ` + "`full:true`" + ` to force the body when defn returns an upstream provenance tag.
- **Read a whole file** (the ` + "`code`" + ` equivalent of a native ` + "`Read`" + ` call): ` + "`code(op:\"read-file\", file:\"pkg/x.go\")`" + ` — every def in the file, bodies included, in ONE call. If you're about to read 2+ defs from the same file one at a time, use this instead — it's the single cheapest way to cover a file's worth of context, and mixing it with repeated ` + "`read`" + `/` + "`outline`" + `/` + "`expand`" + ` calls on defs already in hand just re-serves the same content. Real measured data (2026-09-09): a session that settled on ` + "`read-file`" + ` as its one read path matched native ` + "`Read`" + `'s call count exactly; sessions that mixed it with several other read ops used 1.6-2.5x more calls for the identical task.
- **Edit a def**: ` + "`code(op:\"edit\", name:\"F\", new_body:\"...\")`" + `, ` + "`code(op:\"rename\", old_name:\"F\", new_name:\"G\")`" + ` — updates every reference across the repo atomically. ` + "`Edit`" + ` on a ` + "`.go`" + ` file leaves defn's graph stale.
- **New def**: ` + "`code(op:\"create\", name:\"F\", file:\"pkg/x.go\", body:\"...\")`" + `.
- **New file with multiple functions**: pass a ` + "`body`" + ` containing all the declarations and set ` + "`file:`" + ` — defn splits them into separate defs sharing that file, in one call. ` + "`code(op:\"create\", file:\"pkg/x.go\", body:\"func A() {...}\\nfunc B() {...}\")`" + ` — the whole-file equivalent of files-mode ` + "`Write`" + `. Don't call ` + "`create`" + ` once per function.
- **Several new, mutually-dependent defs going into an EXISTING file** (e.g. three ` + "`Equal`" + ` methods on three different types, where the package only compiles once all three exist): don't call ` + "`create`" + ` once per def — each standalone call builds immediately, so every def before the last one fails its own build and rolls back (the response says so), costing a wasted round-trip per def instead of catching the real error, if any, once. Batch them as separate single-decl ` + "`create`" + ` operations inside one ` + "`code(op:\"apply\", operations:[{op:\"create\",...},{op:\"create\",...}])`" + ` call instead — one transaction, one build, at the end, after all of them exist.
- **Batch changes**: ` + "`code(op:\"apply\", operations:[...])`" + ` — atomic, one emit+build for the whole batch.
- **Test**: ` + "`code(op:\"test\", name:\"F\")`" + ` — runs only tests covering that def, not the whole suite.

### Rules of thumb

- **outline first, read only if you're editing** (or if outline genuinely wasn't enough — but check first). This is the single biggest lever for session cost.
- Run ` + "`code(op:\"impact\", name:\"F\")`" + ` before modifying an existing def; skip it for brand-new ones.
- If you must edit a ` + "`.go`" + ` file with a built-in tool, follow up IMMEDIATELY with ` + "`code(op:\"sync\", file:\"path\")`" + ` — before any other ` + "`code`" + ` call. Skipping this is not just "stale": the next op that triggers an emit (` + "`edit`" + `, ` + "`apply`" + `, ` + "`test`" + `, ...) can silently overwrite your built-in edit with defn's still-outdated copy of that def's body — no error, no warning.
<!-- defn:end -->
`
}

// logMem prints heap stats at a labeled phase. Used for diagnosing peak
// retention during ingest. No-op unless DEFN_LOG_MEM=1.
func logMem(phase string) {
	if os.Getenv("DEFN_LOG_MEM") != "1" {
		return
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Fprintf(os.Stderr, "MEM %-25s heap_alloc=%4d MB  heap_inuse=%4d MB  sys=%4d MB  goroutines=%d\n",
		phase,
		m.HeapAlloc/(1<<20),
		m.HeapInuse/(1<<20),
		m.Sys/(1<<20),
		runtime.NumGoroutine())
}

// cmdIngest is a functional alias for cmdInit — both write project
// config (CLAUDE.md, .mcp.json, .gitignore, .codex) AND ingest the
// source tree, unless reindex is true. The historic split between
// "init sets up, ingest refreshes" was a semantic footgun: users
// adopting an existing project would rationally reach for `ingest`
// and end up without a CLAUDE.md — the model then wouldn't discover
// mcp__defn__code, and defn silently underperformed (see #168
// receipt).
//
// After this change: both commands do the right thing, always,
// unless the caller passes --reindex (skip config writes for perf on
// hot rebuilds, or for a throwaway/scratch DB where writing into
// tracked files would be a surprise, e.g. DEFN_DB pointed at a
// scratch path outside the project being measured).
//
// Always passes noSummaries=false to writeProjectConfig -- `ingest`'s
// CLI doesn't parse --no-summaries. This is safe: writeMCPConfigForProject
// (#201) preserves a prior --no-summaries opt-out already recorded in
// .mcp.json rather than clearing it on every plain re-ingest.
func cmdIngest(modulePath string, reindex bool) {
	origCwd, _ := os.Getwd()
	modulePath = resolveProjectDir(modulePath)
	dbPath := resolveIngestDBPath(origCwd, modulePath)
	if err := os.Chdir(modulePath); err != nil {
		fatal(err)
	}
	checkEmbeddedAvailable(dbPath)
	db, err := store.OpenBackend(dbPath)
	if err != nil {
		if isCorruptDBError(err) {
			fatal(fmt.Errorf("%w\n\n.defn/ appears to be corrupted. run 'defn repair %s' to rebuild from source",
				err, modulePath))
		}
		fatal(err)
	}
	defer db.Close()

	// Project config (CLAUDE.md, .mcp.json, hooks, ...) is written only
	// by the FIRST ingest of a project -- #168's adopter who reaches for
	// `ingest` instead of `init` still gets it. A re-ingest or `sync` of
	// an already-indexed project used to rewrite them every time: stope's
	// maintainer re-ran `defn ingest .` to rebuild a stale index and got a
	// 33-line instructions section appended to their tracked CLAUDE.md
	// (deliberately absent; they reverted it) plus rewritten .mcp.json and
	// .claude/settings.local.json (2026-12-10). `defn init` still always
	// (re)writes them. A re-ingest still REFRESHES what defn already
	// installed -- an existing marked CLAUDE.md section, an existing hook
	// script -- so guidance and hook fixes keep reaching adopted projects;
	// it just never adds what isn't there.
	if !reindex && previouslyIngested(db) {
		reindex = true
		defer refreshInstalledProjectConfig(modulePath)
	}

	// Fast path: when only a small number of files have changed and no
	// files were added/deleted, skip packages.Load (~3 min, 1.1 GB peak
	// on medium projects) and update just the changed files via
	// ingest.IngestFile + resolve.ResolveFile (~10 ms per file).
	if tryIncrementalIngest(db, modulePath, dbPath) {
		// Config writes still fire in the incremental path so
		// first-time users of `defn ingest` on an unconfigured project
		// still get CLAUDE.md + .mcp.json. Cheap: idempotent no-ops
		// once the files exist. Skipped when reindex is set.
		maybeWriteIngestConfig(reindex, modulePath, dbPath)
		return
	}

	announceStaleIngest(db, modulePath, dbPath)
	fmt.Fprintf(os.Stderr, "ingesting %s...\n", modulePath)
	logMem("before packages.Load")
	timing := os.Getenv("DEFN_SYNC_TIMING") == "1"
	tLoad := time.Now()
	pkgs, err := goload.LoadAll(modulePath)
	if err != nil {
		fatal(err)
	}
	if timing {
		fmt.Fprintf(os.Stderr, "    [inner] packages.Load: %s\n", time.Since(tLoad).Round(time.Millisecond))
	}
	logMem("after packages.Load")
	if err := ingest.IngestPackages(db, pkgs, modulePath); err != nil {
		fatal(err)
	}
	logMem("after IngestPackages")

	fmt.Fprintf(os.Stderr, "resolving references...\n")
	tResolve := time.Now()
	if err := resolve.ResolvePackages(db, pkgs, modulePath); err != nil {
		fatal(err)
	}
	if timing {
		fmt.Fprintf(os.Stderr, "    [inner] ResolvePackages: %s\n", time.Since(tResolve).Round(time.Millisecond))
	}
	logMem("after ResolvePackages")

	hash, err := db.ComputeRootHash()
	if err != nil {
		fatal(err)
	}

	compactEmbedded(db, dbPath)

	fmt.Fprintf(os.Stderr, "done. root hash: %s\n", hash[:16])

	maybeWriteIngestConfig(reindex, modulePath, dbPath)
}

// maybeWriteIngestConfig writes project config (CLAUDE.md, .mcp.json,
// .gitignore, .codex config) via writeProjectConfig unless reindex is
// set. Factored out of cmdIngest since both the incremental and full
// ingest paths need the identical skip-on-reindex guard.
func maybeWriteIngestConfig(reindex bool, modulePath, dbPath string) {
	if reindex {
		return
	}
	absDB, _ := filepath.Abs(dbPath)
	writeProjectConfig(modulePath, defnBinaryPath(), absDB, false)
}

// isCorruptDBError reports whether err looks like a corrupt embedded
// SQLite database. Patterns verified empirically (2026-08-05) against
// modernc.org/sqlite's real error text across several corruption
// shapes (truncated file, zeroed header page, garbage header, mid-file
// truncation) -- see the SQLite result codes these come from:
// SQLITE_CORRUPT (11, "database disk image is malformed") and
// SQLITE_NOTADB (26, "file is not a database"). These are the cases
// where `defn repair` is the right escape hatch — the error text is
// the only signal SQLite gives us.
func isCorruptDBError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, pat := range []string{
		"database disk image is malformed",
		"file is not a database",
	} {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	return false
}

// compactEmbedded runs a WAL checkpoint on embedded (filesystem-path)
// databases via the backend's GC method. Skips DSN-shaped paths — no
// remote backend is currently wired up, but a caller may still set
// DEFN_DB to a DSN-looking string.
//
// Respects DEFN_SKIP_GC=1 for ingest flows that want to skip the
// post-ingest compact (e.g. scripted workflows that run many ingests
// in sequence and GC once at the end).
func compactEmbedded(db store.Backend, dbPath string) {
	if strings.Contains(dbPath, "@") {
		return
	}
	if os.Getenv("DEFN_SKIP_GC") != "" {
		return
	}
	if err := db.GC(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: compact failed: %v\n", err)
	}
}

// cmdSync re-ingests source into the database after on-disk edits.
// With no argument, runs a full re-ingest + reference rebuild (same as
// 'defn ingest .'). With a single file argument, uses the fast single-
// file path (~10 ms) that skips packages.Load and only re-parses that
// file — matches the MCP 'sync' op with a file parameter.
//
// The single-file path updates definitions/bodies/signatures but does
// not rebuild the reference graph. Use full sync after structural
// changes that affect cross-file calls.
// cmdMeasureRename times a rename against the current .defn without
// spinning up the full MCP serve. Winze uses this to compare pre/post
// #109 pass 2 (the "faster than native" thesis lever) on their ref-
// dense corpus.
//
// SAFETY: the rename triggers autoEmitAndBuild, which writes emitted
// .go files to the project dir. Running against a workdir whose .defn
// diverges from the on-disk source (e.g., winze's .defn/nosync mode)
// would OVERWRITE the on-disk files with stale DB content. To keep
// measure-rename non-destructive by construction, we emit into a
// scratch tempdir; the timing includes the emit but disk-side is a
// throwaway. Callers who want in-place emit can add --in-place later,
// but the default is safe. Also produces measurement fidelity: real
// MCP rename's autoEmit is a full-project emit + goimports, which we
// still exercise; the only difference is where the bytes land.
func cmdMeasureRename(oldName, newName string, inPlace bool) {
	dbPath := getDBPath()
	checkEmbeddedAvailable(dbPath)
	db, _, cleanupDB, err := openMeasurementDB(dbPath)
	if err != nil {
		fatal(err)
	}
	defer cleanupDB()
	defer db.Close()
	scratch, err := os.MkdirTemp("", "defn-measure-rename-*")
	if err != nil {
		fatal(fmt.Errorf("mktemp: %w", err))
	}
	defer os.RemoveAll(scratch)
	prepopulate(inPlace, db, scratch, "rename")
	elapsed, msg, err := mcpserver.MeasureRename(db, scratch, oldName, newName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rename failed after %s: %v\n", elapsed.Round(time.Millisecond), err)
		if msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
		os.Exit(1)
	}
	fmt.Printf("rename %s → %s: %s%s\n", oldName, newName, elapsed.Round(time.Millisecond), inPlaceSuffix(inPlace))
	if msg != "" {
		fmt.Println(msg)
	}
}

// cmdMeasureEdit is the symmetric partner to cmdMeasureRename. Reads the
// new body from a file (keeps multi-line Go source shell-safe) and times
// the same MCP handleEdit path a real client would drive — file-scoped
// goimports + autoResolveFile (#109 pass 3). Same tempdir emit safety
// story as measure-rename.
func cmdMeasureEdit(name, bodyFile string, inPlace bool) {
	dbPath := getDBPath()
	checkEmbeddedAvailable(dbPath)
	body, err := os.ReadFile(bodyFile)
	if err != nil {
		fatal(fmt.Errorf("read body: %w", err))
	}
	db, _, cleanupDB, err := openMeasurementDB(dbPath)
	if err != nil {
		fatal(err)
	}
	defer cleanupDB()
	defer db.Close()
	scratch, err := os.MkdirTemp("", "defn-measure-edit-*")
	if err != nil {
		fatal(fmt.Errorf("mktemp: %w", err))
	}
	defer os.RemoveAll(scratch)
	prepopulate(inPlace, db, scratch, "edit")
	elapsed, msg, err := mcpserver.MeasureEdit(db, scratch, name, string(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "edit failed after %s: %v\n", elapsed.Round(time.Millisecond), err)
		if msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
		os.Exit(1)
	}
	fmt.Printf("edit %s: %s%s\n", name, elapsed.Round(time.Millisecond), inPlaceSuffix(inPlace))
	if msg != "" {
		fmt.Println(msg)
	}
}

// openMeasurementDB copies the on-disk .defn/defn.db (plus WAL/SHM
// sidecars if present) into a scratch tempdir and opens the copy. Keeps
// measure-rename/measure-edit non-destructive to the source DB —
// handleRename/handleEdit mutate whatever backend they're handed, so
// running them against the live .defn would silently corrupt it. Winze
// flagged the emit-to-cwd twin of this bug (msg-dcca7715); this covers
// the DB side.
func openMeasurementDB(srcDir string) (store.Backend, string, func(), error) {
	dstDir, err := os.MkdirTemp("", "defn-measure-db-*")
	if err != nil {
		return nil, "", func() {}, fmt.Errorf("mktemp db: %w", err)
	}
	cleanup := func() { os.RemoveAll(dstDir) }
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := filepath.Join(srcDir, "defn.db"+suffix)
		if _, err := os.Stat(src); err != nil {
			if suffix == "" {
				cleanup()
				return nil, "", func() {}, fmt.Errorf("source db not found at %s: %w", src, err)
			}
			continue
		}
		if err := copyFileForMeasure(src, filepath.Join(dstDir, "defn.db"+suffix)); err != nil {
			cleanup()
			return nil, "", func() {}, fmt.Errorf("copy %s: %w", src, err)
		}
	}
	b, err := store.OpenBackend(dstDir)
	if err != nil {
		cleanup()
		return nil, "", func() {}, err
	}
	return b, dstDir, cleanup, nil
}

func copyFileForMeasure(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// prepopulate seeds the scratch dir with one full emit BEFORE the timed
// mutation. Required for --in-place mode to exercise the file-scoped
// emit + package-scoped build path (#117/#118): those paths only rewrite
// touched files, so an empty scratch would produce a broken tree that
// can't build. Untimed by design — measures the incremental cost, not
// the from-empty cost. Prints how long the pre-populate took so callers
// can factor it out when analyzing the wall.
func prepopulate(inPlace bool, db store.Backend, scratch, verb string) {
	if !inPlace {
		return
	}
	t := time.Now()
	if err := emit.Emit(db, scratch); err != nil {
		fatal(fmt.Errorf("prepopulate emit: %w", err))
	}
	fmt.Fprintf(os.Stderr, "  [prepopulate] full emit for %s: %s\n", verb, time.Since(t).Round(time.Millisecond))
}

func inPlaceSuffix(inPlace bool) string {
	if inPlace {
		return " (in-place)"
	}
	return ""
}

func cmdSync(file string) {
	if file == "" {
		cmdIngest(".", false)
		return
	}
	dbPath := getDBPath()
	checkEmbeddedAvailable(dbPath)
	db, err := store.OpenBackend(dbPath)
	if err != nil {
		if isCorruptDBError(err) && !strings.Contains(dbPath, "@") {
			fatal(fmt.Errorf("%w\n\n.defn/ appears to be corrupted. run 'defn repair .' to rebuild from source", err))
		}
		fatal(err)
	}
	defer db.Close()

	absFile, err := filepath.Abs(file)
	if err != nil {
		fatal(err)
	}
	modulePath, err := findModuleRoot(absFile)
	if err != nil {
		fatal(err)
	}

	verbose := os.Getenv("DEFN_SYNC_TIMING") == "1"
	phase := func(name string, t0 time.Time) {
		if verbose {
			fmt.Fprintf(os.Stderr, "  [phase] %s: %s\n", name, time.Since(t0).Round(time.Millisecond))
		}
	}

	t := time.Now()
	n, err := ingest.IngestFile(db, modulePath, absFile)
	if err != nil {
		fatal(err)
	}
	phase("ingest-file (go/parser)", t)
	// Re-resolve refs for the affected package. Without this, embed and
	// implements refs drift away from source as files are edited.
	t = time.Now()
	if err := resolve.ResolveFile(db, modulePath, absFile); err != nil {
		fatal(fmt.Errorf("resolve file: %w", err))
	}
	phase("resolve-file (packages.Load)", t)
	fmt.Fprintf(os.Stderr, "synced %s: %d definitions updated\n", file, n)
}

// findModuleRoot walks up from filePath looking for go.mod.
func findModuleRoot(filePath string) (string, error) {
	dir := filepath.Dir(filePath)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod found above %s", filePath)
		}
		dir = parent
	}
}

// cmdSearch is the CLI surface for definition search. Mirrors the MCP
// op:search behavior: SQL LIKE on names (or % wildcard pattern), with
// fallback to body/doc full-text search when no name matches. With
// --rank, the candidates are scored by the linear ranker (lexical
// features only — caller/test counts aren't fetched in the CLI path
// to keep the query single-shot; agents wanting graph signal should
// use the MCP op:search with rank:true).
//
// Output formats:
//   - default: one result per line, "<receiver>.<name> (<kind>)" or
//     "<name> (<kind>)", suitable for shell pipelines.
//   - --json: array of {name, kind, receiver, score?} objects.
func cmdSearch(pattern string, rank bool, jsonOutput bool, limit int) {
	if pattern == "" {
		fatal(fmt.Errorf("usage: defn search [--rank] [--json] [--limit N] <pattern>"))
	}
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	var defs []store.Definition
	if strings.Contains(pattern, "%") {
		defs, err = db.FindDefinitions(pattern)
	} else {
		defs, err = db.FindDefinitions("%" + pattern + "%")
		if (err != nil || len(defs) == 0) && !rank {
			// Body fallback is fine for the unranked path. For ranked,
			// we want to score the name matches we got; falling through
			// to body search would change the candidate semantics.
			defs, err = db.SearchDefinitions(pattern)
		}
	}
	if err != nil {
		fatal(err)
	}
	if limit <= 0 {
		limit = 20
	}

	if rank {
		searchRanked(pattern, defs, limit, jsonOutput)
		return
	}

	if limit > len(defs) {
		limit = len(defs)
	}
	defs = defs[:limit]
	if jsonOutput {
		out := make([]map[string]any, 0, len(defs))
		for _, d := range defs {
			row := map[string]any{"name": d.Name, "kind": d.Kind}
			if d.Receiver != "" {
				row["receiver"] = d.Receiver
			}
			out = append(out, row)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return
	}
	for _, d := range defs {
		if d.Receiver != "" {
			fmt.Printf("%s.%s (%s)\n", d.Receiver, d.Name, d.Kind)
		} else {
			fmt.Printf("%s (%s)\n", d.Name, d.Kind)
		}
	}
}

// searchRanked scores `defs` with the linear ranker and prints top N.
// Caller and test counts are batch-fetched once for the candidate pool
// so the graph-signal features actually fire; the lazy IDF is built
// from a fresh body sample so the CLI doesn't need a running serve.
func searchRanked(pattern string, defs []store.Definition, limit int, jsonOutput bool) {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	ids := make([]int64, len(defs))
	for i, d := range defs {
		ids[i] = d.ID
	}
	callers, tests, err := db.RefCountsByTarget(ids)
	if err != nil {
		fatal(fmt.Errorf("ref counts: %w", err))
	}
	cands := make([]rank.Candidate, len(defs))
	for i, d := range defs {
		cands[i] = rank.Candidate{
			Def:         d,
			CallerCount: callers[d.ID],
			TestCount:   tests[d.ID],
		}
	}
	idf := rank.NewLazyIDF(cliBodySource{db: db})
	scored := rank.Rank(pattern, cands, idf, rank.DefaultWeights)
	if limit > len(scored) {
		limit = len(scored)
	}
	scored = scored[:limit]

	if jsonOutput {
		out := make([]map[string]any, 0, len(scored))
		for _, r := range scored {
			row := map[string]any{
				"name":  r.Def.Name,
				"kind":  r.Def.Kind,
				"score": r.Score,
			}
			if r.Def.Receiver != "" {
				row["receiver"] = r.Def.Receiver
			}
			out = append(out, row)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return
	}
	for _, r := range scored {
		if r.Def.Receiver != "" {
			fmt.Printf("%.4f  %s.%s (%s)\n", r.Score, r.Def.Receiver, r.Def.Name, r.Def.Kind)
		} else {
			fmt.Printf("%.4f  %s (%s)\n", r.Score, r.Def.Name, r.Def.Kind)
		}
	}
}

// cliBodySource adapts store.Backend to rank.BodySource for the CLI's
// one-shot search. Same shape as the MCP-side adapter in
// internal/mcp/ranking.go; kept separate to avoid making cmd/defn
// depend on internal/mcp just for the adapter.
type cliBodySource struct{ db store.Backend }

func (a cliBodySource) CountDefinitions() (int, error)       { return a.db.CountDefinitions() }
func (a cliBodySource) SampleBodies(n int) ([]string, error) { return a.db.SampleBodies(n) }

// cmdRepair deletes the embedded .defn/ database and re-ingests from
// source. Useful when the embedded database gets corrupted — since
// .defn/ is a derived artifact, it can always be rebuilt from .go files.
//
// Preserves .mcp.json, CLAUDE.md, .codex/, and .defn-server/ (server
// mode has its own repair path — drop the database and reingest via
// 'defn ingest --server').
func cmdRepair(modulePath string) {
	// No remote/DSN backend is currently wired up (see store.OpenBackend),
	// but refuse anyway if DEFN_DB looks DSN-shaped rather than silently
	// mkdir-ing a bogus embedded path.
	if p := os.Getenv("DEFN_DB"); p != "" && strings.Contains(p, "@") {
		fatal(fmt.Errorf("repair is for embedded .defn/ only — DEFN_DB points to a DSN (%s)", p))
	}

	absModulePath, err := filepath.Abs(modulePath)
	if err != nil {
		fatal(err)
	}
	defnDir := filepath.Join(absModulePath, ".defn")

	checkEmbeddedAvailable(defnDir)
	if _, err := os.Stat(defnDir); os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "no .defn/ found — running a fresh ingest")
	} else {
		fmt.Fprintf(os.Stderr, "removing %s...\n", defnDir)
		if err := os.RemoveAll(defnDir); err != nil {
			fatal(fmt.Errorf("remove .defn: %w", err))
		}
	}

	// Always open the embedded path directly so auto-detection doesn't
	// redirect us to a running server — repair rebuilds the embedded copy.
	db, err := store.OpenBackend(filepath.Join(absModulePath, ".defn"))
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	fmt.Fprintf(os.Stderr, "ingesting %s...\n", absModulePath)
	pkgs, err := goload.LoadAll(absModulePath)
	if err != nil {
		fatal(err)
	}
	if err := ingest.IngestPackages(db, pkgs, absModulePath); err != nil {
		fatal(err)
	}

	fmt.Fprintf(os.Stderr, "resolving references...\n")
	if err := resolve.ResolvePackages(db, pkgs, absModulePath); err != nil {
		fatal(err)
	}

	mods, _ := db.ListModules()
	defs, _ := db.FindDefinitions("%")
	hash, err := db.ComputeRootHash()
	if err != nil {
		fatal(fmt.Errorf("compute root hash: %w", err))
	}

	compactEmbedded(db, filepath.Join(absModulePath, ".defn"))

	fmt.Fprintf(os.Stderr, "done. %d modules, %d definitions, root hash: %s\n",
		len(mods), len(defs), hash[:16])
}

// serveLock records a running defn serve process holding the embedded
// .defn/ lock. Other CLI commands read this before opening embedded so
// they can surface an actionable error instead of a generic
// driver-level lock/busy error.
//
// Liveness is enforced via syscall.Flock on the lockfile, not a PID
// alive-check — the kernel releases the flock when the serve process
// dies, so stale lockfiles from crashes become automatically reapable
// and PID recycling can't produce false positives.
type serveLock struct {
	PID      int    `json:"pid"`
	HTTPAddr string `json:"http_addr,omitempty"`
	Started  int64  `json:"started"` // unix seconds
}

// writeServeLock records this process as the owner of the embedded DB
// at dbPath, holding an exclusive flock on the lockfile for the
// lifetime of the process. Returns a cleanup func that releases the
// flock (by closing the fd) and removes the file. Idempotent via
// sync.Once; safe to call from both a defer and a signal handler.
//
// If another defn serve already holds the flock, the process aborts
// via fatal — two serves on the same embedded DB would corrupt the
// SQLite WAL.
func writeServeLock(dbPath, httpAddr string) func() {
	if strings.Contains(dbPath, "@") {
		return func() {} // DSN-backed: no embedded lock to advertise
	}
	lockPath := filepath.Join(dbPath, "serve.pid")
	// Open without O_TRUNC: a racing second serve must not empty the
	// winning serve's content on its way to failing the flock. Truncate
	// is delayed until after we've proven we're the flock holder.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "defn: could not open serve lockfile %s: %v\n", lockPath, err)
		return func() {}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		fatal(fmt.Errorf("another defn serve is already holding %s (flock: %w)", lockPath, err))
	}
	// Safe to overwrite stale content now that we own the flock.
	if err := f.Truncate(0); err != nil {
		fmt.Fprintf(os.Stderr, "defn: truncate serve lockfile: %v\n", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		fmt.Fprintf(os.Stderr, "defn: seek serve lockfile: %v\n", err)
	}
	data, _ := json.Marshal(serveLock{
		PID:      os.Getpid(),
		HTTPAddr: httpAddr,
		Started:  time.Now().Unix(),
	})
	if _, err := f.Write(data); err != nil {
		fmt.Fprintf(os.Stderr, "defn: could not write serve lockfile: %v\n", err)
	}

	var once sync.Once
	stopCh := make(chan struct{})
	cleanup := func() {
		once.Do(func() {
			close(stopCh)
			f.Close() // releases the flock
			os.Remove(lockPath)
		})
	}

	// Signal handler: SIGINT/SIGTERM should also release the lock before
	// the process exits. On normal return, cleanup runs from defer and
	// closes stopCh so this goroutine exits instead of parking forever.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigs:
			f.Close()
			os.Remove(lockPath)
			os.Exit(130)
		case <-stopCh:
			signal.Stop(sigs)
		}
	}()
	return cleanup
}

// readServeLock returns the active serve lockfile for dbPath, or nil
// if none exists, the file is malformed, or the recorded serve has
// died (flock no longer held).
//
// When the flock is releasable, the lockfile is reaped as a side
// effect so the next caller sees a clean slate. Doing this under the
// shared-lock check window means concurrent readers agree on the
// verdict without a dedicated coordinator.
func readServeLock(dbPath string) *serveLock {
	lockPath := filepath.Join(dbPath, "serve.pid")
	f, err := os.Open(lockPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	// LOCK_SH|LOCK_NB: succeeds iff no one holds LOCK_EX. If the serve
	// is alive, it holds LOCK_EX and we'll see EWOULDBLOCK.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		os.Remove(lockPath)
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return nil
	}
	var lock serveLock
	if err := json.Unmarshal(data, &lock); err != nil {
		return nil
	}
	return &lock
}

// embeddedLockStatus returns the error message a CLI should print and
// whether to abort. Extracted from checkEmbeddedAvailable so the
// decision is testable without os.Exit side effects.
func embeddedLockStatus(dbPath string) (msg string, held bool) {
	if strings.Contains(dbPath, "@") {
		return "", false
	}
	lock := readServeLock(dbPath)
	if lock == nil {
		return "", false
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "defn: %s is held by a running defn serve (pid %d)\n", dbPath, lock.PID)
	if lock.HTTPAddr != "" {
		fmt.Fprintf(&sb, "  MCP endpoint: http://%s/sse\n", lock.HTTPAddr)
	}
	sb.WriteString("  to run this command concurrently, either:\n")
	sb.WriteString("    - stop the server and retry\n")
	sb.WriteString("    - run against an isolated worktree: defn worktree <branch> <path>\n")
	return sb.String(), true
}

// fetchServerVersion GETs http://<addr>/version on the running MCP
// serve. Returns "" on any error so callers can silently skip when the
// running server predates the /version endpoint. 2s timeout — long
// enough that a serve under load (e.g. mid-ingest) still responds,
// short enough that a wedged or dead socket doesn't stall `defn
// status` for a human's attention window.
func fetchServerVersion(addr string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s/version", addr), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

// checkEmbeddedAvailable aborts with an actionable message if a defn
// serve process is holding the embedded DB at dbPath. Called by CLI
// commands that want to open embedded before they pay for a confusing
// low-level open error.
func checkEmbeddedAvailable(dbPath string) {
	if msg, held := embeddedLockStatus(dbPath); held {
		fmt.Fprint(os.Stderr, msg)
		os.Exit(1)
	}
}

func cmdServe(httpAddr string) {
	// Caps Go heap via GOMEMLIMIT (unless the caller already set one).
	// Originally sized for Dolt's noms chunk store + prolly caches, which
	// no longer exist under the SQLite backend — kept as a general safety
	// ceiling for the long-running MCP server process. Whether 1 GiB is
	// still the right number for SQLite hasn't been re-measured.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(1 << 30) // 1 GiB
	}

	ctx := context.Background()
	dbPath := getDBPath()

	// Guard: a bare `defn serve` (no explicit DEFN_DB/DSN) defaults to the
	// local ".defn". Starting in a directory with no Go files is never
	// useful — store.Open would auto-create an empty .defn and the watcher
	// would poll the filesystem forever. This is what happens when defn is
	// registered as a GLOBAL MCP server and Claude spawns it in every
	// project it opens, Go or not. Bail cleanly so no idle serve lingers.
	// `defn init` sets DEFN_DB explicitly, so opted-in projects (dbPath
	// != ".defn") are never blocked.
	if dbPath == ".defn" && !hasGoFiles(".") {
		fmt.Fprintln(os.Stderr, "defn: no Go files in this directory; not starting serve "+
			"(run `defn init` in a Go project to enable defn here)")
		return
	}

	// Explicit --http mode: just start the HTTP server.
	if httpAddr != "" {
		db, err := store.OpenBackend(dbPath)
		if err != nil {
			fatal(err)
		}
		defer db.Close()
		defer writeServeLock(dbPath, httpAddr)()
		projDir := serveProjectDir()
		// #12/#13 winze dispatch: projectDir determines where every
		// build/emit/sync runs, derived from DEFN_DB's dirname -- a stale
		// or misconfigured DEFN_DB (e.g. left pointing at a throwaway
		// scratch path) silently mis-scopes everything with no way for a
		// consumer to notice short of reading /proc. Log it plainly.
		fmt.Fprintf(os.Stderr, "defn: project directory: %s\n", projDir)
		if err := mcpserver.RunHTTP(ctx, db, projDir, httpAddr); err != nil {
			fatal(err)
		}
		return
	}

	// Auto-sharing: derive a port from the database path. If another
	// defn serve is already listening on that port FOR THIS PROJECT,
	// proxy to it (~5 MB). Otherwise, start both HTTP and stdio (first
	// session pays full cost, subsequent sessions are lightweight
	// proxies).
	//
	// FNV hashing has a small collision probability (1/580 per pair).
	// Without identity verification, a collision would silently route
	// reads/writes to the wrong project's database. We probe the
	// hash port and a linear sequence after it, checking each one's
	// /identity endpoint until we find our own project's serve or
	// a free slot.
	projDir := serveProjectDir()
	// #12/#13 winze dispatch: see the --http branch's comment above --
	// same rationale, same fix.
	fmt.Fprintf(os.Stderr, "defn: project directory: %s\n", projDir)
	wantIdentity, _ := filepath.Abs(projDir)
	primary := portForDB(dbPath)

	const maxProbes = 16
	for offset := 0; offset < maxProbes; offset++ {
		port := primary + offset
		if port > 9999 {
			port = 9420 + (port-9420)%580
		}
		addr := fmt.Sprintf("127.0.0.1:%d", port)

		if !isDefnListening(addr) {
			// Free — claim it as the shared backend for this project.
			db, err := store.OpenBackend(dbPath)
			if err != nil {
				fatal(err)
			}
			defer db.Close()
			defer writeServeLock(dbPath, addr)()
			if offset > 0 {
				fmt.Fprintf(os.Stderr, "defn: hash collision on %d, using %d\n",
					primary, port)
			}
			if err := mcpserver.RunShared(ctx, db, projDir, addr); err != nil {
				fatal(err)
			}
			return
		}

		// Something's there — is it our project?
		gotIdentity := defnIdentityAt(addr)
		if gotIdentity == wantIdentity {
			fmt.Fprintf(os.Stderr, "defn: proxying to shared server on %s\n", addr)
			if err := mcpserver.RunProxy(ctx, dbPath, projDir, addr); err != nil {
				fatal(err)
			}
			return
		}
		// Different project on this port (FNV collision or a serve
		// started without /identity support). Try the next port.
		fmt.Fprintf(os.Stderr, "defn: %s holds port %d (need %s) — probing next\n",
			gotIdentity, port, wantIdentity)
	}
	fatal(fmt.Errorf("auto-sharing: no free port in %d-port window starting at %d", maxProbes, primary))
}

// hasGoFiles reports whether dir contains any .go file in its tree,
// skipping the usual non-source directories. Used to guard `defn serve`
// against starting in a directory that isn't a Go project — the common
// case when defn is registered as a global MCP server and Claude spawns
// it in every project it opens, Go or not.
func hasGoFiles(dir string) bool {
	found := false
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			base := filepath.Base(path)
			if base == ".defn" || base == ".defn-server" || base == ".git" || base == "vendor" || base == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) == ".go" {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// serveProjectDir returns the project root from the DEFN_DB path.
func serveProjectDir() string {
	projDir := filepath.Dir(getDBPath())
	if projDir == "." {
		projDir, _ = os.Getwd()
	}
	return resolveProjectDir(projDir)
}

// resolveProjectDir normalizes dir to an absolute, symlink-resolved path.
// #13 winze dispatch: a symlinked project root (e.g. cwd is a symlink to
// its real location) left every downstream filepath.Rel call comparing
// this unresolved path against Go-tooling-reported (already-resolved)
// paths -- producing a phantom "../real/dir/..." relative path that
// trips the project-path escape validator and hard-fails emit for the
// whole module, breaking every op:"edit"/"create" call project-wide.
// Falls back to the best still-available form (abs, or the original
// input) if the path doesn't exist yet or EvalSymlinks otherwise fails.
func resolveProjectDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// portForDB derives a deterministic port from the database path.
// Range: 9420-9999 (580 ports, collision unlikely for typical dev machines).
func portForDB(dbPath string) int {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	// FNV-style hash.
	var h uint32
	for _, b := range []byte(abs) {
		h ^= uint32(b)
		h *= 16777619
	}
	return 9420 + int(h%580)
}

// isDefnListening checks if a defn HTTP/SSE server is already on addr.
// Verifies content-type to avoid proxying to an unrelated service.
func isDefnListening(addr string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s/sse", addr), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.Header.Get("Content-Type") == "text/event-stream"
}

// defnIdentityAt fetches /identity from a running defn HTTP server and
// returns the absolute project directory it's pinned to. Returns "" if
// the endpoint is unreachable or absent (older defn versions without
// /identity — treated as "unknown identity, don't trust").
func defnIdentityAt(addr string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s/identity", addr), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

func cmdEmit(outDir string) {
	dbPath := getDBPath()
	checkEmbeddedAvailable(dbPath)
	db, err := store.OpenBackend(dbPath)
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	fmt.Fprintf(os.Stderr, "emitting to %s...\n", outDir)
	if err := emit.Emit(db, outDir); err != nil {
		fatal(err)
	}
	fmt.Fprintln(os.Stderr, "done.")
}

func cmdGC() {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	fmt.Fprint(os.Stderr, "Running garbage collection...")
	if err := db.GC(); err != nil {
		fatal(err)
	}
	fmt.Fprintln(os.Stderr, " done.")
}

// cmdRestart gracefully bounces one or all `defn serve` processes.
//
// With all=false, restarts only the current project's serve (read from
// .defn/serve.pid in CWD). With all=true, walks $HOME for every
// .defn/serve.pid whose PID is alive and bounces each.
//
// Each bounce: SIGTERM → wait 10s for clean exit → SIGKILL fallback →
// re-spawn `defn serve --http <addr>` detached on the same address →
// verify /identity matches the project dir.
func cmdRestart(all bool) {
	var locks []discoveredLock
	if all {
		home, err := os.UserHomeDir()
		if err != nil {
			fatal(err)
		}
		locks = discoverServeLocks(home)
	} else {
		// Current project only.
		dbPath := getDBPath()
		l := readServeLock(dbPath)
		if l == nil {
			fatal(fmt.Errorf("no live serve found for %s (no serve.pid, or PID is dead)", dbPath))
		}
		locks = []discoveredLock{{path: dbPath, lock: *l}}
	}

	if len(locks) == 0 {
		fmt.Fprintln(os.Stderr, "no defn serves found")
		return
	}

	failures := 0
	for _, dl := range locks {
		if err := bounceOne(dl); err != nil {
			fmt.Fprintf(os.Stderr, "  ✗ %s: %v\n", dl.path, err)
			failures++
		}
	}
	if failures > 0 {
		os.Exit(1)
	}
}

type discoveredLock struct {
	path string // dbPath (the .defn directory)
	lock serveLock
}

// discoverServeLocks walks home looking for `.defn/serve.pid` files
// belonging to live defn serves. readServeLock returns nil for stale
// lockfiles (flock released after a crash), so anything we keep is by
// definition a running serve. Caps directory depth at 6 to avoid
// pathological scans on deep monorepos.
func discoverServeLocks(home string) []discoveredLock {
	var found []discoveredLock
	const maxDepth = 6
	homeDepth := strings.Count(home, string(os.PathSeparator))

	filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable subtrees silently (cross-user perms etc.)
		}
		depth := strings.Count(path, string(os.PathSeparator)) - homeDepth
		if depth > maxDepth && d.IsDir() {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Name() != "serve.pid" {
			return nil
		}
		if filepath.Base(filepath.Dir(path)) != ".defn" {
			return nil
		}
		dbPath := filepath.Dir(path)
		l := readServeLock(dbPath)
		if l == nil {
			return nil
		}
		found = append(found, discoveredLock{path: dbPath, lock: *l})
		return nil
	})
	return found
}

// bounceOne stops a serve via SIGTERM (escalating to SIGKILL if it
// doesn't exit in 10s), then restarts it with the same http_addr.
func bounceOne(dl discoveredLock) error {
	projDir := filepath.Dir(dl.path)
	addr := dl.lock.HTTPAddr
	pid := dl.lock.PID

	fmt.Fprintf(os.Stderr, "Bouncing PID %d in %s on %s\n", pid, projDir, addr)

	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find pid %d: %w", pid, err)
	}
	// SIGTERM, then poll for up to 10s.
	if err := proc.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("SIGTERM: %w", err)
	}
	exited := false
	for i := 0; i < 20; i++ {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			exited = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !exited {
		fmt.Fprintln(os.Stderr, "  still running after 10s — escalating to SIGKILL")
		_ = proc.Signal(syscall.SIGKILL)
		time.Sleep(time.Second)
	}

	// Restart. Use the same binary that's currently running this
	// command — guarantees the new serve picks up any version updates
	// the user just installed.
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate self: %w", err)
	}
	args := []string{"serve"}
	if addr != "" {
		args = append(args, "--http", addr)
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = projDir
	logPath := fmt.Sprintf("/tmp/defn-restart-%d.log", time.Now().Unix())
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachedSysProcAttr()
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("spawn: %w", err)
	}
	logFile.Close()
	// Don't Wait — we want it to outlive us.
	_ = cmd.Process.Release()

	// Verify by polling /version (and identity if applicable).
	if addr == "" {
		fmt.Fprintf(os.Stderr, "  ✓ launched (auto-share, no --http to verify)\n")
		return nil
	}
	for i := 0; i < 10; i++ {
		time.Sleep(500 * time.Millisecond)
		if !isDefnListening(addr) {
			continue
		}
		identity := defnIdentityAt(addr)
		wantIdentity, _ := filepath.Abs(projDir)
		if identity != "" && identity != wantIdentity {
			return fmt.Errorf("port %s came up but /identity=%q != %q", addr, identity, wantIdentity)
		}
		ver := fetchVersion(addr)
		fmt.Fprintf(os.Stderr, "  ✓ back up on %s (version: %s)\n", addr, ver)
		return nil
	}
	return fmt.Errorf("not responding on %s after 5s — see %s", addr, logPath)
}

func fetchVersion(addr string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s/version", addr), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "?"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	return strings.TrimSpace(string(body))
}

func cmdQuery(sql string) {
	dbPath := getDBPath()
	db, err := store.OpenBackend(dbPath)
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	warnIfStale(db, ".", dbPath)

	results, err := db.Query(sql)
	if err != nil {
		fatal(err)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(results)
}

// lastIngestUnix returns the freshness threshold to compare .go file
// mtimes against. #332-class fix: derived from defn.db's (or its -wal/
// -shm sidecars') own on-disk mtime, not the wall-clock number stored
// in the last_ingest meta row -- a restored/cache-copied DB carries a
// meta value from whenever the original ingest ran, unrelated to when
// this copy actually landed on disk, so every file compared against it
// reads as falsely stale. Returns 0 when the DB predates the meta (very
// old DBs), has never been ingested, or the DB files aren't found.
func lastIngestUnix(db store.Backend, dbPath string) int64 {
	s, err := db.GetMeta("last_ingest")
	if err != nil || s == "" {
		return 0
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		fmt.Fprintf(os.Stderr, "defn: warning: corrupted last_ingest meta %q: %v (run 'defn ingest .' to repair)\n", s, err)
		return 0
	}
	var latest int64
	for _, name := range []string{"defn.db", "defn.db-wal", "defn.db-shm"} {
		if info, err := os.Stat(filepath.Join(dbPath, name)); err == nil {
			if t := info.ModTime().Unix(); t > latest {
				latest = t
			}
		}
	}
	return latest
}

// walkGoFiles enumerates .go files under projectDir, returning the full
// list of absolute paths and the subset whose mtime exceeds `since`
// (unix seconds; 0 disables the stale filter). Skips .defn/, .git/,
// vendor/, node_modules/, and testdata/.
//
// Logs (rather than silently drops) files we can't stat — broken
// symlinks, permission-denied entries, or transient IO errors. The
// fast path's structural-change guard relies on len(all), so a
// silently-dropped file could miscount and route work down the wrong
// path. A noisy warning beats a silent miss.
func walkGoFiles(projectDir string, since int64) (all []string, stale []string) {
	_ = filepath.WalkDir(projectDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			fmt.Fprintf(os.Stderr, "defn: warning: walk error at %s: %v\n", path, werr)
			return nil
		}
		if d.IsDir() {
			if path != projectDir && goload.SkipDirName(d.Name()) {
				return filepath.SkipDir
			}
			// #239 followup: a subdirectory with its own go.mod is a
			// separate Go module (common for tooling/examples/experimental
			// subtrees -- e.g. grpc-go's security/advancedtls, test/tools).
			// goload.LoadAll's packages.Load("./...") correctly never
			// crosses this boundary, so the full ingest never has defs for
			// it. Without this guard, this raw walk found it anyway,
			// ingest.IngestFile ingested it using the WRONG (root) go.mod's
			// module path, and a subsequent resolve pass against that
			// mis-scoped package produced unreliable results -- sometimes
			// the real definitions, sometimes none. A module stuck at zero
			// defs then looked, to callers, indistinguishable from one
			// whose last real definition was legitimately deleted. Treat
			// nested go.mod the same as any other module boundary: don't
			// walk into it.
			if path != projectDir {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			fmt.Fprintf(os.Stderr, "defn: warning: cannot stat %s: %v (skipping)\n", path, err)
			return nil
		}
		abs, aerr := filepath.Abs(path)
		if aerr != nil {
			abs = path
		}
		all = append(all, abs)
		if since > 0 && info.ModTime().Unix() > since {
			stale = append(stale, abs)
		}
		return nil
	})
	return all, stale
}

// countStaleFiles reports how many .go files under projectDir have
// been modified since the last ingest (see lastIngestUnix). Returns
// (0, "") when the DB has no last_ingest meta (older DBs) or nothing
// is stale. sample is the first stale path encountered, for user-facing
// messages.
func countStaleFiles(db store.Backend, projectDir, dbPath string) (count int, sample string) {
	since := lastIngestUnix(db, dbPath)
	if since == 0 {
		return 0, ""
	}
	_, stale := walkGoFiles(projectDir, since)
	if len(stale) == 0 {
		return 0, ""
	}
	return len(stale), stale[0]
}

// incrementalIngestThreshold caps the per-file fast path. Above this
// many stale files we fall through to a full packages.Load. Per-file
// cost is roughly: IngestFile ~10ms (go/parser only) + ResolveFile
// 200ms–1s (packages.Load scoped to one package). We dedupe ResolveFile
// by package directory, so N stale files in K packages cost ~K resolve
// loads, not N. At the 50 cap the realistic worst case is ~25s
// (50 files in 50 packages); the common hook case (1 file edited)
// runs in 200ms–1s.
const incrementalIngestThreshold = 50

// incrementalCompactInterval triggers a WAL checkpoint (via
// compactEmbedded) after this many successful incremental ingests. The
// full path runs compactEmbedded on every call; the fast path commits
// without checkpointing, so we periodically catch up to keep .defn/
// bounded for projects driven mostly by editor-save hooks. Stored as a
// meta counter ("defn:incremental_count") so it survives across CLI
// invocations.
const incrementalCompactInterval = 50

// incrementalCounterMeta is a defn-managed internal meta key (no
// namespace prefix, matching last_ingest's convention).
const incrementalCounterMeta = "incremental_count"

// tryIncrementalIngest attempts the per-file fast path when only a small
// number of files have changed since last_ingest and no .go files were
// added or deleted. Returns true on success (caller should return),
// false when the fast path doesn't apply or fails (caller falls through
// to full ingest).
//
// The fast path skips packages.Load — the dominant cost in cmdIngest
// (~3 min, 1.1 GB RSS on medium projects). It uses ingest.IngestFile
// (go/parser only, ~10ms/file) and resolve.ResolveFile (packages.Load
// scoped to one package, ~200ms–1s/package; deduped by package dir).
// Cross-package refs FROM other packages TO renamed defs are not
// refreshed here; that's documented in resolve.ResolveFile and
// acceptable for editor-save hook flows where a periodic full ingest
// closes the gap.
func tryIncrementalIngest(db store.Backend, projectDir, dbPath string) bool {
	stale, added, deleted, ok := incrementalPreflight(db, projectDir, dbPath)
	if !ok {
		return false
	}
	if len(stale) == 0 && len(added) == 0 && len(deleted) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to ingest (no .go files modified since last ingest)")
		return true
	}
	return applyIncrementalIngest(db, projectDir, dbPath, stale, added, deleted)
}

// incrementalPreflight decides whether the fast path applies. Returns
// (stale, added, deleted, true) when the per-file path should run
// (all three slices may be empty if the DB is already up to date);
// (nil, nil, nil, false) when the caller must fall through to the
// full ingest path.
//
// stale and added are absolute paths (ingest.IngestFile expects abs).
// deleted is module-relative (matches the source_file format the DB
// stores and that store.DeleteFile takes).
//
// Disqualifies the fast path on: no last_ingest meta (first ingest), or
// total churn (stale + added + deleted) above incrementalIngestThreshold.
func incrementalPreflight(db store.Backend, projectDir, dbPath string) (stale, added []string, deleted []string, ok bool) {
	since := lastIngestUnix(db, dbPath)
	if since == 0 {
		return nil, nil, nil, false // first ingest, or pre-meta DB
	}
	all, staleAbs := walkGoFiles(projectDir, since)

	dbFiles, err := db.DistinctSourceFiles()
	if err != nil {
		return nil, nil, nil, false
	}
	added, deleted = diffFileSets(projectDir, all, dbFiles)

	// Drop any stale-by-mtime entries that are actually new (they'll be
	// processed via `added` and double-counting inflates the threshold).
	staleAbs = subtractAbsPaths(staleAbs, added)

	if len(staleAbs)+len(added)+len(deleted) > incrementalIngestThreshold {
		return nil, nil, nil, false
	}
	return staleAbs, added, deleted, true
}

// diffFileSets returns (added, deleted) by comparing absolute paths on
// disk to module-relative source_file entries from the DB. Both return
// values are in their respective canonical forms: added uses absolute
// paths (for ingest.IngestFile), deleted uses module-relative paths
// (for store.DeleteFile / matches the DB's source_file column).
func diffFileSets(projectDir string, diskAbs []string, dbRel []string) (added []string, deleted []string) {
	diskRelSet := make(map[string]string, len(diskAbs)) // rel → abs
	for _, abs := range diskAbs {
		rel, err := filepath.Rel(projectDir, abs)
		if err != nil {
			continue
		}
		diskRelSet[rel] = abs
	}
	dbSet := make(map[string]bool, len(dbRel))
	for _, rel := range dbRel {
		dbSet[rel] = true
	}
	for rel, abs := range diskRelSet {
		if !dbSet[rel] {
			added = append(added, abs)
		}
	}
	for rel := range dbSet {
		if _, ok := diskRelSet[rel]; !ok {
			deleted = append(deleted, rel)
		}
	}
	return added, deleted
}

// subtractAbsPaths returns `xs` with any element of `ys` removed.
// Used to remove newly-added files (which appear in `added`) from the
// stale-by-mtime list so we don't double-count toward the threshold.
func subtractAbsPaths(xs, ys []string) []string {
	if len(ys) == 0 {
		return xs
	}
	skip := make(map[string]bool, len(ys))
	for _, y := range ys {
		skip[y] = true
	}
	out := xs[:0]
	for _, x := range xs {
		if !skip[x] {
			out = append(out, x)
		}
	}
	return out
}

// applyIncrementalIngest runs the per-file ingest + per-package resolve
// against a non-empty stale list, then commits and updates meta. On any
// error it logs and returns false so the caller falls through to full
// ingest. Best-effort compaction runs every incrementalCompactInterval
// invocations.
func applyIncrementalIngest(db store.Backend, projectDir, dbPath string, stale, added, deleted []string) bool {
	start := time.Now()
	fmt.Fprintf(os.Stderr, "incremental ingest: %d modified, %d added, %d removed...\n",
		len(stale), len(added), len(deleted))

	verbose := os.Getenv("DEFN_SYNC_TIMING") == "1"
	phase := func(name string, t0 time.Time) {
		if verbose {
			fmt.Fprintf(os.Stderr, "  [phase] %s: %s\n", name, time.Since(t0).Round(time.Millisecond))
		}
	}

	// Prune deleted files first. Their defs may be referenced by surviving
	// files in the same package; the package resolve below rebuilds refs
	// for survivors. If a deletion fails partway we fall through to full
	// ingest, which will rebuild from a clean slate.
	t := time.Now()
	deletedDirs := make(map[string]string, len(deleted))
	for _, rel := range deleted {
		if err := db.DeleteFile(rel); err != nil {
			fmt.Fprintf(os.Stderr, "incremental delete failed on %s: %v — falling back to full ingest\n", rel, err)
			return false
		}
		// Track package dir for the post-delete resolve pass. Pick any
		// surviving file in that dir as the representative; if none
		// survives the dir is empty and resolve.ResolveFile would error,
		// so we skip those.
		absDir := filepath.Join(projectDir, filepath.Dir(rel))
		deletedDirs[absDir] = ""
	}
	phase("delete-pruning", t)

	// Ingest stale + added files (both go through IngestFile).
	t = time.Now()
	work := append(append([]string{}, stale...), added...)
	uniqueDirs, ok := ingestStaleFiles(db, projectDir, work)
	if !ok {
		return false
	}
	phase("ingest-files (go/parser)", t)

	// For deleted files' directories, pick a surviving sibling as the
	// resolve representative if we didn't already touch the dir via
	// stale/added work. Skips dirs that are now empty.
	for absDir := range deletedDirs {
		if _, ok := uniqueDirs[absDir]; ok {
			continue
		}
		rep, found := firstGoFileIn(absDir)
		if found {
			uniqueDirs[absDir] = rep
		}
	}

	t = time.Now()
	if !resolveUniqueDirs(db, projectDir, uniqueDirs) {
		return false
	}
	phase("resolve-dirs (packages.Load)", t)
	t = time.Now()
	if err := db.SetMeta("last_ingest", strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		fmt.Fprintf(os.Stderr, "set last_ingest: %v — falling back to full ingest\n", err)
		return false
	}
	bumpIncrementalCounter(db)
	maybeCompactAfterIncremental(db, dbPath)
	phase("maybe-compact", t)
	fmt.Fprintf(os.Stderr, "done in %s (%d file(s), %d package(s)).\n",
		time.Since(start).Round(time.Millisecond), len(stale), len(uniqueDirs))
	return true
}

// ingestStaleFiles runs ingest.IngestFile on each stale file and
// returns a directory→representative-file map for the resolve pass.
// Returns ok=false on the first per-file error (caller falls through).
func ingestStaleFiles(db store.Backend, projectDir string, stale []string) (map[string]string, bool) {
	uniqueDirs := make(map[string]string, len(stale))
	for _, f := range stale {
		if _, err := ingest.IngestFile(db, projectDir, f); err != nil {
			fmt.Fprintf(os.Stderr, "incremental ingest failed on %s: %v — falling back to full ingest\n", f, err)
			return nil, false
		}
		if _, ok := uniqueDirs[filepath.Dir(f)]; !ok {
			uniqueDirs[filepath.Dir(f)] = f
		}
	}
	return uniqueDirs, true
}

// firstGoFileIn returns the first non-test .go file in dir, or
// ("", false) if the directory has no .go files. Used to pick a
// representative file for a package whose only change in this
// incremental pass was a deletion.
func firstGoFileIn(dir string) (string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".go") {
			return filepath.Join(dir, name), true
		}
	}
	return "", false
}

// resolveUniqueDirs calls resolve.ResolveFile once per unique package
// directory using the recorded representative file. Returns false on
// the first error.
func resolveUniqueDirs(db store.Backend, projectDir string, uniqueDirs map[string]string) bool {
	for _, rep := range uniqueDirs {
		if err := resolve.ResolveFile(db, projectDir, rep); err != nil {
			fmt.Fprintf(os.Stderr, "incremental resolve failed on %s: %v — falling back to full ingest\n", rep, err)
			return false
		}
	}
	return true
}

// bumpIncrementalCounter increments the incremental-ingest counter
// stored in DB meta. Best-effort: a failure here just means we may
// compact slightly later than scheduled, never silently corrupt.
func bumpIncrementalCounter(db store.Backend) {
	cur := 0
	if s, err := db.GetMeta(incrementalCounterMeta); err == nil && s != "" {
		if n, perr := strconv.Atoi(s); perr == nil {
			cur = n
		}
	}
	_ = db.SetMeta(incrementalCounterMeta, strconv.Itoa(cur+1))
}

// maybeCompactAfterIncremental runs compactEmbedded once the counter
// reaches incrementalCompactInterval, then resets it. The full ingest
// path compacts on every call; this catches up for projects driven
// mostly by hook-fired incremental ingests.
func maybeCompactAfterIncremental(db store.Backend, dbPath string) {
	s, err := db.GetMeta(incrementalCounterMeta)
	if err != nil || s == "" {
		return
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < incrementalCompactInterval {
		return
	}
	fmt.Fprintf(os.Stderr, "compacting embedded store after %d incremental ingests...\n", n)
	compactEmbedded(db, dbPath)
	_ = db.SetMeta(incrementalCounterMeta, "0")
}

// warnIfStale prints a stderr notice when the working tree has .go
// files newer than the last ingest -- signaling that read ops (query,
// status) may return stale results. Silent when up to date or when
// the DB predates last_ingest.
func warnIfStale(db store.Backend, projectDir, dbPath string) {
	count, sample := countStaleFiles(db, projectDir, dbPath)
	if count == 0 {
		return
	}
	if count == 1 {
		fmt.Fprintf(os.Stderr, "defn: 1 file modified since last ingest (%s) — results may be stale (run 'defn ingest .')\n", sample)
	} else {
		fmt.Fprintf(os.Stderr, "defn: %d files modified since last ingest — results may be stale (run 'defn ingest .')\n", count)
	}
}

// announceStaleIngest prints a one-line notice of pending stale files
// on entry to ingest/sync so the user sees staleness was detected and
// is being resolved by the current operation -- closing the loop that
// `warnIfStale` opens on read paths.
func announceStaleIngest(db store.Backend, projectDir, dbPath string) {
	count, sample := countStaleFiles(db, projectDir, dbPath)
	if count == 0 {
		return
	}
	if count == 1 {
		fmt.Fprintf(os.Stderr, "defn: 1 stale file detected (%s), ingesting...\n", sample)
	} else {
		fmt.Fprintf(os.Stderr, "defn: %d stale files detected, ingesting...\n", count)
	}
}

// cmdCheck runs consistency diagnostics against the ingested database.
// Surfaces counts by kind (so you can tell at a glance if an entire
// category like 'var' wasn't ingested) and orphaned literal-field
// type_names (literals referencing types not in the definitions table,
// which usually means the containing var/type was filtered out or not
// loaded).
func cmdCheck() {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	fmt.Println("Definitions by kind:")
	kindRows, err := db.Query(`
		SELECT kind, COUNT(*) AS n
		FROM definitions
		GROUP BY kind
		ORDER BY n DESC`)
	if err != nil {
		fatal(err)
	}
	total := 0
	for _, r := range kindRows {
		fmt.Printf("  %-12s %v\n", r["kind"], r["n"])
		if n, ok := r["n"].(int64); ok {
			total += int(n)
		}
	}
	fmt.Printf("  %-12s %d\n", "TOTAL", total)

	fmt.Println("\nOrphan literal-field type_names (top 20):")
	orphans, err := db.Query(`
		SELECT lf.type_name, COUNT(*) AS n
		FROM literal_fields lf
		LEFT JOIN definitions d
		  ON d.name = SUBSTRING_INDEX(lf.type_name, '.', -1)
		WHERE d.id IS NULL
		GROUP BY lf.type_name
		ORDER BY n DESC
		LIMIT 20`)
	if err != nil {
		fatal(err)
	}
	if len(orphans) == 0 {
		fmt.Println("  (none — all literal type_names resolve to a definition)")
	} else {
		for _, r := range orphans {
			fmt.Printf("  %-60s %v\n", r["type_name"], r["n"])
		}
		fmt.Fprintln(os.Stderr, "\nnote: orphan type_names are usually external types (ok) or a sign that some definitions weren't ingested. run 'defn check --orphans-internal' to filter to in-module types only.")
	}
}

// statusReport is the structured form of `defn status`. JSON output
// marshals this directly; human output renders it via formatters
// below. Kept tight so scripts (polecat, slimemold) can depend on a
// stable shape.
type statusReport struct {
	RunningServe *runningServeInfo `json:"running_serve,omitempty"`
	VersionSkew  *versionSkewInfo  `json:"version_skew,omitempty"`
	Database     *databaseInfo     `json:"database,omitempty"`
	// NoDatabase is true when no defn database exists yet at the target
	// path (as opposed to Database being nil because it's locked by a
	// running serve) — status must not create one just to check.
	NoDatabase bool `json:"no_database,omitempty"`
	// LegacyDoltPath/LegacyDoltBytes surface an orphaned Dolt-era
	// storage tree left behind by the Phase 4 SQLite migration (#16) —
	// the current binary never reads from it, but nothing warned it was
	// still consuming disk. One dogfood session found 5.9GB of this
	// across 41 repos before anyone noticed. Empty/zero when none found.
	LegacyDoltPath  string `json:"legacy_dolt_path,omitempty"`
	LegacyDoltBytes int64  `json:"legacy_dolt_bytes,omitempty"`
	// Freshness is nil when we couldn't check (e.g. the embedded DB is
	// locked by the running serve). Scripts should treat a missing
	// field as "unknown", not "up to date".
	Freshness *freshnessInfo `json:"freshness,omitempty"`
}

type runningServeInfo struct {
	PID           int    `json:"pid"`
	HTTPAddr      string `json:"http_addr,omitempty"`
	StartedUnix   int64  `json:"started_unix,omitempty"`
	UptimeSeconds int64  `json:"uptime_seconds,omitempty"`
	Version       string `json:"version,omitempty"`
	// ProjectDir is the directory this serve resolved at startup (via
	// serveProjectDir, fetched over /identity) -- everything it builds,
	// emits, and syncs runs relative to this, not necessarily the
	// caller's own cwd or the true Go module root. #12/#13 winze
	// dispatch: a stale/misconfigured DEFN_DB silently mis-scopes
	// everything with no way to tell short of reading /proc; surfacing
	// it here closes that gap.
	ProjectDir string `json:"project_dir,omitempty"`
}

type versionSkewInfo struct {
	Running string `json:"running"`
	OnDisk  string `json:"on_disk"`
}

type databaseInfo struct {
	Path        string `json:"path"`
	Modules     int    `json:"modules"`
	Definitions int    `json:"definitions"`
}

type freshnessInfo struct {
	UpToDate   bool   `json:"up_to_date"`
	StaleCount int    `json:"stale_count"`
	Sample     string `json:"sample,omitempty"`
}

func cmdStatus(jsonOut bool) {
	r := collectStatus(getDBPath())
	if jsonOut {
		out, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			fatal(err)
		}
		fmt.Println(string(out))
		return
	}
	printStatus(r)
}

// collectStatus gathers the full status report. Doesn't print; the
// caller renders in either human or JSON form.
func collectStatus(dbPath string) statusReport {
	var r statusReport

	if lock := readServeLock(dbPath); lock != nil {
		info := &runningServeInfo{
			PID:         lock.PID,
			HTTPAddr:    lock.HTTPAddr,
			StartedUnix: lock.Started,
		}
		if lock.Started > 0 {
			info.UptimeSeconds = int64(time.Since(time.Unix(lock.Started, 0)).Seconds())
		}
		if lock.HTTPAddr != "" {
			if v := fetchServerVersion(lock.HTTPAddr); v != "" {
				info.Version = v
				if v != mcpserver.Version {
					r.VersionSkew = &versionSkewInfo{Running: v, OnDisk: mcpserver.Version}
				}
			}
			info.ProjectDir = defnIdentityAt(lock.HTTPAddr)
		}
		r.RunningServe = info
	}

	// #16: orphaned Dolt-era data check runs unconditionally for local
	// paths -- pure filesystem check, safe even when a running serve
	// holds the SQLite file locked, and matters most exactly when there's
	// no live database to report on (an orphaned .dolt tree with no
	// meaningful defn.db).
	if !strings.Contains(dbPath, "@") {
		if path, bytes := legacyDoltSize(dbPath); bytes > 0 {
			r.LegacyDoltPath = path
			r.LegacyDoltBytes = bytes
		}
	}

	// Skip DB stats when the flock is held on an embedded path — we
	// can't open it without racing the running serve's SQLite connection.
	embeddedAndLocked := r.RunningServe != nil && !strings.Contains(dbPath, "@")
	if embeddedAndLocked {
		return r
	}

	// A plain status check must not create a database that doesn't exist
	// yet — OpenBackend would otherwise MkdirAll+create defn.db as a side
	// effect of what's supposed to be a read-only query.
	if !strings.Contains(dbPath, "@") {
		if _, err := os.Stat(filepath.Join(dbPath, "defn.db")); os.IsNotExist(err) {
			r.NoDatabase = true
			return r
		}
	}

	db, err := store.OpenBackend(dbPath)
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	mods, _ := db.ListModules()
	defs, _ := db.FindDefinitions("%")
	r.Database = &databaseInfo{
		Path:    dbPath,
		Modules: len(mods), Definitions: len(defs),
	}

	count, sample := countStaleFiles(db, ".", dbPath)
	r.Freshness = &freshnessInfo{
		UpToDate:   count == 0,
		StaleCount: count,
		Sample:     sample,
	}
	return r
}

func printStatus(r statusReport) {
	if r.LegacyDoltBytes > 0 {
		fmt.Fprintf(os.Stderr, "Orphaned Dolt-era data found: %s (%s) — the current binary never reads this. Run 'defn repair' to clear it.\n\n",
			r.LegacyDoltPath, humanSize(r.LegacyDoltBytes))
	}

	if s := r.RunningServe; s != nil {
		fmt.Println("Running serve:")
		fmt.Printf("  pid:        %d\n", s.PID)
		if s.HTTPAddr != "" {
			fmt.Printf("  mcp:        http://%s/sse\n", s.HTTPAddr)
		}
		if s.StartedUnix > 0 {
			uptime := time.Duration(s.UptimeSeconds) * time.Second
			fmt.Printf("  started:    %s ago (%s)\n", uptime,
				time.Unix(s.StartedUnix, 0).Format(time.RFC3339))
		}
		if s.Version != "" {
			if r.VersionSkew != nil {
				fmt.Printf("  version:    %s (on-disk defn: %s)\n", s.Version, r.VersionSkew.OnDisk)
			} else {
				fmt.Printf("  version:    %s\n", s.Version)
			}
		}
		if s.ProjectDir != "" {
			fmt.Printf("  project:    %s\n", s.ProjectDir)
		}
		fmt.Println()
		if r.VersionSkew != nil {
			fmt.Fprintf(os.Stderr,
				"Version skew: running serve is %s but $(which defn) is %s.\n"+
					"  restart 'defn serve' to pick up the new binary.\n\n",
				r.VersionSkew.Running, r.VersionSkew.OnDisk)
		}
	}

	if r.NoDatabase {
		fmt.Fprintln(os.Stderr, "No defn database found (run 'defn ingest .' or 'defn init .' to create one).")
		return
	}

	if r.Database == nil {
		fmt.Fprintln(os.Stderr, "Skipping DB stats (embedded DB is held by the running serve).")
		return
	}

	fmt.Printf("Database: %s\n", r.Database.Path)
	fmt.Printf("%d modules, %d definitions\n", r.Database.Modules, r.Database.Definitions)
	fmt.Fprintln(os.Stderr)

	if r.Freshness == nil {
		return
	}
	switch {
	case r.Freshness.StaleCount == 0:
		fmt.Fprintln(os.Stderr, "Database is up to date")
	case r.Freshness.StaleCount == 1:
		fmt.Fprintf(os.Stderr, "Database may be stale: %s modified since last ingest\n", r.Freshness.Sample)
		fmt.Fprintln(os.Stderr, "  run: defn ingest .")
	default:
		fmt.Fprintf(os.Stderr, "Database may be stale: %d files modified since last ingest (e.g. %s)\n",
			r.Freshness.StaleCount, r.Freshness.Sample)
		fmt.Fprintln(os.Stderr, "  run: defn ingest .")
	}
}

func cmdImpact(name string, jsonOutput bool) {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	// Find the definition.
	d, err := db.GetDefinitionByName(name, "")
	if err != nil {
		fatal(fmt.Errorf("definition %q not found", name))
	}

	impact, err := db.GetImpact(d.ID)
	if err != nil {
		fatal(err)
	}

	if jsonOutput {
		type defRef struct {
			Name       string `json:"name"`
			Kind       string `json:"kind"`
			Receiver   string `json:"receiver,omitempty"`
			SourceFile string `json:"source_file"`
			StartLine  int    `json:"start_line,omitempty"`
			Test       bool   `json:"test,omitempty"`
		}
		toRef := func(d store.Definition) defRef {
			return defRef{Name: d.Name, Kind: d.Kind, Receiver: d.Receiver, SourceFile: d.SourceFile, StartLine: d.StartLine, Test: d.Test}
		}

		blastRadius := "low"
		if impact.TransitiveCount > 20 {
			blastRadius = "high"
		} else if impact.TransitiveCount > 5 {
			blastRadius = "medium"
		}

		callers := make([]defRef, 0, len(impact.DirectCallers))
		for _, c := range impact.DirectCallers {
			callers = append(callers, toRef(c))
		}
		ifaceDispatch := make([]defRef, 0, len(impact.InterfaceDispatchCallers))
		for _, c := range impact.InterfaceDispatchCallers {
			ifaceDispatch = append(ifaceDispatch, toRef(c))
		}
		tests := make([]defRef, 0, len(impact.Tests))
		for _, t := range impact.Tests {
			tests = append(tests, toRef(t))
		}

		result := map[string]any{
			"definition":                 toRef(impact.Definition),
			"module":                     impact.Module,
			"direct_callers":             callers,
			"interface_dispatch_callers": ifaceDispatch,
			"transitive_count":           impact.TransitiveCount,
			"tests":                      tests,
			"uncovered_by":               impact.UncoveredBy,
			"blast_radius":               blastRadius,
		}
		b, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			fatal(err)
		}
		fmt.Println(string(b))
		return
	}

	// Module.pkg.Name (kind)
	parts := strings.Split(impact.Module, "/")
	pkg := parts[len(parts)-1]
	receiver := ""
	if impact.Definition.Receiver != "" {
		receiver = "(" + impact.Definition.Receiver + ") "
	}

	fmt.Printf("%s.%s%s (%s)\n", pkg, receiver, impact.Definition.Name, impact.Definition.Kind)
	fmt.Printf("  module: %s\n", impact.Module)
	fmt.Println()

	// Direct callers.
	fmt.Printf("  direct callers: %d\n", len(impact.DirectCallers))
	for _, c := range impact.DirectCallers {
		marker := "  "
		if c.Test {
			marker = "T "
		}
		recv := ""
		if c.Receiver != "" {
			recv = "(" + c.Receiver + ")."
		}
		fmt.Printf("    %s%s%s\n", marker, recv, c.Name)
	}
	fmt.Println()

	// Transitive impact.
	fmt.Printf("  transitive callers: %d\n", impact.TransitiveCount)
	fmt.Println()

	// Test coverage.
	fmt.Printf("  tests covering this: %d\n", len(impact.Tests))
	for _, t := range impact.Tests {
		fmt.Printf("    %s\n", t.Name)
	}
	if len(impact.Tests) == 0 {
		fmt.Println("    (none — this definition has no test coverage)")
	}
	fmt.Println()

	// Uncovered callers.
	if impact.UncoveredBy > 0 {
		fmt.Printf("  direct callers without test coverage: %d\n", impact.UncoveredBy)
	}
}

func cmdUntested() {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	defs, err := db.GetUntested()
	if err != nil {
		fatal(err)
	}

	if len(defs) == 0 {
		fmt.Fprintln(os.Stderr, "all exported definitions have test coverage.")
		return
	}

	fmt.Fprintf(os.Stderr, "%d exported definitions without direct test coverage:\n\n", len(defs))
	for _, d := range defs {
		recv := ""
		if d.Receiver != "" {
			recv = "(" + d.Receiver + ")."
		}
		fmt.Printf("  %s%s (%s)\n", recv, d.Name, d.Kind)
	}
}

func cmdWatch(modulePath string) {
	fmt.Fprintln(os.Stderr, "watching for changes... (Ctrl+C to stop)")
	absPath, _ := filepath.Abs(modulePath)

	// Simple poll-based watcher: check go.mod mtime every 2 seconds.
	// A proper fsnotify watcher would be better but adds a dependency.
	var lastMod int64
	for {
		info, err := os.Stat(filepath.Join(absPath, "go.mod"))
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		mod := info.ModTime().UnixNano()

		// Also check if any .go file is newer than the database.
		var newestGo int64
		filepath.Walk(absPath, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				if strings.Contains(path, ".defn") || strings.Contains(path, "vendor") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".go") && info.ModTime().UnixNano() > newestGo {
				newestGo = info.ModTime().UnixNano()
			}
			return nil
		})

		if newestGo > lastMod && lastMod > 0 {
			fmt.Fprintf(os.Stderr, "change detected, re-ingesting...\n")
			db, err := store.OpenBackend(getDBPath())
			if err != nil {
				fmt.Fprintf(os.Stderr, "  error: %v\n", err)
			} else {
				pkgs, loadErr := goload.LoadAll(absPath)
				if loadErr != nil {
					fmt.Fprintf(os.Stderr, "  load error: %v\n", loadErr)
				} else if err := ingest.IngestPackages(db, pkgs, absPath); err != nil {
					fmt.Fprintf(os.Stderr, "  ingest error: %v\n", err)
				} else if err := resolve.ResolvePackages(db, pkgs, absPath); err != nil {
					fmt.Fprintf(os.Stderr, "  resolve error: %v\n", err)
				} else {
					fmt.Fprintf(os.Stderr, "  done.\n")
				}
				db.Close()
			}
		}
		lastMod = newestGo
		_ = mod
		time.Sleep(2 * time.Second)
	}
}

func cmdLint() {
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	diags, err := lint.Check(db)
	if err != nil {
		fatal(err)
	}

	if len(diags) == 0 {
		fmt.Fprintln(os.Stderr, "no issues found.")
		return
	}

	for _, d := range diags {
		fmt.Println(d.String())
	}
	os.Exit(1)
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}

// resolveIngestDBPath computes the DB path for cmdIngest/cmdInit.
// Prefers an explicit DEFN_DB unconditionally. Otherwise, the default
// ".defn" is anchored to origCwd (the directory the command was
// actually invoked from) rather than modulePath whenever the two
// differ -- #14: cmdIngest/cmdInit chdir into modulePath before
// resolving an unset DEFN_DB, so the default always landed relative
// to modulePath. Correct when modulePath IS the project root (`defn
// ingest .`, the overwhelming common case), but wrong when modulePath
// is a subtree scoped out of a larger module (`defn ingest corpus`):
// the DB -- and everything serve derives from it downstream (the
// build gate's cmd.Dir, emit's output dir, sync's relative paths) --
// would silently relocate into that subtree instead of staying at the
// real project root.
func resolveIngestDBPath(origCwd, modulePath string) string {
	if p := os.Getenv("DEFN_DB"); p != "" {
		logBackend("using DEFN_DB=" + p)
		return p
	}
	if origCwd != "" && origCwd != modulePath {
		dbPath := filepath.Join(origCwd, ".defn")
		logBackend(fmt.Sprintf("using embedded %s (invoked from a different dir than %s -- DB anchored at the invocation dir, not the target; cd into %s first if that's not what you want)", dbPath, modulePath, modulePath))
		return dbPath
	}
	logBackend("using embedded .defn/")
	return ".defn"
}

// humanSize formats a byte count for display (e.g. "5.9 GiB").
func humanSize(n int64) string {
	const unit = 1024
	if n < 0 {
		return "-" + humanSize(-n)
	}
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n2 := n / unit; n2 >= unit; n2 /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// legacyDoltSize reports the on-disk size of an orphaned Dolt-era
// storage tree at dbPath/defn/.dolt, left behind by the Phase 4
// SQLite migration (#16). The current binary never reads from this
// path. Returns ("", 0) when none is found.
func legacyDoltSize(dbPath string) (string, int64) {
	legacy := filepath.Join(dbPath, "defn", ".dolt")
	info, err := os.Stat(legacy)
	if err != nil || !info.IsDir() {
		return "", 0
	}
	var total int64
	filepath.Walk(legacy, func(_ string, fi os.FileInfo, walkErr error) error {
		if walkErr == nil && !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return legacy, total
}

// previouslyIngested reports whether db has completed an ingest before --
// the line between "first ingest, set the project up" and "re-ingest,
// leave the project's files alone" (see cmdIngest).
func previouslyIngested(db store.Backend) bool {
	prev, err := db.GetMeta("last_ingest")
	return err == nil && prev != ""
}
