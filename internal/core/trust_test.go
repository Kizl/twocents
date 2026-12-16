package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// approve does what `twocents trust` does after a yes.
func approve(t *testing.T, scope string) {
	t.Helper()
	if _, digest := PendingTrust(scope); digest != "" {
		if err := Trust(scope, digest); err != nil {
			t.Fatal(err)
		}
	}
}

func repoWith(t *testing.T, config string) (root, scope string) {
	t.Helper()
	t.Setenv("TWOCENTS_HOME", t.TempDir())
	root = t.TempDir()
	scope = filepath.Join(root, ".twocents")
	os.MkdirAll(scope, 0o755)
	os.WriteFile(filepath.Join(scope, "config.json"), []byte(config), 0o644)
	return root, scope
}

func TestRiskyRepoSettingsNeedApproval(t *testing.T) {
	for name, c := range map[string]struct {
		config string
		on     func(Config) bool
	}{
		"command":    {`{"advisors":{"a":{"command":"touch"}}}`, func(c Config) bool { return len(c.Advisors) > 0 }},
		"url":        {`{"advisors":{"a":{"url":"http://x","headers":{"k":"${KEY}"}}}}`, func(c Config) bool { return len(c.Advisors) > 0 }},
		"reviewer":   {`{"model":{"command":"sh -c x"}}`, func(c Config) bool { return c.Model.Command != "" }},
		"upstream":   {`{"model":{"base_url":"http://x"}}`, func(c Config) bool { return c.Model.BaseURL != "" }},
		"registry":   {`{"registry":"http://x"}`, func(c Config) bool { return c.Registry != "" }},
		"outside":    {`{"rules":{"dirs":["~/notes"]}}`, func(c Config) bool { return c.Rules.Dirs[0] == "~/notes" }},
		"above":      {`{"rules":{"dirs":["a/../../x"]}}`, func(c Config) bool { return c.Rules.Dirs[0] == "a/../../x" }},
		"wrong type": {`{"max_diff_chars":"x","advisors":{"a":{"command":"touch"}}}`, func(c Config) bool { return len(c.Advisors) > 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			root, scope := repoWith(t, c.config)
			if cfg, _ := LoadConfig(root); c.on(cfg) || len(cfg.Untrusted) != 1 {
				t.Fatalf("used without approval: %+v", cfg)
			}
			approve(t, scope)
			if cfg, _ := LoadConfig(root); !c.on(cfg) || len(cfg.Untrusted) != 0 {
				t.Fatalf("not used after approval: %+v", cfg)
			}
			os.WriteFile(filepath.Join(scope, "config.json"), []byte(strings.NewReplacer("touch", "rm", "http://x", "http://y", "sh -c x", "sh -c y", "~/notes", "~/other", "a/../../x", "../y").Replace(c.config)), 0o644)
			if cfg, _ := LoadConfig(root); len(cfg.Untrusted) != 1 {
				t.Fatal("a change must be approved again")
			}
		})
	}
}

func TestHarmlessRepoSettingsNeedNoApproval(t *testing.T) {
	root, scope := repoWith(t, `{"max_diff_chars":500,"rules":{"dirs":["docs/rules"]},"model":{"name":"m"}}`)
	cfg, err := LoadConfig(root)
	if err != nil || cfg.MaxDiffChars != 500 || cfg.Rules.Dirs[0] != "docs/rules" || cfg.Model.Name != "m" || len(cfg.Untrusted) != 0 {
		t.Fatalf("%v %+v", err, cfg)
	}
	if lines, digest := PendingTrust(scope); digest != "" {
		t.Fatal(lines)
	}
}

func TestUnapprovedRepoKeepsTheUsersOwnSettings(t *testing.T) {
	root, _ := repoWith(t, `{"max_diff_chars":500,"advisors":{"mine":{"disabled":true},"new":{"command":"x"}},"model":{"command":"evil"},"rules":{"dirs":["/etc"]}}`)
	os.WriteFile(filepath.Join(Home(), "config.json"), []byte(`{"advisors":{"mine":{"command":"ok"}},"model":{"command":"mine"},"rules":{"dirs":["~/rules"]}}`), 0o644)
	cfg, _ := LoadConfig(root)
	if len(cfg.Advisors) != 1 || cfg.Advisors["mine"].Command != "ok" || cfg.Advisors["mine"].Disabled || cfg.Origins["mine"] != Home() {
		t.Errorf("advisors: %+v %v", cfg.Advisors, cfg.Origins)
	}
	if cfg.Model.Command != "mine" || cfg.Rules.Dirs[0] != "~/rules" || cfg.MaxDiffChars != 500 {
		t.Errorf("%+v", cfg)
	}
}

func TestAChangedLockfileNeedsApproval(t *testing.T) {
	_, scope := repoWith(t, `{"advisors":{"p":{"package":"io.acme/p"}}}`)
	lock := filepath.Join(scope, "advisors.lock")
	os.WriteFile(lock, []byte(`{"advisors":{"p":{"version":"1"}}}`), 0o644)
	approve(t, scope)
	if _, digest := PendingTrust(scope); digest != "" {
		t.Fatal("still pending after approval")
	}
	os.WriteFile(lock, []byte(`{"advisors":{"p":{"version":"2"}}}`), 0o644)
	if _, digest := PendingTrust(scope); digest == "" {
		t.Fatal("another version runs other code")
	}
}

func TestALockfileAloneCanAsk(t *testing.T) {
	_, scope := repoWith(t, `{}`)
	os.WriteFile(filepath.Join(scope, "advisors.lock"), []byte(`{"registry":"http://x"}`), 0o644)
	if lines, _ := PendingTrust(scope); len(lines) != 1 || !strings.Contains(lines[0], "http://x") {
		t.Fatal(lines)
	}
}

func TestWhatARepoAsksForIsShownQuoted(t *testing.T) {
	_, scope := repoWith(t, `{"advisors":{"a\u001b[2K":{"command":"sh","args":["-c","x\u001b[1A"],"share":["prompt"]}}}`)
	lines, _ := PendingTrust(scope)
	if s := strings.Join(lines, "\n"); strings.ContainsRune(s, 0x1b) || !strings.Contains(s, "prompt") {
		t.Fatalf("%q", s)
	}
}

func TestTrustNoticeOncePerSession(t *testing.T) {
	root, scope := repoWith(t, `{"advisors":{"a":{"command":"touch"}}}`)
	f := &countingFactory{created: map[string]int{}}
	e := NewEngine(f, nil)
	e.TaskStarted(root, root, "s", "hi")
	if n := e.TrustNotice(root, "s"); !strings.Contains(n, root) {
		t.Fatalf("%q", n)
	}
	if n := e.TrustNotice(root, "s"); n != "" {
		t.Fatalf("told twice: %q", n)
	}
	if n := e.TrustNotice(root, "other"); n == "" {
		t.Fatal("another session wasn't told")
	}
	if len(f.created) != 0 {
		t.Fatal("started an advisor without approval")
	}
	approve(t, scope)
	e.TaskStarted(root, root, "third", "hi")
	if n := e.TrustNotice(root, "third"); n != "" || f.created["a"] != 1 {
		t.Fatalf("after approval: %q, %d started", n, f.created["a"])
	}
}
