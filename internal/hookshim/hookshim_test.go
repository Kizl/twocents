package hookshim

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kizl/twocents/internal/server"
)

// When the server can't bind its socket, the prompt hook tells the agent and the user why advisors are off, and
// tool hooks stay quiet.
func TestBindFailureReachesHookOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TWOCENTS_HOME", home)
	t.Setenv("TWOCENTS_DISABLE", "")
	t.Setenv("TWOCENTS_MODE", "")
	blockSocket(t) // the socket can't be bound
	startServer = func() error {
		go (&server.Server{Log: log.New(io.Discard, "", 0)}).ListenAndServe(server.SocketPath(), 0)
		return nil
	}
	t.Cleanup(func() { startServer = nil })

	var out, errOut bytes.Buffer
	Run("claude", "user-prompt-submit", strings.NewReader(`{"prompt":"hi","session_id":"s"}`), &out, &errOut)
	var got struct {
		SystemMessage      string `json:"systemMessage"`
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("hook output %q: %v", out.String(), err)
	}
	if got.HookSpecificOutput.HookEventName != "UserPromptSubmit" ||
		!strings.Contains(got.HookSpecificOutput.AdditionalContext, "advisors are unavailable") ||
		!strings.Contains(got.HookSpecificOutput.AdditionalContext, "bind") || got.SystemMessage == "" {
		t.Fatalf("hook output: %s", out.String())
	}

	out.Reset()
	Run("claude", "post-tool-use", strings.NewReader(`{"tool_name":"Edit","session_id":"s"}`), &out, &errOut)
	if out.Len() != 0 {
		t.Fatalf("tool hooks should stay quiet, got %q", out.String())
	}

	if err := Reach(0); err == nil || !strings.Contains(err.Error(), "bind") {
		t.Fatalf("Reach: %v", err)
	}
}

// blockSocket puts a directory where the socket goes, so the server can't remove it or bind there.
func blockSocket(t *testing.T) {
	sock := server.SocketPath()
	if err := os.MkdirAll(filepath.Join(sock, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.RemoveAll(sock)
		if filepath.Dir(sock) != filepath.Clean(server.Home()) {
			os.Remove(filepath.Dir(sock)) // the private directory under /tmp
		}
	})
}
