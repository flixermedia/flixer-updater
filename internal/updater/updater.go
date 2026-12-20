// Package updater runs updates: back up, pin the new versions, recreate containers one by one, wait for them to be
// healthy, and put the previous versions back if anything fails.
package updater

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flixermedia/flixer-updater/internal/monitoring"
)

// Components maps each Flixer component to its compose service and the env variables that pin its image and tag.
var Components = map[string]struct{ Service, EnvVar, ImageEnvVar string }{
	"flixer":   {"api", "FLIXER_VERSION", "FLIXER_IMAGE"},
	"web":      {"web", "WEB_VERSION", "WEB_IMAGE"},
	"streamer": {"streamer", "STREAMER_VERSION", "STREAMER_IMAGE"},
	"indexer":  {"indexer", "INDEXER_VERSION", "INDEXER_IMAGE"},
	"fetcher":  {"fetcher", "FETCHER_VERSION", "FETCHER_IMAGE"},
	"ai":       {"ai", "AI_VERSION", "AI_IMAGE"},
	"logger":   {"logger", "LOGGER_VERSION", "LOGGER_IMAGE"},
	"updater":  {"flixer-updater", "UPDATER_VERSION", "UPDATER_IMAGE"},
}

// updateOrder keeps the API last: it is the service that asked for the update, and the dashboard needs it back.
// updater is excluded because it self-updates after all other services are healthy.
var updateOrder = []string{"logger", "ai", "streamer", "indexer", "fetcher", "web", "flixer"}

var (
	releasePattern = regexp.MustCompile(`^\d{1,4}\.\d{1,4}\.\d{1,4}$`)
	betaPattern    = regexp.MustCompile(`^dev-[0-9a-f]{7,40}$`)
	debBetaPattern = regexp.MustCompile(`^\d{1,4}\.\d{1,4}\.\d{1,4}\+dev\.\d+\.[0-9a-f]{7,40}$`)
	imagePattern   = regexp.MustCompile(`^[a-zA-Z0-9._-]+(?:/[a-zA-Z0-9._-]+)+$`)
)

// Status values of a run.
const (
	StatusRunning        = "running"
	StatusSucceeded      = "succeeded"
	StatusFailed         = "failed"
	StatusRolledBack     = "rolled_back"
	StatusRollbackFailed = "rollback_failed"
)

var (
	// ErrBusy is returned when an update is already running.
	ErrBusy = errors.New("an update is already in progress")
	// ErrInvalid wraps problems with the request itself.
	ErrInvalid = errors.New("invalid update request")
)

// Docker is the part of the docker CLI the updater uses.
type Docker interface {
	Compose(ctx context.Context, args ...string) (string, error)
	Health(ctx context.Context, service string) (string, error)
}

// SelfUpdater is optionally implemented by Docker to pull and recreate the updater container itself.
type SelfUpdater interface {
	SelfUpdate(ctx context.Context) (bool, error)
}

// SelfUpdaterWithOptions is optionally implemented by Docker to pass an isolated config dir and target image ref.
type SelfUpdaterWithOptions interface {
	SelfUpdateWithOptions(ctx context.Context, configDir, targetImage string) (bool, error)
}

// ConfigDocker is optionally implemented by Docker to run compose commands with an isolated --config dir.
type ConfigDocker interface {
	ComposeWithConfig(ctx context.Context, configDir string, args ...string) (string, error)
}

// GPUConfigRefresher is optionally implemented by Docker to update docker-compose.gpu-*.yml overrides from the api image.
type GPUConfigRefresher interface {
	RefreshGPUConfigs(ctx context.Context) (bool, error)
}

// BetaDebDownloader is optionally implemented by the systemd backend to stage private beta .deb packages.
type BetaDebDownloader interface {
	StageBetaDebs(ctx context.Context, assets map[string]map[string]string, bearerToken string) error
}

// Backuper snapshots the database before an update.
type Backuper interface {
	Backup(ctx context.Context, databaseURL string) (string, error)
}

// RegistryAuth carries short-lived credentials for private registry pulls.
type RegistryAuth struct {
	Registry  string `json:"registry"`
	Username  string `json:"username"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// Request asks for components to be moved to specific releases.
type Request struct {
	// Channel is "stable" (default) or "beta".
	Channel string `json:"channel,omitempty"`
	// Targets maps component to the X.Y.Z or dev-<sha> release to install.
	Targets map[string]string `json:"targets"`
	// Current maps component to the release the caller sees running; used as the rollback target when the updater has
	// not pinned one itself yet.
	Current map[string]string `json:"current"`
	// Images optionally overrides the Docker image repository per component (e.g. ghcr.io/flixermedia/flixer-dev).
	Images map[string]string `json:"images,omitempty"`
	// DebAssets optionally provides per-component, per-arch private .deb asset URLs for systemd mode.
	DebAssets map[string]map[string]string `json:"debAssets,omitempty"`
	// RegistryAuth optionally provides short-lived credentials for private registry pulls.
	RegistryAuth *RegistryAuth `json:"registryAuth,omitempty"`
	// DatabaseURL is the Postgres connection string to back up. It is used for the backup only and never stored or logged.
	DatabaseURL string `json:"databaseUrl"`
}

// Run is the record of one update.
type Run struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	Kind       string            `json:"kind,omitempty"`
	Encrypted  bool              `json:"encrypted"`
	Step       string            `json:"step"`
	StartedAt  time.Time         `json:"startedAt"`
	FinishedAt *time.Time        `json:"finishedAt"`
	Targets    map[string]string `json:"targets"`
	Previous   map[string]string `json:"previous"`
	Backup     string            `json:"backup"`
	Error      string            `json:"error"`
	Log        []string          `json:"log"`
	Steps      []RunStep         `json:"steps,omitempty"`
}

// RunStep records a named phase of an operation.
type RunStep struct {
	Name       string     `json:"name"`
	Message    string     `json:"message"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

type state struct {
	// Versions are the releases pinned by the updater, per component.
	Versions map[string]string `json:"versions"`
	// Images are the image repositories pinned by the updater, per component.
	Images map[string]string `json:"images,omitempty"`
	Run    *Run              `json:"run"`
}

// Options configures an Updater.
type Options struct {
	StateDir            string
	HealthTimeout       time.Duration
	PollInterval        time.Duration
	RestartServices     []string
	DataPaths           []string
	MaintenanceFlagPath string
	Docker              Docker
	Backup              Backuper
	Logger              *slog.Logger
}

// Updater serialises updates and remembers what it did.
type Updater struct {
	opts Options
	log  *slog.Logger

	mu    sync.Mutex
	state state
	wg    sync.WaitGroup
}

// New loads the saved state. A run that was still going when the updater last stopped is marked as failed.
func New(opts Options) (*Updater, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.DataPaths == nil {
		opts.DataPaths = DefaultDataPaths
	}
	if opts.MaintenanceFlagPath == "" {
		opts.MaintenanceFlagPath = "/data/nginx/maintenance.on"
	}
	if err := os.MkdirAll(opts.StateDir, 0o755); err != nil {
		return nil, err
	}
	u := &Updater{opts: opts, log: opts.Logger, state: state{Versions: map[string]string{}}}
	if raw, err := os.ReadFile(u.statePath()); err == nil {
		if err := json.Unmarshal(raw, &u.state); err != nil {
			return nil, fmt.Errorf("read %s: %w", u.statePath(), err)
		}
		if u.state.Versions == nil {
			u.state.Versions = map[string]string{}
		}
		if u.state.Images == nil {
			u.state.Images = map[string]string{}
		}
	}
	if run := u.state.Run; run != nil && run.Status == StatusRunning {
		now := time.Now().UTC()
		run.Status, run.FinishedAt, run.Error = StatusFailed, &now, "The updater stopped while this update was running."
		u.log.Warn("operation interrupted by updater restart", "task_id", run.ID, "operation_id", run.ID, "operation_kind", run.Kind)
		u.setMaintenance(false)
	}
	if err := u.writeVersionsFile(u.state.Versions, u.state.Images); err != nil {
		return nil, err
	}
	return u, u.save()
}

// VersionsFile is the env file the compose project must read so pinned tags survive restarts.
func (u *Updater) VersionsFile() string { return filepath.Join(u.opts.StateDir, "versions.env") }

func (u *Updater) statePath() string { return filepath.Join(u.opts.StateDir, "state.json") }

// Snapshot is the externally visible state.
type Snapshot struct {
	Versions map[string]string `json:"versions"`
	Images   map[string]string `json:"images,omitempty"`
	Run      *Run              `json:"run"`
}

// Snapshot returns a copy of the current state.
func (u *Updater) Snapshot() Snapshot {
	u.mu.Lock()
	defer u.mu.Unlock()
	snapshot := Snapshot{Versions: map[string]string{}, Images: map[string]string{}}
	for key, value := range u.state.Versions {
		snapshot.Versions[key] = value
	}
	for key, value := range u.state.Images {
		snapshot.Images[key] = value
	}
	if u.state.Run != nil {
		run := *u.state.Run
		run.Log = append([]string(nil), run.Log...)
		run.Steps = append([]RunStep(nil), run.Steps...)
		snapshot.Run = &run
	}
	return snapshot
}

// Wait blocks until the current run, if any, has finished.
func (u *Updater) Wait() { u.wg.Wait() }

func isValidTag(channel, version string) bool {
	if channel == "beta" {
		return betaPattern.MatchString(version) || debBetaPattern.MatchString(version) || releasePattern.MatchString(version)
	}
	return releasePattern.MatchString(version)
}

// Validate checks a request and returns the targets in a safe update order.
func Validate(req Request) ([]string, error) {
	if req.Channel != "" && req.Channel != "stable" && req.Channel != "beta" {
		return nil, fmt.Errorf("%w: unsupported channel %q", ErrInvalid, req.Channel)
	}
	if len(req.Targets) == 0 {
		return nil, fmt.Errorf("%w: no components to update", ErrInvalid)
	}
	for component, image := range req.Images {
		if _, known := Components[component]; !known {
			return nil, fmt.Errorf("%w: unknown component %q in images", ErrInvalid, component)
		}
		if !imagePattern.MatchString(image) {
			return nil, fmt.Errorf("%w: invalid image %q for %s", ErrInvalid, image, component)
		}
	}
	var ordered []string
	for _, component := range updateOrder {
		version, wanted := req.Targets[component]
		if !wanted {
			continue
		}
		if !isValidTag(req.Channel, version) {
			return nil, fmt.Errorf("%w: %q is not a release version for %s", ErrInvalid, version, component)
		}
		ordered = append(ordered, component)
	}
	expected := len(ordered)
	if version, wanted := req.Targets["updater"]; wanted {
		if !isValidTag(req.Channel, version) {
			return nil, fmt.Errorf("%w: %q is not a release version for updater", ErrInvalid, version)
		}
		expected++
	}
	if expected != len(req.Targets) {
		for component := range req.Targets {
			if _, known := Components[component]; !known {
				return nil, fmt.Errorf("%w: unknown component %q", ErrInvalid, component)
			}
		}
	}
	return ordered, nil
}

// Start validates the request and begins an update in the background.
func (u *Updater) Start(req Request) (Run, error) {
	order, err := Validate(req)
	if err != nil {
		return Run{}, err
	}
	u.mu.Lock()
	if u.state.Run != nil && u.state.Run.Status == StatusRunning {
		u.mu.Unlock()
		return Run{}, ErrBusy
	}
	previous := map[string]string{}
	for _, component := range order {
		if pinned := u.state.Versions[component]; pinned != "" {
			previous[component] = pinned
		} else if current := req.Current[component]; isValidTag(req.Channel, current) || releasePattern.MatchString(current) {
			previous[component] = current
		}
	}
	targets := map[string]string{}
	for _, component := range order {
		targets[component] = req.Targets[component]
	}
	if v, ok := req.Targets["updater"]; ok {
		targets["updater"] = v
	}
	images := copyMap(req.Images)
	var debAssets map[string]map[string]string
	if len(req.DebAssets) > 0 {
		debAssets = make(map[string]map[string]string, len(req.DebAssets))
		for k, v := range req.DebAssets {
			debAssets[k] = copyMap(v)
		}
	}
	var auth *RegistryAuth
	if req.RegistryAuth != nil {
		cp := *req.RegistryAuth
		auth = &cp
	}
	run := &Run{ID: newID(), Status: StatusRunning, Kind: "update", Step: "starting", StartedAt: time.Now().UTC(), Targets: targets, Previous: previous}
	u.state.Run = run
	_ = u.saveLocked()
	snapshot := *run
	u.mu.Unlock()

	u.log.Info("operation started", "task_id", run.ID, "operation_id", run.ID, "operation_kind", run.Kind)
	u.wg.Add(1)
	go func() {
		defer monitoring.Recover()
		defer u.wg.Done()
		u.execute(order, targets, previous, images, debAssets, auth, req.DatabaseURL)
	}()
	return snapshot, nil
}

func writeIsolatedDockerConfig(auth *RegistryAuth) (string, error) {
	if auth == nil || auth.Token == "" || auth.Registry == "" {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "flixer-docker-config-*")
	if err != nil {
		return "", err
	}
	creds := base64.StdEncoding.EncodeToString([]byte(auth.Username + ":" + auth.Token))
	payload := map[string]any{
		"auths": map[string]any{
			auth.Registry: map[string]string{"auth": creds},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (u *Updater) execute(order []string, targets, previous, reqImages map[string]string, debAssets map[string]map[string]string, auth *RegistryAuth, databaseURL string) {
	ctx := context.Background()
	snap := u.Snapshot()
	pinnedBefore := snap.Versions
	imagesBefore := snap.Images
	u.setMaintenance(true)
	defer u.setMaintenance(false)

	configDir, err := writeIsolatedDockerConfig(auth)
	if err != nil {
		u.finish(StatusFailed, "Could not prepare registry credentials: "+err.Error())
		return
	}
	if configDir != "" {
		defer os.RemoveAll(configDir)
	}

	if u.opts.Backup != nil {
		u.step("backup", "Backing up the database")
		name, err := u.opts.Backup.Backup(ctx, databaseURL)
		if err != nil {
			u.finish(StatusFailed, "The database backup failed, so nothing was changed: "+err.Error())
			return
		}
		u.mutate(func(run *Run) { run.Backup = name })
		u.logf("Database backup written: %s", name)
	}

	pinned := copyMap(pinnedBefore)
	for component, version := range targets {
		pinned[component] = version
	}
	pinnedImages := copyMap(imagesBefore)
	for component, image := range reqImages {
		pinnedImages[component] = image
	}
	if err := u.setPinned(pinned, pinnedImages); err != nil {
		u.finish(StatusFailed, "Could not save the new versions: "+err.Error())
		return
	}

	if len(debAssets) > 0 {
		if bd, ok := u.opts.Docker.(BetaDebDownloader); ok {
			u.step("download", "Downloading beta packages")
			token := ""
			if auth != nil {
				token = auth.Token
			}
			if err := bd.StageBetaDebs(ctx, debAssets, token); err != nil {
				_ = u.setPinned(pinnedBefore, imagesBefore)
				u.finish(StatusFailed, "Could not download the beta packages, so nothing was changed: "+err.Error())
				return
			}
		}
	}

	if slices.Contains(order, "fetcher") {
		if cfgOut, cfgErr := u.opts.Docker.Compose(ctx, "config", "--services"); cfgErr == nil {
			hasFetcher := false
			for _, line := range strings.Split(cfgOut, "\n") {
				if strings.TrimSpace(line) == "fetcher" {
					hasFetcher = true
					break
				}
			}
			if !hasFetcher {
				if slices.Contains(order, "flixer") {
					if cd, ok := u.opts.Docker.(ConfigDocker); ok && configDir != "" {
						_, _ = cd.ComposeWithConfig(ctx, configDir, "pull", "api")
					} else {
						_, _ = u.opts.Docker.Compose(ctx, "pull", "api")
					}
					_, _ = u.opts.Docker.Compose(ctx, "up", "--detach", "--no-deps", "api")
				}
				if refresher, ok := u.opts.Docker.(GPUConfigRefresher); ok {
					_, _ = refresher.RefreshGPUConfigs(ctx)
				}
			}
		}
	}

	services := serviceNames(order)
	if len(services) > 0 {
		u.step("pull", "Downloading new images")
		var pullErr error
		if cd, ok := u.opts.Docker.(ConfigDocker); ok && configDir != "" {
			_, pullErr = cd.ComposeWithConfig(ctx, configDir, append([]string{"pull"}, services...)...)
		} else {
			_, pullErr = u.opts.Docker.Compose(ctx, append([]string{"pull"}, services...)...)
		}
		if pullErr != nil {
			_ = u.setPinned(pinnedBefore, imagesBefore)
			u.finish(StatusFailed, "Could not download the new images, so nothing was changed: "+pullErr.Error())
			return
		}
	}

	NormalizeOwnership(u.log, u.opts.DataPaths...)

	if refresher, ok := u.opts.Docker.(GPUConfigRefresher); ok {
		if gpuUpdated, err := refresher.RefreshGPUConfigs(ctx); err != nil {
			u.log.Warn("could not refresh docker compose config", "error", err)
		} else if gpuUpdated {
			for _, svc := range []string{"streamer", "indexer"} {
				if !slices.Contains(order, svc) {
					order = append(order, svc)
				}
			}
		}
	}

	var touched []string
	for _, component := range order {
		service := Components[component].Service
		u.step("update:"+component, fmt.Sprintf("Updating %s to %s", component, targets[component]))
		touched = append(touched, component)
		if _, err := u.opts.Docker.Compose(ctx, "up", "--detach", "--no-deps", service); err != nil {
			u.rollback(ctx, touched, targets, previous, pinnedBefore, imagesBefore, fmt.Sprintf("Could not start %s: %v", component, err))
			return
		}
		u.step("verify:"+component, fmt.Sprintf("Waiting for %s to be healthy", component))
		if err := u.waitHealthy(ctx, service); err != nil {
			u.rollback(ctx, touched, targets, previous, pinnedBefore, imagesBefore, fmt.Sprintf("%s did not become healthy: %v", component, err))
			return
		}
	}

	if err := u.restartProxies(ctx); err != nil {
		u.rollback(ctx, touched, targets, previous, pinnedBefore, imagesBefore, "Could not reconnect the reverse proxy: "+err.Error())
		return
	}
	for _, component := range order {
		u.step("verify-final:"+component, fmt.Sprintf("Checking %s after the rollout", component))
		if err := u.waitHealthy(ctx, Components[component].Service); err != nil {
			u.rollback(ctx, touched, targets, previous, pinnedBefore, imagesBefore, fmt.Sprintf("%s did not remain healthy after the rollout: %v", component, err))
			return
		}
	}
	u.finish(StatusSucceeded, "")
	targetUpdaterImage := ""
	if v, ok := targets["updater"]; ok {
		if img := pinnedImages["updater"]; img != "" {
			targetUpdaterImage = img + ":" + v
		}
	}
	if suOpt, ok := u.opts.Docker.(SelfUpdaterWithOptions); ok {
		if updated, err := suOpt.SelfUpdateWithOptions(ctx, configDir, targetUpdaterImage); err != nil {
			u.log.Warn("flixer-updater self-update check failed", "error", err)
		} else if updated {
			u.log.Info("flixer-updater self-update scheduled")
		}
	} else if su, ok := u.opts.Docker.(SelfUpdater); ok {
		if updated, err := su.SelfUpdate(ctx); err != nil {
			u.log.Warn("flixer-updater self-update check failed", "error", err)
		} else if updated {
			u.log.Info("flixer-updater self-update scheduled")
		}
	}
}

func (u *Updater) setMaintenance(active bool) {
	path := u.opts.MaintenanceFlagPath
	if path == "" {
		return
	}
	if !active {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			u.log.Warn("failed to remove maintenance flag", "path", path, "error", err)
		}
		return
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return
	}
	if err := os.WriteFile(path, []byte("updating\n"), 0o644); err != nil {
		u.log.Warn("failed to write maintenance flag", "path", path, "error", err)
	}
}

// Progress reports steps and logs for a non-update operation.
type Progress struct{ updater *Updater }

func (p Progress) Step(name, message string)       { p.updater.step(name, message) }
func (p Progress) Logf(format string, args ...any) { p.updater.logf(format, args...) }
func (p Progress) SetBackup(name string)           { p.updater.mutate(func(run *Run) { run.Backup = name }) }
func (p Progress) SetEncrypted(encrypted bool) {
	p.updater.mutate(func(run *Run) { run.Encrypted = encrypted })
}
func (p Progress) FailStep() {
	p.updater.mutate(func(run *Run) {
		if n := len(run.Steps); n > 0 && run.Steps[n-1].Status == "running" {
			now := time.Now().UTC()
			run.Steps[n-1].Status = "failed"
			run.Steps[n-1].FinishedAt = &now
		}
	})
}

// StartOperation runs a backup or restore under the same single-operation lock as updates.
func (u *Updater) StartOperation(kind, backupName string, encrypted bool, operation func(Progress) error) (Run, error) {
	if kind != "backup" && kind != "restore" {
		return Run{}, fmt.Errorf("%w: unsupported operation", ErrInvalid)
	}
	u.mu.Lock()
	if u.state.Run != nil && u.state.Run.Status == StatusRunning {
		u.mu.Unlock()
		return Run{}, ErrBusy
	}
	run := &Run{ID: newID(), Status: StatusRunning, Kind: kind, Encrypted: encrypted, Step: "starting", StartedAt: time.Now().UTC(), Backup: backupName}
	u.state.Run = run
	_ = u.saveLocked()
	snapshot := *run
	u.mu.Unlock()
	u.log.Info("operation started", "task_id", run.ID, "operation_id", run.ID, "operation_kind", run.Kind)
	if kind == "restore" {
		u.setMaintenance(true)
	}
	u.wg.Add(1)
	go func() {
		defer monitoring.Recover()
		defer u.wg.Done()
		if kind == "restore" {
			defer u.setMaintenance(false)
		}
		err := operation(Progress{updater: u})
		if err != nil {
			u.finish(StatusFailed, err.Error())
		} else {
			u.finish(StatusSucceeded, "")
		}
	}()
	return snapshot, nil
}

// rollback pins the previous releases again and recreates every component that was already touched.
func (u *Updater) rollback(ctx context.Context, touched []string, targets, previous, pinnedBefore, imagesBefore map[string]string, reason string) {
	u.logf("%s", reason)
	u.step("rollback", "Rolling back to the previous versions")

	restore := copyMap(pinnedBefore)
	var revert, stuck []string
	for _, component := range touched {
		if version := previous[component]; version != "" {
			restore[component] = version
			revert = append(revert, component)
		} else {
			stuck = append(stuck, component)
		}
	}
	if err := u.setPinned(restore, imagesBefore); err != nil {
		u.finish(StatusRollbackFailed, reason+" Rolling back failed as well: "+err.Error())
		return
	}
	for _, component := range revert {
		service := Components[component].Service
		u.logf("Restoring %s to %s", component, previous[component])
		if _, err := u.opts.Docker.Compose(ctx, "up", "--detach", "--no-deps", service); err != nil {
			u.finish(StatusRollbackFailed, fmt.Sprintf("%s Restoring %s failed: %v", reason, component, err))
			return
		}
		if err := u.waitHealthy(ctx, service); err != nil {
			u.finish(StatusRollbackFailed, fmt.Sprintf("%s %s did not become healthy after restoring it: %v", reason, component, err))
			return
		}
	}
	if err := u.restartProxies(ctx); err != nil {
		u.finish(StatusRollbackFailed, fmt.Sprintf("%s Previous versions were restored, but the reverse proxy could not be reconnected: %v", reason, err))
		return
	}
	for _, component := range revert {
		u.step("verify-rollback:"+component, fmt.Sprintf("Checking %s after rollback", component))
		if err := u.waitHealthy(ctx, Components[component].Service); err != nil {
			u.finish(StatusRollbackFailed, fmt.Sprintf("%s %s did not remain healthy after rollback: %v", reason, component, err))
			return
		}
	}
	message := reason + " The previous versions were restored."
	if len(stuck) > 0 {
		sort.Strings(stuck)
		message += fmt.Sprintf(" %s could not be restored because its previous release is unknown.", strings.Join(stuck, ", "))
		u.finish(StatusRollbackFailed, message)
		return
	}
	u.finish(StatusRolledBack, message)
}

func (u *Updater) restartProxies(ctx context.Context) error {
	if len(u.opts.RestartServices) == 0 {
		return nil
	}
	u.step("proxy", "Reconnecting the reverse proxy")
	if _, err := u.opts.Docker.Compose(ctx, append([]string{"restart"}, u.opts.RestartServices...)...); err != nil {
		return fmt.Errorf("restarting %s: %w", strings.Join(u.opts.RestartServices, ", "), err)
	}
	for _, service := range u.opts.RestartServices {
		if err := u.waitHealthy(ctx, service); err != nil {
			return fmt.Errorf("%s did not become healthy: %w", service, err)
		}
	}
	return nil
}

// WaitHealthy waits for a compose service using the updater's standard health policy.
func (u *Updater) WaitHealthy(ctx context.Context, service string) error {
	return u.waitHealthy(ctx, service)
}

func (u *Updater) waitHealthy(ctx context.Context, service string) error {
	deadline := time.Now().Add(u.opts.HealthTimeout)
	stable := 0
	for {
		state, err := u.opts.Docker.Health(ctx, service)
		switch {
		case err == nil && state == "healthy":
			return nil
		case err == nil && state == "running":
			// A container without a health check: accept it once it has stayed up for a few polls.
			if stable++; stable >= 3 {
				return nil
			}
		case err == nil && (state == "unhealthy" || state == "exited" || state == "dead" || state == "missing"):
			return fmt.Errorf("container is %s", state)
		default:
			stable = 0
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still %q after %s", state, u.opts.HealthTimeout)
		}
		time.Sleep(u.opts.PollInterval)
	}
}

func (u *Updater) step(step, message string) {
	u.mutate(func(run *Run) {
		now := time.Now().UTC()
		if n := len(run.Steps); n > 0 && run.Steps[n-1].Status == "running" {
			run.Steps[n-1].Status = "succeeded"
			run.Steps[n-1].FinishedAt = &now
		}
		run.Step = step
		run.Steps = append(run.Steps, RunStep{Name: step, Message: message, Status: "running", StartedAt: now})
	})
	u.logf("%s", message)
}

func (u *Updater) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	var id, kind string
	u.mutate(func(run *Run) {
		id, kind = run.ID, run.Kind
		run.Log = append(run.Log, time.Now().UTC().Format("15:04:05")+" "+line)
		if len(run.Log) > 100 {
			run.Log = run.Log[len(run.Log)-100:]
		}
	})
	u.log.Info(line, "task_id", id, "operation_id", id, "operation_kind", kind)
}

func (u *Updater) finish(status, message string) {
	var id, kind string
	u.mutate(func(run *Run) {
		id, kind = run.ID, run.Kind
		now := time.Now().UTC()
		run.Status, run.FinishedAt, run.Error, run.Step = status, &now, message, "done"
		if n := len(run.Steps); n > 0 && run.Steps[n-1].Status == "running" {
			run.Steps[n-1].Status = "succeeded"
			if message != "" {
				run.Steps[n-1].Status = "failed"
			}
			run.Steps[n-1].FinishedAt = &now
		}
	})
	if message != "" {
		u.log.Error("operation finished", "task_id", id, "operation_id", id, "operation_kind", kind, "status", status, "error", message)
	} else {
		u.log.Info("operation finished", "task_id", id, "operation_id", id, "operation_kind", kind, "status", status)
	}
}

func (u *Updater) mutate(change func(*Run)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state.Run != nil {
		change(u.state.Run)
		_ = u.saveLocked()
	}
}

func (u *Updater) setPinned(versions, images map[string]string) error {
	if err := u.writeVersionsFile(versions, images); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state.Versions = copyMap(versions)
	u.state.Images = copyMap(images)
	return u.saveLocked()
}

func (u *Updater) writeVersionsFile(versions, images map[string]string) error {
	var lines []string
	for component, info := range Components {
		if version := versions[component]; releasePattern.MatchString(version) || betaPattern.MatchString(version) || debBetaPattern.MatchString(version) {
			lines = append(lines, info.EnvVar+"="+version)
		}
		if image := images[component]; imagePattern.MatchString(image) && info.ImageEnvVar != "" {
			lines = append(lines, info.ImageEnvVar+"="+image)
		}
	}
	sort.Strings(lines)
	return writeAtomic(u.VersionsFile(), []byte(strings.Join(lines, "\n")+"\n"))
}

func (u *Updater) save() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.saveLocked()
}

func (u *Updater) saveLocked() error {
	raw, err := json.MarshalIndent(u.state, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(u.statePath(), raw)
}

func writeAtomic(path string, data []byte) error {
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func serviceNames(components []string) []string {
	services := make([]string, 0, len(components))
	for _, component := range components {
		services = append(services, Components[component].Service)
	}
	return services
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func newID() string {
	return fmt.Sprintf("%d", time.Now().UnixNano())
}
