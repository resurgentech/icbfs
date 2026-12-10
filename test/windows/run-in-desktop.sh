#!/bin/bash
# Starts a program on the VM's logged-on desktop (run-in-desktop.ps1), waits
# and saves a screenshot of the console. Needs auto-logon (autounattend.xml,
# or enable-autologon.sh for an older VM). ICBFS_WIN_DESKTOP_USER names
# another logged-on user than Administrator.
#
#   ./run-in-desktop.sh 'C:\path\to\app.exe' [screenshot.png] [seconds] [arguments]
set -euo pipefail
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

exe="$1"
shot="${2:-$WORK_DIR/desktop.png}"
wait="${3:-10}"
arguments="${4:-}"
user="${ICBFS_WIN_DESKTOP_USER:-Administrator}"
ip="$(vm_ip)"
[ -n "$ip" ] || { echo "no address for $VM_NAME; is it running?" >&2; exit 1; }

scp_vm "$HERE/run-in-desktop.ps1" "Administrator@$ip:C:/Windows/Temp/run-in-desktop.ps1"
# PowerShell drops an empty argument, so -Arguments only with some.
# shellcheck disable=SC2016 # the single quotes are PowerShell's
ssh_vm "$ip" "powershell -NoProfile -ExecutionPolicy Bypass -File C:\\Windows\\Temp\\run-in-desktop.ps1 -Exe '$exe' -User '$user'${arguments:+ -Arguments '$arguments'}"
sleep "$wait"
# vmtool screenshot for a VM on a lab host, virsh for a local one.
vm_target_screenshot "$VM_TARGET" "$shot"
echo "$shot"
