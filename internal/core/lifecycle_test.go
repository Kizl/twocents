package core

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// lifecycler records the session_changed events it was sent.
type lifecycler struct {
	name   string
	events []string
	mu     sync.Mutex
	heard  []Event
}

func (l *lifecycler) Name() string     { return l.name }
func (l *lifecycler) Events() []string { return l.events }
func (l *lifecycler) Review(_ context.Context, ev Event) ([]Finding, error) {
	if ev.Type == EventSessionChanged {
		l.mu.Lock()
		l.heard = append(l.heard, ev)
		l.mu.Unlock()
	}
	return nil, nil
}

func (l *lifecycler) changes(session string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, ev := range l.heard {
		if ev.Session == session {
			out = append(out, ev.Lifecycle.Change+"/"+ev.Lifecycle.Reason)
		}
	}
	return out
}

func TestSessionChangesReachTheAdvisorsThatKnowTheSession(t *testing.T) {
	edits := &lifecycler{name: "edits", events: []string{EventFileChanged, EventSessionChanged}}
	quiet := &lifecycler{name: "quiet", events: []string{EventSessionChanged}}
	deaf := &lifecycler{name: "deaf", events: []string{EventFileChanged}}
	root := t.TempDir()
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{edits, quiet, deaf} }), nil)
	settle := func() { eventually(t, "reviews", func() bool { return e.Inflight() == 0 }) }

	// A new session is announced to every advisor that subscribes.
	if n := e.SessionChanged(root, root, "new", LifecycleStarted, "startup"); n != 2 {
		t.Fatalf("started should reach both subscribers, reached %d", n)
	}
	settle()
	if got := quiet.changes("new"); len(got) != 1 || got[0] != "started/startup" {
		t.Fatalf("quiet heard %v", got)
	}

	// A session twocents only saw edits from: its end goes only to the advisor that reviewed them.
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "worked", "a.py")
	settle()
	if n := e.SessionChanged(root, root, "worked", LifecycleCompacted, "compact"); n != 1 {
		t.Fatalf("compacted should reach only the advisor that heard from the session, reached %d", n)
	}
	e.SessionChanged(root, root, "worked", LifecycleEnded, "prompt_input_exit")
	settle()
	if got := edits.changes("worked"); len(got) != 2 || got[0] != "compacted/compact" || got[1] != "ended/prompt_input_exit" {
		t.Fatalf("edits heard %v", got)
	}
	if got := quiet.changes("worked"); len(got) != 0 {
		t.Fatalf("quiet never heard from this session, yet was told %v", got)
	}

	// The end of a session twocents never saw, in a project it never saw, starts nothing.
	other := t.TempDir()
	if n := e.SessionChanged(other, other, "ghost", LifecycleEnded, "other"); n != 0 {
		t.Fatalf("an unknown session's end reached %d advisor(s)", n)
	}
	e.mu.Lock()
	_, made := e.projects[other]
	e.mu.Unlock()
	if made {
		t.Fatal("an unknown session's end should not set up its project")
	}
}

func TestAnEndedSessionIsNotWhereUnroutedCallsGo(t *testing.T) {
	edits := &lifecycler{name: "edits", events: []string{EventFileChanged, EventSessionChanged}}
	root := t.TempDir()
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{edits} }), nil)
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "old", "a.py")
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 2\n"), 0o644)
	e.FileChanged(root, "live", "a.py")
	eventually(t, "reviews", func() bool { return e.Inflight() == 0 })
	e.SessionChanged(root, root, "old", LifecycleEnded, "other")
	eventually(t, "reviews", func() bool { return e.Inflight() == 0 })
	if got := e.resolveSession(e.project(root), ""); got != "live" {
		t.Fatalf("an unrouted call should go to the live session, went to %q", got)
	}
}
