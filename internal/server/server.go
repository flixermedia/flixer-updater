// Package server exposes the updater over HTTP, protected by a shared bearer token.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/flixermedia/flixer-updater/internal/fullbackup"
	"github.com/flixermedia/flixer-updater/internal/updater"
)

// New returns the HTTP handler in compose mode. Backup routes are enabled when a service is provided.
func New(token func() string, version string, u *updater.Updater, backupServices ...*fullbackup.Service) http.Handler {
	return newHandler(token, version, u, "compose", backupServices...)
}

// NewWithMode returns the HTTP handler for the given runtime mode ("compose" or "systemd").
func NewWithMode(token func() string, version string, u *updater.Updater, mode string, backupServices ...*fullbackup.Service) http.Handler {
	if mode == "" {
		mode = "compose"
	}
	return newHandler(token, version, u, mode, backupServices...)
}

// NewDevelopment provides monitoring and status without operating on a shared Docker daemon.
func NewDevelopment(token func() string, version string, u *updater.Updater) http.Handler {
	return newHandler(token, version, u, "development")
}

func newHandler(token func() string, version string, u *updater.Updater, mode string, backupServices ...*fullbackup.Service) http.Handler {
	mux := http.NewServeMux()
	var backups *fullbackup.Service
	if len(backupServices) > 0 {
		backups = backupServices[0]
	}
	healthHandler := func(w http.ResponseWriter, _ *http.Request) {
		writeData(w, http.StatusOK, map[string]string{"status": "ok", "version": version})
	}
	mux.HandleFunc("GET /healthz", healthHandler)
	mux.HandleFunc("GET /health", healthHandler)
	mux.HandleFunc("GET /api/v1/system/status", authed(token, func(w http.ResponseWriter, _ *http.Request) {
		writeData(w, http.StatusOK, map[string]any{"version": version, "state": u.Snapshot(), "mode": mode})
	}))
	mux.HandleFunc("POST /api/v1/system/updates", authed(token, func(w http.ResponseWriter, r *http.Request) {
		if mode == "development" {
			writeError(w, http.StatusConflict, "development_mode", "Native development checkouts cannot be updated by the Compose updater.", nil)
			return
		}
		var req updater.Request
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", "The request body must be valid JSON.", nil)
			return
		}
		run, err := u.Start(req)
		switch {
		case errors.Is(err, updater.ErrBusy):
			writeError(w, http.StatusConflict, "busy", err.Error(), nil)
		case errors.Is(err, updater.ErrInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		case err != nil:
			writeError(w, http.StatusInternalServerError, "update_failed", "The update could not be started.", nil)
		default:
			writeData(w, http.StatusAccepted, run)
		}
	}))
	if backups != nil {
		registerBackups(mux, token, u, backups)
	}
	return mux
}

func registerBackups(mux *http.ServeMux, token func() string, u *updater.Updater, b *fullbackup.Service) {
	mux.HandleFunc("POST /api/v1/backups/{name}/restore", authed(token, func(w http.ResponseWriter, r *http.Request) {
		var req fullbackup.RestoreRequest
		if decodeJSON(w, r, &req) != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", "The request body must be valid JSON.", nil)
			return
		}
		stored, err := b.ReadPassphrase()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "passphrase_read_failed", "Could not read passphrase state.", nil)
			return
		}
		pass := req.Passphrase
		if pass == "" {
			pass = stored
		}
		prepared, err := b.PrepareRestore(r.PathValue("name"), pass, req.Components)
		if err != nil {
			switch {
			case errors.Is(err, fullbackup.ErrBadPassphrase):
				writeError(w, http.StatusBadRequest, "bad_passphrase", err.Error(), nil)
			case errors.Is(err, fullbackup.ErrCorrupt):
				writeError(w, http.StatusBadRequest, "corrupt", err.Error(), nil)
			case errors.Is(err, fullbackup.ErrInvalid):
				writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
			default:
				writeError(w, http.StatusNotFound, "not_found", "Backup archive not found.", nil)
			}
			return
		}
		if err := b.ValidateDatabaseURL(req.DatabaseURL); err != nil {
			prepared.Close()
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
			return
		}
		run, err := u.StartOperation("restore", "", prepared.Header.Encrypted, func(p updater.Progress) error {
			p.Step("validate-archive", "Archive header, manifest, and payload validated")
			safetyPassphrase, readErr := b.ReadPassphrase()
			if readErr != nil {
				return errors.New("could not read stored backup passphrase")
			}
			_, restoreErr := b.Restore(context.Background(), prepared, req, safetyPassphrase, p)
			return restoreErr
		})
		if errors.Is(err, updater.ErrBusy) {
			prepared.Close()
			writeError(w, http.StatusConflict, "busy", err.Error(), nil)
		} else if err != nil {
			prepared.Close()
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		} else {
			writeData(w, http.StatusAccepted, run)
		}
	}))
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if d.Decode(&struct{}{}) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func statModTime(path string) (t time.Time) {
	if fi, e := os.Stat(path); e == nil {
		return fi.ModTime()
	}
	return time.Time{}
}
func authed(token func() string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		supplied, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		expected := token()
		if !found || expected == "" || subtle.ConstantTimeCompare([]byte(supplied), []byte(expected)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid updater token is required.", nil)
			return
		}
		next(w, r)
	}
}

func writeData(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, map[string]any{"data": data})
}

func writeError(w http.ResponseWriter, status int, code, message string, details any) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"details": details,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
