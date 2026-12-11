# defn retrospective (December 2026)

defn is archived. This is the record of what it was, what was measured, and
why it stops here, so the next person with the same idea can start from the
results instead of from the pitch.

## What defn was

A Go code index in SQLite: every function, method, type and constant is a
row, every call, reference and interface implementation an edge, built with
`go/types`. Files and the database stayed in sync, losslessly, in both
directions. It shipped as an MCP server for coding agents (one `code` tool
with about 45 operations, later two small `impact` and `tests` tools), a
CLI, and a public Go library (`db/`).

The bet: an agent that queries a call graph will be cheaper and more correct
than one that greps and reads files.

## What was measured

From March to December 2026, 745 commits, measured against Claude Code with
its normal file tools ("files mode") as the baseline.

- **Single questions, yes.** One `impact` call answers "what breaks if I
  change this" (callers through interface dispatch, transitive reach, tests)
  where grep needs several calls and still misses callers. That result held
  throughout.
- **Whole sessions, no.** On real bug-fix tasks the defn arm was never
  meaningfully cheaper. Pooled over two independent runs of a 15-task
  Prometheus corpus (Opus), correctness was tied (F1 0.780 vs 0.782) and
  defn cost about 24% more per task. Early "defn wins" results came from
  small or self-built benches and did not replicate (twice).
- **Agents did not use the graph.** About 77% of session calls are reads,
  and the operations built to consolidate them (`context`, `expand`) saw
  under 1% adoption. In-band nudges toward them were followed 0 of 7 and
  0 of 19 times. Across a 14-day audit of every project on the machine, the
  `code` tool was 0.03% of tool calls where it was installed but not
  enforced.
- **The schema itself cost money.** The tool description was a measurable
  share of the cost gap (roughly 29% on Prometheus, 36% on etcd), fixed by a
  lean description, which narrowed the gap but did not close it.

Details: `docs/gap-analysis-2026-09-02.md`, `docs/lessons-learned.md`,
`docs/redesign-plan-2026-12-10.md`, `bench/*/RESULTS.md`.

## Why the early wins didn't last

- Prompt caching made re-reading files cheap, so the cost a graph saves
  (fewer bytes read) shrank, while the cost it adds (round trips, schema,
  unfamiliar tools) did not.
- Round-trip count, not bytes per call, drives session cost. A graph tool
  that needs a follow-up read is a loss.
- Models are trained on files, grep and edits. A new tool has to beat that
  prior by a wide margin to get picked, and it never did.
- The useful parts of a Go call graph already ship in standard tooling:
  gopls (references, call hierarchy, implementations), `govulncheck`
  (reachability), `deadcode`, and coverage profiles.

## The last experiments (December 2026)

The final redesign narrowed defn to the one thing agents cannot do cheaply:
name the tests a change can break. Three free offline replays tested it
(`bench/test-selection-replay/README.md`).

1. **Real bug fixes** (24 Multi-SWE-bench Go tasks): running the changed
   packages' tests found every needed test; defn's graph alone found half,
   because fixes add code the index has never seen.
2. **Injected cross-package breaks** (48 caught mutations in gh-cli and
   go-zero): the graph found every failing test in 47 of 48 at a median of
   6 tests; the changed package alone 20 of 48; gopls caller packages 40 of
   48. Combining package tests with graph reach was best on both replays and
   is what `defn tests` now does.
3. **Do agents ship regressions at all?** 31 recorded native-tools patches
   (Prometheus, etcd), every dependent package's tests run at base, with the
   official fix, and with the agent's patch: **zero real regressions**. The
   one failure was a flaky test.

So the selection works, and there is nothing for it to catch: capable agents
already do not break existing tests on these tasks.

## Directions ruled out

- **Agent tool for cheaper sessions:** measured repeatedly, never cheaper.
- **Post-edit regression check for agents:** works, but agents don't
  regress (replay 3).
- **`db/` as code-as-data for programs:** its one user, winze, replaced it
  with `go/ast` in July 2026 ("the database was buying nothing the parser
  doesn't give"). No other importer is known.
- **Generating Go training tasks (SWE-smith for Go):** already covered by
  SWE-smith's Go dataset, SWE-rebench V2 and Multi-SWE-RL; a coverage
  profile answers "which functions do tests reach" better than a static
  graph.

## Still open, if anyone revisits

- **A graph over history:** how callers and reach change across commits.
  No standard tool keeps this.
- **A graph across repositories:** who calls a library across many separate
  repos, without a Sourcegraph-scale setup. Library maintainers deciding
  whether a change breaks users have this need.
- **Cross-package test selection as a plain `go test` helper** for humans
  and CI, with no MCP server or database. Replay 2 is its evidence; nobody
  has measured whether people want it.

## State at archive

- Last release line: v0.26.x. `go install` keeps working; the repo is
  read-only.
- `db/` stays in place for anyone pinned to it; it gets no further changes.
- Bench harnesses and raw results stay in `bench/` for reproduction.
