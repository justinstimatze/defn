#!/bin/bash
# Claude Code hook: UserPromptSubmit -- fires once per user turn.
#
# #209/#241: two things defn's MCP server needs and can't get from tool
# args alone. Installed automatically by `defn init`/`defn ingest` into
# the consuming project's .claude/settings.json -- see writeClaudeHooks
# in cmd/defn/init.go. This file is the shipped copy (embedded into the
# defn binary); keep in sync with hooks/defn-capture-question.sh, this
# repo's own dev-only copy referenced from .claude/settings.local.json.
#
# 1. The real question. Every defn op only sees its own args (a name, a
#    pattern, or nothing) -- never the natural-language prompt that
#    prompted the call. The #203 starter bundle used to fall back to a
#    hardcoded "project structure" placeholder when called with no args
#    (e.g. a bare `overview`), which returned content unrelated to what
#    was actually asked and got correctly ignored -- at full token cost.
#    Stashing the raw prompt here lets appendStarter/handleContext use
#    the real intent instead of guessing.
#
# 2. A turn boundary. The MCP server has no built-in signal for "a new
#    turn started" -- session state persists across the whole
#    conversation. The circuit breaker (internal/mcp/turn_state.go)
#    needs to reset its per-turn call counter each turn rather than
#    accumulating across the whole session; bumping a token here once
#    per prompt gives it that signal cheaply.
#
# Writes into .defn/ in the current working directory (same scope as
# the project's own database). No-op if .defn/ doesn't exist -- not a
# defn project, or defn not yet initialized. No-op (safely, via stderr-
# suppressed jq failure) if jq isn't installed.

[ -d .defn ] || exit 0

INPUT=$(cat)
# jq -r (no slurp) processes stdin as a JSON-text stream: if Claude Code's
# --resume mode sends the hook a JSONL history of prior prompts alongside
# the new one, plain -r emits one line PER object, not one. Verified via
# reproduction on 2026-07-31: the naive form left .last-question holding
# all 10 turns of a bench concatenated instead of just the current one,
# which silently defeated the whole point of capturing "the real
# question" (the starter bundle bundled against all 10 turns' text at
# once instead of the one that mattered). Slurp (-s) + take the LAST
# object is robust whether stdin holds one JSON doc or many -- the
# current prompt is presumed to be whichever arrived last.
PROMPT=$(echo "$INPUT" | jq -rs '(.[-1].prompt // .[-1].user_prompt // .[-1].message // empty)' 2>/dev/null)
# Harness-generated turns (background-task completion notices, system
# reminders) arrive through UserPromptSubmit too, but they aren't the
# user's question: their task/tool IDs pass the starter bundle's
# identifier-shaped-token gate and used to re-arm it on a dump of
# unrelated defs every time a background job finished. Keep the last
# real question instead. (internal/mcp's lastUserQuestion filters the
# same shapes, for projects still running an older copy of this hook.)
case "$PROMPT" in
	"<task-notification>"*|"<system-reminder>"*|*"[SYSTEM NOTIFICATION - NOT USER INPUT]"*) PROMPT="" ;;
esac
[ -n "$PROMPT" ] && printf '%s' "$PROMPT" > .defn/.last-question

date +%s%N > .defn/.turn-token
exit 0
