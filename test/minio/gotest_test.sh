#!/bin/bash
# shellcheck disable=SC2016,SC2319 # commands run quoted in a child sh; check reads $? of the test line
# Tests of test/minio/gotest.sh against the real Docker: the rows
# TM-1 to TM-8 and TM-15 of docs/STATES.md, the default image, and
# TM-16 (only-helper.sh red on a file that imports the container
# library, green without it).
#
#   test/minio/gotest_test.sh
#
# Every container a case makes is removed at the end, and its lock file.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
GT="$HERE/gotest.sh"
T="$(mktemp -d)"
LOCKDIR="${XDG_RUNTIME_DIR:-/tmp}/icbfs-gotest"
PASS=0
FAIL=0
PIDS=()
DIRS=()

dirhash() { printf '%s' "$1" | sha256sum | cut -c1-8; }
newdir() {
  local d
  d="$(mktemp -d "$T/dir.XXXXXX")"
  DIRS+=("$d")
  echo "$d"
}
cleanup() {
  local p d f
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done
  for f in "$T"/*.cmdpid; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null; done
  for d in "${DIRS[@]}"; do
    docker ps -aq --filter "label=icbfs.gotest.dir=$d" | xargs -r docker rm -f >/dev/null 2>&1
    rm -f "$LOCKDIR/$(dirhash "$d").lock"
  done
  rm -rf "$T"
}
trap cleanup EXIT

ok() {
  PASS=$((PASS + 1))
  echo "ok   $1"
}
bad() {
  FAIL=$((FAIL + 1))
  echo "FAIL $1: $2"
}
check() { # name, result of the condition (0 = pass), detail
  if [ "$2" -eq 0 ]; then ok "$1"; else bad "$1" "${3:-}"; fi
}
# the containers of a directory, one name a line
servers_of() { docker ps -a --filter "label=icbfs.gotest.dir=$1" --format '{{.Names}}'; }
# wait (bounded) for a file to be there
waitfile() {
  local i
  for ((i = 0; i < 300; i++)); do [ -s "$1" ] && return 0; sleep 0.2; done
  return 1
}
# Start a run of directory $1 in the background. Its command writes the
# server's name to $2 and its own pid to $2.cmdpid, then sleeps. RUNPID
# is the run's pid.
RUNPID=
startrun() {
  (cd "$1" && exec perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV' "$GT" run sh -c 'echo "$$" >"$1.cmdpid"; echo "$ICBFS_GOTEST_SERVER" >"$1.tmp"; mv "$1.tmp" "$1"; exec sleep 120' sh "$2" >"$2.out" 2>&1) &
  RUNPID=$!
  PIDS+=("$RUNPID")
}
# kill -9 the run (not its command), then the command by its own pid
killrun() {
  kill -9 "$RUNPID" 2>/dev/null
  wait "$RUNPID" 2>/dev/null
  [ -f "$1.cmdpid" ] && kill "$(cat "$1.cmdpid")" 2>/dev/null
  return 0
}
running() { docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null | grep -q true; }

# --- the script's default image is the one minioimage.go names
want="$(sed -n 's/^const Default = "\(.*\)"$/\1/p' "$ROOT/internal/testutil/minioimage/minioimage.go")"
got="$(sed -n 's/^DEFAULT_IMAGE="\(.*\)"$/\1/p' "$GT" 2>/dev/null)"
[ -n "$want" ] && [ "$want" = "$got" ]
check "default image equals minioimage.go's" $? "script '$got', minioimage.go '$want'"

# --- TM-1: lock taken, a server with a new run id, no port, no volume, answering
A="$(newdir)"
out="$(cd "$A" && "$GT" run sh -c '
  echo "server=$ICBFS_GOTEST_SERVER run=$ICBFS_GOTEST_RUN ep=$ICBFS_GOTEST_MINIO_ENDPOINT keys=$ICBFS_GOTEST_MINIO_ACCESS_KEY/$ICBFS_GOTEST_MINIO_SECRET_KEY"
  echo "ports=$(docker inspect -f "{{json .HostConfig.PortBindings}}{{json .NetworkSettings.Ports}}" "$ICBFS_GOTEST_SERVER")"
  echo "mounts=$(docker inspect -f "{{len .Mounts}}{{len .HostConfig.Binds}}" "$ICBFS_GOTEST_SERVER")"
  echo "labels=$(docker inspect -f "{{index .Config.Labels \"icbfs.gotest.dir\"}} {{index .Config.Labels \"icbfs.gotest.run\"}}" "$ICBFS_GOTEST_SERVER")"
  curl -fs --max-time 5 "$ICBFS_GOTEST_MINIO_ENDPOINT/minio/health/live" && echo "live=yes"
  echo "ICBFS_MINIO_ENDPOINT=${ICBFS_MINIO_ENDPOINT-unset}"
' 2>&1)"
h="$(dirhash "$A")"
echo "$out" | grep -Eq "^server=icbfs-gotest-$h-[0-9a-f]{8} run=[0-9a-f]{8} ep=http://[0-9.]+:9000 keys=minioadmin/minioadmin$"
check "TM-1 name, run id, endpoint and keys in the environment" $? "$out"
echo "$out" | grep -Eq '^ports=(null|\{\}){2}$'
check "TM-1 no published port" $? "$out"
echo "$out" | grep -q '^mounts=00$'
check "TM-1 no volume" $? "$out"
echo "$out" | grep -Eq "^labels=$A [0-9a-f]{8}$"
check "TM-1 labels dir and run" $? "$out"
echo "$out" | grep -q '^live=yes$'
check "TM-1 answers on its bridge address" $? "$out"
echo "$out" | grep -q '^ICBFS_MINIO_ENDPOINT=unset$'
check "TM-1 never sets ICBFS_MINIO_*" $? "$out"
echo "$out" | grep -Eq 'minio answered after [0-9.]+ s'
check "TM-1 prints the real wait" $? "$out"

# --- TM-5: the command's status is the run's; the server and lock are gone
(cd "$A" && "$GT" run sh -c 'echo "$ICBFS_GOTEST_SERVER" >"$1"; exit 7' sh "$T/tm5") >/dev/null 2>&1
st=$?
[ "$st" -eq 7 ]
check "TM-5 exit status is the command's" $? "status $st"
[ -z "$(servers_of "$A")" ] && ! docker inspect "$(cat "$T/tm5")" >/dev/null 2>&1
check "TM-5 the server is removed" $? "$(servers_of "$A")"
(cd "$A" && "$GT" run true) >/dev/null 2>&1
check "TM-5 the lock is released (a new run starts)" $?

# --- TM-6: INT, TERM, HUP remove the server and release the lock
for sig in INT TERM HUP; do
  rm -f "$T/tm6"
  startrun "$A" "$T/tm6"
  if ! waitfile "$T/tm6"; then
    bad "TM-6 $sig" "run did not start: $(cat "$T/tm6.out" 2>/dev/null)"
    killrun "$T/tm6"
    continue
  fi
  name="$(cat "$T/tm6")"
  kill -"$sig" "$RUNPID"
  for _ in $(seq 1 100); do kill -0 "$RUNPID" 2>/dev/null || break; sleep 0.2; done
  ! kill -0 "$RUNPID" 2>/dev/null && ! docker inspect "$name" >/dev/null 2>&1 && [ -z "$(servers_of "$A")" ]
  check "TM-6 $sig removes the server and ends the run" $? "$(servers_of "$A")"
  (cd "$A" && "$GT" run true) >/dev/null 2>&1
  check "TM-6 $sig releases the lock" $?
done

# --- TM-4: a second run of a directory whose lock is held is refused at once
rm -f "$T/tm4"
startrun "$A" "$T/tm4"
if waitfile "$T/tm4"; then
  first="$(cat "$T/tm4")"
  firstrun="${first##*-}"
  start=$SECONDS
  second="$(cd "$A" && "$GT" run echo hi 2>&1)"
  st=$?
  [ "$st" -ne 0 ] && [ "$(echo "$second" | wc -l)" -eq 1 ] && echo "$second" | grep -q "$A" && echo "$second" | grep -q "$firstrun" && [ $((SECONDS - start)) -lt 5 ]
  check "TM-4 refused at once with one line naming the directory and the first run" $? "status $st: $second"
  running "$first" && kill -0 "$RUNPID" 2>/dev/null
  check "TM-4 the first run is undisturbed" $?

  # --- TM-15: list shows it alive
  "$GT" list | grep -E "^$A +$firstrun +.* alive$" >/dev/null
  check "TM-15 list shows the running server as alive" $? "$("$GT" list)"

  # --- TM-3 (held): a run of another directory leaves a held lock's server alone
  B="$(newdir)"
  (cd "$B" && "$GT" run true) >/dev/null 2>&1
  running "$first"
  check "TM-3 a server whose lock is held is not touched" $?

  # --- TM-7: kill -9 leaves the server, its lock free: stale
  killrun "$T/tm4"
  running "$first"
  check "TM-7 the server is left after kill -9" $?
  "$GT" list | grep -E "^$A +$firstrun +.* stale$" >/dev/null
  check "TM-15 list shows the left server as stale" $? "$("$GT" list)"

  # --- TM-3 (free): a run of another directory removes it
  (cd "$B" && "$GT" run true) >/dev/null 2>&1
  ! docker inspect "$first" >/dev/null 2>&1
  check "TM-3 a stale server of another directory is removed" $? "$(servers_of "$A")"
else
  bad "TM-4" "run did not start: $(cat "$T/tm4.out" 2>/dev/null)"
  killrun "$T/tm4"
fi

# --- TM-2: a stale server of this directory is removed by the next run
rm -f "$T/tm2"
startrun "$A" "$T/tm2"
if waitfile "$T/tm2"; then
  old="$(cat "$T/tm2")"
  killrun "$T/tm2"
  running "$old" || bad "TM-2 setup" "no left server"
  (cd "$A" && "$GT" run true) >/dev/null 2>&1
  ! docker inspect "$old" >/dev/null 2>&1
  check "TM-2 an earlier run's server is removed by the next run" $? "$(servers_of "$A")"
else
  bad "TM-2" "run did not start"
  killrun "$T/tm2"
fi

# --- TM-8: refused before the command, with one line, nothing left running
before="$(docker ps -aq --filter name=icbfs-gotest- | sort)"
out="$(cd "$A" && ICBFS_MINIO_IMAGE=icbfs-no-such-registry.invalid/minio:none "$GT" run sh -c 'echo COMMAND-RAN' 2>&1)"
st=$?
after="$(docker ps -aq --filter name=icbfs-gotest- | sort)"
[ "$st" -ne 0 ] && [ "$(echo "$out" | wc -l)" -eq 1 ] && ! echo "$out" | grep -q COMMAND-RAN && echo "$out" | grep -qi 'image' && [ "$before" = "$after" ]
check "TM-8 a missing image is refused with one line" $? "status $st: $out"
mkdir -p "$T/fakebin"
printf '#!/bin/sh\nexit 1\n' >>"$T/fakebin/docker"
chmod +x "$T/fakebin/docker"
out="$(cd "$A" && PATH="$T/fakebin:$PATH" "$GT" run sh -c 'echo COMMAND-RAN' 2>&1)"
st=$?
[ "$st" -ne 0 ] && [ "$(echo "$out" | wc -l)" -eq 1 ] && ! echo "$out" | grep -q COMMAND-RAN && echo "$out" | grep -qi 'docker'
check "TM-8 Docker not there is refused with one line" $? "status $st: $out"

# --- TM-15: list runs and prints one line a container
"$GT" list >>"$T/list.out" 2>&1
check "TM-15 list runs" $? "$(cat "$T/list.out")"

# --- TM-16: only-helper.sh red on a file that imports the container library
M="$T/mod"
mkdir -p "$M/pkg" "$M/internal/testutil/miniotest"
printf 'package pkg\n\nimport (\n\t"testing"\n\n\t"github.com/testcontainers/testcontainers-go"\n)\n' >>"$M/pkg/bad_test.go"
printf 'package miniotest\n\nimport "github.com/testcontainers/testcontainers-go"\n' >>"$M/internal/testutil/miniotest/ok.go"
printf 'package pkg\n\nimport "testing"\n' >>"$M/pkg/good_test.go"
out="$("$HERE/only-helper.sh" "$M" 2>&1)"
st=$?
[ "$st" -ne 0 ] && echo "$out" | grep -q 'pkg/bad_test.go' && ! echo "$out" | grep -q 'good_test.go' && ! echo "$out" | grep -q 'miniotest/ok.go'
check "TM-16 red on a file that imports the library, naming it" $? "status $st: $out"
printf 'package pkg\n\nimport "github.com/testcontainers/testcontainers-go/modules/minio"\n' >>"$M/pkg/single_test.go"
rm "$M/pkg/bad_test.go"
out="$("$HERE/only-helper.sh" "$M" 2>&1)"
st=$?
[ "$st" -ne 0 ] && echo "$out" | grep -q 'pkg/single_test.go'
check "TM-16 red on a single-line import" $? "status $st: $out"
rm "$M/pkg/single_test.go"
out="$("$HERE/only-helper.sh" "$M" 2>&1)"
st=$?
[ "$st" -eq 0 ]
check "TM-16 green without it" $? "status $st: $out"

echo
echo "gotest_test.sh: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
