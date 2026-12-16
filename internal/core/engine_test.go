package core

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAdvisor flags every added line containing "BAD"; lines with "REQ" are
// required. It also emits a hallucinated and a low-confidence finding each time.
type fakeAdvisor struct{ delay time.Duration }

func (f *fakeAdvisor) Name() string     { return "fake" }
func (f *fakeAdvisor) Events() []string { return []string{EventFileChanged} }
func (f *fakeAdvisor) Review(ctx context.Context, ev Event) ([]Finding, error) {
	time.Sleep(f.delay)
	var out []Finding
	for _, l := range ev.Added {
		if strings.Contains(l.Text, "BAD") {
			enf := Advisory
			if strings.Contains(l.Text, "REQ") {
				enf = Required
			}
			out = append(out, Finding{Rule: "bad", Evidence: l.Text, Text: "bad line\nfix: remove it", Enforcement: enf})
		}
	}
	return out, nil
}

type fixture struct {
	t    *testing.T
	root string
	e    *Engine
}

func newFixture(t *testing.T, delay time.Duration) *fixture {
	root := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	os.WriteFile(filepath.Join(root, "app.py"), []byte("def main():\n    return 1\n"), 0o644)
	run("add", ".")
	run("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "init")
	adv := &fakeAdvisor{delay: delay}
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{adv} }), log.New(io.Discard, "", 0))
	return &fixture{t, root, e}
}

func (f *fixture) write(content string) {
	os.WriteFile(filepath.Join(f.root, "app.py"), []byte(content), 0o644)
}

func (f *fixture) edit(content string) {
	f.write(content)
	f.e.FileChanged(f.root, "s1", filepath.Join(f.root, "app.py"))
}

func (f *fixture) settle() {
	for i := 0; i < 200 && f.e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

const base = "def main():\n    return 1\n"

func TestDeliverOnceAndFilters(t *testing.T) {
	f := newFixture(t, 0)
	f.edit(base + "x = 1  # BAD one\n")
	f.settle()
	out := f.e.Deliver(f.root, "s1")
	if !strings.Contains(out, "[fake/bad]") || !strings.Contains(out, "app.py:3") {
		t.Fatalf("expected finding with line number, got: %q", out)
	}
	if strings.Count(out, "\n- [") != 1 {
		t.Fatalf("hallucinated/low-confidence findings leaked: %q", out)
	}
	if !strings.Contains(out, "`decline` tool") || !strings.Contains(out, "    id: ") {
		t.Error("message should explain how to decline, and give the id to decline")
	}
	if again := f.e.Deliver(f.root, "s1"); again != "" {
		t.Fatalf("delivered twice: %q", again)
	}
	// Same line re-added in the same session is not re-reported...
	f.edit(base)
	f.edit(base + "x = 1  # BAD one\n")
	f.settle()
	if out := f.e.Deliver(f.root, "s1"); out != "" {
		t.Fatalf("duplicate in session: %q", out)
	}
}

func TestStaleFindingDropped(t *testing.T) {
	f := newFixture(t, 0)
	f.edit(base + "y = 2  # BAD stale\n")
	f.settle()
	f.edit(base) // agent already removed it before the next tool call
	f.settle()
	if out := f.e.Deliver(f.root, "s1"); out != "" {
		t.Fatalf("stale finding delivered: %q", out)
	}
	if got := f.e.Snapshot()[f.root]["s1"][0].State; got != StateStale {
		t.Fatalf("state = %s", got)
	}
	// Reintroducing a fixed issue reports it again.
	f.edit(base + "y = 2  # BAD stale\n")
	f.settle()
	if out := f.e.Deliver(f.root, "s1"); out == "" {
		t.Fatal("reintroduced issue not reported")
	}
}

func TestStopWaitsForInflightReview(t *testing.T) {
	f := newFixture(t, 300*time.Millisecond)
	f.edit(base + "z = 3  # BAD late\n")
	start := time.Now()
	out := f.e.Stop(f.root, "s1", false)
	if !strings.Contains(out, "BAD late") {
		t.Fatalf("stop did not block with late finding: %q", out)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("stop did not wait for the review")
	}
	if out := f.e.Stop(f.root, "s1", true); out != "" {
		t.Fatalf("advisory finding re-raised: %q", out)
	}
}

func TestRequiredReRaisedOnceThenOverride(t *testing.T) {
	f := newFixture(t, 0)
	line := "q = 4  # BAD REQ"
	f.edit(base + line + "\n")
	f.settle()
	if out := f.e.Deliver(f.root, "s1"); !strings.Contains(out, "(required)") {
		t.Fatalf("expected required finding: %q", out)
	}
	// Agent ignores it and tries to stop.
	out := f.e.Stop(f.root, "s1", false)
	if !strings.Contains(out, "still unresolved") {
		t.Fatalf("required finding not re-raised: %q", out)
	}
	// Harness continues the agent; a second stop must not loop forever.
	if out := f.e.Stop(f.root, "s1", true); out != "" {
		t.Fatalf("looped: %q", out)
	}
	// Declining it, with a reason, clears it for good. Nothing is written into the code.
	id := f.e.Snapshot()[f.root]["s1"][0].ID
	if out := f.e.Decline(f.root, "", "nope", "x"); !strings.Contains(out, "No finding") {
		t.Fatalf("unknown id: %q", out)
	}
	if out := f.e.Decline(f.root, "s1", id, "the user asked for it"); !strings.Contains(out, "Declined [fake/bad]") {
		t.Fatalf("decline: %q", out)
	}
	if out := f.e.Stop(f.root, "s1", false); out != "" {
		t.Fatalf("decline not honored: %q", out)
	}
	if got := f.e.Snapshot()[f.root]["s1"][0]; got.State != StateDeclined || got.Reason != "the user asked for it" {
		t.Fatalf("got %+v", got)
	}
	if out := f.e.Decline(f.root, "s1", id, "again"); !strings.Contains(out, "already declined") {
		t.Fatalf("decline twice: %q", out)
	}
}

// claimAdvisor makes the claims the engine no longer judges: one it isn't sure of, and required ones that quote
// lines this edit didn't add.
type claimAdvisor struct{}

func (claimAdvisor) Name() string     { return "claim" }
func (claimAdvisor) Events() []string { return []string{EventFileChanged} }
func (claimAdvisor) Review(ctx context.Context, ev Event) ([]Finding, error) {
	if len(ev.Added) != 1 || ev.Added[0].Text != "new = 1" {
		return nil, nil // only the second edit, which adds one line
	}
	return []Finding{
		{Rule: "unsure", Evidence: ev.Added[0].Text, Text: "maybe"},
		{Rule: "old", Evidence: "keep = 0", Text: "old line", Enforcement: Required},
		{Rule: "made-up", Evidence: "nowhere()", Text: "made up", Enforcement: Required},
	}, nil
}

func TestTheAdvisorDecidesWhatIsWorthSaying(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.py"), []byte("keep = 0\n"), 0o644)
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{claimAdvisor{}} }), log.New(io.Discard, "", 0))
	e.Deliver(root, "s")
	e.FileChanged(root, "s", filepath.Join(root, "a.py"))
	for i := 0; i < 100 && e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	os.WriteFile(filepath.Join(root, "a.py"), []byte("keep = 0\nnew = 1\n"), 0o644)
	e.FileChanged(root, "s", filepath.Join(root, "a.py"))
	for i := 0; i < 100 && e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	out := e.Deliver(root, "s")
	if !strings.Contains(out, "maybe") || !strings.Contains(out, "old line") {
		t.Fatalf("a low confidence note and one about an old line are the advisor's call: %q", out)
	}
	if strings.Contains(out, "made up") {
		t.Fatalf("a note quoting a line that isn't in the file is stale: %q", out)
	}
	if strings.Contains(out, "(required)") {
		t.Fatalf("required needs a line this edit added: %q", out)
	}
	if out := e.Stop(root, "s", false); out != "" {
		t.Fatalf("an old line must not hold the agent: %q", out)
	}
}

func TestAttentionBudget(t *testing.T) {
	f := newFixture(t, 0)
	var sb strings.Builder
	sb.WriteString(base)
	for i := 0; i < 7; i++ {
		sb.WriteString("v" + string(rune('a'+i)) + " = 0  # BAD\n")
	}
	f.edit(sb.String())
	f.settle()
	first := f.e.Deliver(f.root, "s1")
	second := f.e.Deliver(f.root, "s1")
	if strings.Count(first, "\n- [") != 5 || strings.Count(second, "\n- [") != 2 {
		t.Fatalf("budget not applied: %d then %d", strings.Count(first, "\n- ["), strings.Count(second, "\n- ["))
	}
}

func TestIgnoresStateDirAndOutsideFiles(t *testing.T) {
	f := newFixture(t, 0)
	os.MkdirAll(filepath.Join(f.root, ".twocents"), 0o755)
	os.WriteFile(filepath.Join(f.root, ".twocents", "x.md"), []byte("BAD\n"), 0o644)
	f.e.FileChanged(f.root, "s1", filepath.Join(f.root, ".twocents", "x.md"))
	f.e.FileChanged(f.root, "s1", "/etc/hosts")
	if f.e.Inflight() != 0 {
		t.Fatal("dispatched for ignored file")
	}
}

// taskAdvisor gives task-start advice after an optional delay.
type taskAdvisor struct {
	delay time.Duration
	ref   string
}

func (t *taskAdvisor) Name() string     { return "shift" }
func (t *taskAdvisor) Events() []string { return []string{EventTaskStarted} }
func (t *taskAdvisor) Review(ctx context.Context, ev Event) ([]Finding, error) {
	time.Sleep(t.delay)
	return []Finding{
		{Rule: "http-client", Text: "use the new client\nsee: " + t.ref},
		{Rule: "ghost", Text: "x\nsee: does/not/exist.py"},
		{Rule: "abs", Text: "x\nsee: /etc/passwd"},
	}, nil
}

func taskEngine(t *testing.T, delay time.Duration, waitMs int) (*Engine, string) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "canonical.py"), []byte("ok\n"), 0o644)
	os.MkdirAll(filepath.Join(root, ".twocents"), 0o755)
	os.WriteFile(filepath.Join(root, ".twocents", "config.json"), []byte(fmt.Sprintf(`{"task_start_wait_ms": %d}`, waitMs)), 0o644)
	adv := &taskAdvisor{delay: delay, ref: "canonical.py"}
	return NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{adv} }), log.New(io.Discard, "", 0)), root
}

func TestTaskStartedSuggestion(t *testing.T) {
	e, root := taskEngine(t, 0, 2000)
	out := e.TaskStarted(root, root, "s", "add an api call")
	if !strings.Contains(out, "note(s) for your current work") || !strings.Contains(out, "see: canonical.py") {
		t.Fatalf("expected suggestion: %q", out)
	}
	if !strings.Contains(out, "see: does/not/exist.py") || !strings.Contains(out, "see: /etc/passwd") {
		t.Fatalf("what an advisor points to is its own call, and passed on as it is: %q", out)
	}
	if again := e.TaskStarted(root, root, "s", "another api call"); again != "" {
		t.Fatalf("suggestion repeated within session: %q", again)
	}
	if stop := e.Stop(root, "s", false); stop != "" {
		t.Fatalf("suggestions must never block stop: %q", stop)
	}
}

func TestTaskStartedLateAdviceArrivesOnNextToolCall(t *testing.T) {
	e, root := taskEngine(t, 300*time.Millisecond, 50)
	if out := e.TaskStarted(root, root, "s", "add an api call"); out != "" {
		t.Fatalf("should not have waited: %q", out)
	}
	time.Sleep(400 * time.Millisecond)
	if out := e.Deliver(root, "s"); !strings.Contains(out, "http-client") {
		t.Fatalf("late advice lost: %q", out)
	}
}

// principalAdvisor answers consults and reacts to shared context.
type principalAdvisor struct{}

func (principalAdvisor) Name() string { return "team" }
func (principalAdvisor) Events() []string {
	return []string{EventContextShared, EventConsult}
}
func (principalAdvisor) Review(_ context.Context, ev Event) ([]Finding, error) {
	switch ev.Type {
	case EventConsult:
		return []Finding{
			{Rule: "conventions", Text: "Use Client for " + ev.Question + "\nsee: canonical.py"},
			{Rule: "ghost", Text: "see the wiki\nsee: nope.md"},
		}, nil
	case EventContextShared:
		if strings.Contains(ev.Context, "retry") {
			return []Finding{{Rule: "retry", Text: "retries live in Client\nsee: canonical.py"}}, nil
		}
	}
	return nil, nil
}

func TestConsultAndContextSharedRouteToActiveSession(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "canonical.py"), []byte("ok\n"), 0o644)
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{principalAdvisor{}} }), log.New(io.Discard, "", 0))

	e.Deliver(root, "sess-42") // a hook call marks sess-42 as the active session
	out := e.Consult(root, root, "", "HTTP calls")
	if !strings.Contains(out, "Use Client for HTTP calls") || !strings.Contains(out, "see: canonical.py") {
		t.Fatalf("consult answer missing: %q", out)
	}
	if !strings.Contains(out, "see the wiki") || !strings.Contains(out, "see: nope.md") {
		t.Fatalf("answers are passed on with what they point to: %q", out)
	}
	if n := e.ContextShared(root, root, "", "moving retry logic into fetch"); n != 1 {
		t.Fatalf("context shared with %d advisors", n)
	}
	for i := 0; i < 100 && e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if out := e.Deliver(root, "sess-42"); !strings.Contains(out, "retries live in Client") {
		t.Fatalf("context-triggered advice not delivered to the active session: %q", out)
	}
	if snap := e.Snapshot()[root]; len(snap["sess-42"]) != 3 || len(snap["default"]) != 0 {
		t.Fatalf("findings landed in the wrong session: %v", snap)
	}
}

func TestAgentSessionPrefersToolUseBinding(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "canonical.py"), []byte("ok\n"), 0o644)
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{principalAdvisor{}} }), log.New(io.Discard, "", 0))

	// A resumed session: hooks report "resumed", but the MCP server was started
	// with a fresh id ("fresh-env") that no hook ever sends.
	e.Deliver(root, "resumed")
	e.ToolUseStarted("toolu_1", "resumed") // PreToolUse for the consult call
	sid := e.AgentSession("toolu_1", "fresh-env")
	if sid != "resumed" {
		t.Fatalf("bound tool use routed to %q", sid)
	}
	if out := e.Consult(root, root, sid, "HTTP calls"); !strings.Contains(out, "Use Client for HTTP calls") {
		t.Fatalf("consult answer missing: %q", out)
	}
	if snap := e.Snapshot()[root]; len(snap["resumed"]) == 0 || len(snap["fresh-env"]) != 0 {
		t.Fatalf("answer filed in the wrong session: %v", snap)
	}

	// Without a binding, the MCP server's own id and then the most recent session still apply.
	if sid := e.AgentSession("toolu_unknown", "fresh-env"); sid != "fresh-env" {
		t.Fatalf("unbound tool use should fall back to the env id, got %q", sid)
	}
	if sid := e.AgentSession("", ""); sid != "" {
		t.Fatalf("no ids should leave routing to the most recent session, got %q", sid)
	}
	e.ToolUseStarted("", "resumed")
	e.ToolUseStarted("toolu_2", "")
	if len(e.toolUses) != 1 {
		t.Fatalf("empty ids should not be recorded: %v", e.toolUses)
	}
}

func TestToolUseBindingsExpire(t *testing.T) {
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return nil }), log.New(io.Discard, "", 0))
	e.ToolUseStarted("toolu_old", "s1")
	e.toolUses["toolu_old"] = toolUse{session: "s1", at: time.Now().Add(-2 * toolUseTTL)}
	e.ToolUseStarted("toolu_new", "s2")
	if _, ok := e.toolUses["toolu_old"]; ok || len(e.toolUses) != 1 {
		t.Fatalf("expired binding not pruned: %v", e.toolUses)
	}
}

// kindAdvisor sends the same three findings on every event; twocents decides what each one is.
type kindAdvisor struct{}

func (kindAdvisor) Name() string     { return "kind" }
func (kindAdvisor) Events() []string { return []string{EventFileChanged, EventConsult} }
func (kindAdvisor) Review(_ context.Context, ev Event) ([]Finding, error) {
	quote := "x = 1"
	return []Finding{
		{Rule: "quoted", Text: "about a line", Evidence: quote, Enforcement: Required},
		{Rule: "unquoted", Text: "worth knowing", Enforcement: Required},
		{Rule: "silent"},
	}, nil
}

func TestKindIsInferred(t *testing.T) {
	root := t.TempDir()
	e := NewEngine(BuiltinOnly(func(string, Config) []Advisor { return []Advisor{kindAdvisor{}} }), log.New(io.Discard, "", 0))
	e.Deliver(root, "s")
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x = 1\n"), 0o644)
	e.FileChanged(root, "s", filepath.Join(root, "a.py"))
	for i := 0; i < 100 && e.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	got := map[string]string{}
	for _, f := range e.Snapshot()[root]["s"] {
		got[f.Rule] = f.Kind + "/" + f.Enforcement
	}
	for r, w := range map[string]string{"quoted": KindIssue + "/" + Required, "unquoted": KindNote + "/" + Advisory} {
		if got[r] != w {
			t.Errorf("%s: got %q, want %q", r, got[r], w)
		}
	}
	if _, ok := got["silent"]; ok {
		t.Error("a finding with no text says nothing, and is dropped")
	}
	e.Deliver(root, "s")
	if out := e.Consult(root, root, "s", "anything?"); !strings.Contains(out, "2 advisor answer(s)") || strings.Contains(out, "issue(s)") {
		t.Fatalf("a note in reply to consult is an answer: %q", out)
	}
}
