// Command skill-issue-pattern-shift is an advisor for codebases in the middle of
// moving from one pattern to another. Existing code mostly shows the old
// pattern, so an agent that learns from the code will copy it. This advisor
// knows the direction of travel.
//
// Shifts are declared in <repo>/.skill-issue/shifts/*.md:
//
//	---
//	name: http-client
//	from: the legacy get_json/post_json helpers in app/http_legacy.py
//	to: app.http.Client
//	canonical: app/billing.py
//	why: Client adds retries, timeouts and auth headers (ADR-014)
//	paths: ["app/**/*.py"]
//	exclude: ["app/http_legacy.py"]
//	detect: ["from app\\.http_legacy import", "\\bget_json\\(", "\\bpost_json\\("]
//	triggers: ["http", "api", "fetch", "endpoint", "request"]
//	enforcement: required
//	---
//	Optional guidance shown to the agent.
//
// Policy: new code must use the new pattern; existing code is not touched
// unless the user asks. Only added lines are ever flagged.
//
//	skill-issue-pattern-shift              serve as an MCP advisor on stdio
//	skill-issue-pattern-shift progress .   count remaining old-pattern sites
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/skill-issue/skill-issue/internal/glob"
	"github.com/skill-issue/skill-issue/pkg/advisorsdk"
)

type shift struct {
	Base                                                  string // package dir (repo-relative) for nested scopes; "" at the root
	Name, From, To, Canonical, Why, Enforcement, Guidance string
	Paths, Exclude                                        []string
	Detect                                                []*regexp.Regexp
	Triggers                                              []*regexp.Regexp
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "progress" {
		root := "."
		if len(os.Args) > 2 {
			root = os.Args[2]
		}
		progress(root)
		return
	}
	advisorsdk.Advisor{
		Name:        "pattern-shift",
		Version:     "0.2.0",
		Description: "Knows which code patterns this repo is migrating away from, and steers new code to the new pattern.",
		Events:      []string{advisorsdk.TaskStarted, advisorsdk.FileChanged, advisorsdk.ContextShared, advisorsdk.Consult},
		Review:      review,
	}.Main()
}

func review(_ context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
	shifts, err := loadFor(ev.Project, ev.File)
	if err != nil {
		return nil, err
	}
	var out []advisorsdk.Advice
	for _, s := range shifts {
		switch ev.Type {
		case advisorsdk.Consult:
			if s.relevantTo(ev.Question) {
				out = append(out, advisorsdk.Advice{
					Kind: advisorsdk.Answer, Rule: s.Name, Ref: s.Canonical, Confidence: 0.9,
					Message: fmt.Sprintf("Yes: this codebase is migrating from %s to %s. New code should use %s "+
						"(reference: %s); existing code is migrated only when someone asks.%s", s.From, s.To, s.To, s.Canonical, why(s)),
				})
			}
		case advisorsdk.TaskStarted, advisorsdk.ContextShared:
			text := ev.Prompt
			if ev.Type == advisorsdk.ContextShared {
				text = ev.Context
			}
			if s.relevantTo(text) {
				out = append(out, advisorsdk.Advice{
					Kind: advisorsdk.Suggestion, Rule: s.Name, Ref: s.Canonical, Confidence: 0.9,
					Message: fmt.Sprintf("This codebase is migrating from %s to %s. Most existing code still uses the old "+
						"pattern, so don't copy it: new code should use %s.%s", s.From, s.To, s.To, why(s)),
					Fix: strings.TrimSpace(fmt.Sprintf("Follow %s as the reference. %s", s.Canonical, s.Guidance)),
				})
			}
		case advisorsdk.FileChanged:
			if !s.inScope(ev.File) {
				continue
			}
			for _, l := range ev.Added {
				if strings.Contains(l.Text, "skill-issue: allow") || !s.matches(l.Text) {
					continue
				}
				out = append(out, advisorsdk.Advice{
					Kind: advisorsdk.Violation, Rule: s.Name, Evidence: strings.TrimSpace(l.Text), Ref: s.Canonical,
					Confidence: 0.95, Enforcement: s.Enforcement,
					Message: fmt.Sprintf("new code uses %s, which this codebase is migrating away from", s.From),
					Fix:     fmt.Sprintf("use %s instead (see %s)", s.To, s.Canonical),
				})
			}
		}
	}
	return out, nil
}

func why(s shift) string {
	if s.Why == "" {
		return ""
	}
	return " Why: " + s.Why + "."
}

func (s shift) relevantTo(prompt string) bool {
	p := strings.ToLower(prompt)
	for _, t := range s.Triggers {
		if t.MatchString(p) {
			return true
		}
	}
	for _, tok := range strings.Fields(p) { // the request names a file in scope
		tok = strings.Trim(tok, "`'\".,:;()")
		if strings.Contains(tok, "/") && s.inScope(tok) {
			return true
		}
	}
	return false
}

func (s shift) inScope(rel string) bool {
	if s.Base != "" { // nested shifts only apply inside their package, with package-relative globs
		if !strings.HasPrefix(rel, s.Base+"/") {
			return false
		}
		rel = strings.TrimPrefix(rel, s.Base+"/")
	}
	return (len(s.Paths) == 0 || glob.Any(s.Paths, rel)) && !glob.Any(s.Exclude, rel)
}

// loadFor reads shifts from the repo root and from every nested .skill-issue/
// on the way to file (monorepo packages can declare their own migrations).
func loadFor(root, file string) ([]shift, error) {
	out, err := load(root, "")
	if err != nil || file == "" {
		return out, err
	}
	parts := strings.Split(file, "/")
	for i := 1; i < len(parts); i++ {
		base := strings.Join(parts[:i], "/")
		nested, err := load(filepath.Join(root, filepath.FromSlash(base)), base)
		if err != nil {
			return nil, err
		}
		out = append(out, nested...)
	}
	return out, nil
}

func (s shift) matches(line string) bool {
	for _, d := range s.Detect {
		if d.MatchString(line) {
			return true
		}
	}
	return false
}

// load reads the shifts declared in dir/.skill-issue/shifts. base is dir
// relative to the repo root ("" for the root itself).
func load(dir, base string) ([]shift, error) {
	files, _ := filepath.Glob(filepath.Join(dir, ".skill-issue", "shifts", "*.md"))
	sort.Strings(files)
	var out []shift
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		meta, body := frontmatter(string(b))
		canonical := meta["canonical"]
		if base != "" && canonical != "" {
			canonical = base + "/" + canonical // package-relative → repo-relative
		}
		s := shift{Base: base, Name: meta["name"], From: meta["from"], To: meta["to"], Canonical: canonical,
			Why: meta["why"], Enforcement: meta["enforcement"], Guidance: body,
			Paths: list(meta["paths"]), Exclude: list(meta["exclude"])}
		if s.Name == "" {
			s.Name = strings.TrimSuffix(filepath.Base(f), ".md")
		}
		for _, d := range list(meta["detect"]) {
			re, err := regexp.Compile(d)
			if err != nil {
				return nil, fmt.Errorf("%s: bad detect pattern %q: %w", f, d, err)
			}
			s.Detect = append(s.Detect, re)
		}
		for _, t := range list(meta["triggers"]) {
			s.Triggers = append(s.Triggers, regexp.MustCompile(`\b`+regexp.QuoteMeta(strings.ToLower(t))+`\b`))
		}
		out = append(out, s)
	}
	return out, nil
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
		if k, v, ok := strings.Cut(line, ":"); ok {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return meta, strings.TrimSpace(text[3+end+4:])
}

func list(v string) []string {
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

func progress(root string) {
	root, _ = filepath.Abs(root)
	shifts, err := load(root, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(shifts) == 0 {
		fmt.Println("no shifts declared in .skill-issue/shifts/")
		return
	}
	for _, s := range shifts {
		sites, files := 0, 0
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == ".git" || rel == ".skill-issue" || rel == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !s.inScope(rel) {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			n := 0
			for _, line := range strings.Split(string(b), "\n") {
				if s.matches(line) && !strings.Contains(line, "skill-issue: allow") {
					n++
				}
			}
			if n > 0 {
				sites, files = sites+n, files+1
			}
			return nil
		})
		fmt.Printf("%s: %d old-pattern site(s) remaining in %d file(s)  (%s → %s)\n", s.Name, sites, files, s.From, s.To)
	}
}
