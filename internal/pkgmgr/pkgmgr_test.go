package pkgmgr

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewestPolicies(t *testing.T) {
	avail := []string{"1.2.0", "1.2.5", "1.3.0", "1.4.0-beta.1", "2.0.0", "0.9.0"}
	cases := map[string]string{PolicyPin: "", PolicyPatch: "1.2.5", PolicyMinor: "1.3.0", PolicyLatest: "2.0.0"}
	for policy, want := range cases {
		if got := Newest("1.2.0", avail, policy); got != want {
			t.Errorf("%s: got %q want %q", policy, got, want)
		}
	}
	if compareVersions("1.0.0-rc.1", "1.0.0") >= 0 || compareVersions("v2.0.0", "1.9.9") <= 0 {
		t.Error("compareVersions ordering wrong")
	}
}

// fakeRegistry serves server.json versions the way the MCP Registry v0.1 API does.
type fakeRegistry struct {
	versions map[string]Server // version -> server.json
	name     string
}

func (f *fakeRegistry) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		prefix := "/v0.1/servers/" + url.PathEscape(f.name) + "/versions"
		if !strings.HasPrefix(path, prefix) {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(path, prefix), "/")
		if rest == "" {
			var items []any
			for _, v := range sortedKeys(f.versions) { // stable order so pages don't overlap
				items = append(items, map[string]any{"server": f.versions[v], "_meta": map[string]any{}})
			}
			// split across two pages to exercise pagination
			if r.URL.Query().Get("cursor") == "" {
				json.NewEncoder(w).Encode(map[string]any{"servers": items[:1], "metadata": map[string]any{"nextCursor": "p2"}})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"servers": items[1:], "metadata": map[string]any{}})
			}
			return
		}
		v, _ := url.PathUnescape(rest)
		if v == "latest" {
			best := ""
			for k := range f.versions {
				if best == "" || compareVersions(k, best) > 0 {
					best = k
				}
			}
			v = best
		}
		s, ok := f.versions[v]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"server": s, "_meta": map[string]any{}})
	})
}

func npmServer(name, v string) Server {
	return Server{Name: name, Version: v, Packages: []Package{{RegistryType: "npm", Identifier: "@acme/shift", Version: v,
		PackageArguments: []Argument{{Type: "named", Name: "--tag", Value: "acme"}},
		Transport: struct {
			Type string `json:"type"`
		}{"stdio"}}}}
}

// fakeInstaller "installs" by writing a marker; integrity derives from the version.
type fakeInstaller struct{ calls *int }

func (fakeInstaller) Available() error { return nil }
func (f fakeInstaller) Install(_ context.Context, pkg Package, dir string) (*Installed, error) {
	*f.calls++
	os.WriteFile(filepath.Join(dir, "bin"), []byte(pkg.Version), 0o755)
	// A virtualenv script names its interpreter by absolute path.
	os.MkdirAll(filepath.Join(dir, "venv", "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "venv", "bin", "run"), []byte("#!"+dir+"/venv/bin/python\n"), 0o755)
	return &Installed{Command: filepath.Join(dir, "bin"), Args: packageArgs(pkg), Integrity: "sri-" + pkg.Version}, nil
}

func setup(t *testing.T, events map[string][]string) (*Manager, string, *fakeRegistry, *int) {
	t.Helper()
	name := "io.github.acme/pattern-shift"
	reg := &fakeRegistry{name: name, versions: map[string]Server{}}
	for _, v := range []string{"1.0.0", "1.1.0", "2.0.0"} {
		reg.versions[v] = npmServer(name, v)
	}
	srv := httptest.NewServer(reg.handler())
	t.Cleanup(srv.Close)
	calls := 0
	m := &Manager{Registry: NewRegistry(srv.URL), CacheDir: t.TempDir(),
		Installers: map[string]Installer{"npm": fakeInstaller{&calls}},
		Probe: func(in *Installed) ([]string, error) {
			b, _ := os.ReadFile(in.Command)
			return events[string(b)], nil
		}}
	return m, filepath.Join(t.TempDir(), ".skill-issue"), reg, &calls
}

func TestAddInstallUpdateFlow(t *testing.T) {
	events := map[string][]string{
		"1.0.0": {"file_changed"},
		"1.1.0": {"file_changed", "task_started"}, // widens subscriptions -> needs review
		"2.0.0": {"file_changed"},
	}
	m, root, _, calls := setup(t, events)
	ctx := context.Background()

	if _, err := m.Add(ctx, root, "io.github.acme/pattern-shift", AddOptions{Version: "1.0.0", Policy: PolicyMinor}); err != nil {
		t.Fatal(err)
	}
	lock, _ := ReadLock(root)
	e := lock.Advisors["pattern-shift"]
	if e.Version != "1.0.0" || e.Integrity != "sri-1.0.0" || len(e.Events) != 1 {
		t.Fatalf("lock entry %+v", e)
	}
	cfgB, _ := os.ReadFile(filepath.Join(root, "config.json"))
	if !strings.Contains(string(cfgB), `"package": "io.github.acme/pattern-shift"`) || !strings.Contains(string(cfgB), `"update": "minor"`) {
		t.Fatalf("config not written: %s", cfgB)
	}
	if in, err := Resolve(root, m.CacheDir, "pattern-shift"); err != nil || !strings.HasSuffix(in.Command, "bin") {
		t.Fatalf("resolve: %v", err)
	}

	st, err := m.Outdated(ctx, root)
	if err != nil || st[0].Wanted != "1.1.0" || st[0].Latest != "2.0.0" {
		t.Fatalf("outdated %+v %v", st, err)
	}

	// 1.1.0 adds a subscription: held for review.
	ch, err := m.Update(ctx, root, UpdateOptions{})
	if err != nil || len(ch) != 1 || ch[0].Applied || !ch[0].NeedsReview || ch[0].AddedEvents[0] != "task_started" {
		t.Fatalf("expected held update: %+v %v", ch, err)
	}
	if l, _ := ReadLock(root); l.Advisors["pattern-shift"].Version != "1.0.0" {
		t.Fatal("lock changed without review")
	}
	// Accept it.
	if ch, _ = m.Update(ctx, root, UpdateOptions{Yes: true}); !ch[0].Applied {
		t.Fatalf("not applied with --yes: %+v", ch)
	}
	// --latest crosses a major: needs review even though events shrink.
	ch, _ = m.Update(ctx, root, UpdateOptions{Latest: true})
	if ch[0].To != "2.0.0" || !ch[0].MajorBump || ch[0].Applied {
		t.Fatalf("major bump should be held: %+v", ch)
	}
	// --check reports without writing.
	ch, _ = m.Update(ctx, root, UpdateOptions{Latest: true, Check: true})
	if len(ch) != 1 || ch[0].Applied {
		t.Fatalf("check: %+v", ch)
	}

	// A teammate with an empty cache installs from the lockfile alone.
	before := *calls
	m.CacheDir = t.TempDir()
	if err := m.InstallAll(ctx, root); err != nil || *calls != before+1 {
		t.Fatalf("install all: %v calls=%d", err, *calls-before)
	}
	in, err := Resolve(root, m.CacheDir, "pattern-shift")
	if err != nil || strings.Join(in.Args, " ") != "--tag acme" {
		t.Fatalf("published arguments lost when installing from the lockfile: %+v %v", in, err)
	}
	dir := filepath.Dir(in.Command)
	if b, _ := os.ReadFile(filepath.Join(dir, "venv", "bin", "run")); string(b) != "#!"+dir+"/venv/bin/python\n" {
		t.Fatalf("script still points at the temporary directory: %s", b)
	}
	// install touches the lockfile so a running server loads what it had skipped.
	lockPath := filepath.Join(root, LockFile)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(lockPath, old, old)
	m.InstallAll(ctx, root)
	if st, _ := os.Stat(lockPath); time.Since(st.ModTime()) > time.Minute {
		t.Fatal("install did not touch the lockfile")
	}
	// Tampered lockfile integrity is caught.
	l, _ := ReadLock(root)
	ee := l.Advisors["pattern-shift"]
	ee.Integrity = "sri-evil"
	l.Advisors["pattern-shift"] = ee
	l.Write(root)
	m.CacheDir = t.TempDir()
	if err := m.InstallAll(ctx, root); err == nil {
		t.Fatal("integrity mismatch not detected")
	}

	if err := m.Remove(root, "pattern-shift"); err != nil {
		t.Fatal(err)
	}
	if l, _ := ReadLock(root); len(l.Advisors) != 0 {
		t.Fatal("not removed from lock")
	}
}

func TestAddRejectsNonAdvisor(t *testing.T) {
	m, root, _, _ := setup(t, map[string][]string{}) // probe returns no events
	if _, err := m.Add(context.Background(), root, "io.github.acme/pattern-shift", AddOptions{}); err == nil ||
		!strings.Contains(err.Error(), "review") {
		t.Fatalf("expected non-advisor error, got %v", err)
	}
}

func bundle(t *testing.T, files map[string]string) ([]byte, string) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(0o755)
		w, _ := zw.CreateHeader(h)
		w.Write([]byte(body))
	}
	zw.Close()
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestMCPBInstaller(t *testing.T) {
	good, goodSum := bundle(t, map[string]string{
		"manifest.json": `{"server":{"type":"binary","entry_point":"server/run","mcp_config":{"command":"${__dirname}/server/run","args":["--root","${__dirname}"]}}}`,
		"server/run":    "#!/bin/sh\n",
	})
	evil, evilSum := bundle(t, map[string]string{"../escape": "x", "manifest.json": "{}"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.mcpb":
			w.Write(good)
		case "/evil.mcpb":
			w.Write(evil)
		}
	}))
	defer srv.Close()
	inst := mcpbInstaller{Client: srv.Client()}
	ctx := context.Background()

	dir := t.TempDir()
	in, err := inst.Install(ctx, Package{Identifier: srv.URL + "/good.mcpb", FileSHA256: goodSum}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Command != filepath.Join(dir, "bundle", "server", "run") || in.Args[1] != filepath.Join(dir, "bundle") {
		t.Fatalf("manifest substitution wrong: %+v", in)
	}
	if in.Integrity != "sha256-"+goodSum {
		t.Fatalf("integrity %s", in.Integrity)
	}
	if _, err := inst.Install(ctx, Package{Identifier: srv.URL + "/good.mcpb", FileSHA256: strings.Repeat("0", 64)}, t.TempDir()); err == nil {
		t.Fatal("sha mismatch not caught")
	}
	if _, err := inst.Install(ctx, Package{Identifier: srv.URL + "/good.mcpb"}, t.TempDir()); err == nil {
		t.Fatal("unverified bundle accepted")
	}
	if _, err := inst.Install(ctx, Package{Identifier: srv.URL + "/evil.mcpb", FileSHA256: evilSum}, t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "escapes") {
		t.Fatalf("zip-slip not caught: %v", err)
	}
	_ = fmt.Sprint()
}
