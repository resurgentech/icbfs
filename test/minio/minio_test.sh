#!/bin/bash
# shellcheck disable=SC2016 # the commands run quoted, in the child bash
# The harness for test/minio/lib.sh: a fake vmtool (as $VMTOOL_DIR/vmtool)
# and a fake ssh that records its commands; an ssh -N -L forward is a
# local listener standing in for MinIO, which records the requests it
# gets. No VM, no lab host, no Docker.
#
#   test/minio/minio_test.sh [script ...]
#
# Each script named is also checked for a docker invocation (icbfs-pro
# passes its server/test/linux/run-logging-test.sh).
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
T="$(mktemp -d)"
FAKE="$T/bin"
mkdir -p "$FAKE" "$T/state" "$T/home"
export FAKE_LOG="$T/calls" FAKE_STATE="$T/state" FAKE_MINIO_LOG="$T/minio-requests"
export VMTOOL_DIR="$FAKE" PATH="$FAKE:$PATH"
export ICBFS_TEST_HOME="$T/home" ICBFS_VM_SSH_KEY="$T/id_ed25519"
cleanup() {
  # Any listener a failed case left behind, by the pid it wrote.
  local p
  for p in "$T"/listener.*.pid; do [ -f "$p" ] && kill "$(cat "$p")" 2>/dev/null; done
  rm -rf "$T"
}
trap cleanup EXIT

cat >"$FAKE/vmtool" <<'EOF'
#!/bin/bash
echo "vmtool $*" >>"$FAKE_LOG"
args=()
for a in "$@"; do [ "$a" = --json ] || args+=("$a"); done
set -- "${args[@]}"
name="${2#*/}"
s="${FAKE_VMTOOL_STATE:-running}"
[ -f "$FAKE_STATE/$name" ] && s="$(cat "$FAKE_STATE/$name")"
case "$1" in
info)
  if [ "$s" = missing ]; then
    echo "{\"error\":{\"code\":\"not_found\",\"message\":\"no VM $name\"}}" >&2
    exit 1
  fi
  ip="192.168.122.60"; [ "$s" = running ] || ip=""
  echo "{\"name\":\"$name\",\"state\":\"$s\",\"ip\":\"$ip\"}" ;;
ssh-config) echo '{"config":"Host *.vmtool\n  User bot\n  BatchMode yes\n"}' ;;
start | create) echo running >"$FAKE_STATE/$name" ;;
delete) echo missing >"$FAKE_STATE/$name" ;;
esac
exit 0
EOF
# The listener: answers 200 to everything, records "METHOD path".
cat >"$T/listener.py" <<'EOF'
import http.server, os, sys
log = os.environ["FAKE_MINIO_LOG"]
class H(http.server.BaseHTTPRequestHandler):
    def answer(self):
        n = int(self.headers.get("Content-Length") or 0)
        if n:
            self.rfile.read(n)
        with open(log, "a") as f:
            f.write(f"{self.command} {self.path} {self.headers.get('x-minio-force-delete', '')}\n")
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()
    do_GET = do_PUT = do_DELETE = do_HEAD = do_POST = answer
    def log_message(self, *a):
        pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
EOF
# ssh: -N -L <port>:127.0.0.1:9000 becomes the listener on that port.
cat >"$FAKE/ssh" <<EOF
#!/bin/bash
echo "ssh \$*" >>"\$FAKE_LOG"
fwd=""
prev=""
for a in "\$@"; do [ "\$prev" = -L ] && fwd="\$a"; prev="\$a"; done
if [ -n "\$fwd" ]; then
  port="\$(echo "\$fwd" | awk -F: '{ print (NF == 4 ? \$2 : \$1) }')"
  echo \$\$ >"$T/listener.\$\$.pid"
  exec python3 "$T/listener.py" "\$port"
fi
if [ -n "\${FAKE_SSH_FAIL:-}" ]; then case "\$*" in *"\$FAKE_SSH_FAIL"*) exit 1 ;; esac; fi
case "\$*" in *"df -BG"*) printf ' Avail Used\n %s %s\n' "\${FAKE_DF_AVAIL:-150G}" "\${FAKE_DF_USED:-10G}" ;; esac
exit 0
EOF
for t in scp docker virsh; do
  printf '#!/bin/bash\necho "%s $*" >>"$FAKE_LOG"\nexit 0\n' "$t" >"$FAKE/$t"
done
printf '#!/bin/bash\nexit 0\n' >"$FAKE/sleep"
chmod +x "$FAKE"/*

fails=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; sed 's/^/        /' "$FAKE_LOG" "$FAKE_MINIO_LOG" 2>/dev/null; fails=$((fails+1)); }
reset() { rm -f "$FAKE_LOG" "$FAKE_MINIO_LOG" "$T/out" "$T/err" "$FAKE_STATE"/*; : >"$FAKE_LOG"; : >"$FAKE_MINIO_LOG"; }
called() { grep -q -- "$1" "$FAKE_LOG"; }
listeners_gone() { local p; for p in "$T"/listener.*.pid; do [ -f "$p" ] && kill -0 "$(cat "$p")" 2>/dev/null && return 1; done; return 0; }
run() {
  env -u ICBFS_VM_HOST -u ICBFS_TEST_VM -u ICBFS_MINIO_VM -u ICBFS_MINIO_ENDPOINT -u ICBFS_MINIO_VM_ENDPOINT -u ICBFS_MINIO_BUCKET -u ICBFS_MINIO_DELETE_GUEST -u ICBFS_MINIO_CREATED -u ICBFS_VM_COMMENT \
    "${ENVS[@]}" timeout -k 5 60 bash -c "source '$HERE/lib.sh' && $*" >"$T/out" 2>"$T/err"
  rc=$?
}

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run 'minio_up && echo "E=$ICBFS_MINIO_ENDPOINT" && echo "V=$ICBFS_MINIO_VM_ENDPOINT" && echo "B=$ICBFS_MINIO_BUCKET" && minio_down
  minio_up && echo "B2=$ICBFS_MINIO_BUCKET" && minio_down'
E="$(sed -n 's/^E=//p' "$T/out")"; V="$(sed -n 's/^V=//p' "$T/out")"; B="$(sed -n 's/^B=//p' "$T/out")"
port="${E##*:}"
if [ $rc = 0 ] && [[ "$E" =~ ^http://127\.0\.0\.1:[0-9]+$ ]] && [ "$V" = http://192.168.122.60:9000 ]; then
  pass "both endpoints: $E from here, $V from the test guests"
else fail "endpoints: rc=$rc out=$(cat "$T/out") $(cat "$T/err")"; fi

if grep "^ssh " "$FAKE_LOG" | grep -- "-N" | grep -- "-L 127.0.0.1:$port:127.0.0.1:9000" |
  grep -- "-F $T/home/test/vm/work/ssh-config " | grep -q "bot@icbfs-minio.veritech02.vmtool" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q -e "ubuntu@" -e ProxyCommand -e " -i " &&
  [ "$(grep -c "^vmtool --json ssh-config" "$FAKE_LOG")" = 1 ]; then
  pass "the forward is ssh -N -L to the MinIO guest's 127.0.0.1:9000 as bot at icbfs-minio.<host>.vmtool, with the vmtool ssh-config file"
else fail "forward"; fi

if [ "$(grep "^ssh " "$FAKE_LOG" | grep "bot@icbfs-minio.veritech02.vmtool" | grep -c "date -s")" = 2 ] &&
  [ "$(grep -c "NTPSynchronized" "$FAKE_LOG")" = 2 ]; then
  pass "each minio_up sets the MinIO guest's clock (date -s, then timesyncd)"
else fail "clock"; fi

if [[ "$B" =~ ^icbfs-test-[0-9]+-[0-9]+$ ]] && ! grep -q "^B2=$B$" "$T/out" &&
  grep -q "^PUT /$B $" "$FAKE_MINIO_LOG" && grep -q "^PUT /$B?versioning $" "$FAKE_MINIO_LOG"; then
  pass "each run gets its own bucket ($B), created and versioned"
else fail "bucket: $B"; fi

if grep -q "^DELETE /$B true$" "$FAKE_MINIO_LOG" && ! called "vmtool .*delete" && ! called "vmtool .*stop" &&
  listeners_gone && ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
  pass "minio_down deletes the bucket and stops the forward; the guest stays"
else fail "down: $(ls "$T")"; fi

if ! called "^docker" && ! called "^virsh" && ! grep -q -E '^[^#]*\bdocker\b' "$HERE/lib.sh" "$HERE/up.sh" "$HERE/down.sh" "$HERE/with-minio.sh" &&
  ! grep -q virbr0 "$HERE/lib.sh"; then
  pass "no docker and no virbr0 in test/minio"
else fail "docker"; fi

if [ "$(grep "^ssh " "$FAKE_LOG" | grep "bot@icbfs-minio.veritech02.vmtool" | grep -c "systemctl start minio")" = 2 ]; then
  pass "each minio_up starts minio.service on the MinIO guest"
else fail "service start"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_MINIO_VM=self ICBFS_TEST_VM=icbfs-fuse-test-a1)
run 'minio_up && echo "V=$ICBFS_MINIO_VM_ENDPOINT" && echo "G=$ICBFS_MINIO_VM" && minio_down'
if [ $rc = 0 ] && grep -q "^G=veritech02/icbfs-fuse-test-a1$" "$T/out" &&
  grep "^ssh " "$FAKE_LOG" | grep -- "-N" | grep -q "bot@icbfs-fuse-test-a1.veritech02.vmtool" &&
  grep "^ssh " "$FAKE_LOG" | grep "bot@icbfs-fuse-test-a1.veritech02.vmtool" | grep -q "systemctl start minio" &&
  ! grep -q "icbfs-minio" "$FAKE_LOG" && ! called "vmtool .*delete"; then
  pass "ICBFS_MINIO_VM=self: MinIO on the test guest (ICBFS_TEST_VM), started there; no MinIO guest, nothing deleted"
else fail "self: rc=$rc $(cat "$T/out" "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech04 ICBFS_MINIO_VM=self)
run 'minio_up && echo "G=$ICBFS_MINIO_VM" && minio_down'
if [ $rc = 0 ] && grep -q "^G=veritech04/icbfs-fuse-test$" "$T/out"; then
  pass "ICBFS_MINIO_VM=self with no ICBFS_TEST_VM is icbfs-fuse-test on ICBFS_VM_HOST"
else fail "self default: rc=$rc $(cat "$T/out" "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_MINIO_VM=self FAKE_SSH_FAIL="systemctl start minio")
run 'minio_up; echo "rc=$?"; minio_down'
if grep -q "^rc=1$" "$T/out" && grep -q "could not start minio.service on veritech02/icbfs-fuse-test" "$T/err" &&
  ! grep "^ssh " "$FAKE_LOG" | grep -q -- "-N"; then
  pass "a guest without minio.service fails minio_up, saying so, before any forward"
else fail "no service: $(cat "$T/out" "$T/err")"; fi

reset; ENVS=(ICBFS_MINIO_VM=veritech03/icbfs-minio FAKE_VMTOOL_STATE=missing)
run 'minio_up && minio_down'
if [ $rc = 0 ] && called "^vmtool --json create veritech03/icbfs-minio icbfs-minio-v2 --pool nvme-thin --memory 2 --vcpus 1 --disk-size 160 --playbook rotate_bot.yml$" &&
  ! called "create .*--no-wait"; then
  pass "a missing MinIO guest is created from icbfs-minio-v2 with a 160 GiB root (--disk-size 160), rotate_bot.yml and no --no-wait (ICBFS_MINIO_VM names it)"
else fail "create: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02)
run 'minio_down'
if [ $rc = 0 ] && ! called "^vmtool" && ! called "^ssh"; then
  pass "minio_down with nothing up does nothing"
else fail "down alone: rc=$rc $(cat "$T/err")"; fi

# --- T198: multi-test's guest of its own ---
reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_VMTOOL_STATE=missing)
run 'minio_multi_guest; echo "G=$ICBFS_MINIO_VM"; minio_up && minio_down'
G="$(sed -n 's/^G=//p' "$T/out")"
if [ $rc = 0 ] && [[ "$G" =~ ^veritech02/icbfs-minio-multi-[0-9a-f]{8}$ ]] &&
  called "^vmtool --json create $G icbfs-minio-v2 --pool nvme-thin --memory 2 --vcpus 1 --disk-size 160 --playbook rotate_bot.yml --comment .*multi-test.*may be deleted" &&
  [ "$(grep -c "^vmtool --json delete" "$FAKE_LOG")" = 1 ] && called "^vmtool --json delete $G$"; then
  pass "the multi route creates $G (160 GiB, rotate_bot.yml, a comment) and minio_down deletes exactly that guest"
else fail "multi guest: rc=$rc G=$G $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_VMTOOL_STATE=running ICBFS_MINIO_VM=veritech02/icbfs-minio-multi-aaaa1111 ICBFS_MINIO_DELETE_GUEST=1)
run 'minio_up && minio_down'
if [ $rc = 0 ] && ! called "vmtool .*create" && ! called "vmtool .*delete" && ! called "vmtool .*stop"; then
  pass "a guest that already existed is not deleted, flag or not"
else fail "existing guest: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_VMTOOL_STATE=missing)
run 'minio_multi_guest; minio_up && minio_down; minio_down'
if [ $rc = 0 ] && [ "$(grep -c "^vmtool --json delete" "$FAKE_LOG")" = 1 ]; then
  pass "minio_down deletes the guest once (a second call does nothing)"
else fail "delete once: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_VMTOOL_STATE=missing)
run 'minio_up && minio_down'
if [ $rc = 0 ] && called "^vmtool --json create veritech02/icbfs-minio icbfs-minio-v2 " && ! called "vmtool .*delete"; then
  pass "the shared icbfs-minio is created if missing but never deleted (no flag)"
else fail "shared: rc=$rc $(cat "$T/err")"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 ICBFS_MINIO_VM=veritech02/icbfs-minio FAKE_VMTOOL_STATE=missing)
run 'minio_multi_guest; echo "G=$ICBFS_MINIO_VM"'
if [ "$(sed -n 's/^G=//p' "$T/out")" = veritech02/icbfs-minio ]; then
  pass "a caller-set ICBFS_MINIO_VM is left as it is by minio_multi_guest"
else fail "caller vm"; fi

reset; ENVS=(FAKE_VMTOOL_STATE=missing)
run 'minio_multi_guest; echo "G=${ICBFS_MINIO_VM:-none}"'
if [ "$(sed -n 's/^G=//p' "$T/out")" = none ]; then
  pass "a local run (no ICBFS_VM_HOST) gets no guest of its own"
else fail "local"; fi

reset; ENVS=(ICBFS_VM_HOST=veritech02 FAKE_DF_AVAIL=50G FAKE_DF_USED=70G)
run 'minio_up && { minio_require_space 120; echo "rc=$?"; minio_require_space 50; echo "rc=$?"; minio_space; }; minio_down'
if [ $rc = 0 ] && [ "$(sed -n 's/^rc=//p' "$T/out" | tr '\n' ' ')" = "1 0 " ] && grep -q "^50 70$" "$T/out" &&
  grep -q "veritech02/icbfs-minio has 50 GiB free in /var/lib/minio, the run needs 120 GiB" "$T/err" &&
  [ "$(grep "^ssh " "$FAKE_LOG" | grep -c "df -BG --output=avail,used /var/lib/minio")" = 3 ] &&
  ! called "mount"; then
  pass "free-space check: refuses with one line naming the guest, the free space and the need; mounts nothing"
else fail "space: rc=$rc out=$(cat "$T/out") err=$(cat "$T/err")"; fi

if awk '/minio_require_space/ && !a { a = NR } /icbfs mount/ && !m { m = NR } END { exit !(a && m && a < m) }' "$HERE/../multi/run-multi.sh"; then
  pass "run-multi.sh checks the space before it mounts anything"
else fail "run-multi order"; fi

for s in "$@"; do
  if [ -f "$s" ] && ! grep -q -E '^[^#]*\bdocker\b' "$s"; then
    pass "$(basename "$s") has no docker invocation"
  else fail "$s: docker, or missing"; fi
done

echo
if [ "$fails" = 0 ]; then echo "minio_test: all passed"; else echo "minio_test: $fails failed"; exit 1; fi
