package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// listener flags "bad" lines and keeps every outcome it is told.
type listener struct {
	mu        sync.Mutex
	outcomes  []Outcome
	subscribe bool
	reply     string // a note to send back when told an outcome
}

func (l *listener) Name() string { return "listener" }
func (l *listener) Events() []string {
	if l.subscribe {
		return []string{EventFileChanged, EventOutcome}
	}
	return []string{EventFileChanged}
}
func (l *listener) Review(_ context.Context, ev Event) ([]Finding, error) {
	if ev.Type == EventOutcome {
		l.mu.Lock()
		l.outcomes = append(l.outcomes, *ev.Outcome)
		l.mu.Unlock()
		if l.reply != "" {
			return []Finding{{Rule: "follow-up", Text: l.reply}}, nil
		}
		return nil, nil
	}
	var out []Finding
	for _, a := range ev.Added {
		if strings.Contains(a.Text, "bad") {
			out = append(out, Finding{Rule: "bad", Text: "remove it", Evidence: a.Text})
		}
	}
	return out, nil
}

func (l *listener) told() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, o := range l.outcomes {
		out = append(out, o.Result+":"+o.Rule+":"+o.Reason)
	}
	return out
}

func listening(t *testing.T, l *listener) (*Engine, string, func(string)) {
	root := t.TempDir()
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{l} }), nil)
	return e, root, func(text string) {
		os.WriteFile(filepath.Join(root, "a.py"), []byte(text), 0o644)
		e.FileChanged(root, "s", "a.py")
		eventually(t, "review", func() bool { return e.Inflight() == 0 })
	}
}

func idOf(t *testing.T, e *Engine, root, rule string) string {
	t.Helper()
	for _, f := range e.Snapshot()[root]["s"] {
		if f.Rule == rule {
			return f.ID
		}
	}
	t.Fatalf("no %s finding", rule)
	return ""
}

func TestAdvisorHearsWhatCameOfItsFindings(t *testing.T) {
	l := &listener{subscribe: true}
	e, root, edit := listening(t, l)
	edit("x = 1\nbad = 2\n")
	if out := e.Deliver(root, "s"); !strings.Contains(out, "listener/bad") {
		t.Fatalf("finding not delivered: %q", out)
	}
	e.Decline(root, "s", idOf(t, e, root, "bad"), "it's a fixture, kept on purpose")
	eventually(t, "told it was declined", func() bool { return len(l.told()) == 1 })
	if got := l.told()[0]; got != "declined:bad:it's a fixture, kept on purpose" {
		t.Fatalf("outcome = %q", got)
	}
	l.mu.Lock()
	o := l.outcomes[0]
	l.mu.Unlock()
	if o.Evidence != "bad = 2" || o.Text != "remove it" || o.Finding == "" {
		t.Fatalf("the outcome should say which finding it was: %+v", o)
	}

	edit("x = 1\nbad2 = 3\n")
	e.Deliver(root, "s")
	edit("x = 1\n") // the agent removes it
	eventually(t, "told it was fixed", func() bool { return len(l.told()) == 2 })
	if got := l.told()[1]; got != "fixed:bad:" {
		t.Fatalf("outcome = %q", got)
	}
}

func TestIgnoredOutcomeAtStopAndReplyIsUnasked(t *testing.T) {
	l := &listener{subscribe: true, reply: "Still there; it breaks the import order."}
	e, root, edit := listening(t, l)
	edit("bad = 1\n")
	e.Deliver(root, "s")
	if out := e.StopRequired(root, "s", false, "k"); out != "" {
		t.Fatalf("nothing new at stop: %q", out)
	}
	eventually(t, "told it was ignored", func() bool { return len(l.told()) == 1 && l.told()[0] == "ignored:bad:" })
	eventually(t, "reply kept", func() bool {
		for _, f := range e.Snapshot()[root]["s"] {
			if f.Rule == "follow-up" {
				return f.Unprompted
			}
		}
		return false
	})
	if out := e.StopRest(root, "s", "k"); out != "" {
		t.Fatalf("a reply to an outcome must not wake the agent: %q", out)
	}
	if out := e.TaskStarted(root, root, "s", "next"); !strings.Contains(out, "import order") {
		t.Fatalf("the reply waits for the next turn: %q", out)
	}
}

func TestOnlySubscribersHearOutcomes(t *testing.T) {
	l := &listener{}
	e, root, edit := listening(t, l)
	edit("bad = 1\n")
	e.Deliver(root, "s")
	e.Decline(root, "s", idOf(t, e, root, "bad"), "no")
	e.StopRequired(root, "s", false, "k")
	if got := l.told(); len(got) != 0 {
		t.Fatalf("an advisor that doesn't subscribe hears nothing: %v", got)
	}
}
