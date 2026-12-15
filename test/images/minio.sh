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

SRC="$HOME/minio-src"

do_install() {
  apt_install ca-certificates curl git
  enable_timesyncd
  install_minio enable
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
