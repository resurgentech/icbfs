#!/bin/bash
# The MinIO for one test run. Sourced, not run directly — use
# with-minio.sh (or up.sh/down.sh by hand). The harness is minio_test.sh.
#
# MinIO runs on a VM, ICBFS_MINIO_VM (default $ICBFS_VM_HOST/icbfs-minio,
# a target as test/vm/target.sh reads it), cloned from the store image
# icbfs-minio-v2 when it is missing and started when it is shut off.
# The guest outlives the run; each run gets its own bucket on it, and
# minio_down deletes that bucket, never the guest. Nothing here claims
# the lab host: the agent claims it and waits until it is usable first.
# The Go unit tests don't use this: they start their own MinIO through
# testcontainers.
#
# This machine reaches MinIO through an ssh -N -L forward (as bot at
# <name>.<host>.vmtool, vmtool ssh-config) to the guest's 127.0.0.1:9000: ICBFS_MINIO_ENDPOINT.
# The test guests, on the same host, reach it at the guest's own address:
# ICBFS_MINIO_VM_ENDPOINT.

# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/../vm/target.sh"

ICBFS_MINIO_ACCESS_KEY="${ICBFS_MINIO_ACCESS_KEY:-minioadmin}"
ICBFS_MINIO_SECRET_KEY="${ICBFS_MINIO_SECRET_KEY:-minioadmin}"

# minio_ssh <ip> <command...>: on the guest minio_up is readying (MINIO_TARGET).
minio_ssh() {
  local ip="$1"; shift
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    "${VM_TARGET_SSH_OPTS[@]}" -o ConnectTimeout=15 "$(vm_target_dest "$MINIO_TARGET" "$ip")" "$@"
}

# minio_sync_clock sets the MinIO guest's clock to this machine's. The
# store's clock is MinIO's, and the test guests are set to this machine's
# (sync_vm_clock), so both agree through the runner; the guest outlives a
# run, so this is every run. The same body as test/linux/lib.sh's
# sync_vm_clock (whose comment records pjdfstest's chmod/00.t failing on
# a ctime before a creation the store timed); that lib is not sourced
# here because sourcing it resolves the Linux test VM.
minio_sync_clock() {
  local ip="$1"
  minio_ssh "$ip" "sudo date -s @$(date +%s.%N) >/dev/null; sudo systemctl try-restart systemd-timesyncd 2>/dev/null
    for i in \$(seq 1 60); do [ \"\$(timedatectl show -p NTPSynchronized --value)\" = yes ] && exit 0; sleep 1; done; exit 0"
}

# minio_guest_up <target>: the guest exists, runs and answers SSH; prints
# its address.
minio_guest_up() {
  local t="$1" state ip="" i started=0
  vm_ensure_target "$t" || return 1
  for i in $(seq 1 120); do
    state="$(vm_target_state "$t")" || return 1
    if [ "$state" = "shut off" ] && [ $started = 0 ]; then
      echo "minio: starting $t" >&2
      vm_target_start "$t" || return 1
      started=1
    fi
    if [ "$state" = running ]; then
      ip="$(vm_target_ip "$t")" || return 1
      if [ -n "$ip" ] && minio_ssh "$ip" true >/dev/null 2>&1; then
        echo "$ip"
        return 0
      fi
    fi
    sleep 5
  done
  echo "minio: $t did not come up (state ${state:-unknown}, address ${ip:-none}) after $((i * 5))s" >&2
  return 1
}

# minio_up readies the MinIO guest, sets its clock, forwards a local port
# to it, and makes this run's empty, versioned bucket. It exports
# ICBFS_MINIO_VM (the target), ICBFS_MINIO_FORWARD_PID, ICBFS_MINIO_ENDPOINT
# (from this machine), ICBFS_MINIO_VM_ENDPOINT (from the test guests),
# ICBFS_MINIO_BUCKET and the access/secret keys.
minio_up() {
  local t ip port i
  t="$(vm_target_resolve "${ICBFS_MINIO_VM:-${ICBFS_VM_HOST:+$ICBFS_VM_HOST/}icbfs-minio}")" || return 1
  vm_target_ssh_opts "$t" || return 1
  MINIO_TARGET="$t"
  ip="$(minio_guest_up "$t")" || return 1
  minio_sync_clock "$ip" || { echo "minio: could not set $t's clock" >&2; return 1; }

  port="$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')" || return 1
  # Its output goes nowhere, so eval "$(up.sh)" does not wait on it.
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    "${VM_TARGET_SSH_OPTS[@]}" -o ConnectTimeout=15 -o ExitOnForwardFailure=yes \
    -N -L "127.0.0.1:$port:127.0.0.1:9000" "$(vm_target_dest "$t" "$ip")" </dev/null >/dev/null 2>&1 &
  export ICBFS_MINIO_FORWARD_PID=$!
  export ICBFS_MINIO_VM="$t"
  export ICBFS_MINIO_ENDPOINT="http://127.0.0.1:${port}"
  export ICBFS_MINIO_VM_ENDPOINT="http://${ip}:9000"
  export ICBFS_MINIO_BUCKET="icbfs-test-$$-$RANDOM"
  export ICBFS_MINIO_ACCESS_KEY ICBFS_MINIO_SECRET_KEY

  for i in $(seq 1 60); do
    curl -fsS -o /dev/null "$ICBFS_MINIO_ENDPOINT/minio/health/ready" 2>/dev/null && break
    kill -0 "$ICBFS_MINIO_FORWARD_PID" 2>/dev/null || break
    sleep 0.5
  done
  if ! curl -fsS -o /dev/null "$ICBFS_MINIO_ENDPOINT/minio/health/ready" 2>/dev/null; then
    echo "minio: MinIO on $t never answered through the forward on port $port" >&2
    minio_down
    return 1
  fi

  # icbfs requires a versioned bucket.
  local auth=(--aws-sigv4 "aws:amz:us-east-1:s3" -u "$ICBFS_MINIO_ACCESS_KEY:$ICBFS_MINIO_SECRET_KEY")
  curl -fsS "${auth[@]}" -X PUT "$ICBFS_MINIO_ENDPOINT/$ICBFS_MINIO_BUCKET" -o /dev/null || return 1
  curl -fsS "${auth[@]}" -X PUT "$ICBFS_MINIO_ENDPOINT/$ICBFS_MINIO_BUCKET?versioning" \
    -H 'Content-Type: application/xml' \
    --data '<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>' \
    -o /dev/null || return 1
  echo "minio: $t up — $ICBFS_MINIO_ENDPOINT (VMs: $ICBFS_MINIO_VM_ENDPOINT), bucket $ICBFS_MINIO_BUCKET" >&2
}

# minio_down deletes this run's bucket, objects and versions with it
# (MinIO's x-minio-force-delete), and stops the forward. The guest is
# left as it is.
minio_down() {
  [ -n "${ICBFS_MINIO_FORWARD_PID:-}" ] || return 0
  if [ -n "${ICBFS_MINIO_BUCKET:-}" ] && [ -n "${ICBFS_MINIO_ENDPOINT:-}" ]; then
    curl -fsS --aws-sigv4 "aws:amz:us-east-1:s3" -u "$ICBFS_MINIO_ACCESS_KEY:$ICBFS_MINIO_SECRET_KEY" \
      -X DELETE -H 'x-minio-force-delete: true' "$ICBFS_MINIO_ENDPOINT/$ICBFS_MINIO_BUCKET" -o /dev/null 2>/dev/null ||
      echo "minio: could not delete bucket $ICBFS_MINIO_BUCKET on ${ICBFS_MINIO_VM:-the MinIO guest}" >&2
  fi
  kill "$ICBFS_MINIO_FORWARD_PID" 2>/dev/null || true
  echo "minio: bucket ${ICBFS_MINIO_BUCKET:-} removed, forward stopped" >&2
  unset ICBFS_MINIO_FORWARD_PID
}
