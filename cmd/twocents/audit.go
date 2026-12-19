package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Kizl/twocents/internal/advisor/rules"
	"github.com/Kizl/twocents/internal/audit"
	"github.com/Kizl/twocents/internal/core"
	"github.com/Kizl/twocents/internal/model"
)

const auditUsage = `usage:
  twocents audit [list]                        findings, what the agent was told, and what came of each
  twocents audit edits [--debug]               every reviewed edit, including the ones nobody flagged; --debug adds
                                               what advisors in debug mode said about each
  twocents audit show <id>                     the full story of a finding or an edit
  twocents audit stats [--by advisor]          per rule, or per advisor: reviews, results, your verdicts
  twocents audit label <finding> right|wrong [note...]
  twocents audit miss <edit> <rule> <line...>  a line that rule should have flagged
  twocents audit export                        your verdicts as eval cases (JSON Lines), for twocents eval
filters: --since 7d (default 30d)  --session ID  --rule NAME  --all (every project)  --json`

func auditCmd(args []string) {
	log.SetFlags(0)
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	dir := audit.Dir(core.Home())
	// Notes and quoted code are free text, so these take no flags.
	switch sub {
	case "label":
		if len(args) < 2 || (args[1] != audit.Right && args[1] != audit.Wrong) {
			log.Fatal("usage: twocents audit label <finding> right|wrong [note...]")
		}
		labelFinding(dir, args[0], args[1], strings.Join(args[2:], " "))
		return
	case "miss":
		if len(args) < 3 {
			log.Fatal("usage: twocents audit miss <edit> <rule> <line...>")
		}
		labelMiss(dir, args[0], args[1], strings.Join(args[2:], " "))
		return
	}
	flags, pos := parseArgs(args, map[string]bool{"since": true, "session": true, "rule": true, "by": true})
	for k := range flags {
		if !strings.Contains(" since session rule by all json debug ", " "+k+" ") {
			log.Fatalf("unknown flag --%s\n%s", k, auditUsage)
		}
	}
	labels, err := audit.Labels(dir)
	if err != nil {
		log.Fatal(err)
	}
	if sub == "export" {
		enc := json.NewEncoder(os.Stdout)
		for _, c := range audit.Cases(labels) {
			if r := last(flags, "rule"); r == "" || r == c.Rule {
				enc.Encode(c)
			}
		}
		return
	}
	since, project := time.Time{}, ""
	if sub != "show" {
		since = time.Now().Add(-parseSince(last(flags, "since")))
		if flags["all"] == nil && last(flags, "session") == "" {
			project = core.ResolveRoot("")
		}
	}
	recs, bad, err := audit.Read(dir, since)
	if err != nil {
		log.Fatal(err)
	}
	if bad > 0 {
		fmt.Fprintf(os.Stderr, "%d unreadable record(s) skipped\n", bad)
	}
	kept := recs[:0]
	for _, r := range recs {
		if (project == "" || r.Project == project) && strings.HasPrefix(r.Session, last(flags, "session")) {
			kept = append(kept, r)
		}
	}
	recs = kept
	where := ""
	if project != "" {
		where = " in " + project + " (--all for every project)"
	}
	asJSON := flags["json"] != nil
	switch sub {
	case "list":
		var out []*audit.Story
		for _, s := range audit.Stories(recs, labels) {
			if ruleMatches(s.Finding.Rule, last(flags, "rule")) {
				out = append(out, s)
			}
		}
		if asJSON {
			printJSON(out)
			return
		}
		if len(out) == 0 {
			fmt.Println("no findings" + where)
		}
		session := ""
		for _, s := range out {
			f := s.Finding
			if f.Session != session {
				session = f.Session
				fmt.Printf("\n%s  session %s\n", f.Project, short(session))
			}
			verdict := ""
			if s.Label != nil {
				verdict = "  [you: " + s.Label.Verdict + "]"
			}
			fmt.Printf("  %s  %s  %-10s  %s  %s%s\n", f.Finding, f.Time.Local().Format("Jan 02 15:04:05"), s.Outcome(),
				f.Rule, place(f), verdict)
		}
	case "edits":
		raised, reviewers, debug := map[string]int{}, map[string][]string{}, map[string][]string{}
		for _, r := range recs {
			switch r.Type {
			case audit.TFinding:
				raised[r.Event]++
			case audit.TReview:
				for _, l := range r.Debug {
					debug[r.Event] = append(debug[r.Event], r.Advisor+": "+l)
				}
				if len(r.Calls) == 0 && r.Advisor != "rules" {
					reviewers[r.Event] = append(reviewers[r.Event], r.Advisor)
				}
				for _, c := range r.Calls {
					n := c.Rule
					if c.Error != "" {
						n += "(ERROR)"
					}
					reviewers[r.Event] = append(reviewers[r.Event], n)
				}
			}
		}
		n := 0
		for _, r := range recs {
			if r.Type != audit.TEvent || r.Kind != core.EventFileChanged {
				continue
			}
			who := strings.Join(reviewers[r.Event], ", ")
			if who == "" {
				who = "no reviewer applied"
			}
			if rf := last(flags, "rule"); rf != "" && !strings.Contains(who, rf) {
				continue
			}
			n++
			file := r.File
			if r.Via != "" {
				file += " (" + r.Via + ")"
			}
			fmt.Printf("%s  %s  %s  %d raised  by: %s\n", r.Event, r.Time.Local().Format("Jan 02 15:04:05"), file, raised[r.Event], who)
			if flags["debug"] != nil {
				for _, l := range debug[r.Event] {
					fmt.Printf("    %s\n", l)
				}
			}
		}
		if n == 0 {
			fmt.Println("no edits" + where)
		}
	case "stats":
		// Labels are kept after their records expire, and carry their project.
		var mine []audit.Label
		for _, l := range labels {
			if (project == "" || l.Project == project) && !l.Time.Before(since) {
				mine = append(mine, l)
			}
		}
		st, first := audit.Stats(recs, mine), "RULE FILE"
		switch last(flags, "by") {
		case "advisor":
			st, first = audit.AdvisorStats(recs, mine), "ADVISOR"
		case "", "rule":
		default:
			log.Fatalf("--by takes advisor or rule\n%s", auditUsage)
		}
		var names []string
		for k := range st {
			if ruleMatches(k, last(flags, "rule")) {
				names = append(names, k)
			}
		}
		sort.Strings(names)
		if asJSON {
			out := []*audit.RuleStats{}
			for _, k := range names {
				out = append(out, st[k])
			}
			printJSON(out)
			return
		}
		if len(names) == 0 {
			fmt.Println("no reviews" + where)
			return
		}
		fmt.Printf("%-24s %7s %6s %6s %8s %8s | %6s %7s %7s %5s | %5s %8s %6s %7s %4s | %s\n", first, "REVIEWS", "ERRORS", "AVG s", "TOKENS", "COST",
			"RAISED", "UNASKED", "DROPPED", "TOLD", "FIXED", "DECLINED", "NEARBY", "IGNORED", "OPEN", "YOUR VERDICTS")
		for _, k := range names {
			s, avg := st[k], "-"
			if s.Reviews > 0 {
				avg = fmt.Sprintf("%.1f", float64(s.Millis)/float64(s.Reviews)/1000)
			}
			fmt.Printf("%-24s %7d %6d %6s %8s %8s | %6d %7d %7d %5d | %5d %8d %6d %7d %4d | %d right, %d wrong, %d missed\n", k, s.Reviews, s.Errors, avg, count(s.Tokens), dollars(s.CostUSD),
				s.Raised, s.Unprompted, s.Dropped, s.Told, s.Fixed, s.Declined, s.Nearby, s.Ignored, s.Open+s.Unchecked, s.Right, s.Wrong, s.Missed)
		}
	case "show":
		if len(pos) != 1 {
			log.Fatal("usage: twocents audit show <id>")
		}
		show(dir, recs, labels, pos[0])
	default:
		log.Fatal(auditUsage)
	}
}

func labelFinding(dir, id, verdict, note string) {
	recs, _, err := audit.Read(dir, time.Time{})
	if err != nil {
		log.Fatal(err)
	}
	s := findStory(audit.Stories(recs, nil), id)
	if s == nil {
		log.Fatalf("no finding %s (ids are in `twocents audit --all`)", id)
	}
	f := s.Finding
	if err := audit.AddLabel(dir, audit.Label{Finding: f.Finding, Event: f.Event, Project: f.Project, Advisor: f.Advisor, Rule: f.Rule,
		File: f.File, Diff: s.Event.Diff, Evidence: f.Evidence, Verdict: verdict, Note: note}); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s marked %s: %s %s\n", f.Finding, verdict, f.Rule, place(f))
}

func labelMiss(dir, id, rule, line string) {
	recs, _, err := audit.Read(dir, time.Time{})
	if err != nil {
		log.Fatal(err)
	}
	var ev *audit.Record
	for i, r := range recs {
		if r.Type == audit.TEvent && strings.HasPrefix(r.Event, id) {
			ev = &recs[i]
		}
	}
	if ev == nil {
		log.Fatalf("no edit %s (ids are in `twocents audit edits --all`)", id)
	}
	line = strings.TrimSpace(line)
	if l, ok := core.QuotedLine(addedLines(ev.Diff), line); !ok || strings.TrimSpace(l.Text) != line {
		log.Fatalf("that edit did not add this exact line: %s\nsee `twocents audit show %s`", line, ev.Event)
	}
	if err := audit.AddLabel(dir, audit.Label{Event: ev.Event, Project: ev.Project, Advisor: "rules", Rule: rule, File: ev.File,
		Diff: ev.Diff, Evidence: line, Verdict: audit.Missed}); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("recorded: %s should flag %q in %s\n", rule, line, ev.File)
}

func findStory(all []*audit.Story, id string) *audit.Story {
	var hit *audit.Story
	for _, s := range all {
		if strings.HasPrefix(s.Finding.Finding, id) {
			if hit != nil {
				log.Fatalf("%s matches more than one finding; use more of the id", id)
			}
			hit = s
		}
	}
	return hit
}

func show(dir string, recs []audit.Record, labels []audit.Label, id string) {
	if s := findStory(audit.Stories(recs, labels), id); s != nil {
		f := s.Finding
		fmt.Printf("FINDING %s  %s\n  rule:       %s (%s %s)\n  where:      %s\n  session:    %s\n  project:    %s\n",
			f.Finding, f.Time.Local().Format(time.DateTime), f.Rule, dash(f.Enforcement), dash(f.Kind), place(f), f.Session, f.Project)
		if f.Evidence != "" {
			fmt.Printf("  line:       %s\n", f.Evidence)
		}
		fmt.Printf("  said:\n%s", indent(f.Message))
		fmt.Printf("  outcome:    %s\n", s.Outcome())
		if s.Label != nil {
			fmt.Printf("  you said:   %s %s\n", s.Label.Verdict, s.Label.Note)
		}
		if s.Event.Kind == audit.PushedEvent {
			fmt.Printf("\n1. SENT WITHOUT BEING ASKED\n    the advisor spoke on its own, after earlier events from this session\n")
		} else {
			fmt.Printf("\n1. WHAT THE REVIEWER SAW (edit %s)\n%s", f.Event, indent(s.Event.Diff+s.Event.Text))
			fmt.Printf("\n2. WHAT IT ANSWERED\n")
			printReview(dir, s.Review, audit.RuleFile(f.Rule))
		}
		fmt.Printf("\n3. WHAT THE AGENT WAS TOLD\n")
		if !s.Told() {
			fmt.Println("    nothing: it was never delivered")
		}
		for _, d := range s.Deliveries {
			fmt.Printf("  %s, %s:\n%s", d.Time.Local().Format(time.TimeOnly), viaText(d.Via), indent(strings.TrimSpace(d.Text)))
		}
		fmt.Printf("\n4. WHAT CHANGED AFTERWARDS\n")
		if len(s.Outcomes) == 0 {
			fmt.Println("    nothing recorded")
		}
		for _, o := range s.Outcomes {
			fmt.Printf("  %s  %s", o.Time.Local().Format(time.TimeOnly), o.Outcome)
			switch e, ok := s.Edits[o.Event]; {
			case ok:
				fmt.Printf(" by edit %s\n%s", o.Event, indent(e.Diff))
			case o.Diff != "":
				fmt.Printf(" by a change made outside the edit tools\n%s", indent(o.Diff))
			case o.Outcome == audit.Declined:
				fmt.Printf(", because:\n%s", indent(o.Text))
			default:
				fmt.Println()
			}
		}
		return
	}
	found := false
	for _, r := range recs {
		if !strings.HasPrefix(r.Event, id) {
			continue
		}
		switch r.Type {
		case audit.TEvent:
			found = true
			fmt.Printf("%s %s  %s\n  session: %s\n  project: %s\n\n%s", strings.ToUpper(r.Kind), r.Event, r.Time.Local().Format(time.DateTime),
				r.Session, r.Project, indent(r.Diff+r.Text))
			if len(r.Advisors) == 0 {
				fmt.Println("\nno advisor is subscribed to this")
			}
		case audit.TReview:
			fmt.Printf("\nREVIEW by %s\n", r.Advisor)
			printReview(dir, r, "")
		case audit.TFinding:
			what := "kept as " + r.Finding
			if r.Decision != audit.Kept {
				what = "dropped: " + r.Decision
			}
			fmt.Printf("\nFINDING %s: %s\n    line: %s\n    %s\n", r.Rule, what, r.Evidence, r.Message)
		}
	}
	if !found {
		log.Fatalf("no finding or edit %s", id)
	}
}

func printReview(dir string, r audit.Record, rule string) {
	if r.Error != "" {
		fmt.Printf("    ERROR: %s\n", r.Error)
	}
	if len(r.Calls) == 0 && r.Error == "" && len(r.Debug) == 0 {
		fmt.Printf("    %s took %.1fs; it keeps its own reasoning, so only its findings are recorded\n", r.Advisor, float64(r.Millis)/1000)
	}
	if len(r.Debug) > 0 {
		fmt.Printf("    %s took %.1fs; in debug mode it said:\n", r.Advisor, float64(r.Millis)/1000)
		for _, l := range r.Debug {
			fmt.Printf("      %s\n", l)
		}
	}
	for _, c := range r.Calls {
		if rule != "" && c.Rule != rule {
			continue
		}
		fmt.Printf("  %s  %.1fs  model: %s  tokens: %s  cost: %s\n", c.Rule, float64(c.Millis)/1000, dash(c.Model),
			count(c.InTokens+c.OutTokens), dollars(c.CostUSD))
		if c.RuleSHA != "" {
			fmt.Printf("  rule text used: %s\n", filepath.Join(dir, "rules", c.RuleSHA+".md"))
		}
		if c.Error != "" {
			fmt.Printf("    ERROR: %s\n", c.Error)
		} else {
			fmt.Print(indent(strings.TrimSpace(c.Response)))
		}
	}
}

// evalCmd replays cases against the rule files that apply in the current
// directory, so a rule can be edited and re-measured.
func evalCmd(args []string) {
	log.SetFlags(0)
	flags, pos := parseArgs(args, map[string]bool{"n": true, "rule": true, "parallel": true})
	if len(pos) != 1 {
		log.Fatal("usage: twocents eval <cases.jsonl> [--n N] [--rule NAME] [--parallel N]")
	}
	cases, err := audit.ReadCases(pos[0])
	if err != nil {
		log.Fatal(err)
	}
	n, parallel := atoi(last(flags, "n"), 1), atoi(last(flags, "parallel"), 4)
	here, _ := os.Getwd()
	root := core.ResolveRoot(here)
	cfg, err := core.LoadConfigChain(core.ScopeChain(root, here))
	if err != nil {
		log.Fatal(err)
	}
	adv := rules.New(root, cfg, model.New(cfg.Model))
	byName := map[string]rules.Rule{}
	for _, r := range adv.Rules() {
		byName[r.Name] = r
	}
	type result struct {
		caught, missed, falseAlarms, clean, errs, calls int
		millis                                          int64
		cost                                            float64
		models                                          map[string]bool
	}
	total := map[string]*result{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, parallel)
	ran := 0
	for _, c := range cases {
		if rf := last(flags, "rule"); rf != "" && rf != c.Rule {
			continue
		}
		r, ok := byName[c.Rule]
		if !ok {
			log.Fatalf("case %s: no rule file named %q applies here", c.ID, c.Rule)
		}
		if total[c.Rule] == nil {
			total[c.Rule] = &result{models: map[string]bool{}}
		}
		ran++
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Model.TimeoutSeconds)*time.Second)
				defer cancel()
				ctx, modelCalls := core.WithCalls(ctx)
				found, err := adv.Check(ctx, r, core.Event{Type: core.EventFileChanged, File: c.File, Diff: c.Diff})
				mu.Lock()
				defer mu.Unlock()
				t := total[c.Rule]
				for _, mc := range modelCalls() {
					t.calls++
					t.millis += mc.Millis
					t.cost += mc.CostUSD
					t.models[mc.Model] = true
				}
				if err != nil {
					t.errs++
					fmt.Printf("ERROR        %s: %v\n", c.ID, err)
					return
				}
				// The same filters the rules advisor applies before passing a finding on.
				flagged, added := map[string]rules.Claim{}, addedLines(c.Diff)
				said := "nothing"
				for _, f := range found {
					line, ok := core.QuotedLine(added, f.Evidence)
					ev := strings.TrimSpace(line.Text)
					if ok && f.Confidence >= cfg.Rules.Threshold {
						flagged[ev] = f
					} else if !ok {
						said = fmt.Sprintf("dropped, the quoted line is not in the diff: %q", f.Evidence)
					} else {
						said = fmt.Sprintf("dropped, confidence %.2f: %s", f.Confidence, ev)
					}
				}
				want := map[string]bool{}
				for _, problem := range c.Flag {
					hit := false
					for _, l := range problem {
						_, ok := flagged[strings.TrimSpace(l)]
						hit, want[strings.TrimSpace(l)] = hit || ok, true
					}
					if hit {
						t.caught++
					} else {
						t.missed++
						fmt.Printf("MISSED       %s: %s\n             reviewer said: %s\n", c.ID, strings.Join(problem, " | "), said)
					}
				}
				alarms := 0
				for ev, f := range flagged {
					if !want[ev] && (contains(c.Pass, "*") || contains(c.Pass, ev)) {
						alarms++
						fmt.Printf("FALSE ALARM  %s: %s\n             %s: %s (%.2f)\n", c.ID, ev, f.Rule, f.Message, f.Confidence)
					}
				}
				if len(c.Pass) > 0 {
					if alarms > 0 {
						t.falseAlarms++
					} else {
						t.clean++
					}
				}
			}()
		}
	}
	wg.Wait()
	if ran == 0 {
		log.Fatal("no cases for that rule")
	}
	names := make([]string, 0, len(total))
	for k := range total {
		names = append(names, k)
	}
	sort.Strings(names)
	failed := false
	fmt.Printf("\n%d case(s) x %d, threshold %.2f\n%-24s %-18s %-18s %-7s %-7s %-12s %s\n", ran, n, cfg.Rules.Threshold, "RULE FILE", "CAUGHT", "FALSE ALARMS", "ERRORS", "AVG s", "COST/REVIEW", "MODEL")
	for _, k := range names {
		t := total[k]
		failed = failed || t.missed+t.falseAlarms+t.errs > 0
		fmt.Printf("%-24s %-18s %-18s %-7d %-7.1f %-12s %s\n", k, fmt.Sprintf("%d/%d problems", t.caught, t.caught+t.missed),
			fmt.Sprintf("%d/%d reviews", t.falseAlarms, t.falseAlarms+t.clean), t.errs,
			float64(t.millis)/float64(t.calls)/1000, dollars(t.cost/float64(t.calls)), strings.Join(keys(t.models), ", "))
	}
	if failed {
		os.Exit(1)
	}
}

// addedLines returns the added lines of a unified diff.
func addedLines(d string) []core.AddedLine {
	var out []core.AddedLine
	inHunk := false
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, "@@") {
			inHunk = true
		} else if inHunk && strings.HasPrefix(l, "+") {
			out = append(out, core.AddedLine{Text: l[1:]})
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if strings.TrimSpace(v) == x {
			return true
		}
	}
	return false
}

func parseSince(s string) time.Duration {
	if s == "" {
		s = "30d"
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	} else if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	log.Fatalf("bad --since %q (try 12h or 7d)", s)
	return 0
}

// dollars shows a cost, or "-" when the provider didn't report one.
func dollars(v float64) string {
	switch {
	case v == 0:
		return "-"
	case v < 0.1:
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func count(n int) string {
	switch {
	case n == 0:
		return "-"
	case n < 10000:
		return strconv.Itoa(n)
	}
	return fmt.Sprintf("%dk", n/1000)
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func atoi(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		log.Fatalf("%q is not a positive number", s)
	}
	return n
}

func ruleMatches(rule, want string) bool {
	return want == "" || rule == want || audit.RuleFile(rule) == want
}

func place(f audit.Record) string {
	if f.File != "" && f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

func viaText(via string) string {
	switch via {
	case "stop":
		return "when it tried to finish"
	case "wake":
		return "woken after it had finished"
	case "prompt":
		return "before it started"
	case "consult":
		return "in reply to its question"
	case "wait":
		return "when it waited for advisors"
	}
	return "after a tool call"
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	return "    " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n    ") + "\n"
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}
