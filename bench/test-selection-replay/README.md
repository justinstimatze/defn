# Test-selection replays (2026-12-11)

Free, offline checks of defn's test selection: no model calls. They measure
whether the tests named after a change are the right ones, not whether an
agent runs them or whether sessions get cheaper.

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

## Open

- `agent_regress.py`: do recorded agent sessions (prometheus, etcd) ship
  regressions, and would this selection have caught them?
- Delivery: a per-edit note is a nudge, and defn's past nudges were followed
  0/7 and 0/19 times. A Stop hook that runs the selection itself and blocks
  only on failure needs no compliance; measure that, not the note.

Raw results: `results-2026-12-11/`.
