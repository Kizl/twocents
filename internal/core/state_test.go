package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// restartable is an engine whose sessions are kept in dir, as the server keeps them.
func restartable(t *testing.T, dir string, advisors ...Advisor) *Engine {
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return advisors }), nil)
	e.useState(OpenState(dir, 7))
	return e
}

func TestFindingsOutliveARestart(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	before := &replier{name: "structure", replies: true}
	e := restartable(t, dir, before)
	os.WriteFile(filepath.Join(root, "a.py"), []byte("bad = 1\n"), 0o644)
	e.FileChanged(root, "s", "a.py")
	eventually(t, "review", func() bool { return e.Inflight() == 0 })
	note, issue := findingIn(t, e, root, "s", "structure", "layout"), findingIn(t, e, root, "s", "structure", "bad")
	e.Deliver(root, "s")
	e.SaveState()

	// A new server: the agent replies to the note and declines the issue it was shown before.
	after := &replier{name: "structure", replies: true}
	e2 := restartable(t, dir, after)
	if out := e2.Reply(root, root, "s", note.ID, "it stays here on purpose"); !strings.Contains(out, "structure heard: it stays here on purpose") {
		t.Fatalf("a reply after a restart should reach the advisor: %s", out)
	}
	if got := after.got(); len(got) != 1 || got[0].Session != "s" || got[0].Reply.Finding != note.ID {
		t.Fatalf("reply events: %+v", got)
	}
	if out := e2.Decline(root, "s", issue.ID, "the user wants it"); !strings.Contains(out, "Declined") {
		t.Fatalf("a decline after a restart should work: %s", out)
	}
}

func TestASessionsEndReachesItsAdvisorsAfterARestart(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	edits := &lifecycler{name: "edits", events: []string{EventFileChanged, EventSessionChanged}}
	e := restartable(t, dir, edits)
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "s", "a.py")
	eventually(t, "review", func() bool { return e.Inflight() == 0 })
	e.SaveState()

	edits2 := &lifecycler{name: "edits", events: []string{EventFileChanged, EventSessionChanged}}
	e2 := restartable(t, dir, edits2)
	if n := e2.SessionChanged(root, root, "s", LifecycleEnded, "other"); n != 1 {
		t.Fatalf("the end of a session saved before the restart should reach its advisor, reached %d", n)
	}
	eventually(t, "lifecycle", func() bool { return len(edits2.changes("s")) == 1 })
	if n := e2.SessionChanged(root, root, "never", LifecycleEnded, "other"); n != 0 {
		t.Fatalf("a session never seen still reaches nobody: %d", n)
	}
}

func TestIdleSessionsLeaveMemoryAndComeBack(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	e := restartable(t, dir, &replier{name: "structure", replies: true})
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "idle", "a.py")
	eventually(t, "review", func() bool { return e.Inflight() == 0 })
	note := findingIn(t, e, root, "idle", "structure", "layout")
	p := e.project(root)
	e.mu.Lock()
	p.sessions["idle"].seen = time.Now().Add(-2 * evictAfter)
	e.mu.Unlock()
	e.SaveState()
	e.mu.Lock()
	_, still := p.sessions["idle"]
	e.mu.Unlock()
	if still {
		t.Fatal("a session idle for over an hour should leave memory once saved")
	}
	if out := e.Reply(root, root, "idle", note.ID, "why?"); !strings.Contains(out, "structure heard: why?") {
		t.Fatalf("an idle session's findings should be read back when it's next used: %s", out)
	}
}

func TestOldSessionsAreSweptAndFilesArePrivate(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	st := OpenState(dir, 7)
	if !st.save(root, "old", []byte(`{"id":"old"}`)) || !st.save(root, "new", []byte(`{"id":"new"}`)) {
		t.Fatal("save failed")
	}
	old := st.path(root, "old")
	if info, _ := os.Stat(old); info.Mode().Perm() != 0o600 {
		t.Fatalf("session files hold code and must be private: %v", info.Mode())
	}
	if info, _ := os.Stat(filepath.Dir(old)); info.Mode().Perm() != 0o700 {
		t.Fatalf("their folder must be private: %v", info.Mode())
	}
	week := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(old, week, week)
	st.sweep()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("a session older than keep_days should be deleted")
	}
	if _, err := os.Stat(st.path(root, "new")); err != nil {
		t.Fatal("a recent session should be kept")
	}
	os.Chtimes(st.path(root, "new"), week, week)
	st.sweep()
	if _, err := os.Stat(filepath.Dir(old)); !os.IsNotExist(err) {
		t.Fatal("an empty project folder should be removed")
	}
	if p := st.path(root, "../../etc/passwd"); filepath.Dir(p) != filepath.Dir(old) {
		t.Fatalf("a session id must not escape its folder: %s", p)
	}
}
