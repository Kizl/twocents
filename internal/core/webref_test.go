package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// linkAdvisor answers once released and points at refs outside the repo.
type linkAdvisor struct {
	gate chan struct{}
	refs []string
}

func (l *linkAdvisor) Name() string     { return "links" }
func (l *linkAdvisor) Events() []string { return []string{EventTaskStarted, EventConsult} }
func (l *linkAdvisor) Review(_ context.Context, ev Event) ([]Finding, error) {
	<-l.gate
	kind := KindSuggestion
	if ev.Type == EventConsult {
		kind = KindAnswer
	}
	var out []Finding
	for _, r := range l.refs {
		out = append(out, Finding{Kind: kind, Rule: "r", Ref: r, Message: "at " + r, Confidence: 0.9})
	}
	return out, nil
}

func links(refs ...string) (*Engine, *linkAdvisor) {
	l := &linkAdvisor{gate: make(chan struct{}, 9), refs: refs}
	return NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{l} }), nil), l
}

func TestAdviceMayPointToAnHTTPSLink(t *testing.T) {
	good := "https://example.com/queue"
	bad := []string{"http://example.com/a", "file:///etc/hosts", "https://", "https://user:pw@example.com/", "https://example.com/a b", "javascript:alert(1)"}
	e, l := links(append(bad, good)...)
	l.gate <- struct{}{}
	out := e.TaskStarted(t.TempDir(), "", "s", "build a queue")
	if !strings.Contains(out, "see: "+good) {
		t.Fatalf("link was dropped: %q", out)
	}
	for _, b := range bad {
		if strings.Contains(out, "at "+b+"\n") {
			t.Errorf("accepted %q", b)
		}
	}
}

func TestConsultSaysWhenAnAnswerIsStillComing(t *testing.T) {
	e, l := links("https://example.com/queue")
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".skill-issue"), 0o755)
	os.WriteFile(filepath.Join(root, ".skill-issue/config.json"), []byte(`{"consult_wait_ms": 50}`), 0o644)
	if out := e.Consult(root, "", "s", "what exists?"); !strings.Contains(out, "still working") || strings.Contains(out, "nothing concrete") {
		t.Fatalf("got %q", out)
	}
	l.gate <- struct{}{}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(e.Deliver(root, "s"), "see: https://example.com/queue") {
			return
		}
	}
	t.Fatal("the late answer never arrived")
}
