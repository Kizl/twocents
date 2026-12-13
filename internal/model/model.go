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

// Model completes a single prompt.
type Model interface {
	Complete(ctx context.Context, advisor, prompt string) (string, error)
}

// New picks a provider from config. "auto" uses the Anthropic API when
// credentials are present, otherwise the CLI command.
func New(cfg core.ModelConfig) Model {
	switch cfg.Provider {
	case "anthropic":
		return newAnthropic(cfg)
	case "cli":
		return &CLI{Command: cfg.Command}
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("ANTHROPIC_AUTH_TOKEN") != "" {
		return newAnthropic(cfg)
	}
	return &CLI{Command: cfg.Command}
}

// CLI runs a command with the prompt on stdin and returns stdout.
type CLI struct{ Command string }

// ID names the model for the audit log.
func (c *CLI) ID() string { return c.Command }

func (c *CLI) Complete(ctx context.Context, advisor, prompt string) (string, error) {
	args := SplitCommand(c.Command)
	if len(args) == 0 {
		return "", fmt.Errorf("empty model command")
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Dir = os.TempDir() // neutral cwd: don't load the project's agent settings or hooks
	// The reviewer may itself be a coding agent with hooks; make sure our hooks no-op inside it.
	cmd.Env = append(os.Environ(), "SKILL_ISSUE_DISABLE=1", "SKILL_ISSUE_ADVISOR="+advisor)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		why := errb.String()
		if strings.TrimSpace(why) == "" { // claude -p reports its own errors on stdout
			why = out.String()
		}
		return "", fmt.Errorf("%s: %v: %s", args[0], err, trim(why, 300))
	}
	return out.String(), nil
}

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

// ID names the model for the audit log.
func (a *Anthropic) ID() string { return a.Name }

func (a *Anthropic) Complete(ctx context.Context, advisor, prompt string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":      a.Name,
		"max_tokens": 1024,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", a.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-skill-issue-advisor", advisor) // lets gateways attribute and cap advisor spend
	if a.APIKey != "" {
		req.Header.Set("x-api-key", a.APIKey)
	} else if a.AuthToken != "" {
		req.Header.Set("authorization", "Bearer "+a.AuthToken)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("anthropic API %d: %s", resp.StatusCode, trim(string(raw), 300))
	}
	var r struct {
		Content []struct {
			Type, Text string
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String(), nil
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
