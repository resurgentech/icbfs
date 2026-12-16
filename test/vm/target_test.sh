#!/bin/bash
# shellcheck disable=SC2016 # the commands run quoted, in the child bash
# The harness for test/vm/target.sh and the VM libs that source it: a
# fake vmtool (as $VMTOOL_DIR/vmtool) and fake virsh, ssh, scp and nc on
# PATH record every call, and each case checks which ran. No VM, no lab
# host, no network.
#
#   test/vm/target_test.sh
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
FAKE="$T/bin"
mkdir -p "$FAKE"
export FAKE_LOG="$T/calls"
export FAKE_INVENTORY="$T/inventory.json"
export VMTOOL_DIR="$FAKE"
export PATH="$FAKE:$PATH"
export ICBFS_TEST_HOME="$T/home"
export ICBFS_VM_SSH_KEY="$T/id_ed25519"
mkdir -p "$ICBFS_TEST_HOME"
# The ssh config a run writes from vmtool ssh-config (test/vm/target.sh).
SSHCFG="$ICBFS_TEST_HOME/test/vm/work/ssh-config"

# hostname -s is the local host (test/vm/target.sh); the fixtures' is jetfire.
cat >"$FAKE/hostname" <<'EOF'
#!/bin/bash
echo "${FAKE_HOSTNAME:-jetfire}"
EOF
chmod +x "$FAKE/hostname"

export FAKE_STATE="$T/state"
mkdir -p "$FAKE_STATE"
# A guest's state is $FAKE_STATE/<name> once a call has changed it, else
# the default the case sets. sleep is a no-op, so the waits run at once.
#
# vmtool: info, inventory, ssh-config, list, tunnel, start, stop, create, delete,
# screenshot. FAKE_VMTOOL_ERROR=<code> fails every call with that code;
# FAKE_VMTOOL_STATE is what info says (default running); FAKE_VMTOOL_MISSING
# lists names info answers not_found for; FAKE_VMTOOL_LIST is list's
# names; FAKE_IGNORE_ACPI leaves a guest running after stop.
cat >"$FAKE/vmtool" <<'EOF'
#!/bin/bash
echo "vmtool $*" >>"$FAKE_LOG"
echo "cwd $PWD" >>"$FAKE_LOG.cwd"
args=()
for a in "$@"; do [ "$a" = --json ] || args+=("$a"); done
set -- "${args[@]}"
# ssh-config prints a fixed block and asks no host, so it answers even then.
if [ "$1" = ssh-config ]; then
  echo '{"config":"Host *.vmtool\n  User bot\n  BatchMode yes\n"}'
  exit 0
fi
if [ -n "${FAKE_VMTOOL_ERROR:-}" ]; then
  echo "{\"error\":{\"code\":\"$FAKE_VMTOOL_ERROR\",\"message\":\"host veritech: no answer\"}}" >&2
  exit 1
fi
name="${2#*/}"
state() {
  if [ -f "$FAKE_STATE/$name" ]; then cat "$FAKE_STATE/$name"; return; fi
  for m in ${FAKE_VMTOOL_MISSING:-}; do [ "$m" = "$name" ] && { echo missing; return; }; done
  echo "${FAKE_VMTOOL_STATE:-running}"
}
case "$1" in
inventory) cat "$FAKE_INVENTORY" ;;
info)
  s="$(state)"
  if [ "$s" = missing ]; then
    echo "{\"error\":{\"code\":\"not_found\",\"message\":\"no VM $name\"}}" >&2
    exit 1
  fi
  ip="192.168.122.50"; [ "$s" = running ] || ip=""
  echo "{\"name\":\"$name\",\"state\":\"$s\",\"ip\":\"$ip\"}" ;;
list)
  printf '{"vms":['
  sep=""
  for n in ${FAKE_VMTOOL_LIST:-}; do
    st=running; [ -f "$FAKE_STATE/$n" ] && st="$(cat "$FAKE_STATE/$n")"
    [ "$st" = missing ] && continue
    printf '%s{"host":"%s","name":"%s","state":"%s","ip":"192.168.122.%s"}' "$sep" "$2" "$n" "$st" "${n##*-}"
    sep=","
  done
  printf '],"errors":[]}\n' ;;
start | create) echo running >"$FAKE_STATE/$name" ;;
stop) [ -n "${FAKE_IGNORE_ACPI:-}" ] || echo shutoff >"$FAKE_STATE/$name" ;;
delete) echo missing >"$FAKE_STATE/$name" ;;
screenshot) : >"$3" ;;
esac
exit 0
EOF
# virsh: a domain is defined when FAKE_VIRSH_DOMAINS names it (and no
# undefine has run); domstate is FAKE_VIRSH_STATE (default running);
# domifaddr answers 192.168.122.10 unless FAKE_VIRSH_NOADDR; list prints
# FAKE_VIRSH_LIST.
cat >"$FAKE/virsh" <<'EOF'
#!/bin/bash
echo "virsh $*" >>"$FAKE_LOG"
cmd="$1"; shift
args=()
for a in "$@"; do case "$a" in --*) ;; *) args+=("$a") ;; esac; done
name="${args[0]:-}"
defined() {
  [ "$(cat "$FAKE_STATE/$name" 2>/dev/null)" = missing ] && return 1
  for d in ${FAKE_VIRSH_DOMAINS:-}; do [ "$d" = "$name" ] && return 0; done
  return 1
}
case "$cmd" in
domifaddr)
  [ -n "${FAKE_VIRSH_NOADDR:-}" ] && exit 0
  printf ' Name       MAC address          Protocol     Address\n vnet0      52:54:00:00:00:01    ipv4         192.168.122.10/24\n' ;;
dominfo) defined || exit 1 ;;
domstate)
  defined || { echo "error: failed to get domain '$name'" >&2; exit 1; }
  if [ -f "$FAKE_STATE/$name" ]; then cat "$FAKE_STATE/$name"; else echo "${FAKE_VIRSH_STATE:-running}"; fi ;;
start) echo running >"$FAKE_STATE/$name" ;;
shutdown) [ -n "${FAKE_IGNORE_ACPI:-}" ] || echo "shut off" >"$FAKE_STATE/$name" ;;
destroy) echo "shut off" >"$FAKE_STATE/$name" ;;
undefine) echo missing >"$FAKE_STATE/$name" ;;
list) for n in ${FAKE_VIRSH_LIST:-}; do echo "$n"; done ;;
screenshot) : >"${args[1]}" ;;
esac
exit 0
EOF
# ssh: a Stop-Computer shuts $FAKE_SSH_NAME off (as vmtool or virsh sees it).
cat >"$FAKE/ssh" <<'EOF'
#!/bin/bash
echo "ssh $*" >>"$FAKE_LOG"
case "$*" in *Stop-Computer*) [ -n "${FAKE_SSH_NAME:-}" ] && echo "${FAKE_SSH_STOPPED:-shutoff}" >"$FAKE_STATE/$FAKE_SSH_NAME" ;; esac
exit 0
EOF
for t in scp nc sudo virt-install qemu-img docker; do
  printf '#!/bin/bash\necho "%s $*" >>"$FAKE_LOG"\nexit 0\n' "$t" >"$FAKE/$t"
done
printf '#!/bin/bash\nexit 0\n' >"$FAKE/sleep"
chmod +x "$FAKE"/*

inventory() { # inventory <host> ... : one icbfs-win11-entra row per host
  local sep="" h
  {
    printf '{"hosts":[],"machines":[],"templates":[],"vms":['
    printf '{"host":"jetfire","name":"hermes-01","state":"shutoff","ip":""}'
    for h in "$@"; do
      printf ',{"host":"%s","name":"icbfs-win11-entra","state":"shutoff","ip":""}' "$h"
    done
    printf ']}\n'
  } >"$FAKE_INVENTORY"
  : "$sep"
}

fails=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; [ -f "$FAKE_LOG" ] && sed 's/^/        /' "$FAKE_LOG"; fails=$((fails+1)); }
reset() { rm -f "$FAKE_LOG" "$FAKE_LOG.cwd" "$T/out" "$T/err" "$FAKE_STATE"/*; : >"$FAKE_LOG"; }
called() { grep -q -- "$1" "$FAKE_LOG"; }
# run <lib> <commands>: a fresh bash that sources the lib, then runs the
# commands; stdout to $T/out, stderr to $T/err, status in $rc.
run() {
  local lib="$1"; shift
  env -u ICBFS_VM_HOST -u ICBFS_TEST_VM -u ICBFS_WIN_VM -u ICBFS_VM_LOCAL_HOST "${ENVS[@]}" \
    bash -c "source '$REPO/$lib' && $*" >"$T/out" 2>"$T/err"
  rc=$?
}

# --- T169: the address ---

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test)
run test/linux/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && called "^vmtool --json info veritech02/icbfs-fuse-test" && ! called "^virsh" &&
  grep "^ssh " "$FAKE_LOG" | grep -q -- "-F $SSHCFG " &&
  grep "^ssh " "$FAKE_LOG" | grep -q "bot@icbfs-fuse-test.veritech02.vmtool true" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q "ubuntu@" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q -e "ProxyCommand" -e " -i " &&
  grep -q "User bot" "$SSHCFG" &&
  grep -q "cwd $VMTOOL_DIR" "$FAKE_LOG.cwd"; then
  pass "veritech02/icbfs-fuse-test: ssh -F the vmtool ssh-config file as bot@icbfs-fuse-test.veritech02.vmtool; no ubuntu@, no key, no ProxyCommand"
else fail "veritech02/icbfs-fuse-test: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test)
run test/linux/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" true && scp_to_vm "$ip" /etc/hostname /tmp/x && scp_from_vm "$ip" /tmp/y "$ICBFS_TEST_HOME/y"; echo "H=$VM_HOME $VM_SRC"'
if [ $rc = 0 ] && [ "$(grep -c "^vmtool --json ssh-config" "$FAKE_LOG")" = 1 ] &&
  grep "^scp " "$FAKE_LOG" | grep -q -- "-F $SSHCFG .*/etc/hostname bot@icbfs-fuse-test.veritech02.vmtool:/tmp/x" &&
  grep "^scp " "$FAKE_LOG" | grep -q -- "-F $SSHCFG .*bot@icbfs-fuse-test.veritech02.vmtool:/tmp/y " &&
  ! grep "^scp " "$FAKE_LOG" | grep -q "ubuntu@" && ! called "ProxyCommand" &&
  [ "$(cat "$T/out")" = "H=/home/bot /home/bot/icbfs-test" ]; then
  pass "a run writes the ssh config once; scp and scp_from_vm use it with bot@<name>.<host>.vmtool; the guest's home is /home/bot"
else fail "remote linux scp: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run test/linux/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = veritech02/icbfs-fuse-test ] &&
  called "^vmtool --json info veritech02/icbfs-fuse-test" && ! called "^virsh"; then
  pass "a bare name with ICBFS_VM_HOST=veritech02 is veritech02/<name>"
else fail "bare name with ICBFS_VM_HOST: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=()
run test/linux/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && called "^virsh domifaddr icbfs-fuse-test" && ! called "^vmtool" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q ProxyCommand && called "^ssh .*ubuntu@192.168.122.10 true" &&
  ! called "ssh-config" && ! grep "^ssh " "$FAKE_LOG" | grep -q -- " -F "; then
  pass "a bare name with no ICBFS_VM_HOST is local virsh, as before: ubuntu@<ip>, no ssh config"
else fail "bare local name: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=()
run test/linux/lib.sh 'echo "H=$VM_HOME $VM_SRC"'
if [ $rc = 0 ] && [ "$(cat "$T/out")" = "H=/home/ubuntu /home/ubuntu/icbfs-test" ]; then
  pass "a local guest's home is /home/ubuntu"
else fail "local home: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=jetfire/icbfs-fuse-test-2)
run test/linux/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = icbfs-fuse-test-2 ] &&
  called "^virsh domifaddr icbfs-fuse-test-2" && ! called "^vmtool"; then
  pass "jetfire/<name> is local virsh"
else fail "jetfire/<name>: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(FAKE_HOSTNAME=ws1 ICBFS_TEST_VM=ws1/icbfs-fuse-test-2)
run test/linux/lib.sh 'echo "$VM_TARGET"'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = icbfs-fuse-test-2 ]; then
  pass "the local host is this machine's short host name: <it>/<name> is local virsh"
else fail "local host from hostname: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(FAKE_HOSTNAME=ws1 ICBFS_TEST_VM=jetfire/icbfs-fuse-test-2)
run test/linux/lib.sh 'echo "$VM_TARGET"'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = jetfire/icbfs-fuse-test-2 ]; then
  pass "another machine's <host>/<name> stays remote"
else fail "other host remote: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(FAKE_HOSTNAME=ws1 ICBFS_VM_LOCAL_HOST=ws3 ICBFS_TEST_VM=ws3/icbfs-fuse-test-2)
run test/linux/lib.sh 'echo "$VM_TARGET"'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = icbfs-fuse-test-2 ]; then
  pass "ICBFS_VM_LOCAL_HOST overrides the host name"
else fail "ICBFS_VM_LOCAL_HOST: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_WIN_VM=veritech04/icbfs-win11-test)
run test/windows/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" hostname'
if [ $rc = 0 ] && called "^vmtool --json info veritech04/icbfs-win11-test" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "ProxyCommand=.*vmtool tunnel veritech04/icbfs-win11-test" &&
  called "^ssh .*Administrator@192.168.122.50 hostname" && ! called "^virsh" &&
  ! called "ssh-config" && grep "^ssh " "$FAKE_LOG" | grep -q -- "-i $ICBFS_VM_SSH_KEY "; then
  pass "an explicit <host>/<name> wins over ICBFS_VM_HOST; Windows logs in as Administrator with the key, no ssh config"
else fail "explicit windows target: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra ICBFS_VM_HOST=veritech02); inventory jetfire veritech03
run test/windows/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" hostname'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = veritech03/icbfs-win11-entra ] &&
  called "^vmtool --json inventory" && called "^vmtool --json info veritech03/icbfs-win11-entra" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "vmtool tunnel veritech03/icbfs-win11-entra" && ! called "^virsh"; then
  pass "entra with rows on jetfire and veritech03 (ICBFS_VM_HOST=veritech02) is veritech03/icbfs-win11-entra"
else fail "entra on veritech03: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra ICBFS_VM_HOST=veritech02 FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire
run test/windows/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" hostname'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = icbfs-win11-entra ] && called "^virsh dominfo icbfs-win11-entra" &&
  called "^virsh domifaddr icbfs-win11-entra" && ! called "^vmtool --json info" && ! called "vmtool tunnel"; then
  pass "entra with only a jetfire row runs virsh, not vmtool info"
else fail "entra on jetfire: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra); inventory
run test/windows/lib.sh 'ssh_vm 192.168.122.10 hostname'
if [ $rc != 0 ] && grep -q "windows/docs/joined-machine.md" "$T/err" && ! called "^ssh"; then
  pass "entra in no inventory row and not in local virsh: exits non-zero naming joined-machine.md"
else fail "entra nowhere: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra ICBFS_VM_HOST=veritech02 FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire veritech01 veritech03
run test/windows/lib.sh 'ssh_vm 192.168.122.10 hostname'
if [ $rc != 0 ] && grep -q veritech01 "$T/err" && grep -q veritech03 "$T/err" && ! called "^ssh" && ! called "^scp"; then
  pass "entra with rows on veritech01 and veritech03: exits non-zero naming both, no ssh"
else fail "entra twice: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test FAKE_VMTOOL_ERROR=host_unreachable)
run test/linux/lib.sh 'ip=$(vm_ip) || exit 1; ssh_vm "$ip" true'
if [ $rc != 0 ] && grep -q "claim veritech02" "$T/err" && grep -q "usable" "$T/err" && ! called "^ssh"; then
  pass "a host the daemon cannot reach: a line saying to claim veritech02 and wait until it is usable"
else fail "unreachable host: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run test/multi/lib.sh 'ip=$(vm_ip icbfs-multi-1) && ssh_vm "$ip" true && scp_to_vm "$ip" /etc/hostname /tmp/x'
if [ $rc = 0 ] && called "^vmtool --json info veritech02/icbfs-multi-1" &&
  grep "^ssh " "$FAKE_LOG" | grep -q -- "-F $SSHCFG .* bot@icbfs-multi-1.veritech02.vmtool true" &&
  grep "^scp " "$FAKE_LOG" | grep -q -- "-F $SSHCFG .* bot@icbfs-multi-1.veritech02.vmtool:/tmp/x" &&
  ! called "ubuntu@" && ! called "^virsh"; then
  pass "multi: a remote machine's address from vmtool info, its ssh and scp as bot at <name>.<host>.vmtool"
else fail "multi remote: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=()
run test/multi/lib.sh 'ip=$(vm_ip icbfs-fuse-test) && ssh_vm "$ip" true && scp_from_vm "$ip" "$VM_HOME/cthon04/x" "$ICBFS_TEST_HOME/x"'
if [ $rc = 0 ] && called "^ssh .*ubuntu@192.168.122.10 true" &&
  called "^scp .*ubuntu@192.168.122.10:/home/ubuntu/cthon04/x " && ! called "ssh-config"; then
  pass "multi: a local machine is ubuntu@<ip> and /home/ubuntu, as before"
else fail "multi local: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run test/multi/lib.sh 'ip=$(vm_ip icbfs-fuse-test) && scp_from_vm "$ip" "$VM_HOME/xfstests-dev/ltp/fsstress" "$ICBFS_TEST_HOME/fsstress"'
if [ $rc = 0 ] && grep "^scp " "$FAKE_LOG" | grep -q -- "-F $SSHCFG " &&
  grep "^scp " "$FAKE_LOG" | grep -q "bot@icbfs-fuse-test.veritech02.vmtool:/home/bot/xfstests-dev/ltp/fsstress $ICBFS_TEST_HOME/fsstress" &&
  ! grep "^scp " "$FAKE_LOG" | grep -q "ubuntu" &&
  ! grep -nE '^[[:space:]]*scp ' "$REPO/test/multi/run-multi.sh" >/dev/null; then
  pass "multi: run-multi.sh copies fsstress back with scp_from_vm, from under /home/bot, as bot at the guest's .vmtool name"
else fail "multi scp_from_vm: rc=$rc $(cat "$T/err")"; fi

if ! grep -n '/home/ubuntu' "$REPO"/test/linux/lib.sh "$REPO"/test/linux/run-*.sh "$REPO"/test/multi/lib.sh \
  "$REPO"/test/multi/run-multi.sh "$REPO"/test/minio/lib.sh | grep -v ':[0-9]*:[[:space:]]*#'; then
  pass "no /home/ubuntu in the linux, multi and minio scripts' code: the guest's home is VM_HOME"
else fail "a /home/ubuntu is left in a script"; fi

reset; ENVS=()
(cd "$REPO" && just --list >/dev/null 2>&1 && just --dry-run pjdfstest >"$T/out" 2>&1)
if ! called "^virsh" && ! called "^vmtool" && grep -q "test/linux/run-pjdfstest.sh *$" "$T/out"; then
  pass "just --list and just pjdfstest's parse call neither virsh nor vmtool; no ip argument reaches the script empty"
else fail "justfile: $(cat "$T/out")"; fi

# A MinIO endpoint is set so a regression cannot start one (with-minio.sh).
reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_VMTOOL_ERROR=host_unreachable ICBFS_MINIO_VM_ENDPOINT=http://127.0.0.1:1
  ICBFS_MINIO_ENDPOINT=http://127.0.0.1:1 ICBFS_MINIO_BUCKET=b ICBFS_MINIO_ACCESS_KEY=k ICBFS_MINIO_SECRET_KEY=k)
for s in run-pjdfstest run-largefile-test run-mount-helper-test run-xfstests; do
  if ! env "${ENVS[@]}" "$REPO/test/linux/$s.sh" >"$T/out" 2>"$T/err" && called "^vmtool --json info veritech02/icbfs-fuse-test" && grep -q "claim veritech02" "$T/err"; then
    pass "$s.sh with no address resolves it through the helper"
  else fail "$s.sh with no address: $(cat "$T/err")"; fi
  reset
done

# --- T170: start, stop, screenshot, create and delete through the address ---

# script <path> [args]: runs that script with ENVS, as run does a lib,
# for at most 60 s (sleep is a no-op, so a wait that never ends spins).
script() {
  local s="$1"; shift
  env -u ICBFS_VM_HOST -u ICBFS_TEST_VM -u ICBFS_WIN_VM "${ENVS[@]}" timeout -k 5 60 "$REPO/$s" "$@" >"$T/out" 2>"$T/err"
  rc=$?
}
none_of() { local c; for c in "$@"; do called "$c" && return 1; done; return 0; }
DESTROYING=("vmtool .*create" "vmtool .*delete" "virsh undefine" "virsh destroy" "^sudo")

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-win11-test)
script test/windows/run-in-desktop.sh 'C:\app.exe' "$T/shot.png" 0
if [ $rc = 0 ] && called "^vmtool screenshot veritech04/icbfs-win11-test $T/shot.png$" && ! called "^virsh"; then
  pass "run-in-desktop.sh: a remote screenshot is vmtool screenshot"
else fail "remote screenshot: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra); inventory jetfire veritech03
script test/windows/run-in-desktop.sh 'C:\app.exe' "$T/shot.png" 0
if [ $rc = 0 ] && called "^vmtool screenshot veritech03/icbfs-win11-entra $T/shot.png$" && ! called "^virsh"; then
  pass "entra resolved to veritech03: vmtool screenshot veritech03/icbfs-win11-entra"
else fail "entra screenshot on veritech03: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire
script test/windows/run-in-desktop.sh 'C:\app.exe' "$T/shot.png" 0
if [ $rc = 0 ] && called "^virsh screenshot icbfs-win11-entra $T/shot.png" && ! called "vmtool screenshot"; then
  pass "entra resolved to jetfire: virsh screenshot"
else fail "entra screenshot on jetfire: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=jetfire/icbfs-win11-test ICBFS_VM_HOST=veritech02)
script test/windows/run-in-desktop.sh 'C:\app.exe'
if [ $rc = 0 ] && called "^virsh screenshot icbfs-win11-test $ICBFS_TEST_HOME/test/windows/work/desktop.png" && ! called "^vmtool"; then
  pass "jetfire/<name> is virsh screenshot, to work/desktop.png by default"
else fail "jetfire screenshot: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra); inventory jetfire veritech03
script test/windows/destroy-vm.sh
if [ $rc != 0 ] && none_of "${DESTROYING[@]}"; then
  pass "destroy-vm.sh refuses entra on a veritech: no vmtool delete or create, no virsh undefine"
else fail "entra destroy (veritech03): rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire
script test/windows/destroy-vm.sh
if [ $rc != 0 ] && none_of "${DESTROYING[@]}"; then
  pass "destroy-vm.sh refuses entra on jetfire: no virsh undefine"
else fail "entra destroy (jetfire): rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra FAKE_VMTOOL_MISSING=icbfs-win11-entra); inventory veritech03
run test/windows/lib.sh 'vm_ensure'
if [ $rc != 0 ] && none_of "${DESTROYING[@]}"; then
  pass "vm_ensure on a missing entra exits non-zero and creates nothing"
else fail "entra vm_ensure: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra FAKE_VMTOOL_STATE=shutoff FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire veritech03
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool .*start veritech03/icbfs-win11-entra" && [ "$(cat "$T/out")" = 192.168.122.50 ] &&
  ! called "^virsh" && none_of "${DESTROYING[@]}"; then
  pass "wait-for-ssh.sh on a shut-off entra on veritech03: vmtool start veritech03/icbfs-win11-entra, then its address"
else fail "entra wait (veritech03): rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-entra "FAKE_VIRSH_STATE=shut off" FAKE_VIRSH_DOMAINS=icbfs-win11-entra); inventory jetfire
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^virsh start icbfs-win11-entra" && ! called "vmtool .*start" && [ "$(cat "$T/out")" = 192.168.122.10 ]; then
  pass "wait-for-ssh.sh on a shut-off entra on jetfire: virsh start"
else fail "entra wait (jetfire): rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech03/icbfs-win11-entra FAKE_VMTOOL_ERROR=host_unreachable)
script test/windows/wait-for-ssh.sh 60
if [ $rc != 0 ] && grep -q "claim veritech03" "$T/err" && ! called "^ssh"; then
  pass "wait-for-ssh.sh with entra's host unreachable: the claim line, as for any remote guest"
else fail "entra wait unreachable: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-win11-test FAKE_VMTOOL_MISSING=icbfs-win11-test)
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech04/icbfs-win11-test icbfs-win11-v2 --no-wait --pool nvme-thin --memory 8 --vcpus 4 --firmware bios$" &&
  ! called "create .*--disk-size" && ! called "virt-install" && ! called "qemu-img"; then
  pass "a missing remote icbfs-win11-test is created from icbfs-win11-v2 (8 GiB, 4 vCPUs, bios, --no-wait, nvme-thin, no --disk-size)"
else fail "icbfs-win11-test create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-win11-test-memfs FAKE_VMTOOL_MISSING=icbfs-win11-test-memfs)
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech04/icbfs-win11-test-memfs icbfs-win11-v2 --no-wait --pool nvme-thin --memory 8 --vcpus 4 --firmware bios$" &&
  ! called "create .*--disk-size" && ! called "virt-install" && ! called "qemu-img"; then
  pass "a missing remote icbfs-win11-test-memfs is created from icbfs-win11-v2 the same way"
else fail "icbfs-win11-test-memfs create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-win11-entra FAKE_VMTOOL_MISSING=icbfs-win11-entra)
script test/windows/wait-for-ssh.sh 60
if [ $rc != 0 ] && grep -q "never created" "$T/err" && ! called "create" && ! called "virt-install" && ! called "qemu-img"; then
  pass "a missing icbfs-win11-entra is still never created, whatever the win11 patterns"
else fail "entra create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-winfsp-test FAKE_VMTOOL_MISSING=icbfs-winfsp-test)
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech04/icbfs-winfsp-test icbfs-winfsp-v2 --no-wait --pool nvme-thin --memory 8 --vcpus 4 --firmware bios$" &&
  ! called "create .*--disk-size" && ! called "virt-install" && ! called "qemu-img"; then
  pass "a missing remote icbfs-winfsp-test is created from icbfs-winfsp-v2 (8 GiB, 4 vCPUs, bios, --no-wait, nvme-thin, no --disk-size)"
else fail "icbfs-winfsp-test create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-winfsp-test-memfs FAKE_VMTOOL_MISSING=icbfs-winfsp-test-memfs)
script test/windows/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech04/icbfs-winfsp-test-memfs icbfs-winfsp-v2 --no-wait --pool nvme-thin --memory 8 --vcpus 4 --firmware bios$" &&
  ! called "create .*--disk-size" && ! called "virt-install" && ! called "qemu-img"; then
  pass "a missing remote icbfs-winfsp-test-memfs is created from icbfs-winfsp-v2 the same way"
else fail "icbfs-winfsp-test-memfs create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test-2 FAKE_VMTOOL_MISSING=icbfs-fuse-test-2 ICBFS_VM_POOL=other-thin)
script test/linux/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech02/icbfs-fuse-test-2 icbfs-fuse-v4 --pool other-thin --memory 6 --vcpus 2 --disk-size 80 --playbook rotate_bot.yml$" &&
  ! called "create .*--no-wait" && ! called "create .*--comment" && ! called "create .*--ssh-" && ! called "create .*--creds" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "bot@icbfs-fuse-test-2.veritech02.vmtool"; then
  pass "a missing remote fuse guest is a clone of icbfs-fuse-v4 (6 GiB, 2 vCPUs, an 80 GiB root for a MinIO on it, ICBFS_VM_POOL) with --playbook rotate_bot.yml and no --no-wait, and SSH is waited for as bot at its .vmtool name"
else fail "remote linux create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test-2 FAKE_VMTOOL_MISSING=icbfs-fuse-test-2 "ICBFS_VM_COMMENT=T192 claim 7")
script test/linux/wait-for-ssh.sh 60
if [ $rc = 0 ] && called "^vmtool --json create veritech02/icbfs-fuse-test-2 icbfs-fuse-v4 --pool nvme-thin --memory 6 --vcpus 2 --disk-size 80 --playbook rotate_bot.yml --comment T192 claim 7$"; then
  pass "ICBFS_VM_COMMENT is passed to vmtool create as --comment"
else fail "create comment: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=icbfs-win11-test)
run test/windows/lib.sh 'vm_ensure'
if [ $rc != 0 ] && none_of "${DESTROYING[@]}" "virt-install" "qemu-img"; then
  pass "a missing local guest is not created by the run path"
else fail "local missing: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test)
script test/linux/destroy-vm.sh
if [ $rc = 0 ] && called "^vmtool --json delete veritech02/icbfs-fuse-test$" && ! called "^virsh" && ! called "^sudo"; then
  pass "linux destroy-vm.sh on a remote name is vmtool delete"
else fail "linux remote destroy: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-winfsp-test)
script test/windows/destroy-vm.sh
if [ $rc = 0 ] && called "^vmtool --json delete veritech04/icbfs-winfsp-test$" && ! called "^virsh" && ! called "^sudo"; then
  pass "windows destroy-vm.sh on a remote name is vmtool delete"
else fail "windows remote destroy: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(FAKE_VIRSH_DOMAINS=icbfs-fuse-test)
script test/linux/destroy-vm.sh
if [ $rc = 0 ] && called "^virsh destroy icbfs-fuse-test" && called "^virsh undefine icbfs-fuse-test" && ! called "^vmtool"; then
  pass "a local name that is not entra still uses virsh destroy and undefine"
else fail "linux local destroy: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_WIN_VM=veritech04/icbfs-win11-test FAKE_IGNORE_ACPI=1 FAKE_SSH_NAME=icbfs-win11-test)
run test/windows/lib.sh 'vm_stop'
if [ $rc = 0 ] && called "^vmtool --json stop veritech04/icbfs-win11-test" && called "^ssh .*Stop-Computer" && ! called "poweroff"; then
  pass "a Windows guest still running after vmtool stop is shut down from inside, not powered off"
else fail "windows stop: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 "FAKE_VMTOOL_LIST=icbfs-multi-2 icbfs-multi-1 icbfs-fuse-test other-1")
run test/multi/lib.sh 'machines'
if [ $rc = 0 ] && called "^vmtool --json list veritech02$" && ! called "^virsh" &&
  called "info veritech02/icbfs-fuse-test" && called "info veritech02/icbfs-multi-1" && called "info veritech02/icbfs-multi-2" &&
  ! called "info veritech02/other-1" && [ "$(grep -c . "$T/out")" = 3 ]; then
  pass "multi: the remote icbfs-multi-* come from vmtool list <host>, not virsh list"
else fail "multi machines: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 "FAKE_VMTOOL_MISSING=icbfs-multi-1 icbfs-multi-2")
script test/multi/create-vms.sh 2
if [ $rc = 0 ] && called "^vmtool --json create veritech02/icbfs-multi-1 icbfs-multi-v2 --pool nvme-thin --memory 1 --vcpus 1 --playbook rotate_bot.yml$" &&
  called "^vmtool --json create veritech02/icbfs-multi-2 icbfs-multi-v2 --pool nvme-thin --memory 1 --vcpus 1 --playbook rotate_bot.yml$" &&
  ! called "create .*--disk-size" &&
  ! called "create .*--no-wait" &&
  grep "^ssh " "$FAKE_LOG" | grep -q -- "-F $SSHCFG .*bot@icbfs-multi-2.veritech02.vmtool" &&
  none_of "virt-install" "qemu-img" "^virsh" "^sudo"; then
  pass "create-vms.sh: icbfs-multi-N from icbfs-multi-v2 with vmtool create and rotate_bot.yml, then SSH as bot; no virt-install or qemu-img"
else fail "multi create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 "FAKE_VMTOOL_LIST=icbfs-multi-1 icbfs-multi-2 icbfs-fuse-test")
script test/multi/destroy-vms.sh
if [ $rc = 0 ] && called "^vmtool --json delete veritech02/icbfs-multi-1$" && called "^vmtool --json delete veritech02/icbfs-multi-2$" &&
  ! called "delete veritech02/icbfs-fuse-test" && ! called "^virsh"; then
  pass "destroy-vms.sh on a remote host is vmtool delete of each icbfs-multi-*"
else fail "multi destroy: rc=$rc $(cat "$T/err")"; fi

# --- T197: xfstests' guest setup lets fusermount3 mount under /mnt with dev,suid ---

# A fake go writes the binary (a fake icbfs-cli that accepts fs create); the
# fake ssh logs the setup script it is sent, so the case reads that setup.
cat >"$FAKE/go" <<'EOF'
#!/bin/bash
while [ $# -gt 0 ]; do
  if [ "$1" = -o ]; then printf '#!/bin/bash\nexit 0\n' >"$2"; chmod +x "$2"; fi
  shift
done
exit 0
EOF
chmod +x "$FAKE/go"
reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_MINIO_VM_ENDPOINT=http://127.0.0.1:1 ICBFS_MINIO_ENDPOINT=http://127.0.0.1:1
  ICBFS_MINIO_BUCKET=b ICBFS_MINIO_ACCESS_KEY=k ICBFS_MINIO_SECRET_KEY=k)
script test/linux/run-xfstests.sh 192.168.122.10 generic/001
RULE='mount fstype=@{fuse_types} -> /mnt/{,**/},'
PROFILE=/etc/apparmor.d/fusermount3
LOCAL=/etc/apparmor.d/local/fusermount3
# Each line (the mount rule and the two deny lines) goes through the same
# grep -qxF / tee -a pair, and all of it comes before the one reload.
LINES="  for line in \"\$rule\" 'deny capability dac_override,' 'deny capability setuid,'; do"
RELOAD=$(grep -n "apparmor_parser -r $PROFILE" "$FAKE_LOG" | head -1 | cut -d: -f1)
LOOP=$(grep -nxF -- "$LINES" "$FAKE_LOG" | head -1 | cut -d: -f1)
if called "^if \[ -f $PROFILE \]" && grep -qxF -- "  rule='$RULE'" "$FAKE_LOG" &&
  [ -n "$LOOP" ] && [ -n "$RELOAD" ] && [ "$LOOP" -lt "$RELOAD" ] &&
  called "grep -qxF -- \"\$line\" $LOCAL" && called "\"\$line\" | sudo tee -a $LOCAL" &&
  [ "$(grep -c "apparmor_parser -r" "$FAKE_LOG")" = 1 ] &&
  [ "$(grep -c -- "-o allow_other,dev,suid'" "$REPO/test/linux/xfstests-in-container.sh")" = 2 ]; then
  pass "run-xfstests.sh's guest setup writes the fusermount3 rule and the dac_override and setuid deny lines once each and reloads the profile, only if the profile exists; the mounts keep dev,suid"
else fail "xfstests apparmor setup: rc=$rc $(cat "$T/err")"; fi

# --- xfstests runs in a container on the guest (GNU coreutils) ---

TAG=$( { echo 22348afe338c0f6d540c0d7ef0db749eaa51b218; cat "$REPO/test/linux/xfstests/Dockerfile"; } | sha256sum | cut -c1-12)
IMG="icbfs-xfstests:$TAG"
if called "sudo docker image inspect $IMG >/dev/null 2>&1 ||" &&
  called "sudo docker build -q -t $IMG --build-arg XFSTESTS_REV=22348afe338c0f6d540c0d7ef0db749eaa51b218 /home/bot/icbfs-test/test/linux/xfstests" &&
  called "CGO_ENABLED=0 go build -o icbfs-static ./cmd/icbfs" &&
  called "sudo docker run --rm --name xfstests-[0-9]* --privileged --network host --device /dev/fuse  *-v /home/bot/icbfs-test:/icbfs:ro -v /etc/icbfs.env:/etc/icbfs.env:ro  *-v /home/bot/xfstests-run/results:/xfstests/results -v /home/bot/xfstests-run/tmp:/tmp .*  $IMG bash /icbfs/test/linux/xfstests-in-container.sh generic/001$" &&
  ! called "cd /home/bot/xfstests-dev && sudo" ; then
  pass "run-xfstests.sh builds the image if missing (tag from the Dockerfile and XFSTESTS_REV), a static icbfs, and runs the check in a privileged container on the host network with /dev/fuse, the tree read-only, and the guest's results and /tmp folders"
else fail "xfstests container: rc=$rc $(cat "$T/err")"; fi

if called "sudo docker rm -f xfstests-[0-9]*" &&
  called "sudo mkdir -p /home/bot/xfstests-run/results/daemon && { sudo sh -c 'cp /home/bot/xfstests-run/tmp/icbfs-mount-\*.log /home/bot/xfstests-run/results/daemon/'"; then
  pass "run-xfstests.sh copies each mount's daemon log into the results, and removes the container at the end"
else fail "xfstests container cleanup: rc=$rc $(cat "$T/err")"; fi

if called "-e XFSTESTS_007_ITERATIONS='' -e XFSTESTS_013_COUNT='' -e XFSTESTS_008_SIZES=''  *icbfs-xfstests:"; then
  pass "run-xfstests.sh passes the shortening settings into the container, empty (the script's defaults) when nothing is set"
else fail "xfstests shorten: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_MINIO_VM_ENDPOINT=http://127.0.0.1:1 ICBFS_MINIO_ENDPOINT=http://127.0.0.1:1
  ICBFS_MINIO_BUCKET=b ICBFS_MINIO_ACCESS_KEY=k ICBFS_MINIO_SECRET_KEY=k
  XFSTESTS_007_ITERATIONS=100000 XFSTESTS_013_COUNT=1000 "XFSTESTS_008_SIZES=1024 2048 4096 65536")
script test/linux/run-xfstests.sh 192.168.122.10 generic/001
if called "-e XFSTESTS_007_ITERATIONS='100000' -e XFSTESTS_013_COUNT='1000' -e XFSTESTS_008_SIZES='1024 2048 4096 65536'  *icbfs-xfstests:"; then
  pass "run-xfstests.sh passes the XFSTESTS_* settings into the container"
else fail "xfstests shorten settings: rc=$rc $(cat "$T/err")"; fi

# The container's entry: GNU coreutils or nothing, the shortening before
# local.config, the check under XFSTESTS_TIMEOUT.
IC="$REPO/test/linux/xfstests-in-container.sh"
SH=$(grep -n "^bash /icbfs/test/linux/xfstests-shorten.sh \$X$" "$IC" | cut -d: -f1)
LC=$(grep -n "^cat >\$X/local.config" "$IC" | cut -d: -f1)
if grep -q '\*"GNU coreutils"\*) ;;' "$IC" && grep -q 'exit 2 ;;' "$IC" && [ -n "$SH" ] && [ -n "$LC" ] && [ "$SH" -lt "$LC" ] &&
  grep -q '^exec timeout "${XFSTESTS_TIMEOUT:-8h}" ./check "\$@"$' "$IC" &&
  grep -q '^ln -sf /icbfs/icbfs-static /sbin/mount.fuse.icbfs$' "$IC"; then
  pass "the container's entry refuses any ls but GNU coreutils', shortens before local.config, and runs the check under XFSTESTS_TIMEOUT with the static helper"
else fail "xfstests container entry"; fi

# The fuse template builds the same tag the runner looks for.
if grep -q '{ echo "$XFSTESTS_REV"; cat "$dockerfile"; } | sha256sum | cut -c1-12' "$REPO/test/images/fuse.sh" &&
  grep -q "^XFSTESTS_REV=22348afe338c0f6d540c0d7ef0db749eaa51b218" "$REPO/test/images/fuse.sh"; then
  pass "test/images/fuse.sh builds icbfs-xfstests with run-xfstests.sh's tag rule and pin"
else fail "fuse.sh image tag"; fi

echo
if [ "$fails" = 0 ]; then echo "target_test: all passed"; else echo "target_test: $fails failed"; exit 1; fi
