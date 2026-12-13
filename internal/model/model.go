// Package model gives LLM advisors a single way to call a model, whether through
// the Anthropic API (respecting gateways via base URL) or a local CLI.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Kizl/skill-issue/internal/core"
)

// Request is one review to run.
type Request struct {
	Advisor, Prompt string
	Model           string // overrides the configured model; "" = use it
}

// Reply is the model's answer and what it took. CostUSD is 0 when unknown:
// Claude Code reports a price, the API and other commands don't.
type Reply struct {
	Text      string
	Model     string
	InTokens  int // including cached
	OutTokens int
	CostUSD   float64
}

// Model completes a single prompt. A failed call may still report what it used.
type Model interface {
	Complete(ctx context.Context, r Request) (Reply, error)
}

// New picks a provider from config. "auto" uses the Anthropic API when
// credentials are present, otherwise a command.
func New(cfg core.ModelConfig) Model {
	if cfg.Provider == "anthropic" ||
		cfg.Provider != "cli" && (os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("ANTHROPIC_AUTH_TOKEN") != "") {
		return newAnthropic(cfg)
	}
	return &CLI{Command: cfg.Command, Name: cfg.Name}
}

// CLI runs a command with the prompt on stdin and reads the answer from stdout.
type CLI struct {
	Command string // "" = Claude Code, set up for a plain completion; may contain {model}
	Name    string
}

const reviewerSystem = "You are a precise code reviewer. Reply with only the JSON asked for."

// claudeArgs calls Claude Code without its agent prompt, tools or MCP servers.
// A review uses none of them, and they are about 29,000 tokens per call. The
// user's settings still load, since their login may be configured there.
func claudeArgs(name string) []string {
	return []string{"claude", "-p", "--model", name, "--tools", "", "--strict-mcp-config", "--no-session-persistence",
		"--system-prompt", reviewerSystem, "--output-format", "json"}
}

func (c *CLI) args(override string) ([]string, error) {
	name := c.Name
	if override != "" {
		name = override
	}
	if strings.TrimSpace(c.Command) == "" {
		return claudeArgs(name), nil
	}
	if override != "" && !strings.Contains(c.Command, "{model}") {
		return nil, fmt.Errorf("the rule asks for model %q, but model.command has no {model} to put it in", override)
	}
	args := SplitCommand(c.Command)
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "{model}", name)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("empty model command")
	}
	return args, nil
}

func (c *CLI) Complete(ctx context.Context, r Request) (Reply, error) {
	args, err := c.args(r.Model)
	if err != nil {
		return Reply{}, err
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(r.Prompt)
	cmd.Dir = os.TempDir() // neutral cwd: don't load the project's agent settings or hooks
	// The reviewer may itself be a coding agent with hooks; make sure our hooks no-op inside it.
	cmd.Env = append(os.Environ(), "SKILL_ISSUE_DISABLE=1", "SKILL_ISSUE_ADVISOR="+r.Advisor)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	rep, failed := parseCLI(out.String())
	if rep.Model == "" {
		rep.Model = c.Command
		if rep.Model == "" {
			rep.Model = c.Name
		}
	}
	if err == nil && failed {
		err = fmt.Errorf("reported an error")
	}
	if err != nil {
		why := errb.String()
		if strings.TrimSpace(why) == "" { // claude -p reports its own errors on stdout
			why = rep.Text
		}
		rep.Text = ""
		return rep, fmt.Errorf("%s: %v: %s", args[0], err, trim(why, 300))
	}
	return rep, nil
}

// parseCLI reads Claude Code's JSON result. Any other output is the answer itself.
func parseCLI(out string) (rep Reply, failed bool) {
	var r struct {
		Type    string                     `json:"type"`
		Result  string                     `json:"result"`
		IsError bool                       `json:"is_error"`
		Cost    float64                    `json:"total_cost_usd"`
		Usage   usage                      `json:"usage"`
		Models  map[string]json.RawMessage `json:"modelUsage"`
	}
	if json.Unmarshal([]byte(out), &r) != nil || r.Type != "result" {
		return Reply{Text: out}, false
	}
	rep = Reply{Text: r.Result, InTokens: r.Usage.in(), OutTokens: r.Usage.Output, CostUSD: r.Cost}
	if len(r.Models) == 1 {
		for name := range r.Models {
			rep.Model = name
		}
	}
	return rep, r.IsError
}

type usage struct {
	Input      int `json:"input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	Output     int `json:"output_tokens"`
}

func (u usage) in() int { return u.Input + u.CacheWrite + u.CacheRead }

// Anthropic calls the Messages API directly. Base URL follows the same
// precedence an agent would use, so calls go through the user's gateway.
type Anthropic struct {
	BaseURL, Name, APIKey, AuthToken string
	Client                           *http.Client
}

func newAnthropic(cfg core.ModelConfig) *Anthropic {
	base := cfg.BaseURL
	for _, env := range []string{"SKILL_ISSUE_UPSTREAM", "ANTHROPIC_BASE_URL"} {
		if base == "" {
			base = os.Getenv(env)
		}
	}
	if base == "" {
		base = "https://api.anthropic.com"
	}
	return &Anthropic{
		BaseURL: strings.TrimRight(base, "/"), Name: cfg.Name,
		APIKey: os.Getenv("ANTHROPIC_API_KEY"), AuthToken: os.Getenv("ANTHROPIC_AUTH_TOKEN"),
		Client: &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second},
	}
}

// maxTokens covers thinking as well as the answer: current models think by
// default, and a reply cut off midway would read as "no findings".
const maxTokens = 16000

func (a *Anthropic) Complete(ctx context.Context, r Request) (Reply, error) {
	rep := Reply{Model: a.Name}
	if r.Model != "" {
		rep.Model = r.Model
	}
	body, _ := json.Marshal(map[string]any{
		"model":      rep.Model,
		"max_tokens": maxTokens,
		"system":     reviewerSystem,
		"messages":   []map[string]string{{"role": "user", "content": r.Prompt}},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", a.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return rep, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-skill-issue-advisor", r.Advisor) // lets gateways attribute and cap advisor spend
	if a.APIKey != "" {
		req.Header.Set("x-api-key", a.APIKey)
	} else if a.AuthToken != "" {
		req.Header.Set("authorization", "Bearer "+a.AuthToken)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return rep, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return rep, fmt.Errorf("anthropic API %d: %s", resp.StatusCode, trim(string(raw), 300))
	}
	var m struct {
		Content []struct {
			Type, Text string
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      usage  `json:"usage"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return rep, err
	}
	rep.InTokens, rep.OutTokens = m.Usage.in(), m.Usage.Output
	if m.StopReason == "max_tokens" || m.StopReason == "refusal" {
		return rep, fmt.Errorf("no complete answer from %s: stop_reason %s", rep.Model, m.StopReason)
	}
	for _, c := range m.Content {
		if c.Type == "text" {
			rep.Text += c.Text
		}
	}
	return rep, nil
}

// SplitCommand splits a command line, honoring single and double quotes.
func SplitCommand(s string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	inArg := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inArg = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
