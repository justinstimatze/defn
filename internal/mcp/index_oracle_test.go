package mcp

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/justinstimatze/defn/internal/ingest"
	"github.com/justinstimatze/defn/internal/resolve"
	"github.com/justinstimatze/defn/internal/store"
)

// indexDrift compares the live index against a fresh ingest+resolve of
// projDir (the 2026-12-10 index-equals-files oracle, redesign plan 4.6):
// the build-only oracle can't see a stale body, a missing or phantom def,
// or a stale/missing ref edge -- the bug classes that broke trust in
// real use. Returns one line per difference, capped at max.
func indexDrift(t *testing.T, live store.Backend, projDir string, max int) []string {
	t.Helper()
	fresh, err := store.OpenBackend(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := ingest.Ingest(fresh, projDir); err != nil {
		t.Fatalf("oracle ingest: %v", err)
	}
	if err := resolve.Resolve(fresh, projDir); err != nil {
		t.Fatalf("oracle resolve: %v", err)
	}
	liveDefs, liveRefs := indexSnapshot(t, live)
	freshDefs, freshRefs := indexSnapshot(t, fresh)
	var out []string
	add := func(s string) {
		if len(out) < max {
			out = append(out, s)
		}
	}
	for k, body := range freshDefs {
		lb, ok := liveDefs[k]
		switch {
		case !ok:
			add("missing def: " + k)
		// A trailing-newline difference is storage normalization, not drift.
		case strings.TrimRight(lb, "\n") != strings.TrimRight(body, "\n"):
			ll, fl := strings.Split(lb, "\n"), strings.Split(body, "\n")
			n := 0
			for n < len(ll) && n < len(fl) && ll[n] == fl[n] {
				n++
			}
			at := func(ls []string) string {
				if n < len(ls) {
					return strings.TrimSpace(ls[n])
				}
				return "<end>"
			}
			add(fmt.Sprintf("stale body: %s\n      line %d: index %q, file %q", k, n+1, at(ll), at(fl)))
		}
	}
	for k := range liveDefs {
		if _, ok := freshDefs[k]; !ok {
			add("phantom def: " + k)
		}
	}
	for e := range freshRefs {
		if !liveRefs[e] {
			add("missing ref: " + e)
		}
	}
	for e := range liveRefs {
		if !freshRefs[e] {
			add("stale ref: " + e)
		}
	}
	sort.Strings(out)
	return out
}

// indexSnapshot renders the parts of an index that must equal what a fresh
// ingest of the files would produce: every def (keyed by module, file,
// receiver, name, kind) with its body, and every ref edge between such
// keys. Line numbers and IDs are deliberately excluded -- IDs differ by
// construction, and lines are checked by the emit/read paths.
func indexSnapshot(t *testing.T, db store.Backend) (defs map[string]string, refs map[string]bool) {
	t.Helper()
	const key = `m.path || '|' || COALESCE(d.source_file,'') || '|' || COALESCE(d.receiver,'') || '|' || d.name || '|' || d.kind`
	rows, err := db.Query(`SELECT ` + key + ` AS k, COALESCE(b.body,'') AS body
		FROM definitions d JOIN modules m ON m.id = d.module_id
		LEFT JOIN bodies b ON b.def_id = d.id`)
	if err != nil {
		t.Fatalf("snapshot defs: %v", err)
	}
	defs = make(map[string]string, len(rows))
	for _, r := range rows {
		defs[fmt.Sprint(r["k"])] = fmt.Sprint(r["body"])
	}
	fromKey := strings.ReplaceAll(strings.ReplaceAll(key, "d.", "fd."), "m.", "fm.")
	toKey := strings.ReplaceAll(strings.ReplaceAll(key, "d.", "td."), "m.", "tm.")
	rows, err = db.Query(`SELECT ` + fromKey + ` || ' -> ' || ` + toKey + ` || ' (' || r.kind || ')' AS e
		FROM refs r
		JOIN definitions fd ON fd.id = r.from_def JOIN modules fm ON fm.id = fd.module_id
		JOIN definitions td ON td.id = r.to_def JOIN modules tm ON tm.id = td.module_id`)
	if err != nil {
		t.Fatalf("snapshot refs: %v", err)
	}
	refs = make(map[string]bool, len(rows))
	for _, r := range rows {
		refs[fmt.Sprint(r["e"])] = true
	}
	return defs, refs
}
