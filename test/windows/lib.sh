#!/bin/bash
# shellcheck disable=SC2034 # the scripts that source this read its variables
# Shared config/helpers for the scripts in this directory. Not run directly.
set -uo pipefail

# ICBFS_WIN_VM picks another Windows VM: icbfs-win11-test is the
# Windows 11 one, with a desktop (create-vm.sh makes either). It is a
# target (test/vm/target.sh): a bare name, jetfire/<name>, or
# <host>/<name> on a lab host; ICBFS_VM_HOST puts a bare name there, and
# icbfs-win11-entra is found from the store's inventory.
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "$HERE/../vm/target.sh"
VM_TARGET="$(vm_target_resolve "${ICBFS_WIN_VM:-icbfs-winfsp-test}")" || exit 1
VM_NAME="$(vm_target_name "$VM_TARGET")"
vm_target_ssh_opts "$VM_TARGET" || exit 1
# shellcheck disable=SC1091
source "$HERE/../home.sh"
WORK_DIR="$ICBFS_TEST_HOME/test/windows/work"
# The key the VM lets in as Administrator (written in by autounattend.xml),
# and the Administrator password build-answer-iso.sh generates (gitignored).
SSH_PUBLIC_KEY="$VM_SSH_KEY.pub"
PASSWORD_FILE="$WORK_DIR/vm-password"

SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes -o ConnectTimeout=15 "${VM_TARGET_SSH_OPTS[@]}")

ssh_vm() {
  local ip="$1"; shift
  # shellcheck disable=SC2029 # the command is the guest's, built here
  ssh "${SSH_OPTS[@]}" "Administrator@${ip}" "$@"
}

scp_vm() {
  scp -q "${SSH_OPTS[@]}" "$@"
}

# vm_ip prints the VM's address, empty while it has none; a lab host
# vmtool cannot reach is a non-zero status and a line saying so.
vm_ip() {
  vm_target_ip "$VM_TARGET"
}

# vm_ensure: the VM exists, created from its store image when it is
# remote and missing (test/vm/target.sh); never icbfs-win11-entra.
vm_ensure() {
  vm_ensure_target "$VM_TARGET"
}

# vm_ssh_ready <ip>: sshd answers (through the tunnel for a remote VM).
vm_ssh_ready() {
  if vm_target_is_remote "$VM_TARGET"; then
    ssh_vm "$1" "exit 0" >/dev/null 2>&1
  else
    nc -z -w2 "$1" 22 2>/dev/null
  fi
}

# vm_stop shuts the VM down: ACPI first (vmtool stop, or virsh shutdown),
# then, since auto-logon makes Windows ignore that, from inside. Never a
# power-off.
vm_stop() {
  vm_target_stop "$VM_TARGET" 120 vm_stop_inside
}
vm_stop_inside() {
  local ip
  ip="$(vm_ip)" && [ -n "$ip" ] && ssh_vm "$ip" "Stop-Computer -Force" >/dev/null 2>&1
}

# sync_vm_clock sets the VM's clock to this host's. A snapshot saved
# running restores the clock it was saved with, and tests comparing
# file times with the store's would then fail.
sync_vm_clock() {
  local ip="$1"
  ssh_vm "$ip" "Set-Date -Date ([DateTimeOffset]::Parse('$(date -u +%Y-%m-%dT%H:%M:%S.%NZ | cut -c1-23)Z').LocalDateTime) | Out-Null" 2>/dev/null
}
