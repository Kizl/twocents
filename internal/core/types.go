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
)

// Advice kinds. Each has its own concreteness check in the engine.
const (
	KindViolation  = "violation"  // must quote a line the agent added
	KindSuggestion = "suggestion" // must reference a file that exists (e.g. a canonical example)
	KindContext    = "context"    // must reference a file that exists; lowest priority
	KindGuidance   = "guidance"   // how to approach a task; there may be no file to point to yet, so it must say what to do
	KindAnswer     = "answer"     // only in reply to a consult; the agent asked, so no ref is required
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
}

// AddedLine is a line introduced by the change, with its new-file line number.
type AddedLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Finding is a concrete issue reported by an advisor.
type Finding struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Advisor     string    `json:"advisor"`
	Rule        string    `json:"rule"`
	File        string    `json:"file"`
	Line        int       `json:"line,omitempty"`
	Evidence    string    `json:"evidence,omitempty"` // violation: an added line, quoted exactly
	Ref         string    `json:"ref,omitempty"`      // suggestion/context: repo-relative file, or an https link, it points to
	Message     string    `json:"message"`
	Fix         string    `json:"fix"`
	Confidence  float64   `json:"confidence"`
	Enforcement string    `json:"enforcement"`
	State       string    `json:"state"`
	Created     time.Time `json:"created"`
	AuditID     string    `json:"audit_id,omitempty"`
	Reason      string    `json:"reason,omitempty"` // why the agent declined it

	outcome string // last outcome written to the audit log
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

// Advisor judges events and returns findings. Implementations must be safe for
// concurrent use and should return quickly (nil) for events they don't care about.
type Advisor interface {
	Name() string
	Events() []string
	Review(ctx context.Context, ev Event) ([]Finding, error)
}
