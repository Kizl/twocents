package pkgmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
)

// LockFile lives in a scope dir: the repo's .skill-issue/ (committed, so every
// teammate runs identical advisors) or the user's ~/.skill-issue/.
const LockFile = "advisors.lock"

// Lock pins every packaged advisor in a repo.
type Lock struct {
	Version  int                  `json:"lockfileVersion"`
	Registry string               `json:"registry,omitempty"`
	Advisors map[string]LockEntry `json:"advisors"`
}

// LockEntry is one advisor at an exact version.
type LockEntry struct {
	Server       string   `json:"server"` // registry name, e.g. io.github.acme/pattern-shift
	Version      string   `json:"version"`
	RegistryType string   `json:"registryType"`
	Identifier   string   `json:"identifier"`
	Integrity    string   `json:"integrity,omitempty"` // sha256-<hex> (mcpb) or npm SRI; empty if the type gives none
	Args         []string `json:"args,omitempty"`      // launch arguments published in server.json
	Events       []string `json:"events"`              // subscriptions declared by this version
}

// ReadLock loads the lockfile in a scope dir; a missing file is an empty lock.
func ReadLock(dir string) (*Lock, error) {
	l := &Lock{Version: 1, Advisors: map[string]LockEntry{}}
	b, err := os.ReadFile(filepath.Join(dir, LockFile))
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, err
	}
	if l.Advisors == nil {
		l.Advisors = map[string]LockEntry{}
	}
	return l, nil
}

// Write saves the lockfile with stable ordering for clean diffs.
func (l *Lock) Write(dir string) error {
	for name, e := range l.Advisors {
		sort.Strings(e.Events)
		l.Advisors[name] = e
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(dir, LockFile)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
