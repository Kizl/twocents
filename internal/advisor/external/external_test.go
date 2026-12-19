package external

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kizl/twocents/internal/core"
	"github.com/Kizl/twocents/pkg/advisorsdk"
)

type duplex struct {
	io.Reader
	io.WriteCloser
}

func (d duplex) Close() error { return d.WriteCloser.Close() }

// connect wires an SDK advisor to the core-side client through in-memory pipes.
func connect(t *testing.T, adv advisorsdk.Advisor, cfg core.AdvisorConfig) *Advisor {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	go func() {
		adv.Serve(c2sR, s2cW)
		s2cW.Close()
	}()
	a, err := NewFromConn("test", cfg, duplex{s2cR, c2sW})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestRoundTripAndSubscriptions(t *testing.T) {
	var gotPrompt string
	adv := advisorsdk.Advisor{
		Name:   "t",
		Events: []string{advisorsdk.TaskStarted, advisorsdk.FileChanged},
		Review: func(_ context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
			if ev.Type == advisorsdk.TaskStarted {
				gotPrompt = ev.Prompt
				return []advisorsdk.Advice{{Rule: "r", Text: "m, see a.go"}}, nil
			}
			return []advisorsdk.Advice{{Rule: "v", Evidence: ev.Added[0].Text,
				Text: "m", Enforcement: "advisory"}}, nil
		},
	}

	// Without consent, task_started (and context_shared/consult) are not subscribed and never sent.
	noShare := connect(t, adv, core.AdvisorConfig{})
	if ev := noShare.Events(); len(ev) != 1 || ev[0] != core.EventFileChanged {
		t.Fatalf("events without consent = %v", ev)
	}
	if out, _ := noShare.Review(context.Background(), core.Event{Type: core.EventTaskStarted, Prompt: "secret"}); out != nil || gotPrompt != "" {
		t.Fatal("prompt sent without consent")
	}

	// With consent and an enforcement override.
	a := connect(t, adv, core.AdvisorConfig{Share: []string{"prompt"}, Enforcement: core.Required})
	if ev := a.Events(); len(ev) != 2 {
		t.Fatalf("events = %v", ev)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := a.Review(ctx, core.Event{Type: core.EventTaskStarted, Prompt: "add logging"})
	if err != nil || len(out) != 1 || out[0].Text != "m, see a.go" || gotPrompt != "add logging" {
		t.Fatalf("task_started: %+v %v prompt=%q", out, err, gotPrompt)
	}
	out, err = a.Review(ctx, core.Event{Type: core.EventFileChanged, Added: []core.AddedLine{{Line: 3, Text: "x()"}}})
	if err != nil || len(out) != 1 || out[0].Evidence != "x()" || out[0].Enforcement != core.Required {
		t.Fatalf("file_changed: %+v %v", out, err)
	}
}

func TestAdvisorErrorSurfaces(t *testing.T) {
	adv := advisorsdk.Advisor{Name: "e", Events: []string{advisorsdk.FileChanged},
		Review: func(context.Context, advisorsdk.Event) ([]advisorsdk.Advice, error) { return nil, io.ErrUnexpectedEOF }}
	a := connect(t, adv, core.AdvisorConfig{})
	if _, err := a.Review(context.Background(), core.Event{Type: core.EventFileChanged}); err == nil {
		t.Fatal("expected error")
	}
}

func TestHTTPAdvisorJSONAndSessions(t *testing.T) {
	var calls atomic.Int32
	adv := advisorsdk.Advisor{Name: "h", Events: []string{advisorsdk.FileChanged},
		Review: func(_ context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
			calls.Add(1)
			return []advisorsdk.Advice{{Rule: "r", Evidence: ev.Added[0].Text, Text: "m"}}, nil
		}}
	var sawSession, sawAuth atomic.Bool
	h := adv.HTTPHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("mcp-session-id") != "" {
			sawSession.Store(true)
		}
		if r.Header.Get("authorization") == "Bearer s3cret" {
			sawAuth.Store(true)
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	t.Setenv("WATCHER_TOKEN", "s3cret")
	a, err := New("watcher", t.TempDir(), core.AdvisorConfig{URL: srv.URL,
		Headers: map[string]string{"Authorization": "Bearer ${WATCHER_TOKEN}"}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	out, err := a.Review(context.Background(), core.Event{Type: core.EventFileChanged, Added: []core.AddedLine{{Line: 1, Text: "x()"}}})
	if err != nil || len(out) != 1 || out[0].Evidence != "x()" {
		t.Fatalf("%+v %v", out, err)
	}
	if !sawSession.Load() || !sawAuth.Load() {
		t.Fatalf("session=%v auth=%v", sawSession.Load(), sawAuth.Load())
	}
}

func TestHTTPAdvisorSSEResponse(t *testing.T) {
	adv := advisorsdk.Advisor{Name: "s", Events: []string{advisorsdk.FileChanged},
		Review: func(context.Context, advisorsdk.Event) ([]advisorsdk.Advice, error) {
			return []advisorsdk.Advice{{Rule: "sse", Evidence: "y", Text: "m"}}, nil
		}}
	inner := adv.HTTPHandler()
	// Wrap: answer tools/call as an SSE stream with a progress notification first.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"tools/call"`) {
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			inner.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		inner.ServeHTTP(rec, r)
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", strings.TrimSpace(rec.Body.String()))
	}))
	defer srv.Close()
	a, err := New("sse", t.TempDir(), core.AdvisorConfig{URL: srv.URL}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	out, err := a.Review(context.Background(), core.Event{Type: core.EventFileChanged})
	if err != nil || len(out) != 1 || out[0].Rule != "sse" {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestEventsFromSchemaVariants(t *testing.T) {
	cases := map[string]string{
		"inline enum":                   `{"properties":{"event":{"properties":{"type":{"type":"string","enum":["file_changed"]}}}}}`,
		"pydantic $ref":                 `{"properties":{"event":{"$ref":"#/$defs/Event"}},"$defs":{"Event":{"properties":{"type":{"enum":["task_started","file_changed"]}}}}}`,
		"zod definitions + anyOf const": `{"properties":{"event":{"allOf":[{"$ref":"#/definitions/E"}]}},"definitions":{"E":{"properties":{"type":{"anyOf":[{"const":"task_started"},{"const":"file_changed"}]}}}}}`,
	}
	for name, js := range cases {
		var m map[string]any
		json.Unmarshal([]byte(js), &m)
		if got := EventsFromSchema(m); len(got) == 0 || got[len(got)-1] != "file_changed" {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

// TestPythonSDKAdvisor runs a real advisor written with the official Python MCP
// SDK, if one is available (set TWOCENTS_TEST_PYTHON to its interpreter).
func TestPythonSDKAdvisor(t *testing.T) {
	py, script := os.Getenv("TWOCENTS_TEST_PYTHON"), os.Getenv("TWOCENTS_TEST_PY_ADVISOR")
	if py == "" || script == "" {
		t.Skip("set TWOCENTS_TEST_PYTHON and TWOCENTS_TEST_PY_ADVISOR to run")
	}
	a, err := New("py", t.TempDir(), core.AdvisorConfig{Command: py, Args: []string{script}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if ev := a.DeclaredEvents(); len(ev) != 2 {
		t.Fatalf("events %v", ev)
	}
	out, err := a.Review(context.Background(), core.Event{Type: core.EventFileChanged, Project: "/x",
		Added: []core.AddedLine{{Line: 1, Text: "# TODO fix"}}})
	if err != nil || len(out) != 1 || out[0].Rule != "no-todo" {
		t.Fatalf("%+v %v", out, err)
	}
}

// TestZeroDepPythonAdvisor runs sdk/python's stdio advisor if python3 exists.
func TestZeroDepPythonAdvisor(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	script, _ := filepath.Abs("../../../sdk/python/examples/watcher.py")
	a, err := New("watcher", t.TempDir(), core.AdvisorConfig{Command: py, Args: []string{script}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if ev := a.DeclaredEvents(); len(ev) != 4 {
		t.Fatalf("events %v", ev)
	}
	out, err := a.Review(context.Background(), core.Event{Type: core.EventFileChanged, Project: "/p",
		Added: []core.AddedLine{{Line: 3, Text: "x = 1  # TODO"}}})
	if err != nil || len(out) != 1 || out[0].Evidence != "x = 1  # TODO" {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestContextConsent(t *testing.T) {
	adv := advisorsdk.Advisor{Name: "c", Events: []string{advisorsdk.ContextShared, advisorsdk.Consult, advisorsdk.FileChanged},
		Review: func(context.Context, advisorsdk.Event) ([]advisorsdk.Advice, error) { return nil, nil }}
	if ev := connect(t, adv, core.AdvisorConfig{}).Events(); len(ev) != 1 {
		t.Fatalf("without consent: %v", ev)
	}
	if ev := connect(t, adv, core.AdvisorConfig{Share: []string{"context"}}).Events(); len(ev) != 3 {
		t.Fatalf("with consent: %v", ev)
	}
}

// A reply is the agent answering one of the advisor's own findings, so unlike consult it needs no "context" consent.
// The advisor gets it whole and can tell that this twocents supports replies.
func TestReplyNeedsNoConsentAndArrivesWhole(t *testing.T) {
	var got *advisorsdk.ReplyTo
	var supports bool
	adv := advisorsdk.Advisor{Name: "r", Events: []string{advisorsdk.FileChanged, advisorsdk.Reply},
		Review: func(ctx context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
			got, supports = ev.Reply, advisorsdk.SpeakerFrom(ctx).Supports(ev.Session, "reply")
			return []advisorsdk.Advice{{Rule: "answer", Text: "noted"}}, nil
		}}
	if ev := connect(t, adv, core.AdvisorConfig{}).Events(); len(ev) != 2 {
		t.Fatalf("reply should be subscribed without consent: %v", ev)
	}
	reply := core.Event{Type: core.EventReply, Session: "s", Reply: &core.Reply{Finding: "f1", Rule: "layout",
		Text: "move it", Message: "it stays on purpose"}}
	out, err := connect(t, adv, core.AdvisorConfig{}).Review(context.Background(), reply)
	if err != nil || len(out) != 1 || got == nil || got.Finding != "f1" || got.Message != "it stays on purpose" || !supports {
		t.Fatalf("reply: %+v %v %+v supports=%v", out, err, got, supports)
	}
}

func TestDebugModeRecordsWhyTheAdvisorKeptQuiet(t *testing.T) {
	var asked []bool
	adv := advisorsdk.Advisor{Name: "d", Events: []string{advisorsdk.FileChanged},
		Review: func(ctx context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
			asked = append(asked, advisorsdk.Debugging(ctx))
			if ev.File == "quiet.md" {
				return nil, nil // in debug mode, but says nothing about why
			}
			advisorsdk.Trace(ctx, "skipped: %s is not code", ev.File)
			return nil, nil
		}}
	review := func(cfg core.AdvisorConfig, file string) []string {
		ctx, lines := core.WithDebug(context.Background())
		if _, err := connect(t, adv, cfg).Review(ctx, core.Event{Type: core.EventFileChanged, Session: "s", File: file}); err != nil {
			t.Fatal(err)
		}
		return lines()
	}
	if got := review(core.AdvisorConfig{}, "README.md"); len(got) != 0 {
		t.Fatalf("without debug, nothing should be recorded: %q", got)
	}
	if got := review(core.AdvisorConfig{Debug: true}, "README.md"); len(got) != 1 || got[0] != "skipped: README.md is not code" {
		t.Fatalf("debug lines: %q", got)
	}
	if got := review(core.AdvisorConfig{Debug: true}, "quiet.md"); len(got) != 1 || got[0] != "(it gave no reason)" {
		t.Fatalf("an advisor that explains nothing should be marked so: %q", got)
	}
	if len(asked) != 3 || asked[0] || !asked[1] || !asked[2] {
		t.Fatalf("the advisor should be told debug mode only when it's on: %v", asked)
	}
}
