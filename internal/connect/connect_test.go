package connect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeIdempotentAndPreserving(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	existing := `{"model":"opus","hooks":{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"prettier"}]}]}}`
	os.WriteFile(p, []byte(existing), 0o644)

	for i := 0; i < 2; i++ {
		if err := Claude(p, "/opt/my tools/twocents", false); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	if strings.Count(s, "hook claude post-tool-use") != 1 || strings.Count(s, "hook claude stop-required") != 1 ||
		strings.Count(s, "hook claude stop-rest") != 1 || strings.Count(s, `"asyncRewake": true`) != 1 ||
		strings.Count(s, "hook claude user-prompt-submit") != 1 || strings.Count(s, "hook claude pre-tool-use") != 1 ||
		strings.Count(s, "hook claude session-start") != 1 || strings.Count(s, "hook claude session-end") != 1 {
		t.Fatalf("not idempotent:\n%s", s)
	}
	if !strings.Contains(s, `"matcher": "mcp__twocents__.*"`) {
		t.Fatalf("pre-tool-use should only match twocents's MCP tools:\n%s", s)
	}
	if !strings.Contains(s, "prettier") || !strings.Contains(s, `"model": "opus"`) {
		t.Fatalf("clobbered existing settings:\n%s", s)
	}
	if !strings.Contains(s, `'/opt/my tools/twocents' hook claude`) {
		t.Fatalf("path not quoted:\n%s", s)
	}

	if err := Claude(p, "/opt/my tools/twocents", true); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(p)
	var v map[string]any
	json.Unmarshal(b, &v)
	if strings.Contains(string(b), "hook claude") || !strings.Contains(string(b), "prettier") {
		t.Fatalf("remove failed:\n%s", b)
	}
}

func TestProjectMCP(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".mcp.json")
	os.WriteFile(p, []byte(`{"mcpServers":{"other":{"command":"x"}}}`), 0o644)
	if err := ProjectMCP(p, "/bin/twocents", false); err != nil {
		t.Fatal(err)
	}
	ProjectMCP(p, "/bin/twocents", false)
	b, _ := os.ReadFile(p)
	if strings.Count(string(b), `"twocents"`) != 1 || !strings.Contains(string(b), `"other"`) || !strings.Contains(string(b), `"mcp"`) {
		t.Fatalf("%s", b)
	}
	ProjectMCP(p, "/bin/twocents", true)
	b, _ = os.ReadFile(p)
	if strings.Contains(string(b), "twocents") || !strings.Contains(string(b), "other") {
		t.Fatalf("remove: %s", b)
	}
}

func TestPortable(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	exe := filepath.Join(bin, "twocents")
	os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755)
	other := filepath.Join(dir, "other-twocents")
	os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755)
	linked := filepath.Join(dir, "links")
	os.MkdirAll(linked, 0o755)
	os.Symlink(exe, filepath.Join(linked, "twocents"))

	for _, c := range []struct {
		name, path, exe, want string
		ok                    bool
	}{
		{"this binary is on PATH", bin, exe, "twocents", true},
		{"PATH reaches it through a symlink", linked, exe, "twocents", true},
		{"a different twocents is on PATH", bin, other, other, false},
		{"none on PATH", filepath.Join(dir, "empty"), exe, exe, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("PATH", c.path)
			got, ok := Portable(c.exe)
			if got != c.want || ok != c.ok {
				t.Fatalf("Portable(%s) = %q, %v; want %q, %v", c.exe, got, ok, c.want, c.ok)
			}
		})
	}

	// Switching an installed repo to the plain name replaces the old entries.
	p := filepath.Join(dir, "settings.json")
	Claude(p, exe, false)
	Claude(p, "twocents", false)
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), exe) || strings.Count(string(b), "twocents hook claude post-tool-use") != 1 {
		t.Fatalf("old entries left behind:\n%s", b)
	}
}
