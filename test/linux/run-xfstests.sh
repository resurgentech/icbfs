#!/bin/bash
# xfstests (fstests) against icbfs's FUSE mount on the Linux VM, through
# the mount helper: FSTYP=fuse, FUSE_SUBTYP=.icbfs, with a fresh test and
# scratch filesystem on a throwaway MinIO.
#
#   test/linux/run-xfstests.sh <vm-ip or ""> [check arguments]   (default: -g quick; "": the VM's own address, lib.sh)
#
# xfstests runs in a container on the VM (xfstests/Dockerfile: Ubuntu 24.04,
# GNU coreutils, xfstests pinned to XFSTESTS_REV), privileged, on the host
# network, against the VM's own kernel; xfstests-in-container.sh is its
# entry. The image is built on the VM when missing (the fuse template has
# it). Results, with each mount's daemon log (results/daemon/), are copied
# to work/xfstests-<time>/; failures not listed in xfstests-known.txt fail
# the run.
#
# XFSTESTS_FROM=generic/426 runs only the tests the check arguments pick
# from that one on, to carry on a run that stopped; XFSTESTS_TIMEOUT
# (default 8h) bounds the whole check.
#
# generic/007, 013 and 008 run shortened (xfstests-shorten.sh): 10000
# nametest iterations, fsstress count 200, block size 4096 only. Upstream's
# sizes: XFSTESTS_007_ITERATIONS=100000 XFSTESTS_013_COUNT=1000
# XFSTESTS_008_SIZES="1024 2048 4096 65536".
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "$HERE/lib.sh"
# The address, before anything starts: given, or (empty) the VM's (lib.sh).
IP="${1:-}"
[ $# = 0 ] || shift
[ -n "$IP" ] || IP="$(vm_address)" || exit 1
if [ -z "${ICBFS_MINIO_VM_ENDPOINT:-}" ]; then
  exec "$HERE/../minio/with-minio.sh" "$HERE/run-xfstests.sh" "$IP" "$@"
fi
CHECK_ARGS=("$@")
[ ${#CHECK_ARGS[@]} -gt 0 ] || CHECK_ARGS=(-g quick)

XFSTESTS_REV=22348afe338c0f6d540c0d7ef0db749eaa51b218 # master, 2026-09-20
STAMP=$(date +%Y%m%d%H%M%S)
TEST_FS="xfs-test-$STAMP"
SCRATCH_FS="xfs-scratch-$STAMP"
TEST_DIR=/mnt/xfs-test
SCRATCH_MNT=/mnt/xfs-scratch
OUT="$WORK_DIR/xfstests-$STAMP"
vm() { ssh_vm "$IP" "$@"; }

# xfstests_image_tag <Dockerfile> <rev>: the image's tag, from both, so a
# change to either makes a new image. test/images/fuse.sh computes the same.
xfstests_image_tag() { { echo "$2"; cat "$1"; } | sha256sum | cut -c1-12; }
IMAGE="icbfs-xfstests:$(xfstests_image_tag "$HERE/xfstests/Dockerfile" "$XFSTESTS_REV")"
# The VM's folder for the container's results and /tmp (the daemon logs).
RUN_DIR="$VM_HOME/xfstests-run"
CONTAINER="xfstests-$STAMP"
# in_container [--list] [check arguments]: xfstests-in-container.sh in the
# image, its output on stdout.
in_container() {
  vm "sudo docker run --rm --name $CONTAINER --privileged --network host --device /dev/fuse \
  -v $VM_SRC:/icbfs:ro -v /etc/icbfs.env:/etc/icbfs.env:ro \
  -v $RUN_DIR/results:/xfstests/results -v $RUN_DIR/tmp:/tmp \
  -e TEST_FS=$TEST_FS -e SCRATCH_FS=$SCRATCH_FS -e TEST_DIR=$TEST_DIR -e SCRATCH_MNT=$SCRATCH_MNT \
  -e XFSTESTS_TIMEOUT=${XFSTESTS_TIMEOUT:-8h} \
  -e XFSTESTS_007_ITERATIONS='${XFSTESTS_007_ITERATIONS:-}' -e XFSTESTS_013_COUNT='${XFSTESTS_013_COUNT:-}' -e XFSTESTS_008_SIZES='${XFSTESTS_008_SIZES:-}' \
  $IMAGE bash /icbfs/test/linux/xfstests-in-container.sh $*"
}

deploy_icbfs "$IP"
# Each filesystem is smaller than its max file size, as on a disk: tests
# that fill it, or allocate past what's free (generic/103, generic/213),
# need "no space" to come before "file too large".
create_fs "$TEST_FS" -size $((4 << 30)) -max-file-size $((8 << 30))
create_fs "$SCRATCH_FS" -size $((4 << 30)) -max-file-size $((8 << 30))

echo "Preparing xfstests on the VM ($IMAGE)..." >&2
vm "set -e
sudo docker image inspect $IMAGE >/dev/null 2>&1 ||
  sudo docker build -q -t $IMAGE --build-arg XFSTESTS_REV=$XFSTESTS_REV $VM_SRC/test/linux/xfstests >/dev/null
# A static icbfs for the container, whose glibc is older than the VM's.
cd $VM_SRC && CGO_ENABLED=0 go build -o icbfs-static ./cmd/icbfs
printf 'ICBFS_ENDPOINT=%s\nICBFS_BUCKET=%s\nICBFS_ACCESS_KEY=%s\nICBFS_SECRET_KEY=%s\n' \
  $ICBFS_MINIO_VM_ENDPOINT $ICBFS_MINIO_BUCKET $ICBFS_MINIO_ACCESS_KEY $ICBFS_MINIO_SECRET_KEY | sudo tee /etc/icbfs.env >/dev/null
sudo chmod 600 /etc/icbfs.env
# Ubuntu 26.04's fusermount3 AppArmor profile lets an unprivileged mount
# under /mnt only with nosuid,nodev. The mounts below run as root with
# dev,suid (generic/184, 434 and 633 pass only with them), so fusermount3
# is denied. This local rule allows a FUSE mount of any type anywhere
# under /mnt, whatever its options. Run by root, the helper also asks for
# dac_override and setuid, which it doesn't need there: they're refused
# and the mount works, but each refusal logs a DENIED line. Two deny
# lines keep the refusal and drop the log lines; a deny outranks any
# later allow, which is fine on a throwaway guest. Each line goes in the
# profile's local file once, and the profile is reloaded; 24.04 has no
# such profile and is left alone.
if [ -f /etc/apparmor.d/fusermount3 ]; then
  rule='mount fstype=@{fuse_types} -> /mnt/{,**/},'
  sudo mkdir -p /etc/apparmor.d/local
  for line in \"\$rule\" 'deny capability dac_override,' 'deny capability setuid,'; do
    sudo grep -qxF -- \"\$line\" /etc/apparmor.d/local/fusermount3 2>/dev/null ||
      printf '%s\n' \"\$line\" | sudo tee -a /etc/apparmor.d/local/fusermount3 >/dev/null
  done
  sudo apparmor_parser -r /etc/apparmor.d/fusermount3
fi
sudo rm -rf $RUN_DIR
mkdir -p $RUN_DIR/results $RUN_DIR/tmp"

# shellcheck disable=SC2317 # run by the trap
cleanup() {
  vm "sudo docker rm -f $CONTAINER >/dev/null 2>&1; sudo rm -f /etc/icbfs.env" >/dev/null 2>&1 || true
}
trap cleanup EXIT

if [ -n "${XFSTESTS_FROM:-}" ]; then
  # ./check -n lists what it would run, without running it.
  listed=$(in_container --list "${CHECK_ARGS[*]}" 2>/dev/null)
  CHECK_ARGS=()
  for t in $(echo "$listed" | awk '/^[a-z]+\/[0-9]+/ {print $1}' | sort -uV); do
    if [ "${t%%/*}" != "${XFSTESTS_FROM%%/*}" ] || [ $((10#${t#*/})) -ge $((10#${XFSTESTS_FROM#*/})) ]; then
      CHECK_ARGS+=("$t")
    fi
  done
  [ ${#CHECK_ARGS[@]} -gt 0 ] || { echo "no tests from $XFSTESTS_FROM" >&2; exit 1; }
  echo "${#CHECK_ARGS[@]} tests from $XFSTESTS_FROM" >&2
fi

echo "Running ./check ${CHECK_ARGS[*]:0:8} ... (this takes a while against an object store)..." >&2
status=0
in_container "${CHECK_ARGS[*]}" >"$WORK_DIR/xfstests-$STAMP.log" 2>&1 || status=$?

mkdir -p "$OUT"
vm "sudo mkdir -p $RUN_DIR/results/daemon && { sudo sh -c 'cp $RUN_DIR/tmp/icbfs-mount-*.log $RUN_DIR/results/daemon/' 2>/dev/null || true; } &&
  sudo tar -C $RUN_DIR -czf /tmp/xfstests-results.tgz results" >/dev/null 2>&1 &&
  scp_from_vm "$IP" /tmp/xfstests-results.tgz "$OUT/results.tgz" >/dev/null 2>&1 &&
  tar -xzf "$OUT/results.tgz" -C "$OUT"
mv "$WORK_DIR/xfstests-$STAMP.log" "$OUT/check.log"

"$HERE/xfstests-check.sh" "$OUT/check.log" || status=1
echo "results: $OUT" >&2
exit $status
