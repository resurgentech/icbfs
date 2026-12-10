#!/bin/bash
# Waits for the VM to get an address and then for sshd to answer,
# starting it once if it is shut off. Prints the VM's IP to stdout on
# success. Mirrors test/windows/wait-for-ssh.sh's shape, minus that
# script's own auto-restart loop — the periodic libvirtd SIGTERM issue
# documented in test/windows/README.md was never observed against this
# VM, so that workaround isn't duplicated here unless it turns out to be
# needed too.
#
# The VM is a target (test/vm/target.sh, ICBFS_TEST_VM): on a lab host a
# missing one is first created from its store image, it is started with
# vmtool start, and sshd is tried through the vmtool tunnel; a local one
# is virsh, as before. A lab host vmtool cannot reach ends this with the
# line that says to claim it.
set -uo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

timeout="${1:-600}"
elapsed=0
ip=""
started=0

vm_ensure || exit 1

while [ -z "$ip" ]; do
  state=$(vm_target_state "$VM_TARGET") || exit 1
  if [ "$state" = "shut off" ] && [ $started = 0 ]; then
    echo "starting $VM_TARGET" >&2
    vm_target_start "$VM_TARGET" || exit 1
    started=1
    continue
  fi
  if [ "$state" != "running" ]; then
    sleep 5; elapsed=$((elapsed+5))
    [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT: VM not running after ${elapsed}s (state=$state)" >&2; exit 1; }
    continue
  fi
  ip=$(vm_ip) || exit 1
  [ -n "$ip" ] && break
  sleep 5; elapsed=$((elapsed+5))
  [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT waiting for DHCP lease after ${elapsed}s" >&2; exit 1; }
done

while true; do
  if vm_ssh_ready "$ip"; then
    echo "$ip"
    exit 0
  fi
  sleep 5; elapsed=$((elapsed+5))
  [ $elapsed -ge "$timeout" ] && { echo "TIMEOUT waiting for sshd after ${elapsed}s, last known ip=$ip" >&2; exit 1; }
done
