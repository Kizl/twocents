// Package advisorsdk turns a Go function into a skill-issue advisor.
//
// An advisor is an ordinary MCP server (stdio transport) exposing one tool named
// "review". Skill Issue calls it with an Event and the advisor returns Advice. The
// event types an advisor handles are declared in the tool's input schema, so
// there is no separate manifest to keep in sync.
//
//	func main() {
//		advisorsdk.Advisor{
//			Name:   "my-advisor",
//			Events: []string{advisorsdk.TaskStarted, advisorsdk.FileChanged},
//			Review: func(ctx context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
//				return nil, nil // nothing to say is the common case
//			},
//		}.Main()
//	}
//
// Advisors in other languages only need an MCP SDK and the same tool contract.
package advisorsdk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
)

// Event types.
const (
	TaskStarted = "task_started" // Prompt is set; only sent if the user shares prompts with this advisor
	// TaskClarified: Prompt holds the questions the agent asked the user and the answers. Needs the same permission.
	TaskClarified = "task_clarified"
	FileChanged   = "file_changed" // File, Diff and Added are set
	// ContextShared: Context is what the driving agent chose to tell advisors.
	// Only sent if the user shares "context" with this advisor.
	ContextShared = "context_shared"
	// Consult: Question is what the driving agent asked; reply with Answer advice.
	// Only sent if the user shares "context" with this advisor.
	Consult = "consult"
)

// Advice kinds.
const (
	Violation  = "violation"  // Evidence must be an added line, copied exactly
	Suggestion = "suggestion" // Ref must be a repo-relative file that exists, or an https link
	Context    = "context"    // Ref must be a repo-relative file that exists, or an https link
	Guidance   = "guidance"   // how to approach a task; no Ref, but Fix must say what to do
	Answer     = "answer"     // reply to a Consult; Ref optional
)

// Event is what skill-issue sends to an advisor.
type Event struct {
	Type     string      `json:"type"`
	Project  string      `json:"project"` // absolute repo root; advisors may read files under it
	Session  string      `json:"session"`
	File     string      `json:"file,omitempty"`
	Diff     string      `json:"diff,omitempty"`
	Added    []AddedLine `json:"added,omitempty"`
	Prompt   string      `json:"prompt,omitempty"`
	Context  string      `json:"context,omitempty"`
	Question string      `json:"question,omitempty"`
}

// AddedLine is a line introduced by a change.
type AddedLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Advice is one thing an advisor wants the principal agent to know.
type Advice struct {
	Kind        string  `json:"kind"`
	Rule        string  `json:"rule"`
	Evidence    string  `json:"evidence,omitempty"`
	Ref         string  `json:"ref,omitempty"`
	Message     string  `json:"message"`
	Fix         string  `json:"fix,omitempty"`
	Confidence  float64 `json:"confidence"`
	Enforcement string  `json:"enforcement,omitempty"` // "required" or "advisory" (violations only)
}

// Advisor describes an advisor and its review function.
type Advisor struct {
	Name        string
	Version     string
	Description string
	Events      []string
	Review      func(ctx context.Context, ev Event) ([]Advice, error)
}

// Main serves the advisor on stdin/stdout and exits when stdin closes.
func (a Advisor) Main() {
	if err := a.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ReviewSchema returns the input schema advertised for the review tool.
func ReviewSchema(events []string) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"event": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"type":     map[string]any{"type": "string", "enum": events},
					"project":  map[string]any{"type": "string"},
					"session":  map[string]any{"type": "string"},
					"file":     map[string]any{"type": "string"},
					"diff":     map[string]any{"type": "string"},
					"prompt":   map[string]any{"type": "string"},
					"context":  map[string]any{"type": "string"},
					"question": map[string]any{"type": "string"},
					"added":    map[string]any{"type": "array"},
				},
				"required": []string{"type", "project"},
			},
		},
		"required": []string{"event"},
	}
}

// Serve runs the MCP stdio loop: newline-delimited JSON-RPC 2.0.
func (a Advisor) Serve(r io.Reader, w io.Writer) error {
	dec := json.NewDecoder(r)
	var wmu sync.Mutex
	send := func(m rpcMsg) {
		m.JSONRPC = "2.0"
		b, _ := json.Marshal(m)
		wmu.Lock()
		defer wmu.Unlock()
		w.Write(append(b, '\n'))
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		var m rpcMsg
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(m.ID) == 0 {
			continue // notification (e.g. notifications/initialized)
		}
		wg.Add(1)
		go func(m rpcMsg) {
			defer wg.Done()
			result, rerr := a.handle(context.Background(), m)
			if rerr != nil {
				send(rpcMsg{ID: m.ID, Error: rerr})
			} else {
				send(rpcMsg{ID: m.ID, Result: result})
			}
		}(m)
	}
}

func (a Advisor) handle(ctx context.Context, m rpcMsg) (any, *rpcError) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		v := a.Version
		if v == "" {
			v = "0.0.0"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": a.Name, "version": v},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		desc := a.Description
		if desc == "" {
			desc = "Skill Issue advisor: review an event from a coding agent session and return advice."
		}
		return map[string]any{"tools": []any{map[string]any{
			"name": "review", "description": desc, "inputSchema": ReviewSchema(a.Events),
		}}}, nil
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Event Event `json:"event"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name != "review" {
			return nil, &rpcError{-32602, "unknown tool or bad arguments"}
		}
		advice, err := a.Review(ctx, p.Arguments.Event)
		if err != nil {
			return map[string]any{"isError": true,
				"content": []any{map[string]any{"type": "text", "text": err.Error()}}}, nil
		}
		if advice == nil {
			advice = []Advice{}
		}
		out := map[string]any{"advice": advice}
		b, _ := json.Marshal(out)
		return map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": string(b)}},
			"structuredContent": out,
		}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + m.Method}
}

// HTTPHandler serves the advisor over MCP's streamable HTTP transport, so one
// long-running process can advise every session on a machine (or a team).
// Replies are plain JSON; no server-initiated streams are needed.
func (a Advisor) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			w.WriteHeader(http.StatusOK) // session end; advisors here are stateless
			return
		case http.MethodPost:
		default:
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var m rpcMsg
		if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&m); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(m.ID) == 0 {
			w.WriteHeader(http.StatusAccepted) // notification
			return
		}
		result, rerr := a.handle(r.Context(), m)
		if m.Method == "initialize" {
			b := make([]byte, 16)
			rand.Read(b)
			w.Header().Set("Mcp-Session-Id", hex.EncodeToString(b))
		}
		out := rpcMsg{JSONRPC: "2.0", ID: m.ID}
		if rerr != nil {
			out.Error = rerr
		} else {
			out.Result = result
		}
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}

// ListenAndServe runs the advisor as an HTTP service at addr (e.g. "127.0.0.1:7600"),
// with the MCP endpoint at /mcp. Configure it in skill-issue with
// {"url": "http://127.0.0.1:7600/mcp"}.
func (a Advisor) ListenAndServe(addr string) error {
	mux := http.NewServeMux()
	mux.Handle("/mcp", a.HTTPHandler())
	return http.ListenAndServe(addr, mux)
}
