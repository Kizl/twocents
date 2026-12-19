package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Kizl/twocents/internal/audit"
	"github.com/Kizl/twocents/internal/diff"
)

// AdvisorFactory builds advisors. Built-in advisors are created per config
// scope chain (cheap and in-process). External advisors are created once per
// (scope dir, name, config) and shared by every chain that includes them, so a
// monorepo with many packages doesn't start a copy per package.
type AdvisorFactory interface {
	Builtin(root string, cfg Config) []Advisor
	External(root, name string, ac AdvisorConfig, scopeDir string) (Advisor, error)
}

// BuiltinOnly adapts a function to AdvisorFactory (tests, simple embedders).
type BuiltinOnly func(root string, cfg Config) []Advisor

func (f BuiltinOnly) Builtin(root string, cfg Config) []Advisor { return f(root, cfg) }
func (f BuiltinOnly) External(string, string, AdvisorConfig, string) (Advisor, error) {
	return nil, fmt.Errorf("external advisors are not enabled")
}

// Engine is the harness-independent core: it turns observed edits into events,
// fans them out to advisors, and decides what the agent hears and when.
type Engine struct {
	factory AdvisorFactory
	logger  *log.Logger
	// Audit records reviews and their results. Nil disables it; set before use.
	Audit *audit.Log

	mu       sync.Mutex
	projects map[string]*project
	// toolUses maps a harness tool-use id to the session that made the call.
	// The PreToolUse hook records it just before the harness calls one of the
	// driving agent's MCP tools, and the MCP server forwards the same id, so a
	// call reaches the right session even when the MCP process was given a
	// different session id (Claude Code does this under --continue).
	toolUses map[string]toolUse
	// state keeps each session's routing table across restarts (KeepState). Nil keeps it in memory only.
	state *StateStore
}

type toolUse struct {
	session string
	at      time.Time
}

// toolUseTTL bounds how long a tool-use binding is kept. The MCP call follows
// its PreToolUse hook within milliseconds; this only stops the map growing.
const toolUseTTL = 10 * time.Minute

type project struct {
	untrusted map[string]bool // scopes with settings the user hasn't approved
	root      string
	scopes    map[string]*scopeSet // by chain key
	shared    map[string]Advisor   // external advisors, shared across scope sets
	snapshots map[string]string    // rel path -> content last reviewed
	sessions  map[string]*session
	// pushers holds the settings for advice an external advisor sends without being asked.
	pushers map[Advisor]pushSettings
	// lastSession is the most recently active session: the fallback route for
	// calls that arrive without a session id.
	lastSession string

	store *StateStore // where its sessions are kept across restarts, or nil

	scanMu sync.Mutex // taken before Engine.mu
	tree   worktree
}

// scopeSet is the advisor set for one chain of config scopes (user → repo
// root → nested .twocents/ dirs on the way to the edited file).
type scopeSet struct {
	chain      []string
	cfg        Config
	stamp      string // chainStamp when built
	builtins   []Advisor
	sharedKeys []string
	advisors   []Advisor
	sem        chan struct{}
}

// pushSettings are the user's settings for an advisor that speaks without being asked.
type pushSettings struct {
	waitAtStop bool // Stop waits while it says it's working on the session
	maxPerTurn int  // advice it may send unasked per user request; 0 = no limit
}

type session struct {
	id       string
	told     map[string]bool     // scopes TrustNotice has mentioned
	findings map[string]*Finding // by ID; also serves as session-scoped dedupe
	inflight int                 // reviews running
	holding  int                 // of those, the ones the agent must wait for before it stops

	busy  bool      // working on a turn
	at    time.Time // when it was last seen working
	turn  int       // bumped whenever the agent is seen working
	wakes int       // background wakes since the user last spoke
	woken bool      // the current turn was started by a wake
	// The last Stop, decided by StopRequired and read by StopRest.
	stopKey     string
	stopBlocked bool
	stopTurn    int

	heard      map[Advisor]bool       // advisors sent events from this session: only they may speak to it unasked
	heardNames map[string]bool        // the same, by name, from before a restart (see knows)
	seen       time.Time              // when a hook or tool last touched it
	added      map[string][]AddedLine // by file: the lines its last reviewed edit added
	working    map[Advisor]bool       // advisors that said they are still working on this session
	unprompted map[string]int         // advice sent unasked since the user's last request, by advisor
	outbox     map[Advisor][]Event    // finding_outcome events not yet sent, in order; a key means one is being sent
}

// active notes that the agent is working, so a background wait can stand down.
func (s *session) active() {
	s.turn++
	s.busy, s.at = true, time.Now()
}

// maxWakes stops a reviewer and an unattended agent from going back and forth
// forever. Anything found after that waits for the user's next message.
const maxWakes = 3

// NewEngine creates an engine. logger may be nil.
func NewEngine(factory AdvisorFactory, logger *log.Logger) *Engine {
	if logger == nil {
		logger = log.New(os.Stderr, "twocents ", log.LstdFlags)
	}
	return &Engine{factory: factory, logger: logger, projects: map[string]*project{}, toolUses: map[string]toolUse{}}
}

func (e *Engine) project(root string) *project {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.projects[root]
	if p == nil {
		p = &project{root: root, scopes: map[string]*scopeSet{}, shared: map[string]Advisor{},
			snapshots: map[string]string{}, sessions: map[string]*session{}, pushers: map[Advisor]pushSettings{}, store: e.state}
		e.projects[root] = p
	}
	return p
}

// TrustNotice tells the user, once per session, about repo settings that are
// being ignored because they haven't approved them. It's "" if there are none.
func (e *Engine) TrustNotice(root, sessionID string) string {
	p := e.project(root)
	e.mu.Lock()
	defer e.mu.Unlock()
	s := p.session(sessionID)
	var cmds []string
	for d := range p.untrusted {
		if _, pending := PendingTrust(d); pending == "" {
			delete(p.untrusted, d)
		} else if !s.told[d] {
			if s.told == nil {
				s.told = map[string]bool{}
			}
			s.told[d] = true
			cmds = append(cmds, fmt.Sprintf("twocents trust %q", filepath.Dir(d)))
		}
	}
	if len(cmds) == 0 {
		return ""
	}
	sort.Strings(cmds)
	return "twocents: this repo's config wants to run programs or send data elsewhere. That part is ignored until you approve it. " +
		"To see what it asks for, run in a terminal: " + strings.Join(cmds, " ; ")
}

// chainStamp changes whenever a config or lockfile in chain is added, edited or removed.
func chainStamp(chain []string) string {
	var b strings.Builder
	b.WriteString(fileStamp(trustFile()) + ";")
	for _, dir := range chain {
		b.WriteString(fileStamp(filepath.Join(dir, "config.json")) + "," + lockStamp(dir) + ";")
	}
	return b.String()
}

func lockStamp(dir string) string { return fileStamp(filepath.Join(dir, "advisors.lock")) }

func fileStamp(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size())
}

// scope returns the advisor set for dir (an absolute directory inside the
// project), rebuilding it when any config or lockfile in its chain changes.
func (e *Engine) scope(p *project, dir string) *scopeSet {
	chain := ScopeChain(p.root, dir)
	key := strings.Join(chain, "\x00")
	stamp := chainStamp(chain)
	e.mu.Lock()
	defer e.mu.Unlock()
	if sc := p.scopes[key]; sc != nil && sc.stamp == stamp {
		return sc
	}
	cfg, err := LoadConfigChain(chain)
	if err != nil {
		e.logger.Printf("%s: bad config, using what loaded: %v", p.root, err)
	}
	sc := &scopeSet{chain: chain, cfg: cfg, stamp: stamp, sem: make(chan struct{}, max(1, cfg.MaxParallel))}
	sc.builtins = e.factory.Builtin(p.root, cfg)
	sc.advisors = append(sc.advisors, sc.builtins...)
	for _, d := range cfg.Untrusted {
		e.logger.Printf("%s: ignoring settings that need approval; run: twocents trust", d)
		if p.untrusted == nil {
			p.untrusted = map[string]bool{}
		}
		p.untrusted[d] = true
	}
	names := make([]string, 0, len(cfg.Advisors))
	for name := range cfg.Advisors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ac := cfg.Advisors[name]
		if ac.Disabled {
			continue
		}
		acJSON, _ := json.Marshal(ac)
		k := cfg.Origins[name] + "\x00" + name + "\x00" + string(acJSON)
		if ac.Package != "" { // the version to run comes from the lockfile
			k += "\x00" + lockStamp(cfg.Origins[name])
		}
		a := p.shared[k]
		if a == nil {
			if a, err = e.factory.External(p.root, name, ac, cfg.Origins[name]); err != nil {
				e.logger.Printf("%v (skipping)", err)
				continue
			}
			p.shared[k] = a
			if pu, ok := a.(Pusher); ok {
				p.pushers[a] = pushSettings{waitAtStop: waitsAtStop(cfg.StopWaitsFor, ac), maxPerTurn: ac.MaxUnpromptedPerTurn}
				pu.SetPush(func(m Push) { e.pushed(p, a, m) })
			}
		}
		sc.sharedKeys = append(sc.sharedKeys, k)
		sc.advisors = append(sc.advisors, a)
	}
	if old := p.scopes[key]; old != nil {
		for _, a := range old.builtins {
			if c, ok := a.(io.Closer); ok {
				go c.Close()
			}
		}
	}
	p.scopes[key] = sc
	// Stop external advisors no scope uses any more (config changed or removed).
	used := map[string]bool{}
	for _, s := range p.scopes {
		for _, k := range s.sharedKeys {
			used[k] = true
		}
	}
	for k, a := range p.shared {
		if !used[k] {
			if c, ok := a.(io.Closer); ok {
				go c.Close()
			}
			delete(p.shared, k)
			delete(p.pushers, a)
		}
	}
	return sc
}

func (p *project) session(id string) *session {
	if id == "" {
		id = p.lastSession
	}
	if id == "" {
		id = "default"
	}
	p.lastSession = id
	s := p.lookup(id)
	if s == nil {
		s = newSession(id)
		p.sessions[id] = s
	}
	s.seen = time.Now()
	return s
}

func newSession(id string) *session {
	return &session{id: id, findings: map[string]*Finding{}, heard: map[Advisor]bool{}, heardNames: map[string]bool{},
		added: map[string][]AddedLine{}, working: map[Advisor]bool{}, unprompted: map[string]int{}, outbox: map[Advisor][]Event{}}
}

// advisorNamed is an advisor of this project with that name, in any of its scopes, or nil. Called with Engine.mu held.
func (p *project) advisorNamed(name string) Advisor {
	for _, sc := range p.scopes {
		for _, a := range sc.advisors {
			if a.Name() == name {
				return a
			}
		}
	}
	return nil
}

// lookup is the session with this id in memory, or else as saved before a restart or while it sat idle, or nil.
// Unlike session, it creates nothing and doesn't make it the most recent. Called with Engine.mu held.
func (p *project) lookup(id string) *session {
	if s := p.sessions[id]; s != nil {
		return s
	}
	if p.store == nil {
		return nil
	}
	saved := p.store.load(p.root, id)
	if saved == nil {
		return nil
	}
	s := newSession(id)
	s.restore(saved)
	s.seen = saved.Seen
	p.sessions[id] = s
	return s
}

// dirIn returns dir if it's inside root, else root.
func dirIn(root, dir string) string {
	if dir == "" {
		return root
	}
	if rel, err := filepath.Rel(root, dir); err != nil || strings.HasPrefix(rel, "..") {
		return root
	}
	return dir
}

// FileChanged records an edit to path (absolute or root-relative) and dispatches
// a file_changed event to the advisors configured for that file's location.
func (e *Engine) FileChanged(root, sessionID, path string) {
	e.fileChanged(root, sessionID, path, "HEAD", "")
}

// fileChanged compares the file with the last content reviewed or, the first
// time, with revision rev. via is how the edit was made, if not with an edit tool.
func (e *Engine) fileChanged(root, sessionID, path, rev, via string) {
	p := e.project(root)
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, abs)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return // outside the project
	}
	rel = filepath.ToSlash(rel)
	if internalPath(rel) {
		return
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return
	}
	newText := string(b)
	sc := e.scope(p, filepath.Dir(abs))

	e.mu.Lock()
	old, ok := p.snapshots[rel]
	e.mu.Unlock()
	if !ok {
		old = gitShow(root, rev, rel)
	}
	r := diff.Lines(old, newText)
	d := r.Unified(rel, 3)
	if d == "" {
		return
	}
	if len(d) > sc.cfg.MaxDiffChars {
		d = d[:sc.cfg.MaxDiffChars] + "\n... [diff truncated]\n"
	}
	ev := Event{ID: audit.NewID(), Type: EventFileChanged, Project: root, Session: sessionID, File: rel, Diff: d, Via: via}
	for _, a := range r.Added {
		ev.Added = append(ev.Added, AddedLine{Line: a.Line, Text: a.Text})
	}

	e.mu.Lock()
	p.snapshots[rel] = newText
	e.mu.Unlock()
	n := e.dispatch(p, sc, sessionID, ev)
	e.logger.Printf("%s: %s changed (+%d lines), %d advisor(s)", filepath.Base(root), rel, len(ev.Added), n)
}

// TaskStarted sends the user's request to advisors allowed to see it, waits
// briefly for early advice, and returns anything worth telling the agent before
// it writes code. Advice that arrives later is delivered on the next tool call.
// cwd is where the session runs; in a monorepo it selects that package's advisors.
func (e *Engine) TaskStarted(root, cwd, sessionID, prompt string) string {
	p := e.project(root)
	sc := e.scope(p, dirIn(root, cwd))
	e.mu.Lock()
	s := p.session(sessionID)
	s.active()
	s.wakes, s.woken = 0, false
	clear(s.unprompted)
	e.mu.Unlock()
	ev := Event{Type: EventTaskStarted, Project: root, Session: sessionID, Prompt: prompt}
	done := make(chan struct{})
	n := e.dispatchNotify(p, sc, sessionID, ev, done)
	e.logger.Printf("%s: task started, %d advisor(s)", filepath.Base(root), n)
	if n > 0 {
		select {
		case <-done:
		case <-time.After(time.Duration(sc.cfg.TaskStartWaitMs) * time.Millisecond):
		}
	}
	out := e.deliver(root, sessionID, "prompt")
	if n := planReaders(sc.advisors); n > 0 {
		ask := fmt.Sprintf("[twocents] %d advisor(s) read what you share with share_context. If this task means writing code, share your plan "+
			"before you start: a few sentences on what you'll build and which files will do what. They can point out problems before the code exists.", n)
		out = strings.TrimSpace(out + "\n\n" + ask)
	}
	return out
}

// planReaders counts the advisors that get what the driving agent shares.
func planReaders(advisors []Advisor) int {
	n := 0
	for _, a := range advisors {
		if subscribed(a, EventContextShared) {
			n++
		}
	}
	return n
}

// clarifyWait is how long the agent waits for advice after the user answers a
// question. What it does next is usually to write the first files, in one long
// step that advice can't interrupt. It must stay under the hook's own timeout.
const clarifyWait = 7 * time.Second

// TaskClarified sends advisors what the user answered when the agent asked about
// the task. They need the same permission as for the request itself. It returns
// once one of them has advice or all are done, or after clarifyWait.
func (e *Engine) TaskClarified(root, cwd, sessionID, answers string) {
	p := e.project(root)
	sc := e.scope(p, dirIn(root, cwd))
	done := make(chan struct{})
	n := e.dispatchNotify(p, sc, sessionID, Event{Type: EventTaskClarified, Project: root, Session: sessionID, Prompt: answers}, done)
	e.logger.Printf("%s: the user answered a question, %d advisor(s)", filepath.Base(root), n)
	for end := time.Now().Add(clarifyWait); n > 0 && time.Now().Before(end); {
		select {
		case <-done:
			return
		case <-time.After(50 * time.Millisecond):
		}
		e.mu.Lock()
		ready := false
		for _, f := range p.session(sessionID).findings {
			ready = ready || f.State == StatePending
		}
		e.mu.Unlock()
		if ready {
			return
		}
	}
}

// SessionChanged tells advisors the driving agent's session started, resumed, was compacted or ended. A new or
// resumed session is announced to every advisor in scope that subscribes, so it can load what it keeps. Compaction
// and the end only reach advisors that were already sent events from it: the others know nothing of it. The end of
// a session twocents never saw starts nothing. It returns at once; advice sent back waits like any other.
func (e *Engine) SessionChanged(root, cwd, sessionID, change, reason string) int {
	if sessionID == "" || change == "" {
		return 0
	}
	ev := Event{Type: EventSessionChanged, Project: root, Session: sessionID, Lifecycle: &Lifecycle{Change: change, Reason: reason}}
	var only func(*session, Advisor) bool
	if change == LifecycleCompacted || change == LifecycleEnded {
		e.mu.Lock()
		p := e.projects[root]
		var known bool
		if p != nil {
			s := p.lookup(sessionID)
			known = s != nil && (len(s.heard) > 0 || len(s.heardNames) > 0)
		} else if e.state != nil {
			saved := e.state.load(root, sessionID) // a project not seen since a restart
			known = saved != nil && len(saved.Heard) > 0
		}
		e.mu.Unlock()
		if !known {
			return 0
		}
		only = func(s *session, a Advisor) bool { return s.knows(a) }
	}
	p := e.project(root)
	e.mu.Lock()
	last := p.lastSession
	e.mu.Unlock()
	n := e.dispatchWhere(p, e.scope(p, dirIn(root, cwd)), sessionID, ev, nil, only)
	if change == LifecycleEnded {
		e.mu.Lock()
		if p.lastSession == sessionID && last != "" {
			p.lastSession = last // a session that ended is not the one an unrouted tool call belongs to
		}
		e.mu.Unlock()
	}
	id := sessionID
	if len(id) > 8 {
		id = id[:8]
	}
	e.logger.Printf("%s: session %s %s, %d advisor(s)", filepath.Base(root), id, change, n)
	return n
}

// ContextShared forwards what the driving agent chose to tell advisors. Any
// advice it prompts is delivered through the usual channels. It returns the
// number of advisors that received it. An empty sessionID means the project's
// most recently active session.
func (e *Engine) ContextShared(root, cwd, sessionID, text string) int {
	p := e.project(root)
	sc := e.scope(p, dirIn(root, cwd))
	sid := e.resolveSession(p, sessionID)
	return e.dispatch(p, sc, sid, Event{Type: EventContextShared, Project: root, Session: sid, Context: text})
}

// Consult asks advisors a question on behalf of the driving agent and returns
// their answers (plus anything else pending) as text for the tool result.
func (e *Engine) Consult(root, cwd, sessionID, question string) string {
	p := e.project(root)
	sc := e.scope(p, dirIn(root, cwd))
	sid := e.resolveSession(p, sessionID)
	done := make(chan struct{})
	n := e.dispatchNotify(p, sc, sid, Event{Type: EventConsult, Project: root, Session: sid, Question: question}, done)
	if n == 0 {
		return "[twocents] No advisors here answer questions (none subscribe to consult, or none have been allowed to see shared context)."
	}
	late := false
	select {
	case <-done:
	case <-time.After(time.Duration(sc.cfg.ConsultWaitMs) * time.Millisecond):
		late = true
	}
	out := strings.TrimSuffix(e.deliver(root, sid, "consult"), toolHint) // the agent is already using the tools
	if late {
		return strings.TrimSpace(out + "\n\n[twocents] An advisor is still working on your question. Its answer will reach you with a later tool call, " +
			"or when you finish your turn. Carry on with work that doesn't depend on it.")
	}
	if out == "" {
		return fmt.Sprintf("[twocents] %d advisor(s) considered your question and had nothing concrete to add.", n)
	}
	return out
}

// WaitForAdvice is the agent choosing to wait for advisors before it goes on, usually because one asked it to: it
// returns once no advisor is working on the session and no review is in flight, or after wait_for_advice_seconds,
// with whatever advice came in.
func (e *Engine) WaitForAdvice(root, sessionID string) string {
	p := e.project(root)
	sc := e.scope(p, root)
	sid := e.resolveSession(p, sessionID)
	limit := time.Duration(sc.cfg.WaitForAdviceSeconds) * time.Second
	start, busy := time.Now(), 0
	for {
		e.mu.Lock()
		s := p.session(sid)
		busy = s.inflight + p.working(s, true)
		e.mu.Unlock()
		if busy == 0 || time.Since(start) >= limit {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	out := strings.TrimSuffix(e.deliver(root, sid, "wait"), toolHint)
	if busy > 0 {
		return strings.TrimSpace(out + fmt.Sprintf("\n\n[twocents] Advisors are still working after %s. Carry on: what they find will reach you "+
			"with a later tool call.", time.Since(start).Round(time.Second)))
	}
	if out == "" {
		return "[twocents] No advisor is working on this session, and none has anything new for you. Go ahead."
	}
	return out
}

// Decline records that the driving agent turned a finding down, and why. A declined finding is not raised again,
// at Stop or otherwise, and its reason goes to the audit log, where people judge both the agent and the advisor.
func (e *Engine) Decline(root, sessionID, id, reason string) string {
	p := e.project(root)
	e.scope(p, root) // after a restart this may be the first call: its advisors must be there to be told
	sid := e.resolveSession(p, sessionID)
	e.mu.Lock()
	defer e.mu.Unlock()
	s, f, miss := e.findFinding(p, sid, id)
	if f == nil {
		return miss
	}
	switch f.State {
	case StateDeclined:
		return fmt.Sprintf("[twocents] [%s/%s] was already declined.", f.Advisor, f.Rule)
	case StateResolved, StateStale:
		return fmt.Sprintf("[twocents] [%s/%s] is already gone from the code; nothing to decline.", f.Advisor, f.Rule)
	}
	f.State, f.Reason = StateDeclined, reason
	e.auditOutcomeText(p, s, f, audit.Declined, "", "", reason)
	e.logger.Printf("%s/%s declined: %s", f.Advisor, f.Rule, reason)
	return fmt.Sprintf("[twocents] Declined [%s/%s]. Your reason is recorded, and it won't be raised again.", f.Advisor, f.Rule)
}

// Reply sends the driving agent's message about one finding to the advisor that raised it, and no other: a reply
// event under the finding's session, so an advisor shared by several sessions keeps them apart. It waits as long as
// consult does and returns the advisor's answer; a later answer arrives with a later tool call.
func (e *Engine) Reply(root, cwd, sessionID, id, message string) string {
	p := e.project(root)
	sc := e.scope(p, dirIn(root, cwd))
	sid := e.resolveSession(p, sessionID)
	e.mu.Lock()
	s, f, miss := e.findFinding(p, sid, id)
	if f == nil {
		e.mu.Unlock()
		return miss
	}
	a := replyTarget(sc, f)
	if a == nil {
		e.mu.Unlock()
		return fmt.Sprintf("[twocents] %s doesn't take replies, so your reply wasn't sent. Use decline if you won't follow [%s/%s].",
			f.Advisor, f.Advisor, f.Rule)
	}
	ev := Event{ID: audit.NewID(), Type: EventReply, Project: p.root, Session: s.id, File: f.File, Added: s.added[f.File],
		Reply: &Reply{Finding: f.ID, Rule: f.Rule, Text: f.Text, Evidence: f.Evidence, Message: message}}
	s.inflight++
	if holds(a, ev) {
		s.holding++
	}
	s.heard[a] = true
	e.auditEvent(p, ev, []Advisor{a})
	e.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); e.run(p, sc, s, a, ev) }()
	late := false
	select {
	case <-done:
	case <-time.After(time.Duration(sc.cfg.ConsultWaitMs) * time.Millisecond):
		late = true
	}
	out := strings.TrimSuffix(e.deliver(root, s.id, "reply"), toolHint)
	if late {
		return strings.TrimSpace(out + fmt.Sprintf("\n\n[twocents] %s is still working on your reply. Its answer will reach you "+
			"with a later tool call, or call wait_for_advice.", a.Name()))
	}
	if out == "" {
		return fmt.Sprintf("[twocents] %s read your reply and had nothing to add.", a.Name())
	}
	return out
}

// findFinding returns finding id and the session it belongs to, for a call from agent session sid. Called with
// e.mu held. The same advice in two sessions gets the same id, so only sid's own findings count, unless sid holds
// none at all: that is a session resumed under an id its hooks never sent. Then the one other session holding the
// id is used, and only if exactly one does, so one agent never acts on another's findings.
func (e *Engine) findFinding(p *project, sid, id string) (*session, *Finding, string) {
	id = strings.Trim(strings.TrimSpace(id), "`[]")
	missing := fmt.Sprintf("[twocents] No finding %q in this session. Each finding's id is on its `id:` line.", id)
	if id == "" {
		return nil, nil, missing
	}
	own := p.session(sid)
	if f := own.findings[id]; f != nil {
		return own, f, ""
	}
	if len(own.findings) > 0 {
		return nil, nil, missing
	}
	var hs *session
	for _, s := range p.sessions {
		if s != own && s.findings[id] != nil {
			if hs != nil {
				return nil, nil, missing
			}
			hs = s
		}
	}
	if hs == nil {
		return nil, nil, missing
	}
	return hs, hs.findings[id], ""
}

// replyTarget is the advisor a reply to f goes to: the instance that raised it if this scope still runs it, else
// this scope's advisor of the same name (after a restart or config change). Nil if it doesn't take replies.
func replyTarget(sc *scopeSet, f *Finding) Advisor {
	var named Advisor
	for _, a := range sc.advisors {
		if a == f.by {
			named = a
			break
		}
		if named == nil && a.Name() == f.Advisor {
			named = a
		}
	}
	if named == nil || !subscribed(named, EventReply) {
		return nil
	}
	return named
}

// ToolUseStarted records that toolUseID belongs to sessionID. Called from the
// PreToolUse hook, before the harness invokes the tool.
func (e *Engine) ToolUseStarted(toolUseID, sessionID string) {
	if toolUseID == "" || sessionID == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	for id, tu := range e.toolUses {
		if now.Sub(tu.at) > toolUseTTL {
			delete(e.toolUses, id)
		}
	}
	e.toolUses[toolUseID] = toolUse{session: sessionID, at: now}
}

// AgentSession picks the session for a call from the driving agent's MCP tools:
// the session its PreToolUse hook recorded for toolUseID, else the session id
// the MCP server was started with, else "" (the project's most recent session).
func (e *Engine) AgentSession(toolUseID, sessionID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if tu, ok := e.toolUses[toolUseID]; ok && toolUseID != "" {
		return tu.session
	}
	return sessionID
}

func (e *Engine) resolveSession(p *project, id string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	p.session(id) // an explicit id wins; empty falls back to the most recent session
	return p.lastSession
}

// dispatch sends ev to every subscribed advisor in the scope, in the background.
func (e *Engine) dispatch(p *project, sc *scopeSet, sessionID string, ev Event) int {
	return e.dispatchNotify(p, sc, sessionID, ev, nil)
}

func (e *Engine) dispatchNotify(p *project, sc *scopeSet, sessionID string, ev Event, done chan struct{}) int {
	return e.dispatchWhere(p, sc, sessionID, ev, done, nil)
}

// dispatchWhere is dispatchNotify for only the advisors that only allows, if it's set. only runs with e.mu held.
func (e *Engine) dispatchWhere(p *project, sc *scopeSet, sessionID string, ev Event, done chan struct{}, only func(*session, Advisor) bool) int {
	e.mu.Lock()
	s := p.session(sessionID)
	var targets []Advisor
	for _, a := range sc.advisors {
		if subscribed(a, ev.Type) && (only == nil || only(s, a)) {
			targets = append(targets, a)
		}
	}
	s.inflight += len(targets)
	for _, a := range targets {
		s.heard[a] = true
		if holds(a, ev) {
			s.holding++
		}
	}
	if ev.Type == EventFileChanged {
		s.added[ev.File] = ev.Added
	}
	if ev.ID == "" {
		ev.ID = audit.NewID()
	}
	e.auditEvent(p, ev, targets)
	if ev.Type == EventFileChanged {
		e.auditEdit(p, s, ev)
	}
	e.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range targets {
		wg.Add(1)
		go func(a Advisor) {
			defer wg.Done()
			e.run(p, sc, s, a, ev)
		}(a)
	}
	if done != nil {
		go func() { wg.Wait(); close(done) }()
	}
	return len(targets)
}

func subscribed(a Advisor, ev string) bool {
	for _, t := range a.Events() {
		if t == ev {
			return true
		}
	}
	return false
}

func holds(a Advisor, ev Event) bool {
	h, ok := a.(Holder)
	return ok && h.Holds(ev)
}

func (e *Engine) run(p *project, sc *scopeSet, s *session, a Advisor, ev Event) {
	held := holds(a, ev)
	defer func() {
		if r := recover(); r != nil {
			e.logger.Printf("advisor %s panicked: %v", a.Name(), r)
		}
		e.mu.Lock()
		s.inflight--
		if held {
			s.holding--
		}
		e.mu.Unlock()
	}()
	sc.sem <- struct{}{}
	defer func() { <-sc.sem }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(sc.cfg.Model.TimeoutSeconds+30)*time.Second)
	defer cancel()
	ctx, modelCalls := WithCalls(ctx)
	ctx, debugLines := WithDebug(ctx)
	accept := func(found []Finding) { e.accept(p, sc, s, a, ev, found) }
	ctx = context.WithValue(ctx, reportKey{}, accept)
	start := time.Now()
	found, err := a.Review(ctx, ev)
	rec := audit.Record{Type: audit.TReview, Project: p.root, Session: ev.Session, Event: ev.ID, File: ev.File,
		Advisor: a.Name(), Millis: time.Since(start).Milliseconds(), Calls: modelCalls(), Debug: debugLines()}
	if err != nil {
		rec.Error = err.Error()
	}
	e.Audit.Write(rec)
	if err != nil {
		e.logger.Printf("advisor %s on %s: %v", a.Name(), ev.File, err)
		return
	}
	accept(found)
}

// accept filters findings from a review and queues the ones worth telling the agent.
func (e *Engine) accept(p *project, sc *scopeSet, s *session, a Advisor, ev Event, found []Finding) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range found {
		f.Advisor, f.File, f.Unprompted, f.by = a.Name(), ev.File, ev.Type == EventPushed || ev.Type == EventOutcome, a
		f.Evidence, f.Text = strings.TrimSpace(f.Evidence), strings.TrimSpace(f.Text)
		drop := func(reason string) {
			e.auditFinding(p, ev, &f, reason)
		}
		if f.Text == "" {
			drop("no text")
			e.logger.Printf("filtered %s/%s: it says nothing", a.Name(), f.Rule)
			continue
		}
		// What is worth saying is the advisor's call, and users keep the advisors that call it well. These checks
		// are only the ones that need what twocents alone knows, or that keep a required finding from holding the
		// agent for nothing.
		switch {
		case f.Evidence != "" && ev.File != "":
			f.Kind = KindIssue
			if line, ok := QuotedLine(ev.Added, f.Evidence); ok && (ev.Type == EventFileChanged || ev.Type == EventPushed || ev.Type == EventOutcome || ev.Type == EventReply) {
				f.Evidence, f.Line = strings.TrimSpace(line.Text), line.Line
			} else if f.Line = lineOf(p.root, f.File, f.Evidence); f.Enforcement == Required {
				// A required finding keeps the agent from stopping, so it must point at code this edit wrote.
				f.Enforcement = Advisory
				e.logger.Printf("%s/%s: required, but it doesn't quote a line this edit added; passed on as advice", a.Name(), f.Rule)
			}
			if f.Enforcement != Required {
				f.Enforcement = Advisory
			}
		default:
			if f.Enforcement == Required {
				e.logger.Printf("%s/%s: required, but it doesn't quote a line; passed on as a note", a.Name(), f.Rule)
			}
			f.Kind, f.Evidence, f.Enforcement, f.Line = KindNote, "", Advisory, 0
			if ev.Type == EventConsult || ev.Type == EventReply {
				f.Kind = KindAnswer
			}
		}
		f.ID = findingID(f)
		if prev, seen := s.findings[f.ID]; seen && prev.State != StateResolved && prev.State != StateStale {
			drop("already raised in this session")
			continue // a fixed-then-reintroduced issue is reported again
		}
		f.State, f.Created, f.AuditID = StatePending, time.Now(), audit.NewID()
		e.auditFinding(p, ev, &f, audit.Kept)
		ff := f
		s.findings[f.ID] = &ff
		e.logger.Printf("ADVICE %s %s/%s %s:%d", f.Kind, f.Advisor, f.Rule, f.File, f.Line)
	}
}

// pushed takes what an advisor sent without being asked. It may speak only to a session it has been sent events
// from. Its advice then goes through the same checks as a review's, and waits for the agent's next tool call or
// turn: an agent that has stopped is never woken for it.
func (e *Engine) pushed(p *project, a Advisor, m Push) {
	e.mu.Lock()
	if m.Working != nil {
		for _, s := range p.sessions {
			if m.Session != "*" && (s.id != m.Session || !s.knows(a)) {
				continue
			}
			if *m.Working {
				s.working[a] = true
			} else {
				delete(s.working, a)
			}
		}
		e.mu.Unlock()
		return
	}
	s := p.lookup(m.Session)
	if s == nil || !s.knows(a) {
		e.mu.Unlock()
		e.logger.Printf("advisor %s spoke to session %q without having been sent anything from it; ignored", a.Name(), m.Session)
		return
	}
	set := p.pushers[a]
	type group struct {
		ev    Event
		found []Finding
	}
	groups := map[string]*group{}
	var files []string
	over := 0
	for _, f := range m.Advice {
		if set.maxPerTurn > 0 && s.unprompted[a.Name()] >= set.maxPerTurn {
			over++
			continue
		}
		s.unprompted[a.Name()]++
		file := cleanRel(p.root, f.File)
		g := groups[file]
		if g == nil {
			g = &group{ev: Event{ID: audit.NewID(), Type: EventPushed, Project: p.root, Session: s.id, File: file, Added: s.added[file]}}
			groups[file] = g
			files = append(files, file)
			e.auditEvent(p, g.ev, []Advisor{a})
		}
		g.found = append(g.found, f)
	}
	e.mu.Unlock()
	if over > 0 {
		e.logger.Printf("advisor %s: %d piece(s) of advice over max_unprompted_per_turn; not passed on", a.Name(), over)
	}
	for _, file := range files {
		e.accept(p, nil, s, a, groups[file].ev, groups[file].found)
	}
}

// waitsAtStop says whether Stop waits for an advisor that reports it is still working.
func waitsAtStop(mode string, ac AdvisorConfig) bool {
	if ac.WaitAtStop != nil {
		return *ac.WaitAtStop
	}
	switch mode {
	case "all":
		return true
	case "none":
		return false
	}
	return ac.Enforcement == Required
}

// working counts the advisors still working on s that Stop should wait for (all of them if all is set).
func (p *project) working(s *session, all bool) int {
	n := 0
	for a := range s.working {
		if set, ok := p.pushers[a]; ok && (all || set.waitAtStop) {
			n++
		}
	}
	return n
}

// cleanRel turns a path an advisor sent into a repo-relative one, or "" if it isn't a file in the project.
func cleanRel(root, file string) string {
	if file == "" {
		return ""
	}
	abs := file
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, abs)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if internalPath(rel) {
		return ""
	}
	return rel
}

// lineOf is the number of the first line in file that is evidence, or 0.
func lineOf(root, file, evidence string) int {
	if file == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(root, file))
	if err != nil {
		return 0
	}
	for i, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == strings.TrimSpace(evidence) {
			return i + 1
		}
	}
	return 0
}

// QuotedLine finds the added line a reviewer meant. Reviewers sometimes leave
// off a leading brace or quote the next line too, so after an exact match it
// accepts a quote whose first line is part of exactly one added line. A quote
// that is short, ambiguous or not in the edit matches nothing.
func QuotedLine(added []AddedLine, quote string) (AddedLine, bool) {
	first, _, _ := strings.Cut(strings.TrimSpace(quote), "\n")
	first = strings.TrimSpace(first)
	if first == "" {
		return AddedLine{}, false
	}
	var partial []AddedLine
	for _, l := range added {
		if strings.TrimSpace(l.Text) == first {
			return l, true
		}
		if strings.Contains(l.Text, first) {
			partial = append(partial, l)
		}
	}
	if len(first) >= minPartialQuote && len(partial) == 1 {
		return partial[0], true
	}
	return AddedLine{}, false
}

const minPartialQuote = 6

func findingID(f Finding) string {
	key := f.Advisor + "|" + f.Rule + "|" + f.File + "|" + f.Evidence
	if f.Kind != KindIssue {
		key = f.Kind + "|" + f.Advisor + "|" + f.Rule + "|" + f.Text
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:8])
}

func gitShow(root, rev, rel string) string {
	out, err := exec.Command("git", "-C", root, "show", rev+":"+rel).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// status re-checks a finding against the file as it is now.
func status(root string, f *Finding) string {
	if f.Kind != KindIssue || f.Evidence == "" {
		return "open" // nothing to look for: it stays until delivered once
	}
	b, err := os.ReadFile(filepath.Join(root, f.File))
	if err != nil {
		return StateResolved
	}
	for _, line := range strings.Split(string(b), "\n") {
		// Compare whole lines: `deps.fs.rm(p)` contains `fs.rm(p)` but fixes it.
		if strings.TrimSpace(line) == f.Evidence {
			return "open"
		}
	}
	return StateResolved
}

// Deliver returns steering text for the agent after a tool call, or "" to stay
// silent. Only pending findings still present in the code are delivered, most
// important first, capped by the attention budget.
func (e *Engine) Deliver(root, sessionID string) string { return e.deliver(root, sessionID, "tool") }

func (e *Engine) deliver(root, sessionID, via string) string {
	p := e.project(root)
	budget := e.scope(p, root).cfg.MaxPerDelivery
	e.mu.Lock()
	defer e.mu.Unlock()
	s := p.session(sessionID)
	s.active()
	items := e.collectPending(p, s)
	if len(items) > budget {
		items = items[:budget]
	}
	for _, f := range items {
		f.State = StateDelivered
	}
	if len(items) == 0 {
		return ""
	}
	e.logger.Printf("delivering %d finding(s)", len(items))
	text := Format(items, nil)
	e.auditDelivery(p, s, via, text, items)
	return text
}

func (e *Engine) collectPending(p *project, s *session) []*Finding {
	var items []*Finding
	for _, f := range s.findings {
		if f.State != StatePending {
			continue
		}
		switch status(p.root, f) {
		case StateResolved:
			f.State = StateStale
			e.auditOutcome(p, s, f, audit.Stale, "", "")
		default:
			items = append(items, f)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if ri, rj := rank(items[i]), rank(items[j]); ri != rj {
			return ri < rj
		}
		return items[i].Created.Before(items[j].Created)
	})
	return items
}

// rank orders advice for the attention budget: required issues, other issues, then notes.
func rank(f *Finding) int {
	switch {
	case f.Kind == KindIssue && f.Enforcement == Required:
		return 0
	case f.Kind == KindIssue:
		return 1
	}
	return 2
}

// Stop runs when the agent tries to finish its turn. It waits for in-flight
// reviews, then returns steering text if anything is still open, or "" to let
// the agent stop. stopActive is true when the agent is already continuing
// because of a previous Stop block; then only new findings can block again.
func (e *Engine) Stop(root, sessionID string, stopActive bool) string {
	return e.stop(root, sessionID, stopActive, "", func(p *project, s *session) int { return s.inflight + p.working(s, true) })
}

// StopRequired is Stop for a harness that also runs StopRest in the background:
// it waits only for reviews that may find a required violation. Findings that
// are already in are still delivered, since the agent hasn't left yet. key
// identifies this stop to StopRest.
func (e *Engine) StopRequired(root, sessionID string, stopActive bool, key string) string {
	return e.stop(root, sessionID, stopActive, key, func(p *project, s *session) int { return s.holding + p.working(s, false) })
}

// StopRest waits, in the background, for the reviews StopRequired didn't wait
// for. It returns text to wake the agent with, or "" if there is nothing to say
// or the agent is already working again and will hear it with its next tool call.
func (e *Engine) StopRest(root, sessionID, key string) string {
	p := e.project(root)
	deadline := time.Now().Add(time.Duration(e.scope(p, root).cfg.StopWaitSeconds) * time.Second)
	e.mu.Lock()
	defer e.mu.Unlock()
	s := p.session(sessionID)
	for {
		if decided := s.stopKey == key; decided && (s.stopBlocked || s.turn != s.stopTurn) {
			return ""
		} else if decided && s.inflight == 0 {
			break
		}
		if time.Now().After(deadline) {
			e.logger.Printf("background wait: %d review(s) still running; not waiting longer", s.inflight)
			if s.stopKey != key {
				return ""
			}
			break
		}
		e.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		e.mu.Lock()
	}
	if s.wakes >= maxWakes {
		e.logger.Printf("not waking the agent again: %d wakes since the user's last message", s.wakes)
		return ""
	}
	items := e.collectPending(p, s)
	asked := 0
	for _, f := range items {
		if !f.Unprompted {
			asked++
		}
	}
	if asked == 0 { // advice sent unasked never wakes the agent: it waits for the next turn
		return ""
	}
	for _, f := range items {
		f.State = StateDelivered
	}
	s.active()
	s.wakes++
	s.woken = true
	e.logger.Printf("waking the agent with %d finding(s)", len(items))
	text := Format(items, nil)
	e.auditDelivery(p, s, "wake", text, items)
	return text
}

func (e *Engine) stop(root, sessionID string, stopActive bool, key string, running func(*project, *session) int) string {
	p := e.project(root)
	deadline := time.Now().Add(time.Duration(e.scope(p, root).cfg.StopWaitSeconds) * time.Second)
	for {
		e.mu.Lock()
		n := running(p, p.session(sessionID))
		e.mu.Unlock()
		if n == 0 || time.Now().After(deadline) {
			if n > 0 {
				e.logger.Printf("stop: %d review(s) still running; not waiting longer", n)
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	s := p.session(sessionID)
	stopActive = stopActive || s.woken // a woken turn already had its one reminder
	pending := e.collectPending(p, s)
	var unresolved []*Finding
	for _, f := range s.findings {
		if f.State != StateDelivered || f.Kind != KindIssue {
			continue
		}
		switch status(p.root, f) {
		case StateResolved:
			f.State = StateResolved
			e.auditOutcome(p, s, f, audit.Fixed, "", p.unseenDiff(f.File))
		default:
			if f.Enforcement == Required && !stopActive {
				unresolved = append(unresolved, f)
			} else if f.outcome != audit.Nearby {
				e.auditOutcome(p, s, f, audit.Ignored, "", "")
			}
		}
	}
	for _, f := range pending {
		f.State = StateDelivered
	}
	s.stopKey, s.stopTurn, s.stopBlocked = key, s.turn, len(pending)+len(unresolved) > 0
	if !s.stopBlocked {
		s.busy = false
		return ""
	}
	e.logger.Printf("stop blocked: %d new, %d unresolved required", len(pending), len(unresolved))
	text := Format(pending, unresolved)
	e.auditDelivery(p, s, "stop", text, append(pending, unresolved...))
	return text
}

const toolHint = "\n(If you have twocents's MCP tools: `share_context` tells advisors your intent; `consult` asks them a question; " +
	"`wait_for_advice` waits for advisors still working; `reply` answers one advisor about one of its findings or notes, by id; " +
	"`decline` turns down a finding.)\n"

// Format renders advice as self-describing steering text, so the agent needs no
// prior instructions (no AGENTS.md edits) to understand or answer it.
func Format(fresh, unresolved []*Finding) string {
	var issues, notes []*Finding
	for _, f := range fresh {
		if f.Kind == KindIssue {
			issues = append(issues, f)
		} else {
			notes = append(notes, f)
		}
	}
	var sb strings.Builder
	if len(issues)+len(unresolved) > 0 {
		fmt.Fprintf(&sb, "[twocents] Advisor agents reviewed your recent edits against this project's rules and found %d issue(s). "+
			"Fix each one. If you have a concrete reason not to (for example, the user explicitly asked for it), leave the code "+
			"and call twocents's `decline` tool with the finding's id and your reason. Don't write that reason into the code.\n", len(issues)+len(unresolved))
		for _, f := range issues {
			note := ""
			if f.Enforcement == Required {
				note = " (required)"
			}
			writeIssue(&sb, f, note)
		}
		for _, f := range unresolved {
			writeIssue(&sb, f, " (required, still unresolved: fix it or decline it)")
		}
	}
	if len(notes) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		allAnswers := true
		for _, f := range notes {
			allAnswers = allAnswers && f.Kind == KindAnswer
		}
		if allAnswers {
			fmt.Fprintf(&sb, "[twocents] %d advisor answer(s). They are input, not orders: you decide what to do with them.\n", len(notes))
		} else {
			fmt.Fprintf(&sb, "[twocents] Advisor agents with context on this codebase have %d note(s) for your current work. "+
				"Take them into account; they are not errors, and you decide what to do with them.\n", len(notes))
		}
		for _, f := range notes {
			fmt.Fprintf(&sb, "\n- [%s/%s] %s\n    id: %s\n", f.Advisor, f.Rule, indentRest(f.Text), f.ID)
		}
	}
	if sb.Len() > 0 {
		sb.WriteString(toolHint)
	}
	return sb.String()
}

func writeIssue(sb *strings.Builder, f *Finding, note string) {
	loc := f.File
	if f.Line > 0 {
		loc = fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	// The advisor's first line, then the line it is about, then whatever else it said.
	first, rest, _ := strings.Cut(strings.TrimSpace(f.Text), "\n")
	fmt.Fprintf(sb, "\n- [%s/%s]%s %s: %s\n    offending: %s\n", f.Advisor, f.Rule, note, loc, first, f.Evidence)
	if rest = strings.TrimSpace(rest); rest != "" {
		fmt.Fprintf(sb, "    %s\n", indentRest(rest))
	}
	fmt.Fprintf(sb, "    id: %s\n", f.ID)
}

// indentRest keeps an advisor's later lines under its bullet.
func indentRest(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n    ") }

// Snapshot returns all findings for a project, for status/debugging.
func (e *Engine) Snapshot() map[string]map[string][]Finding {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]map[string][]Finding{}
	for root, p := range e.projects {
		out[root] = map[string][]Finding{}
		for id, s := range p.sessions {
			for _, f := range s.findings {
				out[root][id] = append(out[root][id], *f)
			}
		}
	}
	return out
}

// Inflight reports outstanding advisor calls across all projects.
func (e *Engine) Inflight() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, p := range e.projects {
		for _, s := range p.sessions {
			n += s.inflight
		}
	}
	return n
}
