// Package external connects to advisors running as MCP servers over stdio.
// The core is an ordinary MCP client: it calls the advisor's "review" tool.
package external

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Kizl/twocents/internal/core"
)

// Advisor adapts an MCP advisor process to core.Advisor.
type Advisor struct {
	name   string
	cfg    core.AdvisorConfig
	root   string
	logger *log.Logger

	mu     sync.Mutex
	client caller
	events []string

	pushMu sync.Mutex
	push   func(core.Push) // set by the engine; takes what the advisor sends without being asked
}

// New starts the advisor process and performs the MCP handshake.
func New(name, root string, cfg core.AdvisorConfig, logger *log.Logger) (*Advisor, error) {
	a := &Advisor{name: name, cfg: cfg, root: root, logger: logger}
	if err := a.start(); err != nil {
		return nil, err
	}
	return a, nil
}

// NewFromConn is for tests: use an existing transport instead of a process.
func NewFromConn(name string, cfg core.AdvisorConfig, rwc io.ReadWriteCloser) (*Advisor, error) {
	a := &Advisor{name: name, cfg: cfg, logger: log.New(io.Discard, "", 0)}
	c := newClient(rwc, nil, a.notified)
	if err := a.handshake(c); err != nil {
		c.Close()
		return nil, err
	}
	a.client = c
	return a, nil
}

func (a *Advisor) start() error {
	if a.cfg.URL != "" {
		c := newHTTPCaller(a.cfg.URL, a.cfg.Headers, a.notified)
		if err := a.handshake(c); err != nil {
			return fmt.Errorf("advisor %s (%s): %w", a.name, a.cfg.URL, err)
		}
		go c.listen() // the stream an HTTP advisor speaks on when nobody asked
		a.client = c
		a.logger.Printf("advisor %s connected over HTTP, events %v", a.name, a.events)
		return nil
	}
	if a.cfg.Command == "" {
		return fmt.Errorf("advisor %s: needs a command, a url, or a package", a.name)
	}
	cmd := exec.Command(a.cfg.Command, a.cfg.Args...)
	cmd.Dir = a.root
	cmd.Env = append(os.Environ(), "TWOCENTS_DISABLE=1")
	for k, v := range a.cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = &prefixWriter{logger: a.logger, prefix: "advisor " + a.name + ": "}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("advisor %s: %w", a.name, err)
	}
	c := newClient(&pipeRWC{stdout, stdin}, cmd, a.notified)
	if err := a.handshake(c); err != nil {
		c.Close()
		return fmt.Errorf("advisor %s: %w", a.name, err)
	}
	a.client = c
	a.logger.Printf("advisor %s connected, events %v", a.name, a.events)
	return nil
}

func (a *Advisor) handshake(c caller) error {
	ctx := context.Background()
	if _, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{"experimental": map[string]any{"twocents": core.Capabilities}},
		"clientInfo":      map[string]any{"name": "twocents", "version": core.Version},
	}); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	c.notify("notifications/initialized", map[string]any{})
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return fmt.Errorf("tools/list: %w", err)
	}
	var tl struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &tl); err != nil {
		return err
	}
	for _, t := range tl.Tools {
		if t.Name == "review" {
			a.events = EventsFromSchema(t.InputSchema)
			if len(a.events) == 0 {
				return errors.New(`"review" tool schema declares no event types (event.type needs an enum)`)
			}
			return nil
		}
	}
	return errors.New(`no "review" tool`)
}

func (a *Advisor) Name() string { return a.name }

// DeclaredEvents is what the advisor subscribes to, before consent filtering.
// The package manager uses it to show what changes between versions.
func (a *Advisor) DeclaredEvents() []string { return append([]string(nil), a.events...) }

// Events is the advisor's declared subscription, minus anything the user has
// not consented to share with it.
func (a *Advisor) Events() []string {
	var out []string
	for _, e := range a.events {
		if a.allowed(e) {
			out = append(out, e)
		}
	}
	return out
}

// allowed applies the user's consent: prompts need "prompt"; what the driving agent shares with or asks every
// advisor (context_shared, consult) needs "context". A reply needs neither: it is the agent answering one of this
// advisor's own findings, written for this advisor alone.
func (a *Advisor) allowed(event string) bool {
	switch event {
	case core.EventTaskStarted, core.EventTaskClarified:
		return a.cfg.Shares("prompt")
	case core.EventContextShared, core.EventConsult:
		return a.cfg.Shares("context")
	}
	return true
}

// Review calls the advisor's review tool, restarting the process once if it died.
func (a *Advisor) Review(ctx context.Context, ev core.Event) ([]core.Finding, error) {
	if !a.allowed(ev.Type) {
		return nil, nil // defense in depth: never send what the user hasn't shared
	}
	if ev.Outcome != nil && !a.cfg.Shares("context") {
		o := *ev.Outcome
		o.Reason = "" // the agent's own words, like what it shares
		ev.Outcome = &o
	}
	a.mu.Lock()
	c := a.client
	if c == nil || c.dead() {
		if a.cfg.Command == "" && a.cfg.URL == "" {
			a.mu.Unlock()
			return nil, errors.New("advisor connection closed")
		}
		if err := a.start(); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		c = a.client
	}
	a.mu.Unlock()

	args := map[string]any{"event": ev}
	if a.cfg.Debug {
		args["debug"] = true // the advisor explains itself; what it says goes only to the audit
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": "review", "arguments": args})
	if err != nil {
		return nil, err
	}
	var res struct {
		IsError           bool `json:"isError"`
		StructuredContent *struct {
			Advice []wireAdvice `json:"advice"`
			Debug  []string     `json:"debug"`
			Result *struct {
				Advice []wireAdvice `json:"advice"`
				Debug  []string     `json:"debug"`
			} `json:"result"` // SDKs that wrap return values as {"result": ...}
		} `json:"structuredContent"`
		Content []struct {
			Type, Text string
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if res.IsError {
		msg := ""
		if len(res.Content) > 0 {
			msg = res.Content[0].Text
		}
		return nil, fmt.Errorf("advisor error: %s", msg)
	}
	var advice []wireAdvice
	var debug []string
	if sc := res.StructuredContent; sc != nil && (sc.Advice != nil || sc.Result != nil) {
		advice, debug = sc.Advice, sc.Debug
		if sc.Result != nil {
			advice, debug = append(advice, sc.Result.Advice...), append(debug, sc.Result.Debug...)
		}
	} else {
		for _, c := range res.Content {
			var v struct {
				Advice []wireAdvice `json:"advice"`
				Debug  []string     `json:"debug"`
			}
			if c.Type == "text" && json.Unmarshal([]byte(c.Text), &v) == nil {
				advice, debug = append(advice, v.Advice...), append(debug, v.Debug...)
			}
		}
	}
	if a.cfg.Debug {
		if len(debug) == 0 {
			debug = []string{"(it gave no reason)"}
		}
		core.RecordDebug(ctx, debug...)
	}
	return a.findings(advice), nil
}

func (a *Advisor) findings(advice []wireAdvice) []core.Finding {
	out := make([]core.Finding, 0, len(advice))
	for _, w := range advice {
		enf := w.Enforcement
		if a.cfg.Enforcement != "" {
			enf = a.cfg.Enforcement // the user's setting wins over the advisor's
		}
		out = append(out, core.Finding{Rule: w.Rule, Text: w.Text, Evidence: w.Evidence, Enforcement: enf, File: w.File})
	}
	return out
}

// Notifications an advisor sends when it has something to say without being asked.
const (
	notifyAdvice = "notifications/twocents/advice" // {"session", "advice": [Advice, with "file" if it quotes a line]}
	notifyStatus = "notifications/twocents/status" // {"session", "working": bool}
	notifyGone   = ""                              // the connection ended
)

// SetPush sets where advice sent without being asked goes (core.Pusher).
func (a *Advisor) SetPush(f func(core.Push)) {
	a.pushMu.Lock()
	a.push = f
	a.pushMu.Unlock()
}

// notified handles a notification from the advisor.
func (a *Advisor) notified(method string, params json.RawMessage) {
	a.pushMu.Lock()
	push := a.push
	a.pushMu.Unlock()
	if push == nil {
		return
	}
	var p struct {
		Session string       `json:"session"`
		Advice  []wireAdvice `json:"advice"`
		Working *bool        `json:"working"`
	}
	switch method {
	case notifyAdvice:
		if json.Unmarshal(params, &p) == nil && p.Session != "" && len(p.Advice) > 0 {
			push(core.Push{Session: p.Session, Advice: a.findings(p.Advice)})
		}
	case notifyStatus:
		if json.Unmarshal(params, &p) == nil && p.Session != "" && p.Session != "*" && p.Working != nil {
			push(core.Push{Session: p.Session, Working: p.Working})
		}
	case notifyGone:
		idle := false
		push(core.Push{Session: "*", Working: &idle})
	}
}

// Close stops the advisor process.
func (a *Advisor) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil {
		return a.client.Close()
	}
	return nil
}

// wireAdvice is all an advisor sends: what to call it, what to say, and the line it is about, if any.
type wireAdvice struct {
	Rule        string `json:"rule"`
	Text        string `json:"text"`
	Evidence    string `json:"evidence"`
	Enforcement string `json:"enforcement"`
	File        string `json:"file"` // only in advice sent without being asked: the file Evidence is in
}

// client is a minimal JSON-RPC 2.0 client over newline-delimited JSON.
type client struct {
	rwc     io.ReadWriteCloser
	cmd     *exec.Cmd
	wmu     sync.Mutex
	mu      sync.Mutex
	pending map[int64]chan rpcResp
	nextID  atomic.Int64
	closed  atomic.Bool
	// onNotify gets the advisor's notifications, then method "" once the connection ends.
	onNotify func(method string, params json.RawMessage)
}

type rpcResp struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func newClient(rwc io.ReadWriteCloser, cmd *exec.Cmd, onNotify func(string, json.RawMessage)) *client {
	c := &client{rwc: rwc, cmd: cmd, pending: map[int64]chan rpcResp{}, onNotify: onNotify}
	go c.readLoop()
	return c
}

func (c *client) readLoop() {
	dec := json.NewDecoder(c.rwc)
	for {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			rpcResp
		}
		if err := dec.Decode(&m); err != nil {
			c.closed.Store(true)
			c.mu.Lock()
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			if c.onNotify != nil {
				c.onNotify(notifyGone, nil)
			}
			return
		}
		if m.Method != "" {
			if len(m.ID) > 0 { // a request from the advisor: only ping is answered
				resp := map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}}
				if m.Method != "ping" {
					resp = map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}}
				}
				c.write(resp)
			} else if c.onNotify != nil && m.Method != notifyGone {
				c.onNotify(m.Method, m.Params)
			}
			continue
		}
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			continue
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- m.rpcResp
		}
	}
}

func (c *client) dead() bool { return c.closed.Load() }

func (c *client) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.rwc.Write(append(b, '\n'))
	return err
}

func (c *client) notify(method string, params any) {
	c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.dead() {
		return nil, errors.New("connection closed")
	}
	id := c.nextID.Add(1)
	ch := make(chan rpcResp, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, errors.New("connection closed")
		}
		if r.Error != nil {
			return nil, fmt.Errorf("rpc %d: %s", r.Error.Code, r.Error.Message)
		}
		return r.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *client) Close() error {
	c.closed.Store(true)
	err := c.rwc.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		c.cmd.Process.Kill()
		c.cmd.Wait()
	}
	return err
}

type pipeRWC struct {
	io.ReadCloser
	io.WriteCloser
}

func (p *pipeRWC) Close() error {
	p.WriteCloser.Close()
	return p.ReadCloser.Close()
}

type prefixWriter struct {
	logger *log.Logger
	prefix string
}

func (w *prefixWriter) Write(b []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		w.logger.Print(w.prefix + line)
	}
	return len(b), nil
}

// EventsFromSchema reads the subscribed event types from the review tool's
// input schema: properties.event.properties.type as an enum, a const, or a
// union of those. $ref into $defs/definitions is followed, which is how
// Python (pydantic) and TypeScript (zod) SDKs emit nested models.
func EventsFromSchema(schema map[string]any) []string {
	defs := map[string]any{}
	for _, k := range []string{"$defs", "definitions"} {
		if d, ok := schema[k].(map[string]any); ok {
			for name, v := range d {
				defs[name] = v
			}
		}
	}
	var resolve func(n any, depth int) map[string]any
	resolve = func(n any, depth int) map[string]any {
		m, _ := n.(map[string]any)
		if m == nil || depth > 10 {
			return m
		}
		if ref, ok := m["$ref"].(string); ok {
			name := ref[strings.LastIndex(ref, "/")+1:]
			return resolve(defs[name], depth+1)
		}
		if all, ok := m["allOf"].([]any); ok && len(all) == 1 {
			return resolve(all[0], depth+1)
		}
		return m
	}
	prop := func(n map[string]any, key string) map[string]any {
		if n == nil {
			return nil
		}
		props, _ := n["properties"].(map[string]any)
		return resolve(props[key], 0)
	}
	typ := prop(prop(resolve(schema, 0), "event"), "type")
	var out []string
	seen := map[string]bool{}
	var collect func(n map[string]any, depth int)
	collect = func(n map[string]any, depth int) {
		if n == nil || depth > 10 {
			return
		}
		if c, ok := n["const"].(string); ok && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
		if enum, ok := n["enum"].([]any); ok {
			for _, e := range enum {
				if s, ok := e.(string); ok && !seen[s] {
					seen[s] = true
					out = append(out, s)
				}
			}
		}
		for _, k := range []string{"anyOf", "oneOf"} {
			if alts, ok := n[k].([]any); ok {
				for _, alt := range alts {
					collect(resolve(alt, depth+1), depth+1)
				}
			}
		}
	}
	collect(typ, 0)
	return out
}

// Holds reports whether the user made this advisor's violations required.
func (a *Advisor) Holds(ev core.Event) bool {
	return ev.Type == core.EventFileChanged && a.cfg.Enforcement == core.Required
}
