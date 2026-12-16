#!/bin/bash
# The MinIO for one test run. Sourced, not run directly — use
# with-minio.sh (or up.sh/down.sh by hand). The harness is minio_test.sh.
#
# MinIO runs on a VM, ICBFS_MINIO_VM (default $ICBFS_VM_HOST/icbfs-minio,
# a target as test/vm/target.sh reads it), cloned from the store image
# icbfs-minio-v2 when it is missing and started when it is shut off.
# ICBFS_MINIO_VM=self puts it on the test guest itself (ICBFS_TEST_VM, else
# icbfs-fuse-test): one guest a run, no second VM. minio_up starts
# minio.service either way; icbfs-fuse-v4 holds it stopped.
# The guest outlives the run; each run gets its own bucket on it, and
# minio_down deletes that bucket, never the guest, with one exception:
# multi-test's own guest (minio_multi_guest: icbfs-minio-multi-<8 hex> on
# a remote run), which minio_down deletes when ICBFS_MINIO_DELETE_GUEST=1
# and this run's minio_up created it (ICBFS_MINIO_CREATED=1, set by
# minio_up from whether the guest was missing before it ensured it, and
# printed by up.sh for down.sh). A guest that existed is never deleted,
# nor is icbfs-minio. A run killed with SIGKILL leaves its guest; its
# --comment says so (docs/testing.md, "Several machines", says how to
# find and remove one). Nothing here claims
# the lab host: the agent claims it and waits until it is usable first.
# The Go unit tests don't use this: they use the run's own server from
# test/minio/gotest.sh, through internal/testutil/miniotest.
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

# MinIO's data folder on the guest (test/images/minio.sh).
ICBFS_MINIO_DATA="${ICBFS_MINIO_DATA:-/var/lib/minio}"

# minio_multi_guest: for a remote multi-test run that names no MinIO
# (no ICBFS_MINIO_VM, no ICBFS_MINIO_VM_ENDPOINT), points ICBFS_MINIO_VM at
# a guest of its own, <host>/icbfs-minio-multi-<8 hex> (vm_image_for gives
# it the icbfs-minio-* 160 GiB root), asks minio_down to delete it, and
# sets the guest's --comment unless ICBFS_VM_COMMENT is set. Otherwise
# changes nothing.
minio_multi_guest() {
  [ -n "${ICBFS_VM_HOST:-}" ] && [ -z "${ICBFS_MINIO_VM:-}" ] && [ -z "${ICBFS_MINIO_VM_ENDPOINT:-}" ] || return 0
  export ICBFS_MINIO_VM="$ICBFS_VM_HOST/icbfs-minio-multi-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
  export ICBFS_MINIO_DELETE_GUEST=1
  export ICBFS_VM_COMMENT="${ICBFS_VM_COMMENT:-icbfs multi-test run started $(date +%Y%m%d%H%M%S): its own MinIO guest, deleted when the run ends; if the run is gone (killed), this guest may be deleted}"
}

# minio_space: prints "<free GiB> <used GiB>" of the data folder on the
# guest in ICBFS_MINIO_VM (df -BG, whole GiB), from the guest's address in
# ICBFS_MINIO_VM_ENDPOINT. Fails, saying so, when it cannot read them.
minio_space() {
  local ip out avail used
  ip="${ICBFS_MINIO_VM_ENDPOINT#http://}"; ip="${ip%%:*}"
  MINIO_TARGET="$(vm_target_resolve "$ICBFS_MINIO_VM")" && vm_target_ssh_opts "$MINIO_TARGET" || return 1
  out="$(minio_ssh "$ip" "df -BG --output=avail,used $ICBFS_MINIO_DATA | tail -n 1" 2>/dev/null | tail -n 1)" || out=""
  read -r avail used <<<"$out"
  avail="${avail%G}" used="${used%G}"
  case "$avail$used" in '' | *[!0-9]*) echo "minio: could not read the free space of $ICBFS_MINIO_DATA on ${ICBFS_MINIO_VM}" >&2; return 1 ;; esac
  echo "$avail $used"
}

# minio_require_space <need GiB>: fails with one line when the MinIO guest's
# data folder has less free than that. With no guest named (only an
# endpoint) there is nothing to read; it says so and succeeds.
minio_require_space() {
  local need="$1" sp free
  if [ -z "${ICBFS_MINIO_VM:-}" ] || [ -z "${ICBFS_MINIO_VM_ENDPOINT:-}" ]; then
    echo "minio: no MinIO guest named, free space not checked" >&2
    return 0
  fi
  sp="$(minio_space)" || return 1
  free="${sp% *}"
  if [ "$free" -lt "$need" ]; then
    echo "minio: $ICBFS_MINIO_VM has $free GiB free in $ICBFS_MINIO_DATA, the run needs $need GiB" >&2
    return 1
  fi
}

# minio_up readies the MinIO guest, sets its clock, forwards a local port
# to it, and makes this run's empty, versioned bucket. It exports
# ICBFS_MINIO_VM (the target), ICBFS_MINIO_FORWARD_PID, ICBFS_MINIO_ENDPOINT
# (from this machine), ICBFS_MINIO_VM_ENDPOINT (from the test guests),
# ICBFS_MINIO_BUCKET, ICBFS_MINIO_CREATED (1 when this run created the
# guest) and the access/secret keys.
minio_up() {
  local t ip port i want
  want="${ICBFS_MINIO_VM:-${ICBFS_VM_HOST:+$ICBFS_VM_HOST/}icbfs-minio}"
  # self: MinIO on the test guest itself (ICBFS_TEST_VM, else icbfs-fuse-test),
  # whose template (icbfs-fuse-v4) holds it stopped.
  [ "$want" = self ] && want="${ICBFS_TEST_VM:-icbfs-fuse-test}"
  t="$(vm_target_resolve "$want")" || return 1
  vm_target_ssh_opts "$t" || return 1
  MINIO_TARGET="$t"
  # Whether this run creates the guest, for minio_down (exported, so
  # down.sh's separate process sees it).
  export ICBFS_MINIO_VM="$t"
  if [ "$(vm_target_state "$t")" = missing ]; then export ICBFS_MINIO_CREATED=1; else export ICBFS_MINIO_CREATED=0; fi
  ip="$(minio_guest_up "$t")" || return 1
  # Started on every run: a no-op where it runs at boot (icbfs-minio-v2).
  minio_ssh "$ip" "sudo systemctl start minio" || {
    echo "minio: could not start minio.service on $t (icbfs-minio-v2 and icbfs-fuse-v4 hold it)" >&2
    return 1
  }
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
# left as it is, unless ICBFS_MINIO_DELETE_GUEST=1 and this run's minio_up
# created it (ICBFS_MINIO_CREATED=1): then it is deleted too
# (vm_target_delete; vmtool delete takes a running guest). Safe to call
# when minio_up failed part way.
minio_down() {
  local guest=""
  [ "${ICBFS_MINIO_DELETE_GUEST:-}" = 1 ] && [ "${ICBFS_MINIO_CREATED:-}" = 1 ] && [ -n "${ICBFS_MINIO_VM:-}" ] && guest="$ICBFS_MINIO_VM"
  [ -n "${ICBFS_MINIO_FORWARD_PID:-}" ] || [ -n "$guest" ] || return 0
  if [ -n "${ICBFS_MINIO_FORWARD_PID:-}" ]; then
    if [ -n "${ICBFS_MINIO_BUCKET:-}" ] && [ -n "${ICBFS_MINIO_ENDPOINT:-}" ]; then
      curl -fsS --aws-sigv4 "aws:amz:us-east-1:s3" -u "$ICBFS_MINIO_ACCESS_KEY:$ICBFS_MINIO_SECRET_KEY" \
        -X DELETE -H 'x-minio-force-delete: true' "$ICBFS_MINIO_ENDPOINT/$ICBFS_MINIO_BUCKET" -o /dev/null 2>/dev/null ||
        echo "minio: could not delete bucket $ICBFS_MINIO_BUCKET on ${ICBFS_MINIO_VM:-the MinIO guest}" >&2
    fi
    kill "$ICBFS_MINIO_FORWARD_PID" 2>/dev/null || true
    echo "minio: bucket ${ICBFS_MINIO_BUCKET:-} removed, forward stopped" >&2
    unset ICBFS_MINIO_FORWARD_PID
  fi
  if [ -n "$guest" ]; then
    if vm_target_delete "$guest"; then echo "minio: guest $guest deleted" >&2
    else echo "minio: could not delete guest $guest; delete it by hand (docs/testing.md)" >&2; fi
    unset ICBFS_MINIO_CREATED ICBFS_MINIO_DELETE_GUEST
  fi
}
