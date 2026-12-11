package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justinstimatze/defn/internal/ingest"
	"github.com/justinstimatze/defn/internal/resolve"
	"github.com/justinstimatze/defn/internal/store"
)

// TestRunTestsHook_NamesOnlyTheTestsReachingTheEdit is the end-to-end

// path the PostToolUse hook takes: an indexed two-package module, an

// edit to one function, and the hook must name exactly that function's

// test (not the unrelated package's), then stay quiet when the same

// note would repeat.

func TestRunTestsHook_NamesOnlyTheTestsReachingTheEdit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/sel\n\ngo 1.23\n",
		"a/a.go":      "package a\n\nfunc Add(x, y int) int {\n\treturn x + y\n}\n\nfunc Sub(x, y int) int { return x - y }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n\nfunc TestSub(t *testing.T) {\n\tif Sub(3, 2) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"b/b.go":      "package b\n\nfunc Mul(x, y int) int { return x * y }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "base")

	db, err := store.OpenBackend(filepath.Join(dir, ".defn"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ingest.Ingest(db, dir); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if err := resolve.Resolve(db, dir); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	db.Close()

	// Edit Add's body only.
	if err := os.WriteFile(filepath.Join(dir, "a/a.go"), []byte(strings.Replace(files["a/a.go"], "return x + y", "return y + x", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	event := `{"session_id":"s1","cwd":"` + dir + `","tool_name":"Edit","tool_input":{"file_path":"` + filepath.Join(dir, "a/a.go") + `"}}`

	var out bytes.Buffer
	runTestsHook(strings.NewReader(event), &out)
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("hook output is not the PostToolUse JSON shape: %v\n%s", err, out.String())
	}
	note := resp.HookSpecificOutput.AdditionalContext
	if resp.HookSpecificOutput.HookEventName != "PostToolUse" || !strings.Contains(note, "go test ./a -run '^(TestAdd)$'") {
		t.Fatalf("want a PostToolUse note naming exactly TestAdd, got %q", out.String())
	}
	if strings.Contains(note, "TestSub") || strings.Contains(note, "TestMul") {
		t.Errorf("note names tests that don't reach the edit: %q", note)
	}

	out.Reset()
	runTestsHook(strings.NewReader(event), &out)
	if out.Len() != 0 {
		t.Errorf("the same note for the same file must not repeat in one session, got %q", out.String())
	}

	out.Reset()
	runTestsHook(strings.NewReader(`{"session_id":"s1","tool_input":{"file_path":"`+filepath.Join(dir, "README.md")+`"}}`), &out)
	if out.Len() != 0 {
		t.Errorf("a non-Go edit must be silent, got %q", out.String())
	}
}
