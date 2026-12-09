// Package pkgmgr installs, locks and updates advisors published as MCP servers.
//
// It is deliberately thin: the MCP Registry (or any registry implementing the
// same API) is the catalog, npm / PyPI / MCPB bundles hold the code, and
// skill-issue only resolves versions, installs into a local cache, and records
// exact versions in a lockfile the team commits.
package pkgmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultRegistry is the official MCP Registry.
const DefaultRegistry = "https://registry.modelcontextprotocol.io"

// Server is the subset of server.json we use.
type Server struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Version     string    `json:"version"`
	Packages    []Package `json:"packages"`
	Repository  *struct {
		URL string `json:"url"`
	} `json:"repository,omitempty"`
}

// Package is one installable distribution of a server.
type Package struct {
	RegistryType    string `json:"registryType"` // npm | pypi | mcpb (oci, nuget, cargo: not yet)
	RegistryBaseURL string `json:"registryBaseUrl,omitempty"`
	Identifier      string `json:"identifier"`
	Version         string `json:"version"`
	FileSHA256      string `json:"fileSha256,omitempty"`
	RuntimeHint     string `json:"runtimeHint,omitempty"`
	Transport       struct {
		Type string `json:"type"`
	} `json:"transport"`
	PackageArguments []Argument `json:"packageArguments,omitempty"`
	EnvironmentVars  []EnvVar   `json:"environmentVariables,omitempty"`
}

// Argument is a positional or named argument from server.json.
type Argument struct {
	Type  string `json:"type"` // positional | named
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

// EnvVar describes an environment variable the server reads.
type EnvVar struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IsRequired  bool   `json:"isRequired,omitempty"`
	IsSecret    bool   `json:"isSecret,omitempty"`
	Default     string `json:"default,omitempty"`
}

// Registry reads server metadata from an MCP Registry API (v0.1).
type Registry struct {
	BaseURL string
	Client  *http.Client
}

// NewRegistry uses base, then $SKILL_ISSUE_REGISTRY, then the official registry.
func NewRegistry(base string) *Registry {
	if base == "" {
		base = os.Getenv("SKILL_ISSUE_REGISTRY")
	}
	if base == "" {
		base = DefaultRegistry
	}
	return &Registry{BaseURL: strings.TrimRight(base, "/"), Client: &http.Client{Timeout: 20 * time.Second}}
}

// Get returns one version of a server ("latest" for the newest).
func (r *Registry) Get(ctx context.Context, name, version string) (*Server, error) {
	var raw json.RawMessage
	p := fmt.Sprintf("/v0.1/servers/%s/versions/%s", url.PathEscape(name), url.PathEscape(version))
	if err := r.get(ctx, p, &raw); err != nil {
		return nil, err
	}
	return decodeServer(raw)
}

// Versions lists every published version of a server.
func (r *Registry) Versions(ctx context.Context, name string) ([]string, error) {
	var out []string
	cursor := ""
	for page := 0; page < 50; page++ {
		p := fmt.Sprintf("/v0.1/servers/%s/versions", url.PathEscape(name))
		if cursor != "" {
			p += "?cursor=" + url.QueryEscape(cursor)
		}
		var resp struct {
			Servers  []json.RawMessage `json:"servers"`
			Versions []json.RawMessage `json:"versions"`
			Metadata struct {
				NextCursor string `json:"nextCursor"`
			} `json:"metadata"`
		}
		if err := r.get(ctx, p, &resp); err != nil {
			return nil, err
		}
		for _, item := range append(resp.Servers, resp.Versions...) {
			if s, err := decodeServer(item); err == nil && s.Version != "" {
				out = append(out, s.Version)
			}
		}
		if resp.Metadata.NextCursor == "" {
			break
		}
		cursor = resp.Metadata.NextCursor
	}
	return out, nil
}

// decodeServer accepts both {"server": {...}, "_meta": {...}} and a bare server.json.
func decodeServer(raw json.RawMessage) (*Server, error) {
	var wrapped struct {
		Server *Server `json:"server"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Server != nil && wrapped.Server.Name != "" {
		return wrapped.Server, nil
	}
	var s Server
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.Name == "" {
		return nil, fmt.Errorf("registry response has no server")
	}
	return &s, nil
}

func (r *Registry) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", r.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("accept", "application/json")
	resp, err := r.Client.Do(req)
	if err != nil {
		return fmt.Errorf("registry %s: %w", r.BaseURL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode == 404 {
		return fmt.Errorf("not found in registry %s", r.BaseURL)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("registry %s: HTTP %d: %.200s", r.BaseURL, resp.StatusCode, body)
	}
	return json.Unmarshal(body, v)
}
