// Package systemd implements the updater runtime for baremetal Debian/Ubuntu and Proxmox LXC installations
// using apt-get (.deb packages) and systemctl.
package systemd

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Runner executes a command and returns its combined stdout/stderr.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// ServiceSpec maps a logical compose service name to its Debian package, systemd unit, and local health endpoint.
type ServiceSpec struct {
	Package   string
	EnvVar    string
	Unit      string
	HealthURL string
}

// DefaultServices maps Flixer's logical service names to their Debian/systemd counterparts.
var DefaultServices = map[string]ServiceSpec{
	"api":            {Package: "flixer", EnvVar: "FLIXER_VERSION", Unit: "flixer-api", HealthURL: "http://127.0.0.1:8081/healthz"},
	"web":            {Package: "flixer-web", EnvVar: "WEB_VERSION", Unit: "nginx", HealthURL: "http://127.0.0.1:80/healthz"},
	"streamer":       {Package: "flixer-streamer", EnvVar: "STREAMER_VERSION", Unit: "flixer-streamer", HealthURL: "http://127.0.0.1:8091/streamer/healthz"},
	"indexer":        {Package: "flixer-indexer", EnvVar: "INDEXER_VERSION", Unit: "flixer-indexer", HealthURL: "http://127.0.0.1:8092/health"},
	"ai":             {Package: "flixer-ai", EnvVar: "AI_VERSION", Unit: "flixer-ai", HealthURL: "http://127.0.0.1:8094/healthz"},
	"logger":         {Package: "flixer-logger", EnvVar: "LOGGER_VERSION", Unit: "flixer-logger", HealthURL: "https://127.0.0.1:8098/api/health/ready"},
	"proxy":          {Package: "nginx", EnvVar: "", Unit: "nginx", HealthURL: "http://127.0.0.1:80/healthz"},
	"flixer-updater": {Package: "flixer-updater", EnvVar: "", Unit: "flixer-updater", HealthURL: "http://127.0.0.1:8093/health"},
}

// CLI manages Flixer services via apt-get and systemctl.
type CLI struct {
	stateDir string
	runner   Runner
	http     *http.Client
	services map[string]ServiceSpec
}

// New creates a systemd/apt backend.
func New(stateDir string, runner Runner) *CLI {
	if runner == nil {
		runner = ExecRunner
	}
	return &CLI{
		stateDir: stateDir,
		runner:   runner,
		http: &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // local logger self-signed cert
			},
		},
		services: DefaultServices,
	}
}

// Compose translates updater Compose calls ("pull", "up", "stop", "restart") into apt-get and systemctl commands.
func (c *CLI) Compose(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("empty command")
	}
	versions := readVersionsEnv(filepath.Join(c.stateDir, "versions.env"))
	switch args[0] {
	case "pull":
		return c.pull(ctx, args[1:], versions)
	case "up":
		services := stripFlags(args[1:], "--detach", "--no-deps")
		return c.up(ctx, services, versions)
	case "stop":
		return c.systemctl(ctx, "stop", args[1:])
	case "restart":
		return c.systemctl(ctx, "restart", args[1:])
	default:
		return "", fmt.Errorf("unsupported systemd backend action %q", args[0])
	}
}

// Health checks systemctl active status and probes the service's local HTTP health endpoint.
func (c *CLI) Health(ctx context.Context, service string) (string, error) {
	spec, ok := c.services[service]
	if !ok {
		return "none", nil
	}
	out, err := c.runner(ctx, "systemctl", "is-active", spec.Unit)
	if err != nil || strings.TrimSpace(out) != "active" {
		if strings.TrimSpace(out) == "activating" {
			return "starting", nil
		}
		return "unhealthy", nil
	}
	if spec.HealthURL == "" {
		return "healthy", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.HealthURL, nil)
	if err != nil {
		return "unhealthy", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "starting", nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return "healthy", nil
	}
	return "starting", nil
}

// SelfUpdate checks if a newer flixer-updater .deb is available in apt and upgrades/restarts it.
func (c *CLI) SelfUpdate(ctx context.Context) (bool, error) {
	if _, err := c.runner(ctx, "apt-get", "update", "-qq"); err != nil {
		return false, fmt.Errorf("apt-get update: %w", err)
	}
	out, err := c.runner(ctx, "apt-get", "-o", "Dpkg::Options::=--force-unsafe-io", "install", "-y", "--only-upgrade", "flixer-updater")
	if err != nil {
		return false, fmt.Errorf("apt-get install flixer-updater: %s: %w", out, err)
	}
	if strings.Contains(out, "0 upgraded") {
		return false, nil
	}
	// Trigger async restart so the current HTTP handler can still return or let systemd restart cleanly.
	_, _ = c.runner(ctx, "systemctl", "restart", "--no-block", "flixer-updater")
	return true, nil
}

func (c *CLI) pull(ctx context.Context, services []string, versions map[string]string) (string, error) {
	if out, err := c.runner(ctx, "apt-get", "update", "-qq"); err != nil {
		return out, fmt.Errorf("apt-get update: %s: %w", out, err)
	}
	pkgs := c.packageTargets(services, versions)
	if len(pkgs) == 0 {
		return "", nil
	}
	args := append([]string{"install", "-y", "--download-only", "--allow-downgrades"}, pkgs...)
	out, err := c.runner(ctx, "apt-get", args...)
	if err != nil {
		return out, fmt.Errorf("apt-get download %v: %s: %w", pkgs, out, err)
	}
	return out, nil
}

func (c *CLI) up(ctx context.Context, services []string, versions map[string]string) (string, error) {
	pkgs := c.packageTargets(services, versions)
	if len(pkgs) > 0 {
		args := append([]string{"-o", "Dpkg::Options::=--force-unsafe-io", "install", "-y", "--allow-downgrades"}, pkgs...)
		if out, err := c.runner(ctx, "apt-get", args...); err != nil {
			return out, fmt.Errorf("apt-get install %v: %s: %w", pkgs, out, err)
		}
	}
	for _, svc := range services {
		spec, ok := c.services[svc]
		if !ok || spec.Unit == "" {
			continue
		}
		action := "restart"
		if svc == "web" {
			action = "reload"
		}
		if out, err := c.runner(ctx, "systemctl", action, spec.Unit); err != nil {
			return out, fmt.Errorf("systemctl %s %s: %s: %w", action, spec.Unit, out, err)
		}
	}
	return "", nil
}

func (c *CLI) systemctl(ctx context.Context, action string, services []string) (string, error) {
	var units []string
	for _, svc := range services {
		if spec, ok := c.services[svc]; ok && spec.Unit != "" {
			units = append(units, spec.Unit)
		}
	}
	if len(units) == 0 {
		return "", nil
	}
	args := append([]string{action}, units...)
	out, err := c.runner(ctx, "systemctl", args...)
	if err != nil {
		return out, fmt.Errorf("systemctl %s %v: %s: %w", action, units, out, err)
	}
	return out, nil
}

func (c *CLI) packageTargets(services []string, versions map[string]string) []string {
	var pkgs []string
	for _, svc := range services {
		spec, ok := c.services[svc]
		if !ok || spec.Package == "" {
			continue
		}
		if spec.EnvVar != "" {
			if ver := strings.TrimSpace(versions[spec.EnvVar]); ver != "" {
				pkgs = append(pkgs, spec.Package+"="+ver)
				continue
			}
		}
		pkgs = append(pkgs, spec.Package)
	}
	return pkgs
}

func stripFlags(args []string, flags ...string) []string {
	skip := map[string]bool{}
	for _, f := range flags {
		skip[f] = true
	}
	var out []string
	for _, a := range args {
		if !skip[a] {
			out = append(out, a)
		}
	}
	return out
}

func readVersionsEnv(path string) map[string]string {
	result := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return result
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			result[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return result
}
