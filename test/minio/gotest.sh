#!/bin/bash
# The Go tests' MinIO: one server a run, on Docker's bridge, no published
# port, no volume. States: docs/STATES.md (TM rows).
#
#   test/minio/gotest.sh run <command> [args...]   start the run's server,
#       run the command with its address in the environment, remove the
#       server however the command ends; the exit status is the command's
#   test/minio/gotest.sh up     start a server for this directory and leave it
#   test/minio/gotest.sh down   remove this directory's servers
#   test/minio/gotest.sh list   one line a test server: directory, run id,
#       created, alive|stale
#
# The directory is $PWD (the module the recipe runs in). `up` holds no
# lock, so its server is stale at once: the next run anywhere removes it
# (TM-2, TM-3); use it to look at a server, not to keep one.
#
# The command's environment: ICBFS_GOTEST_MINIO_ENDPOINT,
# ICBFS_GOTEST_MINIO_ACCESS_KEY, ICBFS_GOTEST_MINIO_SECRET_KEY,
# ICBFS_GOTEST_RUN, ICBFS_GOTEST_SERVER. It never sets ICBFS_MINIO_*,
# which belong to the VM tests' MinIO (lib.sh).
set -uo pipefail

# Must equal Default in internal/testutil/minioimage/minioimage.go
# (gotest_test.sh checks).
DEFAULT_IMAGE="cgr.dev/chainguard/minio:latest"
IMAGE="${ICBFS_MINIO_IMAGE:-$DEFAULT_IMAGE}"
KEY=minioadmin
SECRET=minioadmin
LIMIT=120
PREFIX=icbfs-gotest-
LOCKDIR="${XDG_RUNTIME_DIR:-/tmp}/icbfs-gotest"

DIR="$PWD"
DIRHASH="$(printf '%s' "$DIR" | sha256sum | cut -c1-8)"
LOCK="$LOCKDIR/$DIRHASH.lock"
RUN=
SERVER=
CHILD=

refuse() {
  echo "gotest: $*" >&2
  exit 1
}

# held <hash>: the lock of that directory is held by a live run.
held() {
  local f="$LOCKDIR/$1.lock"
  [ -f "$f" ] || return 1
  ! (flock -n 8) 8<"$f" 2>/dev/null
}

need_docker() {
  command -v docker >/dev/null 2>&1 || refuse "Docker is not installed (no docker on PATH); the Go tests need it"
  docker info >/dev/null 2>&1 || refuse "Docker is not reachable (docker info failed); the Go tests need it"
}

take_lock() {
  mkdir -p "$LOCKDIR" || refuse "cannot make $LOCKDIR"
  exec 9<>"$LOCK"
  if ! flock -n 9; then
    refuse "$DIR is already running a test server (run $(head -n1 "$LOCK" 2>/dev/null)); not starting a second"
  fi
  printf '%s\n' "$RUN" >"$LOCK"
}

# Remove each test container whose directory's lock is free. Our own
# directory's lock is ours, so everything of it that is not this run is
# a leftover.
sweep() {
  local name hash
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    hash="${name#"$PREFIX"}"
    hash="${hash%%-*}"
    if [ "$hash" = "$DIRHASH" ] || ! held "$hash"; then
      docker rm -f "$name" >/dev/null 2>&1
    fi
  done < <(docker ps -a --filter "name=$PREFIX" --format '{{.Names}}')
}

# Remove this run's server and every container labelled with its run id.
remove_server() {
  [ -n "$RUN" ] || return 0
  docker ps -aq --filter "label=icbfs.gotest.run=$RUN" | xargs -r docker rm -f >/dev/null 2>&1
  [ -n "$SERVER" ] && docker rm -f "$SERVER" >/dev/null 2>&1
  return 0
}

# Start the server; sets ENDPOINT. Refuses with one line, leaving
# nothing running.
start_server() {
  SERVER="$PREFIX$DIRHASH-$RUN"
  if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    docker pull "$IMAGE" >/dev/null 2>&1 || refuse "the image $IMAGE is missing and could not be pulled"
  fi
  docker run -d --name "$SERVER" \
    --label "icbfs.gotest.dir=$DIR" --label "icbfs.gotest.run=$RUN" \
    -e MINIO_ROOT_USER="$KEY" -e MINIO_ROOT_PASSWORD="$SECRET" \
    "$IMAGE" server /data >/dev/null 2>&1 || {
    remove_server
    refuse "Docker could not start $IMAGE"
  }
  local ip start now
  ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$SERVER" 2>/dev/null)"
  start="$(date +%s.%N)"
  while :; do
    if [ -z "$ip" ]; then
      ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$SERVER" 2>/dev/null)"
    fi
    if [ -n "$ip" ] && curl -fs --max-time 2 "http://$ip:9000/minio/health/live" >/dev/null 2>&1; then
      break
    fi
    if ! docker inspect -f '{{.State.Running}}' "$SERVER" 2>/dev/null | grep -q true; then
      remove_server
      refuse "the MinIO server did not answer: its container exited"
    fi
    now="$(date +%s.%N)"
    if [ "$(awk -v a="$now" -v b="$start" 'BEGIN{print (a-b > '"$LIMIT"') ? 1 : 0}')" = 1 ]; then
      remove_server
      refuse "the MinIO server did not answer within ${LIMIT}s on http://$ip:9000"
    fi
    sleep 0.3
  done
  now="$(date +%s.%N)"
  echo "gotest: minio answered after $(awk -v a="$now" -v b="$start" 'BEGIN{printf "%.1f", a-b}') s at http://$ip:9000 ($SERVER)" >&2
  ENDPOINT="http://$ip:9000"
}

cmd_run() {
  [ $# -ge 1 ] || refuse "usage: gotest.sh run <command> [args...]"
  need_docker
  RUN="$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
  take_lock
  trap 'remove_server' EXIT
  # An interrupt ends the command, then the server goes.
  trap '[ -n "$CHILD" ] && kill -TERM "$CHILD" 2>/dev/null; wait "$CHILD" 2>/dev/null; exit 130' INT
  trap '[ -n "$CHILD" ] && kill -TERM "$CHILD" 2>/dev/null; wait "$CHILD" 2>/dev/null; exit 143' TERM
  trap '[ -n "$CHILD" ] && kill -TERM "$CHILD" 2>/dev/null; wait "$CHILD" 2>/dev/null; exit 129' HUP
  sweep
  start_server
  # The command must not hold the lock: 9>&-.
  ICBFS_GOTEST_MINIO_ENDPOINT="$ENDPOINT" \
    ICBFS_GOTEST_MINIO_ACCESS_KEY="$KEY" ICBFS_GOTEST_MINIO_SECRET_KEY="$SECRET" \
    ICBFS_GOTEST_RUN="$RUN" ICBFS_GOTEST_SERVER="$SERVER" \
    "$@" 9>&- &
  CHILD=$!
  local st
  wait "$CHILD"
  st=$?
  CHILD=
  exit "$st"
}

cmd_up() {
  need_docker
  RUN="$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
  take_lock
  sweep
  start_server
  echo "ICBFS_GOTEST_MINIO_ENDPOINT=$ENDPOINT"
  echo "ICBFS_GOTEST_MINIO_ACCESS_KEY=$KEY"
  echo "ICBFS_GOTEST_MINIO_SECRET_KEY=$SECRET"
  echo "ICBFS_GOTEST_RUN=$RUN"
  echo "ICBFS_GOTEST_SERVER=$SERVER"
  # The lock is released as this process ends: the server is stale.
}

cmd_down() {
  need_docker
  if held "$DIRHASH"; then
    refuse "$DIR is running a test server (run $(head -n1 "$LOCK" 2>/dev/null)); not removing it"
  fi
  docker ps -aq --filter "label=icbfs.gotest.dir=$DIR" | xargs -r docker rm -f >/dev/null 2>&1
  return 0
}

cmd_list() {
  need_docker
  local name dir run created hash state
  while IFS='|' read -r name dir run created; do
    [ -n "$name" ] || continue
    hash="${name#"$PREFIX"}"
    hash="${hash%%-*}"
    state=stale
    held "$hash" && state=alive
    printf '%s %s %s %s\n' "$dir" "$run" "$created" "$state"
  done < <(docker ps -a --filter "name=$PREFIX" --format '{{.Names}}|{{.Label "icbfs.gotest.dir"}}|{{.Label "icbfs.gotest.run"}}|{{.CreatedAt}}')
}

case "${1:-}" in
run)
  shift
  cmd_run "$@"
  ;;
up) cmd_up ;;
down) cmd_down ;;
list) cmd_list ;;
*)
  echo "usage: gotest.sh run <command> [args...] | up | down | list" >&2
  exit 2
  ;;
esac
