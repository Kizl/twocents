package core

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/Kizl/twocents/internal/audit"
	"github.com/Kizl/twocents/internal/diff"
)

// These write the audit trail. All are called with e.mu held, so records appear
// in the order things happened.

func (e *Engine) auditEvent(p *project, ev Event, targets []Advisor) {
	r := audit.Record{Type: audit.TEvent, Project: p.root, Session: ev.Session, Event: ev.ID, Kind: ev.Type, File: ev.File, Diff: ev.Diff, Via: ev.Via}
	for _, a := range targets {
		r.Advisors = append(r.Advisors, a.Name())
	}
	if len(targets) > 0 { // keep the user's words only if an advisor was allowed to see them
		r.Text = ev.Prompt + ev.Context + ev.Question
	}
	e.Audit.Write(r)
}

func (e *Engine) auditFinding(p *project, ev Event, f *Finding, decision string) {
	e.Audit.Write(audit.Record{Type: audit.TFinding, Project: p.root, Session: ev.Session, Event: ev.ID, Finding: f.AuditID,
		Kind: f.Kind, Advisor: f.Advisor, Rule: f.Rule, File: f.File, Line: f.Line, Evidence: f.Evidence, Ref: f.Ref,
		Message: f.Message, Fix: f.Fix, Confidence: f.Confidence, Enforcement: f.Enforcement, Decision: decision})
}

func (e *Engine) auditDelivery(p *project, s *session, via, text string, items []*Finding) {
	r := audit.Record{Type: audit.TDelivery, Project: p.root, Session: s.id, Via: via, Text: text}
	for _, f := range items {
		r.Findings = append(r.Findings, f.AuditID)
	}
	e.Audit.Write(r)
}

// auditOutcome records a finding's fate when it changes. event is the edit that
// caused it, if one of the agent's edit tools did; otherwise d is the change.
func (e *Engine) auditOutcome(p *project, s *session, f *Finding, outcome, event, d string) {
	e.auditOutcomeText(p, s, f, outcome, event, d, "")
}

// auditOutcomeText is auditOutcome with words from the agent, such as its reason for declining.
func (e *Engine) auditOutcomeText(p *project, s *session, f *Finding, outcome, event, d, text string) {
	if f.outcome == outcome {
		return
	}
	f.outcome = outcome
	e.Audit.Write(audit.Record{Type: audit.TOutcome, Project: p.root, Session: s.id, Event: event, Finding: f.AuditID,
		Rule: f.Rule, File: f.File, Outcome: outcome, Diff: d, Text: text})
}

// auditEdit links an edit to the delivered findings it settled or brought back.
// It only records: a finding's state still changes at Stop.
func (e *Engine) auditEdit(p *project, s *session, ev Event) {
	for _, f := range s.findings {
		if f.State != StateDelivered || f.Kind != KindViolation || f.File != ev.File {
			continue
		}
		switch status(p.root, f) {
		case StateResolved:
			e.auditOutcome(p, s, f, audit.Fixed, ev.ID, "")
		default:
			if f.outcome == audit.Fixed {
				e.auditOutcome(p, s, f, audit.Reopened, ev.ID, "")
			} else if nearChange(ev.Diff, f.Evidence) {
				e.auditOutcome(p, s, f, audit.Nearby, ev.ID, "")
			}
		}
	}
}

// nearChange reports whether line is unchanged context in d, so the edit touched
// the code within a few lines of it.
func nearChange(d, line string) bool {
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, " ") && strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}

// unseenDiff is what changed in rel since the last edit we saw, e.g. through a
// shell command.
func (p *project) unseenDiff(rel string) string {
	old, ok := p.snapshots[rel]
	if !ok {
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(p.root, rel)) // a deleted file diffs as empty
	return diff.Lines(old, string(b)).Unified(rel, 3)
}
