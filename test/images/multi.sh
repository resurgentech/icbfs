#!/usr/bin/env bash
# What the template icbfs-multi-v2 holds: the machines test/multi runs on
# (icbfs-multi-1, -2, ...). Run on the build VM as `bot` (README.md in this
# folder has the flow). The runner copies icbfs and fsstress in itself.
#
#   multi.sh install     test/multi/cloud-init.yaml's packages
#   multi.sh clean       what no clone may share; then removes the folder it was sent in
#   multi.sh all         the two, in that order
#   multi.sh versions    what is in it, one line each
#
# Every step can run again.
set -euo pipefail
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# test/multi/cloud-init.yaml's packages.
CLOUD_INIT_PACKAGES=(fuse3 libaio1t64 liburing2 attr acl build-essential pkg-config libtirpc-dev)

do_install() {
  apt_install "${CLOUD_INIT_PACKAGES[@]}"
}

do_versions() {
  fusermount3 --version
  dpkg-query -W -f '${Package} ${Version}\n' "${CLOUD_INIT_PACKAGES[@]}"
}

case ${1:-} in
  install) do_install ;;
  clean) clean_home; remove_sent ;;
  all) do_install; clean_home; sent_note ;;
  versions) do_versions ;;
  *) die "usage: multi.sh install | clean | all | versions" ;;
esac
