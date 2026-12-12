#!/usr/bin/env bash
# What the template icbfs-minio-v2 holds: the throwaway S3 server test/minio
# uses (the guest icbfs-minio). Run on the build VM as `bot` (README.md in
# this folder has the flow). Give the build VM 6 GiB: the compile was
# OOM-killed at 2.
#
#   minio.sh install     timesyncd, and MinIO built from its last release tag
#   minio.sh clean       the Go toolchain and sources, and what no clone may share; then removes the folder it was sent in
#   minio.sh all         the two, in that order
#   minio.sh versions    what is in it, one line each
#
# MinIO's binaries are no longer published (dl.min.io answers 410), so the
# server is built from source with Go, and Go and the sources are removed
# after. Every step can run again.
set -euo pipefail
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

MINIO_TAG=RELEASE.2025-10-15T17-29-55Z
# The test keys test/minio/lib.sh defaults to (test-only).
MINIO_ACCESS_KEY=minioadmin
MINIO_SECRET_KEY=minioadmin
SRC="$HOME/minio-src"

install_minio() {
  if [[ ! -x /usr/local/bin/minio ]]; then
    install_go
    rm -rf "$SRC"
    git clone -q --depth 1 --branch "$MINIO_TAG" https://github.com/minio/minio.git "$SRC"
    (cd "$SRC" && CGO_ENABLED=0 go build -trimpath -o minio .)
    sudo install -m 0755 "$SRC/minio" /usr/local/bin/minio
  fi
  id minio-user >/dev/null 2>&1 || sudo useradd --system --no-create-home --shell /usr/sbin/nologin minio-user
  sudo install -d -o minio-user -g minio-user /var/lib/minio
  sudo tee /etc/systemd/system/minio.service >/dev/null <<UNIT
[Unit]
Description=MinIO (icbfs tests, ${MINIO_TAG})
Wants=network-online.target
After=network-online.target

[Service]
User=minio-user
Group=minio-user
Environment=MINIO_ROOT_USER=${MINIO_ACCESS_KEY}
Environment=MINIO_ROOT_PASSWORD=${MINIO_SECRET_KEY}
ExecStart=/usr/local/bin/minio server /var/lib/minio --address 0.0.0.0:9000 --console-address :9001
Restart=always
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT
  sudo systemctl daemon-reload
  sudo systemctl enable --now minio
}

do_install() {
  apt_install ca-certificates curl git
  enable_timesyncd
  install_minio
}

do_clean() {
  rm -rf "$SRC"
  remove_go
  clean_home
}

do_versions() {
  echo "minio ${MINIO_TAG} (built from source; --version says DEVELOPMENT.GOGET)"
  ls -l /usr/local/bin/minio
  echo "minio.service $(systemctl is-enabled minio) $(systemctl is-active minio)"
  echo "timesyncd $(systemctl is-enabled systemd-timesyncd)"
  curl -s -o /dev/null -w 'health/ready HTTP %{http_code}\n' http://127.0.0.1:9000/minio/health/ready
}

case ${1:-} in
  install) do_install ;;
  clean) do_clean; remove_sent ;;
  all) do_install; do_clean; sent_note ;;
  versions) do_versions ;;
  *) die "usage: minio.sh install | clean | all | versions" ;;
esac
