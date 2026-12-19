package server

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kizl/twocents/internal/core"
)

func deepHome(t *testing.T) string {
	home := filepath.Join(t.TempDir(), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40))
	t.Setenv("TWOCENTS_HOME", home)
	return home
}

// A home too deep for a unix socket address still gets a working server, at a short address every client finds.
func TestDeepHomeStillServes(t *testing.T) {
	home := deepHome(t)
	sock := SocketPath()
	if len(filepath.Join(home, "twocents.sock")) <= maxSocketPath() {
		t.Fatalf("test home is not deep enough: %s", home)
	}
	if len(sock) > maxSocketPath() || inHome(sock) {
		t.Fatalf("socket path %q should be short and outside the home", sock)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(sock)) })
	if SocketPath() != sock {
		t.Fatal("socket path is not stable")
	}

	e := core.NewEngine(core.BuiltinOnly(func(string, core.Config) []core.Advisor { return nil }), log.New(io.Discard, "", 0))
	s := &Server{Engine: e, Log: log.New(io.Discard, "", 0)}
	recordStartError(io.ErrUnexpectedEOF) // from an earlier failed start
	go s.ListenAndServe(sock, 0)

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return Dial(ctx) }}}
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err = client.Get("http://twocents/v1/status"); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("server unreachable: %v (start error: %v)", err, func() string { m, _ := StartError(); return m }())
	}
	resp.Body.Close()
	if fi, err := os.Stat(filepath.Dir(sock)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory: %v %v", fi, err)
	}
	if msg, _ := StartError(); msg != "" {
		t.Fatalf("a server that listens should clear the old start error, got %q", msg)
	}
}

// A socket directory someone else could have made is refused, by the server and by clients.
func TestOpenSocketDirIsRefused(t *testing.T) {
	deepHome(t)
	sock := SocketPath()
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(sock)) })
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Dir(sock), 0o777)
	if _, err := Dial(context.Background()); err == nil || !strings.Contains(err.Error(), "open to other users") {
		t.Fatalf("Dial: %v", err)
	}
	s := &Server{Log: log.New(io.Discard, "", 0)}
	if err := s.ListenAndServe(sock, 0); err == nil {
		t.Fatal("server listened in a shared directory")
	}
	if msg := Unavailable(time.Time{}); !strings.Contains(msg, "open to other users") {
		t.Fatalf("Unavailable: %q", msg)
	}
}

// A bind failure is recorded with its reason; an old one doesn't count as news.
func TestBindFailureIsRecorded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TWOCENTS_HOME", home)
	blockSocket(t) // can't be removed, so can't be bound
	before := time.Now().Add(-time.Second)
	s := &Server{Log: log.New(io.Discard, "", 0)}
	if err := s.ListenAndServe(SocketPath(), 0); err == nil {
		t.Fatal("expected a bind failure")
	}
	msg := Unavailable(before)
	if !strings.Contains(msg, "advisors are unavailable") || !strings.Contains(msg, "bind") {
		t.Fatalf("Unavailable: %q", msg)
	}
	if Unavailable(time.Now().Add(time.Hour)) != "" {
		t.Fatal("an older failure should not be reported")
	}
}

// blockSocket puts a directory where the socket goes, so the server can't remove it or bind there.
func blockSocket(t *testing.T) {
	sock := SocketPath()
	if err := os.MkdirAll(filepath.Join(sock, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.RemoveAll(sock)
		if filepath.Dir(sock) != filepath.Clean(Home()) {
			os.Remove(filepath.Dir(sock)) // the private directory under /tmp
		}
	})
}
