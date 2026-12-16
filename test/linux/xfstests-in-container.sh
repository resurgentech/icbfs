#!/bin/bash
# Runs inside the icbfs-xfstests container that run-xfstests.sh starts on the
# guest: readies xfstests (/xfstests) for icbfs's FUSE mount and runs ./check.
#
#   xfstests-in-container.sh [--list] [check arguments]
#
# The container has the deployed tree at /icbfs (icbfs-static built there),
# the store's settings at /etc/icbfs.env, and the guest's folders for the
# results (/xfstests/results) and for /tmp, where each mount's daemon log
# goes (icbfs-mount-*.log). It reads TEST_FS, SCRATCH_FS, TEST_DIR,
# SCRATCH_MNT, XFSTESTS_TIMEOUT and the XFSTESTS_* shortening settings.
# --list prints what ./check would run (./check -n), and runs nothing.
set -euo pipefail
X=/xfstests

# xfstests' expected output is GNU coreutils' (generic/193, 294, 452, 597,
# 634 fail on others' messages): refuse any other.
v=$(ls --version 2>&1 | head -n 1)
case "$v" in
*"GNU coreutils"*) ;;
*) echo "xfstests container: ls is not GNU coreutils ($v); rebuild the image (test/linux/xfstests/Dockerfile)" >&2; exit 2 ;;
esac

ln -sf /icbfs/icbfs-static /sbin/mount.fuse.icbfs
# xfstests compares a mount's type with FSTYP; map fuse.icbfs to fuse, as
# it already maps fuse.glusterfs and fuse.ceph-fuse.
grep -q fuse.icbfs $X/common/rc || sed -i "s|-e 's/fuse.ceph-fuse/ceph-fuse/'|-e 's/fuse.ceph-fuse/ceph-fuse/' -e 's/fuse.icbfs/fuse/'|" $X/common/rc
grep -q fuse.icbfs $X/common/rc
# The three longest quick tests, shortened (XFSTESTS_* from the caller).
bash /icbfs/test/linux/xfstests-shorten.sh $X
mkdir -p "$TEST_DIR" "$SCRATCH_MNT"
# dev,suid: the tests use device nodes and setuid binaries, and the guest
# and its MinIO are throwaway, so icbfs's safe defaults needn't apply.
cat >$X/local.config <<EOF
export FSTYP=fuse
export FUSE_SUBTYP=.icbfs
export TEST_DEV=$TEST_FS
export TEST_DIR=$TEST_DIR
export SCRATCH_DEV=$SCRATCH_FS
export SCRATCH_MNT=$SCRATCH_MNT
export TEST_FS_MOUNT_OPTS='-o allow_other,dev,suid'
export MOUNT_OPTIONS='-o allow_other,dev,suid'
EOF

cd $X
if [ "${1:-}" = --list ]; then
  shift
  exec ./check -n "$@"
fi
exec timeout "${XFSTESTS_TIMEOUT:-8h}" ./check "$@"
