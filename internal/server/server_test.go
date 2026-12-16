package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kizl/twocents/internal/core"
)

type answerAdvisor struct{}

func (answerAdvisor) Name() string     { return "team" }
func (answerAdvisor) Events() []string { return []string{core.EventConsult} }
func (answerAdvisor) Review(_ context.Context, ev core.Event) ([]core.Finding, error) {
	return []core.Finding{{Rule: "conventions", Text: "answer to " + ev.Question + "\nsee: canonical.py"}}, nil
}

// A session resumed with --continue: Claude Code's hooks report the original
// session id, but the MCP server was started with a fresh one. The PreToolUse
// hook's tool_use_id ties the MCP call back to the real session.
func TestConsultRoutedByToolUseID(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "canonical.py"), []byte("ok\n"), 0o644)
	e := core.NewEngine(core.BuiltinOnly(func(string, core.Config) []core.Advisor { return []core.Advisor{answerAdvisor{}} }),
		log.New(io.Discard, "", 0))
	srv := httptest.NewServer((&Server{Engine: e, Log: log.New(io.Discard, "", 0)}).Handler())
	defer srv.Close()

	post := func(path string, body any) string {
		t.Helper()
		b, _ := json.Marshal(body)
		resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, out)
		}
		return string(out)
	}
	hook := func(event string, payload map[string]any) string {
		raw, _ := json.Marshal(payload)
		return post("/v1/hook/claude/"+event, HookRequest{ProjectDir: root, Payload: raw})
	}

	hook("user-prompt-submit", map[string]any{"session_id": "resumed", "cwd": root, "prompt": "hi"})
	if out := hook("pre-tool-use", map[string]any{"session_id": "resumed", "cwd": root,
		"tool_name": "mcp__twocents__consult", "tool_use_id": "toolu_1"}); strings.Contains(out, "block") {
		t.Fatalf("pre-tool-use must never block: %s", out)
	}
	out := post("/v1/agent/consult", AgentRequest{ProjectDir: root, Session: "fresh-env", ToolUseID: "toolu_1", Text: "q1"})
	if !strings.Contains(out, "answer to q1") {
		t.Fatalf("consult answer missing: %s", out)
	}
	// No binding for this tool use: falls back to the MCP server's own id.
	post("/v1/agent/consult", AgentRequest{ProjectDir: root, Session: "other", ToolUseID: "toolu_2", Text: "q2"})

	snap := e.Snapshot()[core.ResolveRoot(root)]
	if len(snap["resumed"]) != 1 || len(snap["fresh-env"]) != 0 || len(snap["other"]) != 1 {
		t.Fatalf("findings in the wrong sessions: %v", snap)
	}
}

type promptAdvisor struct{ prompts chan string }

func (promptAdvisor) Name() string     { return "prompts" }
func (promptAdvisor) Events() []string { return []string{core.EventTaskStarted} }
func (a promptAdvisor) Review(_ context.Context, ev core.Event) ([]core.Finding, error) {
	a.prompts <- ev.Prompt
	return nil, nil
}

// Claude Code reports finished background work through UserPromptSubmit.
func TestBackgroundNoticeIsNotATask(t *testing.T) {
	root, a := t.TempDir(), promptAdvisor{make(chan string, 9)}
	e := core.NewEngine(core.BuiltinOnly(func(string, core.Config) []core.Advisor { return []core.Advisor{a} }),
		log.New(io.Discard, "", 0))
	srv := httptest.NewServer((&Server{Engine: e, Log: log.New(io.Discard, "", 0)}).Handler())
	defer srv.Close()
	notice := "<task-notification>\n<task-id>b1</task-id>\n</task-notification>"
	asked := "what does this mean?\n" + notice
	for _, prompt := range []string{notice, asked, notice + "\nfix that"} {
		raw, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": root, "prompt": prompt})
		b, _ := json.Marshal(HookRequest{ProjectDir: root, Payload: raw})
		resp, err := http.Post(srv.URL+"/v1/hook/claude/user-prompt-submit", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	close(a.prompts)
	var got []string
	for p := range a.prompts {
		got = append(got, p)
	}
	if len(got) != 2 || got[0] != "what does this mean?" || got[1] != "fix that" {
		t.Fatalf("advisors should see what the user typed, without the notice: %q", got)
	}
}

func TestNoticesFromTheDesktopApp(t *testing.T) {
	wake := "<task-notification>\n<summary>Stop hook feedback</summary>\n</task-notification>\n" +
		"<system-reminder>\nStop hook blocking error from command \"Stop\": [twocents] 1 note(s)\n</system-reminder>"
	session := "<system-reminder>\nThe session \"x\" finished a turn\n</system-reminder>\n<system-reminder>\nLinked sessions now\n</system-reminder>\n\n" +
		"<side-sessions-event>None of the sessions is working now.</side-sessions-event>"
	for _, p := range []string{wake, session} {
		if !isNotice(p) {
			t.Errorf("taken for a task: %.60q", p)
		}
	}
	for _, p := range []string{"", "build a queue", session + "\nbuild a queue", "build a queue\n" + wake, "<system-reminder>never closed",
		"<cross-session-message from=\"a\">\nbuild a queue\n</cross-session-message>"} {
		if isNotice(p) {
			t.Errorf("taken for a notice: %.60q", p)
		}
	}
}

func TestTaskTextLeavesOutWhatTheAppAdded(t *testing.T) {
	for in, want := range map[string]string{
		"<system-reminder>\nLinked sessions now: x\n</system-reminder>\nAdd rate limiting.": "Add rate limiting.",
		"<cross-session-message from=\"local_1\" from-name=\"x\">\nWe also need a waiting room.\n</cross-session-message>\n\n" +
			"This came from another Claude session — not typed by your user.": "We also need a waiting room.",
		"plain request":                                  "plain request",
		"<system-reminder>never closed":                  "<system-reminder>never closed",
		"<system-reminders>are words</system-reminders>": "<system-reminders>are words</system-reminders>",
	} {
		if got := taskText(in); got != want {
			t.Errorf("taskText(%.50q) = %q, want %q", in, got, want)
		}
	}
}

func TestSecondCopyOfAHookCallIsIgnored(t *testing.T) {
	s := &Server{}
	body := []byte(`{"session_id":"s","prompt":"x"}`)
	if s.duplicate("user-prompt-submit", body) {
		t.Fatal("the first call is not a duplicate")
	}
	if !s.duplicate("user-prompt-submit", body) {
		t.Fatal("the same call again is")
	}
	if s.duplicate("stop-rest", body) || s.duplicate("user-prompt-submit", []byte(`{"session_id":"s","prompt":"y"}`)) {
		t.Fatal("another event, or other input, is not")
	}
}

func TestAnswersReadsWhatTheUserChose(t *testing.T) {
	got := answers(json.RawMessage(`{"questions":[{"question":"What kind?","options":[{"label":"Game lobby","description":"Players gather."},{"label":"Clinic","description":"Check in."}]},{"question":"Skipped?"}],"answers":{"What kind?":"Game lobby"}}`))
	if got != "Q: What kind?\nA: Game lobby\n   (Game lobby: Players gather.)\n" {
		t.Fatalf("got %q", got)
	}
	for _, none := range []string{`"The user declined"`, `{}`, ``, `[1]`, `{"questions":[{"question":"a"}]}`} {
		if got := answers(json.RawMessage(none)); got != "" {
			t.Errorf("%s: got %q", none, got)
		}
	}
}
