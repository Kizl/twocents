package core

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kizl/skill-issue/internal/audit"
)

func TestQuotedLine(t *testing.T) {
	added := []AddedLine{{1, "  try {"}, {2, "  } catch (e) {}"}, {3, "  return null;"}, {4, "  x = load(a)"}, {5, "  y = load(a) + 1"}}
	for quote, want := range map[string]int{
		"} catch (e) {}":           2,
		"catch (e) {}":             2, // left off the brace
		"return null;\n}":          3, // quoted the next line too
		"x = load(a)":              4, // an exact line wins over a partial one
		"x = l":                    0, // too short
		"= load(a)":                0, // in two lines
		"return undefined;":        0, // invented
		"return null; // and more": 0,
		"":                         0,
	} {
		l, ok := QuotedLine(added, quote)
		if l.Line != want || ok != (want != 0) {
			t.Errorf("%q: got line %d, want %d", quote, l.Line, want)
		}
	}
}

// auditAdvisor flags lines containing BAD, and makes one recorded model call per review.
type auditAdvisor struct{}

func (auditAdvisor) Name() string     { return "rules" }
func (auditAdvisor) Events() []string { return []string{EventFileChanged} }
func (auditAdvisor) Review(ctx context.Context, ev Event) ([]Finding, error) {
	RecordCall(ctx, audit.Call{Rule: "style", RuleText: "no BAD", Response: "raw"})
	var out []Finding
	for _, l := range ev.Added {
		if strings.Contains(l.Text, "BAD") {
			out = append(out, Finding{Rule: "style/no-bad", Evidence: l.Text, Confidence: 1})
		}
	}
	return out, nil
}

func TestAuditTrail(t *testing.T) {
	t.Setenv("SKILL_ISSUE_HOME", t.TempDir())
	root, dir := t.TempDir(), filepath.Join(t.TempDir(), "audit")
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{auditAdvisor{}} }), log.New(io.Discard, "", 0))
	e.Audit = audit.Open(dir, 0, nil)
	edit := func(text string) string {
		os.WriteFile(filepath.Join(root, "a.py"), []byte(text), 0o644)
		e.FileChanged(root, "s", "a.py")
		for i := 0; i < 200 && e.Inflight() > 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		return e.Deliver(root, "s")
	}
	told := edit("x = BAD\n")
	edit("x = 1\n")
	e.Stop(root, "s", false)

	recs, bad, err := audit.Read(dir, time.Time{})
	if err != nil || bad != 0 {
		t.Fatal(bad, err)
	}
	st := audit.Stories(recs, nil)
	if len(st) != 1 {
		t.Fatalf("want one story, got %d", len(st))
	}
	s := st[0]
	if !strings.Contains(s.Event.Diff, "+x = BAD") || s.Review.Calls[0].Response != "raw" || len(s.Deliveries) != 1 || s.Deliveries[0].Text != told {
		t.Fatalf("incomplete story: %+v", s)
	}
	if audit.RuleText(dir, s.Review.Calls[0].RuleSHA) != "no BAD" {
		t.Fatal("the rule text used was not kept")
	}
	if len(s.Outcomes) != 1 || s.Outcome() != audit.Fixed || !strings.Contains(s.Edits[s.Outcomes[0].Event].Diff, "+x = 1") {
		t.Fatalf("the fix is not linked to its edit: %+v", s.Outcomes)
	}
}

func TestStatus(t *testing.T) {
	root := t.TempDir()
	f := &Finding{Kind: KindViolation, Rule: "r/no-io", File: "a.ts", Evidence: "fs.rm(p);"}
	for text, want := range map[string]string{
		"  fs.rm(p);\n":      "open",
		"  deps.fs.rm(p);\n": StateResolved,
		"  fs.rm(p); // skill-issue: allow no-io needed\n":              StateOverridden,
		"  // skill-issue: allow no-io needed\n  fs.rm(p);\n":           StateOverridden,
		"  fs.rm(p);\n  // skill-issue: allow rules/r/no-io needed\n":   StateOverridden,
		"  fs.rm(p);\n  x(); // skill-issue: allow no-io for x only\n":  "open",
		"  fs.rm(p);\n  // skill-issue: allow another-rule\n":           "open",
		"  fs.rm(p); // skill-issue: allow no-io once\n\n  fs.rm(p);\n": "open",
	} {
		os.WriteFile(filepath.Join(root, "a.ts"), []byte(text), 0o644)
		if got := status(root, f); got != want {
			t.Errorf("%q: got %s, want %s", text, got, want)
		}
	}
}
