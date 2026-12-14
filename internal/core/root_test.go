package core

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mkdirs(t *testing.T, paths ...string) {
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResolveRootWithoutGit(t *testing.T) {
	ws := t.TempDir() // not a git checkout: think Perforce or another VCS
	pkg := filepath.Join(ws, "services", "billing")
	mkdirs(t, filepath.Join(ws, ".skill-issue"), filepath.Join(pkg, ".skill-issue"), filepath.Join(pkg, "src"))
	t.Setenv("PATH", t.TempDir()) // no git, no p4
	if got := ResolveRoot(filepath.Join(pkg, "src")); got != ws {
		t.Fatalf("topmost marker: got %s want %s", got, ws)
	}
}

func TestResolveRootPerforce(t *testing.T) {
	client := t.TempDir()
	sub := filepath.Join(client, "depot", "game", "src")
	mkdirs(t, sub)
	bin := t.TempDir()
	// A fake p4 that reports the client root, like `p4 -ztag -F %clientRoot% info`.
	os.WriteFile(filepath.Join(bin, "p4"), []byte(fmt.Sprintf("#!/bin/sh\necho %s\n", client)), 0o755)
	t.Setenv("PATH", bin)
	if got := ResolveRoot(sub); got != client {
		t.Fatalf("p4 client root: got %s want %s", got, client)
	}
}

func TestScopeChainOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SKILL_ISSUE_HOME", home)
	root := t.TempDir()
	pkg := filepath.Join(root, "services", "billing")
	mkdirs(t, filepath.Join(root, ".skill-issue"), filepath.Join(pkg, ".skill-issue"), filepath.Join(root, "web"))
	got := ScopeChain(root, filepath.Join(pkg, "api"))
	want := []string{home, filepath.Join(root, ".skill-issue"), filepath.Join(pkg, ".skill-issue")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chain %v want %v", got, want)
	}
	if c := ScopeChain(root, filepath.Join(root, "web")); len(c) != 2 {
		t.Fatalf("web chain %v", c)
	}
	if NearestScope(root, filepath.Join(pkg, "api")) != filepath.Join(pkg, ".skill-issue") {
		t.Fatal("NearestScope wrong")
	}
}

// countingFactory builds named external advisors that flag lines containing
// their own name, and counts how many instances it creates.
type countingFactory struct {
	mu      sync.Mutex
	created map[string]int
}

type namedAdvisor struct{ name string }

func (n namedAdvisor) Name() string     { return n.name }
func (n namedAdvisor) Events() []string { return []string{EventFileChanged} }
func (n namedAdvisor) Review(_ context.Context, ev Event) ([]Finding, error) {
	var out []Finding
	for _, l := range ev.Added {
		if strings.Contains(l.Text, "BAD") {
			out = append(out, Finding{Rule: "r", Evidence: l.Text, Confidence: 1})
		}
	}
	return out, nil
}

func (c *countingFactory) Builtin(string, Config) []Advisor { return nil }
func (c *countingFactory) External(_, name string, _ AdvisorConfig, _ string) (Advisor, error) {
	c.mu.Lock()
	c.created[name]++
	c.mu.Unlock()
	return namedAdvisor{name}, nil
}

func TestMonorepoScopes(t *testing.T) {
	root := t.TempDir()
	billing := filepath.Join(root, "services", "billing")
	web := filepath.Join(root, "web")
	mkdirs(t, filepath.Join(root, ".skill-issue"), filepath.Join(billing, ".skill-issue"), web)
	os.WriteFile(filepath.Join(root, ".skill-issue", "config.json"), []byte(`{"advisors":{"shared":{"command":"x"}}}`), 0o644)
	os.WriteFile(filepath.Join(billing, ".skill-issue", "config.json"), []byte(`{"advisors":{"billing":{"command":"y"}}}`), 0o644)
	approve(t, filepath.Join(root, ".skill-issue"))
	approve(t, filepath.Join(billing, ".skill-issue"))
	f := &countingFactory{created: map[string]int{}}
	e := NewEngine(f, log.New(io.Discard, "", 0))

	write := func(path, text string) {
		os.WriteFile(path, []byte(text), 0o644)
		e.FileChanged(root, "s", path)
	}
	write(filepath.Join(billing, "a.py"), "x = 1  # BAD billing\n")
	write(filepath.Join(web, "b.py"), "y = 2  # BAD web\n")
	write(filepath.Join(root, "c.py"), "z = 3  # BAD root\n")
	for i := 0; i < 100 && e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	by := map[string][]string{}
	for _, fd := range e.Snapshot()[root]["s"] {
		by[fd.File] = append(by[fd.File], fd.Advisor)
	}
	if len(by["services/billing/a.py"]) != 2 || len(by["web/b.py"]) != 1 || by["web/b.py"][0] != "shared" || len(by["c.py"]) != 1 {
		t.Fatalf("advisors per file: %v", by)
	}
	if f.created["shared"] != 1 || f.created["billing"] != 1 {
		t.Fatalf("external advisors should be shared across scopes, created: %v", f.created)
	}
}

func TestExplicitSessionRouting(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "canonical.py"), []byte("ok\n"), 0o644)
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{principalAdvisor{}} }), log.New(io.Discard, "", 0))
	e.Deliver(root, "session-A")
	e.Deliver(root, "session-B") // B is now the most recent
	e.Consult(root, root, "session-A", "HTTP")
	snap := e.Snapshot()[root]
	if len(snap["session-A"]) == 0 || len(snap["session-B"]) != 0 {
		t.Fatalf("consult with an explicit session must not land in the most recent one: %v", snap)
	}
}

// A running engine must notice a removed config and a moved lockfile.
func TestScopeReloads(t *testing.T) {
	t.Setenv("SKILL_ISSUE_HOME", t.TempDir())
	root := t.TempDir()
	rootCfg, pkgCfg := filepath.Join(root, ".skill-issue"), filepath.Join(root, "pkg", ".skill-issue")
	mkdirs(t, rootCfg, pkgCfg)
	put := func(dir, name, text string, age time.Duration) {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(text), 0o644)
		os.Chtimes(p, time.Now().Add(-age), time.Now().Add(-age))
		approve(t, dir)
	}
	put(rootCfg, "config.json", `{"advisors":{"pkgd":{"package":"io.acme/x"},"cmd":{"command":"y"}}}`, 0)
	put(rootCfg, "advisors.lock", `{}`, 2*time.Hour)
	put(pkgCfg, "config.json", `{"advisors":{"inner":{"command":"z"}}}`, time.Hour) // older than the root config

	f := &countingFactory{created: map[string]int{}}
	e := NewEngine(f, log.New(io.Discard, "", 0))
	n := func() int { return len(e.scope(e.project(root), filepath.Join(root, "pkg")).advisors) }
	if n() != 3 {
		t.Fatalf("want 3 advisors, got %d", n())
	}
	put(rootCfg, "advisors.lock", `{"advisors":{}}`, time.Hour)
	if n(); f.created["pkgd"] != 2 || f.created["cmd"] != 1 {
		t.Fatalf("a lockfile change should restart only packaged advisors: %v", f.created)
	}
	os.Remove(filepath.Join(pkgCfg, "config.json"))
	if n() != 2 {
		t.Fatalf("removed config still applies: %d advisors", n())
	}
}
