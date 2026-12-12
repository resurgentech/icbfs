#!/bin/bash
# Makes sure the small Linux VMs for the multi-machine tests (run-multi.sh)
# are there and answer SSH: icbfs-multi-1 .. icbfs-multi-N, each 1 vCPU
# and 1 GiB, with FUSE (the runner copies prebuilt binaries in).
#
#   test/multi/create-vms.sh [N]   (default 2)
#
# On a lab host (ICBFS_VM_HOST, test/vm/target.sh) a missing one is a
# vmtool create from the store image icbfs-multi-v2 with --playbook rotate_bot.yml, a thin clone. A
# shut-off one is started. A missing one in this machine's libvirt is an
# error: the run path no longer makes local guests. SSH to a lab guest is
# as bot at <name>.<host>.vmtool (vmtool ssh-config); a local one is the key
# already in the image (ICBFS_VM_SSH_KEY), as ubuntu.
set -euo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
N="${1:-2}"

for i in $(seq 1 "$N"); do
  t="$(vm_target_resolve "${VM_PREFIX}$i")"
  vm_ensure_target "$t"
  if [ "$(vm_target_state "$t")" = "shut off" ]; then
    echo "starting $t" >&2
    vm_target_start "$t"
  fi
done

fail=0
for i in $(seq 1 "$N"); do
  name="${VM_PREFIX}$i"
  echo "Waiting for $name..." >&2
  up=0
  for _ in $(seq 1 120); do
    ip=$(vm_ip "$name")
    if [ -n "$ip" ] && ssh_vm "$ip" "cloud-init status --wait >/dev/null 2>&1; command -v fusermount3" >/dev/null 2>&1; then
      echo "$name: $ip" >&2
      up=1
      break
    fi
    sleep 5
  done
  [ $up = 1 ] || { echo "$name never answered SSH" >&2; fail=1; }
done
exit $fail
