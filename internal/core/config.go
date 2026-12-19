package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Config is layered from ~/.twocents/config.json, the repo's
// .twocents/config.json and any nested .twocents/ folders on the way to
// the edited file. Every field is optional.
type Config struct {
	MaxParallel     int `json:"max_parallel"`      // concurrent advisor calls per project
	MaxPerDelivery  int `json:"max_per_delivery"`  // attention budget per tool call
	StopWaitSeconds int `json:"stop_wait_seconds"` // how long Stop waits for in-flight reviews
	// StopWaitsFor says which advisors that report they are still working make Stop wait for them: "required"
	// (those whose findings the user made required), "all", or "none". An advisor's wait_at_stop overrides it.
	StopWaitsFor    string `json:"stop_waits_for"`
	TaskStartWaitMs int    `json:"task_start_wait_ms"` // how long a new task waits for early advice
	ConsultWaitMs   int    `json:"consult_wait_ms"`    // how long consult waits for answers
	// WaitForAdviceSeconds caps how long the agent's wait_for_advice tool waits for working advisors.
	WaitForAdviceSeconds int         `json:"wait_for_advice_seconds"`
	MaxDiffChars         int         `json:"max_diff_chars"`
	Rules                RulesConfig `json:"rules"`
	Model                ModelConfig `json:"model"`
	// Advisors are external MCP servers, keyed by name, in the same shape as an
	// mcpServers entry plus twocents-specific consent and enforcement settings.
	Advisors map[string]AdvisorConfig `json:"advisors"`
	// Registry is the MCP Registry used for packaged advisors (default: the official one).
	Registry string `json:"registry,omitempty"`

	// Audit controls the local record of reviews. Only the user's own config is read.
	Audit AuditConfig `json:"audit"`
	// State controls how long each session's findings are kept on disk, so the agent can still reply to or decline
	// them after the server restarts. Only the user's own config is read.
	State StateConfig `json:"state"`

	// Origins records the scope directory each advisor was configured in
	// (the user's Home() or a .twocents/ folder); its lockfile lives there.
	Origins map[string]string `json:"-"`
	// ScopeDirs is the chain this config was loaded from, lowest priority first.
	ScopeDirs []string `json:"-"`
	// Untrusted lists the scopes with settings the user hasn't approved. Those settings aren't in this config.
	Untrusted []string `json:"-"`
}

// Home is twocents's per-user directory ($TWOCENTS_HOME or ~/.twocents).
// It holds the user-level config.json and advisors.lock, the socket and the cache.
func Home() string {
	if h := os.Getenv("TWOCENTS_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".twocents")
}

// AuditConfig configures the audit log under Home()/audit.
type StateConfig struct {
	KeepDays int `json:"keep_days"` // forget a session this long after it was last saved; 0 = never
}

type AuditConfig struct {
	Disabled bool `json:"disabled"`
	KeepDays int  `json:"keep_days"` // delete daily records older than this; 0 = keep forever
}

// RulesConfig configures the built-in rules advisor.
type RulesConfig struct {
	Enabled            *bool    `json:"enabled"`
	Dirs               []string `json:"dirs"` // relative to repo, or absolute / ~
	MaxRulesPerEvent   int      `json:"max_rules_per_event"`
	DefaultEnforcement string   `json:"default_enforcement"`
	Threshold          float64  `json:"threshold"` // the least confidence a rule finding needs to be passed on
}

// ModelConfig selects how LLM advisors reach a model.
type ModelConfig struct {
	Provider       string `json:"provider"` // auto | anthropic | cli
	Name           string `json:"name"`     // model id, or any name Claude Code accepts (e.g. "haiku")
	Command        string `json:"command"`  // for the cli provider: prompt on stdin, {model} = name. "" = Claude Code
	BaseURL        string `json:"base_url"` // upstream; default ANTHROPIC_BASE_URL or api.anthropic.com
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// AdvisorConfig configures one external advisor.
type AdvisorConfig struct {
	URL         string            `json:"url,omitempty"`     // a running advisor over MCP streamable HTTP
	Headers     map[string]string `json:"headers,omitempty"` // for url advisors; ${VAR} expands from the environment
	Package     string            `json:"package,omitempty"` // registry name; installed and locked by `twocents add`
	Update      string            `json:"update,omitempty"`  // pin | patch | minor | latest (default pin)
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
	Disabled    bool              `json:"disabled"`
	Share       []string          `json:"share"`                  // extra data the user consents to send: "prompt", "context"
	Enforcement string            `json:"enforcement"`            // override for this advisor's violations
	WaitAtStop  *bool             `json:"wait_at_stop,omitempty"` // overrides stop_waits_for for this advisor
	// MaxUnpromptedPerTurn caps the advice this advisor may send without being asked, per user request. 0 = no limit.
	MaxUnpromptedPerTurn int `json:"max_unprompted_per_turn,omitempty"`
	// Debug asks the advisor to say why it did what it did on each review, including why it said nothing. For
	// developing advisors: the lines go only to the audit (twocents audit show), never to the agent.
	Debug bool `json:"debug,omitempty"`
}

// Shares reports whether the user consented to send kind of data to this advisor.
func (a AdvisorConfig) Shares(kind string) bool {
	for _, s := range a.Share {
		if s == kind {
			return true
		}
	}
	return false
}

// DefaultConfig returns the built-in defaults.
func DefaultConfig() Config {
	return Config{
		MaxParallel:          4,
		MaxPerDelivery:       5,
		StopWaitSeconds:      90,
		StopWaitsFor:         Required,
		TaskStartWaitMs:      3000,
		ConsultWaitMs:        20000,
		WaitForAdviceSeconds: 120,
		MaxDiffChars:         20000,
		Rules: RulesConfig{
			Dirs:               []string{".twocents/rules", ".claude/skills"},
			MaxRulesPerEvent:   8,
			DefaultEnforcement: Advisory,
			Threshold:          0.7,
		},
		Audit: AuditConfig{KeepDays: 90},
		State: StateConfig{KeepDays: 7},
		Model: ModelConfig{
			Provider:       "auto",
			Name:           "claude-haiku-5-5",
			TimeoutSeconds: 120,
		},
	}
}

// LoadConfig loads the config for the repo root: the user's config, then the
// repo's .twocents/config.json.
func LoadConfig(root string) (Config, error) {
	return LoadConfigChain(ScopeChain(root, root))
}

// LoadConfigChain layers config.json from each scope directory over the
// defaults, lowest priority first. A later scope's advisor with the same name
// replaces an earlier one; later scalar settings win. Outside the user's own
// Home(), settings that need approval are left out until they have it (trust.go).
func LoadConfigChain(chain []string) (Config, error) {
	cfg := DefaultConfig()
	cfg.Origins = map[string]string{}
	cfg.ScopeDirs = chain
	var firstErr error
	for _, dir := range chain {
		path := filepath.Join(dir, "config.json")
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err == nil {
			var own Config // this scope alone; a wrong type in one field doesn't stop the others loading
			_ = json.Unmarshal(b, &own)
			before := cfg
			cfg.Advisors = maps.Clone(cfg.Advisors)
			cfg.Rules.Dirs = slices.Clone(cfg.Rules.Dirs)
			err = json.Unmarshal(b, &cfg)
			a, digest := asksOf(dir, own)
			if digest != "" && dir != filepath.Clean(Home()) && !trusted(dir, digest) {
				cfg.Untrusted = append(cfg.Untrusted, dir)
				cfg.Advisors, cfg.Registry = before.Advisors, before.Registry
				cfg.Model.Command, cfg.Model.BaseURL = before.Model.Command, before.Model.BaseURL
				if len(a.Dirs) > 0 {
					cfg.Rules.Dirs = before.Rules.Dirs
				}
			} else {
				for name := range own.Advisors {
					cfg.Origins[name] = dir
				}
			}
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", path, err)
		}
	}
	cfg.ScopeDirs = chain
	return cfg, firstErr
}

// RulesEnabled reports whether the rules advisor is on (default true).
func (c Config) RulesEnabled() bool { return c.Rules.Enabled == nil || *c.Rules.Enabled }
