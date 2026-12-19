package core

import (
	"context"
	"sync"
	"time"

	"github.com/Kizl/twocents/internal/audit"
)

// Event types an advisor can subscribe to.
const (
	EventTaskStarted = "task_started" // the user's request; only sent to advisors allowed to see it
	// The user answered a question the agent asked about the task. Sent to the same advisors as the request.
	EventTaskClarified = "task_clarified"
	EventFileChanged   = "file_changed"
	// The driving agent chose to tell advisors its intent (share_context tool).
	EventContextShared = "context_shared"
	// The driving agent asked advisors a question (consult tool) and waits for answers.
	EventConsult = "consult"
	EventTurnEnd = "turn_end" // reserved
	// The driving agent replied to one finding or note (reply tool). Sent only to the advisor that raised it, under
	// the finding's session. It needs no consent: the agent wrote it for that advisor. Advice sent back is the answer.
	EventReply = "reply"
	// The driving agent's session started, resumed, was compacted or ended (Lifecycle says which). It carries no
	// content, so it needs no consent. started and resumed go to every subscribed advisor in scope; compacted and
	// ended only to those already sent events from the session. What to keep or forget is each advisor's call.
	EventSessionChanged = "session_changed"
	// What came of a finding the advisor raised: fixed, declined, nearby, ignored or reopened. Sent only to that
	// advisor, if it subscribes. It never holds the agent at Stop, and advice sent in reply counts as unasked.
	EventOutcome = audit.OutcomeEvent
	// EventPushed is never sent to advisors: it is the audit event for advice an advisor sent without being asked.
	EventPushed = audit.PushedEvent
)

// Kinds of advice. Twocents decides the kind, not the advisor: a finding that quotes a line of the edited
// file is an issue about that line, and anything else is a note.
const (
	KindIssue  = "issue"  // quotes a line, which twocents watches: fixed, declined, or still there
	KindNote   = "note"   // anything else worth knowing; delivered once
	KindAnswer = "answer" // a note sent in reply to the agent's consult
)

// Enforcement levels.
const (
	Advisory = "advisory" // delivered once; the agent may ignore it
	Required = "required" // re-raised at Stop until fixed or declined
)

// Event is what the core sends to advisors. Advisors never see the harness.
type Event struct {
	ID       string      `json:"-"` // audit id
	Via      string      `json:"-"` // "shell" if a command made the change
	Type     string      `json:"type"`
	Project  string      `json:"project"` // absolute repo root
	Session  string      `json:"session"`
	File     string      `json:"file"` // repo-relative, slash-separated
	Diff     string      `json:"diff"` // unified diff of this change only
	Added    []AddedLine `json:"added"`
	Prompt   string      `json:"prompt,omitempty"`   // task_started: the request; task_clarified: the questions and answers
	Context  string      `json:"context,omitempty"`  // context_shared only
	Question string      `json:"question,omitempty"` // consult only
	Outcome  *Outcome    `json:"outcome,omitempty"`  // finding_outcome only
	Reply    *Reply      `json:"reply,omitempty"`    // reply only
	// session_changed only
	Lifecycle *Lifecycle `json:"lifecycle,omitempty"`
}

// What happened to a session, for session_changed.
const (
	LifecycleStarted   = "started"   // a new conversation; Reason "clear" if the user cleared the last one
	LifecycleResumed   = "resumed"   // an earlier conversation is back, with what it knew
	LifecycleCompacted = "compacted" // the agent's history was summarized: earlier advice may no longer be in it
	LifecycleEnded     = "ended"     // it closed; it may still be resumed later
)

// Lifecycle is a change in the driving agent's session. Reason is the harness's own word for it, when it gives one
// (startup, clear, resume, compact; for ended: clear, logout, prompt_input_exit, other).
type Lifecycle struct {
	Change string `json:"change"`
	Reason string `json:"reason,omitempty"`
}

// Reply is the driving agent answering one finding, as sent to the advisor that raised it. File is the event's.
type Reply struct {
	Finding  string `json:"finding"`            // the id the agent was shown
	Rule     string `json:"rule"`               // as the advisor named it
	Text     string `json:"text"`               // what the advisor said
	Evidence string `json:"evidence,omitempty"` // the line it was about, for an issue
	Message  string `json:"message"`            // what the agent said back
}

// Outcome is what came of one finding, as sent to the advisor that raised it. File is the event's.
type Outcome struct {
	Finding  string `json:"finding"`            // the id the agent was shown
	Rule     string `json:"rule"`               // as the advisor named it
	Text     string `json:"text"`               // what the advisor said
	Evidence string `json:"evidence,omitempty"` // the line it was about
	Result   string `json:"result"`             // fixed, declined, nearby, ignored or reopened
	Reason   string `json:"reason,omitempty"`   // declined: the agent's reason, if the user shares context with the advisor
}

// AddedLine is a line introduced by the change, with its new-file line number.
type AddedLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Finding is something an advisor wants the agent to know. An advisor sends only Rule, Text, and if it is
// about a line, Evidence and Enforcement. Twocents fills in the rest.
type Finding struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Advisor     string    `json:"advisor"`
	Rule        string    `json:"rule"`
	File        string    `json:"file"`
	Line        int       `json:"line,omitempty"`
	Evidence    string    `json:"evidence,omitempty"` // an issue: the line it is about, quoted exactly
	Text        string    `json:"text"`               // what the advisor wants the agent to know, in its own words
	Enforcement string    `json:"enforcement"`
	State       string    `json:"state"`
	Created     time.Time `json:"created"`
	AuditID     string    `json:"audit_id,omitempty"`
	Reason      string    `json:"reason,omitempty"` // why the agent declined it
	// Unprompted is set when the advisor sent it on its own, not in reply to an event. It is delivered on the
	// agent's next tool call or turn, and never wakes an agent that has stopped.
	Unprompted bool `json:"unprompted,omitempty"`

	outcome string  // last outcome written to the audit log
	by      Advisor // the advisor that raised it, told what came of it
}

// Finding states.
const (
	StatePending   = "pending"   // produced, not yet shown to the agent
	StateDelivered = "delivered" // shown to the agent
	StateResolved  = "resolved"  // evidence no longer in the file
	StateDeclined  = "declined"  // the agent turned it down with the decline tool, giving a reason
	StateStale     = "stale"     // resolved before it was ever delivered
)

type callsKey struct{}

type calls struct {
	mu  sync.Mutex
	all []audit.Call
}

// RecordCall adds a model call to the audit record of the review ctx belongs to.
func RecordCall(ctx context.Context, c audit.Call) {
	if cs, ok := ctx.Value(callsKey{}).(*calls); ok {
		cs.mu.Lock()
		cs.all = append(cs.all, c)
		cs.mu.Unlock()
	}
}

// WithCalls returns a context that collects the model calls made under it.
func WithCalls(ctx context.Context) (context.Context, func() []audit.Call) {
	cs := &calls{}
	return context.WithValue(ctx, callsKey{}, cs), func() []audit.Call {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		return cs.all
	}
}

type debugKey struct{}

type debugLines struct {
	mu  sync.Mutex
	all []string
}

// RecordDebug adds what an advisor in debug mode said about the review ctx belongs to. It goes only to the audit.
func RecordDebug(ctx context.Context, lines ...string) {
	if d, ok := ctx.Value(debugKey{}).(*debugLines); ok {
		d.mu.Lock()
		d.all = append(d.all, lines...)
		d.mu.Unlock()
	}
}

// WithDebug returns a context that collects debug lines recorded under it.
func WithDebug(ctx context.Context) (context.Context, func() []string) {
	d := &debugLines{}
	return context.WithValue(ctx, debugKey{}, d), func() []string {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.all
	}
}

type reportKey struct{}

// Report hands over findings before the review is finished, so one slow check
// doesn't delay the others. It returns false when nobody is listening; the
// advisor must then return them from Review instead.
func Report(ctx context.Context, found []Finding) bool {
	accept, ok := ctx.Value(reportKey{}).(func([]Finding))
	if ok && len(found) > 0 {
		accept(found)
	}
	return ok
}

// Holder is implemented by advisors that can tell whether reviewing ev may find
// a required violation. The agent waits for those reviews before it stops.
type Holder interface {
	Holds(ev Event) bool
}

// Push is something an advisor sent without being asked: advice for a session it has seen events from, or
// whether it is still working on that session. Session "*" with Working false means the advisor stopped
// (its process exited), so it is working on nothing.
// Version is twocents's version, as advisors are told it when they connect.
var Version = "dev"

// Capabilities is what twocents tells advisors it supports when they connect, under capabilities.experimental.twocents:
// advice and status (an advisor may speak unasked, and say it's working), outcomes (finding_outcome events), and
// wait_for_advice (the agent has a tool to wait for working advisors, so an advisor may ask it to), and reply (the
// agent can answer one finding or note, and the advisor that raised it gets a reply event), and lifecycle
// (session_changed events are sent when the harness reports them).
var Capabilities = map[string]any{"advice": map[string]any{}, "status": map[string]any{}, "outcomes": map[string]any{},
	"wait_for_advice": map[string]any{}, "reply": map[string]any{},
	"lifecycle": map[string]any{}}

type Push struct {
	Session string
	Advice  []Finding // File set by the advisor; Evidence quotes a line of it
	Working *bool
}

// Pusher is implemented by advisors that can speak without being asked. The engine sets the function that
// takes what they send.
type Pusher interface {
	SetPush(func(Push))
}

// Advisor judges events and returns findings. Implementations must be safe for
// concurrent use and should return quickly (nil) for events they don't care about.
type Advisor interface {
	Name() string
	Events() []string
	Review(ctx context.Context, ev Event) ([]Finding, error)
}
