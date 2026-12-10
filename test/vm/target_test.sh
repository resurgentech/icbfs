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

# vmtool: info, inventory, list, tunnel, start, stop, create, delete,
# screenshot. FAKE_VMTOOL_ERROR=<code> fails every call with that code;
# FAKE_VMTOOL_STATE is what info says (default running); FAKE_VMTOOL_MISSING
# lists names info answers not_found for; FAKE_VMTOOL_LIST is list's names.
cat >"$FAKE/vmtool" <<'EOF'
#!/bin/bash
echo "vmtool $*" >>"$FAKE_LOG"
echo "cwd $PWD" >>"$FAKE_LOG.cwd"
args=()
for a in "$@"; do [ "$a" = --json ] || args+=("$a"); done
set -- "${args[@]}"
if [ -n "${FAKE_VMTOOL_ERROR:-}" ]; then
  echo "{\"error\":{\"code\":\"$FAKE_VMTOOL_ERROR\",\"message\":\"host veritech: no answer\"}}" >&2
  exit 1
fi
case "$1" in
inventory) cat "$FAKE_INVENTORY" ;;
info)
  name="${2#*/}"
  for m in ${FAKE_VMTOOL_MISSING:-}; do
    if [ "$m" = "$name" ]; then
      echo "{\"error\":{\"code\":\"not_found\",\"message\":\"no VM $name\"}}" >&2
      exit 1
    fi
  done
  echo "{\"name\":\"$name\",\"state\":\"${FAKE_VMTOOL_STATE:-running}\",\"ip\":\"192.168.122.50\"}" ;;
list)
  printf '{"vms":['
  sep=""
  for n in ${FAKE_VMTOOL_LIST:-}; do
    printf '%s{"host":"%s","name":"%s","state":"running","ip":"192.168.122.%s"}' "$sep" "$2" "$n" "${n##*-}"
    sep=","
  done
  printf '],"errors":[]}\n' ;;
screenshot) : >"$3" ;;
*) ;;
esac
exit 0
EOF
# virsh: domifaddr answers 192.168.122.10 unless FAKE_VIRSH_NOADDR;
# dominfo succeeds for the names in FAKE_VIRSH_DOMAINS; domstate is
# FAKE_VIRSH_STATE (default running); list prints FAKE_VIRSH_LIST.
cat >"$FAKE/virsh" <<'EOF'
#!/bin/bash
echo "virsh $*" >>"$FAKE_LOG"
case "$1" in
domifaddr)
  [ -n "${FAKE_VIRSH_NOADDR:-}" ] && exit 0
  printf ' Name       MAC address          Protocol     Address\n vnet0      52:54:00:00:00:01    ipv4         192.168.122.10/24\n' ;;
dominfo)
  for d in ${FAKE_VIRSH_DOMAINS:-}; do [ "$d" = "$2" ] && exit 0; done
  exit 1 ;;
domstate) echo "${FAKE_VIRSH_STATE:-running}" ;;
list) for n in ${FAKE_VIRSH_LIST:-}; do echo "$n"; done ;;
screenshot) : >"$3" ;;
esac
exit 0
EOF
for t in ssh scp nc; do
  printf '#!/bin/bash\necho "%s $*" >>"$FAKE_LOG"\nexit 0\n' "$t" >"$FAKE/$t"
done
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
reset() { rm -f "$FAKE_LOG" "$FAKE_LOG.cwd" "$T/out" "$T/err"; : >"$FAKE_LOG"; }
called() { grep -q -- "$1" "$FAKE_LOG"; }
# run <lib> <commands>: a fresh bash that sources the lib, then runs the
# commands; stdout to $T/out, stderr to $T/err, status in $rc.
run() {
  local lib="$1"; shift
  env -u ICBFS_VM_HOST -u ICBFS_TEST_VM -u ICBFS_WIN_VM "${ENVS[@]}" \
    bash -c "source '$REPO/$lib' && $*" >"$T/out" 2>"$T/err"
  rc=$?
}

# --- T169: the address ---

reset; ENVS=(ICBFS_TEST_VM=veritech02/icbfs-fuse-test)
run test/linux/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && called "^vmtool --json info veritech02/icbfs-fuse-test" && ! called "^virsh" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "ProxyCommand=.*vmtool tunnel veritech02/icbfs-fuse-test" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "BatchMode=yes" &&
  grep "^ssh " "$FAKE_LOG" | grep -q -- "-i $ICBFS_VM_SSH_KEY " &&
  grep "^ssh " "$FAKE_LOG" | grep -q "ubuntu@192.168.122.50 true" &&
  grep -q "cwd $VMTOOL_DIR" "$FAKE_LOG.cwd"; then
  pass "veritech02/icbfs-fuse-test: vmtool info, a ProxyCommand through vmtool tunnel, no virsh"
else fail "veritech02/icbfs-fuse-test: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run test/linux/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = veritech02/icbfs-fuse-test ] &&
  called "^vmtool --json info veritech02/icbfs-fuse-test" && ! called "^virsh"; then
  pass "a bare name with ICBFS_VM_HOST=veritech02 is veritech02/<name>"
else fail "bare name with ICBFS_VM_HOST: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=()
run test/linux/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && called "^virsh domifaddr icbfs-fuse-test" && ! called "^vmtool" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q ProxyCommand && called "^ssh .*ubuntu@192.168.122.10 true"; then
  pass "a bare name with no ICBFS_VM_HOST is local virsh, as before"
else fail "bare local name: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_TEST_VM=jetfire/icbfs-fuse-test-2)
run test/linux/lib.sh 'echo "$VM_TARGET"; ip=$(vm_ip) && ssh_vm "$ip" true'
if [ $rc = 0 ] && [ "$(head -1 "$T/out")" = icbfs-fuse-test-2 ] &&
  called "^virsh domifaddr icbfs-fuse-test-2" && ! called "^vmtool"; then
  pass "jetfire/<name> is local virsh"
else fail "jetfire/<name>: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_WIN_VM=veritech04/icbfs-win11-test)
run test/windows/lib.sh 'ip=$(vm_ip) && ssh_vm "$ip" hostname'
if [ $rc = 0 ] && called "^vmtool --json info veritech04/icbfs-win11-test" &&
  grep "^ssh " "$FAKE_LOG" | grep -q "ProxyCommand=.*vmtool tunnel veritech04/icbfs-win11-test" &&
  called "^ssh .*Administrator@192.168.122.50 hostname" && ! called "^virsh"; then
  pass "an explicit <host>/<name> wins over ICBFS_VM_HOST; Windows logs in as Administrator"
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
  grep "^ssh " "$FAKE_LOG" | grep -q "vmtool tunnel veritech02/icbfs-multi-1" &&
  grep "^scp " "$FAKE_LOG" | grep -q "vmtool tunnel veritech02/icbfs-multi-1" && ! called "^virsh"; then
  pass "multi: a remote machine's address from vmtool info, its ssh and scp through its own tunnel"
else fail "multi remote: rc=$rc $(cat "$T/err")"; fi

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

echo
if [ "$fails" = 0 ]; then echo "target_test: all passed"; else echo "target_test: $fails failed"; exit 1; fi
