package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// What twocents keeps of a session across restarts: its routing table. Each finding shown to the agent, so `reply`
// and `decline` can still reach the advisor that raised it and outcomes can still be told, and the advisors that
// were sent events from it. Nothing else of a session (what is running, what waits to be sent) outlives the server.

const (
	saveEvery  = 2 * time.Second
	sweepEvery = 10 * time.Minute
	evictAfter = time.Hour // a session idle this long leaves memory once saved; it is read back when it's next seen
)

// StateStore keeps sessions on disk under dir, one file per session, deleted keep after they were last saved.
type StateStore struct {
	dir  string
	keep time.Duration

	mu   sync.Mutex
	last map[string][32]byte // path -> hash of what was last written there
}

// OpenState returns a store under dir. keepDays 0 keeps sessions until they are swept by hand.
func OpenState(dir string, keepDays int) *StateStore {
	return &StateStore{dir: dir, keep: time.Duration(keepDays) * 24 * time.Hour, last: map[string][32]byte{}}
}

// savedSession is a session as written to disk.
type savedSession struct {
	ID       string         `json:"id"`
	Seen     time.Time      `json:"seen"`
	Heard    []string       `json:"heard,omitempty"` // advisor names
	Findings []savedFinding `json:"findings,omitempty"`
}

type savedFinding struct {
	Finding
	Outcome string `json:"outcome,omitempty"` // the last outcome written to the audit, so it isn't written again
}

func (st *StateStore) path(root, id string) string {
	h := sha256.Sum256([]byte(root))
	// Session ids come from the harness: keep only what is safe in a file name.
	safe := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, id)
	if safe == "" {
		safe = "default"
	}
	return filepath.Join(st.dir, hex.EncodeToString(h[:8]), safe+".json")
}

// load reads a saved session, or returns nil.
func (st *StateStore) load(root, id string) *savedSession {
	b, err := os.ReadFile(st.path(root, id))
	if err != nil {
		return nil
	}
	var s savedSession
	if json.Unmarshal(b, &s) != nil || s.ID != id {
		return nil
	}
	st.mu.Lock()
	st.last[st.path(root, id)] = sha256.Sum256(b)
	st.mu.Unlock()
	return &s
}

// save writes b for the session if it changed since the last write. It reports whether the file now holds b.
func (st *StateStore) save(root, id string, b []byte) bool {
	p, h := st.path(root, id), sha256.Sum256(b)
	st.mu.Lock()
	same := st.last[p] == h
	st.mu.Unlock()
	if same {
		return true
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return false
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return false
	}
	st.mu.Lock()
	st.last[p] = h
	st.mu.Unlock()
	return true
}

// sweep deletes sessions not saved within keep, and folders left empty.
func (st *StateStore) sweep() {
	if st.keep <= 0 {
		return
	}
	cutoff := time.Now().Add(-st.keep)
	dirs, _ := os.ReadDir(st.dir)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		pd := filepath.Join(st.dir, d.Name())
		files, _ := os.ReadDir(pd)
		left := len(files)
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.ModTime().Before(cutoff) {
				p := filepath.Join(pd, f.Name())
				if os.Remove(p) == nil {
					left--
					st.mu.Lock()
					delete(st.last, p)
					st.mu.Unlock()
				}
			}
		}
		if left == 0 {
			os.Remove(pd)
		}
	}
}

// restore fills a new session from what was saved of it.
func (s *session) restore(saved *savedSession) {
	for _, sf := range saved.Findings {
		f := sf.Finding
		f.outcome = sf.Outcome
		s.findings[f.ID] = &f
	}
	for _, name := range saved.Heard {
		s.heardNames[name] = true
	}
}

// saved is what to write for s, or nil if there is nothing worth keeping. Called with Engine.mu held.
func (s *session) saved() []byte {
	if len(s.findings) == 0 && len(s.heard) == 0 && len(s.heardNames) == 0 {
		return nil
	}
	out := savedSession{ID: s.id, Seen: s.seen.Truncate(time.Hour)} // to the hour: an active session isn't rewritten for it
	names := map[string]bool{}
	for a := range s.heard {
		names[a.Name()] = true
	}
	for n := range s.heardNames {
		names[n] = true
	}
	for n := range names {
		out.Heard = append(out.Heard, n)
	}
	for _, f := range s.findings {
		out.Findings = append(out.Findings, savedFinding{Finding: *f, Outcome: f.outcome})
	}
	sortSaved(&out)
	b, _ := json.Marshal(out)
	return b
}

// sortSaved orders a saved session so the same state always writes the same bytes.
func sortSaved(s *savedSession) {
	sort.Strings(s.Heard)
	sort.Slice(s.Findings, func(i, j int) bool { return s.Findings[i].ID < s.Findings[j].ID })
}

// knows reports whether a was sent events from s, in this server or, by name, before a restart.
func (s *session) knows(a Advisor) bool {
	return s.heard[a] || s.heardNames[a.Name()]
}

// KeepState saves sessions to st as they change, drops idle ones from memory once saved, and sweeps old ones from
// disk. It returns at once; call SaveState before exiting.
func (e *Engine) KeepState(st *StateStore) {
	e.useState(st)
	st.sweep()
	go func() {
		save, sweep := time.NewTicker(saveEvery), time.NewTicker(sweepEvery)
		for {
			select {
			case <-save.C:
				e.SaveState()
			case <-sweep.C:
				st.sweep()
			}
		}
	}()
}

func (e *Engine) useState(st *StateStore) {
	e.mu.Lock()
	e.state = st
	for _, p := range e.projects {
		p.store = st
	}
	e.mu.Unlock()
}

// SaveState writes every session that changed, and lets go of the ones idle for evictAfter.
func (e *Engine) SaveState() {
	e.mu.Lock()
	st := e.state
	if st == nil {
		e.mu.Unlock()
		return
	}
	type item struct {
		p    *project
		s    *session
		data []byte
	}
	var todo []item
	for _, p := range e.projects {
		for _, s := range p.sessions {
			if b := s.saved(); b != nil {
				todo = append(todo, item{p, s, b})
			} else if time.Since(s.seen) > evictAfter && s.inflight == 0 && len(s.outbox) == 0 {
				delete(p.sessions, s.id) // nothing to keep
			}
		}
	}
	e.mu.Unlock()
	for _, it := range todo {
		ok := st.save(it.p.root, it.s.id, it.data)
		e.mu.Lock()
		s := it.s
		if ok && it.p.sessions[s.id] == s && time.Since(s.seen) > evictAfter && s.inflight == 0 && len(s.outbox) == 0 &&
			bytes.Equal(s.saved(), it.data) {
			delete(it.p.sessions, s.id)
		}
		e.mu.Unlock()
	}
}
