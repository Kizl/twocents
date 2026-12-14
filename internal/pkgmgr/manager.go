package pkgmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Kizl/skill-issue/internal/advisor/external"
	"github.com/Kizl/skill-issue/internal/core"
)

// Manager adds, installs and updates packaged advisors for a repo.
type Manager struct {
	Registry   *Registry
	CacheDir   string // e.g. ~/.skill-issue/advisors
	Installers map[string]Installer
	// Probe starts an installed advisor and returns its declared events.
	// Defaults to an MCP handshake; tests may replace it.
	Probe func(in *Installed) ([]string, error)
	Out   io.Writer
}

// New returns a manager with the default installers and MCP probe.
func New(registryURL, cacheDir string, out io.Writer) *Manager {
	return &Manager{Registry: NewRegistry(registryURL), CacheDir: cacheDir,
		Installers: DefaultInstallers(), Probe: probeMCP, Out: out}
}

func probeMCP(in *Installed) ([]string, error) {
	a, err := external.New("probe", os.TempDir(), core.AdvisorConfig{Command: in.Command, Args: in.Args, Env: in.Env},
		log.New(io.Discard, "", 0))
	if err != nil {
		return nil, err
	}
	defer a.Close()
	return a.DeclaredEvents(), nil
}

func (m *Manager) printf(format string, args ...any) {
	if m.Out != nil {
		fmt.Fprintf(m.Out, format, args...)
	}
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// dirFor is the cache directory for one exact package.
func (m *Manager) dirFor(server, version, regType string) string {
	return filepath.Join(m.CacheDir, unsafeChars.ReplaceAllString(server, "_"), unsafeChars.ReplaceAllString(version, "_")+"-"+regType)
}

// choose picks the first package type we can install on this machine.
func (m *Manager) choose(s *Server) (Package, error) {
	var tried []string
	for _, t := range typeOrder {
		for _, p := range s.Packages {
			if p.RegistryType != t || (p.Transport.Type != "" && p.Transport.Type != "stdio") {
				continue
			}
			inst := m.Installers[t]
			if inst == nil {
				continue
			}
			if err := inst.Available(); err != nil {
				tried = append(tried, fmt.Sprintf("%s (needs tooling: %v)", t, err))
				continue
			}
			if p.Version == "" {
				p.Version = s.Version
			}
			return p, nil
		}
	}
	var types []string
	for _, p := range s.Packages {
		types = append(types, p.RegistryType)
	}
	return Package{}, fmt.Errorf("%s@%s: no installable stdio package (published: %v; unavailable: %v)", s.Name, s.Version, types, tried)
}

// ensure installs pkg into the cache unless it's already there, verifying
// integrity against want when the lockfile recorded one.
func (m *Manager) ensure(ctx context.Context, server string, pkg Package, want string) (*Installed, error) {
	dir := m.dirFor(server, pkg.Version, pkg.RegistryType)
	if in, err := readInstalled(dir); err == nil {
		if want != "" && in.Integrity != "" && in.Integrity != want {
			return nil, fmt.Errorf("%s@%s: cached copy has integrity %s, lockfile says %s", server, pkg.Version, in.Integrity, want)
		}
		return in, nil
	}
	inst := m.Installers[pkg.RegistryType]
	if inst == nil {
		return nil, fmt.Errorf("unsupported package type %q", pkg.RegistryType)
	}
	if err := inst.Available(); err != nil {
		return nil, fmt.Errorf("%s package needs tooling that isn't installed: %w", pkg.RegistryType, err)
	}
	tmp := dir + fmt.Sprintf(".tmp-%d", os.Getpid())
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return nil, err
	}
	m.printf("  installing %s@%s (%s %s)\n", server, pkg.Version, pkg.RegistryType, pkg.Identifier)
	in, err := inst.Install(ctx, pkg, tmp)
	if err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	if want != "" && in.Integrity != want {
		os.RemoveAll(tmp)
		return nil, fmt.Errorf("%s@%s: integrity %s does not match lockfile %s", server, pkg.Version, in.Integrity, want)
	}
	// Paths were computed inside tmp; rewrite them for the final location.
	fix := func(s string) string { return strings.ReplaceAll(s, tmp, dir) }
	in.Command = fix(in.Command)
	for i := range in.Args {
		in.Args[i] = fix(in.Args[i])
	}
	for k, v := range in.Env {
		in.Env[k] = fix(v)
	}
	if err := fixScripts(filepath.Join(tmp, "venv", "bin"), tmp, dir); err != nil {
		return nil, err
	}
	in.Server, in.Version, in.RegistryType, in.Identifier = server, pkg.Version, pkg.RegistryType, pkg.Identifier
	b, _ := json.MarshalIndent(in, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "install.json"), b, 0o644); err != nil {
		return nil, err
	}
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	return in, nil
}

// fixScripts points the scripts of a moved virtualenv at its new location: each
// one names its interpreter by absolute path. A missing bin is not an error.
func fixScripts(bin, from, to string) error {
	entries, _ := os.ReadDir(bin)
	for _, e := range entries {
		if !e.Type().IsRegular() { // python itself is a symlink
			continue
		}
		p := filepath.Join(bin, e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(b, []byte("#!")) || !bytes.Contains(b, []byte(from)) {
			continue
		}
		if err := os.WriteFile(p, bytes.ReplaceAll(b, []byte(from), []byte(to)), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func readInstalled(dir string) (*Installed, error) {
	b, err := os.ReadFile(filepath.Join(dir, "install.json"))
	if err != nil {
		return nil, err
	}
	var in Installed
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

// AddOptions configures `skill-issue add`.
type AddOptions struct {
	Name    string   // local advisor name; default: last path segment of the server name
	Version string   // default latest
	Policy  string   // update policy; default pin
	Share   []string // consent, e.g. ["prompt"]
}

// Add resolves a server from the registry, installs it, records its declared
// events in the lockfile, and adds it to .skill-issue/config.json.
func (m *Manager) Add(ctx context.Context, dir, server string, o AddOptions) (*LockEntry, error) {
	if err := validPolicy(o.Policy); err != nil {
		return nil, err
	}
	if o.Version == "" {
		o.Version = "latest"
	}
	if o.Name == "" {
		o.Name = baseName(server)
	}
	s, err := m.Registry.Get(ctx, server, o.Version)
	if err != nil {
		return nil, err
	}
	pkg, err := m.choose(s)
	if err != nil {
		return nil, err
	}
	in, err := m.ensure(ctx, s.Name, pkg, "")
	if err != nil {
		return nil, err
	}
	events, err := m.Probe(in)
	if err != nil {
		return nil, fmt.Errorf("%s installed but did not start as an advisor: %w", s.Name, err)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("%s is an MCP server but has no \"review\" tool, so it isn't a skill-issue advisor", s.Name)
	}
	entry := LockEntry{Server: s.Name, Version: pkg.Version, RegistryType: pkg.RegistryType,
		Identifier: pkg.Identifier, Integrity: in.Integrity, Args: packageArgs(pkg), Events: events}
	lock, err := ReadLock(dir)
	if err != nil {
		return nil, err
	}
	lock.Advisors[o.Name] = entry
	if m.Registry.BaseURL != DefaultRegistry {
		lock.Registry = m.Registry.BaseURL
	}
	if err := editConfig(dir, func(adv map[string]any) {
		e := map[string]any{"package": s.Name}
		if o.Policy != "" && o.Policy != PolicyPin {
			e["update"] = o.Policy
		}
		if len(o.Share) > 0 {
			e["share"] = o.Share
		}
		adv[o.Name] = e
	}); err != nil {
		return nil, err
	}
	if err := lock.Write(dir); err != nil {
		return nil, err
	}
	m.printf("added %s → %s@%s (%s)\n  subscribes to: %s\n", o.Name, s.Name, pkg.Version, pkg.RegistryType, describeEvents(events, o.Share))
	return &entry, nil
}

func describeEvents(events, share []string) string {
	var parts []string
	for _, e := range events {
		if (e == core.EventTaskStarted || e == core.EventTaskClarified) && !contains(share, "prompt") {
			parts = append(parts, e+" (off: you haven't shared prompts with it)")
		} else {
			parts = append(parts, e)
		}
	}
	return strings.Join(parts, ", ")
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// pkgFromLock rebuilds enough of a Package to reinstall without the registry.
func pkgFromLock(e LockEntry) Package {
	p := Package{RegistryType: e.RegistryType, Identifier: e.Identifier, Version: e.Version}
	if e.RegistryType == "mcpb" {
		p.FileSHA256 = strings.TrimPrefix(e.Integrity, "sha256-")
	}
	for _, a := range e.Args {
		p.PackageArguments = append(p.PackageArguments, Argument{Type: "positional", Value: a})
	}
	return p
}

// InstallAll installs every locked advisor (e.g. after cloning the repo).
// It needs only the lockfile and the package hosts, not the registry.
func (m *Manager) InstallAll(ctx context.Context, dir string) error {
	lock, err := ReadLock(dir)
	if err != nil {
		return err
	}
	var failed []string
	for _, name := range sortedKeys(lock.Advisors) {
		e := lock.Advisors[name]
		if _, err := m.ensure(ctx, e.Server, pkgFromLock(e), e.Integrity); err != nil {
			m.printf("  %s: %v\n", name, err)
			failed = append(failed, name)
		}
	}
	// A running server skipped advisors that weren't installed. Touching the
	// lockfile makes it load them.
	now := time.Now()
	os.Chtimes(filepath.Join(dir, LockFile), now, now)
	if len(failed) > 0 {
		return fmt.Errorf("failed to install: %s", strings.Join(failed, ", "))
	}
	m.printf("%d advisor(s) installed\n", len(lock.Advisors))
	return nil
}

// Status is one row of `skill-issue outdated`.
type Status struct {
	Name, Server, Current, Wanted, Latest, Policy string
}

// Outdated compares locked versions with the registry.
func (m *Manager) Outdated(ctx context.Context, dir string) ([]Status, error) {
	lock, err := ReadLock(dir)
	if err != nil {
		return nil, err
	}
	cfg := readScopeConfig(dir)
	var out []Status
	for _, name := range sortedKeys(lock.Advisors) {
		e := lock.Advisors[name]
		policy := cfg.Advisors[name].Update
		if policy == "" {
			policy = PolicyPin
		}
		versions, err := m.Registry.Versions(ctx, e.Server)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, Status{Name: name, Server: e.Server, Current: e.Version, Policy: policy,
			Wanted: Newest(e.Version, versions, policy), Latest: Newest(e.Version, versions, PolicyLatest)})
	}
	return out, nil
}

// UpdateOptions configures `skill-issue update`.
type UpdateOptions struct {
	Names  []string // empty = all
	Latest bool     // ignore the policy and take the newest stable version
	Yes    bool     // accept changes that need review (new subscriptions, major versions)
	Check  bool     // report only; never write
}

// Change is the outcome of updating one advisor.
type Change struct {
	Name, From, To string
	AddedEvents    []string
	RemovedEvents  []string
	MajorBump      bool
	NeedsReview    bool
	Applied        bool
	Err            error
}

// Update moves advisors to newer versions within their policy. Changes that
// widen what an advisor subscribes to, or cross a major version, are held
// until the user re-runs with Yes.
func (m *Manager) Update(ctx context.Context, dir string, o UpdateOptions) ([]Change, error) {
	statuses, err := m.Outdated(ctx, dir)
	if err != nil {
		return nil, err
	}
	lock, err := ReadLock(dir)
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, st := range statuses {
		if len(o.Names) > 0 && !contains(o.Names, st.Name) {
			continue
		}
		target := st.Wanted
		if o.Latest {
			target = st.Latest
		}
		if target == "" {
			continue
		}
		c := Change{Name: st.Name, From: st.Current, To: target, MajorBump: isMajorBump(st.Current, target)}
		if o.Check {
			changes = append(changes, c)
			continue
		}
		s, err := m.Registry.Get(ctx, st.Server, target)
		if err == nil {
			var pkg Package
			if pkg, err = m.choose(s); err == nil {
				var in *Installed
				if in, err = m.ensure(ctx, s.Name, pkg, ""); err == nil {
					var events []string
					if events, err = m.Probe(in); err == nil {
						old := lock.Advisors[st.Name]
						c.AddedEvents, c.RemovedEvents = diff(old.Events, events)
						c.NeedsReview = c.MajorBump || len(c.AddedEvents) > 0
						if !c.NeedsReview || o.Yes {
							lock.Advisors[st.Name] = LockEntry{Server: s.Name, Version: pkg.Version, RegistryType: pkg.RegistryType,
								Identifier: pkg.Identifier, Integrity: in.Integrity, Args: packageArgs(pkg), Events: events}
							c.Applied = true
						}
					}
				}
			}
		}
		c.Err = err
		changes = append(changes, c)
	}
	if !o.Check {
		if err := lock.Write(dir); err != nil {
			return changes, err
		}
	}
	return changes, nil
}

func diff(old, new []string) (added, removed []string) {
	for _, e := range new {
		if !contains(old, e) {
			added = append(added, e)
		}
	}
	for _, e := range old {
		if !contains(new, e) {
			removed = append(removed, e)
		}
	}
	return
}

// Remove drops an advisor from config and lockfile (the cache is left alone).
func (m *Manager) Remove(dir, name string) error {
	lock, err := ReadLock(dir)
	if err != nil {
		return err
	}
	delete(lock.Advisors, name)
	if err := editConfig(dir, func(adv map[string]any) { delete(adv, name) }); err != nil {
		return err
	}
	return lock.Write(dir)
}

// readScopeConfig reads just one scope's config.json (no layering).
func readScopeConfig(dir string) core.Config {
	cfg := core.Config{}
	if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		json.Unmarshal(b, &cfg)
	}
	return cfg
}

// Resolve returns the launch command for a packaged advisor at its locked
// version. It never installs: a missing install is reported so the session
// isn't stalled by a download (run `skill-issue install`).
func Resolve(dir, cacheDir, name string) (*Installed, error) {
	lock, err := ReadLock(dir)
	if err != nil {
		return nil, err
	}
	e, ok := lock.Advisors[name]
	if !ok {
		return nil, fmt.Errorf("advisor %s has a package but no lockfile entry; run `skill-issue add` or `skill-issue install`", name)
	}
	m := &Manager{CacheDir: cacheDir}
	in, err := readInstalled(m.dirFor(e.Server, e.Version, e.RegistryType))
	if err != nil {
		return nil, fmt.Errorf("advisor %s@%s is not installed on this machine; run `skill-issue install`", name, e.Version)
	}
	if e.Integrity != "" && in.Integrity != "" && in.Integrity != e.Integrity {
		return nil, fmt.Errorf("advisor %s: installed copy doesn't match the lockfile; run `skill-issue install`", name)
	}
	return in, nil
}

// editConfig applies fn to the "advisors" object of a scope's config.json,
// preserving every other setting.
func editConfig(dir string, fn func(map[string]any)) error {
	p := filepath.Join(dir, "config.json")
	data := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, &data); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	adv, _ := data["advisors"].(map[string]any)
	if adv == nil {
		adv = map[string]any{}
	}
	fn(adv)
	data["advisors"] = adv
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(data, "", "  ")
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
