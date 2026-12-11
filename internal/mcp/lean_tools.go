package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/justinstimatze/defn/internal/store"
	"github.com/justinstimatze/defn/internal/testsel"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const leanImpactDescription = `Callers of a Go definition from defn's graph, including calls through interfaces (grep misses those), plus transitive caller count and covering tests.`

const leanTestsDescription = `Which Go tests exercise a definition or your uncommitted changes, as ready-to-run go test commands.`

func (s *server) handleLeanImpact(ctx context.Context, req *sdkmcp.CallToolRequest, args impactArgs) (*sdkmcp.CallToolResult, any, error) {
	if strings.TrimSpace(args.Name) == "" {
		return errResult(fmt.Errorf("name is required: a function, method (Type.Method) or type"))
	}
	format := args.Format
	if format == "summary" {
		format = ""
	}
	return s.handleCode(ctx, req, codeParam{Op: "impact", Name: args.Name, Format: format})
}

func (s *server) handleLeanTests(ctx context.Context, req *sdkmcp.CallToolRequest, args testsArgs) (*sdkmcp.CallToolResult, any, error) {
	name := strings.TrimSpace(args.Name)
	if name == "" && !args.Changed {
		return errResult(fmt.Errorf("pass name (tests reaching a definition) or changed:true (tests reaching uncommitted changes)"))
	}
	if name != "" && args.Run {
		return s.handleCode(ctx, req, codeParam{Op: "test", Name: name})
	}
	note := s.ensureFresh(req)
	sel := &testsel.Selection{ByPkg: map[string][]string{}}
	if name != "" {
		d, err := s.resolveEditTarget(name, "", "", "")
		if err != nil {
			return s.notFoundOrErr(name, err)
		}
		if err := sel.AddReach(s.backend, []store.Definition{*d}); err != nil {
			return errResult(err)
		}
	} else {
		if s.projectDir == "" {
			return errResult(fmt.Errorf("no project directory configured"))
		}
		changed, err := testsel.ChangedGoLines(s.projectDir, "")
		if err != nil {
			return errResult(err)
		}
		if sel, err = testsel.Select(s.backend, s.projectDir, changed); err != nil {
			return errResult(err)
		}
	}
	var sb strings.Builder
	if note != "" {
		sb.WriteString(note)
	}
	if len(sel.ByPkg) == 0 {
		fmt.Fprintf(&sb, "No indexed tests reach the %d definition(s) in scope.\n", len(sel.Touched))
	} else if args.Run {
		sb.WriteString(s.runSelectedTests(sel))
	} else {
		for _, c := range sel.Commands(12) {
			sb.WriteString(c + "\n")
		}
	}
	if len(sel.Dispatch) > 0 {
		sb.WriteString("Also reached through an interface (grep won't find these call sites): " + sel.DispatchLine(20) + "\n")
	}
	return textResult(sb.String()), nil, nil
}

// registerTools installs the MCP tool surface. Default (redesign
// 2026-12-10, phase 2): two small typed tools covering what native
// tools and gopls don't -- impact and test selection. Reading, search,
// edits, references and rename are left to native tools and gopls.
// DEFN_LEGACY_TOOL=1 restores the single 50-op `code` tool for one
// release.
func (s *server) registerTools(mcpServer *sdkmcp.Server) {
	alwaysLoad := sdkmcp.Meta{"anthropic/alwaysLoad": true}
	if os.Getenv("DEFN_LEGACY_TOOL") == "1" {
		sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
			Name: "code",
			// Always-eager: without this, Claude Code defers the tool
			// behind a ToolSearch round-trip on every fresh session.
			Meta:        alwaysLoad,
			Description: toolDescription(),
		}, s.handleCode)
		return
	}
	s.lean = true
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{Name: "impact", Meta: alwaysLoad, Description: leanImpactDescription}, s.handleLeanImpact)
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{Name: "tests", Meta: alwaysLoad, Description: leanTestsDescription}, s.handleLeanTests)
}

// runSelectedTests runs each package's selected tests (go test -run with
// the exact names, -count=1) and summarizes: one PASS/FAIL line per
// package, plus the truncated output of failing packages.
func (s *server) runSelectedTests(sel *testsel.Selection) string {
	dirs := make([]string, 0, len(sel.ByPkg))
	for d := range sel.ByPkg {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var sb, failures strings.Builder
	for _, dir := range dirs {
		if !testsel.SafePkgDir(dir) {
			continue
		}
		pkg := "./" + filepath.ToSlash(dir)
		if dir == "." {
			pkg = "."
		}
		names := sel.ByPkg[dir]
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = regexp.QuoteMeta(n)
		}
		timeout := testTimeoutFor(len(names), pkg)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-run", "^("+strings.Join(quoted, "|")+")$", pkg)
		cmd.Dir = s.projectDir
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() == context.DeadlineExceeded
		cancel()
		switch {
		case timedOut:
			fmt.Fprintf(&sb, "TIMEOUT %s (%d tests, killed after %s; not a pass)\n", pkg, len(names), timeout)
		case err != nil:
			fmt.Fprintf(&sb, "FAIL    %s (%d tests)\n", pkg, len(names))
			fmt.Fprintf(&failures, "\n--- %s\n%s", pkg, truncateTestOutput(string(out)))
		default:
			fmt.Fprintf(&sb, "ok      %s (%d tests)\n", pkg, len(names))
		}
	}
	return sb.String() + failures.String()
}

// impactArgs is the lean `impact` tool's input.
type impactArgs struct {
	Name   string `json:"name" jsonschema:"Function, method (Type.Method) or type"`
	Format string `json:"format,omitempty" jsonschema:"summary (default) or callsites (every use site, file:line)"`
}

// testsArgs is the lean `tests` tool's input.
type testsArgs struct {
	Name    string `json:"name,omitempty" jsonschema:"Function, method (Type.Method) or type"`
	Changed bool   `json:"changed,omitempty" jsonschema:"Use the uncommitted changes vs HEAD instead of name"`
	Run     bool   `json:"run,omitempty" jsonschema:"Also run them and report pass/fail"`
}
