package audit

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Verdicts a person can give.
const (
	Right  = "right"  // the finding was a real problem
	Wrong  = "wrong"  // a false alarm
	Missed = "missed" // a line the reviewer should have flagged and didn't
)

// Label is a person's verdict. It carries the code it was given on, so it
// outlives the daily records and can be replayed as an eval case.
type Label struct {
	Time     time.Time `json:"time"`
	Finding  string    `json:"finding,omitempty"`
	Event    string    `json:"event"`
	Project  string    `json:"project"`
	Advisor  string    `json:"advisor"`
	Rule     string    `json:"rule"`
	File     string    `json:"file"`
	Diff     string    `json:"diff"`
	Evidence string    `json:"evidence"`
	Verdict  string    `json:"verdict"`
	Note     string    `json:"note,omitempty"`
}

func labelsPath(dir string) string { return filepath.Join(dir, "labels.jsonl") }

// AddLabel appends a label. Labelling again replaces the earlier verdict.
func AddLabel(dir string, l Label) error {
	l.Time = time.Now()
	return appendLine(labelsPath(dir), l)
}

// Labels returns every label, oldest first.
func Labels(dir string) ([]Label, error) {
	var out []Label
	err := readLines(labelsPath(dir), func(b []byte) error {
		var l Label
		if err := json.Unmarshal(b, &l); err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

// Latest keeps only the last verdict on each (event, rule file, line).
func Latest(labels []Label) []Label {
	at := map[string]int{}
	var out []Label
	for _, l := range labels {
		k := l.Event + "|" + l.Advisor + "|" + RuleFile(l.Rule) + "|" + l.Evidence
		if i, ok := at[k]; ok {
			out[i] = l
			continue
		}
		at[k] = len(out)
		out = append(out, l)
	}
	return out
}

// RuleFile is the rule file a finding came from: "logic-io/no-clock" → "logic-io".
func RuleFile(rule string) string {
	name, _, _ := strings.Cut(rule, "/")
	return name
}

// Case is one eval case for a rule file: a diff, and which added lines must or
// must not be flagged. Cases can be exported from labels or written by hand.
type Case struct {
	ID   string   `json:"id"`
	Rule string   `json:"rule"`
	File string   `json:"file"`
	Diff string   `json:"diff"`
	Flag []AnyOf  `json:"flag,omitempty"` // problems that must be flagged
	Pass []string `json:"pass,omitempty"` // lines that must not be; ["*"] = every line not in Flag
	Note string   `json:"note,omitempty"`
}

// AnyOf is one problem, named by the line that shows it. When several lines show
// the same problem, flagging any of them counts. In JSON: "line" or ["line", "line"].
type AnyOf []string

func (a AnyOf) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]string(a))
}

func (a *AnyOf) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = AnyOf{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

// Cases turns labels on built-in rules into eval cases, one per reviewed diff
// and rule file.
func Cases(labels []Label) []Case {
	at := map[string]int{}
	var out []Case
	for _, l := range Latest(labels) {
		if l.Advisor != "rules" || l.Diff == "" {
			continue
		}
		k := l.Event + "-" + RuleFile(l.Rule)
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, Case{ID: k, Rule: RuleFile(l.Rule), File: l.File, Diff: l.Diff})
		}
		if l.Verdict == Wrong {
			out[i].Pass = append(out[i].Pass, l.Evidence)
		} else {
			out[i].Flag = append(out[i].Flag, AnyOf{l.Evidence})
		}
		if l.Note != "" {
			out[i].Note = strings.TrimPrefix(out[i].Note+"; "+l.Note, "; ")
		}
	}
	return out
}

// ReadCases loads a JSON Lines file of eval cases.
func ReadCases(path string) ([]Case, error) {
	var out []Case
	err := readLines(path, func(b []byte) error {
		var c Case
		if err := json.Unmarshal(b, &c); err != nil {
			return err
		}
		if c.Rule == "" || c.File == "" || c.Diff == "" || len(c.Flag)+len(c.Pass) == 0 {
			return fmt.Errorf("case %q needs rule, file, diff, and flag or pass", c.ID)
		}
		out = append(out, c)
		return nil
	})
	if err == nil && len(out) == 0 {
		err = fmt.Errorf("%s has no cases", path)
	}
	return out, err
}
