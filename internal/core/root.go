package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var rootCache sync.Map // abs dir -> root

// ResolveRoot finds the project root for dir:
//  1. the git toplevel, if dir is in a git checkout;
//  2. the Perforce client root, if p4 is installed and dir is inside the client;
//  3. the topmost ancestor containing a .skill-issue/ folder (for any other VCS);
//  4. dir itself.
//
// Results are cached, since every hook call resolves the root.
func ResolveRoot(dir string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if r, ok := rootCache.Load(abs); ok {
		return r.(string)
	}
	root := resolveRoot(abs)
	rootCache.Store(abs, root)
	return root
}

func resolveRoot(abs string) string {
	if out, err := exec.Command("git", "-C", abs, "rev-parse", "--show-toplevel").Output(); err == nil {
		if r := strings.TrimSpace(string(out)); r != "" {
			return r
		}
	}
	if r := p4ClientRoot(abs); r != "" {
		return r
	}
	if r := topmostMarker(abs); r != "" {
		return r
	}
	return abs
}

// p4ClientRoot asks Perforce for the client workspace root containing dir.
// It's skipped when p4 isn't installed, and bounded so a slow server can't
// stall a hook.
func p4ClientRoot(dir string) string {
	p4, err := exec.LookPath("p4")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p4, "-ztag", "-F", "%clientRoot%", "info")
	cmd.Dir = dir // p4 honors P4CONFIG files found from the working directory
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	if root == "" || root == "null" {
		return ""
	}
	if rel, err := filepath.Rel(root, dir); err != nil || strings.HasPrefix(rel, "..") {
		return "" // dir is outside this client
	}
	return filepath.Clean(root)
}

// topmostMarker returns the highest ancestor of dir with a .skill-issue/
// folder, ignoring the user's own state directory.
func topmostMarker(dir string) string {
	home := filepath.Clean(Home())
	found := ""
	for d := dir; ; d = filepath.Dir(d) {
		m := filepath.Join(d, ".skill-issue")
		if m != home {
			if st, err := os.Stat(m); err == nil && st.IsDir() {
				found = d
			}
		}
		if parent := filepath.Dir(d); parent == d {
			break
		}
	}
	return found
}

// ScopeChain lists the config scopes that apply to dir, lowest priority first:
// the user's Home(), then every .skill-issue/ folder from root down to dir.
// In a monorepo, an edit in services/billing/ picks up the repo's config and
// then services/billing/.skill-issue/ on top.
func ScopeChain(root, dir string) []string {
	chain := []string{filepath.Clean(Home())}
	home := chain[0]
	rel, err := filepath.Rel(root, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = "."
	}
	cur := root
	steps := []string{""}
	if rel != "." {
		steps = append(steps, strings.Split(filepath.ToSlash(rel), "/")...)
	}
	for i, step := range steps {
		if i > 0 {
			cur = filepath.Join(cur, step)
		}
		m := filepath.Join(cur, ".skill-issue")
		if m == home {
			continue
		}
		if st, err := os.Stat(m); err == nil && st.IsDir() {
			chain = append(chain, m)
		} else if i == 0 {
			chain = append(chain, m) // the root scope always exists conceptually
		}
	}
	return chain
}

// NearestScope returns the closest .skill-issue/ folder at or above dir,
// stopping at root (which is returned if none is closer).
func NearestScope(root, dir string) string {
	chain := ScopeChain(root, dir)
	return chain[len(chain)-1]
}
