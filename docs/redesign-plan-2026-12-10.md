# defn strategic redesign: from "files replacement" to "what grep + the compiler can't tell you"

Date: 2026-12-10. Status: **decided 2026-12-10** (see section 0, which
overrides the sections below where they differ). Supersedes the work
order in `docs/gap-analysis-2026-09-02.md`.

## 0. Decisions (2026-12-10) and the gopls revision

Verified the same day, before deciding:

- gopls v0.24.0 ships an MCP server (`gopls mcp`, stdio; marked
  experimental) with eight tools: `go_workspace`, `go_search` (fuzzy
  symbol search), `go_file_context`, `go_package_api`,
  `go_symbol_references`, `go_rename_symbol`, `go_diagnostics`,
  `go_vulncheck`.
- `go_symbol_references` on `(*SQLiteDB).GetImpact` in this repo
  returned all 17 references, **including the calls through the
  `store.Backend` interface** (`s.backend.GetImpact(...)`), each with
  file, line and source text. That is defn's flagship "grep finds 3 of
  11 callers" claim, answered by the Go team's own tool with no index to
  drift.
- gopls MCP has **no** test selection / "which tests cover X", no
  transitive callers, no coverage check, and nothing passive.
- Claude Code hooks (code.claude.com/docs/en/hooks): PostToolUse can
  return `hookSpecificOutput.additionalContext` (cap 10,000 chars,
  delivered as a system reminder on the next model request); PreToolUse
  can `permissionDecision:"allow"` plus `additionalContext`;
  `permissionDecisionReason` is NOT shown to the model on allow. HTTP
  hooks are supported.

Decisions:

1. **Thesis: gopls for semantics, defn only for what gopls lacks.**
   References, rename, diagnostics and symbol search come from gopls
   MCP. defn narrows to test selection, passive post-edit delivery, and
   the persistent graph (transitive questions).
2. **Cut** every op that overlaps native tools or gopls, behind a
   one-release `DEFN_LEGACY_TOOL=1` flag. Keep test selection, the
   post-edit hook, `apply` if it earns use, the ingest/resolve engine
   (test selection runs on it) and the public `db/` package.
3. **Remove the blocking guard hook everywhere**, including this repo.
4. **Bench budget:** one focused run after the build, **96 runs**,
   shaped as **24 tasks x 4 arms x 1 run**. Arms: native; native + defn
   hook (no gopls); native + gopls MCP; native + gopls MCP + defn hook.
   The no-gopls pair was added the same day: plain native (no gopls) is
   what nearly every Claude Code user runs by default (gopls MCP is
   experimental and opt-in), and projects can reasonably judge gopls not
   worth enabling (stope: mostly JSON/prose lookups, rg already answers
   its Go-symbol ones), so it is the realistic baseline, not a niche. This raises the earlier
   ~72-run budget by 24 runs. Plus the free real-user usage rerun on
   stope/winze/crystal.

   Power check (from prom-opus per-task log cost ratios, SD 0.43 across
   15 tasks): 8 tasks gives a 95% interval of about x0.74-x1.34 and only
   ~31% power to detect a true 20% cut; 24 tasks gives about x0.84-x1.19
   and ~75% power. Task-to-task variance dominates, so the budget goes
   to more tasks, not repeat runs. If the result is inconclusive (the
   interval spans both 0.8 and 1.0), extend with more tasks.

   Metric (maintainer, 2026-12-10: cost/token efficiency was the
   original motivator, with wall-clock speedup and better default
   correctness hoped for alongside it): **cost is the single gating
   metric** (>=20% cheaper than native + gopls MCP). Wall-clock and
   correctness are **guardrails** (must not be meaningfully worse: the
   95% interval must not lie entirely on the worse side) and are
   reported as upside when better. Rationale: one gate avoids two chances
   to pass on noise; wall-clock's per-task SD is 0.62 (~50% power even at
   30 tasks). Correctness at 24 tasks only detects large differences,
   and the report must say so rather than claim a correctness win from a
   small one.
5. **Decision rule (fixed before results):** two paired comparisons,
   each with the same gate: defn hook vs native (no gopls), and gopls +
   defn hook vs gopls. defn ships for a setup only if its arm is **at
   least 20% cheaper** than that setup's baseline (the gate), with
   wall-clock and correctness not meaningfully worse (guardrails, see
   4). Passing one comparison and not the other ships defn only for that
   setup, and the docs say so. Failing both ends defn's MCP/hook
   product: gopls MCP (or plain native) becomes the recommendation;
   `db/` and the CLI stay. The two comparisons are reported separately,
   never pooled.

### 0.1 The library track: defn as Go-code-as-data for programs (winze)

The adoption evidence above is all about an LLM agent choosing defn's
MCP tool over grep. defn has a second kind of user it serves well: a
**program** querying Go code as structured data. winze, an agentic
memory system that stores memories as compilable Go, imports `db/`
in-process (`internal/defndb`, about 10 commands: query, topology,
metabolism, longmemeval, meld) with no server or CLI. Its own dated
measurements (`winze/docs/defn-migration.md`, 2026-08-01..03): one-
entity claim lookup 193 ms -> 0.14 ms after an index fix it pushed
upstream (`7093ab9`); corpus-scoped `Sync` 925 ms vs 2580 ms
whole-module; bulk `LiteralFields` scans were slower than winze's own
go/ast index (875 ms vs 102 ms) until tuned.

None of the panel's causes (training priors, tool choice, the compiler
as oracle, schema tax, agent trust) apply to a programmatic caller, and
gopls offers no persistent queryable store or composite-literal-field
queries. This is where "Go is strict, so code-as-database should pay"
holds.

**Open question (2026-12-10): should winze specialize instead?**
Everything winze's `defndb` (606 lines) calls is syntactic:
`Definitions`, `Pragmas`, `LiteralFields`, `Refs` of kind `embed` and
`constructor` only, plus `Sync`/`StaleFiles`. A one-package corpus
resolves names without go/types. winze uses none of defn's type-
resolved layer (the most expensive and bug-prone part: packages.Load,
resolve, test variants, nested modules) yet pays for it and for defn's
churn. winze previously had its own go/ast index (bulk read 102 ms vs
defn 875 ms) and returned to defn for API reuse once Dolt's link cost
went away, not because its index was worse. Proposed test (one day,
in winze's repo, owner's call): a go/parser backend behind the same
`defndb` API, compared on winze's real commands for cold CLI latency,
write-to-visible latency and full-index time, with byte-identical query
output required. If it wins or ties, winze specializes, and this track
loses its reference customer; that would be evidence that defn's
unique layer (the type-resolved graph) has no current programmatic
demand either.

Until that test runs: treat `db/` + the engine as a product track
independent of the MCP verdict, with winze as the reference customer. Its metrics are winze's: per-write sync latency,
point-query latency, full-ingest time (a 309s ingest is recorded in
winze's notes), and index-equals-files correctness (4.6's oracle
protects winze directly). The MCP decision rule in section 0 does not
govern this track.

**winze's agents should use gopls MCP (measured 2026-12-10).** winze has
two Go-code users. Its runtime code uses defn's `db/` library (above).
The agents that read and edit its memory corpus are the other, and
their core questions are "what cites entity X" and "rename entity X
everywhere": exactly what gopls answers. Cold on the live corpus (95
files, 1.3 MB, 689 entities; earlier "24 MB" figure was wrong):
initialize 2.3 s, references to `TetlockCalibrationFraming` 2.6 s (23
real references across 12 files vs 69 `grep -w` hits), rename preview
0.7 s as an exact diff, diagnostics 1.6 s, peak RSS ~0.7 GB. Caveat:
gopls renames the symbol only; winze's derived names that embed an
entity name (`TripCycle60...ToTetlockCalibrationFraming`) need winze's
own follow-up if they must stay in sync. Recommendation: `claude mcp
add gopls -- gopls mcp` for winze sessions; keep `db/` for the runtime.

## 1. Why a redesign (the evidence, briefly)

A year of use, measured the same day this was written:

| Evidence | Finding |
|---|---|
| Real-project usage (MCP tool calls, all transcripts) | stope 22 calls in 1/6 sessions; winze 21 in 1 session; crystal 27 calls, 85% errors; gemot 1/103 sessions. Heavy use exists only in bench harnesses and defn's own repo, where a guard hook forces it. |
| Benchmarks (`gap-analysis-2026-09-02.md`, prom-opus re-aggregated) | Correctness tied. Cost +28% ($21.28 vs $16.57). Tool-call counts equal (434 vs 430); defn results 1.63x heavier per call. defn cheaper on 3/15 tasks. |
| Refactor corpus (defn's supposed home turf) | 1.62x native cost; 2.18x after "efficiency" fixes: the model spent savings on more exploration. |
| Only real win in the data | Long sessions with forced `expand`: turns 3-10 cost 44% less. Unforced adoption of `expand`/`context`: 0.7%. |
| stope transcript forensics | ~70% of Bash "Go" work was string search over prose/logs/JSON (grep is right). For the ~640 symbol-shaped lookups defn should have won, the agent chose grep because defn was **slow, down, or wrong**: a 120s write, ~6h of connect failures, an index that was 98% a stale `.venv.retired` copy, 10-min reloads per outside edit. Every defn read that succeeded was praised. |
| winze (memory files) | Edits failed project-wide for weeks (symlink path bug); a var edit re-emitted a 291-line diff. Its standing rule is now "Read+Edit+sync". |

Panel conclusions (four independent lenses agreed):

1. **Reliability broke trust, and one failure is enough.** An agent that
   sees one stale answer or one 2-minute write re-verifies everything
   with grep afterwards and stops using defn.
2. **Go's strictness strengthens the native baseline more than defn.**
   `go build` is a sub-second, exact oracle for every broken reference;
   grep is unusually precise in Go (no overloading, package-qualified
   names, gofmt). In Go, the compiler is already the semantic database.
3. **The cost gap is mostly structural.** Same number of turns,
   heavier results (definitions vs lines), and Bash already batches
   (`sed -i` across files, `go build && go test` in one call).
4. **The interface undermines itself:** unrequested payloads (starter
   bundle, Related footers), dedup stubs that withhold content after
   compaction, errors with no recovery hint, a ~50-op surface that is
   forgotten after compaction, and coercion (the guard measured +154%).

## 2. The thesis

Stop competing with Read, Grep, and Edit. Become the thing they cannot
give the agent:

- **Blast radius through interface dispatch.** grep finds 3 of 11
  callers of gin's `WriteHeader`; the other 8 are dispatch.
- **Which tests to run** for a change, and whether a behavior is
  covered at all.
- **Every use site across many packages**, scoped by the type graph.
- **Whole-graph refactors** (rename, move) that are all-or-nothing.

And deliver as much of it as possible **passively**, attached to the
verbs the agent already uses, so it needs no decision to adopt. The
model is Aider's repo map, which is used because it is injected.

Success means the product rule in `CLAUDE.md`: meaningfully cheaper
than not using defn, measured against real native Claude Code.

## 3. Principles for every change

1. **Reliability before features.** Never stale, never slow, never down.
   A wrong answer costs more than ten right ones save.
2. **Answer only what grep + `go build` can't answer cheaply.** If
   native does it in one familiar call, defn doesn't offer it.
3. **Speak `file:line`.** Compiler errors, test failures, diffs, and
   the user all address code by file:line, so every output does too.
4. **Line-sized results by default.** Whole bodies only on request.
5. **Return exactly what was asked.** No unrequested context, no
   refusals, no stubs in place of content.
6. **Attract, don't coerce.** No blocking hooks; no all-caps "NOT".
7. **Every phase has a measured gate and a kill criterion.**

## 4. Plan

### Phase 0: Trust floor (week 1)

Goal: in the sessions that do call defn, zero infrastructure failures
and zero wrong answers.

Already shipped (2026-12-10, `ca8e9a9`..`8882e4a`): incremental watcher
(no full reload per outside edit), parse-time source bytes (no garbled
bodies), broken packages keep their defs, gitignored nested modules
skipped, migration progress message, real version string, untracked
files indexed at startup, heal-order race fixed, re-ingest stops
writing user files.

Shipped later the same day (`33720ae`..`55ef7df`):

- **False reference edges fixed** (found while building test
  selection): every standard-library call whose name matched a project
  def (`os.ReadFile` → some `(FS).ReadFile`, `strings.Index` → a project
  `Index`) was recorded as a call to it, inflating callers/impact and
  test selection everywhere. On this repo, `defn tests --for
  containsWord` went from 11 packages to 1 after re-ingest. **Every
  existing index needs a full re-ingest to drop the stale edges.**
- 0.1 and 0.2: starter bundle, dedup stubs and circuit breaker are
  default-off (`DEFN_ENABLE` to opt in).
- 0.8 superseded by decision 3: `defn init` installs no guard; the
  installed CLAUDE.md section is ~10 lines.
- 1.1 and 1.2: `defn tests` CLI and the `defn tests --hook` PostToolUse
  hook (read-only, ~170 ms cold, 800 B cap, silent when nothing to say,
  no repeats). `init` installs it; re-ingest migrates existing defn hook
  installs. It opens the DB read-only rather than talking to the serve
  (1.4 not needed at this latency).
- Emit no longer resurrects project files deleted from the live tree.

Remaining:

| # | Change | Why |
|---|---|---|
| 0.1 | Starter bundle off by default; fix `.last-question` being read across sessions/subagents | It attached another session's prompt-derived bundle to an unrelated subagent answer (observed live during the panel review). Leaks prompts and teaches "filter defn's output". |
| 0.2 | Dedup never withholds: serve content plus a one-line "unchanged since call #N" note; remove the per-turn read circuit breaker | After compaction or in a subagent, "already read" is false and the agent has no body. Read never refuses. |
| 0.3 | Plain `read` returns the body (no silent outline downgrade) | Costs a second round trip; Read returns what was asked. |
| 0.4 | Not-found errors list fuzzy matches and receiver syntax; first error per op includes that op's help inline | Bare "not found" looks like a broken tool; likely a large share of the 17-46% bench error rates and crystal's 85%. |
| 0.5 | MCP `initialize` answers immediately; all indexing is async and never blocks connect | stope hit 30s CONNECT_TIMEOUT repeatedly. |
| 0.6 | Per-op latency budget: any op over 2s returns what it has plus a progress note, never blocks for minutes | One 120s `replace-hunk` ended defn writes for the whole stope session. |
| 0.7 | Index-equals-files oracle in the mutation fuzzer (see 4.6) | The current oracle only checks "still builds", so it can't see drift or stale edges: the bug classes that broke trust. |
| 0.8 | Guard hook becomes advisory (allow, plus one suggestion line) in the template `defn init` installs; drop "NOT Read/Bash/Grep/Edit" from the tool description | Measured +154% with the guard on; it removes the cheap fallback. |

Gate to Phase 1: fuzz oracle green on `main`; a fresh stope-scale
ingest connects in under 1s; no op over 2s in a replayed stope session;
error rate under 3% in a 50-call scripted smoke session.

### Phase 1: Passive delivery (weeks 2-3)

Goal: the agent gets defn's unique information without calling defn.

| # | Change | Details |
|---|---|---|
| 1.1 | PostToolUse hook on Edit/Write/MultiEdit of `.go` | Re-syncs the file (~10ms per-file path) and, **only when non-trivial**, returns a short `additionalContext` (Claude Code hook feature; confirm the exact field against current hook docs before building): interface-dispatch callers that the edit's signature or behavior affects, and a ready-to-run `go test ./pkg -run '^(TestA\|TestB)$'` line. Silent when there is nothing grep or the compiler wouldn't already show. Hard budget: 400 bytes, 300ms. |
| 1.2 | Test selection as the headline feature | "Tests covering the defs changed in this working tree" via `git diff` + the graph, as both a hook output and a CLI (`defn tests --changed`). Wall-clock is half the product rule; running 4 tests instead of `go test ./...` is the clearest native-can't-do-this win on large repos. |
| 1.3 | Stop-hook / pre-commit summary (opt-in) | Changed defs with no test coverage, and dispatch callers of changed interfaces not touched by the diff. |
| 1.4 | Warm serve for hooks | Hooks talk to the already-running serve (HTTP mode exists, see the auto-sharing architecture) rather than opening the DB, so they stay under budget. |

Gate to Phase 2: in a 10-task internal A/B (passive hooks on vs off,
native tools otherwise identical), hooks fire on fewer than 30% of
edits, add under 2% to session tokens, and test wall-clock drops on at
least the large-repo tasks. If the hooks add cost with no
behavior change, cut them back before going further.

### Phase 2: Small surface (weeks 3-4)

**Shipped 2026-12-10 (`687c4fb`):** the default surface is two tools,
`impact(name, format?)` and `tests(name? | changed?, run?)`, 999 bytes
on the wire against 6,296 for the legacy `code` tool. `go_refs`,
`go_rename` and search are left to gopls and native tools. `go_move` is
not built (today's `move` refuses defs with outside callers). `apply`
stays legacy-only (maintainer decision: native Edit covers multi-edit
changes, and `tests run:true` gives the post-edit check); the bench will
not measure it. `DEFN_LEGACY_TOOL=1` restores the `code` tool for one
release.

Goal: the remaining on-demand tools are few, obvious, typed, and each
beats grep + Read on the first call.

Replace the single 50-op `code` tool with about five tools, each with
three or four typed, described params:

| Tool | Does | Replaces |
|---|---|---|
| `go_refs(name)` | Callers and use sites (file:line, enclosing func, source line), dispatch-aware, grouped by package, uncapped. The `impact format:"callsites"` shipped 2026-12-10 is the seed. | `impact`, `traverse`, `search` for symbols, `grep -rn 'Foo('` |
| `go_tests(name \| changed:true, run?)` | Which tests cover X; optionally run exactly those | `test`, `test-coverage`, `untested` |
| `go_rename(old, new)` | Graph-exact rename across packages, builds before returning | `rename`, `rename-param` |
| `go_move(name, to_pkg)` | Move a def and fix every import site (today's `move` does NOT rewrite call sites; since 2026-12-10 it refuses a def with callers outside the target, so this needs building) | `move` |
| ~~`go_apply(ops)`~~ (dropped from the default, maintainer 2026-12-10; legacy-only, untested by the bench) | Atomic multi-def change, one build | `apply` |

Reading, searching text, and ordinary edits are left to native Read,
Grep, and Edit. Everything else (`context`, `explain`, `expand`,
`outline`, `slice`, `plan-*`, `simulate`, projection ops, `query`,
`overview`, narratives) moves behind one opt-in `defn_advanced` tool,
off by default, and is deleted if Phase 3 shows no use.

Compatibility: keep the old `code` tool behind `DEFN_LEGACY_TOOL=1` for
one release with a deprecation note. Do not touch the public `db/`
package (see `CLAUDE.md` conventions). The installed CLAUDE.md section
shrinks to about 10 lines: what the five tools answer that grep can't,
nothing about avoiding native tools, no warnings about defn
overwriting work.

Gate to Phase 3: tool description plus schemas under 1 KB total; every
tool's error path tested with a fuzzy-match hint.

### Phase 3: Measure and decide (weeks 4-6)

Every paid run needs explicit approval (standing rule); this section
says what to ask for.

**Corpora.** Pick tasks where structure is the bottleneck, plus a
control:

1. Target corpus (about 15 tasks): interface-heavy refactors,
   multi-package signature changes, "fix this and run the right tests"
   on a large repo (Prometheus, Kubernetes-scale module, etcd).
2. Control corpus: the existing 15-task prom-opus set, to prove passive
   defn adds no cost where it can't help.

**Arms.** Native Claude Code (no defn, real baseline), defn passive
only (Phase 1 hooks), defn passive + small surface (Phases 1+2).
Three runs per task (one run gave a 0.98-1.66 bootstrap interval last
time, too wide to decide anything).

**Metrics.** Weighted session cost (tokens at real prices + wall-clock),
correctness, test-run wall-clock, and adoption: share of eligible
moments (symbol-shaped lookups, multi-package edits) where the agent
used defn unforced.

**Real-user check.** Rerun `/tmp/defn-usage.py` (keep a copy in
`bench/`) on stope, winze, and crystal after a month on the new
version. Target: defn used in at least half of Go sessions, error rate
under 3%, unprompted.

**Decision rule.**

- Win: passive + small surface is at least 20% cheaper (cost or
  wall-clock) on the target corpus with correctness at least equal,
  and within 3% of native on the control. Ship as the product; delete
  the legacy tool.
- Partial: 5-20% on target only. Keep passive hooks and `go_refs`/
  `go_tests`, drop the rest, re-measure after one iteration.
- Lose: under 5%, or any correctness regression. Stop the MCP product.
  Keep `db/` (external consumers) and the CLI as a library and
  analysis tool, and write up the findings.

### 4.6 Correctness program (runs alongside, owner: whoever is on Phase 0)

From the formal-methods review: the useful idea from recent Lean work
(FormalGen) is a cheap, exact check in front of expensive mistakes. For
defn, written in Go, not Lean:

1. **Index-equals-files oracle** (2-3 days). After each op in
   `runMutationSequence` (`internal/mcp/mutation_fuzz_test.go`): emit,
   re-ingest into a fresh DB, diff defs, bodies, and the ref set against
   the live DB; for rename, assert every old-name ref points at the new
   def. Validate by running it at the parents of the last ~10
   drift/stale-edge/emit fix commits. Success: catches at least 5 that
   the build-only oracle missed, zero false positives on `main`. Fail
   (2 or fewer): drop it.
2. **Lens laws as fuzz properties** (2 days). GetPut, PutGet, and
   idempotence for `replace-hunk`, `insert-precondition`,
   `wrap-in-defer` over the existing `fuzzgen` generator. An optional
   ~200-line Lean model of `replace-hunk` is only worth it if it pins
   down a precondition the docs get wrong. (Moot for any op Phase 2
   removes.)

## 5. What gets cut

| Cut | Evidence |
|---|---|
| Starter bundle (default on) | Cross-session prompt leak; noise the model learns to ignore (#209). |
| `context` / `explain` synthesis | 0.7% adoption; stope: "a server-side synthesis is a second opinion I can't see the sources of". |
| Read-shaped ops competing with Read (`read`, `outline`, `read-file`, `expand`, `slice`) | 77% of calls are read-shaped and native Read already wins them; defn results are 1.63x heavier. |
| Dedup stubs, circuit breaker, outline downgrade | Each is a non-answer the agent must route around. |
| Blocking guard hook | +154% measured; coercion, not attraction. |
| 6 KB CLAUDE.md section with conflicting "single biggest lever" claims | Replaced by ~10 lines. |

Kept: the ingest/resolve/store core, the reference graph, `db/`,
rename/move/apply write paths, the watcher and freshness machinery, and
the CLI.

## 6. Risks

| Risk | Mitigation |
|---|---|
| Passive hooks add tokens on every edit | Fire only on non-trivial results; 400-byte budget; measured in the Phase 1 gate. |
| gopls MCP (Go team) subsumes `go_refs` | Differentiate on test selection, persistent cross-session index, and multi-package refactors; if gopls covers those too, that is a Lose signal, not a reason to keep going. |
| Hook latency on large repos | Warm serve over HTTP; hard 300ms budget, skip silently on timeout. |
| Removing ops breaks existing users' habits | One-release legacy flag; tell stope/winze via dispatch with the migration note. |
| Many projects won't enable gopls (2026-12-10: stope judged ~2 GB per session not worth what gopls adds for a mostly JSON/prose workload where rg already answers its Go lookups) | Resolved: plain native without gopls is its own baseline arm (decisions 4 and 5), as the default setup most users run. |
| Bench noise hides a real effect | Three runs per task, bootstrap intervals reported, decision rule fixed before the runs. |

## 7. Decisions needed from the maintainer

1. Accept the thesis (stop competing with Read/Grep/Edit).
2. Approve cutting the ops and features listed in section 5, behind a
   one-release legacy flag.
3. Approve making the guard hook advisory, including in this repo.
4. Budget for Phase 3 paid runs: about 15 + 15 tasks x 3 arms x 3 runs.
5. Agree the decision rule in Phase 3 before any results exist.
