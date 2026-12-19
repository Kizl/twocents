// Package connect wires twocents into a harness's own config. Users never edit
// hook entries by hand.
package connect

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const marker = " hook claude " // identifies our entries for idempotent re-install/uninstall

// Claude writes (or removes) twocents's hook entries in a Claude Code settings
// file, preserving everything else. Cursor reads the same file.
func Claude(settingsPath, exe string, remove bool) error {
	data := map[string]any{}
	if b, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(b, &data); err != nil {
			return fmt.Errorf("%s is not valid JSON: %w", settingsPath, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	hooks, _ := data["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for event, v := range hooks {
		groups, _ := v.([]any)
		var kept []any
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			var keepHooks []any
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if cmd, _ := hm["command"].(string); !strings.Contains(cmd, marker) {
					keepHooks = append(keepHooks, h)
				}
			}
			if len(keepHooks) > 0 {
				gm["hooks"] = keepHooks
				kept = append(kept, gm)
			}
		}
		if len(kept) > 0 {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}
	if !remove {
		q := shellQuote(exe)
		add := func(event, matcher, sub string, timeout int, background bool) {
			h := map[string]any{"type": "command", "command": q + marker + sub, "timeout": timeout}
			if background {
				h["asyncRewake"] = true
			}
			g := map[string]any{"hooks": []any{h}}
			if matcher != "" {
				g["matcher"] = matcher
			}
			list, _ := hooks[event].([]any)
			hooks[event] = append(list, g)
		}
		// Advisors hear when a session starts, resumes, is compacted or ends, to manage what they remember of it.
		add("SessionStart", "", "session-start", 5, false)
		add("SessionEnd", "", "session-end", 5, false)
		add("UserPromptSubmit", "", "user-prompt-submit", 10, false)
		// Only for our own MCP tools: lets their calls be routed to the right session.
		add("PreToolUse", "mcp__twocents__.*", "pre-tool-use", 5, false)
		add("PostToolUse", "*", "post-tool-use", 10, false)
		// The agent waits for required rules. The other reviews finish in the
		// background and wake it only if they found something. Where background
		// hooks aren't supported (claude -p, older versions), both run as normal
		// hooks, so the agent waits for everything.
		add("Stop", "", "stop-required", 120, false)
		add("Stop", "", "stop-rest", 120, true)
	}
	if len(hooks) > 0 {
		data["hooks"] = hooks
	} else {
		delete(data, "hooks")
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(data, "", "  ")
	return os.WriteFile(settingsPath, append(b, '\n'), 0o644)
}

// Portable is the command to write into files a repo commits: plain "twocents"
// when that name on PATH is this same binary, so the entries work on a
// teammate's machine and don't carry this one's home path. Otherwise exe, and
// false.
func Portable(exe string) (string, bool) {
	found, err := exec.LookPath("twocents")
	if err != nil {
		return exe, false
	}
	if found, err = filepath.EvalSymlinks(found); err != nil {
		return exe, false
	}
	if abs, err := filepath.Abs(found); err == nil {
		found = abs
	}
	a, errA := os.Stat(found)
	b, errB := os.Stat(exe)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return exe, false
	}
	return "twocents", true
}

func shellQuote(s string) string {
	if !strings.ContainsAny(s, " '\"\\$`!*?[](){};&|<>#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ProjectMCP adds (or removes) the twocents MCP server in a project's
// .mcp.json, which Claude Code reads for project-scoped MCP servers.
func ProjectMCP(path, exe string, remove bool) error {
	data := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &data); err != nil {
			return fmt.Errorf("%s is not valid JSON: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	servers, _ := data["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if remove {
		delete(servers, "twocents")
	} else {
		servers["twocents"] = map[string]any{"command": exe, "args": []string{"mcp"}}
	}
	if len(servers) == 0 {
		delete(data, "mcpServers")
	} else {
		data["mcpServers"] = servers
	}
	if len(data) == 0 {
		if remove {
			os.Remove(path)
		}
		return nil
	}
	b, _ := json.MarshalIndent(data, "", "  ")
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ClaudeUserMCP registers the MCP server for every project via the claude CLI.
func ClaudeUserMCP(exe string, remove bool) (string, error) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		return "", fmt.Errorf("claude CLI not found; run: claude mcp add --scope user twocents -- %s mcp", shellQuote(exe))
	}
	exec.Command(claude, "mcp", "remove", "--scope", "user", "twocents").Run() // idempotent
	if remove {
		return "removed from user scope", nil
	}
	out, err := exec.Command(claude, "mcp", "add", "--scope", "user", "twocents", "--", exe, "mcp").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("claude mcp add failed: %v: %s", err, out)
	}
	return "registered for all projects (user scope)", nil
}
