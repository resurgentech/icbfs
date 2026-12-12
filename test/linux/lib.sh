#!/bin/bash
# shellcheck disable=SC2034 # the scripts that source this read its variables
# Shared config/helpers for the scripts in this directory. Not run
# directly. Mirrors test/windows/lib.sh's own shape.
set -uo pipefail

# ICBFS_TEST_VM picks another test VM, so two runs can go at once on two
# VMs. It is a target (test/vm/target.sh): a bare name, jetfire/<name>,
# or <host>/<name> on a lab host; ICBFS_VM_HOST puts a bare name there.
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "$HERE/../vm/target.sh"
VM_TARGET="$(vm_target_resolve "${ICBFS_TEST_VM:-icbfs-fuse-test}")" || exit 1
VM_NAME="$(vm_target_name "$VM_TARGET")"
vm_target_ssh_opts "$VM_TARGET" || exit 1
# Where the guest keeps its files (test/vm/target.sh); every path on it comes from this.
VM_HOME="$(vm_target_home "$VM_TARGET")"
# vm_dest <ip>: the user@host of ssh and scp: bot at the guest's .vmtool name, or ubuntu@<ip>.
vm_dest() { vm_target_dest "$VM_TARGET" "$1"; }
SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "${VM_TARGET_SSH_OPTS[@]}")
# shellcheck disable=SC1091
source "$HERE/../home.sh"
WORK_DIR="$ICBFS_TEST_HOME/test/linux/work"
# shellcheck disable=SC1091
source "$HERE/../store.sh"

ssh_vm() {
  local ip="$1"; shift
  ssh "${SSH_OPTS[@]}" -o ConnectTimeout=15 "$(vm_dest "$ip")" "$@"
}

scp_to_vm() {
  local ip="$1"; local src="$2"; local dst="$3"
  scp "${SSH_OPTS[@]}" "$src" "$(vm_dest "$ip"):${dst}"
}

scp_from_vm() {
  local ip="$1"; local src="$2"; local dst="$3"
  scp "${SSH_OPTS[@]}" "$(vm_dest "$ip"):${src}" "$dst"
}

# vm_ip prints the VM's address, empty while it has none; a lab host
# vmtool cannot reach is a non-zero status and a line saying so.
vm_ip() {
  vm_target_ip "$VM_TARGET"
}

# vm_ensure: the VM exists, created from its store image when it is
# remote and missing (test/vm/target.sh).
vm_ensure() {
  vm_ensure_target "$VM_TARGET"
}

# vm_ssh_ready <ip>: sshd answers (through the tunnel for a remote VM).
vm_ssh_ready() {
  if vm_target_is_remote "$VM_TARGET"; then
    ssh_vm "$1" true >/dev/null 2>&1
  else
    nc -z -w2 "$1" 22 2>/dev/null
  fi
}

# vm_address prints the VM's address or fails saying it has none: what a
# runner given no address uses.
vm_address() {
  local ip
  ip="$(vm_ip)" || return 1
  [ -n "$ip" ] || { echo "no address for $VM_TARGET; is it running? (test/linux/wait-for-ssh.sh starts it)" >&2; return 1; }
  echo "$ip"
}

# VM_SRC is where deploy_icbfs puts the working tree on the VM; the
# mount command built from it is $VM_SRC/icbfs, the CLI $VM_SRC/icbfs-cli.
VM_SRC="$VM_HOME/icbfs-test"

# create_fs <fs name> [icbfs-cli fs create flags...] creates a filesystem
# on the test store (test/store.sh) from this host (mounts never create one), its
# root owned by root (the tests run as root on the VM).
create_fs() {
  local fs="$1" repo
  shift
  repo="$(cd "$HERE/../.." && pwd)"
  mkdir -p "$WORK_DIR"
  if [ ! -x "$WORK_DIR/icbfs-cli" ] || [ -n "$(find "$repo/cmd" "$repo/internal" -newer "$WORK_DIR/icbfs-cli" -name '*.go' -print -quit)" ]; then
    (cd "$repo" && go build -o "$WORK_DIR/icbfs-cli" ./cmd/icbfs-cli) || return 1
  fi
  [ -n "${STORE_ARGS:-}" ] || store_setup || return 1
  # shellcheck disable=SC2086 # STORE_ARGS is words
  "$WORK_DIR/icbfs-cli" fs create $STORE_ARGS -fs "$fs" -root-uid 0 -root-gid 0 "$@" >/dev/null
}

# sync_vm_clock sets the VM's clock to this host's, then has timesyncd
# make its first correction now rather than mid-run. A freshly started
# VM can run a second or more behind the host until timesyncd's initial
# synchronization steps it, which was about 45 seconds after boot: a
# chmod's ctime (the VM's clock) then came out before the file's
# creation (the store's, on the host), and pjdfstest's chmod/00.t failed
# on the first run after a boot, 2026-10-28.
sync_vm_clock() {
  local ip="$1"
  ssh_vm "$ip" "sudo date -s @$(date +%s.%N) >/dev/null; sudo systemctl try-restart systemd-timesyncd 2>/dev/null
    for i in \$(seq 1 60); do [ \"\$(timedatectl show -p NTPSynchronized --value)\" = yes ] && exit 0; sleep 1; done; exit 0"
}

# deploy_icbfs <ip> copies this working tree (tracked plus
# untracked-but-not-ignored files) to the VM fresh and builds the icbfs
# mount command and icbfs-cli there, after sync_vm_clock. Always fresh:
# a stale checkout on the VM once built a mount command that rejected
# -allow-other, and pjdfstest went on to "pass" against the VM's own
# disk.
deploy_icbfs() {
  local ip="$1" repo tarball
  repo="$(cd "$HERE/../.." && pwd)"
  mkdir -p "$WORK_DIR"
  tarball="$WORK_DIR/icbfs-src-$ip.tar" # one per VM: two runs can deploy at once
  sync_vm_clock "$ip"
  echo "Deploying working tree to ${VM_SRC} and building icbfs and icbfs-cli..." >&2
  (cd "$repo" && git ls-files -co --exclude-standard -z | tar --null -T - -cf "$tarball") || return 1
  scp_to_vm "$ip" "$tarball" /tmp/icbfs-src.tar >/dev/null || return 1
  ssh_vm "$ip" "rm -rf $VM_SRC && mkdir -p $VM_SRC && tar -xf /tmp/icbfs-src.tar -C $VM_SRC && cd $VM_SRC && go build -o icbfs ./cmd/icbfs && go build -o icbfs-cli ./cmd/icbfs-cli"
}

# mount_icbfs <ip> <mountpoint> <fs name> [mount flags...] mounts that
# (existing — see create_fs) filesystem on the test store (test/store.sh)
# in the background on the VM, as root with -allow-other, and
# waits until it really is a FUSE mount — never let a test run against
# whatever is under the mountpoint without it (the VM's own disk, which
# passes everything). On failure it prints the mount log and returns 1.
# Unmount with: ssh_vm <ip> "sudo umount -l <mountpoint>; sudo pkill -x icbfs"
mount_icbfs() {
  local ip="$1" mnt="$2" fs="$3"
  shift 3
  [ -n "${STORE_VM_ARGS:-}" ] || store_setup || return 1
  # The keys reach the VM on ssh's stdin, into a file only its owner reads.
  printf '%s\n' "$STORE_ENV" | ssh_vm "$ip" "umask 077; cat > /tmp/icbfs-mount-${fs}.env"
  ssh_vm "$ip" "sudo mkdir -p $mnt; sudo chmod 0755 /mnt; sudo sh -c 'set -a; . /tmp/icbfs-mount-${fs}.env; set +a; exec $VM_SRC/icbfs mount $STORE_VM_ARGS -fs $fs $* -allow-other $mnt' < /dev/null > /tmp/icbfs-mount-${fs}.log 2>&1 &"
  if ! ssh_vm "$ip" "for i in \$(seq 1 30); do findmnt -n -o FSTYPE $mnt | grep -q fuse && exit 0; sleep 0.5; done; exit 1"; then
    echo "icbfs mount at $mnt never came up — mount log:" >&2
    ssh_vm "$ip" "cat /tmp/icbfs-mount-${fs}.log" >&2
    return 1
  fi
}
