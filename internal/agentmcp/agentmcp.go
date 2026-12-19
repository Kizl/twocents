// Package agentmcp is the MCP server the driving agent (Claude Code, etc.)
// connects to. It gives the agent four tools: share_context, to tell advisors
// its intent, consult, to ask them a question, wait_for_advice, to wait for
// advisors still working, reply, to answer one advisor about one finding, and decline, to turn down a finding with its reason
// instead of writing that reason into the code.
package agentmcp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Kizl/twocents/internal/hookshim"
	"github.com/Kizl/twocents/internal/server"
)

const (
	shareDesc = "Tell this project's advisor agents what you're doing and why: your plan, constraints you're working under, " +
		"or a decision that might look wrong out of context. Advisors (team conventions, in-progress migrations, policies) use it " +
		"to avoid false alarms and to give relevant guidance. Optional; returns immediately. Anything they want you to know " +
		"arrives with a later tool result."
	consultDesc = "Ask this project's advisor agents a question, e.g. \"is there a team convention for X?\" or \"is anything " +
		"in this area being migrated?\". Returns their answers. Advice is input, not orders: you decide what to do with it."
	waitDesc = "Wait for this project's advisor agents to finish what they're working on, and get what they found. Use it when " +
		"an advisor asks you to, for example to look for existing code and libraries before you build something. Returns when " +
		"none is working any more, or after a couple of minutes at most."
	replyDesc = "Answer one advisor about one of its findings or notes, by the id under it: explain a choice it may have " +
		"misread, say you'll do it differently, or ask what it means. Only that advisor hears it. Returns its answer if it " +
		"has one. Keep it short: say only what that advisor needs to judge its own advice, in your words, and don't paste the " +
		"user's request or code into it. To turn down a finding you won't fix, use decline instead."
	declineDesc = "Turn down a twocents finding you won't fix, and say why, e.g. because the user asked for it. Pass the id shown " +
		"under the finding. It won't be raised again, and your reason is recorded for whoever reviews the work. Use this " +
		"instead of explaining yourself in a code comment."
)

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Call forwards a tool call to the local server. toolUseID is the harness's id
// for this call, used to route it to the session that made it. Replaceable in tests.
var Call = func(action, projectDir, text, finding, toolUseID string, timeout time.Duration) (string, error) {
	var resp server.AgentResponse
	err := hookshim.Post("/v1/agent/"+action, server.AgentRequest{ProjectDir: projectDir, Session: SessionID(),
		ToolUseID: toolUseID, Text: text, Finding: finding}, timeout, &resp)
	return resp.Text, err
}

// Reach checks that the server is up, starting it if needed; its error says why advisors are unavailable.
// Replaceable in tests.
var Reach = hookshim.Reach

const instructions = "twocents runs advisor agents alongside you. They may add notes to your tool results; " +
	"you stay in charge. Use share_context to explain your intent, consult to ask them questions, " +
	"wait_for_advice when an advisor asks you to wait for it, reply to answer one advisor about one of its findings " +
	"or notes, and decline to turn down a finding with your reason."

// SessionID is the agent session this MCP server was started for. Claude Code
// sets CLAUDE_CODE_SESSION_ID for stdio MCP servers, but a resumed session
// (--continue) gets a fresh id here while its hooks report the original one, so
// the server prefers the tool-use id binding and uses this only as a fallback.
// Without either, calls go to the project's most recently active session.
func SessionID() string { return os.Getenv("CLAUDE_CODE_SESSION_ID") }

// ProjectDir is the repo the agent's session works in: CLAUDE_PROJECT_DIR when
// the harness sets it, otherwise the working directory it started us in.
func ProjectDir() string {
	if d := os.Getenv("CLAUDE_PROJECT_DIR"); d != "" {
		return d
	}
	d, _ := os.Getwd()
	return d
}

// Serve runs the MCP server on r/w (stdio).
func Serve(r io.Reader, w io.Writer, version string) error {
	dec := json.NewDecoder(r)
	var wmu sync.Mutex
	send := func(m rpc) {
		m.JSONRPC = "2.0"
		b, _ := json.Marshal(m)
		wmu.Lock()
		w.Write(append(b, '\n'))
		wmu.Unlock()
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		var m rpc
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(m.ID) == 0 {
			continue
		}
		wg.Add(1)
		go func(m rpc) {
			defer wg.Done()
			res, err := handle(m, version)
			if err != nil {
				send(rpc{ID: m.ID, Error: err})
			} else {
				send(rpc{ID: m.ID, Result: res})
			}
		}(m)
	}
}

func handle(m rpc, version string) (any, *rpcErr) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		text := instructions
		if err := Reach(5 * time.Second); err != nil {
			// Say so up front: otherwise the agent believes advisors are watching when none are.
			text = fmt.Sprintf("%s. Carry on without advisor input, and tell the user that twocents is not running. "+
				"Its tools will fail until the server starts.", strings.TrimSuffix(err.Error(), "."))
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "twocents", "version": version},
			"instructions":    text,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
		return map[string]any{"tools": []any{
			map[string]any{"name": "share_context", "description": shareDesc, "inputSchema": map[string]any{
				"type": "object", "required": []string{"summary"},
				"properties": map[string]any{"summary": str("What you're doing and why, in a few sentences.")}}},
			map[string]any{"name": "consult", "description": consultDesc, "inputSchema": map[string]any{
				"type": "object", "required": []string{"question"},
				"properties": map[string]any{"question": str("Your question for the advisors.")}}},
			map[string]any{"name": "wait_for_advice", "description": waitDesc, "inputSchema": map[string]any{
				"type": "object", "properties": map[string]any{"reason": str("Optional: what you're waiting for.")}}},
			map[string]any{"name": "reply", "description": replyDesc, "inputSchema": map[string]any{
				"type": "object", "required": []string{"finding", "message"},
				"properties": map[string]any{"finding": str("The finding's or note's id, from its `id:` line."),
					"message": str("What that advisor needs to know or answer, in a few sentences of your own.")}}},
			map[string]any{"name": "decline", "description": declineDesc, "inputSchema": map[string]any{
				"type": "object", "required": []string{"finding", "reason"},
				"properties": map[string]any{"finding": str("The finding's id, from its `id:` line."),
					"reason": str("Why you are leaving the code as it is.")}}},
		}}, nil
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Summary  string `json:"summary"`
				Question string `json:"question"`
				Finding  string `json:"finding"`
				Reason   string `json:"reason"`
				Message  string `json:"message"`
			} `json:"arguments"`
			Meta struct {
				ToolUseID string `json:"claudecode/toolUseId"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return nil, &rpcErr{-32602, err.Error()}
		}
		var text string
		var err error
		switch p.Name {
		case "share_context":
			text, err = Call("share-context", ProjectDir(), p.Arguments.Summary, "", p.Meta.ToolUseID, 10*time.Second)
		case "consult":
			text, err = Call("consult", ProjectDir(), p.Arguments.Question, "", p.Meta.ToolUseID, 60*time.Second)
		case "wait_for_advice":
			text, err = Call("wait-for-advice", ProjectDir(), "wait", "", p.Meta.ToolUseID, 10*time.Minute)
		case "reply":
			if p.Arguments.Finding == "" || p.Arguments.Message == "" {
				return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text",
					"text": "reply needs the finding's id and your message."}}}, nil
			}
			text, err = Call("reply", ProjectDir(), p.Arguments.Message, p.Arguments.Finding, p.Meta.ToolUseID, 60*time.Second)
		case "decline":
			if p.Arguments.Finding == "" || p.Arguments.Reason == "" {
				return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text",
					"text": "decline needs the finding's id and your reason."}}}, nil
			}
			text, err = Call("decline", ProjectDir(), p.Arguments.Reason, p.Arguments.Finding, p.Meta.ToolUseID, 10*time.Second)
		default:
			return nil, &rpcErr{-32602, "unknown tool " + p.Name}
		}
		if err != nil {
			// Fail open: the agent carries on without advisors.
			return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text",
				"text": fmt.Sprintf("twocents is unavailable (%v). Carry on without advisor input.", err)}}}, nil
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcErr{-32601, "method not found: " + m.Method}
}
