package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func writeProjectConfig(modulePath, absBin, absDB string, noSummaries bool) {
	writeMCPConfigForProject(modulePath, absBin, absDB, noSummaries)
	writeCodexConfig(modulePath, absBin, absDB)
	writeGitignore(modulePath)
	writeCLAUDEMDSection(modulePath)
	writeClaudeHooks(modulePath)
}

func writeCodexConfig(modulePath, absBin, absDB string) {
	codexDir := filepath.Join(modulePath, ".codex")
	codexPath := filepath.Join(codexDir, "config.toml")
	if _, err := os.Stat(codexPath); !os.IsNotExist(err) {
		return
	}
	os.MkdirAll(codexDir, 0755)
	codexConfig := fmt.Sprintf(`[mcp_servers.defn]
command = %q
args = ["serve"]

[mcp_servers.defn.env]
DEFN_DB = %q
`, absBin, absDB)
	if err := os.WriteFile(codexPath, []byte(codexConfig), 0644); err == nil {
		fmt.Fprintf(os.Stderr, "wrote Codex config to %s\n", codexPath)
	}
}

func writeGitignore(modulePath string) {
	gitignorePath := filepath.Join(modulePath, ".gitignore")
	gitignoreContent, _ := os.ReadFile(gitignorePath)
	if strings.Contains(string(gitignoreContent), ".defn") {
		return
	}
	f, err := os.OpenFile(gitignorePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	if len(gitignoreContent) > 0 && !strings.HasSuffix(string(gitignoreContent), "\n") {
		f.WriteString("\n")
	}
	// #328: settings.local.json is where writeClaudeHooks installs defn's
	// own hook entry -- Claude Code's own convention treats it as
	// machine-local and gitignored, but that's not guaranteed to already
	// be true in every consuming repo, so defn's own scaffolding
	// shouldn't depend on the project already having the right rule.
	f.WriteString("\n# defn database\n.defn/\n.codex/\n.claude/settings.local.json\n")
}

// writeCLAUDEMDSection ensures the CLAUDE.md at modulePath contains
// the current defn section. Sentinel markers <!-- defn:begin --> and
// <!-- defn:end --> bound the tool-owned block so re-invocation
// replaces the section in place without disturbing user content
// outside it.
func writeCLAUDEMDSection(modulePath string) {
	claudeMDPath := filepath.Join(modulePath, "CLAUDE.md")
	defnSection := defnClaudeMDSection()
	existing, err := os.ReadFile(claudeMDPath)
	if err != nil {
		if werr := os.WriteFile(claudeMDPath, []byte(defnSection), 0644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", claudeMDPath, werr)
			return
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", claudeMDPath)
		return
	}
	content := string(existing)
	const beginMarker = "<!-- defn:begin -->"
	const endMarker = "<!-- defn:end -->"
	bi := strings.Index(content, beginMarker)
	if bi < 0 {
		sep := "\n\n"
		if strings.HasSuffix(content, "\n\n") {
			sep = ""
		} else if strings.HasSuffix(content, "\n") {
			sep = "\n"
		}
		if werr := os.WriteFile(claudeMDPath, []byte(content+sep+defnSection), 0644); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", claudeMDPath, werr)
			return
		}
		fmt.Fprintf(os.Stderr, "appended defn section to %s\n", claudeMDPath)
		return
	}
	ei := strings.Index(content[bi:], endMarker)
	if ei < 0 {
		fmt.Fprintf(os.Stderr, "warning: found %s but no %s in %s — skipping update\n", beginMarker, endMarker, claudeMDPath)
		return
	}
	after := content[bi+ei+len(endMarker):]
	// defnSection carries its own trailing newline after the end marker;
	// without dropping the existing one, every update grew the file by a
	// blank line and never compared equal to what was already there.
	if strings.HasSuffix(defnSection, "\n") {
		after = strings.TrimPrefix(after, "\n")
	}
	updated := content[:bi] + defnSection + after
	if updated == content {
		return // already current -- don't rewrite (and re-stamp) a tracked file for nothing
	}
	if werr := os.WriteFile(claudeMDPath, []byte(updated), 0644); werr != nil {
		fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", claudeMDPath, werr)
		return
	}
	fmt.Fprintf(os.Stderr, "updated defn section in %s\n", claudeMDPath)
}

// writeMCPConfigForProject writes/updates .mcp.json at modulePath
// to include the defn server pointed at absDB via absBin. Idempotent
// — preserves other MCP servers already declared in the file, and
// preserves any env vars already set on the defn entry itself (so a
// prior --no-summaries opt-out survives a later plain `ingest`
// rewrite instead of being silently clobbered).
//
// noSummaries sets DEFN_LLM_OPS=0 (#201). Sticky: passing false on a
// later call does NOT clear a previously-set DEFN_LLM_OPS -- ingest's
// idempotent config rewrite must never silently re-enable a paid
// feature the user explicitly opted out of.
func writeMCPConfigForProject(modulePath, absBin, absDB string, noSummaries bool) {
	mcpPath := filepath.Join(modulePath, ".mcp.json")
	mcpConfig := map[string]any{}
	if data, err := os.ReadFile(mcpPath); err == nil {
		json.Unmarshal(data, &mcpConfig)
	}
	mcpServers, _ := mcpConfig["mcpServers"].(map[string]any)
	if mcpServers == nil {
		mcpServers = map[string]any{}
	}

	env := map[string]string{}
	if existing, ok := mcpServers["defn"].(map[string]any); ok {
		if existingEnv, ok := existing["env"].(map[string]any); ok {
			for k, v := range existingEnv {
				if s, ok := v.(string); ok {
					env[k] = s
				}
			}
		}
	}
	env["DEFN_DB"] = absDB
	if noSummaries {
		env["DEFN_LLM_OPS"] = "0"
	}

	mcpServers["defn"] = map[string]any{
		"command": absBin,
		"args":    []string{"serve"},
		"env":     env,
	}
	mcpConfig["mcpServers"] = mcpServers
	mcpJSON, _ := json.MarshalIndent(mcpConfig, "", "  ")
	if err := os.WriteFile(mcpPath, mcpJSON, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", mcpPath, err)
		return
	}
	fmt.Fprintf(os.Stderr, "wrote MCP config to %s\n", mcpPath)
}

// defnBinaryPath returns the absolute path to the defn executable
// running this process, resolving symlinks so the path is stable
// across upgrades.
func defnBinaryPath() string {
	absBin, _ := os.Executable()
	if absBin == "" {
		if p, err := exec.LookPath("defn"); err == nil {
			absBin = p
		} else {
			absBin = "defn"
		}
	}
	if resolved, err := filepath.EvalSymlinks(absBin); err == nil {
		absBin = resolved
	}
	return absBin
}

// writeClaudeHooks installs defn's Claude Code hook into the project's
// .claude/settings.local.json: a PostToolUse hook on Edit/Write/MultiEdit
// that runs `defn tests --hook`, which -- only when there is something
// to say -- tells the agent which tests reach the Go code it just
// changed and which callers reach it through an interface (the two
// things grep and the compiler don't show). Redesign 2026-12-10: defn's
// information is delivered passively instead of asking the agent to
// call defn instead of its native tools.
//
// It also removes defn's old UserPromptSubmit question-capture entry,
// which only fed the starter bundle (off by default now; it leaked one
// session's prompt into another's answers). Nothing else is touched.
//
// #328: settings.local.json (defn's own gitignored per-machine file),
// never the commonly-tracked settings.json. The command holds the
// absolute path of this defn binary, same as .mcp.json's entry.
// Idempotent; preserves every other hook and setting.
func writeClaudeHooks(modulePath string) {
	settingsPath := filepath.Join(modulePath, ".claude", "settings.local.json")
	settings := map[string]any{}
	if data, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s is not valid JSON; leaving it alone: %v\n", settingsPath, err)
			return
		}
	}
	absBin, err := os.Executable()
	if err != nil {
		absBin = "defn"
	}
	if !setDefnHooks(settings, absBin) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create %s: %v\n", filepath.Dir(settingsPath), err)
		return
	}
	settingsJSON, _ := json.MarshalIndent(settings, "", "  ")
	if err := os.WriteFile(settingsPath, settingsJSON, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", settingsPath, err)
		return
	}
	fmt.Fprintf(os.Stderr, "wrote Claude Code hook config to %s\n", settingsPath)
}

// refreshInstalledProjectConfig updates the defn-owned pieces a project
// ALREADY has -- the marked CLAUDE.md section, defn's own entries in
// .claude/settings.local.json -- to the current binary's versions,
// without creating anything that is absent or touching .mcp.json. It's
// what a re-ingest or sync runs instead of writeProjectConfig: an
// upgrade still delivers new guidance and hooks to adopted projects,
// while a project that removed (or never had) them keeps it that way.
func refreshInstalledProjectConfig(modulePath string) {
	if data, err := os.ReadFile(filepath.Join(modulePath, "CLAUDE.md")); err == nil &&
		strings.Contains(string(data), "<!-- defn:begin -->") {
		writeCLAUDEMDSection(modulePath)
	}
	if data, err := os.ReadFile(filepath.Join(modulePath, ".claude", "settings.local.json")); err == nil &&
		(strings.Contains(string(data), "/.defn/hooks/defn-capture-question.sh") || strings.Contains(string(data), defnTestsHookSuffix)) {
		writeClaudeHooks(modulePath)
	}
}

// defnTestsHookSuffix identifies defn's PostToolUse hook entry
// regardless of which defn binary path its command names.
const defnTestsHookSuffix = " tests --hook"

// setDefnHooks edits a decoded settings.local.json in place so defn's
// hooks are exactly the current ones -- one PostToolUse
// `<absBin> tests --hook` entry, no question-capture entry -- and
// reports whether anything changed. Every non-defn hook is preserved.
func setDefnHooks(settings map[string]any, absBin string) bool {
	hooksSection, _ := settings["hooks"].(map[string]any)
	if hooksSection == nil {
		hooksSection = map[string]any{}
	}
	changed := false

	// Drop defn's old question-capture entry (and any group it empties).
	if groups, ok := hooksSection["UserPromptSubmit"].([]any); ok {
		var kept []any
		for _, g := range groups {
			group, ok := g.(map[string]any)
			if !ok {
				kept = append(kept, g)
				continue
			}
			entries, _ := group["hooks"].([]any)
			var keptEntries []any
			for _, e := range entries {
				if entry, ok := e.(map[string]any); ok {
					if cmd, _ := entry["command"].(string); strings.Contains(cmd, "/.defn/hooks/defn-capture-question.sh") {
						changed = true
						continue
					}
				}
				keptEntries = append(keptEntries, e)
			}
			if len(keptEntries) == 0 && len(entries) > 0 {
				continue
			}
			group["hooks"] = keptEntries
			kept = append(kept, group)
		}
		if len(kept) == 0 {
			delete(hooksSection, "UserPromptSubmit")
		} else {
			hooksSection["UserPromptSubmit"] = kept
		}
	}

	// Ensure exactly one PostToolUse `tests --hook` entry, pointing at absBin.
	command := `"` + absBin + `"` + defnTestsHookSuffix
	post, _ := hooksSection["PostToolUse"].([]any)
	found := false
	for _, g := range post {
		group, ok := g.(map[string]any)
		if !ok {
			continue
		}
		entries, _ := group["hooks"].([]any)
		for _, e := range entries {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if cmd, _ := entry["command"].(string); strings.HasSuffix(cmd, defnTestsHookSuffix) {
				found = true
				if cmd != command {
					entry["command"] = command
					changed = true
				}
			}
		}
	}
	if !found {
		post = append(post, map[string]any{
			"matcher": "Edit|Write|MultiEdit",
			"hooks": []any{
				map[string]any{"type": "command", "command": command, "timeout": 10},
			},
		})
		hooksSection["PostToolUse"] = post
		changed = true
	}
	settings["hooks"] = hooksSection
	return changed
}
