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
		if err := Claude(p, "/opt/my tools/skill-issue", false); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	if strings.Count(s, "hook claude post-tool-use") != 1 || strings.Count(s, "hook claude stop-required") != 1 ||
		strings.Count(s, "hook claude stop-rest") != 1 || strings.Count(s, `"asyncRewake": true`) != 1 ||
		strings.Count(s, "hook claude user-prompt-submit") != 1 || strings.Count(s, "hook claude pre-tool-use") != 1 {
		t.Fatalf("not idempotent:\n%s", s)
	}
	if !strings.Contains(s, `"matcher": "mcp__skill-issue__.*"`) {
		t.Fatalf("pre-tool-use should only match skill-issue's MCP tools:\n%s", s)
	}
	if !strings.Contains(s, "prettier") || !strings.Contains(s, `"model": "opus"`) {
		t.Fatalf("clobbered existing settings:\n%s", s)
	}
	if !strings.Contains(s, `'/opt/my tools/skill-issue' hook claude`) {
		t.Fatalf("path not quoted:\n%s", s)
	}

	if err := Claude(p, "/opt/my tools/skill-issue", true); err != nil {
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
	if err := ProjectMCP(p, "/bin/skill-issue", false); err != nil {
		t.Fatal(err)
	}
	ProjectMCP(p, "/bin/skill-issue", false)
	b, _ := os.ReadFile(p)
	if strings.Count(string(b), `"skill-issue"`) != 1 || !strings.Contains(string(b), `"other"`) || !strings.Contains(string(b), `"mcp"`) {
		t.Fatalf("%s", b)
	}
	ProjectMCP(p, "/bin/skill-issue", true)
	b, _ = os.ReadFile(p)
	if strings.Contains(string(b), "skill-issue") || !strings.Contains(string(b), "other") {
		t.Fatalf("remove: %s", b)
	}
}
