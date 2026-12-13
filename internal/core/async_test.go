package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gateAdvisor flags every added line once released. It holds the agent if required.
type gateAdvisor struct {
	gate     chan struct{}
	required bool
	late     string // enforcement of the late finding
}

func (g *gateAdvisor) Name() string        { return "gate" }
func (g *gateAdvisor) Events() []string    { return []string{EventFileChanged} }
func (g *gateAdvisor) Holds(ev Event) bool { return g.required }
func (g *gateAdvisor) Review(ctx context.Context, ev Event) ([]Finding, error) {
	enf := Advisory
	if g.required {
		enf = Required
	}
	mk := func(rule string) []Finding {
		return []Finding{{Rule: rule, Evidence: ev.Added[0].Text, Message: "m", Confidence: 0.9, Enforcement: enf}}
	}
	Report(ctx, mk("early"))
	<-g.gate
	enf = g.late
	return mk("late"), nil
}

func gated(t *testing.T, required bool) (*Engine, string, *gateAdvisor, func(string)) {
	root, g := t.TempDir(), &gateAdvisor{gate: make(chan struct{}, 10), required: required, late: Advisory}
	if required {
		g.late = Required
	}
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{g} }), nil)
	return e, root, g, func(text string) {
		os.WriteFile(filepath.Join(root, "a.py"), []byte(text+"\n"), 0o644)
		e.FileChanged(root, "s", "a.py")
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never happened: " + what)
}

func rest(e *Engine, root, key string) chan string {
	c := make(chan string, 1)
	go func() { c <- e.StopRest(root, "s", key) }()
	return c
}

func TestFindingsArriveBeforeTheReviewEnds(t *testing.T) {
	e, root, g, edit := gated(t, false)
	edit("x = 1")
	eventually(t, "early finding on a tool call", func() bool { return strings.Contains(e.Deliver(root, "s"), "gate/early") })
	if e.Inflight() != 1 {
		t.Fatal("the review should still be running")
	}
	g.gate <- struct{}{}
}

func TestStopDoesNotWaitForAdvisoryReviews(t *testing.T) {
	e, root, g, edit := gated(t, false)
	edit("x = 1")
	eventually(t, "early", func() bool { return e.Deliver(root, "s") != "" })
	bg := rest(e, root, "k1") // the two hooks start together, in either order
	start := time.Now()
	if out := e.StopRequired(root, "s", false, "k1"); out != "" || time.Since(start) > time.Second {
		t.Fatalf("held the agent for %s: %q", time.Since(start), out)
	}
	g.gate <- struct{}{}
	if out := <-bg; !strings.Contains(out, "gate/late") || strings.Contains(out, "gate/early") {
		t.Fatalf("should wake with only the new finding: %q", out)
	}
	if out := e.Deliver(root, "s"); out != "" {
		t.Fatalf("said twice: %q", out)
	}
}

func TestStopWaitsForRequiredReviews(t *testing.T) {
	e, root, g, edit := gated(t, true)
	edit("x = 1")
	bg := rest(e, root, "k1")
	go func() { time.Sleep(300 * time.Millisecond); g.gate <- struct{}{} }()
	if out := e.StopRequired(root, "s", false, "k1"); !strings.Contains(out, "gate/late") {
		t.Fatalf("a required finding must hold the agent: %q", out)
	}
	select {
	case out := <-bg:
		if out != "" {
			t.Fatalf("woke an agent that was held: %q", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("background wait must end when the agent is held")
	}
}

func TestBackgroundWaitStandsDownWhenTheAgentWorksAgain(t *testing.T) {
	e, root, g, edit := gated(t, false)
	edit("x = 1")
	eventually(t, "early", func() bool { return e.Deliver(root, "s") != "" })
	bg := rest(e, root, "k1")
	e.StopRequired(root, "s", false, "k1")
	e.TaskStarted(root, "", "s", "next thing")
	if out := <-bg; out != "" {
		t.Fatalf("interrupted the next task: %q", out)
	}
	g.gate <- struct{}{}
	eventually(t, "late finding on a tool call instead", func() bool { return strings.Contains(e.Deliver(root, "s"), "gate/late") })
}

func TestWakesAreCapped(t *testing.T) {
	e, root, g, edit := gated(t, false)
	stop := func(i int) string {
		edit(strings.Repeat("y", i+1) + " = 1")
		eventually(t, "early", func() bool { return e.Deliver(root, "s") != "" })
		key := strings.Repeat("k", i+1)
		bg := rest(e, root, key)
		e.StopRequired(root, "s", false, key)
		g.gate <- struct{}{}
		return <-bg
	}
	for i := 0; i < maxWakes; i++ {
		if stop(i) == "" {
			t.Fatalf("wake %d missing", i)
		}
	}
	if out := stop(maxWakes); out != "" {
		t.Fatalf("woke more than %d times: %q", maxWakes, out)
	}
	if out := e.TaskStarted(root, "", "s", "hi"); !strings.Contains(out, "gate/late") {
		t.Fatalf("the held-back finding should arrive with the next message: %q", out)
	}
	if stop(maxWakes+1) == "" {
		t.Fatal("a new message should allow waking again")
	}
}

func TestRequiredIsRaisedOnceAfterAWake(t *testing.T) {
	e, root, g, edit := gated(t, false)
	g.late = Required // an advisor nobody knew could report required findings
	edit("x = 1")
	eventually(t, "early", func() bool { return e.Deliver(root, "s") != "" })
	bg := rest(e, root, "k1")
	e.StopRequired(root, "s", false, "k1")
	g.gate <- struct{}{}
	if <-bg == "" {
		t.Fatal("no wake")
	}
	for _, f := range e.Snapshot()[root]["s"] {
		if f.State != StateDelivered {
			t.Fatalf("%+v", f)
		}
	}
	if out := e.StopRequired(root, "s", false, "k2"); out != "" {
		t.Fatalf("a wake was the reminder; must not loop: %q", out)
	}
}
