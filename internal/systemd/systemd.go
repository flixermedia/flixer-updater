// Package systemd implements the updater runtime for baremetal Debian/Ubuntu and Proxmox LXC installations
// using apt-get (.deb packages) and systemctl.
package systemd

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	"streamer":       {Package: "flixer-streamer", EnvVar: "STREAMER_VERSION", Unit: "flixer-streamer", HealthURL: "http://127.0.0.1:8091/healthz"},
	"indexer":        {Package: "flixer-indexer", EnvVar: "INDEXER_VERSION", Unit: "flixer-indexer", HealthURL: "http://127.0.0.1:8092/healthz"},
	"fetcher":        {Package: "flixer-fetcher", EnvVar: "FETCHER_VERSION", Unit: "flixer-fetcher", HealthURL: "http://127.0.0.1:8099/healthz"},
	"ai":             {Package: "flixer-ai", EnvVar: "AI_VERSION", Unit: "flixer-ai", HealthURL: "http://127.0.0.1:8094/healthz"},
	"logger":         {Package: "flixer-logger", EnvVar: "LOGGER_VERSION", Unit: "flixer-logger", HealthURL: "https://127.0.0.1:8098/readyz"},
	"proxy":          {Package: "nginx", EnvVar: "", Unit: "nginx", HealthURL: "http://127.0.0.1:80/healthz"},
	"flixer-updater": {Package: "flixer-updater", EnvVar: "", Unit: "flixer-updater", HealthURL: "http://127.0.0.1:8093/healthz"},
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
				TLSClientConfig: &tls.Config{
					MinVersion:         tls.VersionTLS12,
					InsecureSkipVerify: true, // verified via VerifyConnection below
					VerifyConnection: func(cs tls.ConnectionState) error {
						if cs.ServerName == "127.0.0.1" || cs.ServerName == "localhost" || cs.ServerName == "::1" || cs.ServerName == "" {
							return nil
						}
						opts := x509.VerifyOptions{
							DNSName:       cs.ServerName,
							Intermediates: x509.NewCertPool(),
						}
						for _, cert := range cs.PeerCertificates[1:] {
							opts.Intermediates.AddCert(cert)
						}
						_, err := cs.PeerCertificates[0].Verify(opts)
						return err
					},
				},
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

// SelfUpdate checks if a newer flixer-updater .deb is available in apt (or staged beta .deb) and upgrades/restarts it.
func (c *CLI) SelfUpdate(ctx context.Context) (bool, error) {
	staged := c.stagedDebPath("flixer-updater")
	if _, err := os.Stat(staged); err == nil {
		out, installErr := c.runner(ctx, "apt-get", "-o", "Dpkg::Options::=--force-unsafe-io", "install", "-y", "--allow-downgrades", staged)
		_ = os.Remove(staged)
		if installErr != nil {
			return false, fmt.Errorf("apt-get install staged flixer-updater: %s: %w", out, installErr)
		}
		_, _ = c.runner(ctx, "systemctl", "restart", "--no-block", "flixer-updater")
		return true, nil
	}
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

var componentToService = map[string]string{
	"flixer":   "api",
	"web":      "web",
	"streamer": "streamer",
	"indexer":  "indexer",
	"fetcher":  "fetcher",
	"ai":       "ai",
	"logger":   "logger",
	"updater":  "flixer-updater",
}

func (c *CLI) betaDebDir() string {
	return filepath.Join(c.stateDir, "beta-debs")
}

func (c *CLI) stagedDebPath(pkg string) string {
	return filepath.Join(c.betaDebDir(), pkg+".deb")
}

// StageBetaDebs downloads private beta .deb assets for the host architecture into <stateDir>/beta-debs.
func (c *CLI) StageBetaDebs(ctx context.Context, assets map[string]map[string]string, bearerToken string) error {
	if err := os.MkdirAll(c.betaDebDir(), 0o755); err != nil {
		return err
	}
	arch := runtime.GOARCH
	client := &http.Client{Timeout: 10 * time.Minute}
	for component, byArch := range assets {
		svcName, ok := componentToService[component]
		if !ok {
			continue
		}
		spec, ok := c.services[svcName]
		if !ok || spec.Package == "" {
			continue
		}
		assetURL := strings.TrimSpace(byArch[arch])
		if assetURL == "" {
			return fmt.Errorf("no beta .deb asset for %s (%s)", component, arch)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
		if err != nil {
			return err
		}
		if bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("User-Agent", "flixer-updater")
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("download %s beta deb: %w", component, err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return fmt.Errorf("download %s beta deb: status %d", component, resp.StatusCode)
		}
		dest := c.stagedDebPath(spec.Package)
		tmp := dest + ".tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		_, copyErr := io.Copy(f, resp.Body)
		closeErr := f.Close()
		_ = resp.Body.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("write %s beta deb: %w", component, copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return closeErr
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

func (c *CLI) pull(ctx context.Context, services []string, versions map[string]string) (string, error) {
	var unStaged []string
	for _, svc := range services {
		spec, ok := c.services[svc]
		if !ok || spec.Package == "" {
			continue
		}
		if _, err := os.Stat(c.stagedDebPath(spec.Package)); err == nil {
			continue
		}
		unStaged = append(unStaged, svc)
	}
	if len(unStaged) == 0 {
		return "", nil
	}
	if out, err := c.runner(ctx, "apt-get", "update", "-qq"); err != nil {
		return out, fmt.Errorf("apt-get update: %s: %w", out, err)
	}
	pkgs := c.packageTargets(unStaged, versions)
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
	var stagedPaths []string
	var unStaged []string
	for _, svc := range services {
		spec, ok := c.services[svc]
		if !ok || spec.Package == "" {
			continue
		}
		staged := c.stagedDebPath(spec.Package)
		if _, err := os.Stat(staged); err == nil {
			stagedPaths = append(stagedPaths, staged)
		} else {
			unStaged = append(unStaged, svc)
		}
	}
	var targets []string
	targets = append(targets, stagedPaths...)
	targets = append(targets, c.packageTargets(unStaged, versions)...)
	if len(targets) > 0 {
		args := append([]string{"-o", "Dpkg::Options::=--force-unsafe-io", "install", "-y", "--allow-downgrades"}, targets...)
		out, err := c.runner(ctx, "apt-get", args...)
		for _, p := range stagedPaths {
			_ = os.Remove(p)
		}
		if err != nil {
			return out, fmt.Errorf("apt-get install %v: %s: %w", targets, out, err)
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
		} else if svc == "fetcher" {
			_, _ = c.runner(ctx, "systemctl", "enable", spec.Unit)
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
