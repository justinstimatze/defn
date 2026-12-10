package mcp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/justinstimatze/defn/internal/ingest"
	"github.com/justinstimatze/defn/internal/resolve"
	"github.com/justinstimatze/defn/internal/store"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestWatcherSync_InvalidatesSessionBodyCache: the watcher has no
// request in hand, so it must clear every session's bodyServed state --
// otherwise the next query's ensureFresh finds the tree already clean
// and a stale "already read" stub hides the edit.
func TestWatcherSync_InvalidatesSessionBodyCache(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	req := &sdkmcp.CallToolRequest{Session: &sdkmcp.ServerSession{}}
	ctx := context.Background()
	if _, _, err := s.handleCode(ctx, req, codeParam{Op: "read", Name: "Foo", Full: true}); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	aGo := writeWatcherFile(t, projDir, "a/a.go", "package a\n\n// Foo is the callee.\nfunc Foo() int {\n\treturn 4242\n}\n")
	if err := s.watcherSync([]string{aGo}, false); err != nil {
		t.Fatalf("watcherSync: %v", err)
	}
	res, _, err := s.handleCode(ctx, req, codeParam{Op: "read", Name: "Foo"})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if text := resultText(t, res); !strings.Contains(text, "4242") {
		t.Errorf("re-read after a watcher heal should show the new body, got: %s", text)
	}
}

// TestWatcherSync_NewFileIsIngestedWithItsRefs covers the case
// ensureFresh deliberately skips: a brand-new file defn has never seen.
func TestWatcherSync_NewFileIsIngestedWithItsRefs(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	cGo := writeWatcherFile(t, projDir, "b/c.go", "package b\n\nimport \"proj/a\"\n\n// Other also calls a.Foo.\nfunc Other() int {\n\treturn a.Foo()\n}\n")
	if err := s.watcherSync([]string{cGo}, false); err != nil {
		t.Fatalf("watcherSync: %v", err)
	}
	got := callerNames(t, s, "Foo", "proj/a")
	if !slices.Contains(got, "Other") || !slices.Contains(got, "Use") {
		t.Errorf("Foo's callers should be [Use Other] after the new file lands, got %v", got)
	}
}

// TestWatcherSync_OutsideEditToCalleeKeepsCrossPackageCallers edits
// a.go out-of-band twice -- once changing only Foo's body, once
// inserting a new def above Foo so every line shifts -- and checks
// b.Use is still Foo's caller after each incremental watcherSync.
func TestWatcherSync_OutsideEditToCalleeKeepsCrossPackageCallers(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	if got := callerNames(t, s, "Foo", "proj/a"); !slices.Contains(got, "Use") {
		t.Fatalf("precondition: Use should call Foo, got %v", got)
	}

	aGo := writeWatcherFile(t, projDir, "a/a.go", "package a\n\n// Foo is the callee.\nfunc Foo() int {\n\treturn 2\n}\n")
	if err := s.watcherSync([]string{aGo}, false); err != nil {
		t.Fatalf("watcherSync after body edit: %v", err)
	}
	if got := callerNames(t, s, "Foo", "proj/a"); !slices.Contains(got, "Use") {
		t.Errorf("after an outside body edit to Foo, Use should still be a caller, got %v", got)
	}

	writeWatcherFile(t, projDir, "a/a.go", "package a\n\n// Bar is new and sits above Foo.\nfunc Bar() int {\n\treturn 0\n}\n\n// Foo is the callee.\nfunc Foo(x int) int {\n\treturn x\n}\n")
	writeWatcherFile(t, projDir, "b/b.go", "package b\n\nimport \"proj/a\"\n\n// Use calls a.Foo.\nfunc Use() int {\n\treturn a.Foo(3) + 1\n}\n")
	if err := s.watcherSync([]string{aGo, filepath.Join(projDir, "b/b.go")}, false); err != nil {
		t.Fatalf("watcherSync after signature edit: %v", err)
	}
	if got := callerNames(t, s, "Foo", "proj/a"); !slices.Contains(got, "Use") {
		t.Errorf("after a signature change + new def above Foo, Use should still be a caller, got %v", got)
	}
	if def, err := s.backend.GetDefinitionByName("Bar", "proj/a"); err != nil || def == nil {
		t.Errorf("new def Bar should be indexed after watcherSync, def=%v err=%v", def, err)
	}
}

// TestWatcherSync_SedRenameAcrossPackagesMovesCallers is the sed-style
// rename: Foo -> Baz in both the declaring and the calling file, as one
// watcher tick. Baz must carry Use as its caller and Foo must be gone.
func TestWatcherSync_SedRenameAcrossPackagesMovesCallers(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	aGo := writeWatcherFile(t, projDir, "a/a.go", "package a\n\n// Baz is the callee.\nfunc Baz() int {\n\treturn 1\n}\n")
	bGo := writeWatcherFile(t, projDir, "b/b.go", "package b\n\nimport \"proj/a\"\n\n// Use calls a.Baz.\nfunc Use() int {\n\treturn a.Baz() + 1\n}\n")
	if err := s.watcherSync([]string{aGo, bGo}, false); err != nil {
		t.Fatalf("watcherSync: %v", err)
	}
	if got := callerNames(t, s, "Baz", "proj/a"); !slices.Contains(got, "Use") {
		t.Errorf("after a sed rename Foo->Baz, Use should call Baz, got %v", got)
	}
	if def, _ := s.backend.GetDefinitionByName("Foo", "proj/a"); def != nil && def.Name == "Foo" {
		t.Errorf("Foo should be gone from the index after the rename, still found %+v", def)
	}
}

// callerNames returns the names of name's callers in pkg, failing the
// test if name itself can't be found.
func callerNames(t *testing.T, s *server, name, pkg string) []string {
	t.Helper()
	def, err := s.backend.GetDefinitionByName(name, pkg)
	if err != nil || def == nil {
		t.Fatalf("lookup %s in %s: def=%v err=%v", name, pkg, def, err)
	}
	callers, err := s.backend.GetCallers(def.ID)
	if err != nil {
		t.Fatalf("callers of %s: %v", name, err)
	}
	var names []string
	for _, c := range callers {
		names = append(names, c.Name)
	}
	return names
}

// setupWatcherProject builds a two-package project where b.Use calls
// a.Foo across a package boundary -- the shape that matters for
// watcherSync's per-file path, since per-file resolve only re-resolves
// a file's OUTGOING refs. If an outside edit to a.go churned Foo's
// definition row, b.go (untouched, so never re-resolved) would be left
// with a caller ref to a row that no longer exists.
func setupWatcherProject(t *testing.T) (*server, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenBackend(filepath.Join(dir, ".defn"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	projDir := filepath.Join(dir, "proj")
	writeWatcherFile(t, projDir, "go.mod", "module proj\n\ngo 1.26\n")
	writeWatcherFile(t, projDir, "a/a.go", "package a\n\n// Foo is the callee.\nfunc Foo() int {\n\treturn 1\n}\n")
	writeWatcherFile(t, projDir, "b/b.go", "package b\n\nimport \"proj/a\"\n\n// Use calls a.Foo.\nfunc Use() int {\n\treturn a.Foo() + 1\n}\n")
	if err := ingest.Ingest(db, projDir); err != nil {
		t.Fatal("ingest:", err)
	}
	if err := resolve.Resolve(db, projDir); err != nil {
		t.Fatal("resolve:", err)
	}
	s := &server{backend: db, projectDir: projDir, respCache: newRespCache()}
	s.ready.Store(true)
	return s, projDir
}

func writeWatcherFile(t *testing.T, projDir, rel, src string) string {
	t.Helper()
	abs := filepath.Join(projDir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	return abs
}

// TestReconcileUntrackedFiles_IndexesFilesCreatedWhileNotWatching: a
// file written while no serve ran must be indexed at startup even when
// alreadyFreshlyIngested passes, and a build-constrained file full
// ingest would skip must stay out.
func TestReconcileUntrackedFiles_IndexesFilesCreatedWhileNotWatching(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	writeWatcherFile(t, projDir, "b/late.go", "package b\n\nimport \"proj/a\"\n\n// Late was written while defn wasn't running.\nfunc Late() int {\n\treturn a.Foo()\n}\n")
	writeWatcherFile(t, projDir, "b/ignored.go", "//go:build ignore\n\npackage main\n\nfunc Ignored() {}\n")
	s.reconcileUntrackedFiles()
	if got := callerNames(t, s, "Foo", "proj/a"); !slices.Contains(got, "Late") {
		t.Errorf("Late (created while not watching) should be indexed as a caller of Foo, got %v", got)
	}
	if _, err := s.backend.GetDefinitionByName("Ignored", "proj/b"); err == nil {
		t.Error("a //go:build ignore file was indexed; full ingest never loads it")
	}
	left, err := s.untrackedGoFiles([]string{filepath.Join(projDir, "b", "late.go"), filepath.Join(projDir, "b", "ignored.go")})
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("after reconcile nothing should be untracked, got %v", left)
	}
}

// TestImpactCallSites_ListsEverySiteWithFileLineAndEnclosingDef: the
// format:"callsites" view must give each reference site's real file
// line (doc comments in the caller's stored body must not shift it),
// the enclosing def, and the source text -- and skip comment lines and
// mere substrings of other identifiers.
func TestImpactCallSites_ListsEverySiteWithFileLineAndEnclosingDef(t *testing.T) {
	s, projDir := setupWatcherProject(t)
	cGo := writeWatcherFile(t, projDir, "b/c.go", "package b\n\nimport \"proj/a\"\n\n// Twice calls a.Foo twice.\n// a.Foo is mentioned here too.\nfunc Twice() int {\n\tx := a.Foo()\n\t// a.Foo() in a comment\n\treturn x + a.Foo()\n}\n")
	if err := s.watcherSync([]string{cGo}, false); err != nil {
		t.Fatal(err)
	}
	d, err := s.backend.GetDefinitionByName("Foo", "proj/a")
	if err != nil {
		t.Fatal(err)
	}
	impact, err := s.backend.GetImpact(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := s.impactCallSites(impact)
	for _, want := range []string{
		"b/c.go:8  Twice  | x := a.Foo()",
		"b/c.go:10  Twice  | return x + a.Foo()",
		"b/b.go:7  Use  | return a.Foo() + 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "in a comment") || strings.Contains(out, "mentioned here") {
		t.Errorf("comment lines listed as call sites:\n%s", out)
	}
	if !containsWord("x.Get(1)", "Get") || containsWord("GetAll()", "Get") || containsWord("doGet()", "Get") {
		t.Error("containsWord word-boundary check is wrong")
	}
}
