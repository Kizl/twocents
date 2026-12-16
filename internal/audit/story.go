package audit

// Story is one kept finding with everything that happened around it.
type Story struct {
	Finding    Record
	Event      Record   // the edit (or prompt/question) that was reviewed
	Review     Record   // the review that raised it
	Deliveries []Record // each time the agent was shown it
	Outcomes   []Record
	Edits      map[string]Record // events named by Outcomes
	Label      *Label
}

// Outcome is the finding's latest known fate.
func (s *Story) Outcome() string {
	if n := len(s.Outcomes); n > 0 {
		return s.Outcomes[n-1].Outcome
	}
	if len(s.Deliveries) > 0 {
		return "delivered" // told, and the turn hasn't ended (or it's a note, which has no line to check)
	}
	return "pending"
}

// Told reports whether the agent was ever shown the finding.
func (s *Story) Told() bool { return len(s.Deliveries) > 0 }

// Stories joins records into one story per kept finding, oldest first.
func Stories(recs []Record, labels []Label) []*Story {
	events, reviews := map[string]Record{}, map[string]Record{}
	byID := map[string]*Story{}
	var out []*Story
	for _, r := range recs {
		switch r.Type {
		case TEvent:
			events[r.Event] = r
		case TReview:
			reviews[r.Event+"/"+r.Advisor] = r
		case TFinding:
			if r.Decision == Kept {
				s := &Story{Finding: r, Event: events[r.Event], Edits: map[string]Record{}}
				byID[r.Finding] = s
				out = append(out, s)
			}
		case TDelivery:
			for _, id := range r.Findings {
				if s := byID[id]; s != nil {
					s.Deliveries = append(s.Deliveries, r)
				}
			}
		case TOutcome:
			if s := byID[r.Finding]; s != nil {
				s.Outcomes = append(s.Outcomes, r)
				if e, ok := events[r.Event]; ok {
					s.Edits[r.Event] = e
				}
			}
		}
	}
	for _, s := range out { // a finding can be recorded before its review has ended
		s.Review = reviews[s.Finding.Event+"/"+s.Finding.Advisor]
	}
	for i := range labels {
		if s := byID[labels[i].Finding]; s != nil {
			s.Label = &labels[i] // the last label wins
		}
	}
	return out
}

// RuleStats summarizes one rule.
type RuleStats struct {
	Rule                                              string
	Reviews, Errors                                   int // per rule: model calls of built-in rules. Per advisor: reviews
	Millis                                            int64
	Tokens                                            int
	CostUSD                                           float64 // of the calls that reported one
	Raised, Dropped, Told                             int
	Unprompted                                        int // of those raised: sent without being asked
	Fixed, Declined, Nearby, Ignored, Open, Unchecked int // of those told
	Right, Wrong, Missed                              int // human labels
}

// PushedEvent is the event type of advice an advisor sent without being asked.
const PushedEvent = "advice_pushed"

// OutcomeEvent is the event type that tells an advisor what came of its finding. Advice sent in reply is unasked.
const OutcomeEvent = "finding_outcome"

// Stats summarizes recs per rule file (the part of a rule id before "/").
func Stats(recs []Record, labels []Label) map[string]*RuleStats {
	return stats(recs, labels, false)
}

// AdvisorStats summarizes recs per advisor, so users can see which advisors earn their place. A review is one
// look at one event, however many model calls it took.
func AdvisorStats(recs []Record, labels []Label) map[string]*RuleStats {
	return stats(recs, labels, true)
}

func stats(recs []Record, labels []Label, byAdvisor bool) map[string]*RuleStats {
	out := map[string]*RuleStats{}
	at := func(advisor, rule string) *RuleStats {
		k := RuleFile(rule)
		if byAdvisor {
			k = advisor
		} else if advisor != "rules" {
			k = advisor + ":" + k
		}
		if out[k] == nil {
			out[k] = &RuleStats{Rule: k}
		}
		return out[k]
	}
	kinds := map[string]string{} // event id -> event type
	for _, r := range recs {
		switch r.Type {
		case TEvent:
			kinds[r.Event] = r.Kind
		case TReview:
			if byAdvisor {
				s := at(r.Advisor, "")
				s.Reviews++
				s.Millis += r.Millis
				if r.Error != "" {
					s.Errors++
				}
				for _, c := range r.Calls {
					s.Tokens += c.InTokens + c.OutTokens
					s.CostUSD += c.CostUSD
				}
				continue
			}
			for _, c := range r.Calls {
				s := at(r.Advisor, c.Rule)
				s.Reviews++
				s.Millis += c.Millis
				s.Tokens += c.InTokens + c.OutTokens
				s.CostUSD += c.CostUSD
				if c.Error != "" {
					s.Errors++
				}
			}
		case TFinding:
			s := at(r.Advisor, r.Rule)
			s.Raised++
			if k := kinds[r.Event]; k == PushedEvent || k == OutcomeEvent {
				s.Unprompted++
			}
			if r.Decision != Kept {
				s.Dropped++
			}
		}
	}
	for _, st := range Stories(recs, nil) {
		if !st.Told() {
			continue
		}
		s := at(st.Finding.Advisor, st.Finding.Rule)
		s.Told++
		switch st.Outcome() {
		case Fixed:
			s.Fixed++
		case Declined:
			s.Declined++
		case Nearby:
			s.Nearby++
		case Ignored:
			s.Ignored++
		default:
			if k := st.Finding.Kind; k == "issue" || k == "violation" { // logs written before kinds were inferred
				s.Open++
			} else {
				s.Unchecked++
			}
		}
	}
	for _, l := range Latest(labels) {
		s := at(l.Advisor, l.Rule)
		switch l.Verdict {
		case Right:
			s.Right++
		case Wrong:
			s.Wrong++
		case Missed:
			s.Missed++
		}
	}
	return out
}
