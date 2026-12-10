#!/bin/bash
# Fully destroys the VM. A local one: domain, snapshot metadata, and
# disk; the base cloud image itself (work/*.img) is untouched - the VM's
# own disk is a separate qcow2 backed by it. A VM on a lab host
# (test/vm/target.sh) is vmtool delete; the next run clones it again from
# its store image. Mirrors test/windows/destroy-vm.sh.
set -uo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

vm_target_delete "$VM_TARGET" || exit 1
if ! vm_target_is_remote "$VM_TARGET"; then
  sudo rm -f "/var/lib/libvirt/images/${VM_NAME}.qcow2"
fi
echo "VM removed."
