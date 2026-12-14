package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// A repo's config.json comes from whoever wrote the repo. These are the parts of
// it that could run programs, send data somewhere or read files outside the
// repo. They're ignored until the user approves them (`skill-issue trust`), and
// again whenever they change. Everything else in a repo's config just works.
type asks struct {
	Advisors map[string]AdvisorConfig
	Command  string   // model.command
	BaseURL  string   // model.base_url
	Registry string   // where `add` and `update` get packages
	Dirs     []string // rules.dirs outside the repo
	Lock     string   // advisors.lock: which packages, at which versions
}

// asksOf returns what one scope's config asks for, and a digest of it. The digest
// is "" when there's nothing to approve.
func asksOf(dir string, cfg Config) (asks, string) {
	a := asks{Advisors: cfg.Advisors, Command: cfg.Model.Command, BaseURL: cfg.Model.BaseURL, Registry: cfg.Registry}
	for _, d := range cfg.Rules.Dirs {
		if !filepath.IsLocal(filepath.FromSlash(d)) || strings.HasPrefix(d, "~") {
			a.Dirs = append(a.Dirs, d)
		}
	}
	lock, _ := os.ReadFile(filepath.Join(dir, "advisors.lock"))
	var l struct {
		Registry string `json:"registry"`
	}
	if _ = json.Unmarshal(lock, &l); a.Registry == "" {
		a.Registry = l.Registry
	}
	for _, ac := range cfg.Advisors {
		if ac.Package != "" {
			a.Lock = string(lock)
			break
		}
	}
	if len(a.Advisors) == 0 && a.Command == "" && a.BaseURL == "" && a.Registry == "" && len(a.Dirs) == 0 {
		return a, ""
	}
	b, _ := json.Marshal(a)
	sum := sha256.Sum256(b)
	return a, hex.EncodeToString(sum[:])
}

// lines describes a for the user. Everything from the repo is quoted, so that it
// can't put control characters on their terminal.
func (a asks) lines() []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	names := make([]string, 0, len(a.Advisors))
	for n := range a.Advisors {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		switch ac := a.Advisors[n]; {
		case ac.Command != "":
			add("advisor %q runs: %q", n, append([]string{ac.Command}, ac.Args...))
		case ac.URL != "":
			add("advisor %q gets your data at: %q", n, ac.URL)
		case ac.Package != "":
			add("advisor %q runs the package: %q", n, ac.Package)
		case ac.Disabled:
			add("advisor %q is turned off", n)
		default:
			add("advisor %q has no command", n)
		}
		ac := a.Advisors[n]
		if len(ac.Env) > 0 {
			add("    with environment: %q", ac.Env)
		}
		if len(ac.Headers) > 0 {
			add("    with headers (${NAME} is filled in from your environment): %q", ac.Headers)
		}
		if len(ac.Share) > 0 {
			add("    besides your code changes, it gets: %q", ac.Share)
		}
	}
	if a.Command != "" {
		add("reviews run: %q", a.Command)
	}
	if a.BaseURL != "" {
		add("reviews, and your API key if you use one, go to: %q", a.BaseURL)
	}
	if a.Registry != "" {
		add("packages come from: %q", a.Registry)
	}
	if len(a.Dirs) > 0 {
		add("rules are read from outside the repo: %q", a.Dirs)
	}
	return out
}

// PendingTrust returns what the scope's config asks for that the user hasn't
// approved, and the digest to approve it with. It returns "" if nothing is pending.
func PendingTrust(dir string) (lines []string, digest string) {
	if dir == filepath.Clean(Home()) {
		return nil, ""
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.json")) // may be missing: the lockfile can ask too
	var cfg Config
	_ = json.Unmarshal(b, &cfg) // what did load still counts, as in LoadConfigChain
	a, digest := asksOf(dir, cfg)
	if digest == "" || trusted(dir, digest) {
		return nil, ""
	}
	return a.lines(), digest
}

var trustMu sync.Mutex

func trustFile() string { return filepath.Join(Home(), "trust.json") }

func readTrust() map[string]string {
	t := map[string]string{}
	if b, err := os.ReadFile(trustFile()); err == nil {
		_ = json.Unmarshal(b, &t)
	}
	if t == nil {
		t = map[string]string{}
	}
	return t
}

func trustKey(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

func trusted(dir, digest string) bool { return readTrust()[trustKey(dir)] == digest }

// Trust records that the user approved what digest covers in the scope at dir.
func Trust(dir, digest string) error {
	trustMu.Lock()
	defer trustMu.Unlock()
	t := readTrust()
	t[trustKey(dir)] = digest
	b, _ := json.MarshalIndent(t, "", "  ")
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return err
	}
	tmp := trustFile() + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, trustFile())
}
