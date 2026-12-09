package pkgmgr

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Installed describes how to launch an installed advisor. It is saved as
// install.json in the advisor's cache directory.
type Installed struct {
	Server       string            `json:"server"`
	Version      string            `json:"version"`
	RegistryType string            `json:"registryType"`
	Identifier   string            `json:"identifier"`
	Integrity    string            `json:"integrity,omitempty"`
	Command      string            `json:"command"`
	Args         []string          `json:"args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
}

// Installer installs one registry type into an empty directory.
type Installer interface {
	Available() error // nil if the tooling this installer needs is present
	Install(ctx context.Context, pkg Package, dir string) (*Installed, error)
}

// DefaultInstallers returns the supported installers by registry type.
func DefaultInstallers() map[string]Installer {
	return map[string]Installer{"npm": npmInstaller{}, "pypi": pypiInstaller{}, "mcpb": mcpbInstaller{Client: &http.Client{Timeout: 10 * time.Minute}}}
}

// preference order when a server publishes several package types
var typeOrder = []string{"mcpb", "npm", "pypi"}

func run(ctx context.Context, dir string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, tail(string(out), 1500))
	}
	return nil
}

func tail(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// packageArgs turns server.json packageArguments into argv.
func packageArgs(pkg Package) []string {
	var out []string
	for _, a := range pkg.PackageArguments {
		switch a.Type {
		case "named":
			out = append(out, a.Name)
			if a.Value != "" {
				out = append(out, a.Value)
			}
		default:
			if a.Value != "" {
				out = append(out, a.Value)
			}
		}
	}
	return out
}

// --- npm -------------------------------------------------------------------

type npmInstaller struct{}

func (npmInstaller) Available() error {
	_, err := exec.LookPath("npm")
	return err
}

func (npmInstaller) Install(ctx context.Context, pkg Package, dir string) (*Installed, error) {
	// --ignore-scripts: advisors see your code, so install-time scripts don't run.
	if err := run(ctx, dir, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", "--ignore-scripts",
		"--save-exact", pkg.Identifier+"@"+pkg.Version); err != nil {
		return nil, err
	}
	pkgDir := filepath.Join(dir, "node_modules", filepath.FromSlash(pkg.Identifier))
	var pj struct {
		Bin json.RawMessage `json:"bin"`
	}
	b, err := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return nil, err
	}
	json.Unmarshal(b, &pj)
	bin := ""
	var single string
	var many map[string]string
	if json.Unmarshal(pj.Bin, &single) == nil && single != "" {
		bin = baseName(pkg.Identifier)
	} else if json.Unmarshal(pj.Bin, &many) == nil && len(many) > 0 {
		if _, ok := many[baseName(pkg.Identifier)]; ok {
			bin = baseName(pkg.Identifier)
		} else {
			keys := make([]string, 0, len(many))
			for k := range many {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			bin = keys[0]
		}
	}
	if bin == "" {
		return nil, fmt.Errorf("npm package %s declares no bin to run", pkg.Identifier)
	}
	in := &Installed{Command: filepath.Join(dir, "node_modules", ".bin", bin), Args: packageArgs(pkg)}
	var lock struct {
		Packages map[string]struct {
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package-lock.json")); err == nil && json.Unmarshal(b, &lock) == nil {
		in.Integrity = lock.Packages["node_modules/"+pkg.Identifier].Integrity
	}
	return in, nil
}

func baseName(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// --- PyPI ------------------------------------------------------------------

type pypiInstaller struct{}

func (pypiInstaller) Available() error {
	if _, err := exec.LookPath("uv"); err == nil {
		return nil
	}
	_, err := exec.LookPath("python3")
	return err
}

var pyNorm = regexp.MustCompile(`[-_.]+`)

func (pypiInstaller) Install(ctx context.Context, pkg Package, dir string) (*Installed, error) {
	venv := filepath.Join(dir, "venv")
	py := filepath.Join(venv, "bin", "python")
	spec := pkg.Identifier + "==" + pkg.Version
	if _, err := exec.LookPath("uv"); err == nil {
		if err := run(ctx, dir, "uv", "venv", "--quiet", venv); err != nil {
			return nil, err
		}
		if err := run(ctx, dir, "uv", "pip", "install", "--quiet", "--python", py, spec); err != nil {
			return nil, err
		}
	} else {
		if err := run(ctx, dir, "python3", "-m", "venv", venv); err != nil {
			return nil, err
		}
		if err := run(ctx, dir, filepath.Join(venv, "bin", "pip"), "install", "--quiet", spec); err != nil {
			return nil, err
		}
	}
	// Find the console script: prefer one named like the package.
	want := pyNorm.ReplaceAllString(strings.ToLower(pkg.Identifier), "-")
	entries, _ := os.ReadDir(filepath.Join(venv, "bin"))
	var candidates []string
	for _, e := range entries {
		n := e.Name()
		if pyNorm.ReplaceAllString(strings.ToLower(n), "-") == want {
			return &Installed{Command: filepath.Join(venv, "bin", n), Args: packageArgs(pkg)}, nil
		}
		if !strings.HasPrefix(n, "python") && !strings.HasPrefix(n, "pip") && !strings.HasPrefix(n, "activate") &&
			!strings.HasPrefix(n, "deactivate") && !strings.HasPrefix(n, "pydoc") && !strings.HasSuffix(n, ".py") {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 1 {
		return &Installed{Command: filepath.Join(venv, "bin", candidates[0]), Args: packageArgs(pkg)}, nil
	}
	return nil, fmt.Errorf("pypi package %s: can't tell which script runs the server (found %v); set \"command\" in config", pkg.Identifier, candidates)
}

// --- MCPB bundle -----------------------------------------------------------

type mcpbInstaller struct{ Client *http.Client }

func (mcpbInstaller) Available() error { return nil }

const maxBundle = 500 << 20

func (m mcpbInstaller) Install(ctx context.Context, pkg Package, dir string) (*Installed, error) {
	if pkg.FileSHA256 == "" {
		return nil, fmt.Errorf("mcpb package %s has no fileSha256; refusing to install unverified code", pkg.Identifier)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", pkg.Identifier, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: HTTP %d", pkg.Identifier, resp.StatusCode)
	}
	zipPath := filepath.Join(dir, "bundle.mcpb")
	f, err := os.Create(zipPath)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxBundle+1))
	f.Close()
	if err != nil {
		return nil, err
	}
	if n > maxBundle {
		return nil, fmt.Errorf("bundle larger than %d MB", maxBundle>>20)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, pkg.FileSHA256) {
		return nil, fmt.Errorf("sha256 mismatch for %s: got %s, registry says %s", pkg.Identifier, sum, pkg.FileSHA256)
	}
	root := filepath.Join(dir, "bundle")
	if err := unzip(zipPath, root); err != nil {
		return nil, err
	}
	in, err := fromManifest(root)
	if err != nil {
		return nil, err
	}
	in.Args = append(in.Args, packageArgs(pkg)...)
	in.Integrity = "sha256-" + sum
	return in, nil
}

func unzip(src, dst string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer r.Close()
	dst, _ = filepath.Abs(dst)
	for _, f := range r.File {
		p := filepath.Join(dst, filepath.FromSlash(f.Name))
		if p != dst && !strings.HasPrefix(p, dst+string(os.PathSeparator)) {
			return fmt.Errorf("bundle entry %q escapes the install directory", f.Name)
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(p, 0o755)
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundle entry %q is a symlink; not allowed", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm() | 0o600
		out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, io.LimitReader(rc, maxBundle))
		rc.Close()
		out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// fromManifest reads an MCPB manifest.json and builds the launch command.
func fromManifest(root string) (*Installed, error) {
	b, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("bundle has no manifest.json: %w", err)
	}
	var m struct {
		Server struct {
			Type       string `json:"type"` // binary | node | python
			EntryPoint string `json:"entry_point"`
			MCPConfig  *struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			} `json:"mcp_config"`
		} `json:"server"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	sub := func(s string) string { return strings.ReplaceAll(s, "${__dirname}", root) }
	in := &Installed{}
	if c := m.Server.MCPConfig; c != nil && c.Command != "" {
		in.Command = sub(c.Command)
		for _, a := range c.Args {
			in.Args = append(in.Args, sub(a))
		}
		if len(c.Env) > 0 {
			in.Env = map[string]string{}
			for k, v := range c.Env {
				in.Env[k] = sub(v)
			}
		}
	} else {
		entry := filepath.Join(root, filepath.FromSlash(m.Server.EntryPoint))
		switch m.Server.Type {
		case "node":
			in.Command, in.Args = "node", []string{entry}
		case "python":
			in.Command, in.Args = "python3", []string{entry}
		case "binary", "":
			in.Command = entry
		default:
			return nil, fmt.Errorf("unsupported bundle server type %q", m.Server.Type)
		}
	}
	if strings.HasPrefix(in.Command, root) {
		os.Chmod(in.Command, 0o755)
	}
	return in, nil
}
