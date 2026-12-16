package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// talker is an external advisor that says nothing when asked, and speaks later through push.
type talker struct {
	push func(Push)
	seen chan Event
}

func (t *talker) Name() string     { return "talker" }
func (t *talker) Events() []string { return []string{EventFileChanged} }
func (t *talker) Review(_ context.Context, ev Event) ([]Finding, error) {
	t.seen <- ev
	return nil, nil
}
func (t *talker) SetPush(f func(Push)) { t.push = f }

func (t *talker) say(session string, f ...Finding) { t.push(Push{Session: session, Advice: f}) }
func (t *talker) working(session string, w bool)   { t.push(Push{Session: session, Working: &w}) }

type talkerFactory struct{ t *talker }

func (talkerFactory) Builtin(string, Config) []Advisor { return nil }
func (f talkerFactory) External(string, string, AdvisorConfig, string) (Advisor, error) {
	return f.t, nil
}

// pushFixture is a repo whose user config runs one talker, with extra config merged in.
func pushFixture(t *testing.T, cfg map[string]any, advisor map[string]any) (*Engine, string, *talker) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("TWOCENTS_HOME", home)
	ac := map[string]any{"command": "talker"}
	for k, v := range advisor {
		ac[k] = v
	}
	c := map[string]any{"rules": map[string]any{"enabled": false}, "advisors": map[string]any{"talker": ac}, "stop_wait_seconds": 1}
	for k, v := range cfg {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	os.WriteFile(filepath.Join(home, "config.json"), b, 0o644)
	tk := &talker{seen: make(chan Event, 10)}
	return NewEngine(talkerFactory{tk}, nil), root, tk
}

func (tk *talker) edited(t *testing.T, e *Engine, root, session, text string) Event {
	t.Helper()
	os.WriteFile(filepath.Join(root, "a.py"), []byte(text), 0o644)
	e.FileChanged(root, session, "a.py")
	select {
	case ev := <-tk.seen:
		eventually(t, "review done", func() bool { return e.Inflight() == 0 })
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("the advisor was never sent the edit")
	}
	return Event{}
}

func TestAdvisorSpeaksWithoutBeingAsked(t *testing.T) {
	e, root, tk := pushFixture(t, nil, nil)
	tk.edited(t, e, root, "s", "def load():\n    return open('x').read()\n")
	if out := e.Deliver(root, "s"); out != "" {
		t.Fatalf("nothing was said yet: %q", out)
	}

	tk.say("s", Finding{Rule: "dup", Text: "load() repeats io.read_all().", File: "a.py", Evidence: "def load():"},
		Finding{Rule: "later", Text: "Consider caching."})
	out := e.Deliver(root, "s")
	if !strings.Contains(out, "talker/dup] a.py:1") || !strings.Contains(out, "offending: def load():") || !strings.Contains(out, "Consider caching.") {
		t.Fatalf("pushed advice should arrive on the next tool call as an issue and a note:\n%s", out)
	}
	for _, f := range e.Snapshot()[root]["s"] {
		if !f.Unprompted {
			t.Errorf("%s should be marked as sent unasked", f.Rule)
		}
	}

	// It is still an issue twocents watches: once the line is gone it is resolved, not raised again.
	tk.say("s", Finding{Rule: "gone", Text: "x", File: "a.py", Evidence: "no such line"})
	if out := e.Deliver(root, "s"); out != "" {
		t.Fatalf("advice about a line that isn't there is stale: %q", out)
	}
}

func TestAdvisorCanOnlySpeakToSessionsItWasSent(t *testing.T) {
	e, root, tk := pushFixture(t, nil, nil)
	tk.edited(t, e, root, "s", "x = 1\n")
	e.Deliver(root, "other") // a session the advisor was never sent anything from
	tk.say("other", Finding{Rule: "r", Text: "hello"})
	tk.say("unknown", Finding{Rule: "r", Text: "hello"})
	if out := e.Deliver(root, "other"); out != "" {
		t.Fatalf("an advisor must not speak into a session it hasn't seen: %q", out)
	}
	tk.say("s", Finding{Rule: "r", Text: "outside", File: "../../etc/passwd", Evidence: "root:x:0:0"})
	out := e.Deliver(root, "s")
	if !strings.Contains(out, "outside") || strings.Contains(out, "passwd") {
		t.Fatalf("a file outside the project makes it a note, without the path:\n%s", out)
	}
}

func TestUnaskedAdviceNeverWakesTheAgent(t *testing.T) {
	e, root, tk := pushFixture(t, nil, nil)
	tk.edited(t, e, root, "s", "x = 1\n")
	e.Deliver(root, "s")
	if out := e.StopRequired(root, "s", false, "k"); out != "" {
		t.Fatalf("nothing to say at stop: %q", out)
	}
	bg := make(chan string, 1)
	go func() { bg <- e.StopRest(root, "s", "k") }()
	tk.say("s", Finding{Rule: "r", Text: "late thought"})
	if out := <-bg; out != "" {
		t.Fatalf("advice sent unasked must not wake a stopped agent: %q", out)
	}
	if out := e.TaskStarted(root, root, "s", "next request"); !strings.Contains(out, "late thought") {
		t.Fatalf("it waits for the next turn instead: %q", out)
	}
}

func TestStopWaitsForWorkingAdvisorsBySetting(t *testing.T) {
	yes := true
	for _, c := range []struct {
		name    string
		cfg     map[string]any
		advisor map[string]any
		waits   bool
	}{
		{"default: an advisory advisor doesn't hold the agent", nil, nil, false},
		{"default: a required one does", nil, map[string]any{"enforcement": "required"}, true},
		{"stop_waits_for all", map[string]any{"stop_waits_for": "all"}, nil, true},
		{"stop_waits_for none", map[string]any{"stop_waits_for": "none"}, map[string]any{"enforcement": "required"}, false},
		{"wait_at_stop overrides", map[string]any{"stop_waits_for": "none"}, map[string]any{"wait_at_stop": yes}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, root, tk := pushFixture(t, c.cfg, c.advisor)
			tk.edited(t, e, root, "s", "x = 1\n")
			e.Deliver(root, "s")
			tk.working("s", true)
			go func() {
				time.Sleep(300 * time.Millisecond)
				tk.say("s", Finding{Rule: "r", Text: "found it"})
				tk.working("s", false)
			}()
			out := e.StopRequired(root, "s", false, "k")
			if got := strings.Contains(out, "found it"); got != c.waits {
				t.Fatalf("waited = %v, want %v (stop said %q)", got, c.waits, out)
			}
		})
	}
}

func TestAWorkingAdvisorThatDiesStopsHoldingTheAgent(t *testing.T) {
	e, root, tk := pushFixture(t, nil, map[string]any{"wait_at_stop": true})
	tk.edited(t, e, root, "s", "x = 1\n")
	tk.working("s", true)
	idle := false
	tk.push(Push{Session: "*", Working: &idle}) // what the client sends when the process exits
	start := time.Now()
	e.StopRequired(root, "s", false, "k")
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("stop waited for an advisor that is gone")
	}
}

func TestUnpromptedCapIsOffByDefaultAndPerRequest(t *testing.T) {
	e, root, tk := pushFixture(t, nil, nil)
	tk.edited(t, e, root, "s", "x = 1\n")
	for i := 0; i < 6; i++ {
		tk.say("s", Finding{Rule: "r", Text: "note " + string(rune('a'+i))})
	}
	if n := len(e.Snapshot()[root]["s"]); n != 6 {
		t.Fatalf("no limit by default: kept %d of 6", n)
	}

	e, root, tk = pushFixture(t, nil, map[string]any{"max_unprompted_per_turn": 2})
	tk.edited(t, e, root, "s", "x = 1\n")
	for i := 0; i < 4; i++ {
		tk.say("s", Finding{Rule: "r", Text: "note " + string(rune('a'+i))})
	}
	if n := len(e.Snapshot()[root]["s"]); n != 2 {
		t.Fatalf("capped at 2: kept %d", n)
	}
	e.TaskStarted(root, root, "s", "a new request")
	tk.say("s", Finding{Rule: "r", Text: "note z"})
	if n := len(e.Snapshot()[root]["s"]); n != 3 {
		t.Fatalf("the cap starts again with the user's next request: kept %d", n)
	}
}

func TestPushedRequiredMustQuoteAnAddedLine(t *testing.T) {
	e, root, tk := pushFixture(t, nil, nil)
	tk.edited(t, e, root, "s", "old = 0\n")
	tk.edited(t, e, root, "s", "old = 0\nnew = 1\n") // the last edit added only new = 1
	tk.say("s", Finding{Rule: "added", Text: "x", File: "a.py", Evidence: "new = 1", Enforcement: Required},
		Finding{Rule: "older", Text: "y", File: "a.py", Evidence: "old = 0", Enforcement: Required})
	got := map[string]string{}
	for _, f := range e.Snapshot()[root]["s"] {
		got[f.Rule] = f.Enforcement
	}
	if got["added"] != Required || got["older"] != Advisory {
		t.Fatalf("required only for a line the session's edit added: %v", got)
	}
}

func TestWaitForAdviceWaitsForWorkingAdvisors(t *testing.T) {
	e, root, tk := pushFixture(t, map[string]any{"wait_for_advice_seconds": 1}, nil)
	tk.edited(t, e, root, "s", "x = 1\n")
	if out := e.WaitForAdvice(root, "s"); !strings.Contains(out, "Go ahead") {
		t.Fatalf("nobody working, nothing new: %q", out)
	}

	tk.working("s", true)
	go func() {
		time.Sleep(300 * time.Millisecond)
		tk.say("s", Finding{Rule: "lib", Text: "Use the existing retry helper."})
		tk.working("s", false)
	}()
	start := time.Now()
	out := e.WaitForAdvice(root, "s")
	if !strings.Contains(out, "existing retry helper") || time.Since(start) < 250*time.Millisecond || time.Since(start) > 900*time.Millisecond {
		t.Fatalf("waited %s for the advisor, got %q", time.Since(start), out)
	}

	tk.working("s", true) // and never finishes
	start = time.Now()
	if out := e.WaitForAdvice(root, "s"); !strings.Contains(out, "still working") || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("gives up after wait_for_advice_seconds: %s, %q", time.Since(start), out)
	}
}

// planner is a talker that also gets what the driving agent shares.
type planner struct{ talker }

func (*planner) Events() []string { return []string{EventFileChanged, EventContextShared} }

type plannerFactory struct{ p *planner }

func (plannerFactory) Builtin(string, Config) []Advisor { return nil }
func (f plannerFactory) External(string, string, AdvisorConfig, string) (Advisor, error) {
	return f.p, nil
}

func TestTaskStartAsksForThePlanOnlyWhenAnAdvisorReadsIt(t *testing.T) {
	e, root, _ := pushFixture(t, nil, nil)
	if out := e.TaskStarted(root, root, "s", "add a cache"); strings.Contains(out, "share your plan") {
		t.Fatalf("no advisor reads plans, but the agent was asked for one: %q", out)
	}
	e = NewEngine(plannerFactory{&planner{talker{seen: make(chan Event, 10)}}}, nil)
	out := e.TaskStarted(root, root, "s", "add a cache")
	if !strings.Contains(out, "1 advisor(s) read what you share with share_context") || !strings.Contains(out, "share your plan") {
		t.Fatalf("the agent wasn't asked for its plan: %q", out)
	}
}
