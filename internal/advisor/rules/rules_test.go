package rules

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/skill-issue/skill-issue/internal/core"
)

type recordingModel struct {
	mu      sync.Mutex
	prompts []string
	reply   string
}

func (m *recordingModel) Complete(_ context.Context, _, prompt string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prompts = append(m.prompts, prompt)
	return m.reply, nil
}

func TestReviewAppliesMatchingRulesOnly(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".skill-issue", "rules"), 0o755)
	os.MkdirAll(filepath.Join(root, ".claude", "skills", "sql"), 0o755)
	os.WriteFile(filepath.Join(root, ".skill-issue", "rules", "py.md"),
		[]byte("---\nname: py\npaths: [\"**/*.py\"]\nenforcement: required\n---\n1. `no-print`: no print\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".claude", "skills", "sql", "SKILL.md"),
		[]byte("---\nname: sql\npaths: migrations/**, **/*.sql\n---\nsql rules\n"), 0o644)

	m := &recordingModel{reply: "Sure:\n[{\"rule\":\"no-print\",\"evidence\":\"print(1)\",\"message\":\"m\",\"fix\":\"f\",\"confidence\":0.9}]"}
	a := New(root, core.DefaultConfig(), m)
	ev := core.Event{Type: core.EventFileChanged, File: "src/app.py", Diff: "+print(1)\n",
		Added: []core.AddedLine{{Line: 1, Text: "print(1)"}}}
	got, err := a.Review(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.prompts) != 1 || !strings.Contains(m.prompts[0], "## Rules: py") {
		t.Fatalf("expected only the py rules to run, prompts=%d", len(m.prompts))
	}
	if len(got) != 1 || got[0].Rule != "py/no-print" || got[0].Enforcement != core.Required {
		t.Fatalf("got %+v", got)
	}

	m.prompts = nil
	ev.File = "migrations/001.sql"
	a.Review(context.Background(), ev)
	if len(m.prompts) != 1 || !strings.Contains(m.prompts[0], "## Rules: sql") {
		t.Fatalf("SKILL.md rules not applied to sql file")
	}
}

func TestParseTolerance(t *testing.T) {
	if len(Parse("no json here")) != 0 || len(Parse("[]")) != 0 || len(Parse("[not json]")) != 0 {
		t.Fatal("expected empty")
	}
	got := Parse("```json\n[{\"rule\":\"r\",\"evidence\":\"e\",\"confidence\":0.8},{\"rule\":\"\",\"evidence\":\"e\"}]\n```")
	if len(got) != 1 || got[0].Rule != "r" {
		t.Fatalf("got %+v", got)
	}
}
