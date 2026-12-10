# defn — Claude Code Instructions

## Product rule — beat native significantly, parity is only the floor

**Every defn feature must be meaningfully cheaper than not-using-defn** on
total weighted session cost (tokens + wall-clock) — matching native is not
good enough to ship, it's the minimum bar below which a feature is a
regression. Measure vs the *real* native baseline (AST splice + `go build .`,
not `go build ./...`), not vs defn-on-defn benches. Perf work is judged by
real-workload numbers, not synthetic sweep curves — ask winze (or another
external user) to run their shape before claiming a win.

Standing finding (v8-v10 bench, 15-task Prometheus corpus): ~77% of a
session's calls are read-shaped, and `context`/`expand` — built to
consolidate those reads — see ~0.7% adoption. Reactive in-band nudges
toward them are a confirmed dead lever (0/7 and 0/19 observed
follow-through, measured twice). Full root-cause history, fix commits,
and a live open question about the starter-bundle's actual downstream
effect: see `docs/lessons-learned.md`.

Current state of the gap and the ranked work order to close it:
`docs/gap-analysis-2026-09-02.md` (pooled verdict: correctness tied,
cost +24%). The schema tax is measured (~29% of the gap on prom-opus,
~36% on etcd-multifile-v2 — the prom-opus figure corrected 2026-09-09;
the doc previously said ~87%, using a wrong assumed Opus cache-read
price later found to be 3x too high against real billing data) AND the
fix has shipped and is now the default: the lean `code` tool
description (1,144 B vs the legacy 8,950 B) is used unless
`DEFN_STRIP=lean-tool-desc` reverts to the legacy one.
The "Handoff" section at the end of `docs/lessons-learned.md` carries
the checkbox TODO list — pick up there.

## Code Navigation and Editing

**The database is authoritative. Files are an I/O projection.** For Go code, use the `code` MCP tool — not Edit/Write/Read. Edit/Write are for non-Go files (YAML, JSON, Markdown, shell scripts).

```
code(op: "read", name: "handleEdit")           -- full source by name
code(op: "read", name: "server.go:272")        -- or by file:line
code(op: "outline", name: "handleEdit")        -- compact projection: sig+doc+refs+flow, no body
code(op: "slice", name: "handleEdit", slice: "error-branch") -- verbatim AST-role slice
code(op: "insert-precondition", name: "F", condition: "x < 0", ret: "return err") -- byte-exact PUTGET; name optional if the DB has one non-test function
code(op: "replace-slice", name: "F", slice: "return", index: 1, new: "return nil") -- byte-exact PUTGET
code(op: "replace-hunk", name: "F", old: "x := 1\n", new: "x := 42\n", index: 0) -- byte-exact PUTGET; content-addressed hunk; index required only when `old` occurs >1x
code(op: "wrap-in-defer", name: "F", stmt_index: 1, defer_body: "cleanup()") -- byte-exact PUTGET
code(op: "rename-param", name: "F", old_param: "x", new_param: "n") -- ≡_gofmt PUTGET
code(op: "add-import", import_path: "errors", file: "pkg/f.go", alias: "") -- goimports-canonical grouping
code(op: "impact", name: "Render")             -- blast radius + test coverage
code(op: "edit", name: "Foo", new_body: "...") -- edit, auto-emit + build
code(op: "search", pattern: "%Auth%")          -- name pattern (% wildcard)
code(op: "search", pattern: "authentication")  -- body text search
code(op: "test", name: "Render")               -- run affected tests only
code(op: "sync")                               -- re-ingest after file edits
code(op: "sync", file: "pkg/foo.go")           -- fast single-file sync (~10ms)
code(op: "emit", out: "/tmp/out")              -- emit the tree (works while serve holds the DB)
code(op: "apply", operations: [                -- BATCH multiple ops in one call, atomic, one emit+build
  {op: "rename-param", name: "F", old_param: "data", new_param: "payload"},
  {op: "wrap-in-defer", name: "F", defer_body: "cleanup()"},
  {op: "insert-precondition", name: "F", condition: "err != nil", ret: "return err"}])
```

**Batch when you can.** `apply` accepts create/edit/delete/rename PLUS all 6 projection ops. Prefer one `apply` over N sequential calls: same file gets emitted+built once instead of N times, and any error rolls back the whole batch atomically.

All ops: read, read-and-verify, outline, slice, insert-precondition, replace-slice, replace-hunk, wrap-in-defer, rename-param, add-import, search, impact, explain, context, similar, untested, edit, insert, create, delete, retarget-field-value, rename, move, test, apply, query, find, sync, test-coverage, batch-impact, simulate, file-defs, validate-plan, pragmas, literals, traverse, emit, gc, resummarize, plan-dsl, plan-sexpr, plan, overview, methods, patch, expand, read-file. (Dolt-era git-semantics ops — branch/checkout/merge/commit/status/conflicts/resolve/merge-abort/diff/diff-defs/history — were removed in the v0.27 SQLite migration; use git worktrees + `sync` instead.)

**Why defn, not Edit/Write:** `edit` updates one row and emits one file (no full-package reparse); `rename` updates every reference in one call (Edit would be 20+ fragile calls); `move` moves a def between packages (it does not rewrite call sites, so it refuses a def used outside the target package); `apply` batches atomically; the refs table stays consistent on every `code` edit, but goes stale after Edit/Write until a sync. Rule of thumb: changing a function body/signature/name → `code`. Editing `go.mod`, YAML, Markdown, or a template → Edit/Write.

## Build & Test

```bash
go build ./cmd/defn
go test ./... -count=1
go run ./cmd/defn-test    # integration tests against real Go projects (clones from GitHub)
```

Go 1.26+ required. Perf-measurement CLI (`measure-rename`/`measure-edit`), emit-scoping internals, storage schema detail, and design-decision history all live in `docs/lessons-learned.md` — read on demand, not every session.

## Self-Hosting Round-Trip

```bash
defn ingest . && defn emit /tmp/out && cd /tmp/out && go build ./cmd/defn/
```

## Architecture

```
cmd/defn/           CLI. init, ingest, emit, serve, impact, untested, lint, query.
cmd/defn-test/      Integration tests against chi, mux, gin, toml.
cmd/defn-bench/     Token/tool-call benchmark (files vs defn).
db/                 PUBLIC Go library API (github.com/justinstimatze/defn/db). External consumers import this directly -- see the warning below before touching it.
internal/store/     SQLite storage (modernc.org/sqlite, pure Go). Definitions, bodies, references, imports, modules.
internal/ingest/    Parses Go via go/ast + go/types. Stores definitions, imports, embeds, tests.
internal/resolve/   Reference graph via go/types (test packages included, receiver-qualified lookups).
internal/emit/      Writes .go files from database (single file per package, goimports required).
internal/lint/      Emit → golangci-lint → remap diagnostics to definitions.
internal/goload/    Shared Go package loading utilities.
internal/mcp/       MCP server — single `code` tool with op dispatch (DCL pattern).
testdata/           Test fixtures.
```

## Conventions

- **`db/` is a public API, not an internal package — never delete or move it without a replacement + deprecation path.** It's the only importable Go library surface defn ships (everything else public-facing is `internal/` or the CLI); providing that library surface is part of the product, not incidental. A repo-local grep for importers proves nothing about external consumers and is NOT sufficient justification for deleting or moving anything under `db/` — this was gotten wrong once already (v0.26.2 shipped without `db/`, breaking an external consumer's build within the hour; see the `db: restore the public db/ package` commit). Before touching `db/`: check its own git history/doc comments for what it's actually coupled to (not assumptions from an unrelated cleanup pass), and if in doubt, ask rather than delete.
- **All comments are preserved** on round-trip — doc comments, inline comments, and comments between statements. The database is a lossless representation of the source.
- All Go dependencies MIT, BSD-2, or Apache 2.0 licensed.
- `internal/store/schema_sqlite.sql` is the schema source of truth (embedded via `//go:embed`).
- `internal/store/` must not import other internal packages.
- `.defn/` directory gitignored by `defn init`.

<!-- defn:begin -->
## Go code: use defn, not Read/Bash/Grep/Edit

This project is indexed in defn (`.defn/`). For any `.go` file, use the `code` MCP tool — **not** Read, Bash, Grep, or Edit. Those built-ins are reserved for non-Go files (yaml, json, md, sh, `go.mod`, Dockerfile).

**No longer enforced (2026-12-10).** The blocking guard (`hooks/defn-go-guard.sh`) was removed from this repo's settings per the redesign decisions (`docs/redesign-plan-2026-12-10.md`, decision 3: measured +154% cost with it on). This section is now a convention for dogfooding. A PostToolUse hook (`defn tests --hook`) names the tests that reach any `.go` edit made with native Edit/Write.

**Do not `ls` and `Read` files by hand.** Start any Go task with `code(op:"overview")` to see the project shape, then drill in with `search` / `outline` / `impact`.

**Reach for `outline` before `read`.** `outline` returns the signature, doc, refs, and control-flow of a def — 5-10× smaller than the full body. It's enough to answer almost every "what does X do / how does Y work / where does Z fit" question. Only escalate to `read` (full body) when you're about to edit the def, or when outline was genuinely insufficient. Note this has a real cost, not a free one: a bare `read` on a large/complex def returns the outline rather than the body (by design — most reads in a session are exploratory, not edit-bound), and getting the actual body then takes a second call. If you already know from context that you're about to edit, pass `full:true` on the first call to skip that round-trip. If you don't add it, asking again with a second plain `read` of the same def also now serves the full body directly — a repeat ask for the same def is itself a strong enough signal — but that's still one extra call, not a free one. Separately, `mode:"summary"` returns a cached AI-generated one-line paraphrase instead of code, when one exists — this is an explicit choice you opt into, never a silent substitute for a body you asked for; the outline-downgrade note mentions it when a fresh one is actually available.

### By intent

- **Discover ("how does X work in this codebase")**: `code(op:"context", question:"...")` — server-side bundle: top-N relevant defs outlined + refs graph + Sonnet synthesis, all in ONE round-trip. Prefer this over 10-40 sequential search/read/impact calls when starting exploration. This is the single biggest lever for turn-1 discovery cost. Repeat questions dedup on exact text match (session-scoped) — reuse the same wording for a repeat ask on the same topic (e.g. always `question:"read op auto-downgrade threshold"`, not restated conversationally each time) rather than rephrasing, which misses the cache and pays full cost again.
- **Explore individual defs**: `code(op:"overview")`, `code(op:"outline", name:"F")`, `code(op:"search", pattern:"...")`, `code(op:"impact", name:"F")`. Use when you know which def matters. For open-ended "how does X work" reach for context first.
- **Ask a specific question about a known def**: `code(op:"explain", name:"F", question:"how does F handle X")` — defn hands the source to a Sonnet co-processor and returns a synthesized paragraph answer with provenance. Accepts `names:["A","B"]` for multi-def scope. Requires `ANTHROPIC_API_KEY` on the serve. Cached persistently (question text + code hash) — reuse the exact same wording across sessions to hit it, not just within one.
- **Saturate context in one call**: `code(op:"expand", name:"F", include:["outline","callers"])` — one round-trip instead of read → impact → read. Prefer `expand` over multiple sequential `code` calls whenever you'd otherwise chain them. **Have several targets in mind at once? Use `names:["A","B","C"]` instead of one `expand` per name** — round-trip *count* within a turn is the dominant session cost driver, not per-call size. Unresolvable names are skipped with a note rather than failing the whole call.
- **Read the full body**: `code(op:"read", name:"F")` — returns the body **plus** a compact "Related" footer (summary + top-3 callers + top-3 callees + semantic neighbors). One call gives you what would otherwise take 3-4 sequential `impact`/`outline` calls. Add `full:true` to force the body when defn returns an upstream provenance tag.
- **Edit a def**: `code(op:"edit", name:"F", new_body:"...")`, `code(op:"rename", old_name:"F", new_name:"G")` — updates every reference across the repo atomically. `Edit` on a `.go` file leaves defn's graph stale.
- **New def / whole file**: `code(op:"create", name:"F", file:"pkg/x.go", body:"...")`.
- **Batch changes**: `code(op:"apply", operations:[...])` — atomic, one emit+build for the whole batch.
- **Test**: `code(op:"test", name:"F")` — runs only tests covering that def, not the whole suite.

### Rules of thumb

- **outline first, read only if you're editing** (or if outline genuinely wasn't enough — but check first). This is the single biggest lever for session cost.
- Run `code(op:"impact", name:"F")` before modifying an existing def; skip it for brand-new ones.
- If you must edit a `.go` file with a built-in tool, follow up with `code(op:"sync", file:"path")` so the graph stays correct.
<!-- defn:end -->
