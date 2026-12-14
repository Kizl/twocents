package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

type editLog struct {
	mu    sync.Mutex
	seen  []string
	diffs map[string]string
}

func (l *editLog) Name() string     { return "log" }
func (l *editLog) Events() []string { return []string{EventFileChanged} }
func (l *editLog) Review(_ context.Context, ev Event) ([]Finding, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, ev.File)
	l.diffs[ev.File] = ev.Diff
	return nil, nil
}

type shellRepo struct {
	t    *testing.T
	root string
	e    *Engine
	log  *editLog
}

// newShellRepo is a checkout with a.go and b.go committed a while ago, and a turn under way.
func newShellRepo(t *testing.T) *shellRepo {
	r := &shellRepo{t: t, root: t.TempDir(), log: &editLog{diffs: map[string]string{}}}
	r.e = NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{r.log} }), nil)
	r.sh("git init -q -b main && git config user.name t && git config user.email t@example.com")
	r.sh("printf 'a\\n' > a.go; printf 'b\\n' > b.go; echo ignored/ > .gitignore; git add -A")
	r.sh("GIT_AUTHOR_DATE='2020-01-01T00:00:00Z' git commit -qm init")
	r.e.Baseline(r.root, "s")
	return r
}

func (r *shellRepo) sh(cmd string) {
	r.t.Helper()
	c := exec.Command("sh", "-c", cmd)
	c.Dir = r.root
	if out, err := c.CombinedOutput(); err != nil {
		r.t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
}

// ran runs a command as the agent would and returns the files sent for review.
func (r *shellRepo) ran(cmd string) string {
	r.t.Helper()
	r.sh(cmd)
	r.e.ShellRan(r.root, "s", false)
	return r.reviewed()
}

func (r *shellRepo) reviewed() string {
	eventually(r.t, "reviews finish", func() bool { return r.e.Inflight() == 0 })
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	got := r.log.seen
	r.log.seen = nil
	sort.Strings(got)
	return strings.Join(got, " ")
}

func (r *shellRepo) want(got, want string) {
	r.t.Helper()
	if got != want {
		r.t.Fatalf("reviewed %q, want %q", got, want)
	}
}

func TestShellEditsAreReviewedOnce(t *testing.T) {
	r := newShellRepo(t)
	r.want(r.ran("mkdir -p src && printf 'x\\n' > src/new.go && printf 'a\\nmore\\n' > a.go"), "a.go src/new.go")
	if d := r.log.diffs["a.go"]; !strings.Contains(d, "+more") || strings.Contains(d, "+a\n") {
		t.Fatalf("the diff should hold only the change:\n%s", d)
	}
	r.want(r.ran("cat a.go"), "")
	r.want(r.ran("printf 'a\\nmore\\nlast\\n' > a.go"), "a.go")
	if d := r.log.diffs["a.go"]; strings.Contains(d, "+more") {
		t.Fatalf("reviewed the earlier change again:\n%s", d)
	}
	r.want(r.ran("git add -A && git commit -qm done"), "")
	r.want(r.ran("printf 'a\\n' > a.go; rm b.go"), "a.go")
}

func TestEditToolAndShellDoNotDouble(t *testing.T) {
	r := newShellRepo(t)
	r.sh("printf 'tool\\n' > a.go")
	r.e.FileChanged(r.root, "s", filepath.Join(r.root, "a.go"))
	r.want(r.reviewed(), "a.go")
	r.want(r.ran("ls"), "")
}

func TestTheUsersOwnChangesAreNotTheAgents(t *testing.T) {
	r := newShellRepo(t)
	r.sh("printf 'a\\nuser\\n' > a.go; printf 'mine\\n' > mine.go")
	r.e.Baseline(r.root, "s") // the next request
	r.want(r.ran("ls"), "")
	r.want(r.ran("printf 'agent\\n' >> a.go"), "a.go")
	if d := r.log.diffs["a.go"]; strings.Contains(d, "+user") || !strings.Contains(d, "+agent") {
		t.Fatalf("the user's line was taken for the agent's:\n%s", d)
	}
}

func TestWrittenAndCommittedInOneCommand(t *testing.T) {
	r := newShellRepo(t)
	r.want(r.ran("printf 'a\\nquick\\n' > a.go; printf 'n\\n' > n.go; git add -A; git commit -qm quick"), "a.go n.go")
	if d := r.log.diffs["a.go"]; !strings.Contains(d, "+quick") || strings.Contains(d, "+a\n") {
		t.Fatalf("wrong diff:\n%s", d)
	}
}

func TestOtherPeoplesCommitsAreNotTheAgents(t *testing.T) {
	r := newShellRepo(t)
	r.sh("git checkout -q -b other; printf 'theirs\\n' > a.go; printf 't\\n' > theirs.go; git add -A")
	r.sh("GIT_AUTHOR_DATE='2021-01-01T00:00:00Z' git commit -qm theirs; git checkout -q main")
	r.e.Baseline(r.root, "s")
	r.want(r.ran("git checkout -q other"), "")
	r.want(r.ran("git checkout -q main && git merge -q other"), "")
	r.want(r.ran("printf 'theirs\\nagent\\n' > a.go"), "a.go")
	if d := r.log.diffs["a.go"]; strings.Contains(d, "+theirs") {
		t.Fatalf("their line was taken for the agent's:\n%s", d)
	}
}

func TestGeneratedFilesAreSkipped(t *testing.T) {
	r := newShellRepo(t)
	r.want(r.ran("echo {} > package-lock.json; echo K=1 > .env; printf 'a\\0b' > img.bin; mkdir ignored; echo x > ignored/x.go; ln -s a.go link.go; echo ok > 'with space é.go'"),
		"with space é.go")
	r.want(r.ran("for i in $(seq 1 60); do echo $i > gen$i.go; done"), "")
	r.want(r.ran("echo edited > gen7.go"), "gen7.go")
}

func TestRepoWithoutCommits(t *testing.T) {
	r := &shellRepo{t: t, root: t.TempDir(), log: &editLog{diffs: map[string]string{}}}
	r.e = NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{r.log} }), nil)
	r.sh("git init -q && git config user.name t && git config user.email t@example.com")
	r.e.Baseline(r.root, "s")
	r.want(r.ran("echo a > a.go"), "a.go")
	r.want(r.ran("echo b > b.go; git add -A; git commit -qm first"), "b.go")
}

func TestOutsideGitNothingIsScanned(t *testing.T) {
	r := &shellRepo{t: t, root: t.TempDir(), log: &editLog{diffs: map[string]string{}}}
	r.e = NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{r.log} }), nil)
	r.e.Baseline(r.root, "s")
	r.want(r.ran("echo a > a.go"), "")
}

// With no baseline, e.g. after the server restarted, everything uncommitted
// would look new. The first look only takes note.
func TestFirstLookOnlyTakesNote(t *testing.T) {
	r := newShellRepo(t)
	r.sh("printf 'before\\n' > a.go")
	r.e = NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{r.log} }), nil)
	r.want(r.ran("ls"), "")
	r.want(r.ran("printf 'before\\nafter\\n' > a.go"), "a.go")
}

func TestAnotherSessionDoesNotHideChanges(t *testing.T) {
	r := newShellRepo(t)
	r.e.Deliver(r.root, "s") // s is working
	r.sh("echo new > c.go")
	r.e.Baseline(r.root, "other")
	r.want(r.ran("true"), "c.go")

	r.e.Stop(r.root, "s", false) // s is done
	r.sh("echo user > d.go")
	r.e.Baseline(r.root, "other")
	r.want(r.ran("true"), "")
}

func TestSlowCheckoutsAreScannedAtTheEnd(t *testing.T) {
	r := newShellRepo(t)
	r.e.project(r.root).tree.slow = true
	r.want(r.ran("echo x > c.go"), "")
	r.e.ShellRan(r.root, "s", true)
	r.want(r.reviewed(), "c.go")
}

type guide struct{ fix string }

func (guide) Name() string     { return "guide" }
func (guide) Events() []string { return []string{EventTaskClarified, EventFileChanged} }
func (g guide) Review(_ context.Context, ev Event) ([]Finding, error) {
	return []Finding{{Kind: KindGuidance, Rule: "layout", Message: "for " + ev.Prompt, Fix: g.fix, Confidence: 0.9}}, nil
}

func TestGuidanceNeedsATaskAndAFix(t *testing.T) {
	for fix, want := range map[string]bool{"split it": true, "": false} {
		root := t.TempDir()
		e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{guide{fix}} }), nil)
		os.WriteFile(filepath.Join(root, "a.go"), []byte("x\n"), 0o644)
		e.FileChanged(root, "s", "a.go")
		eventually(t, "done", func() bool { return e.Inflight() == 0 })
		if out := e.Deliver(root, "s"); out != "" {
			t.Fatalf("guidance on an edit: %s", out)
		}
		e.TaskClarified(root, root, "s", "a game lobby")
		eventually(t, "done", func() bool { return e.Inflight() == 0 })
		if out := e.Deliver(root, "s"); strings.Contains(out, "a game lobby") != want {
			t.Fatalf("fix %q: %q", fix, out)
		}
	}

}
