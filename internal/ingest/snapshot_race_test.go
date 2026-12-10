package ingest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/justinstimatze/defn/internal/goload"
	"github.com/justinstimatze/defn/internal/store"
)

// TestIngestPackages_EditBetweenLoadAndIngestUsesParsedBytes reproduces
// the live corruption deterministically: packages are loaded (AST
// offsets fixed), then the file is rewritten on disk -- as an agent's
// edit does mid-way through a minutes-long background ingest -- and
// only then ingested. Bodies must be rendered from the bytes that were
// parsed, not sliced out of the newer file at stale offsets (which
// stored `// Version is the running` -- the old const's 25-byte length
// cut from the new text -- for a const rewritten as a documented var).
func TestIngestPackages_EditBetweenLoadAndIngestUsesParsedBytes(t *testing.T) {
	dir := t.TempDir()
	projDir := filepath.Join(dir, "proj")
	if err := os.MkdirAll(projDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module proj\n\ngo 1.26\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mainGo := filepath.Join(projDir, "main.go")
	oldSrc := "package main\n\nconst Version = \"0.26.90\"\n\nfunc main() {}\n"
	if err := os.WriteFile(mainGo, []byte(oldSrc), 0644); err != nil {
		t.Fatal(err)
	}

	pkgs, err := goload.LoadAll(projDir)
	if err != nil {
		t.Fatal(err)
	}

	newSrc := "package main\n\n// Version is the running build's version, from build info.\nvar Version = buildVersion()\n\nfunc buildVersion() string { return \"x\" }\n\nfunc main() {}\n"
	if err := os.WriteFile(mainGo, []byte(newSrc), 0644); err != nil {
		t.Fatal(err)
	}

	db, err := store.OpenBackend(filepath.Join(dir, ".defn"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := IngestPackages(db, pkgs, projDir); err != nil {
		t.Fatal(err)
	}

	def, err := db.GetDefinitionByName("Version", "proj")
	if err != nil || def == nil {
		t.Fatalf("Version not ingested: def=%v err=%v", def, err)
	}
	if def.Body != `const Version = "0.26.90"` {
		t.Errorf("body must come from the parsed bytes, got %q", def.Body)
	}
}

// TestIngestPackages_TypeErrorPackageKeepsItsDefinitions: a package
// that stops type-checking mid-edit must not be wiped from the index by
// the next full ingest's project-wide prune.
func TestIngestPackages_TypeErrorPackageKeepsItsDefinitions(t *testing.T) {
	dir := t.TempDir()
	projDir := filepath.Join(dir, "proj")
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(projDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module proj\n\ngo 1.26\n")
	write("a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	write("b/b.go", "package b\n\nfunc B() int { return 2 }\n\nfunc Helper() string { return \"h\" }\n")

	db, err := store.OpenBackend(filepath.Join(dir, ".defn"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Ingest(db, projDir); err != nil {
		t.Fatal(err)
	}

	write("b/b.go", "package b\n\nfunc B() int { return \"not an int\" }\n\nfunc Helper() string { return \"h\" }\n")
	pkgs, err := goload.LoadAll(projDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := IngestPackages(db, pkgs, projDir); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"B", "Helper"} {
		if def, err := db.GetDefinitionByName(name, "proj/b"); err != nil || def == nil {
			t.Errorf("%s was pruned because package b has a type error: def=%v err=%v", name, def, err)
		}
	}
	if def, err := db.GetDefinitionByName("A", "proj/a"); err != nil || def == nil {
		t.Errorf("healthy package a should still be indexed: def=%v err=%v", def, err)
	}
}
