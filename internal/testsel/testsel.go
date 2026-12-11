// Package testsel answers "which tests exercise the code I just changed"
// from a git diff and defn's reference graph. Shared by the `defn tests`
// CLI, its PostToolUse hook, and the MCP server's tests tool.
package testsel

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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

// ChangedGoLines returns the .go files changed against HEAD (staged,
// unstaged and untracked), as paths relative to projectDir, each with
// the new-side lines touched; a nil line set means the whole file is new.
// only, when non-empty, restricts the answer to that one path.
func ChangedGoLines(projectDir, only string) (map[string]map[int]bool, error) {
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
	for f, lines := range ParseDiffHunks(string(diff)) {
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

// IsRunnableTestName reports whether name is a top-level function `go
// test -run` can select: TestXxx, FuzzXxx or ExampleXxx, where Xxx does
// not start with a lowercase letter (the go test naming rule).
func IsRunnableTestName(name string) bool {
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

// ParseDiffHunks maps each file in a `git diff -U0` to the new-side lines
// its hunks touched. A pure deletion (count 0) marks the lines on both
// sides of where it happened, so the enclosing declaration still counts
// as changed.
func ParseDiffHunks(diff string) map[string]map[int]bool {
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

// Select maps changed lines to indexed declarations and collects the
// runnable tests that reach them through the reference graph, plus the
// callers that reach them only via interface dispatch. Read-only: it
// never writes the DB, so it runs safely beside a live serve. A
// declaration not yet in the index (just written) is skipped -- nothing
// calls it yet -- and an unparsable file (mid-edit) contributes nothing.
func Select(db store.Backend, projectDir string, changed map[string]map[int]bool) (*Selection, error) {
	sel := &Selection{ByPkg: map[string][]string{}}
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
				byKey[[2]string{d.Name, bareReceiver(d.Receiver)}] = d
			}
		}
		for _, k := range decls {
			if d, ok := byKey[[2]string{k[0], bareReceiver(k[1])}]; ok {
				touched = append(touched, d)
			}
		}
	}
	if err := sel.AddReach(db, touched); err != nil {
		return nil, err
	}
	dirs := make([]string, 0, len(files))
	for _, rel := range files {
		dirs = append(dirs, filepath.Dir(rel))
	}
	sel.AddPackageTests(projectDir, dirs)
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

// AddReach records defs as touched and folds in, for each, the runnable
// tests that reach it (the def itself when it is one) and its non-test
// interface-dispatch callers. Shared by the diff-driven and --for paths
// so both select tests by the same rule.
func (sel *Selection) AddReach(db store.Backend, defs []store.Definition) error {
	seenTest := map[int64]bool{}
	seenDispatch := map[int64]bool{}
	addTest := func(t store.Definition) {
		if !t.Test || seenTest[t.ID] || t.Receiver != "" || !IsRunnableTestName(t.Name) {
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

// Commands renders one `go test` line per package, run from the project
// root. A package with more than maxNames selected tests runs whole: a
// -run regex that long saves little and is hard to read.
func (sel *Selection) Commands(maxNames int) []string {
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

// DispatchLine lists the interface-dispatch callers (at most max, then
// a count) as "name (file:line)" -- the call sites grep can't find.
func (sel *Selection) DispatchLine(max int) string {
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

// HookContext is the compact note the PostToolUse hook injects after an
// edit: the tests to run and any interface-dispatch callers (the ones
// grep can't find). Empty when there is nothing to say, so the hook
// stays silent. It never exceeds budget bytes and never cuts a command
// mid-line -- a truncated `go test -run` regex is worse than none -- so
// a package whose -run line is too long runs whole, and packages that
// don't fit are counted with a pointer to `defn tests` for the rest.
func (sel *Selection) HookContext(budget int) string {
	if len(sel.ByPkg) == 0 && len(sel.Dispatch) == 0 {
		return ""
	}
	var lines []string
	if len(sel.ByPkg) > 0 {
		total := 0
		for _, v := range sel.ByPkg {
			total += len(v)
		}
		other := 0
		for dir, v := range sel.ByPkg {
			if !sel.Local[dir] {
				other += len(v)
			}
		}
		if other > 0 {
			lines = append(lines, fmt.Sprintf("[defn] tests to run for the changes so far (vs HEAD): the changed packages, plus %d test(s) in other packages that reach the change through callers:", other))
		} else {
			lines = append(lines, fmt.Sprintf("[defn] tests to run for the changes so far (vs HEAD), %d in the changed package(s):", total))
		}
		for _, c := range sel.Commands(12) {
			if len(c) > 160 {
				c = c[:strings.Index(c, " -run ")] + fmt.Sprintf("   # %d tests", strings.Count(c, "|")+1)
			}
			lines = append(lines, "  "+c)
		}
	}
	if len(sel.Dispatch) > 0 {
		lines = append(lines, "[defn] also reached through an interface (grep won't find these call sites): "+sel.DispatchLine(5))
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

// Selection answers "which tests exercise the code I just changed"
// -- the question grep and `go build` can't answer cheaply and gopls's
// MCP server doesn't answer at all (redesign plan, 2026-12-10). Touched
// holds the changed declarations found in the index, ByPkg the runnable
// top-level tests reaching them (transitively, interface dispatch
// included) keyed by package directory, and Dispatch the non-test
// callers that reach a changed declaration only through an interface.
type Selection struct {
	Touched  []store.Definition
	ByPkg    map[string][]string
	Dispatch []store.Definition
	// Local marks package directories whose whole test set was added by
	// AddPackageTests (the changed packages), as opposed to tests found
	// only through the reference graph.
	Local map[string]bool
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// safePkgDir matches package directories that are safe to paste into a
// shell command unquoted. The `go test` lines this file prints are meant
// to be copied and run (by an agent, from a hook note), and a directory
// comes from the index's SourceFile -- a repo path, or whatever a //line
// directive said -- so anything outside this charset is left out rather
// than quoted.
var safePkgDir = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+$`)

// SafePkgDir reports whether dir may be pasted unquoted into a shell
// command (see safePkgDir).
func SafePkgDir(dir string) bool {
	dir = filepath.ToSlash(dir)
	return safePkgDir.MatchString(dir) && !strings.HasPrefix(dir, "-")
}

// bareReceiver normalizes a receiver ("*server", "List[T]") to its
// bare type name, applied to both the stored and the parsed side of the
// changed-line lookup so pointer and generic receivers match however
// either side spells them.
func bareReceiver(recv string) string {
	recv = strings.TrimLeft(recv, "*")
	if i := strings.IndexByte(recv, '['); i >= 0 {
		recv = recv[:i]
	}
	return recv
}

// AddPackageTests folds in every runnable top-level test of each package
// directory (relative to projectDir), read from the *_test.go files on
// disk so tests written since the last index count too. Graph reach
// alone misses brand-new code (nothing in the index calls it yet) --
// the common case in real bug fixes -- while running the changed
// package alone misses breaks that travel through callers in other
// packages. Measured 2026-12-11 (bench/test-selection-replay): package
// tests plus graph reach found every needed test on 24/24 real fixes
// and every failing test on 47/48 injected cross-package breaks;
// either half alone did markedly worse.
func (sel *Selection) AddPackageTests(projectDir string, dirs []string) {
	if sel.Local == nil {
		sel.Local = map[string]bool{}
	}
	for _, dir := range dirs {
		if sel.Local[dir] {
			continue
		}
		sel.Local[dir] = true
		matches, _ := filepath.Glob(filepath.Join(projectDir, dir, "*_test.go"))
		have := map[string]bool{}
		for _, n := range sel.ByPkg[dir] {
			have[n] = true
		}
		fset := token.NewFileSet()
		for _, m := range matches {
			f, err := parser.ParseFile(fset, m, nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || !IsRunnableTestName(fd.Name.Name) || have[fd.Name.Name] {
					continue
				}
				have[fd.Name.Name] = true
				sel.ByPkg[dir] = append(sel.ByPkg[dir], fd.Name.Name)
			}
		}
		sort.Strings(sel.ByPkg[dir])
		if len(sel.ByPkg[dir]) == 0 {
			delete(sel.ByPkg, dir)
		}
	}
}
