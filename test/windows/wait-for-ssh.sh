#!/bin/bash
# Waits for the VM to get an address and then for sshd to answer,
# starting it when it is shut off and auto-restarting it (up to 6x) if it
# ever gets shut off along the way - see README.md's "unexplained libvirtd
# SIGTERM" section for why that safety net exists. Prints the VM's IP to
# stdout on success.
#
# The VM is a target (test/vm/target.sh, ICBFS_WIN_VM): on a lab host a
# missing one is first created from its store image, it is started with
# vmtool start, and sshd is tried through the vmtool tunnel; a local one
# is virsh, as before. icbfs-win11-entra is started like any other guest
# but never created. A lab host vmtool cannot reach ends this with the
# line that says to claim it.
set -uo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

max_restarts=6
restarts=0
elapsed=0
timeout="${1:-1700}"
ip=""

vm_ensure || exit 1

wait_for_running() {
  local state
  while true; do
    state=$(vm_target_state "$VM_TARGET") || exit 1
    [ "$state" = "running" ] && return 0
    if [ "$state" = "missing" ]; then
      echo "$VM_TARGET is gone (elapsed ${elapsed}s)" >&2
      exit 1
    fi
    if [ "$state" = "shut off" ]; then
      restarts=$((restarts+1))
      if [ $restarts -gt $max_restarts ]; then
        echo "giving up: shut off again and hit max restarts (${max_restarts}) at elapsed ${elapsed}s" >&2
        exit 3
      fi
      echo "VM shut off (elapsed ${elapsed}s) - starting $VM_TARGET (attempt ${restarts}/${max_restarts})" >&2
      vm_target_start "$VM_TARGET" || echo "  the start of $VM_TARGET failed; trying again" >&2
      sleep 5
      ip=""
      continue
    fi
    sleep 5
    elapsed=$((elapsed+5))
    [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT: $VM_TARGET not running after ${elapsed}s (state=$state)" >&2; exit 1; }
  done
}

wait_for_running
while [ -z "$ip" ]; do
  wait_for_running
  ip=$(vm_ip) || exit 1
  [ -n "$ip" ] && break
  sleep 10; elapsed=$((elapsed+10))
  [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT waiting for DHCP lease after ${elapsed}s" >&2; exit 1; }
done

while true; do
  wait_for_running
  if vm_ssh_ready "$ip"; then
    echo "$ip"
    exit 0
  fi
  sleep 10; elapsed=$((elapsed+10))
  [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT waiting for sshd after ${elapsed}s, last known ip=$ip" >&2; exit 1; }
done
