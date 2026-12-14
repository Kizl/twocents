package core

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Agents also write files with shell commands, which a harness reports without
// saying what changed. In a git checkout, the engine finds out by comparing the
// files git calls changed with how they looked the last time it checked.

const (
	scanTimeout     = 2 * time.Second  // after a shell command, while the agent waits
	stopScanTimeout = 10 * time.Second // at the end of a turn
	maxShellFiles   = 40               // more than this from one command is generated or copied, not written
	maxShellBytes   = 512 << 10
	maxBaseline     = 1000
	busyFor         = 10 * time.Minute // a session that has been quiet this long isn't working
)

// stamp tells whether a file was touched, without reading it.
type stamp struct{ mtime, size int64 }

// worktree is what the last scan saw. Guarded by project.scanMu.
type worktree struct {
	known bool
	slow  bool             // git took too long here: check only when a turn ends
	at    time.Time        // when the scan started
	head  string           // commit, or "" before the first one
	dirty map[string]stamp // files that differ from head
}

// Files a command writes that nobody wrote, or that may hold secrets.
var notWritten = []string{"package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "bun.lock", "Cargo.lock",
	"poetry.lock", "uv.lock", "Pipfile.lock", "composer.lock", "Gemfile.lock", "go.sum", "*.min.js", "*.min.css", "*.map", "*.svg",
	".env", ".env.*", "*.pem", "*.key"}

func writable(rel string) bool {
	for _, pat := range notWritten {
		if ok, _ := path.Match(pat, path.Base(rel)); ok {
			return false
		}
	}
	return !internalPath(rel)
}

func internalPath(rel string) bool {
	return strings.HasPrefix(rel, ".git/") || strings.HasPrefix(rel, ".skill-issue/") || strings.Contains(rel, "/.skill-issue/")
}

func git(ctx context.Context, root string, args ...string) (string, error) {
	// No optional locks: the agent may be running git at the same time. No
	// fsmonitor: it's a command, and it can be set in a repo's own git config.
	out, err := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", root}, args...)...).Output()
	return string(out), err
}

// look asks git what differs from HEAD.
func look(ctx context.Context, root string) (worktree, error) {
	w := worktree{known: true, at: time.Now(), dirty: map[string]stamp{}}
	if out, err := git(ctx, root, "rev-parse", "-q", "--verify", "HEAD"); err == nil {
		w.head = strings.TrimSpace(out)
	}
	out, err := git(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return w, err
	}
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		if len(entries[i]) < 4 {
			continue
		}
		state, rel := entries[i][:2], entries[i][3:]
		if strings.ContainsAny(state, "RC") {
			i++ // the name it had before
		}
		if st, err := os.Lstat(filepath.Join(root, rel)); err == nil && st.Mode().IsRegular() {
			w.dirty[rel] = stamp{st.ModTime().UnixNano(), st.Size()}
		}
	}
	return w, nil
}

// readText returns a file's content if a person could have written it.
func readText(root, rel string) (string, bool) {
	abs := filepath.Join(root, rel)
	if st, err := os.Lstat(abs); err != nil || !st.Mode().IsRegular() || st.Size() > maxShellBytes {
		return "", false
	}
	b, err := os.ReadFile(abs)
	if err != nil || bytes.IndexByte(b, 0) >= 0 {
		return "", false
	}
	return string(b), true
}

func isCheckout(root string) bool {
	_, err := os.Stat(filepath.Join(root, ".git")) // a file in a linked worktree
	return err == nil
}

// Baseline notes how the working tree looks before the agent starts on a
// request, so what the user had changed by then isn't taken for the agent's work.
func (e *Engine) Baseline(root, sessionID string) {
	if !isCheckout(root) {
		return
	}
	p := e.project(root)
	p.scanMu.Lock()
	defer p.scanMu.Unlock()
	if p.tree.known && e.othersWorking(p, sessionID) {
		return // their unscanned changes would be lost
	}
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	w, err := look(ctx, root)
	if err != nil {
		e.logger.Printf("%s: can't tell what shell commands change: %v", filepath.Base(root), err)
		p.tree = worktree{slow: ctx.Err() != nil}
		return
	}
	e.settleOn(p, w, nil)
}

func (e *Engine) othersWorking(p *project, sessionID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, s := range p.sessions {
		if id != sessionID && s.busy && time.Since(s.at) < busyFor {
			return true
		}
	}
	return false
}

// settleOn makes w the state later scans compare with. reviewed files already
// have the snapshot their review used; one that changed since must keep it.
func (e *Engine) settleOn(p *project, w worktree, reviewed map[string]bool) {
	e.mu.Lock()
	var stale []string
	for rel := range p.snapshots {
		_, was := p.tree.dirty[rel]
		if _, is := w.dirty[rel]; !is && (was || w.head != p.tree.head) {
			stale = append(stale, rel) // committed, reverted, or replaced by a checkout
		}
	}
	e.mu.Unlock()
	for rel, st := range w.dirty {
		if p.tree.dirty[rel] != st && !reviewed[rel] && len(stale) < maxBaseline && writable(rel) {
			stale = append(stale, rel)
		}
	}
	for _, rel := range stale {
		text, ok := readText(p.root, rel)
		e.mu.Lock()
		if ok {
			p.snapshots[rel] = text
		} else {
			delete(p.snapshots, rel)
		}
		e.mu.Unlock()
	}
	p.tree = w
}

// ShellRan finds the files a shell command changed and has them reviewed like any
// other edit. last is true when the turn is ending, which also catches what
// failed and background commands wrote.
func (e *Engine) ShellRan(root, sessionID string, last bool) {
	if !isCheckout(root) {
		return
	}
	p := e.project(root)
	p.scanMu.Lock()
	defer p.scanMu.Unlock()
	timeout := scanTimeout
	if last {
		timeout = stopScanTimeout
	} else if p.tree.slow {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	w, err := look(ctx, root)
	if err != nil {
		e.logger.Printf("%s: can't tell what shell commands changed: %v", filepath.Base(root), err)
		p.tree.slow = p.tree.slow || ctx.Err() != nil
		return
	}
	w.slow = p.tree.slow
	reviewed := map[string]bool{}
	if p.tree.known { // otherwise there is nothing to compare with yet
		base := map[string]string{} // file -> the commit to compare with
		for rel, st := range w.dirty {
			if p.tree.dirty[rel] != st {
				base[rel] = "HEAD"
			}
		}
		if w.head != p.tree.head {
			for rel, rev := range committed(ctx, root, p.tree, w.head) {
				if _, ok := base[rel]; !ok || rev != "HEAD" {
					base[rel] = rev
				}
			}
		}
		var changed []string
		for rel := range base {
			if _, ok := readText(root, rel); ok && writable(rel) {
				changed = append(changed, rel)
			}
		}
		sort.Strings(changed)
		if len(changed) > maxShellFiles {
			e.logger.Printf("%s: one command changed %d files; too many to have been written by hand, so not reviewed", filepath.Base(root), len(changed))
			changed = nil
		}
		for _, rel := range changed {
			e.fileChanged(root, sessionID, rel, base[rel], "shell")
			reviewed[rel] = true
		}
	}
	e.settleOn(p, w, reviewed)
}

// committed returns the files in commits written since the last scan, each with
// the revision to compare it with. A command can write a file and commit it at
// once. Commits that were only fetched, checked out, rebased or picked keep their
// older author date, so they don't count.
func committed(ctx context.Context, root string, before worktree, head string) map[string]string {
	args := []string{"log", "--no-merges", "--reverse", "--max-count=50", "--format=%H %at", head}
	if before.head != "" {
		args = append(args, "^"+before.head)
	}
	out, err := git(ctx, root, args...)
	if err != nil {
		return nil
	}
	files := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		hash, at, _ := strings.Cut(line, " ")
		if sec, err := strconv.ParseInt(at, 10, 64); err != nil || sec < before.at.Unix() {
			continue
		}
		names, err := git(ctx, root, "show", "--format=", "--name-only", "-z", hash)
		if err != nil {
			continue
		}
		for _, rel := range strings.Split(strings.Trim(names, "\x00\n"), "\x00") {
			if _, ok := files[rel]; !ok && rel != "" {
				files[rel] = hash + "^"
			}
		}
	}
	return files
}
