package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/defn/internal/store"
)

// TestWriteMCPConfigForProject_DefaultNoLLMOpsFlag confirms the
// common case (no --no-summaries) writes no DEFN_LLM_OPS entry at
// all, preserving today's default-enabled behavior.
func TestWriteMCPConfigForProject_DefaultNoLLMOpsFlag(t *testing.T) {
	dir := t.TempDir()
	writeMCPConfigForProject(dir, "/usr/local/bin/defn", filepath.Join(dir, ".defn", "defn.db"), false)

	data, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil {
		t.Fatalf("read .mcp.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal .mcp.json: %v", err)
	}
	env := cfg["mcpServers"].(map[string]any)["defn"].(map[string]any)["env"].(map[string]any)
	if _, ok := env["DEFN_LLM_OPS"]; ok {
		t.Errorf("expected no DEFN_LLM_OPS entry without --no-summaries, got: %+v", env)
	}
	if env["DEFN_DB"] == "" {
		t.Errorf("expected DEFN_DB to still be set, got: %+v", env)
	}
}

// TestWriteMCPConfigForProject_NoSummariesSetsEnvFlag is the #201
// regression: `defn init --no-summaries` should persist
// DEFN_LLM_OPS=0 into .mcp.json so every future spawned `defn serve`
// opts out of LLM-backed ops without the env var being set by hand.
func TestWriteMCPConfigForProject_NoSummariesSetsEnvFlag(t *testing.T) {
	dir := t.TempDir()
	writeMCPConfigForProject(dir, "/usr/local/bin/defn", filepath.Join(dir, ".defn", "defn.db"), true)

	data, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil {
		t.Fatalf("read .mcp.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal .mcp.json: %v", err)
	}
	defnServer := cfg["mcpServers"].(map[string]any)["defn"].(map[string]any)
	env := defnServer["env"].(map[string]any)
	if env["DEFN_LLM_OPS"] != "0" {
		t.Errorf("expected DEFN_LLM_OPS=0 in .mcp.json env, got: %+v", env)
	}
}

// TestWriteMCPConfigForProject_NoSummariesStickyAcrossPlainIngest is
// the other half of #201: a later call with noSummaries=false (the
// path `defn ingest` always takes, since its CLI doesn't parse
// --no-summaries) must NOT clear a previously-set DEFN_LLM_OPS=0 --
// that would silently re-enable a paid feature the user opted out of.
func TestWriteMCPConfigForProject_NoSummariesStickyAcrossPlainIngest(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".defn", "defn.db")
	writeMCPConfigForProject(dir, "/usr/local/bin/defn", dbPath, true)
	writeMCPConfigForProject(dir, "/usr/local/bin/defn", dbPath, false)

	data, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil {
		t.Fatalf("read .mcp.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal .mcp.json: %v", err)
	}
	env := cfg["mcpServers"].(map[string]any)["defn"].(map[string]any)["env"].(map[string]any)
	if env["DEFN_LLM_OPS"] != "0" {
		t.Errorf("expected DEFN_LLM_OPS=0 to survive a later noSummaries=false call, got: %+v", env)
	}
}

// TestMaybeWriteIngestConfig_ReindexSkipsWrites is the regression test
// for --reindex: reindex=true must write nothing, reindex=false must
// write the same config a plain ingest always has.
func TestMaybeWriteIngestConfig_ReindexSkipsWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".defn", "defn.db")

	maybeWriteIngestConfig(true, dir, dbPath)
	if _, err := os.Stat(filepath.Join(dir, ".mcp.json")); !os.IsNotExist(err) {
		t.Errorf("reindex=true: expected no .mcp.json, stat err: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "CLAUDE.md")); !os.IsNotExist(err) {
		t.Errorf("reindex=true: expected no CLAUDE.md, stat err: %v", err)
	}

	maybeWriteIngestConfig(false, dir, dbPath)
	if _, err := os.Stat(filepath.Join(dir, ".mcp.json")); err != nil {
		t.Errorf("reindex=false: expected .mcp.json to be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "CLAUDE.md")); err != nil {
		t.Errorf("reindex=false: expected CLAUDE.md to be written: %v", err)
	}
}

// TestWriteClaudeHooks_WritesScriptAndSettings guards the #241 fix:
// defn init previously never installed the UserPromptSubmit hook that
// grounds the #203 starter bundle in the real question -- every
// consuming project silently got the weaker per-op-arg fallback.
func TestWriteClaudeHooks_WritesScriptAndSettings(t *testing.T) {
	dir := t.TempDir()
	writeClaudeHooks(dir)

	if _, err := os.Stat(filepath.Join(dir, ".claude", "settings.json")); err == nil {
		t.Errorf("expected settings.json (commonly tracked in consuming repos) to be left untouched -- #328")
	}
	if _, err := os.Stat(filepath.Join(dir, ".defn", "hooks", "defn-capture-question.sh")); err == nil {
		t.Error("the question-capture hook script must no longer be installed (starter bundle is off by default)")
	}

	settingsData, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
	if err != nil {
		t.Fatalf("read settings.local.json: %v", err)
	}
	var settings map[string]any
	if err := json.Unmarshal(settingsData, &settings); err != nil {
		t.Fatalf("unmarshal settings.local.json: %v", err)
	}
	hooks := settings["hooks"].(map[string]any)
	if _, ok := hooks["UserPromptSubmit"]; ok {
		t.Errorf("no UserPromptSubmit hook should be installed, got %+v", hooks["UserPromptSubmit"])
	}
	groups := hooks["PostToolUse"].([]any)
	if len(groups) != 1 {
		t.Fatalf("expected exactly 1 PostToolUse group, got %d: %+v", len(groups), groups)
	}
	group := groups[0].(map[string]any)
	if group["matcher"] != "Edit|Write|MultiEdit" {
		t.Errorf("matcher = %v, want Edit|Write|MultiEdit", group["matcher"])
	}
	cmd := group["hooks"].([]any)[0].(map[string]any)["command"].(string)
	if !strings.HasSuffix(cmd, " tests --hook") || !strings.HasPrefix(cmd, `"/`) {
		t.Errorf("expected a quoted absolute defn path running `tests --hook`, got %q", cmd)
	}
}

// TestWriteClaudeHooks_IdempotentNoDuplicateEntry confirms repeat
// calls (defn init followed by defn ingest, or ingest run twice)
// don't pile up duplicate UserPromptSubmit hook entries.
func TestWriteClaudeHooks_IdempotentNoDuplicateEntry(t *testing.T) {
	dir := t.TempDir()
	writeClaudeHooks(dir)
	first, _ := os.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
	writeClaudeHooks(dir)
	writeClaudeHooks(dir)

	data, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
	if err != nil {
		t.Fatalf("read settings.local.json: %v", err)
	}
	if string(data) != string(first) {
		t.Errorf("repeat calls changed the file:\n%s\nvs first:\n%s", data, first)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("unmarshal settings.local.json: %v", err)
	}
	groups := settings["hooks"].(map[string]any)["PostToolUse"].([]any)
	if len(groups) != 1 {
		t.Errorf("expected 1 PostToolUse group after 3 calls, got %d: %+v", len(groups), groups)
	}
}

// TestWriteClaudeHooks_PreservesExistingHooksAndSettings confirms an
// existing .claude/settings.local.json (the user's own hooks, or
// another tool's) survives untouched -- writeClaudeHooks must merge,
// not overwrite. #328: writes to settings.local.json (gitignored),
// not settings.json (commonly tracked), so this seeds the file defn
// actually merges into.
func TestWriteClaudeHooks_PreservesExistingHooksAndSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	// An older defn install (its question-capture entry sharing a group
	// with another tool's hook) next to unrelated user settings.
	existing := `{
		"permissions": {"allow": ["Bash(go test *)"]},
		"hooks": {
			"UserPromptSubmit": [
				{"hooks": [{"type": "command", "command": "echo other-tool-hook"}]},
				{"hooks": [{"type": "command", "command": "bash ${CLAUDE_PROJECT_DIR}/.defn/hooks/defn-capture-question.sh"}]}
			],
			"PreToolUse": [
				{"matcher": "Write|Edit", "hooks": [{"type": "command", "command": "echo guard"}]}
			],
			"PostToolUse": [
				{"matcher": "Edit", "hooks": [{"type": "command", "command": "echo fmt"}]}
			]
		}
	}`
	if err := os.WriteFile(filepath.Join(dir, ".claude", "settings.local.json"), []byte(existing), 0644); err != nil {
		t.Fatal(err)
	}

	writeClaudeHooks(dir)

	data, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
	if err != nil {
		t.Fatalf("read settings.local.json: %v", err)
	}
	s := string(data)
	for _, want := range []string{"Bash(go test *)", "echo other-tool-hook", "echo guard", "echo fmt", " tests --hook"} {
		if !strings.Contains(s, want) {
			t.Errorf("expected %q to be present after the merge:\n%s", want, s)
		}
	}
	if strings.Contains(s, "defn-capture-question.sh") {
		t.Errorf("defn's old question-capture entry should be removed:\n%s", s)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if n := len(settings["hooks"].(map[string]any)["UserPromptSubmit"].([]any)); n != 1 {
		t.Errorf("the emptied defn group should be dropped, leaving 1 UserPromptSubmit group; got %d", n)
	}
}

// TestWriteGitignore_IgnoresClaudeSettingsLocal guards #328: defn's own
// scaffolding must not depend on the consuming repo already ignoring
// .claude/settings.local.json (the file writeClaudeHooks writes its
// hook entry into) -- an uncommitted .gitignore entry would leave that
// file eligible to be accidentally committed.
func TestWriteGitignore_IgnoresClaudeSettingsLocal(t *testing.T) {
	dir := t.TempDir()
	writeGitignore(dir)

	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if !strings.Contains(string(data), ".claude/settings.local.json") {
		t.Errorf("expected .gitignore to ignore .claude/settings.local.json, got:\n%s", data)
	}
}

// TestPreviouslyIngested_GatesReingestConfigWrites: a fresh DB counts as
// a first ingest (project setup allowed); once an ingest has completed,
// re-ingests and syncs must leave CLAUDE.md/.mcp.json/hooks alone.
func TestPreviouslyIngested_GatesReingestConfigWrites(t *testing.T) {
	db, err := store.OpenBackend(filepath.Join(t.TempDir(), ".defn"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if previouslyIngested(db) {
		t.Fatal("fresh DB reported as previously ingested")
	}
	if err := db.SetMeta("last_ingest", "1765000000"); err != nil {
		t.Fatal(err)
	}
	if !previouslyIngested(db) {
		t.Error("DB with last_ingest set should count as previously ingested")
	}
}

// TestWriteCLAUDEMDSection_CurrentSectionIsNotRewritten: re-running setup
// against a CLAUDE.md whose defn section is already current must not
// rewrite (and re-stamp) the tracked file.
func TestWriteCLAUDEMDSection_CurrentSectionIsNotRewritten(t *testing.T) {
	dir := t.TempDir()
	writeCLAUDEMDSection(dir)
	p := filepath.Join(dir, "CLAUDE.md")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	writeCLAUDEMDSection(dir)
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Errorf("CLAUDE.md was rewritten although its defn section was already current")
	}
}

// TestRefreshInstalledProjectConfig_UpdatesOnlyWhatExists: a re-ingest
// refreshes an existing defn section and hook script, but never adds a
// section to a CLAUDE.md without one, nor creates .mcp.json/settings.
func TestRefreshInstalledProjectConfig_UpdatesOnlyWhatExists(t *testing.T) {
	bare := t.TempDir()
	userMD := "# my project\n\nno defn here.\n"
	if err := os.WriteFile(filepath.Join(bare, "CLAUDE.md"), []byte(userMD), 0644); err != nil {
		t.Fatal(err)
	}
	userSettings := `{"permissions": {"allow": ["Bash(ls)"]}}`
	if err := os.MkdirAll(filepath.Join(bare, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, ".claude", "settings.local.json"), []byte(userSettings), 0644); err != nil {
		t.Fatal(err)
	}
	refreshInstalledProjectConfig(bare)
	if got, _ := os.ReadFile(filepath.Join(bare, "CLAUDE.md")); string(got) != userMD {
		t.Errorf("CLAUDE.md without a defn section was modified:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(bare, ".claude", "settings.local.json")); string(got) != userSettings {
		t.Errorf("settings without any defn hook were modified:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(bare, ".mcp.json")); !os.IsNotExist(err) {
		t.Error(".mcp.json was created by a refresh")
	}

	adopted := t.TempDir()
	stale := userMD + "\n<!-- defn:begin -->\nold guidance\n<!-- defn:end -->\n"
	if err := os.WriteFile(filepath.Join(adopted, "CLAUDE.md"), []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}
	oldHooks := `{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "bash ${CLAUDE_PROJECT_DIR}/.defn/hooks/defn-capture-question.sh"}]}]}}`
	if err := os.MkdirAll(filepath.Join(adopted, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adopted, ".claude", "settings.local.json"), []byte(oldHooks), 0644); err != nil {
		t.Fatal(err)
	}
	refreshInstalledProjectConfig(adopted)
	got, _ := os.ReadFile(filepath.Join(adopted, "CLAUDE.md"))
	if strings.Contains(string(got), "old guidance") || !strings.HasPrefix(string(got), userMD) {
		t.Errorf("existing defn section not refreshed in place:\n%s", got)
	}
	s, _ := os.ReadFile(filepath.Join(adopted, ".claude", "settings.local.json"))
	if strings.Contains(string(s), "defn-capture-question.sh") || !strings.Contains(string(s), " tests --hook") {
		t.Errorf("an existing defn hook install was not migrated to the tests hook:\n%s", s)
	}
}

// TestDefnClaudeMDSection_ShortAndNeverSteersAwayFromNativeTools locks in
// the 2026-12-10 redesign: the installed section is short, names the
// test-selection entry points, and does not tell the agent to avoid
// Read/Grep/Edit (measured as a cost) or warn that defn may overwrite
// its edits.
func TestDefnClaudeMDSection_ShortAndNeverSteersAwayFromNativeTools(t *testing.T) {
	section := defnClaudeMDSection()
	if n := strings.Count(section, "\n"); n > 16 {
		t.Errorf("section is %d lines; the redesign caps it near 10", n)
	}
	for _, want := range []string{"defn tests", "defn tests --for", "impact"} {
		if !strings.Contains(section, want) {
			t.Errorf("section should mention %q:\n%s", want, section)
		}
	}
	for _, banned := range []string{"not Read", "NOT Read", "defn-go-guard", "overwrite"} {
		if strings.Contains(section, banned) {
			t.Errorf("section must not contain %q:\n%s", banned, section)
		}
	}
}
