package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Kizl/skill-issue/internal/audit"
	"github.com/Kizl/skill-issue/internal/diff"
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
	// lastSession is the most recently active session: the fallback route for
	// calls that arrive without a session id.
	lastSession string

	scanMu sync.Mutex // taken before Engine.mu
	tree   worktree
}

// scopeSet is the advisor set for one chain of config scopes (user → repo
// root → nested .skill-issue/ dirs on the way to the edited file).
type scopeSet struct {
	chain      []string
	cfg        Config
	stamp      string // chainStamp when built
	builtins   []Advisor
	sharedKeys []string
	advisors   []Advisor
	sem        chan struct{}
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
		logger = log.New(os.Stderr, "skill-issue ", log.LstdFlags)
	}
	return &Engine{factory: factory, logger: logger, projects: map[string]*project{}, toolUses: map[string]toolUse{}}
}

func (e *Engine) project(root string) *project {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.projects[root]
	if p == nil {
		p = &project{root: root, scopes: map[string]*scopeSet{}, shared: map[string]Advisor{},
			snapshots: map[string]string{}, sessions: map[string]*session{}}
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
			cmds = append(cmds, fmt.Sprintf("skill-issue trust %q", filepath.Dir(d)))
		}
	}
	if len(cmds) == 0 {
		return ""
	}
	sort.Strings(cmds)
	return "skill-issue: this repo's config wants to run programs or send data elsewhere. That part is ignored until you approve it. " +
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
		e.logger.Printf("%s: ignoring settings that need approval; run: skill-issue trust", d)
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
	s := p.sessions[id]
	if s == nil {
		s = &session{id: id, findings: map[string]*Finding{}}
		p.sessions[id] = s
	}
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
	return e.deliver(root, sessionID, "prompt")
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
		return "[skill-issue] No advisors here answer questions (none subscribe to consult, or none have been allowed to see shared context)."
	}
	late := false
	select {
	case <-done:
	case <-time.After(time.Duration(sc.cfg.ConsultWaitMs) * time.Millisecond):
		late = true
	}
	out := strings.TrimSuffix(e.deliver(root, sid, "consult"), toolHint) // the agent is already using the tools
	if late {
		return strings.TrimSpace(out + "\n\n[skill-issue] An advisor is still working on your question. Its answer will reach you with a later tool call, " +
			"or when you finish your turn. Carry on with work that doesn't depend on it.")
	}
	if out == "" {
		return fmt.Sprintf("[skill-issue] %d advisor(s) considered your question and had nothing concrete to add.", n)
	}
	return out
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
	e.mu.Lock()
	s := p.session(sessionID)
	var targets []Advisor
	for _, a := range sc.advisors {
		if subscribed(a, ev.Type) {
			targets = append(targets, a)
		}
	}
	s.inflight += len(targets)
	for _, a := range targets {
		if holds(a, ev) {
			s.holding++
		}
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
	accept := func(found []Finding) { e.accept(p, sc, s, a, ev, found) }
	ctx = context.WithValue(ctx, reportKey{}, accept)
	start := time.Now()
	found, err := a.Review(ctx, ev)
	rec := audit.Record{Type: audit.TReview, Project: p.root, Session: ev.Session, Event: ev.ID, File: ev.File,
		Advisor: a.Name(), Millis: time.Since(start).Milliseconds(), Calls: modelCalls()}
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
// isWebRef reports whether advice points outside the repo. skill-issue never
// opens the link: checking that it's real is the advisor's job.
func isWebRef(ref string) bool {
	u, err := url.Parse(ref)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && !strings.ContainsAny(ref, " \t\r\n")
}

func (e *Engine) accept(p *project, sc *scopeSet, s *session, a Advisor, ev Event, found []Finding) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range found {
		if f.Kind == "" {
			f.Kind = KindViolation
		}
		f.Advisor, f.File = a.Name(), ev.File
		f.Evidence = strings.TrimSpace(f.Evidence)
		f.Ref = strings.TrimSpace(f.Ref)
		web := isWebRef(f.Ref)
		if !web {
			f.Ref = filepath.ToSlash(strings.TrimPrefix(f.Ref, "./"))
		}
		drop := func(reason string) {
			e.auditFinding(p, ev, &f, reason)
		}
		if f.Confidence < sc.cfg.Threshold {
			drop(fmt.Sprintf("confidence below %.2f", sc.cfg.Threshold))
			e.logger.Printf("filtered %s/%s: confidence %.2f", a.Name(), f.Rule, f.Confidence)
			continue
		}
		switch f.Kind {
		case KindViolation:
			line, ok := QuotedLine(ev.Added, f.Evidence)
			if ev.Type != EventFileChanged || !ok {
				drop("quoted line was not added by this edit")
				e.logger.Printf("filtered %s/%s: evidence is not an added line", a.Name(), f.Rule)
				continue
			}
			f.Evidence = strings.TrimSpace(line.Text)
			if allows(f.Evidence, f.Rule) || status(p.root, &f) == StateOverridden {
				drop("line already carries an allow marker")
				continue
			}
			f.Line = line.Line
			if f.Enforcement != Required {
				f.Enforcement = Advisory
			}
		case KindSuggestion, KindContext:
			if !web && (f.Ref == "" || strings.HasPrefix(f.Ref, "..") || filepath.IsAbs(f.Ref)) {
				drop("needs a file in this repo, or an https link, to point to")
				e.logger.Printf("filtered %s/%s: %s needs a repo-relative ref or an https link", a.Name(), f.Rule, f.Kind)
				continue
			}
			if _, err := os.Stat(filepath.Join(p.root, f.Ref)); !web && err != nil {
				drop("the file it points to does not exist")
				e.logger.Printf("filtered %s/%s: ref %s does not exist", a.Name(), f.Rule, f.Ref)
				continue
			}
			f.Enforcement, f.Line = Advisory, 0
		case KindGuidance:
			if ev.Type == EventFileChanged || f.Fix == "" {
				drop("guidance answers a task, and says what to do")
				e.logger.Printf("filtered %s/%s: guidance needs a task and a fix", a.Name(), f.Rule)
				continue
			}
			f.Ref, f.Enforcement, f.Line = "", Advisory, 0
		case KindAnswer:
			if ev.Type != EventConsult {
				drop("an answer, but nobody asked")
				e.logger.Printf("filtered %s/%s: answers are only for consult", a.Name(), f.Rule)
				continue
			}
			if f.Ref != "" && !web {
				if _, err := os.Stat(filepath.Join(p.root, f.Ref)); err != nil || strings.HasPrefix(f.Ref, "..") {
					f.Ref = "" // keep the answer, drop a reference we can't verify
				}
			}
			f.Enforcement, f.Line = Advisory, 0
		default:
			drop("unknown kind")
			e.logger.Printf("filtered %s/%s: unknown kind %q", a.Name(), f.Rule, f.Kind)
			continue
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
		e.logger.Printf("ADVICE %s %s/%s %s", f.Kind, f.Advisor, f.Rule, firstNonEmpty(f.Ref, fmt.Sprintf("%s:%d", f.File, f.Line)))
	}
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

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func findingID(f Finding) string {
	key := f.Advisor + "|" + f.Rule + "|" + f.File + "|" + f.Evidence
	if f.Kind == KindAnswer {
		key = f.Kind + "|" + f.Advisor + "|" + f.Rule + "|" + f.Message
	} else if f.Kind != KindViolation {
		key = f.Kind + "|" + f.Advisor + "|" + f.Rule + "|" + f.Ref // once per session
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

var allowRe = regexp.MustCompile(`skill-issue:\s*allow\s+([A-Za-z0-9_./-]+)`)

// allows reports whether a line carries an override marker for rule.
func allows(line, rule string) bool {
	for _, m := range allowRe.FindAllStringSubmatch(line, -1) {
		if m[1] == rule || strings.HasSuffix(rule, "/"+m[1]) || strings.HasSuffix(m[1], "/"+rule) {
			return true
		}
	}
	return false
}

// status re-checks a finding against the file as it is now.
func status(root string, f *Finding) string {
	if f.Kind != KindViolation {
		return "open"
	}
	b, err := os.ReadFile(filepath.Join(root, f.File))
	if err != nil {
		return StateResolved
	}
	lines := strings.Split(string(b), "\n")
	state := StateResolved
	for i, line := range lines {
		// Compare whole lines: `deps.fs.rm(p)` contains `fs.rm(p)` but fixes it.
		same := strings.TrimSpace(line) == f.Evidence
		if !same && !(strings.Contains(line, f.Evidence) && allows(line, f.Rule)) {
			continue
		}
		if allows(line, f.Rule) || i > 0 && commentAllows(lines[i-1], f.Rule) || i+1 < len(lines) && commentAllows(lines[i+1], f.Rule) {
			state = StateOverridden
			continue
		}
		return "open"
	}
	return state
}

var commentRe = regexp.MustCompile(`^\s*(//|#|/\*|\*|--|<!--|;)`)

// commentAllows reports whether line is only a comment and carries an override
// marker for rule. Agents often put the marker above or below a long line.
func commentAllows(line, rule string) bool { return commentRe.MatchString(line) && allows(line, rule) }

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
		case StateOverridden:
			f.State = StateOverridden
			e.auditOutcome(p, s, f, audit.Overridden, "", "")
		default:
			items = append(items, f)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if ri, rj := rank(items[i]), rank(items[j]); ri != rj {
			return ri < rj
		}
		if items[i].Confidence != items[j].Confidence {
			return items[i].Confidence > items[j].Confidence
		}
		return items[i].Created.Before(items[j].Created)
	})
	return items
}

// rank orders advice for the attention budget: required violations, other
// violations, suggestions, then context.
func rank(f *Finding) int {
	switch {
	case f.Kind == KindViolation && f.Enforcement == Required:
		return 0
	case f.Kind == KindViolation:
		return 1
	case f.Kind == KindSuggestion || f.Kind == KindGuidance:
		return 2
	}
	return 3
}

// Stop runs when the agent tries to finish its turn. It waits for in-flight
// reviews, then returns steering text if anything is still open, or "" to let
// the agent stop. stopActive is true when the agent is already continuing
// because of a previous Stop block; then only new findings can block again.
func (e *Engine) Stop(root, sessionID string, stopActive bool) string {
	return e.stop(root, sessionID, stopActive, "", func(s *session) int { return s.inflight })
}

// StopRequired is Stop for a harness that also runs StopRest in the background:
// it waits only for reviews that may find a required violation. Findings that
// are already in are still delivered, since the agent hasn't left yet. key
// identifies this stop to StopRest.
func (e *Engine) StopRequired(root, sessionID string, stopActive bool, key string) string {
	return e.stop(root, sessionID, stopActive, key, func(s *session) int { return s.holding })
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
	if len(items) == 0 {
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

func (e *Engine) stop(root, sessionID string, stopActive bool, key string, running func(*session) int) string {
	p := e.project(root)
	deadline := time.Now().Add(time.Duration(e.scope(p, root).cfg.StopWaitSeconds) * time.Second)
	for {
		e.mu.Lock()
		n := running(p.session(sessionID))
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
		if f.State != StateDelivered || f.Kind != KindViolation {
			continue
		}
		switch status(p.root, f) {
		case StateResolved:
			f.State = StateResolved
			e.auditOutcome(p, s, f, audit.Fixed, "", p.unseenDiff(f.File))
		case StateOverridden:
			f.State = StateOverridden
			e.auditOutcome(p, s, f, audit.Overridden, "", p.unseenDiff(f.File))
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

const toolHint = "\n(If you have skill-issue's MCP tools: `share_context` tells advisors your intent; `consult` asks them a question.)\n"

// Format renders advice as self-describing steering text, so the agent needs no
// prior instructions (no AGENTS.md edits) to understand or answer it.
func Format(fresh, unresolved []*Finding) string {
	var issues, notes []*Finding
	for _, f := range fresh {
		if f.Kind == KindViolation {
			issues = append(issues, f)
		} else {
			notes = append(notes, f)
		}
	}
	var sb strings.Builder
	if len(issues)+len(unresolved) > 0 {
		fmt.Fprintf(&sb, "[skill-issue] Advisor agents reviewed your recent edits against this project's rules and found %d issue(s). "+
			"Fix each one. If you have a concrete reason not to (for example, the user explicitly asked for it), leave the code "+
			"and add a comment containing `skill-issue: allow <rule>` plus your reason on that same line, or in a comment directly above or below it.\n", len(issues)+len(unresolved))
		for _, f := range issues {
			note := ""
			if f.Enforcement == Required {
				note = " (required)"
			}
			writeIssue(&sb, f, note)
		}
		for _, f := range unresolved {
			writeIssue(&sb, f, " (required, still unresolved: fix it or mark the override)")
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
			fmt.Fprintf(&sb, "[skill-issue] %d advisor answer(s). They are input, not orders: you decide what to do with them.\n", len(notes))
		} else {
			fmt.Fprintf(&sb, "[skill-issue] Advisor agents with context on this codebase have %d note(s) for your current work. "+
				"Take them into account; they are not errors, and you decide what to do with them.\n", len(notes))
		}
		for _, f := range notes {
			fmt.Fprintf(&sb, "\n- [%s/%s] %s\n", f.Advisor, f.Rule, f.Message)
			if f.Ref != "" {
				fmt.Fprintf(&sb, "    see: %s\n", f.Ref)
			}
			if f.Fix != "" {
				fmt.Fprintf(&sb, "    do: %s\n", f.Fix)
			}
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
	fmt.Fprintf(sb, "\n- [%s/%s]%s %s: %s\n    offending: %s\n", f.Advisor, f.Rule, note, loc, f.Message, f.Evidence)
	if f.Fix != "" {
		fmt.Fprintf(sb, "    fix: %s\n", f.Fix)
	}
	if f.Ref != "" {
		fmt.Fprintf(sb, "    see: %s\n", f.Ref)
	}
}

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
