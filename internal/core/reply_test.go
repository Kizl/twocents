package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// replier raises an issue on "bad" lines and a note on every edit, and answers replies.
type replier struct {
	name    string
	replies bool // subscribes to reply events
	mu      sync.Mutex
	heard   []Event // reply events it was sent
}

func (r *replier) Name() string { return r.name }
func (r *replier) Events() []string {
	if r.replies {
		return []string{EventFileChanged, EventReply}
	}
	return []string{EventFileChanged}
}
func (r *replier) Review(_ context.Context, ev Event) ([]Finding, error) {
	if ev.Type == EventReply {
		r.mu.Lock()
		r.heard = append(r.heard, ev)
		r.mu.Unlock()
		return []Finding{{Rule: "answer", Text: r.name + " heard: " + ev.Reply.Message}}, nil
	}
	out := []Finding{{Rule: "layout", Text: r.name + " thinks " + ev.File + " is in the wrong place"}}
	for _, a := range ev.Added {
		if strings.Contains(a.Text, "bad") {
			out = append(out, Finding{Rule: "bad", Text: "remove it", Evidence: a.Text})
		}
	}
	return out, nil
}

func (r *replier) got() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.heard...)
}

func replying(t *testing.T, advisors ...Advisor) (*Engine, string, func(session, text string)) {
	root := t.TempDir()
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return advisors }), nil)
	return e, root, func(session, text string) {
		os.WriteFile(filepath.Join(root, "a.py"), []byte(text), 0o644)
		e.FileChanged(root, session, "a.py")
		eventually(t, "review", func() bool { return e.Inflight() == 0 })
	}
}

func findingIn(t *testing.T, e *Engine, root, session, advisor, rule string) Finding {
	t.Helper()
	for _, f := range e.Snapshot()[root][session] {
		if f.Advisor == advisor && f.Rule == rule {
			return f
		}
	}
	t.Fatalf("no %s/%s finding in session %s", advisor, rule, session)
	return Finding{}
}

func TestNotesShowTheirIDSoTheAgentCanReply(t *testing.T) {
	r := &replier{name: "structure", replies: true}
	e, root, edit := replying(t, r)
	edit("s", "x = 1\n")
	note := findingIn(t, e, root, "s", "structure", "layout")
	out := e.Deliver(root, "s")
	if !strings.Contains(out, "id: "+note.ID) || !strings.Contains(out, "`reply`") {
		t.Fatalf("a note should show its id and mention reply:\n%s", out)
	}
}

func TestReplyGoesOnlyToTheAdvisorThatRaisedIt(t *testing.T) {
	structure := &replier{name: "structure", replies: true}
	other := &replier{name: "other", replies: true}
	e, root, edit := replying(t, structure, other)
	edit("s", "x = 1\n")
	e.Deliver(root, "s")
	note := findingIn(t, e, root, "s", "structure", "layout")

	out := e.Reply(root, root, "s", note.ID, "a.py stays here on purpose")
	if !strings.Contains(out, "structure heard: a.py stays here on purpose") {
		t.Fatalf("the answer should come back in the tool result:\n%s", out)
	}
	got := structure.got()
	if len(got) != 1 || got[0].Session != "s" || got[0].Reply.Finding != note.ID || got[0].Reply.Rule != "layout" ||
		!strings.Contains(got[0].Reply.Text, "wrong place") {
		t.Fatalf("structure should get one reply about its note: %+v", got)
	}
	if n := len(other.got()); n != 0 {
		t.Fatalf("another advisor heard the reply %d time(s)", n)
	}
	if strings.Contains(e.Deliver(root, "s"), "heard:") {
		t.Fatal("the answer was delivered twice")
	}
}

func TestReplyIsRefusedWhenTheAdvisorDoesNotTakeReplies(t *testing.T) {
	r := &replier{name: "structure"}
	e, root, edit := replying(t, r)
	edit("s", "x = 1\n")
	note := findingIn(t, e, root, "s", "structure", "layout")
	out := e.Reply(root, root, "s", note.ID, "why?")
	if !strings.Contains(out, "doesn't take replies") || len(r.got()) != 0 {
		t.Fatalf("expected a refusal, got %q (sent %d)", out, len(r.got()))
	}
}

// Two agents in one checkout share the advisor, and the same advice gets the same id in both sessions. What one
// agent does with an id must never reach the other's finding.
func TestSessionsSharingAnAdvisorStayApart(t *testing.T) {
	r := &replier{name: "structure", replies: true}
	e, root, edit := replying(t, r)
	// Edits are compared with the shared working tree's last state, so session two writes the same line anew.
	edit("one", "bad = 1\n")
	edit("two", "bad = 1 \n")
	a, b := findingIn(t, e, root, "one", "structure", "bad"), findingIn(t, e, root, "two", "structure", "bad")
	if a.ID != b.ID {
		t.Fatalf("test assumes equal ids across sessions: %s %s", a.ID, b.ID)
	}

	e.Reply(root, root, "one", a.ID, "will do")
	if got := r.got(); len(got) != 1 || got[0].Session != "one" {
		t.Fatalf("the reply should be sent under session one: %+v", got)
	}
	e.Decline(root, "one", a.ID, "the user wants it")
	if f := findingIn(t, e, root, "two", "structure", "bad"); f.State == StateDeclined {
		t.Fatal("declining in session one declined session two's finding")
	}
	if f := findingIn(t, e, root, "one", "structure", "bad"); f.State != StateDeclined {
		t.Fatalf("session one's finding is %s", f.State)
	}

	// A session with findings of its own can't reach an id only another session holds.
	os.WriteFile(filepath.Join(root, "b.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "three", "b.py")
	eventually(t, "review", func() bool { return e.Inflight() == 0 })
	note2 := findingIn(t, e, root, "two", "structure", "layout")
	if out := e.Decline(root, "three", note2.ID, "no"); !strings.Contains(out, "No finding") {
		t.Fatalf("session three reached session two's finding: %q", out)
	}
}

// A session resumed under an id its hooks never sent holds no findings. It may use the one other session that holds
// the id, but not guess between several.
func TestResumedSessionFindsItsFindingOnlyWhenUnambiguous(t *testing.T) {
	r := &replier{name: "structure", replies: true}
	e, root, edit := replying(t, r)
	edit("one", "bad = 1\n")
	f := findingIn(t, e, root, "one", "structure", "bad")
	if out := e.Decline(root, "fresh", f.ID, "the user wants it"); !strings.Contains(out, "Declined") {
		t.Fatalf("a resumed session should reach its only match: %q", out)
	}

	edit("two", "worse = bad\n")
	edit("three", "worse = bad \n")
	g := findingIn(t, e, root, "two", "structure", "bad")
	if out := e.Reply(root, root, "fresh2", g.ID, "?"); !strings.Contains(out, "No finding") {
		t.Fatalf("an id held by two sessions must not be guessed: %q", out)
	}
}
