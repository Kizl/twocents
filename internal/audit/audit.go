// Package audit keeps a permanent local record of what advisors saw, said and
// changed: every reviewed edit, each reviewer's raw answer, every finding
// (including the ones the engine dropped, and why), the exact text the agent was
// shown, and what happened to the code afterwards.
//
// Records are JSON Lines, one file per day, under <home>/audit/. They contain
// source code, so the files are readable only by their owner and never leave
// the machine.
package audit

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Record types, in the order they happen.
const (
	TEvent    = "event"    // something advisors could review: an edit, a task, a question
	TReview   = "review"   // one advisor's review of an event
	TFinding  = "finding"  // one finding from a review, and whether it was kept
	TDelivery = "delivery" // steering text shown to the agent
	TOutcome  = "outcome"  // what happened to a finding's line
)

// Decisions on a finding.
const Kept = "kept" // anything else is the reason it was dropped

// Outcomes of a finding. The last one recorded wins.
const (
	Fixed    = "fixed"    // the line is gone from the file after the agent was told
	Declined = "declined" // the agent turned it down with the decline tool; its reason is in Text
	Ignored  = "ignored"  // the agent finished its turn and the line is still there
	Nearby   = "nearby"   // the line is unchanged, but the agent edited right next to it: a person has to judge
	Reopened = "reopened" // the line came back
	Stale    = "stale"    // the line was gone before the agent was told
)

// Record is one line of the audit log. Which fields are set depends on Type.
type Record struct {
	Type    string    `json:"t"`
	Time    time.Time `json:"time"`
	Project string    `json:"project"`
	Session string    `json:"session,omitempty"`
	Event   string    `json:"event,omitempty"` // event id; on an outcome, the edit that caused it

	// event
	Kind     string   `json:"kind,omitempty"` // event type; on a finding, its kind
	File     string   `json:"file,omitempty"`
	Diff     string   `json:"diff,omitempty"` // on an outcome: a change made outside the edit tools
	Text     string   `json:"text,omitempty"` // prompt, question or context; on a delivery, what the agent saw; on a decline, its reason
	Advisors []string `json:"advisors,omitempty"`

	// review
	Advisor string `json:"advisor,omitempty"`
	Millis  int64  `json:"ms,omitempty"`
	Error   string `json:"error,omitempty"`
	Calls   []Call `json:"calls,omitempty"`
	// Debug is what an advisor in debug mode said about this review: why it spoke or kept quiet.
	Debug []string `json:"debug,omitempty"`

	// finding
	Finding     string `json:"finding,omitempty"` // finding id
	Rule        string `json:"rule,omitempty"`
	Line        int    `json:"line,omitempty"`
	Evidence    string `json:"evidence,omitempty"`
	Message     string `json:"message,omitempty"` // the finding's text
	Enforcement string `json:"enforcement,omitempty"`
	Decision    string `json:"decision,omitempty"`

	// delivery
	Via      string   `json:"via,omitempty"` // tool | stop | wake | prompt | consult; on an edit, shell if a command made it
	Findings []string `json:"findings,omitempty"`

	// outcome
	Outcome string `json:"outcome,omitempty"`
}

// Call is one model call made during a review.
type Call struct {
	Rule      string  `json:"rule"`
	RuleSHA   string  `json:"rule_sha,omitempty"` // the rule's exact text is in rules/<sha>.md
	Model     string  `json:"model,omitempty"`
	Millis    int64   `json:"ms,omitempty"`
	Response  string  `json:"response,omitempty"` // raw, before parsing
	Error     string  `json:"error,omitempty"`
	InTokens  int     `json:"in_tokens,omitempty"`
	OutTokens int     `json:"out_tokens,omitempty"`
	CostUSD   float64 `json:"cost_usd,omitempty"` // 0 = not reported

	RuleText string `json:"-"`
}

// Log appends records. A nil *Log discards them. Failures are logged once and
// never reach the caller: auditing must not break a session.
type Log struct {
	dir    string
	errlog *log.Logger
	mu     sync.Mutex
	failed bool
}

// Dir is where records are kept under a twocents home.
func Dir(home string) string { return filepath.Join(home, "audit") }

// Open returns a log writing under dir, after deleting daily files older than
// keepDays (0 = keep forever).
func Open(dir string, keepDays int, errlog *log.Logger) *Log {
	if keepDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -keepDays).Format(dayFormat)
		for _, f := range dayFiles(dir) {
			if day(f) < cutoff {
				os.Remove(f)
			}
		}
	}
	return &Log{dir: dir, errlog: errlog}
}

const dayFormat = "2006-01-02"

func day(path string) string { return strings.TrimSuffix(filepath.Base(path), ".jsonl") }

func dayFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "20??-??-??.jsonl"))
	sort.Strings(files)
	return files
}

// NewID returns a short random id for an event or finding.
func NewID() string {
	var b [4]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Write appends r, stamping its time.
func (l *Log) Write(r Record) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r.Time = time.Now()
	for i := range r.Calls {
		if c := &r.Calls[i]; c.RuleText != "" {
			sum := sha256.Sum256([]byte(c.RuleText))
			c.RuleSHA = hex.EncodeToString(sum[:6])
			p := filepath.Join(l.dir, "rules", c.RuleSHA+".md")
			if _, err := os.Stat(p); err != nil {
				os.MkdirAll(filepath.Dir(p), 0o700)
				l.check(os.WriteFile(p, []byte(c.RuleText), 0o600))
			}
		}
	}
	l.check(appendLine(filepath.Join(l.dir, r.Time.Format(dayFormat)+".jsonl"), r))
}

func (l *Log) check(err error) {
	if err != nil && !l.failed && l.errlog != nil {
		l.failed = true
		l.errlog.Printf("audit log: %v (records are being lost)", err)
	}
}

func appendLine(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func readLines(path string, each func([]byte) error) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for n := 1; sc.Scan(); n++ {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		if err := each(sc.Bytes()); err != nil {
			return fmt.Errorf("%s:%d: %w", path, n, err)
		}
	}
	return sc.Err()
}

// Read returns every record since t, oldest first, plus the number of lines
// that could not be read (e.g. one cut short by a crash).
func Read(dir string, since time.Time) (out []Record, bad int, err error) {
	for _, f := range dayFiles(dir) {
		if day(f) < since.Local().Format(dayFormat) {
			continue
		}
		if err := readLines(f, func(b []byte) error {
			var r Record
			if json.Unmarshal(b, &r) != nil {
				bad++
			} else if !r.Time.Before(since) {
				out = append(out, r)
			}
			return nil
		}); err != nil {
			return nil, bad, err
		}
	}
	return out, bad, nil
}

// RuleText returns a rule exactly as a past review used it.
func RuleText(dir, sha string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "rules", filepath.Base(sha)+".md"))
	return string(b)
}
