// Package advisorsdk turns a Go function into a twocents advisor.
//
// An advisor is an ordinary MCP server (stdio transport) exposing one tool named
// "review". Twocents calls it with an Event and the advisor returns Advice. The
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
// An advisor can also speak without being asked: keep working after a review returns, and send advice when it
// is ready. Set Start to get a Speaker (or take one from a review's context with SpeakerFrom):
//
//	Start: func(sp *advisorsdk.Speaker) { speaker = sp },
//	...
//	speaker.Working(ev.Session, true)
//	go func() {
//		defer speaker.Working(ev.Session, false)
//		speaker.Say(ev.Session, advisorsdk.Advice{Rule: "dup", Text: "...", File: "app/x.go", Evidence: "func load() {"})
//	}()
//
// Twocents passes it on with the agent's next tool call or turn. It never wakes an agent that has stopped.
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
	"time"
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
	// Consult: Question is what the driving agent asked; any advice you return is your answer.
	// Only sent if the user shares "context" with this advisor.
	Consult = "consult"
	// FindingOutcome: Outcome says what came of a finding you raised (File is its file). Advice you return is
	// passed on unasked: with the agent's next tool call or turn, never waking it.
	FindingOutcome = "finding_outcome"
	// Reply: the driving agent answered one of your findings or notes; Reply says which and what it said. Advice you
	// return is your answer, given straight back to the agent. Sent only to you, under that finding's session; it
	// needs no consent, since the agent wrote it for you. Check Speaker.Supports(session, "reply").
	Reply = "reply"
	// SessionChanged: the driving agent's session started, resumed, was compacted or ended; Lifecycle says which.
	// Use it to decide what to keep or forget of the session. It carries no content and needs no consent. started
	// and resumed are sent to every subscribed advisor; compacted and ended only if you were sent events from the
	// session. Check Speaker.Supports(session, "lifecycle").
	SessionChanged = "session_changed"
)

// Lifecycle changes, for SessionChanged.
const (
	Started   = "started"   // a new conversation; Reason "clear" if the user cleared the last one
	Resumed   = "resumed"   // an earlier conversation is back, with what it knew
	Compacted = "compacted" // the agent's history was summarized: what you told it earlier may be gone from it
	Ended     = "ended"     // it closed; it may still be resumed later
)

// Event is what twocents sends to an advisor.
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
	Outcome  *Outcome    `json:"outcome,omitempty"` // FindingOutcome only
	Reply    *ReplyTo    `json:"reply,omitempty"`   // Reply only
	// SessionChanged only
	Lifecycle *Lifecycle `json:"lifecycle,omitempty"`
}

// Lifecycle is a change in the driving agent's session. Reason is the harness's own word for it, if it gave one:
// startup, clear, resume or compact when a session starts; clear, logout, prompt_input_exit or other when it ends.
type Lifecycle struct {
	Change string `json:"change"`
	Reason string `json:"reason,omitempty"`
}

// ReplyTo is the driving agent answering one of your findings or notes.
type ReplyTo struct {
	Finding  string `json:"finding"` // the id the agent was shown
	Rule     string `json:"rule"`
	Text     string `json:"text"`               // what you said
	Evidence string `json:"evidence,omitempty"` // the line it was about, for an issue
	Message  string `json:"message"`            // what the agent said back
}

// Outcome is what came of a finding you raised.
type Outcome struct {
	Finding  string `json:"finding"` // the id the agent was shown
	Rule     string `json:"rule"`
	Text     string `json:"text"`
	Evidence string `json:"evidence,omitempty"`
	Result   string `json:"result"`           // fixed, declined, nearby (edited next to it), ignored (still there at the end of the turn) or reopened
	Reason   string `json:"reason,omitempty"` // declined: the agent's reason, if the user shares "context" with you
}

// AddedLine is a line introduced by a change.
type AddedLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Advice is one thing an advisor wants the principal agent to know. Say it in Text, in your own words: what is
// wrong, what to do, where to look. Advice that quotes a line of the edited file in Evidence is an issue about
// that line, and twocents watches whether it is fixed. Anything else is a note.
type Advice struct {
	Rule        string `json:"rule"`
	Text        string `json:"text"`
	Evidence    string `json:"evidence,omitempty"`    // an added line, copied exactly
	Enforcement string `json:"enforcement,omitempty"` // "required" keeps the agent from stopping until it is fixed or declined
	File        string `json:"file,omitempty"`        // with Speaker.Say: the file Evidence is in (in a review reply it's the event's)
}

// Speaker sends what an advisor has to say without being asked, to a session it has had events from.
type Speaker struct {
	send func(session string, method string, params any) bool
	host func(session string) map[string]any // what the twocents that sent session's events supports
}

// Supports reports whether the twocents that sent session's events said it supports feature: "advice", "status",
// "outcomes", "wait_for_advice" (the agent can wait for advisors still working), "reply" (the agent can answer
// one of your findings, as a Reply event) or "lifecycle" (SessionChanged events are sent). Over HTTP it is known once that twocents has sent an event for session.
func (s *Speaker) Supports(session, feature string) bool {
	if s == nil || s.host == nil {
		return false
	}
	_, ok := s.host(session)[feature].(map[string]any)
	return ok
}

// hostFeatures reads what twocents supports from initialize's params: capabilities.experimental.twocents.
func hostFeatures(params json.RawMessage) map[string]any {
	var p struct {
		Capabilities struct {
			Experimental struct {
				Twocents map[string]any `json:"twocents"`
			} `json:"experimental"`
		} `json:"capabilities"`
	}
	json.Unmarshal(params, &p)
	return p.Capabilities.Experimental.Twocents
}

// Say sends advice to session. It reports whether it could be sent (over HTTP: whether twocents is listening).
func (s *Speaker) Say(session string, advice ...Advice) bool {
	if s == nil || len(advice) == 0 {
		return false
	}
	return s.send(session, "notifications/twocents/advice", map[string]any{"session": session, "advice": advice})
}

// Working tells twocents whether you are still working on session. If the user lets you hold the agent, it waits
// for you at Stop (up to stop_wait_seconds) while you are working. Say false when you're done, even if you
// have nothing to say.
func (s *Speaker) Working(session string, working bool) bool {
	if s == nil {
		return false
	}
	return s.send(session, "notifications/twocents/status", map[string]any{"session": session, "working": working})
}

type speakerKey struct{}

// SpeakerFrom returns the Speaker for the connection a review came in on.
func SpeakerFrom(ctx context.Context) *Speaker {
	sp, _ := ctx.Value(speakerKey{}).(*Speaker)
	return sp
}

// Advisor describes an advisor and its review function.
type Advisor struct {
	Name        string
	Version     string
	Description string
	Events      []string
	Review      func(ctx context.Context, ev Event) ([]Advice, error)
	// Start, if set, is called once when serving starts, with the Speaker for advice sent without being asked.
	Start func(sp *Speaker)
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
	var hmu sync.Mutex
	var host map[string]any
	sp := &Speaker{send: func(_ string, method string, params any) bool {
		b, _ := json.Marshal(params)
		send(rpcMsg{Method: method, Params: b})
		return true
	}, host: func(string) map[string]any { hmu.Lock(); defer hmu.Unlock(); return host }}
	if a.Start != nil {
		a.Start(sp)
	}
	ctx := context.WithValue(context.Background(), speakerKey{}, sp)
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
		if m.Method == "initialize" {
			hmu.Lock()
			host = hostFeatures(m.Params)
			hmu.Unlock()
		}
		wg.Add(1)
		go func(m rpcMsg) {
			defer wg.Done()
			result, rerr := a.handle(ctx, m)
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
			desc = "Twocents advisor: review an event from a coding agent session and return advice."
		}
		return map[string]any{"tools": []any{map[string]any{
			"name": "review", "description": desc, "inputSchema": ReviewSchema(a.Events),
		}}}, nil
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Event Event `json:"event"`
				Debug bool  `json:"debug"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name != "review" {
			return nil, &rpcError{-32602, "unknown tool or bad arguments"}
		}
		var trace *traceLines
		if p.Arguments.Debug {
			trace = &traceLines{}
			ctx = context.WithValue(ctx, traceKey{}, trace)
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
		if trace != nil {
			out["debug"] = trace.get()
		}
		b, _ := json.Marshal(out)
		return map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": string(b)}},
			"structuredContent": out,
		}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + m.Method}
}

type traceKey struct{}

type traceLines struct {
	mu  sync.Mutex
	all []string
}

func (t *traceLines) get() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string{}, t.all...)
}

// Debugging reports whether the user turned on debug mode for this advisor ("debug": true in its twocents config), so
// Trace is kept. Use it to skip work that only builds trace lines.
func Debugging(ctx context.Context) bool {
	_, ok := ctx.Value(traceKey{}).(*traceLines)
	return ok
}

// Trace says, in debug mode, why this review did what it did: above all why it said nothing ("skipped: not a git
// repo", "checked: no IO in modules"). For developing advisors: twocents keeps it in the audit (twocents audit show)
// and never shows it to the agent. Outside debug mode it does nothing. ctx is the one Review was given.
func Trace(ctx context.Context, format string, args ...any) {
	if t, ok := ctx.Value(traceKey{}).(*traceLines); ok {
		t.mu.Lock()
		t.all = append(t.all, fmt.Sprintf(format, args...))
		t.mu.Unlock()
	}
}

// HTTPHandler serves the advisor over MCP's streamable HTTP transport, so one
// long-running process can advise every session on a machine (or a team).
// Replies are plain JSON. Advice sent without being asked goes out on the GET
// stream twocents keeps open, to the twocents that sent that session's events.
func (a Advisor) HTTPHandler() http.Handler {
	var mu sync.Mutex
	streams := map[string]chan []byte{}  // by Mcp-Session-Id
	route := map[string]string{}         // agent session -> the Mcp-Session-Id its events came from
	hosts := map[string]map[string]any{} // by Mcp-Session-Id: what that twocents supports
	sp := &Speaker{host: func(session string) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return hosts[route[session]]
	}, send: func(session, method string, params any) bool {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		mu.Lock()
		ch := streams[route[session]]
		mu.Unlock()
		if ch == nil {
			return false
		}
		select {
		case ch <- b:
			return true
		default:
			return false // twocents isn't keeping up; drop rather than block the advisor
		}
	}}
	if a.Start != nil {
		a.Start(sp)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := r.Header.Get("Mcp-Session-Id")
		switch r.Method {
		case http.MethodDelete:
			mu.Lock()
			delete(streams, sid)
			delete(hosts, sid)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			fl, ok := w.(http.Flusher)
			if sid == "" || !ok {
				http.Error(w, "needs an Mcp-Session-Id", http.StatusBadRequest)
				return
			}
			ch := make(chan []byte, 64)
			mu.Lock()
			streams[sid] = ch
			mu.Unlock()
			defer func() {
				mu.Lock()
				if streams[sid] == ch {
					delete(streams, sid)
				}
				mu.Unlock()
			}()
			w.Header().Set("content-type", "text/event-stream")
			w.Header().Set("cache-control", "no-cache")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			tick := time.NewTicker(15 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case b := <-ch:
					fmt.Fprintf(w, "data: %s\n\n", b)
				case <-tick.C:
					fmt.Fprint(w, ": keepalive\n\n")
				}
				fl.Flush()
			}
		case http.MethodPost:
		default:
			http.Error(w, "POST, GET or DELETE", http.StatusMethodNotAllowed)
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
		if m.Method == "tools/call" && sid != "" {
			var p struct {
				Arguments struct {
					Event struct {
						Session string `json:"session"`
					} `json:"event"`
				} `json:"arguments"`
			}
			if json.Unmarshal(m.Params, &p) == nil && p.Arguments.Event.Session != "" {
				mu.Lock()
				route[p.Arguments.Event.Session] = sid
				mu.Unlock()
			}
		}
		result, rerr := a.handle(context.WithValue(r.Context(), speakerKey{}, sp), m)
		if m.Method == "initialize" {
			b := make([]byte, 16)
			rand.Read(b)
			id := hex.EncodeToString(b)
			mu.Lock()
			hosts[id] = hostFeatures(m.Params)
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", id)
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
// with the MCP endpoint at /mcp. Configure it in twocents with
// {"url": "http://127.0.0.1:7600/mcp"}.
func (a Advisor) ListenAndServe(addr string) error {
	mux := http.NewServeMux()
	mux.Handle("/mcp", a.HTTPHandler())
	return http.ListenAndServe(addr, mux)
}
