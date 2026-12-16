// Package rules is the built-in advisor: it enforces markdown rule files (and
// existing agent skills) by reviewing each diff against them with a cheap model.
//
// Rule files are read from disk on every event, so edits take effect at once.
// A rule file is markdown with optional frontmatter:
//
//	---
//	name: sql-migrations
//	paths: ["migrations/**", "**/*.sql"]   # optional; default all files
//	enforcement: required                  # optional; default from config
//	---
//	1. `no-destructive-in-place`: never DROP ... in the same migration ...
package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Kizl/twocents/internal/audit"
	"github.com/Kizl/twocents/internal/core"
	"github.com/Kizl/twocents/internal/glob"
	"github.com/Kizl/twocents/internal/model"
)

// Advisor implements core.Advisor.
type Advisor struct {
	root  string
	cfg   core.Config
	model model.Model
}

// New creates the rules advisor for a project.
func New(root string, cfg core.Config, m model.Model) *Advisor {
	return &Advisor{root: root, cfg: cfg, model: m}
}

func (a *Advisor) Name() string     { return "rules" }
func (a *Advisor) Events() []string { return []string{core.EventFileChanged} }

// ruleDirs is the configured dirs plus rules/ in every scope of the chain, so a
// package's .twocents/rules/ applies to edits inside that package.
func ruleDirs(root string, cfg core.Config) []string {
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		abs := d
		if strings.HasPrefix(d, "~/") {
			home, _ := os.UserHomeDir()
			abs = filepath.Join(home, d[2:])
		} else if !filepath.IsAbs(d) {
			abs = filepath.Join(root, d)
		}
		if abs = filepath.Clean(abs); !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	for _, d := range cfg.Rules.Dirs {
		add(d)
	}
	for _, sd := range cfg.ScopeDirs {
		add(filepath.Join(sd, "rules"))
	}
	return out
}

// Rule is one rule file.
type Rule struct {
	Name, Body, Enforcement, Path string
	Model                         string // overrides the configured model
	Paths                         []string
	Text                          string // the whole file
}

// Load reads every rule file from the configured directories.
func Load(root string, dirs []string) []Rule {
	var out []Rule
	for _, d := range dirs {
		if strings.HasPrefix(d, "~/") {
			home, _ := os.UserHomeDir()
			d = filepath.Join(home, d[2:])
		}
		if !filepath.IsAbs(d) {
			d = filepath.Join(root, d)
		}
		files, _ := filepath.Glob(filepath.Join(d, "*.md"))
		skills, _ := filepath.Glob(filepath.Join(d, "*", "SKILL.md"))
		files = append(files, skills...)
		sort.Strings(files)
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			meta, body := frontmatter(string(b))
			r := Rule{Name: meta["name"], Body: body, Enforcement: meta["enforcement"], Path: f, Text: string(b)}
			// In a SKILL.md, "model" is Claude Code's setting for running the skill.
			if filepath.Base(f) != "SKILL.md" {
				r.Model = meta["model"]
			}
			if r.Name == "" {
				if filepath.Base(f) == "SKILL.md" {
					r.Name = filepath.Base(filepath.Dir(f))
				} else {
					r.Name = strings.TrimSuffix(filepath.Base(f), ".md")
				}
			}
			r.Paths = listValue(meta["paths"])
			if len(r.Paths) == 0 {
				r.Paths = []string{"**"}
			}
			out = append(out, r)
		}
	}
	return out
}

func frontmatter(text string) (map[string]string, string) {
	meta := map[string]string{}
	if !strings.HasPrefix(text, "---") {
		return meta, text
	}
	end := strings.Index(text[3:], "\n---")
	if end < 0 {
		return meta, text
	}
	for _, line := range strings.Split(text[3:3+end], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return meta, strings.TrimSpace(text[3+end+4:])
}

func listValue(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	var out []string
	if strings.HasPrefix(v, "[") && json.Unmarshal([]byte(v), &out) == nil {
		return out
	}
	for _, p := range strings.Split(strings.Trim(v, "[]"), ",") {
		if p = strings.Trim(strings.TrimSpace(p), `"'`); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Check runs one rule file against an edit.
func (a *Advisor) Check(ctx context.Context, r Rule, ev core.Event) ([]Claim, error) {
	start := time.Now()
	rep, err := a.model.Complete(ctx, model.Request{Advisor: "rules/" + r.Name, Prompt: Prompt(r, ev), Model: r.Model})
	c := audit.Call{Rule: r.Name, RuleText: r.Text, Response: rep.Text, Millis: time.Since(start).Milliseconds(),
		Model: rep.Model, InTokens: rep.InTokens, OutTokens: rep.OutTokens, CostUSD: rep.CostUSD}
	var found []Claim
	if err == nil {
		found, err = Parse(rep.Text)
	}
	if err != nil {
		c.Error = err.Error()
	}
	core.RecordCall(ctx, c)
	if err != nil {
		return nil, err
	}
	for i := range found {
		found[i].Rule = r.Name + "/" + found[i].Rule
	}
	return found, nil
}

// Rules returns every rule file that could apply somewhere in this scope chain.
func (a *Advisor) Rules() []Rule { return Load(a.root, ruleDirs(a.root, a.cfg)) }

func (a *Advisor) applicable(ev core.Event) []Rule {
	var out []Rule
	for _, r := range a.Rules() {
		if glob.Any(r.Paths, ev.File) {
			out = append(out, r)
		}
	}
	return out
}

func (a *Advisor) enforcement(r Rule) string {
	if r.Enforcement != "" {
		return r.Enforcement
	}
	return a.cfg.Rules.DefaultEnforcement
}

// Holds reports whether a required rule applies to this edit.
func (a *Advisor) Holds(ev core.Event) bool {
	if ev.Type != core.EventFileChanged || len(ev.Added) == 0 {
		return false
	}
	for _, r := range a.applicable(ev) {
		if a.enforcement(r) == core.Required {
			return true
		}
	}
	return false
}

// Review checks the diff against each applicable rule file in parallel.
func (a *Advisor) Review(ctx context.Context, ev core.Event) ([]core.Finding, error) {
	if ev.Type != core.EventFileChanged || len(ev.Added) == 0 {
		return nil, nil
	}
	applicable := a.applicable(ev)
	if n := a.cfg.Rules.MaxRulesPerEvent; n > 0 && len(applicable) > n {
		for _, r := range applicable[n:] {
			core.RecordCall(ctx, audit.Call{Rule: r.Name, Error: fmt.Sprintf("skipped: more than max_rules_per_event (%d) rules apply", n)})
		}
		applicable = applicable[:n]
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		out  []core.Finding
		errs []string
	)
	for _, r := range applicable {
		wg.Add(1)
		go func(r Rule) {
			defer wg.Done()
			found, err := a.Check(ctx, r, ev)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", r.Name, err))
				return
			}
			kept := Keep(found, ev, a.cfg.Rules.Threshold)
			for i := range kept {
				kept[i].Enforcement = a.enforcement(r)
			}
			if !core.Report(ctx, kept) {
				out = append(out, kept...)
			}
		}(r)
	}
	wg.Wait()
	if len(out) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return out, nil
}

const promptTemplate = `You are a narrow code reviewer enforcing ONE set of project rules. You see only a diff.

## Rules: %s
%s

## Diff of %s
` + "```diff\n%s```" + `

Report ONLY concrete violations of the rules above that are introduced by added (+) lines.
Ignore style opinions, anything the rules do not cover, and anything you are unsure about.
Judge each added line as it now stands, not how it differs from the removed (-) line. A line that uses what the rule
requires complies, even when that call is wrapped in other code.
Most diffs have no violations; an empty list is the normal answer.

Respond with ONLY a JSON array, no prose, no code fence. Each item:
{"rule": "<short rule id>", "evidence": "<one added line copied EXACTLY from the diff, without the leading +>",
 "message": "<what is wrong, one sentence>", "fix": "<the evidence line rewritten to comply: change only the part the rule forbids and keep the calls around it>", "confidence": <0.0-1.0>}
`

// Prompt renders the review prompt for one rule file and event.
func Prompt(r Rule, ev core.Event) string {
	return fmt.Sprintf(promptTemplate, r.Name, r.Body, ev.File, ev.Diff)
}

// Claim is one violation as the model reported it. Confidence and the fix stay inside this advisor: it decides
// what to pass on, and says the fix in the finding's text.
type Claim struct {
	Rule       string  `json:"rule"`
	Evidence   string  `json:"evidence"`
	Message    string  `json:"message"`
	Fix        string  `json:"fix"`
	Confidence float64 `json:"confidence"`
}

// Keep is what a rule check passes on: claims the model is sure enough of, quoting a line the edit added.
// The model's raw reply stays in the audit, so what it dropped can still be seen.
func Keep(found []Claim, ev core.Event, threshold float64) []core.Finding {
	var out []core.Finding
	for _, c := range found {
		if line, ok := core.QuotedLine(ev.Added, c.Evidence); ok && c.Confidence >= threshold {
			text := c.Message
			if c.Fix != "" {
				text += "\nfix: " + strings.TrimSpace(c.Fix)
			}
			out = append(out, core.Finding{Rule: c.Rule, Evidence: strings.TrimSpace(line.Text), Text: text})
		}
	}
	return out
}

// Parse extracts claims from a model response, tolerating prose around the array.
// A reply it can't read is an error: it must not look like a clean review.
func Parse(resp string) ([]Claim, error) {
	i, j := strings.Index(resp, "["), strings.LastIndex(resp, "]")
	if i < 0 || j < i {
		return nil, fmt.Errorf("unreadable reply: no JSON array in %.200q", resp)
	}
	var raw []Claim
	if err := json.Unmarshal([]byte(escapeTabs(resp[i:j+1])), &raw); err != nil {
		return nil, fmt.Errorf("unreadable reply: %w in %.200q", err, resp)
	}
	var out []Claim
	for _, r := range raw {
		if r.Rule != "" && strings.TrimSpace(r.Evidence) != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

// escapeTabs fixes raw tabs inside JSON strings. Models leave them in when they
// quote tab-indented code, and JSON doesn't allow them.
func escapeTabs(js string) string {
	var sb strings.Builder
	quoted := false
	for i := 0; i < len(js); i++ {
		switch c := js[i]; {
		case quoted && c == '\\' && i+1 < len(js):
			sb.WriteByte(c)
			i++
			sb.WriteByte(js[i])
		case quoted && c == '\t':
			sb.WriteString(`\t`)
		default:
			if c == '"' {
				quoted = !quoted
			}
			sb.WriteByte(c)
		}
	}
	return sb.String()
}
