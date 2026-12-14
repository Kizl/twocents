package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	// Never read the developer's real ~/.skill-issue during tests.
	dir, _ := os.MkdirTemp("", "skill-issue-home")
	os.Setenv("SKILL_ISSUE_HOME", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestUserAndRepoConfigLayering(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SKILL_ISSUE_HOME", home)
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
		"threshold": 0.8,
		"advisors": {"watcher": {"url": "http://127.0.0.1:9000/mcp"}, "shared": {"command": "user-version"}}}`), 0o644)
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".skill-issue"), 0o755)
	os.WriteFile(filepath.Join(root, ".skill-issue", "config.json"), []byte(`{
		"max_per_delivery": 2,
		"advisors": {"shared": {"command": "repo-version"}, "local": {"command": "x"}}}`), 0o644)

	approve(t, filepath.Join(root, ".skill-issue"))

	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Threshold != 0.8 || cfg.MaxPerDelivery != 2 || cfg.StopWaitSeconds != 90 {
		t.Fatalf("scalar layering wrong: %+v", cfg)
	}
	if len(cfg.Advisors) != 3 || cfg.Advisors["shared"].Command != "repo-version" {
		t.Fatalf("advisors: %+v", cfg.Advisors)
	}
	repo := filepath.Join(root, ".skill-issue")
	want := map[string]string{"watcher": home, "shared": repo, "local": repo}
	for k, v := range want {
		if cfg.Origins[k] != v {
			t.Errorf("origin[%s] = %q, want %q", k, cfg.Origins[k], v)
		}
	}
	if got := NearestScope(root, root); got != repo {
		t.Errorf("NearestScope = %s", got)
	}
}
