// Package hookshim is the tiny client a harness hook runs: it forwards the
// hook's stdin to the local server and prints the reply. It always fails open:
// an error never breaks the agent. When the server cannot start, the hooks that
// open a session or a task say so; the others say nothing.
package hookshim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Kizl/twocents/internal/server"
)

// Timeouts per event; Stop may wait for in-flight reviews.
var timeouts = map[string]time.Duration{"pre-tool-use": 3 * time.Second, "post-tool-use": 8 * time.Second, "user-prompt-submit": 8 * time.Second, "stop": 115 * time.Second,
	"stop-required": 115 * time.Second, "stop-rest": 115 * time.Second, "session-start": 3 * time.Second, "session-end": 2 * time.Second}

// Events not worth starting the server for: a server that isn't running has nothing to tell anyone about them.
var noStart = map[string]bool{"session-end": true}

// Run handles `twocents hook <dialect> <event>`. It returns the exit
// code: 0 even on errors, so the harness never treats twocents as a failed
// hook, or 2 from a background hook to wake the agent with what's on stderr.
func Run(dialect, event string, stdin io.Reader, stdout, stderr io.Writer) int {
	if os.Getenv("TWOCENTS_DISABLE") == "1" || os.Getenv("TWOCENTS_MODE") == "proxy" {
		return 0 // inside an advisor's own model call, or the proxy is handling this session
	}
	payload, err := io.ReadAll(io.LimitReader(stdin, 8<<20))
	if err != nil || !json.Valid(payload) {
		return 0
	}
	body, _ := json.Marshal(server.HookRequest{ProjectDir: os.Getenv("CLAUDE_PROJECT_DIR"), Payload: payload})
	timeout := timeouts[event]
	if timeout == 0 {
		timeout = 8 * time.Second
	}
	client := newClient(timeout)
	url := fmt.Sprintf("http://twocents/v1/hook/%s/%s", dialect, event)
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil && noStart[event] {
		return 0
	}
	if err != nil {
		// Server not running: start it, then retry briefly so this edit isn't lost.
		started := time.Now()
		if startErr := startServer(); startErr != nil {
			fmt.Fprintf(stderr, "twocents: could not start server: %v\n", startErr)
			sayUnavailable(event, fmt.Sprintf("twocents advisors are unavailable: the server could not be started (%v).", startErr), stdout)
			return 0
		}
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if resp, err = client.Post(url, "application/json", bytes.NewReader(body)); err == nil {
				break
			}
			if server.Unavailable(started) != "" {
				break // the server we started has already given up
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "twocents: server unavailable: %v\n", err)
			sayUnavailable(event, server.Unavailable(started), stdout)
			return 0
		}
	}
	defer resp.Body.Close()
	var hr server.HookResponse
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&hr) != nil {
		return 0
	}
	if hr.Stdout != "" {
		fmt.Fprintln(stdout, hr.Stdout)
	}
	if hr.Wake != "" {
		fmt.Fprintln(stderr, hr.Wake)
		return 2
	}
	return 0
}

// Post sends a JSON body to the local server, starting it if needed, and
// decodes the JSON reply into out.
func Post(path string, body any, timeout time.Duration, out any) error {
	b, _ := json.Marshal(body)
	client := newClient(timeout)
	url := "http://twocents" + path
	resp, err := client.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		started := time.Now()
		if err := startServer(); err != nil {
			return err
		}
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if resp, err = client.Post(url, "application/json", bytes.NewReader(b)); err == nil {
				break
			}
			if server.Unavailable(started) != "" {
				break
			}
		}
		if err != nil {
			if why := server.Unavailable(started); why != "" {
				return errors.New(why)
			}
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("twocents server: %s", bytes.TrimSpace(msg))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Reach checks that the server is up, starting it if needed. Its error says why advisors are unavailable.
func Reach(timeout time.Duration) error {
	var v any
	err := get("/v1/status", timeout, &v)
	if err == nil {
		return nil
	}
	started := time.Now()
	if err := startServer(); err != nil {
		return fmt.Errorf("twocents advisors are unavailable: the server could not be started (%v)", err)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err = get("/v1/status", timeout, &v); err == nil {
			return nil
		}
		if why := server.Unavailable(started); why != "" {
			return errors.New(why)
		}
	}
	return fmt.Errorf("twocents advisors are unavailable: the server did not answer (%v)", err)
}

func get(path string, timeout time.Duration, out any) error {
	resp, err := newClient(timeout).Get("http://twocents" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("twocents server: %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func newClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return server.Dial(ctx)
	}}}
}

// sayUnavailable tells the agent and the user, at the start of a session or a task, that advisors are off and why.
// Other hooks stay silent: the agent would hear it on every tool call.
func sayUnavailable(event, why string, stdout io.Writer) {
	name := map[string]string{"user-prompt-submit": "UserPromptSubmit", "session-start": "SessionStart"}[event]
	if why == "" || name == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"systemMessage":      why, // shown to the user
		"hookSpecificOutput": map[string]string{"hookEventName": name, "additionalContext": why},
	})
	fmt.Fprintln(stdout, string(b))
}

// startServer starts `twocents serve` in the background. Replaceable in tests.
var startServer = func() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(server.Home(), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(server.Home(), "twocents.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "serve")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlive the hook process
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
