package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/justinstimatze/defn/internal/ingest"
	"github.com/justinstimatze/defn/internal/resolve"
	"github.com/justinstimatze/defn/internal/store"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLeanTests_ByNameListsReachingTestsAndRunsThem drives the tests tool
// on a real ingested module: selection by name names exactly the test
// that reaches the def, and run:true reports it passing.
func TestLeanTests_ByNameListsReachingTestsAndRunsThem(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not in PATH")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/lean\n\ngo 1.23\n",
		"a/a.go":      "package a\n\nfunc Add(x, y int) int { return x + y }\n\nfunc Sub(x, y int) int { return x - y }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n\nfunc TestSub(t *testing.T) {\n\tif Sub(3, 2) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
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
	db, err := store.OpenBackend(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ingest.Ingest(db, dir); err != nil {
		t.Fatal(err)
	}
	if err := resolve.Resolve(db, dir); err != nil {
		t.Fatal(err)
	}
	s := &server{backend: db, projectDir: dir, lean: true}
	s.ready.Store(true)

	res, _, _ := s.handleLeanTests(context.Background(), nil, testsArgs{Name: "Add"})
	text := resultText(t, res)
	if !strings.Contains(text, "go test ./a -run '^(TestAdd)$'") || strings.Contains(text, "TestSub") {
		t.Fatalf("selection for Add should name exactly TestAdd, got:\n%s", text)
	}

	res, _, _ = s.handleLeanTests(context.Background(), nil, testsArgs{Name: "Add", Run: true})
	if text := resultText(t, res); !strings.Contains(text, "ALL TESTS PASSED") {
		t.Errorf("run:true should run and pass TestAdd, got:\n%s", text)
	}

	res, _, _ = s.handleLeanTests(context.Background(), nil, testsArgs{})
	if !res.IsError {
		t.Error("neither name nor changed must be an error that says what to pass")
	}
}

// TestRegisterTools_DefaultIsTheSmallSurface pins the redesign's phase-2
// gate: by default an agent sees exactly impact and tests, and their
// descriptions plus schemas stay under the size budget (the 50-op code
// tool's schema was a measured share of defn's cost gap).
func TestRegisterTools_DefaultIsTheSmallSurface(t *testing.T) {
	t.Setenv("DEFN_LEGACY_TOOL", "")
	s := &server{}
	tools := listToolsOver(t, s)
	var names []string
	total := 0
	for _, tool := range tools {
		names = append(names, tool.Name)
		b, _ := json.Marshal(tool)
		total += len(b)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "impact,tests" {
		t.Fatalf("default tools = %v, want [impact tests]", names)
	}
	if !s.lean {
		t.Error("the default surface must mark the server lean")
	}
	if total > 1024 {
		t.Errorf("tool list is %d bytes on the wire; keep the small surface small", total)
	}
	t.Logf("default tool list: %d bytes", total)

	t.Setenv("DEFN_LEGACY_TOOL", "1")
	legacy := listToolsOver(t, &server{})
	if len(legacy) != 1 || legacy[0].Name != "code" {
		t.Fatalf("DEFN_LEGACY_TOOL=1 must expose only the legacy code tool, got %d tools", len(legacy))
	}
	b, _ := json.Marshal(legacy[0])
	t.Logf("legacy code tool: %d bytes", len(b))
}

// listToolsOver registers s's tools on a fresh SDK server and lists them
// through a real in-memory client, so the test sees exactly what an
// agent's client receives (names, descriptions, generated schemas).
func listToolsOver(t *testing.T, s *server) []*sdkmcp.Tool {
	t.Helper()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "defn", Version: "test"}, nil)
	s.registerTools(srv)
	ct, st := sdkmcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "probe", Version: "0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Tools
}
