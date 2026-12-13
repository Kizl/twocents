package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kizl/skill-issue/internal/core"
)

func script(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "m.sh")
	os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755)
	return p
}

func TestCLIModelSelection(t *testing.T) {
	ctx := context.Background()
	c := &CLI{Name: "claude-haiku-5-5"}
	if a, _ := c.args(""); !strings.Contains(strings.Join(a, " "), "--model claude-haiku-5-5 --tools") {
		t.Fatalf("default command: %v", a)
	}
	if a, _ := c.args("sonnet"); !strings.Contains(strings.Join(a, " "), "--model sonnet") {
		t.Fatalf("rule override: %v", a)
	}
	echo := script(t, `cat >/dev/null; echo "got $1"`)
	c = &CLI{Name: "small", Command: echo + " {model}"}
	for override, want := range map[string]string{"": "got small", "big": "got big"} {
		if r, err := c.Complete(ctx, Request{Model: override}); err != nil || strings.TrimSpace(r.Text) != want {
			t.Errorf("%q: %+v %v", override, r, err)
		}
	}
	c.Command = echo
	if _, err := c.Complete(ctx, Request{Model: "big"}); err == nil || !strings.Contains(err.Error(), "{model}") {
		t.Errorf("an override that can't be applied must not be ignored: %v", err)
	}
}

func TestCLIResult(t *testing.T) {
	ok := script(t, `cat >/dev/null; echo '{"type":"result","is_error":false,"result":"[]","total_cost_usd":0.0004,"usage":{"input_tokens":2,"cache_creation_input_tokens":10,"cache_read_input_tokens":100,"output_tokens":7},"modelUsage":{"claude-haiku-5-5":{}}}'`)
	r, err := (&CLI{Command: ok}).Complete(context.Background(), Request{})
	if err != nil || r != (Reply{Text: "[]", Model: "claude-haiku-5-5", InTokens: 112, OutTokens: 7, CostUSD: 0.0004}) {
		t.Fatalf("%+v %v", r, err)
	}
	for _, exit := range []string{"0", "1"} {
		bad := script(t, `cat >/dev/null; echo '{"type":"result","is_error":true,"result":"spend limit reached"}'; exit `+exit)
		if _, err := (&CLI{Command: bad}).Complete(context.Background(), Request{}); err == nil || !strings.Contains(err.Error(), "spend limit reached") {
			t.Fatalf("exit %s: the reason was lost: %v", exit, err)
		}
	}
}

func TestAnthropic(t *testing.T) {
	var sent map[string]any
	stop := "end_turn"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&sent)
		json.NewEncoder(w).Encode(map[string]any{"stop_reason": stop, "usage": map[string]int{"input_tokens": 50, "output_tokens": 9},
			"content": []map[string]string{{"type": "thinking"}, {"type": "text", "text": "[]"}}})
	}))
	defer srv.Close()
	a := newAnthropic(core.ModelConfig{Name: "claude-haiku-5-5", BaseURL: srv.URL, TimeoutSeconds: 5})
	r, err := a.Complete(context.Background(), Request{Prompt: "p", Model: "claude-sonnet-5-5"})
	if err != nil || r != (Reply{Text: "[]", Model: "claude-sonnet-5-5", InTokens: 50, OutTokens: 9}) || sent["model"] != "claude-sonnet-5-5" {
		t.Fatalf("%+v %v %v", r, err, sent)
	}
	for _, stop = range []string{"max_tokens", "refusal"} {
		if _, err := a.Complete(context.Background(), Request{}); err == nil {
			t.Errorf("%s must be an error, not an answer with no findings", stop)
		}
	}
}
