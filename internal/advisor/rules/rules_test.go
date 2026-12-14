package rules

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Kizl/skill-issue/internal/core"
	"github.com/Kizl/skill-issue/internal/model"
)

type recordingModel struct {
	mu      sync.Mutex
	prompts []string
	models  []string
	reply   string
}

func (m *recordingModel) Complete(_ context.Context, r model.Request) (model.Reply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prompts = append(m.prompts, r.Prompt)
	m.models = append(m.models, r.Model)
	return model.Reply{Text: m.reply}, nil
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
	if got, err := Parse("[]"); len(got) != 0 || err != nil {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"no json here", "[not json]", ""} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q passed as a clean review", bad)
		}
	}
	tabbed, err := Parse("[\n\t{\"rule\": \"r\", \"evidence\": \"\ts.Put(i)\t// \\\"x\\\"\", \"confidence\": 0.9}\n]")
	if err != nil || len(tabbed) != 1 || tabbed[0].Evidence != "\ts.Put(i)\t// \"x\"" {
		t.Fatalf("raw tabs: %+v, %v", tabbed, err)
	}
	got, _ := Parse("```json\n[{\"rule\":\"r\",\"evidence\":\"e\",\"confidence\":0.8},{\"rule\":\"\",\"evidence\":\"e\"}]\n```")
	if len(got) != 1 || got[0].Rule != "r" {
		t.Fatalf("got %+v", got)
	}
}

func TestRuleModel(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".skill-issue", "rules"), 0o755)
	os.MkdirAll(filepath.Join(root, ".claude", "skills", "s"), 0o755)
	os.WriteFile(filepath.Join(root, ".skill-issue", "rules", "hard.md"), []byte("---\nmodel: claude-sonnet-5-5\n---\nx\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".claude", "skills", "s", "SKILL.md"), []byte("---\nmodel: opus\n---\nx\n"), 0o644)
	m := &recordingModel{reply: "[]"}
	New(root, core.DefaultConfig(), m).Review(context.Background(), core.Event{Type: core.EventFileChanged, File: "a.py",
		Diff: "+x\n", Added: []core.AddedLine{{Line: 1, Text: "x"}}})
	sort.Strings(m.models)
	if strings.Join(m.models, ",") != ",claude-sonnet-5-5" {
		t.Fatalf("want the rule's model, and a skill's own model setting ignored: %q", m.models)
	}
}
