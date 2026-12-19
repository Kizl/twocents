package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// maxSocketPath is the longest unix socket path the OS accepts: sun_path holds 104 bytes on macOS and the BSDs and
// 108 on Linux, including the terminating NUL.
func maxSocketPath() int {
	switch runtime.GOOS {
	case "linux", "android":
		return 107
	}
	return 103
}

// shortSocketBase is where a socket goes when the home is too deep for one. Always /tmp, not $TMPDIR: sandboxes give
// processes different $TMPDIRs, and every client must reach the same address as the server it started.
var shortSocketBase = "/tmp"

// SocketPath is where the server for Home() listens, and where every client looks for it: <home>/twocents.sock when
// that fits in a unix socket address, otherwise a socket in a private directory under /tmp named by the user and a
// hash of the home.
func SocketPath() string {
	home := Home()
	if p := filepath.Join(home, "twocents.sock"); len(p) <= maxSocketPath() {
		return p
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = home
	}
	h := sha256.Sum256([]byte(abs))
	return filepath.Join(shortSocketBase, fmt.Sprintf("twocents-%d-%s", os.Getuid(), hex.EncodeToString(h[:8])), "s.sock")
}

// inHome reports whether sock lives in the home itself, rather than in a directory shared with other users.
func inHome(sock string) bool { return filepath.Dir(sock) == filepath.Clean(Home()) }

// privateDir checks that dir is a real directory owned by this user that no one else can enter, so no one else can
// have put a socket there.
func privateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case !ok || int(st.Uid) != os.Getuid():
		return fmt.Errorf("%s is not owned by you", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s is open to other users (mode %o)", dir, fi.Mode().Perm())
	}
	return nil
}

// prepareSocketDir creates the socket's directory, and when it is outside the home, makes sure it is private.
func prepareSocketDir(sock string) error {
	dir := filepath.Dir(sock)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if inHome(sock) {
		return nil
	}
	return privateDir(dir)
}

// Dial connects to the server for Home(). It refuses a socket outside the home whose directory isn't private.
func Dial(ctx context.Context) (net.Conn, error) {
	sock := SocketPath()
	if !inHome(sock) {
		if err := privateDir(filepath.Dir(sock)); err != nil {
			return nil, err
		}
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", sock)
}

// startErrorFile records why the last server for this home could not start. It is removed once one listens.
func startErrorFile() string { return filepath.Join(Home(), "server-error") }

func recordStartError(err error) {
	msg := fmt.Sprintf("%s\n%v\n", time.Now().UTC().Format(time.RFC3339Nano), err)
	_ = os.WriteFile(startErrorFile(), []byte(msg), 0o600)
}

func clearStartError() { _ = os.Remove(startErrorFile()) }

// StartError is why the last server for this home failed to start, and when, or "" if the last one started.
func StartError() (string, time.Time) {
	b, err := os.ReadFile(startErrorFile())
	if err != nil {
		return "", time.Time{}
	}
	when, msg, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	t, err := time.Parse(time.RFC3339, when)
	if err != nil || msg == "" {
		return "", time.Time{}
	}
	return msg, t
}

// Unavailable describes the last start failure as one line for the agent or the user, or "" if there was none since
// the given time.
func Unavailable(since time.Time) string {
	msg, when := StartError()
	if msg == "" || when.Before(since) {
		return ""
	}
	return fmt.Sprintf("twocents advisors are unavailable: the server could not start (%s). See %s.",
		msg, filepath.Join(Home(), "twocents.log"))
}
