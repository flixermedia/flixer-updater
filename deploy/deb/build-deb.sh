#!/usr/bin/env bash
# Builds flixer-updater_<version>_<arch>.deb.
# Usage: ./deploy/deb/build-deb.sh <version> <amd64|arm64> [output_dir]
set -euo pipefail

VERSION="${1:?Usage: $0 <version> <amd64|arm64> [output_dir]}"
ARCH="${2:?Usage: $0 <version> <amd64|arm64> [output_dir]}"
OUT_DIR="${3:-dist-deb}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

PKG_DIR="$STAGE/flixer-updater_${VERSION}_${ARCH}"
mkdir -p "$PKG_DIR/DEBIAN" "$PKG_DIR/usr/local/bin" "$PKG_DIR/lib/systemd/system"

(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o "$PKG_DIR/usr/local/bin/flixer-updater" ./cmd/flixer-updater)
chmod 0755 "$PKG_DIR/usr/local/bin/flixer-updater"

cat <<'EOF' >"$PKG_DIR/lib/systemd/system/flixer-updater.service"
[Unit]
Description=Flixer Stack Updater and Backup Restore Service
After=network.target postgresql.service flixer-secrets.service
Wants=postgresql.service flixer-secrets.service

[Service]
Type=simple
User=root
Environment=UPDATER_MODE=systemd
Environment=LISTEN_HOST=127.0.0.1
Environment=PORT=8093
Environment=STATE_DIR=/var/lib/flixer/updater-state
Environment=DATA_PATH=/var/lib/flixer
Environment=RESTART_SERVICES=proxy
EnvironmentFile=-/etc/flixer/flixer.env
ExecStart=/usr/local/bin/flixer-updater
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

cat <<EOF >"$PKG_DIR/DEBIAN/control"
Package: flixer-updater
Version: ${VERSION}
Section: admin
Priority: optional
Architecture: ${ARCH}
Maintainer: Flixer Media <hello@flixer.dev>
Depends: apt, systemd, postgresql-client, ca-certificates
Description: Flixer stack updater and full-backup restore service
EOF

cat <<'EOF' >"$PKG_DIR/DEBIAN/postinst"
#!/bin/sh
set -e
systemctl daemon-reload || true
EOF
chmod 0755 "$PKG_DIR/DEBIAN/postinst"

mkdir -p "$OUT_DIR"
dpkg-deb --build --root-owner-group "$PKG_DIR" "$OUT_DIR/flixer-updater_${VERSION}_${ARCH}.deb"
