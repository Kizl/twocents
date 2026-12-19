package agentmcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestToolsAndFailOpen(t *testing.T) {
	Reach = func(time.Duration) error { return nil }
	var gotAction, gotText, gotToolUse, gotFinding string
	fail := false
	Call = func(action, dir, text, finding, toolUseID string, _ time.Duration) (string, error) {
		if fail {
			return "", errors.New("socket gone")
		}
		gotAction, gotText, gotToolUse, gotFinding = action, text, toolUseID, finding
		return "answered: " + text, nil
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go Serve(inR, outW, "test")
	sc := bufio.NewScanner(outR)
	send := func(id int, method string, params any) map[string]any {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		inW.Write(append(b, '\n'))
		sc.Scan()
		var m map[string]any
		json.Unmarshal(sc.Bytes(), &m)
		return m["result"].(map[string]any)
	}
	send(1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	tools := send(2, "tools/list", map[string]any{})["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("tools: %v", tools)
	}
	res := send(3, "tools/call", map[string]any{"name": "consult", "arguments": map[string]any{"question": "conventions?"},
		"_meta": map[string]any{"claudecode/toolUseId": "toolu_abc", "progressToken": 2}})
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if gotAction != "consult" || gotText != "conventions?" || gotToolUse != "toolu_abc" || !strings.Contains(text, "answered") {
		t.Fatalf("consult: %s %s %s %q", gotAction, gotText, gotToolUse, text)
	}
	send(4, "tools/call", map[string]any{"name": "share_context", "arguments": map[string]any{"summary": "plan"}})
	if gotAction != "share-context" || gotText != "plan" || gotToolUse != "" {
		t.Fatalf("share: %s %s %q", gotAction, gotText, gotToolUse)
	}
	send(6, "tools/call", map[string]any{"name": "decline", "arguments": map[string]any{"finding": "ab12", "reason": "user asked"}})
	if gotAction != "decline" || gotText != "user asked" || gotFinding != "ab12" {
		t.Fatalf("decline: %s %s %s", gotAction, gotText, gotFinding)
	}
	res = send(7, "tools/call", map[string]any{"name": "decline", "arguments": map[string]any{"finding": "ab12"}})
	if res["isError"] != true {
		t.Fatalf("a decline needs a reason: %v", res)
	}
	fail = true
	res = send(5, "tools/call", map[string]any{"name": "consult", "arguments": map[string]any{"question": "x"}})
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "Carry on") {
		t.Fatalf("should fail open: %v", res)
	}
}

// When the server can't start, the MCP instructions say advisors are off and why.
func TestInstructionsSayWhenUnavailable(t *testing.T) {
	Reach = func(time.Duration) error {
		return errors.New("twocents advisors are unavailable: the server could not start (bind: invalid argument)")
	}
	t.Cleanup(func() { Reach = func(time.Duration) error { return nil } })
	res, rerr := handle(rpc{ID: json.RawMessage("1"), Method: "initialize", Params: json.RawMessage(`{}`)}, "test")
	if rerr != nil {
		t.Fatal(rerr)
	}
	text := res.(map[string]any)["instructions"].(string)
	if !strings.Contains(text, "advisors are unavailable") || !strings.Contains(text, "bind: invalid argument") {
		t.Fatalf("instructions: %q", text)
	}
}
