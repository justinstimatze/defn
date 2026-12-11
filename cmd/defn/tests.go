package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/justinstimatze/defn/internal/store"
	"github.com/justinstimatze/defn/internal/testsel"
)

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

	sel := &testsel.Selection{ByPkg: map[string][]string{}}
	if forName != "" {
		d, err := db.GetDefinitionByName(forName, "")
		if err != nil {
			fatal(fmt.Errorf("definition %q not found", forName))
		}
		if err := sel.AddReach(db, []store.Definition{*d}); err != nil {
			fatal(err)
		}
	} else {
		changed, err := testsel.ChangedGoLines(projectDir, file)
		if err != nil {
			fatal(err)
		}
		if sel, err = testsel.Select(db, projectDir, changed); err != nil {
			fatal(err)
		}
	}

	if jsonOut {
		b, _ := json.MarshalIndent(map[string]any{
			"tests_by_package": sel.ByPkg,
			"Commands":         sel.Commands(12),
			"touched":          len(sel.Touched),
			"dispatch_callers": len(sel.Dispatch),
		}, "", "  ")
		fmt.Println(string(b))
		return
	}
	if len(sel.ByPkg) == 0 {
		fmt.Printf("no indexed tests reach the %d changed definition(s)\n", len(sel.Touched))
	} else {
		for _, c := range sel.Commands(12) {
			fmt.Println(c)
		}
	}
	if len(sel.Dispatch) > 0 {
		fmt.Println("reached through an interface (grep won't find these call sites): " + sel.DispatchLine(20))
	}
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
	changed, err := testsel.ChangedGoLines(projectDir, ev.ToolInput.FilePath)
	if err != nil || len(changed) == 0 {
		return
	}
	db, err := store.OpenBackend(filepath.Join(projectDir, ".defn"))
	if err != nil {
		return
	}
	defer db.Close()
	sel, err := testsel.Select(db, projectDir, changed)
	if err != nil {
		return
	}
	note := sel.HookContext(800)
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
