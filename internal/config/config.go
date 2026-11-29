// Package config reads the updater's settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Config is everything the updater needs to run.
type Config struct {
	Version string
	Addr    string
	// Token is an explicit override; otherwise it is derived from the shared secret in SecretFile.
	Token      string
	SecretFile string
	FlixerURL  string
	Mode       string

	// ComposeFile, ProjectDir and ProjectName identify the stack to update. They are detected from the updater's own
	// container labels when left empty.
	ComposeFile string
	ProjectDir  string
	ProjectName string

	StateDir  string
	BackupDir string
	// PassphraseFile is written by Flixer; absent or empty means backups are not encrypted.
	PassphraseFile string
	ConfigDir      string
	SecretsDir     string
	CacheDir       string
	AvatarsDir     string
	AdsDir         string
	PluginsDir     string
	DatabaseURL    string
	BackupsKept    int

	HealthTimeout time.Duration
	PollInterval  time.Duration
	// RestartServices are restarted after an update because nginx resolves its upstreams only at start.
	RestartServices []string
}

// FromEnv builds a Config from an environment lookup function.
func FromEnv(getenv func(string) string, version string) (Config, error) {
	dataPath := valueOr(getenv("DATA_PATH"), "/data")
	cfg := Config{
		Version:         version,
		Addr:            strings.TrimSpace(getenv("LISTEN_HOST")) + ":" + valueOr(getenv("PORT"), "8093"),
		Token:           strings.TrimSpace(getenv("UPDATER_TOKEN")),
		SecretFile:      valueOr(getenv("STREAM_TOKEN_SECRET_FILE"), strings.TrimSpace(getenv("APP_SECRET_FILE"))),
		FlixerURL:       strings.TrimRight(valueOr(getenv("FLIXER_URL"), "http://api:8081"), "/"),
		Mode:            valueOr(getenv("UPDATER_MODE"), "compose"),
		ComposeFile:     strings.TrimSpace(getenv("COMPOSE_FILE")),
		ProjectDir:      strings.TrimSpace(getenv("COMPOSE_PROJECT_DIR")),
		ProjectName:     strings.TrimSpace(getenv("COMPOSE_PROJECT_NAME")),
		StateDir:        valueOr(getenv("STATE_DIR"), "/state"),
		BackupDir:       filepath.Join(dataPath, "backups"),
		PassphraseFile:  strings.TrimSpace(getenv("BACKUP_PASSPHRASE_FILE")),
		ConfigDir:       filepath.Join(dataPath, "config"),
		SecretsDir:      valueOr(getenv("SECRETS_DIR"), "/run/flixer-secrets"),
		CacheDir:        filepath.Join(dataPath, "cache"),
		AvatarsDir:      filepath.Join(dataPath, "avatars"),
		AdsDir:          filepath.Join(dataPath, "advertisements"),
		PluginsDir:      filepath.Join(dataPath, "plugins"),
		DatabaseURL:     strings.TrimSpace(getenv("DATABASE_URL")),
		BackupsKept:     5,
		HealthTimeout:   3 * time.Minute,
		PollInterval:    3 * time.Second,
		RestartServices: splitList(valueOr(getenv("RESTART_SERVICES"), "proxy")),
	}
	if cfg.Mode != "compose" && cfg.Mode != "systemd" && cfg.Mode != "development" {
		return Config{}, errors.New("UPDATER_MODE must be compose, systemd, or development")
	}
	if cfg.PassphraseFile == "" {
		cfg.PassphraseFile = filepath.Join(cfg.BackupDir, ".passphrase")
	}
	if cfg.Token == "" && cfg.SecretFile == "" {
		return Config{}, errors.New("set STREAM_TOKEN_SECRET_FILE (the shared secret file) or UPDATER_TOKEN")
	}
	if cfg.Token != "" && len(cfg.Token) < 16 {
		return Config{}, errors.New("UPDATER_TOKEN must be at least 16 characters")
	}
	if raw := strings.TrimSpace(getenv("HEALTH_TIMEOUT")); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil || timeout < 10*time.Second {
			return Config{}, fmt.Errorf("HEALTH_TIMEOUT must be a duration of at least 10s, got %q", raw)
		}
		cfg.HealthTimeout = timeout
	}
	return cfg, nil
}

func valueOr(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" && item != "-" {
			items = append(items, item)
		}
	}
	return items
}
