// Command twocents applies coding-agent skills by watching agent output.
//
//	twocents connect claude [--user] [dir]   install hooks into Claude Code settings
//	twocents init [dir]                      create .twocents/ with an example rule
//	twocents status                          show the running server's state
//	twocents serve                           run the local server (started automatically)
//	twocents hook claude <event>             hook entry point (called by the harness)
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Kizl/twocents/internal/advisor/external"
	"github.com/Kizl/twocents/internal/advisor/rules"
	"github.com/Kizl/twocents/internal/agentmcp"
	"github.com/Kizl/twocents/internal/audit"
	"github.com/Kizl/twocents/internal/connect"
	"github.com/Kizl/twocents/internal/core"
	"github.com/Kizl/twocents/internal/hookshim"
	"github.com/Kizl/twocents/internal/model"
	"github.com/Kizl/twocents/internal/pkgmgr"
	"github.com/Kizl/twocents/internal/server"
)

var version = "0.10.0"

func main() {
	core.Version = version
	if len(os.Args) < 2 {
		usage()
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "hook":
		if len(args) != 2 {
			usage()
		}
		os.Exit(hookshim.Run(args[0], args[1], os.Stdin, os.Stdout, os.Stderr))
	case "serve":
		serve()
	case "mcp":
		// MCP server for the driving agent: share_context and consult tools.
		if err := agentmcp.Serve(os.Stdin, os.Stdout, version); err != nil {
			log.Fatal(err)
		}
	case "connect":
		connectCmd(args)
	case "init":
		initCmd(args)
	case "trust":
		trustCmd(args)
	case "status":
		status()
	case "audit":
		auditCmd(args)
	case "eval":
		evalCmd(args)
	case "add", "install", "outdated", "update", "list", "remove":
		packageCmd(os.Args[1], args)
	case "version", "--version":
		fmt.Println("twocents", version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  twocents connect claude [--user] [--remove] [dir]
  twocents init [dir]
  twocents trust [dir]                 see and approve what a repo's config wants to run or send
  twocents status
  twocents audit [list|edits|show|stats|label|miss|export]   what advisors saw, said and changed
  twocents eval <cases.jsonl> [--n N] [--rule NAME]          replay labelled cases against the current rules
  twocents add <registry-name> [--name N] [--version V] [--update pin|patch|minor|latest] [--share prompt] [--registry URL]
  twocents install                     install the advisors pinned in .twocents/advisors.lock
  twocents list | outdated
  twocents update [names...] [--latest] [--yes] [--check]
  twocents remove <name>
  (package commands act on the repo containing the current directory; -C <dir> picks another,
   --user manages advisors for every session on this machine)
  twocents serve
  twocents version
`)
	os.Exit(2)
}

// factory builds advisors for the engine: the built-in rules advisor per config
// chain, and external MCP advisors (command, url or package) shared across chains.
type factory struct{ logger *log.Logger }

func (f factory) Builtin(root string, cfg core.Config) []core.Advisor {
	if !cfg.RulesEnabled() {
		return nil
	}
	return []core.Advisor{rules.New(root, cfg, model.New(cfg.Model))}
}

func (f factory) External(root, name string, ac core.AdvisorConfig, scopeDir string) (core.Advisor, error) {
	if ac.Command == "" && ac.URL == "" && ac.Package != "" {
		in, err := pkgmgr.Resolve(scopeDir, cacheDir(), name)
		if err != nil {
			return nil, err
		}
		ac.Command, ac.Args = in.Command, in.Args
		env := map[string]string{}
		for k, v := range in.Env {
			env[k] = v
		}
		for k, v := range ac.Env { // user config wins
			env[k] = v
		}
		ac.Env = env
	}
	return external.New(name, root, ac, f.logger)
}

func serve() {
	logger := log.New(os.Stderr, "", log.LstdFlags)
	s := &server.Server{Engine: core.NewEngine(factory{logger}, logger), Log: logger}
	cfg, _ := core.LoadConfigChain([]string{core.Home()})
	if !cfg.Audit.Disabled {
		s.Engine.Audit = audit.Open(audit.Dir(core.Home()), cfg.Audit.KeepDays, logger)
	}
	// Once this process is the server (it holds the lock), keep sessions across restarts.
	s.Started = func() {
		s.Engine.KeepState(core.OpenState(filepath.Join(core.Home(), "state"), cfg.State.KeepDays))
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		go func() {
			sig := <-stop
			s.Engine.SaveState()
			logger.Printf("%s: saved sessions, exiting", sig)
			os.Exit(0)
		}()
	}
	defer s.Engine.SaveState() // after an idle exit; does nothing unless Started ran
	idle := 30 * time.Minute
	if v, err := time.ParseDuration(os.Getenv("TWOCENTS_IDLE_TIMEOUT")); err == nil {
		idle = v
	}
	if err := s.ListenAndServe(server.SocketPath(), idle); err != nil {
		if err == server.ErrRunning {
			return
		}
		logger.Fatal(err)
	}
}

func connectCmd(args []string) {
	if len(args) == 0 || args[0] != "claude" {
		fmt.Fprintln(os.Stderr, "supported harnesses: claude (also read by Cursor)")
		os.Exit(2)
	}
	user, remove, dir := false, false, "."
	for _, a := range args[1:] {
		switch a {
		case "--user":
			user = true
		case "--remove":
			remove = true
		default:
			if strings.HasPrefix(a, "-") { // or "--help" becomes a directory with settings written into it
				fmt.Fprintln(os.Stderr, "usage: twocents connect claude [--user] [--remove] [dir]")
				os.Exit(2)
			}
			dir = a
		}
	}
	var settings string
	if user {
		home, _ := os.UserHomeDir()
		settings = filepath.Join(home, ".claude", "settings.json")
	} else {
		settings = filepath.Join(core.ResolveRoot(dir), ".claude", "settings.json")
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		log.Fatal(err)
	}
	// A repo's settings and .mcp.json are usually committed: write a command that
	// works on a teammate's machine. User settings keep the full path, which also
	// works where the harness doesn't load your shell's PATH.
	portable := false
	if !user {
		exe, portable = connect.Portable(exe)
	}
	if err := connect.Claude(settings, exe, remove); err != nil {
		log.Fatal(err)
	}
	if remove {
		fmt.Println("removed twocents hooks from", settings)
	} else {
		fmt.Println("hooks:", settings)
	}
	// Register the driving agent's MCP tools (share_context, consult).
	if user {
		msg, err := connect.ClaudeUserMCP(exe, remove)
		if err != nil {
			fmt.Println("MCP tools:", err)
		} else {
			fmt.Println("MCP tools:", msg)
		}
	} else {
		mcpPath := filepath.Join(core.ResolveRoot(dir), ".mcp.json")
		if err := connect.ProjectMCP(mcpPath, exe, remove); err != nil {
			log.Fatal(err)
		}
		if !remove {
			fmt.Println("MCP tools:", mcpPath, "(Claude Code asks once to approve project MCP servers)")
			if !portable {
				fmt.Println("note: twocents isn't on your PATH, so these files name", exe+".",
					"Teammates who use them need twocents at that path; add it to PATH and run connect again to write plain `twocents`.")
			}
		}
	}
}

const exampleRule = `---
name: example
paths: ["**/*.py"]
# enforcement: required   # uncomment to re-raise at Stop until fixed or declined
---
Replace this file with your own rules. Keep each rule short, give it an id, and
make it checkable from a diff alone:

1. ` + "`no-print-debug`" + `: library code must not use print() for debugging; use logging.
2. ` + "`bounded-retry`" + `: retry loops need a max attempt count and backoff; no ` + "`while True`" + ` retries.
`

// initCmd creates a .twocents/ scope. With no argument it's the repo root;
// with a directory (e.g. services/billing) it's a nested scope whose rules and
// advisors apply only to files under that directory.
func initCmd(args []string) {
	dir := ""
	if len(args) > 0 {
		dir, _ = filepath.Abs(args[0])
	} else {
		dir = core.ResolveRoot("")
	}
	rulesDir := filepath.Join(dir, ".twocents", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		log.Fatal(err)
	}
	p := filepath.Join(rulesDir, "example.md")
	if _, err := os.Stat(p); os.IsNotExist(err) {
		if err := os.WriteFile(p, []byte(exampleRule), 0o644); err != nil {
			log.Fatal(err)
		}
		fmt.Println("wrote", p)
	}
	if root := core.ResolveRoot(dir); root != dir {
		fmt.Printf("nested scope: applies to files under %s, layered on %s/.twocents\n", dir, root)
	} else {
		fmt.Println("rules are also read from .claude/skills/*/SKILL.md")
	}
}

// trustCmd shows what the scopes that apply to a directory ask for, and records
// the user's answer. It only takes one typed at a terminal, so that a repo can't get
// the agent to approve it in passing.
func trustCmd(args []string) {
	dir := "."
	if len(args) > 0 {
		dir = args[0]
	}
	dir, _ = filepath.Abs(dir)
	st, err := os.Stdin.Stat()
	terminal := err == nil && st.Mode()&os.ModeCharDevice != 0
	in := bufio.NewReader(os.Stdin)
	pending := false
	for _, scope := range core.ScopeChain(core.ResolveRoot(dir), dir) {
		lines, digest := core.PendingTrust(scope)
		if digest == "" {
			continue
		}
		pending = true
		fmt.Printf("%q asks for:\n", filepath.Join(scope, "config.json"))
		for _, l := range lines {
			fmt.Println("  " + l)
		}
		fmt.Println("Programs run as you, and can read and change anything you can. If one is a script in this repo,\na later change to the script won't ask you again.")
		if !terminal {
			fmt.Fprintln(os.Stderr, "Not approved: run this yourself in a terminal.")
			os.Exit(1)
		}
		fmt.Print("Approve? [y/N] ")
		answer, _ := in.ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Println("Not approved. These settings stay ignored.")
			continue
		}
		if err := core.Trust(scope, digest); err != nil {
			log.Fatal(err)
		}
		fmt.Println("Approved. You'll be asked again if they change.")
	}
	if !pending {
		fmt.Println("nothing to approve")
	}
}

func status() {
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return server.Dial(ctx) }}}
	resp, err := client.Get("http://twocents/v1/status")
	if err != nil {
		if msg, when := server.StartError(); msg != "" {
			fmt.Printf("server not running: it could not start (%s), last tried %s.\n", msg, when.Local().Format(time.DateTime))
			fmt.Printf("twocents advisors are unavailable. Socket: %s; log: %s\n", server.SocketPath(), filepath.Join(server.Home(), "twocents.log"))
			os.Exit(1)
		}
		fmt.Println("server not running (it starts on the first hook call)")
		return
	}
	defer resp.Body.Close()
	var v any
	b, _ := io.ReadAll(resp.Body)
	if json.Unmarshal(b, &v) == nil {
		b, _ = json.MarshalIndent(v, "", "  ")
	}
	fmt.Println(string(b))
}

func cacheDir() string { return filepath.Join(server.Home(), "advisors") }

// parseArgs splits flags (any position) from positionals. Flags in valued take a value.
func parseArgs(args []string, valued map[string]bool) (map[string][]string, []string) {
	flags := map[string][]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		k, v, hasV := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if valued[k] && !hasV {
			if i+1 >= len(args) {
				log.Fatalf("flag --%s needs a value", k)
			}
			i++
			v = args[i]
		}
		flags[k] = append(flags[k], v)
	}
	return flags, pos
}

func last(flags map[string][]string, k string) string {
	if v := flags[k]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func packageCmd(cmd string, args []string) {
	log.SetFlags(0)
	flags, pos := parseArgs(args, map[string]bool{"C": true, "name": true, "version": true, "update": true,
		"share": true, "registry": true})
	here := last(flags, "C")
	if here == "" {
		here, _ = os.Getwd()
	}
	here, _ = filepath.Abs(here)
	root := core.ResolveRoot(here)
	// --user manages advisors for every session on this machine (~/.twocents).
	// Otherwise: the nearest .twocents/ at or above the current directory, up
	// to the repo root, so in a monorepo you manage a package's advisors from
	// inside the package. Commit that folder's config.json and advisors.lock.
	scope, dir := "repo", core.NearestScope(root, here)
	if flags["user"] != nil {
		scope, dir = "user", core.Home()
	}
	cfg, _ := core.LoadConfigChain(core.ScopeChain(root, here))
	reg := last(flags, "registry")
	if reg == "" {
		reg = cfg.Registry
	}
	_, waiting := core.PendingTrust(dir)
	if reg == "" && waiting == "" {
		if l, err := pkgmgr.ReadLock(dir); err == nil {
			reg = l.Registry
		}
	}
	m := pkgmgr.New(reg, cacheDir(), os.Stdout)
	ctx := context.Background()
	// The user runs these commands, so what they change stays approved, unless
	// something else in the file was already waiting for approval.
	keepTrust := func() {}
	if waiting == "" && (cmd == "add" || cmd == "update" || cmd == "remove") {
		keepTrust = func() {
			if _, digest := core.PendingTrust(dir); digest != "" {
				if err := core.Trust(dir, digest); err != nil {
					log.Fatal(err)
				}
			}
		}
	} else if waiting != "" {
		defer fmt.Printf("this repo's advisors won't run until you approve them: twocents trust %q\n", filepath.Dir(dir))
	}
	defer func() { keepTrust() }()
	switch cmd {
	case "add":
		if len(pos) != 1 {
			log.Fatal("usage: twocents add <registry-name> [--name N] [--version V] [--update POLICY] [--share prompt]")
		}
		if _, err := m.Add(ctx, dir, pos[0], pkgmgr.AddOptions{Name: last(flags, "name"), Version: last(flags, "version"),
			Policy: last(flags, "update"), Share: flags["share"]}); err != nil {
			log.Fatal(err)
		}
		if scope == "repo" {
			fmt.Printf("commit %s/config.json and advisors.lock so your team gets the same advisor\n", dir)
		} else {
			fmt.Println("added for every session on this machine (" + dir + ")")
		}
	case "install":
		if err := m.InstallAll(ctx, dir); err != nil {
			log.Fatal(err)
		}
	case "list":
		lock, err := pkgmgr.ReadLock(dir)
		if err != nil {
			log.Fatal(err)
		}
		if len(lock.Advisors) == 0 {
			fmt.Println("no packaged advisors (add one with `twocents add <registry-name>`)")
		}
		for _, name := range sortedNames(lock.Advisors) {
			e := lock.Advisors[name]
			policy := ""
			if ac, ok := cfg.Advisors[name]; ok && cfg.Origins[name] == dir {
				policy = ac.Update
			}
			if policy == "" {
				policy = pkgmgr.PolicyPin
			}
			state := "installed"
			if _, err := pkgmgr.Resolve(dir, cacheDir(), name); err != nil {
				state = "NOT INSTALLED"
			}
			fmt.Printf("%-16s %s@%s  %s  update=%s  events=%s  [%s]\n", name, e.Server, e.Version, e.RegistryType,
				policy, strings.Join(e.Events, ","), state)
		}
	case "outdated":
		st, err := m.Outdated(ctx, dir)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%-16s %-10s %-10s %-10s %s\n", "ADVISOR", "CURRENT", "WANTED", "LATEST", "POLICY")
		for _, s := range st {
			fmt.Printf("%-16s %-10s %-10s %-10s %s\n", s.Name, s.Current, dash(s.Wanted), dash(s.Latest), s.Policy)
		}
	case "update":
		changes, err := m.Update(ctx, dir, pkgmgr.UpdateOptions{Names: pos, Latest: flags["latest"] != nil,
			Yes: flags["yes"] != nil, Check: flags["check"] != nil})
		if err != nil {
			log.Fatal(err)
		}
		held, failed := 0, false
		for _, c := range changes {
			switch {
			case c.Err != nil:
				failed = true
				fmt.Printf("%s: %s → %s failed: %v\n", c.Name, c.From, c.To, c.Err)
			case flags["check"] != nil:
				fmt.Printf("%s: %s → %s available\n", c.Name, c.From, c.To)
			case c.Applied:
				fmt.Printf("%s: %s → %s updated%s\n", c.Name, c.From, c.To, eventNote(c))
			default:
				held++
				fmt.Printf("%s: %s → %s NEEDS REVIEW%s\n", c.Name, c.From, c.To, eventNote(c))
			}
		}
		if len(changes) == 0 {
			fmt.Println("everything is up to date within each advisor's update policy")
		}
		if held > 0 {
			fmt.Println("re-run with --yes to accept the changes marked NEEDS REVIEW")
		}
		if failed {
			keepTrust()
			os.Exit(1)
		}
		if flags["check"] != nil && len(changes) > 0 {
			os.Exit(1) // for CI: a scheduled job can open a PR when updates exist
		}
	case "remove":
		if len(pos) != 1 {
			log.Fatal("usage: twocents remove <name>")
		}
		if err := m.Remove(dir, pos[0]); err != nil {
			log.Fatal(err)
		}
		fmt.Println("removed", pos[0])
	}
}

func eventNote(c pkgmgr.Change) string {
	var parts []string
	if c.MajorBump {
		parts = append(parts, "major version change")
	}
	if len(c.AddedEvents) > 0 {
		parts = append(parts, "now also subscribes to "+strings.Join(c.AddedEvents, ", "))
	}
	if len(c.RemovedEvents) > 0 {
		parts = append(parts, "no longer subscribes to "+strings.Join(c.RemovedEvents, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func sortedNames(m map[string]pkgmgr.LockEntry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
