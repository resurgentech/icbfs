#!/usr/bin/env bash
# What the template icbfs-fuse-v4 holds: the guest the test/linux runs use
# (icbfs-fuse-test, icbfs-fuse-test-2). Run on the build VM as `bot`
# (README.md in this folder has the flow). Give the build VM 6 GiB: MinIO's
# compile was OOM-killed at 2.
#
#   fuse.sh install     the packages, Go, Docker, timesyncd, and MinIO, stopped and off at boot
#                       (test/minio/lib.sh starts it for a run with ICBFS_MINIO_VM=self)
#   fuse.sh build       xfstests and cthon04 under /home/bot, as the runners build them, and
#                       the image run-xfstests.sh runs xfstests in (send test/linux/xfstests/Dockerfile
#                       beside this script)
#   fuse.sh clean       what no clone may share; then removes the folder it was sent in
#   fuse.sh all         the three, in that order
#   fuse.sh versions    what is in it, one line each
#
# Every step can run again.
set -euo pipefail
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# The pins the runners check (test/linux/run-xfstests.sh, run-cthon.sh).
XFSTESTS_REV=22348afe338c0f6d540c0d7ef0db749eaa51b218
CTHON_REV=86a4501
XFSTESTS="$HOME/xfstests-dev"
CTHON_DIR="$HOME/cthon04"

# test/linux/cloud-init.yaml's packages.
CLOUD_INIT_PACKAGES=(fuse3 libfuse3-dev build-essential autoconf automake libtool pkg-config perl git
  docker.io acl attr linux-tools-common linux-tools-generic)
# run-xfstests.sh's build dependencies (it skips its apt step when ~/.xfstests-deps exists).
XFSTESTS_PACKAGES=(acl attr automake bc dbench dump e2fsprogs fio gawk gcc git indent libacl1-dev
  libaio-dev libcap-dev libgdbm-dev libtool libtool-bin liburing-dev libuuid1 make psmisc python3 quota
  sed uuid-dev uuid-runtime xfsprogs xfslibs-dev sqlite3 libgdbm-compat-dev)
# run-cthon.sh's.
CTHON_PACKAGES=(build-essential pkg-config libtirpc-dev)

do_install() {
  apt_install ca-certificates curl "${CLOUD_INIT_PACKAGES[@]}" "${XFSTESTS_PACKAGES[@]}" "${CTHON_PACKAGES[@]}"
  touch "$HOME/.xfstests-deps"
  install_go
  sudo systemctl enable --now docker
  # bot took packer's groups when setup_bot.yml ran; docker came later.
  sudo usermod -aG docker bot
  enable_timesyncd
  install_minio disable
  # MinIO's sources and the modules its build fetched; Go itself stays.
  go clean -modcache -cache
  rm -rf "$HOME/minio-src"
}

do_build() {
  if [[ $(git -C "$XFSTESTS" rev-parse HEAD 2>/dev/null) != "$XFSTESTS_REV" ]] || [[ ! -x $XFSTESTS/ltp/fsx ]]; then
    rm -rf "$XFSTESTS"
    git clone -q https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git "$XFSTESTS"
    git -C "$XFSTESTS" checkout -q "$XFSTESTS_REV"
    make -C "$XFSTESTS" -j"$(nproc)" >/dev/null
  fi
  if [[ ! -x $CTHON_DIR/basic/test1 ]] || [[ $(git -C "$CTHON_DIR" rev-parse --short=7 HEAD 2>/dev/null) != "$CTHON_REV" ]]; then
    [[ -d $CTHON_DIR/.git ]] || git clone -q git://git.linux-nfs.org/projects/steved/cthon04.git "$CTHON_DIR"
    git -C "$CTHON_DIR" checkout -q "$CTHON_REV"
    make -s -C "$CTHON_DIR" >/dev/null
  fi
  # The image run-xfstests.sh runs xfstests in, tagged by its rule
  # (xfstests_image_tag): from the pin and the Dockerfile. The guest's own
  # xfstests above stays: test/multi takes fsstress from it.
  local dockerfile tag
  dockerfile="$(sent_dir)/Dockerfile"
  [[ -f $dockerfile ]] || die "send test/linux/xfstests/Dockerfile beside fuse.sh"
  tag=$( { echo "$XFSTESTS_REV"; cat "$dockerfile"; } | sha256sum | cut -c1-12)
  sudo docker image inspect "icbfs-xfstests:$tag" >/dev/null 2>&1 ||
    sudo docker build -q -t "icbfs-xfstests:$tag" --build-arg XFSTESTS_REV="$XFSTESTS_REV" -f "$dockerfile" "$(sent_dir)" >/dev/null
}

do_versions() {
  go version
  docker --version
  fusermount3 --version
  echo "xfstests $(git -C "$XFSTESTS" rev-parse HEAD)"
  echo "cthon04 $(git -C "$CTHON_DIR" rev-parse --short=7 HEAD)"
  ls -l "$XFSTESTS/ltp/fsstress" "$CTHON_DIR/basic/test1"
  echo "timesyncd $(systemctl is-enabled systemd-timesyncd)"
  echo "minio ${MINIO_TAG}, minio.service $(systemctl is-enabled minio 2>/dev/null || true)"
  sudo docker image ls --format '{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}' icbfs-xfstests
  local img
  for img in $(sudo docker image ls --format '{{.Repository}}:{{.Tag}}' icbfs-xfstests); do
    echo "$img: $(sudo docker run --rm "$img" ls --version | head -n 1)"
  done
}

case ${1:-} in
  install) do_install ;;
  build) do_build ;;
  clean) clean_home; remove_sent ;;
  all) do_install; do_build; clean_home; sent_note ;;
  versions) do_versions ;;
  *) die "usage: fuse.sh install | build | clean | all | versions" ;;
esac
