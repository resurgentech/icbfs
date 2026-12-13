#!/bin/bash
# A text test of test/windows/setup-vm.ps1 (T199): no Windows guest, no
# pwsh. It reads the script and checks that it installs WinFsp with the
# developer feature (the one carrying memfs-x64.exe and the memfs64
# launcher entry), leaves the other installs without a feature property,
# and fails at its end when memfs is missing. The lab proof is the guest
# build and smoke.
#
#   test/windows/setup_vm_test.sh
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PS1="$HERE/setup-vm.ps1"
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
# check NAME PATTERN: the script has a line matching the extended regex.
check() {
  if grep -Eq -- "$2" "$PS1"; then ok "$1"; else bad "$1"; fi
}
# absent NAME PATTERN: no line matches.
absent() {
  if grep -Eq -- "$2" "$PS1"; then bad "$1"; else ok "$1"; fi
}

check "Install-Msi takes extra msiexec properties" '^function Install-Msi\(\$url, \$file, \$props'
check "Install-Msi passes the properties to msiexec" 'ArgumentList .*/qn /norestart.*\$props'
check "the WinFsp line adds the developer feature" '^Install-Msi "\$release/winfsp-\$WinFspBuild\.msi" .winfsp\.msi. .ADDLOCAL=F\.Main,F\.User,F\.Developer.'
check "the feature name is explained in a comment above the line" '^# .*F\.Developer .*level 1000.*|^# .*F\.Developer \(level 1000'
absent "the Go install has no feature property" 'Install-Msi .*go\.msi.* .ADDLOCAL'
check "the end names memfs-x64.exe in the newest SxS bin" '^\$memfs = .*\$\(\$sxs\.FullName\)\\bin\\memfs-x64\.exe'
check "the end tests that it is there" 'Test-Path \$memfs'
check "the end looks for the memfs64 launcher entry" 'WinFsp\\Services\\memfs64'
check "the end throws naming what is missing" 'throw .*memfs'
# The check comes after the Path is set and before the script says it is done.
last=$(grep -n "^'installed'" "$PS1" | tail -1 | cut -d: -f1)
chk=$(grep -n 'memfs-x64\.exe' "$PS1" | tail -1 | cut -d: -f1)
if [ -n "$last" ] && [ -n "$chk" ] && [ "$chk" -lt "$last" ]; then ok "the memfs check runs before 'installed'"; else bad "the memfs check runs before 'installed'"; fi

if [ "$fail" -ne 0 ]; then echo "setup_vm_test: FAILED"; exit 1; fi
echo "setup_vm_test: ok"
