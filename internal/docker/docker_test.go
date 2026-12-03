package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelfUpdateAlreadyCurrent(t *testing.T) {
	var calls []string
	cli := New("flixer", "/srv/flixer", "/srv/flixer/docker-compose.yml", []string{"/state/versions.env"}, func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case args[0] == "inspect" && args[2] == "{{.Image}}":
			return "sha256:abc123", nil
		case args[0] == "inspect" && args[2] == "{{.Config.Image}}":
			return "flixermedia/flixer-updater:latest", nil
		case args[0] == "image":
			return "sha256:abc123", nil
		default:
			return "", nil
		}
	})

	updated, err := cli.SelfUpdate(context.Background())
	if err != nil {
		t.Fatalf("SelfUpdate failed: %v", err)
	}
	if updated {
		t.Fatalf("expected updated=false when image IDs match")
	}
	for _, call := range calls {
		if strings.Contains(call, " run ") {
			t.Fatalf("unexpected detached run when already up to date: %s", call)
		}
	}
}

func TestSelfUpdateSpawnsDetachedRecreate(t *testing.T) {
	var calls []string
	cli := New("flixer", "/srv/flixer", "/srv/flixer/docker-compose.yml", []string{"/state/versions.env"}, func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case args[0] == "inspect" && args[2] == "{{.Image}}":
			return "sha256:old", nil
		case args[0] == "inspect" && args[2] == "{{.Config.Image}}":
			return "flixermedia/flixer-updater:latest", nil
		case args[0] == "image":
			return "sha256:new", nil
		default:
			return "", nil
		}
	})

	updated, err := cli.SelfUpdate(context.Background())
	if err != nil {
		t.Fatalf("SelfUpdate failed: %v", err)
	}
	if !updated {
		t.Fatalf("expected updated=true when image IDs differ")
	}
	last := calls[len(calls)-1]
	if !strings.Contains(last, "run -d --rm --no-deps --entrypoint sh flixer-updater -c") {
		t.Fatalf("expected detached compose run, got: %s", last)
	}
	if !strings.Contains(last, "up' '--detach' '--no-deps' 'flixer-updater'") {
		t.Fatalf("expected recreate command inside helper, got: %s", last)
	}
}

func TestDetectProjectMultipleComposeFiles(t *testing.T) {
	labels, err := DetectProject(context.Background(), func(_ context.Context, _ string, _ ...string) (string, error) {
		return `{"com.docker.compose.project":"flixer","com.docker.compose.project.working_dir":"/srv/flixer","com.docker.compose.project.config_files":"/srv/flixer/docker-compose.yml,/srv/flixer/docker-compose.gpu-nvidia.yml"}`, nil
	}, "abc")
	if err != nil {
		t.Fatalf("DetectProject failed: %v", err)
	}
	if len(labels.ConfigFiles) != 2 || labels.ConfigFiles[1] != "/srv/flixer/docker-compose.gpu-nvidia.yml" {
		t.Fatalf("unexpected ConfigFiles: %#v", labels.ConfigFiles)
	}
}

func TestRefreshGPUConfigsUpdatesChangedFile(t *testing.T) {
	dir := t.TempDir()
	baseCompose := filepath.Join(dir, "docker-compose.yml")
	gpuCompose := filepath.Join(dir, "docker-compose.gpu-nvidia.yml")
	if err := os.WriteFile(baseCompose, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gpuCompose, []byte("capabilities: [gpu, video]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const wanted = "capabilities: [gpu, video, utility]\n"
	cli := NewWithFiles("flixer", dir, []string{baseCompose, gpuCompose}, nil, func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "cat api /opt/resources/docker-compose.gpu-nvidia.yml") {
			return wanted, nil
		}
		return "", nil
	})

	updated, err := cli.RefreshGPUConfigs(context.Background())
	if err != nil {
		t.Fatalf("RefreshGPUConfigs failed: %v", err)
	}
	if !updated {
		t.Fatalf("expected updated=true when GPU compose file changed")
	}
	got, err := os.ReadFile(gpuCompose)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wanted {
		t.Fatalf("unexpected GPU compose file contents: %q", string(got))
	}

	updatedAgain, err := cli.RefreshGPUConfigs(context.Background())
	if err != nil {
		t.Fatalf("second RefreshGPUConfigs failed: %v", err)
	}
	if updatedAgain {
		t.Fatalf("expected updated=false when GPU compose file is already current")
	}
}
