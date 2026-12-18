<div align="center">

<img src="https://raw.githubusercontent.com/flixermedia/flixer/main/resources/logo/flixer-logo.png" alt="Flixer logo" width="112" />

# Flixer Updater

**Safer updates and restores for your self-hosted Flixer stack.**

[Flixer](https://github.com/flixermedia/flixer) · [Documentation](https://docs.flixer.dev) · [Report an issue](https://github.com/flixermedia/flixer-updater/issues)

</div>

---

> [!WARNING]
> **Under active development.** Flixer components and integration contracts may change. Review release notes before upgrading production installations.

> [!NOTE]
> **Role in Flixer:** Internal Go sidecar that orchestrates Docker Compose updates, safety backups, and rollbacks. For an end-to-end deployment, start with [Flixer](https://github.com/flixermedia/flixer).

## Features

- **Pre-update safety:** Takes a PostgreSQL backup before changing image versions.
- **Controlled rollout:** Updates services in order (`logger` → `ai` → `streamer` → `indexer` → `web` → `api`) with health checks.
- **Rollback:** Restores previous pinned image versions if a health check fails (note: database backups are restored separately).
- **Archive restore:** Validates and restores `.flxbak` backups with optional decryption.

## Update flow

```mermaid
flowchart TD
    A[Admin update request] --> B[PostgreSQL safety backup]
    B -->|Success| C[Pin release versions]
    B -->|Failure| X[Abort]
    C --> D[Pull images & recreate services]
    D -->|Healthy| F[Reconnect proxy]
    D -->|Failure| G[Attempt rollback]
```

## Getting started

The updater is an **internal** Compose sidecar and should be deployed as part of the official Flixer stack.

> [!CAUTION]
> Do not expose port `8093` publicly. The updater mounts `/var/run/docker.sock` and protected secrets, granting host-level Docker control.

### Local development

```bash
git clone https://github.com/flixermedia/flixer-updater.git
cd flixer-updater
go vet ./...
go test -race ./...
```

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8093` | Internal HTTP listen port. |
| `STREAM_TOKEN_SECRET_FILE` | unset | Shared secret file used to derive bearer tokens. |
| `APP_SECRET_FILE` | unset | Fallback shared secret file if `STREAM_TOKEN_SECRET_FILE` is unset. |
| `FLIXER_URL` | `http://api:8081` | Core Flixer API origin. |
| `FLIXER_LOGGER_CONTROL_SOCKET` | unset | Protected local Unix socket for logger enrollment. |
| `UPDATER_MODE` | `compose` | `compose` or `development` (read-only status). |
| `LISTEN_HOST` | unset | Optional bind address (use `127.0.0.1` for local dev). |
| `DATA_PATH` | `/data` | Persistent Flixer data directory. |
| `STATE_DIR` | `/state` | Version pins (`/state/versions.env`) and operation state. |
| `HEALTH_TIMEOUT` | `3m` | Per-component health check timeout. |
| `BACKUP_PASSPHRASE_FILE` | unset | Optional archive encryption passphrase file. |

## API

| Route | Function |
| --- | --- |
| `GET /healthz` | Internal liveness check. |
| `GET /api/v1/system/status` | Current version pins and operation status (bearer auth). |
| `POST /api/v1/system/updates` | Start a pinned component update (bearer auth). |
| `POST /api/v1/backups/{name}/restore` | Validate and restore a `.flxbak` archive (bearer auth). |

The updater does not update itself; its image is managed separately.

## Ecosystem

Part of the [Flixer](https://github.com/flixermedia/flixer) platform. See the [ecosystem guide](https://docs.flixer.dev/ecosystem) for all services.

## Contributing

Bug reports, pull requests, and documentation improvements are welcome. Open an [issue](https://github.com/flixermedia/flixer-updater/issues) or submit a pull request.

## Licence

Check the applicable licence for this component before redistributing it.

---

<div align="center">

**Your media. Your server. Your rules.**

</div>
