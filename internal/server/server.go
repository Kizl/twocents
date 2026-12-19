// Package server exposes the engine over a local unix socket. Harness adapters
// (hook shims today, the model-API proxy next) are thin clients of this server.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Kizl/twocents/internal/core"
)

// Home returns the twocents state directory ($TWOCENTS_HOME or ~/.twocents).
func Home() string { return core.Home() }

// HookRequest is what a hook shim forwards.
type HookRequest struct {
	ProjectDir string          `json:"project_dir"`
	Payload    json.RawMessage `json:"payload"`
}

// HookResponse is printed verbatim by the shim to the harness.
type HookResponse struct {
	Stdout string `json:"stdout"`
	Wake   string `json:"wake,omitempty"` // background hooks only: text to wake the agent with
}

// Server wraps an engine with HTTP handlers.
type Server struct {
	Engine *core.Engine
	Log    *log.Logger
	// Started, if set, runs once this process holds the server lock, before it serves.
	Started func()
	last    atomic.Int64

	seenMu sync.Mutex
	seen   map[string]time.Time // hook calls answered lately, by event and input
}

// sameCallWindow is how long a second, identical hook call counts as a duplicate. When twocents is connected both
// for the user and in a repo, Claude Code runs both copies of each hook with the same input at the same moment.
const sameCallWindow = 5 * time.Second

// duplicate reports whether this hook call was already made, and remembers it if not.
func (s *Server) duplicate(event string, payload []byte) bool {
	h := sha256.Sum256(append([]byte(event+"\x00"), payload...))
	key, now := string(h[:]), time.Now()
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if s.seen == nil {
		s.seen = map[string]time.Time{}
	}
	for k, t := range s.seen {
		if now.Sub(t) > sameCallWindow {
			delete(s.seen, k)
		}
	}
	if _, ok := s.seen[key]; ok {
		return true
	}
	s.seen[key] = now
	return false
}

// claudePayload is the subset of Claude Code's hook input we use.
type claudePayload struct {
	SessionID      string `json:"session_id"`
	ToolUseID      string `json:"tool_use_id"`
	Cwd            string `json:"cwd"`
	ToolName       string `json:"tool_name"`
	StopHookActive bool   `json:"stop_hook_active"`
	Prompt         string `json:"prompt"`
	Source         string `json:"source"` // SessionStart: startup, resume, clear or compact
	Reason         string `json:"reason"` // SessionEnd: clear, logout, prompt_input_exit or other
	ToolInput      struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	} `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"` // its shape depends on the tool
}

var editTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

var shellTools = map[string]bool{"Bash": true, "PowerShell": true}

// answers turns the result of a question to the user into text, or "" if they
// didn't answer.
func answers(result json.RawMessage) string {
	var r struct {
		Questions []struct {
			Question string `json:"question"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
		Answers map[string]any `json:"answers"`
	}
	if json.Unmarshal(result, &r) != nil {
		return ""
	}
	var sb strings.Builder
	for _, q := range r.Questions {
		if a, ok := r.Answers[q.Question]; ok {
			fmt.Fprintf(&sb, "Q: %s\nA: %v\n", q.Question, a)
			// A label alone can be read in other ways than the user read it.
			for _, o := range q.Options {
				if o.Description != "" && strings.Contains(fmt.Sprint(a), o.Label) {
					fmt.Fprintf(&sb, "   (%s: %s)\n", o.Label, o.Description)
				}
			}
		}
	}
	return sb.String()
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	s.touch()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/hook/claude/{event}", s.claudeHook)
	mux.HandleFunc("POST /v1/agent/{action}", s.agentTool)
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		s.touch()
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"pid": os.Getpid(), "inflight": s.Engine.Inflight(), "projects": s.Engine.Snapshot(),
		})
	})
	return mux
}

func (s *Server) touch() { s.last.Store(time.Now().UnixNano()) }

func (s *Server) claudeHook(w http.ResponseWriter, r *http.Request) {
	s.touch()
	defer s.touch()
	var req HookRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var p claudePayload
	_ = json.Unmarshal(req.Payload, &p)
	dir := req.ProjectDir
	if dir == "" {
		dir = p.Cwd
	}
	root := core.ResolveRoot(dir)
	if s.duplicate(r.PathValue("event"), req.Payload) {
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(HookResponse{}) // the first copy of this call answers for both
		return
	}

	var text, notice string
	switch r.PathValue("event") {
	case "pre-tool-use":
		// Only bookkeeping: remember which session this tool call belongs to, so
		// the driving agent's MCP tools can be routed by tool-use id. Never blocks.
		s.Engine.ToolUseStarted(p.ToolUseID, p.SessionID)
	case "session-start":
		change := map[string]string{"resume": core.LifecycleResumed, "compact": core.LifecycleCompacted}[p.Source]
		if change == "" {
			change = core.LifecycleStarted // startup, clear, or a source this version doesn't know
		}
		s.Engine.SessionChanged(root, p.Cwd, p.SessionID, change, p.Source)
	case "session-end":
		s.Engine.SessionChanged(root, p.Cwd, p.SessionID, core.LifecycleEnded, p.Reason)
	case "post-tool-use":
		if editTools[p.ToolName] {
			path := p.ToolInput.FilePath
			if path == "" {
				path = p.ToolInput.NotebookPath
			}
			if path != "" {
				s.Engine.FileChanged(root, p.SessionID, path)
			}
		}
		if shellTools[p.ToolName] {
			s.Engine.ShellRan(root, p.SessionID, false)
		}
		if p.ToolName == "AskUserQuestion" {
			if qa := answers(p.ToolResponse); qa != "" {
				s.Engine.TaskClarified(root, p.Cwd, p.SessionID, qa)
			}
		}
		text = s.Engine.Deliver(root, p.SessionID)
		notice = s.Engine.TrustNotice(root, p.SessionID) // an edit may have reached a package with its own config
	case "stop":
		s.Engine.ShellRan(root, p.SessionID, true)
		text = s.Engine.Stop(root, p.SessionID, p.StopHookActive)
	case "stop-required":
		s.Engine.ShellRan(root, p.SessionID, true)
		text = s.Engine.StopRequired(root, p.SessionID, p.StopHookActive, stopKey(req.Payload))
	case "stop-rest":
		resp := HookResponse{Wake: s.Engine.StopRest(root, p.SessionID, stopKey(req.Payload))}
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	case "user-prompt-submit":
		// Plain stdout from UserPromptSubmit is added to the agent's context.
		var resp HookResponse
		if isNotice(p.Prompt) {
			s.Engine.ShellRan(root, p.SessionID, false) // what a background command wrote
			resp.Stdout = s.Engine.Deliver(root, p.SessionID)
		} else {
			s.Engine.Baseline(root, p.SessionID)
			resp.Stdout = s.Engine.TaskStarted(root, p.Cwd, p.SessionID, taskText(p.Prompt))
			if notice := s.Engine.TrustNotice(root, p.SessionID); notice != "" {
				out := map[string]any{"systemMessage": notice} // shown to the user, not the agent
				if resp.Stdout != "" {
					out["hookSpecificOutput"] = map[string]string{"hookEventName": "UserPromptSubmit", "additionalContext": resp.Stdout}
				}
				b, _ := json.Marshal(out)
				resp.Stdout = string(b)
			}
		}
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	default:
		http.Error(w, "unknown event", 404)
		return
	}
	var resp HookResponse
	if text != "" || notice != "" {
		out := map[string]string{}
		if text != "" {
			out["decision"], out["reason"] = "block", text
		}
		if notice != "" {
			out["systemMessage"] = notice
		}
		b, _ := json.Marshal(out)
		resp.Stdout = string(b)
	}
	w.Header().Set("content-type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// Blocks the harness writes itself. It sends them through the same hook as the
// user's messages: finished background work, our own wake-ups, notes on other
// sessions and on pull requests.
var noticeTags = []string{"task-notification", "system-reminder", "side-sessions-event", "ci-monitor-event"}

// isNotice reports whether a prompt holds nothing but those blocks. Such a prompt
// is not a task: advisors shouldn't review it, and it doesn't renew the wake limit.
func isNotice(prompt string) bool {
	return strings.TrimSpace(prompt) != "" && taskText(prompt) == ""
}

// taskText is what a person asked in a prompt, without the blocks the harness adds to it. A message relayed from
// another session can be the task itself (a session started by another gets its work that way), so its words are
// kept, without the wrapper and the harness's note after it.
func taskText(prompt string) string {
	s := prompt
	for _, tag := range noticeTags {
		s = cutBlocks(s, tag)
	}
	if i := strings.Index(s, "<cross-session-message"); i >= 0 {
		if j := strings.Index(s[i:], ">"); j >= 0 {
			if body, _, ok := strings.Cut(s[i+j+1:], "</cross-session-message>"); ok {
				s = s[:i] + body
			}
		}
	}
	return strings.TrimSpace(s)
}

// cutBlocks removes every complete <tag>...</tag> block (with or without attributes) from s.
func cutBlocks(s, tag string) string {
	for {
		i := strings.Index(s, "<"+tag)
		if i < 0 || len(s) <= i+len(tag)+1 || (s[i+len(tag)+1] != '>' && s[i+len(tag)+1] != ' ') {
			return s
		}
		j := strings.Index(s[i:], "</"+tag+">")
		if j < 0 {
			return s
		}
		s = s[:i] + s[i+j+len(tag)+3:]
	}
}

// stopKey pairs the two Stop hooks, which the harness starts at the same time
// with the same input.
func stopKey(payload []byte) string {
	h := sha256.Sum256(payload)
	return hex.EncodeToString(h[:])
}

// AgentRequest is a call from the driving agent's MCP tools.
type AgentRequest struct {
	ProjectDir string `json:"project_dir"`
	Session    string `json:"session,omitempty"`     // CLAUDE_CODE_SESSION_ID when the harness provides it
	ToolUseID  string `json:"tool_use_id,omitempty"` // the harness's id for this tool call (Claude Code: _meta "claudecode/toolUseId")
	Text       string `json:"text"`                  // context, question, reply, or the reason for declining
	Finding    string `json:"finding,omitempty"`     // decline, reply: the finding's id
}

// AgentResponse is returned to the driving agent as the tool result.
type AgentResponse struct {
	Text string `json:"text"`
}

func (s *Server) agentTool(w http.ResponseWriter, r *http.Request) {
	s.touch()
	defer s.touch()
	var req AgentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
		http.Error(w, "text required", 400)
		return
	}
	root := core.ResolveRoot(req.ProjectDir)
	session := s.Engine.AgentSession(req.ToolUseID, req.Session)
	var resp AgentResponse
	switch r.PathValue("action") {
	case "share-context":
		n := s.Engine.ContextShared(root, req.ProjectDir, session, req.Text)
		if n == 0 {
			resp.Text = "No advisors in this project take shared context (none subscribe, or the user hasn't shared \"context\" with them)."
		} else {
			resp.Text = fmt.Sprintf("Shared with %d advisor(s). Anything they want you to know will arrive with your next tool result.", n)
		}
	case "consult":
		resp.Text = s.Engine.Consult(root, req.ProjectDir, session, req.Text)
	case "decline":
		resp.Text = s.Engine.Decline(root, session, req.Finding, req.Text)
	case "reply":
		resp.Text = s.Engine.Reply(root, req.ProjectDir, session, req.Finding, req.Text)
	case "wait-for-advice":
		resp.Text = s.Engine.WaitForAdvice(root, session)
	default:
		http.Error(w, "unknown action", 404)
		return
	}
	w.Header().Set("content-type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// ListenAndServe serves on the unix socket until idle for idleTimeout (0 = never).
// Only one server per TWOCENTS_HOME runs; a second exits with ErrRunning.
// If it cannot start, it records why (see StartError), so clients can say so instead of failing silently.
func (s *Server) ListenAndServe(sock string, idleTimeout time.Duration) error {
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(Home(), "server.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		recordStartError(err)
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return ErrRunning
	}
	if err := prepareSocketDir(sock); err != nil {
		recordStartError(err)
		return err
	}
	_ = os.Remove(sock) // stale socket from a crashed server; we hold the lock
	ln, err := net.Listen("unix", sock)
	if err != nil {
		if len(sock) > maxSocketPath() {
			err = fmt.Errorf("%w: the socket path is %d bytes, over the limit of %d", err, len(sock), maxSocketPath())
		}
		recordStartError(err)
		return err
	}
	clearStartError()
	if s.Started != nil {
		s.Started()
	}
	_ = os.Chmod(sock, 0o600) // only this user may talk to the server
	srv := &http.Server{Handler: s.Handler()}
	if idleTimeout > 0 {
		go func() {
			for range time.Tick(10 * time.Second) {
				idle := time.Since(time.Unix(0, s.last.Load()))
				if idle > idleTimeout && s.Engine.Inflight() == 0 {
					s.Log.Printf("idle for %s, exiting", idle.Round(time.Second))
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					srv.Shutdown(ctx)
					cancel()
					return
				}
			}
		}()
	}
	s.Log.Printf("listening on %s (pid %d)", sock, os.Getpid())
	err = srv.Serve(ln)
	_ = os.Remove(sock)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ErrRunning means another server already owns the socket.
var ErrRunning = fmt.Errorf("twocents server already running")
