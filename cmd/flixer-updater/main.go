package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/flixermedia/flixer-logger/pkg/exporter"
	"github.com/flixermedia/flixer-updater/internal/auth"
	"github.com/flixermedia/flixer-updater/internal/backup"
	"github.com/flixermedia/flixer-updater/internal/config"
	"github.com/flixermedia/flixer-updater/internal/docker"
	"github.com/flixermedia/flixer-updater/internal/fullbackup"
	"github.com/flixermedia/flixer-updater/internal/monitoring"
	"github.com/flixermedia/flixer-updater/internal/server"
	"github.com/flixermedia/flixer-updater/internal/systemd"
	"github.com/flixermedia/flixer-updater/internal/updater"
)

// version is set at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	logger := slog.New(monitoring.WrapHandler(slog.NewJSONHandler(os.Stdout, nil))).With("app", "flixer-updater")
	defer monitoring.Recover()
	if err := run(logger); err != nil {
		logger.Error("flixer-updater stopped", "error", err)
		monitoring.Flush()
		os.Exit(1)
	}
	monitoring.Flush()
}

func run(logger *slog.Logger) error {
	cfg, err := config.FromEnv(os.Getenv, version)
	if err != nil {
		return err
	}

	if cfg.SecretFile == "" {
		logger.Warn("Flixer Logger export unavailable: shared application secret file is not configured")
	} else {
		secret := func() ([]byte, error) {
			file, err := os.Open(cfg.SecretFile)
			if err != nil {
				return nil, err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return nil, errors.New("shared application secret is not a regular file")
			}
			value, err := io.ReadAll(io.LimitReader(file, 4097))
			if err != nil || len(value) < 32 || len(value) > 4096 {
				return nil, errors.New("shared application secret is unavailable")
			}
			return value, nil
		}
		handler, logging, logErr := exporter.StartServiceWithControlSocket(logger.Handler(), cfg.FlixerURL, os.Getenv("FLIXER_LOGGER_CONTROL_SOCKET"), "flixer-updater", secret, os.Stderr)
		if logErr != nil {
			logger.Warn("Flixer Logger export unavailable", "error", logErr)
		} else {
			logger = slog.New(handler)
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := logging.Close(ctx); err != nil {
					fmt.Fprintln(os.Stderr, "Flixer Logger export shutdown:", err)
				}
			}()
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	monitoringDone := make(chan struct{})
	go func() {
		defer close(monitoringDone)
		defer monitoring.Recover()
		monitoring.Load(ctx, cfg.FlixerURL, os.Getenv("SENTRY_ENVIRONMENT"), "flixer-updater@"+cfg.Version, logger, &http.Client{Timeout: 5 * time.Second}, 5*time.Second)
	}()
	defer func() {
		stop()
		<-monitoringDone
	}()

	var composeFiles []string
	if cfg.Mode == "compose" && (cfg.ProjectName == "" || cfg.ProjectDir == "" || cfg.ComposeFile == "") {
		labels, err := docker.DetectProject(ctx, docker.ExecRunner, docker.Hostname())
		if err != nil {
			return errors.New("could not detect the compose project (is /var/run/docker.sock mounted?); set COMPOSE_PROJECT_NAME, COMPOSE_PROJECT_DIR and COMPOSE_FILE: " + err.Error())
		}
		cfg.ProjectName = firstNonEmpty(cfg.ProjectName, labels.Project)
		cfg.ProjectDir = firstNonEmpty(cfg.ProjectDir, labels.WorkingDir)
		cfg.ComposeFile = firstNonEmpty(cfg.ComposeFile, labels.ConfigFile)
		if len(labels.ConfigFiles) > 0 {
			composeFiles = labels.ConfigFiles
		}
	}
	if cfg.Mode == "compose" {
		if len(composeFiles) == 0 {
			for _, part := range strings.FieldsFunc(cfg.ComposeFile, func(r rune) bool { return r == ',' || r == os.PathListSeparator }) {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				if !filepath.IsAbs(part) {
					part = filepath.Join(cfg.ProjectDir, part)
				}
				composeFiles = append(composeFiles, part)
			}
		}
		for _, file := range composeFiles {
			if _, err := os.Stat(file); err != nil {
				return errors.New("the compose file " + file + " is not visible in the container; mount the project folder at the same path it has on the host")
			}
		}
		go func() {
			defer monitoring.Recover()
			updater.NormalizeOwnership(logger, updater.DefaultDataPaths...)
		}()
	}

	// The project's own .env is listed explicitly because passing --env-file turns off compose's default of reading it.
	envFiles := []string{}
	if projectEnv := filepath.Join(cfg.ProjectDir, ".env"); fileExists(projectEnv) {
		envFiles = append(envFiles, projectEnv)
	}
	envFiles = append(envFiles, filepath.Join(cfg.StateDir, "versions.env"))

	var runtimeBackend updater.Docker
	if cfg.Mode == "systemd" {
		runtimeBackend = systemd.New(cfg.StateDir, systemd.ExecRunner)
	} else {
		runtimeBackend = docker.NewWithFiles(cfg.ProjectName, cfg.ProjectDir, composeFiles, envFiles, docker.ExecRunner)
	}

	opts := updater.Options{
		StateDir: cfg.StateDir, HealthTimeout: cfg.HealthTimeout, PollInterval: cfg.PollInterval, RestartServices: cfg.RestartServices, Logger: logger,
		Docker: runtimeBackend,
	}
	opts.Backup = backup.Postgres{DatabaseURL: cfg.DatabaseURL, Dir: cfg.BackupDir, Keep: cfg.BackupsKept}
	manager, err := updater.New(opts)
	if err != nil {
		return err
	}

	backupService := &fullbackup.Service{Dir: cfg.BackupDir, PassphraseFile: cfg.PassphraseFile, ConfigDir: cfg.ConfigDir, SecretsDir: cfg.SecretsDir, CacheDir: cfg.CacheDir, AvatarsDir: cfg.AvatarsDir, AdsDir: cfg.AdsDir, PluginsDir: cfg.PluginsDir, DatabaseURL: cfg.DatabaseURL, Docker: opts.Docker, HealthWaiter: manager.WaitHealthy, HealthTimeout: cfg.HealthTimeout, PollInterval: cfg.PollInterval, Versions: func() map[string]string { return manager.Snapshot().Versions }}

	handler := server.NewWithMode(auth.Resolver(cfg.Token, cfg.SecretFile), cfg.Version, manager, cfg.Mode, backupService)
	if cfg.Mode == "development" {
		handler = server.NewDevelopment(auth.Resolver(cfg.Token, cfg.SecretFile), cfg.Version, manager)
	}
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           monitoring.Middleware(handler),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		defer monitoring.Recover()
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	logger.Info("flixer-updater listening", "addr", cfg.Addr, "version", cfg.Version, "mode", cfg.Mode, "project", cfg.ProjectName, "composeFile", cfg.ComposeFile)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	manager.Wait()
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
