#!/bin/bash
# Fully destroys the VM. A local one: domain, snapshot metadata, disk,
# and staged install media. Use when the eval clock has expired (see
# check-eval-expiry.sh) or the VM is otherwise unrecoverable. A VM on a
# lab host (test/vm/target.sh) is vmtool delete; the next run clones it
# again from its store image. icbfs-win11-entra is refused, wherever it
# is: no script deletes it (windows/docs/joined-machine.md in icbfs-pro).
set -uo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

vm_target_delete "$VM_TARGET" || exit 1
if ! vm_target_is_remote "$VM_TARGET"; then
  sudo rm -f "/var/lib/libvirt/images/${VM_NAME}.qcow2" \
             "/var/lib/libvirt/images/${VM_NAME}-install.iso" \
             "/var/lib/libvirt/images/${VM_NAME}-autounattend.iso"
fi
echo "VM and staged media removed."
