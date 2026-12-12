#!/bin/bash
# shellcheck disable=SC2034 # the scripts that source this read its variables
# Shared config and helpers for the multi-machine tests. Not run directly.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
# shellcheck disable=SC1091
source "$HERE/../home.sh"
WORK_DIR="$ICBFS_TEST_HOME/test/multi/work"
LINUX_WORK="$ICBFS_TEST_HOME/test/linux/work"
VM_PREFIX="icbfs-multi-"
MAIN_VM="icbfs-fuse-test" # test/linux's VM, the first machine
# shellcheck disable=SC1091
source "$HERE/../vm/target.sh"
# The machines are bare names, so they are all local, or all on
# ICBFS_VM_HOST (test/vm/target.sh). A remote machine's ssh goes through
# its own vmtool tunnel: vm_ip records which target each address it
# printed belongs to (vm_ip runs in subshells, so in a file), and ssh_vm
# and scp_to_vm look the address up there.
REMOTE_ADDRS="$WORK_DIR/remote-addresses"

# The machines are all local or all on ICBFS_VM_HOST, so one home serves.
VM_HOME="$(vm_target_home "$(vm_target_resolve "${VM_PREFIX}1")")" || exit 1

# vm_ssh_opts <ip>: sets VM_TARGET_SSH_OPTS and VM_DEST (the user@host) for
# the machine at that address.
vm_ssh_opts() {
  local t=""
  VM_TARGET_SSH_OPTS=()
  [ -f "$REMOTE_ADDRS" ] && t="$(awk -v ip="$1" -v h="${ICBFS_VM_HOST:-}/" \
    '$2 == ip && index($1, h) == 1 { t = $1 } END { print t }' "$REMOTE_ADDRS")"
  VM_DEST="$(vm_target_dest "$t" "$1")"
  [ -z "$t" ] || vm_target_ssh_opts "$t"
}

ssh_vm() {
  local ip="$1"; shift
  vm_ssh_opts "$ip" || return 1
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    "${VM_TARGET_SSH_OPTS[@]}" -o ConnectTimeout=15 "$VM_DEST" "$@"
}

scp_to_vm() {
  vm_ssh_opts "$1" || return 1
  scp -q -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    "${VM_TARGET_SSH_OPTS[@]}" "$2" "$VM_DEST:$3"
}

# scp_from_vm <ip> <remote path> <local path>: the copy back, the same way.
scp_from_vm() {
  vm_ssh_opts "$1" || return 1
  scp -q -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    "${VM_TARGET_SSH_OPTS[@]}" "$VM_DEST:$2" "$3"
}

# vm_ip <name> prints that machine's address (empty while it has none).
vm_ip() {
  local t ip
  t="$(vm_target_resolve "$1")" || return 1
  ip="$(vm_target_ip "$t")" || return 1
  if [ -n "$ip" ] && vm_target_is_remote "$t"; then
    mkdir -p "$WORK_DIR"
    {
      [ -f "$REMOTE_ADDRS" ] && awk -v t="$t" -v ip="$ip" -v h="${t%%/*}/" \
        '$1 != t && !($2 == ip && index($1, h) == 1)' "$REMOTE_ADDRS"
      echo "$t $ip"
    } >"$REMOTE_ADDRS.$$"
    mv -f "$REMOTE_ADDRS.$$" "$REMOTE_ADDRS"
  fi
  echo "$ip"
}

# machines prints the IPs of the machines the tests use: test/linux's VM,
# then every running icbfs-multi-N; with ICBFS_MULTI_ONLY set, only the
# icbfs-multi-N, so test/linux's VM is free for another run meanwhile.
machines() {
  local names name
  [ -n "${ICBFS_MULTI_ONLY:-}" ] || vm_ip "$MAIN_VM" || return 1
  names="$(multi_names running)" || return 1
  while read -r name; do
    [ -z "$name" ] || vm_ip "$name"
  done <<<"$names"
}

# multi_host prints the host the icbfs-multi-N are on: empty for this
# machine's libvirt (jetfire), else ICBFS_VM_HOST (test/vm/target.sh).
multi_host() {
  local t
  t="$(vm_target_resolve "${VM_PREFIX}1")" || return 1
  vm_target_host "$t" || true
}

# multi_names [all] prints the icbfs-multi-N, sorted: the running ones,
# or with "all" every one. On a lab host the list is vmtool list <host>.
multi_names() {
  local host out
  host="$(multi_host)" || return 1
  out="$(vm_target_list "$host" "$VM_PREFIX" "${1:-running}")" || return 1
  [ -z "$out" ] || sort -V <<<"$out"
}
