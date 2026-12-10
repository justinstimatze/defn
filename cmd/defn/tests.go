package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/justinstimatze/defn/internal/astutil"
	"github.com/justinstimatze/defn/internal/store"
)

// changedGoLines returns the .go files changed against HEAD (staged,
// unstaged and untracked), as paths relative to projectDir, each with
// the new-side lines touched; a nil line set means the whole file is new.
// only, when non-empty, restricts the answer to that one path.
func changedGoLines(projectDir, only string) (map[string]map[int]bool, error) {
	topOut, err := exec.Command("git", "-C", projectDir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil, fmt.Errorf("not a git repository: %w", err)
	}
	top := strings.TrimSpace(string(topOut))
	spec := "*.go"
	if only != "" {
		if abs, aerr := filepath.Abs(only); aerr == nil {
			spec = abs
		}
	}
	diff, err := exec.Command("git", "-C", top, "diff", "-U0", "--no-color", "--no-ext-diff", "HEAD", "--", spec).Output()
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	relTo := func(f string) (string, bool) {
		rel, rerr := filepath.Rel(projectDir, filepath.Join(top, f))
		if rerr != nil || strings.HasPrefix(rel, "..") || !strings.HasSuffix(rel, ".go") {
			return "", false
		}
		return rel, true
	}
	res := map[string]map[int]bool{}
	for f, lines := range parseDiffHunks(string(diff)) {
		if rel, ok := relTo(f); ok {
			res[rel] = lines
		}
	}
	if untracked, uerr := exec.Command("git", "-C", top, "ls-files", "--others", "--exclude-standard", "--", spec).Output(); uerr == nil {
		for _, f := range strings.Fields(string(untracked)) {
			if rel, ok := relTo(f); ok {
				res[rel] = nil
			}
		}
	}
	return res, nil
}

// cmdTests is `defn tests`: which tests exercise the working tree's
// changes vs HEAD (default), one file's changes (--file PATH), or one
// definition (--for NAME). Prints ready-to-run `go test` lines, or JSON
// with --json. --hook runs the Claude Code PostToolUse hook body.
func cmdTests(args []string) {
	var forName, file string
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--hook":
			runTestsHook(os.Stdin, os.Stdout)
			return
		case "--json":
			jsonOut = true
		case "--for":
			if i+1 < len(args) {
				i++
				forName = args[i]
			}
		case "--file":
			if i+1 < len(args) {
				i++
				file = args[i]
			}
		default:
			fatal(fmt.Errorf("usage: defn tests [--file PATH | --for NAME] [--json]"))
		}
	}
	projectDir, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	db, err := store.OpenBackend(getDBPath())
	if err != nil {
		fatal(err)
	}
	defer db.Close()

	sel := &testSelection{ByPkg: map[string][]string{}}
	if forName != "" {
		d, err := db.GetDefinitionByName(forName, "")
		if err != nil {
			fatal(fmt.Errorf("definition %q not found", forName))
		}
		if err := sel.addReach(db, []store.Definition{*d}); err != nil {
			fatal(err)
		}
	} else {
		changed, err := changedGoLines(projectDir, file)
		if err != nil {
			fatal(err)
		}
		if sel, err = selectTests(db, projectDir, changed); err != nil {
			fatal(err)
		}
	}

	if jsonOut {
		b, _ := json.MarshalIndent(map[string]any{
			"tests_by_package": sel.ByPkg,
			"commands":         sel.commands(12),
			"touched":          len(sel.Touched),
			"dispatch_callers": len(sel.Dispatch),
		}, "", "  ")
		fmt.Println(string(b))
		return
	}
	if len(sel.ByPkg) == 0 {
		fmt.Printf("no indexed tests reach the %d changed definition(s)\n", len(sel.Touched))
	} else {
		for _, c := range sel.commands(12) {
			fmt.Println(c)
		}
	}
	if len(sel.Dispatch) > 0 {
		fmt.Println("reached through an interface (grep won't find these call sites): " + sel.dispatchLine(20))
	}
}

// isRunnableTestName reports whether name is a top-level function `go
// test -run` can select: TestXxx, FuzzXxx or ExampleXxx, where Xxx does
// not start with a lowercase letter (the go test naming rule).
func isRunnableTestName(name string) bool {
	for _, p := range []string{"Test", "Fuzz", "Example"} {
		if !strings.HasPrefix(name, p) {
			continue
		}
		rest := name[len(p):]
		if rest == "" {
			return true
		}
		r, _ := utf8.DecodeRuneInString(rest)
		return !unicode.IsLower(r)
	}
	return false
}

// parseDiffHunks maps each file in a `git diff -U0` to the new-side lines
// its hunks touched. A pure deletion (count 0) marks the lines on both
// sides of where it happened, so the enclosing declaration still counts
// as changed.
func parseDiffHunks(diff string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	cur := ""
	inHeader := false
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			cur, inHeader = "", true
			continue
		}
		if inHeader && strings.HasPrefix(line, "+++ ") {
			p := strings.TrimPrefix(line, "+++ ")
			if p == "/dev/null" {
				cur = ""
				continue
			}
			cur = strings.TrimPrefix(p, "b/")
			if out[cur] == nil {
				out[cur] = map[int]bool{}
			}
			continue
		}
		m := hunkHeader.FindStringSubmatch(line)
		if m == nil || cur == "" {
			continue
		}
		inHeader = false
		start, _ := strconv.Atoi(m[1])
		n := 1
		if m[2] != "" {
			n, _ = strconv.Atoi(m[2])
		}
		if n == 0 {
			out[cur][start] = true
			out[cur][start+1] = true
			continue
		}
		for i := 0; i < n; i++ {
			out[cur][start+i] = true
		}
	}
	return out
}

// runTestsHook is the PostToolUse hook body (`defn tests --hook`): read
// the hook event from in, and if a .go file under an indexed project
// was edited, write a PostToolUse additionalContext JSON to out. It is
// silent on anything unexpected -- a missing index, a non-Go file, a
// git or parse error, nothing to report, or the same note it already
// gave this session for this file -- because a hook that errors or
// repeats itself teaches the agent to tune it out.
func runTestsHook(in io.Reader, out io.Writer) {
	var ev struct {
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
		ToolInput struct {
			FilePath string `json:"file_path"`
		} `json:"tool_input"`
	}
	if err := json.NewDecoder(in).Decode(&ev); err != nil || !strings.HasSuffix(ev.ToolInput.FilePath, ".go") {
		return
	}
	projectDir := os.Getenv("CLAUDE_PROJECT_DIR")
	if projectDir == "" {
		projectDir = ev.Cwd
	}
	if projectDir == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(projectDir, ".defn", "defn.db")); err != nil {
		return
	}
	changed, err := changedGoLines(projectDir, ev.ToolInput.FilePath)
	if err != nil || len(changed) == 0 {
		return
	}
	db, err := store.OpenBackend(filepath.Join(projectDir, ".defn"))
	if err != nil {
		return
	}
	defer db.Close()
	sel, err := selectTests(db, projectDir, changed)
	if err != nil {
		return
	}
	note := sel.hookContext(800)
	if note == "" {
		return
	}
	// Same note for the same file already given this session: stay quiet.
	sum := sha256.Sum256([]byte(ev.ToolInput.FilePath + "\x00" + note))
	marker := filepath.Join(projectDir, ".defn", "hook-last-"+safeSessionID(ev.SessionID)+"-"+hex.EncodeToString(sum[:8]))
	if _, err := os.Stat(marker); err == nil {
		return
	}
	_ = os.WriteFile(marker, nil, 0644)
	resp := map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":     "PostToolUse",
		"additionalContext": note,
	}}
	_ = json.NewEncoder(out).Encode(resp)
}

// safeSessionID keeps a hook-supplied session id usable as a file-name
// component (it comes from outside; never let it carry a path).
func safeSessionID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "nosession"
	}
	return b.String()
}

// selectTests maps changed lines to indexed declarations and collects the
// runnable tests that reach them through the reference graph, plus the
// callers that reach them only via interface dispatch. Read-only: it
// never writes the DB, so it runs safely beside a live serve. A
// declaration not yet in the index (just written) is skipped -- nothing
// calls it yet -- and an unparsable file (mid-edit) contributes nothing.
func selectTests(db store.Backend, projectDir string, changed map[string]map[int]bool) (*testSelection, error) {
	sel := &testSelection{ByPkg: map[string][]string{}}
	files := make([]string, 0, len(changed))
	for f := range changed {
		files = append(files, f)
	}
	sort.Strings(files)
	var touched []store.Definition
	for _, rel := range files {
		decls, err := touchedDecls(filepath.Join(projectDir, rel), changed[rel])
		if err != nil {
			continue
		}
		known, err := db.FindDefinitionsByFile("", rel, 0)
		if err != nil {
			return nil, err
		}
		byKey := map[[2]string]store.Definition{}
		for _, d := range known {
			if d.Kind != "field" {
				byKey[[2]string{d.Name, d.Receiver}] = d
			}
		}
		for _, k := range decls {
			if d, ok := byKey[k]; ok {
				touched = append(touched, d)
			}
		}
	}
	if err := sel.addReach(db, touched); err != nil {
		return nil, err
	}
	return sel, nil
}

// touchedDecls parses absFile and returns the (name, receiver) of every
// top-level declaration overlapping lines; nil lines means every
// declaration. Grouped var/const/type blocks are matched per spec.
func touchedDecls(absFile string, lines map[int]bool) ([][2]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, absFile, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	hit := func(n ast.Node) bool {
		if lines == nil {
			return true
		}
		for l, e := fset.Position(n.Pos()).Line, fset.Position(n.End()).Line; l <= e; l++ {
			if lines[l] {
				return true
			}
		}
		return false
	}
	var out [][2]string
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if !hit(d) {
				continue
			}
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv = astutil.BareReceiverName(d.Recv.List[0].Type)
			}
			out = append(out, [2]string{d.Name.Name, recv})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if !hit(spec) {
					continue
				}
				switch s := spec.(type) {
				case *ast.TypeSpec:
					out = append(out, [2]string{s.Name.Name, ""})
				case *ast.ValueSpec:
					for _, n := range s.Names {
						if n.Name != "_" {
							out = append(out, [2]string{n.Name, ""})
						}
					}
				}
			}
		}
	}
	return out, nil
}

// addReach records defs as touched and folds in, for each, the runnable
// tests that reach it (the def itself when it is one) and its non-test
// interface-dispatch callers. Shared by the diff-driven and --for paths
// so both select tests by the same rule.
func (sel *testSelection) addReach(db store.Backend, defs []store.Definition) error {
	seenTest := map[int64]bool{}
	seenDispatch := map[int64]bool{}
	addTest := func(t store.Definition) {
		if !t.Test || seenTest[t.ID] || t.Receiver != "" || !isRunnableTestName(t.Name) {
			return
		}
		seenTest[t.ID] = true
		dir := filepath.Dir(t.SourceFile)
		sel.ByPkg[dir] = append(sel.ByPkg[dir], t.Name)
	}
	for _, d := range defs {
		sel.Touched = append(sel.Touched, d)
		addTest(d)
		imp, err := db.GetImpact(d.ID)
		if err != nil {
			return err
		}
		for _, t := range imp.Tests {
			addTest(t)
		}
		for _, c := range imp.InterfaceDispatchCallers {
			if !c.Test && !seenDispatch[c.ID] {
				seenDispatch[c.ID] = true
				sel.Dispatch = append(sel.Dispatch, c)
			}
		}
	}
	for dir := range sel.ByPkg {
		sort.Strings(sel.ByPkg[dir])
	}
	return nil
}

// commands renders one `go test` line per package, run from the project
// root. A package with more than maxNames selected tests runs whole: a
// -run regex that long saves little and is hard to read.
func (sel *testSelection) commands(maxNames int) []string {
	dirs := make([]string, 0, len(sel.ByPkg))
	for d := range sel.ByPkg {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var cmds []string
	for _, dir := range dirs {
		if !safePkgDir.MatchString(filepath.ToSlash(dir)) || strings.HasPrefix(dir, "-") {
			continue
		}
		pkg := "./" + filepath.ToSlash(dir)
		if dir == "." {
			pkg = "."
		}
		names := sel.ByPkg[dir]
		if len(names) > maxNames {
			cmds = append(cmds, fmt.Sprintf("go test %s   # %d tests", pkg, len(names)))
			continue
		}
		cmds = append(cmds, fmt.Sprintf("go test %s -run '^(%s)$'", pkg, strings.Join(names, "|")))
	}
	return cmds
}

// dispatchLine lists the interface-dispatch callers (at most max, then
// a count) as "name (file:line)" -- the call sites grep can't find.
func (sel *testSelection) dispatchLine(max int) string {
	var parts []string
	for i, c := range sel.Dispatch {
		if i == max {
			parts = append(parts, fmt.Sprintf("+%d more", len(sel.Dispatch)-max))
			break
		}
		name := c.Name
		if c.Receiver != "" {
			name = "(" + c.Receiver + ")." + c.Name
		}
		file := c.SourceFile
		if !safePkgDir.MatchString(filepath.ToSlash(file)) {
			file = "?"
		}
		parts = append(parts, fmt.Sprintf("%s (%s:%d)", name, file, c.StartLine))
	}
	return strings.Join(parts, ", ")
}

// hookContext is the compact note the PostToolUse hook injects after an
// edit: the tests to run and any interface-dispatch callers (the ones
// grep can't find). Empty when there is nothing to say, so the hook
// stays silent. It never exceeds budget bytes and never cuts a command
// mid-line -- a truncated `go test -run` regex is worse than none -- so
// a package whose -run line is too long runs whole, and packages that
// don't fit are counted with a pointer to `defn tests` for the rest.
func (sel *testSelection) hookContext(budget int) string {
	if len(sel.ByPkg) == 0 && len(sel.Dispatch) == 0 {
		return ""
	}
	var lines []string
	if len(sel.ByPkg) > 0 {
		total := 0
		for _, v := range sel.ByPkg {
			total += len(v)
		}
		lines = append(lines, fmt.Sprintf("[defn] %d test(s) reach the code changed so far (vs HEAD):", total))
		for _, c := range sel.commands(12) {
			if len(c) > 160 {
				c = c[:strings.Index(c, " -run ")] + fmt.Sprintf("   # %d tests", strings.Count(c, "|")+1)
			}
			lines = append(lines, "  "+c)
		}
	}
	if len(sel.Dispatch) > 0 {
		lines = append(lines, "[defn] also reached through an interface (grep won't find these call sites): "+sel.dispatchLine(5))
	}
	var sb strings.Builder
	for i, l := range lines {
		more := fmt.Sprintf("  ... +%d more line(s): run `defn tests` for the full list\n", len(lines)-i)
		if sb.Len()+len(l)+1+len(more) > budget && i < len(lines)-1 || sb.Len()+len(l)+1 > budget {
			if sb.Len()+len(more) <= budget {
				sb.WriteString(more)
			}
			break
		}
		sb.WriteString(l + "\n")
	}
	return sb.String()
}

// testSelection answers "which tests exercise the code I just changed"
// -- the question grep and `go build` can't answer cheaply and gopls's
// MCP server doesn't answer at all (redesign plan, 2026-12-10). Touched
// holds the changed declarations found in the index, ByPkg the runnable
// top-level tests reaching them (transitively, interface dispatch
// included) keyed by package directory, and Dispatch the non-test
// callers that reach a changed declaration only through an interface.
type testSelection struct {
	Touched  []store.Definition
	ByPkg    map[string][]string
	Dispatch []store.Definition
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// safePkgDir matches package directories that are safe to paste into a
// shell command unquoted. The `go test` lines this file prints are meant
// to be copied and run (by an agent, from a hook note), and a directory
// comes from the index's SourceFile -- a repo path, or whatever a //line
// directive said -- so anything outside this charset is left out rather
// than quoted.
var safePkgDir = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+$`)
