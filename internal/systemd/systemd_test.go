package systemd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestComposePullAndUpWithPinnedVersions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "versions.env"), []byte("FLIXER_VERSION=1.13.21\nWEB_VERSION=1.4.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	cli := New(dir, func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return "", nil
	})

	if _, err := cli.Compose(context.Background(), "pull", "api", "web"); err != nil {
		t.Fatalf("pull failed: %v", err)
	}
	if _, err := cli.Compose(context.Background(), "up", "--detach", "--no-deps", "web"); err != nil {
		t.Fatalf("up web failed: %v", err)
	}
	if _, err := cli.Compose(context.Background(), "up", "--detach", "--no-deps", "api"); err != nil {
		t.Fatalf("up api failed: %v", err)
	}

	want := []string{
		"apt-get update -qq",
		"apt-get install -y --download-only --allow-downgrades flixer=1.13.21 flixer-web=1.4.0",
		"apt-get -o Dpkg::Options::=--force-unsafe-io install -y --allow-downgrades flixer-web=1.4.0",
		"systemctl reload nginx",
		"apt-get -o Dpkg::Options::=--force-unsafe-io install -y --allow-downgrades flixer=1.13.21",
		"systemctl restart flixer-api",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls mismatch:\ngot:  %v\nwant: %v", calls, want)
	}
}

func TestHealthChecksSystemctlAndHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cli := New(t.TempDir(), func(_ context.Context, _ string, _ ...string) (string, error) {
		return "active", nil
	})
	cli.services = map[string]ServiceSpec{
		"api": {Package: "flixer", Unit: "flixer-api", HealthURL: srv.URL},
	}

	status, err := cli.Health(context.Background(), "api")
	if err != nil {
		t.Fatalf("health error: %v", err)
	}
	if status != "healthy" {
		t.Fatalf("got status %q, want healthy", status)
	}
}

func TestStageBetaDebsAndInstall(t *testing.T) {
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("fake-deb-bytes"))
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	var calls []string
	cli := New(stateDir, func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return "", nil
	})
	err := cli.StageBetaDebs(context.Background(), map[string]map[string]string{
		"flixer": {runtime.GOARCH: srv.URL + "/flixer.deb"},
	}, "ghs_beta_token")
	if err != nil {
		t.Fatalf("StageBetaDebs failed: %v", err)
	}
	if authHeader != "Bearer ghs_beta_token" {
		t.Fatalf("expected Bearer auth header, got %q", authHeader)
	}
	staged := filepath.Join(stateDir, "beta-debs", "flixer.deb")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("expected staged deb at %s: %v", staged, err)
	}
	if _, err := cli.Compose(context.Background(), "pull", "api"); err != nil {
		t.Fatalf("pull failed: %v", err)
	}
	if _, err := cli.Compose(context.Background(), "up", "--detach", "--no-deps", "api"); err != nil {
		t.Fatalf("up failed: %v", err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("expected staged deb to be removed after install")
	}
	want := []string{
		"apt-get -o Dpkg::Options::=--force-unsafe-io install -y --allow-downgrades " + staged,
		"systemctl restart flixer-api",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls mismatch:\ngot:  %v\nwant: %v", calls, want)
	}
}
