# Test-selection replays (2026-12-11)

Free, offline checks of defn's test selection: no model calls. They measure
whether the tests named after a change are the right ones. Agent behavior
and session cost are outside their scope.

## 1. Real bug fixes (`replay.py`, `summarize.py`)

30 Multi-SWE-bench Go tasks (cli, grpc-go, go-zero). Index the base commit,
apply the gold fix, ask `defn tests`. Gold = tests the fix makes pass that
already existed at the base commit (24 tasks have some).

| Selector | Mean recall | All gold found | Median tests |
|---|---|---|---|
| Changed packages' tests ("package rule") | 1.00 | 23/24 | 20 |
| defn graph reach (before this change) | 0.51 | 5/24 | 16.5 |
| Package rule + defn reach | 1.00 | 23/24 | |

defn alone misses most: real fixes often add new functions the index has
never seen, and fixed_tests is inflated toward whole packages (a test patch
calling a not-yet-written function breaks its package's build). defn never
found a needed test the package rule missed.

## 2. Injected cross-package breaks (`crosspkg.py`, `xp_summary.py`)

60 behavior-changing edits that still compile (flip a comparison or a
returned bool) in functions with callers in other packages: 20 in go-zero,
20 in gh-cli, 20 more in widely used gh-cli functions with no cap on
dependents. Ground truth = tests in every dependent package that pass at
baseline and fail after the edit. 48 edits were caught by some test; 28
broke tests in other packages.

| Selector | Detects the break | Finds every failing test | Mean recall | Median tests |
|---|---|---|---|---|
| Package rule | 37/48 | 20/48 | 0.53 | 9.5 |
| Package + caller packages via `gopls references` | 48/48 | 40/48 | 0.91 | 28.5 |
| defn graph reach | 48/48 | 47/48 | 0.99 | 6 |
| All dependent packages | | | | 186 |

defn's edge is breakage that travels through callers of callers: e.g.
`Client.RESTWithNext` broke 47 tests, defn found 47, the gopls caller rule 4.
Caveat: edits were drawn only from functions with cross-package callers,
the setup most favorable to a reference graph.

## Consequence

The two rules fail in opposite places, so `testsel.Select` now returns the
changed packages' tests plus graph reach (`AddPackageTests`). On both
replays the union is the best or tied-best selector.

## 3. Did recorded agent sessions ship regressions? (`agent_regress.py`)

The literature review's kill test for a post-edit test check: if agents
rarely break existing tests, there is nothing for the check to catch.
Each of 33 recorded native-tools sessions (two runs of 15 Prometheus tasks,
one run of 3 etcd tasks) had its patch rebuilt by replaying its Edit and
Write calls on the base commit. 31 changed Go code. Ran every test in every package
depending on what they changed (median 375 tests per run), at the base
commit, with the official fix, and with the agent's patch.

Result: **0 real regressions in 31 runs.** The single failure,
`cmd/prometheus` TestAutoReloadConfig_ValidToInvalidToValid on
prometheus-12024, appeared only with an agent's patch. Rerun five times at
base and five times with the patch, it passed every time, so it is flaky. Neither selection would have run it anyway.

Patch fidelity, checked by hand for the first 8 runs: shell-side writes
were /tmp scratch programs or reverted experiments, except one appended
new test (a new test can't be a regression here); edits that failed to
replay had also failed in the original session, or wrote outside the repo.
defn-arm sessions are not replayed (their edits went through the `code`
tool, so only the bench box's final workdir had them).

Verdict: on this corpus, capable agents do not ship test-visible
regressions, so a post-edit "run these tests" check has nothing to catch.
The selection rule is better than before, but it is not a reason for an
agent to use defn.

Raw results: `results-2026-12-11/`.
