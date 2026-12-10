#!/bin/bash
# Removes the multi-machine test VMs (icbfs-multi-N). In this machine's
# libvirt: domains and disks. On a lab host (ICBFS_VM_HOST,
# test/vm/target.sh): vmtool delete of each. test/linux's VM and the
# images are untouched.
set -uo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

names="$(multi_names all)" || exit 1
while read -r name; do
  [ -n "$name" ] || continue
  t="$(vm_target_resolve "$name")" || exit 1
  vm_target_delete "$t" || exit 1
  vm_target_is_remote "$t" || sudo rm -f "/var/lib/libvirt/images/${name}.qcow2"
  echo "$name removed." >&2
done <<<"$names"
