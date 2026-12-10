#!/bin/bash
# Where a test VM is and how to reach it, for test/{windows,linux,multi}/lib.sh
# to source. Not run directly. The harness is target_test.sh.
#
# A target is one of:
#
#   <name>            a guest in this machine's libvirt (virsh), or, when
#                     ICBFS_VM_HOST is set, $ICBFS_VM_HOST/<name>
#   jetfire/<name>    the same as a bare name on jetfire: local virsh
#   <host>/<name>     a guest on a lab host, through $VMTOOL_DIR/vmtool
#
# icbfs-win11-entra is the exception: a bare icbfs-win11-entra is looked
# up in the store's inventory (vmtool inventory --json), never taken from
# ICBFS_VM_HOST. One row on a host other than jetfire is that host; more
# than one is refused, naming them; none is local virsh if jetfire still
# defines it, else an error naming windows/docs/joined-machine.md. An
# explicit <host>/icbfs-win11-entra is used as given.
#
# Nothing here claims a lab host or waits for one: the agent running the
# test claims the veritech and waits until it is usable first. A host
# vmtool cannot reach ends the script with a line that says so. SSH to a
# remote guest is the key already in it (ICBFS_VM_SSH_KEY, default
# ~/.ssh/id_ed25519), through `vmtool tunnel` as ProxyCommand; never
# `vmtool ssh` or `vmtool exec`, which log in as the image's packer user.
#
# vmtool reads config.yml from its working directory, so it is always run
# in $VMTOOL_DIR (the vmtool checkout).

VM_LOCAL_HOST=jetfire
VM_ENTRA=icbfs-win11-entra
# The key the guests let in. ICBFS_VM_SSH_KEY once named the public half
# (test/windows/build-answer-iso.sh), so a trailing .pub is dropped.
VM_SSH_KEY="${ICBFS_VM_SSH_KEY:-$HOME/.ssh/id_ed25519}"
VM_SSH_KEY="${VM_SSH_KEY%.pub}"

# vmtool_bin prints the vmtool to run, or fails saying VMTOOL_DIR is unset.
vmtool_bin() {
  if [ -z "${VMTOOL_DIR:-}" ] || [ ! -x "$VMTOOL_DIR/vmtool" ]; then
    echo "VMTOOL_DIR must name the vmtool checkout (with config.yml and ./vmtool); it is '${VMTOOL_DIR:-}'" >&2
    return 1
  fi
  echo "$VMTOOL_DIR/vmtool"
}

# vmtool_json <host> <args...> runs vmtool --json <args> in $VMTOOL_DIR
# and prints its stdout. On failure it prints the error; a host its
# daemon did not answer for gets the line that says to claim it.
vmtool_json() {
  local host="$1" bin errf out rc code msg
  shift
  bin="$(vmtool_bin)" || return 1
  errf="$(mktemp)"
  out="$(env -C "$VMTOOL_DIR" "$bin" --json "$@" 2>"$errf")"
  rc=$?
  if [ $rc != 0 ]; then
    code="$(jq -r '.error.code // empty' <"$errf" 2>/dev/null | head -1)"
    msg="$(jq -r '.error.message // empty' <"$errf" 2>/dev/null | head -1)"
    [ -n "$msg" ] || msg="$(tail -1 "$errf")"
    rm -f "$errf"
    vm_say_unreachable "$host" "$code" || echo "vmtool $*: ${msg:-exit $rc}" >&2
    return 1
  fi
  rm -f "$errf"
  printf '%s\n' "$out"
}

# vm_say_unreachable <host> <code>: for a host the daemon did not answer
# for, say what to do and succeed; otherwise fail and say nothing.
vm_say_unreachable() {
  case "$2" in
  host_unreachable | host_timeout)
    echo "vmtool cannot reach $1: claim $1 (lab_claim) and wait until it is usable (lab_wait), then run this again" >&2
    return 0 ;;
  esac
  return 1
}

# vm_target_resolve <target>: prints the target to use, a bare name for
# local virsh or <host>/<name> for vmtool, by the rules above.
vm_target_resolve() {
  local t="$1"
  case "$t" in
  "") echo "no VM named" >&2; return 1 ;;
  */*)
    if [ "${t%%/*}" = "$VM_LOCAL_HOST" ]; then echo "${t#*/}"; else echo "$t"; fi
    return 0 ;;
  esac
  if [ "$t" = "$VM_ENTRA" ]; then
    vm_entra_resolve
    return
  fi
  if [ -n "${ICBFS_VM_HOST:-}" ]; then
    vm_target_resolve "$ICBFS_VM_HOST/$t"
    return
  fi
  echo "$t"
}

# vm_entra_resolve: where icbfs-win11-entra is, from the inventory.
vm_entra_resolve() {
  local inv hosts n
  inv="$(vmtool_json store inventory)" || {
    echo "cannot read the store's inventory to find $VM_ENTRA" >&2
    return 1
  }
  hosts="$(jq -r --arg n "$VM_ENTRA" --arg j "$VM_LOCAL_HOST" \
    '.vms[]? | select(.name == $n and .host != $j) | .host' <<<"$inv" | sort -u)"
  n="$(grep -c . <<<"$hosts" || true)"
  if [ "$n" -gt 1 ]; then
    echo "$VM_ENTRA is in the inventory on more than one host: $(tr '\n' ' ' <<<"$hosts")- there must be exactly one; refusing" >&2
    return 1
  fi
  if [ "$n" = 1 ]; then
    echo "$hosts/$VM_ENTRA"
    return 0
  fi
  if virsh dominfo "$VM_ENTRA" >/dev/null 2>&1; then
    echo "$VM_ENTRA"
    return 0
  fi
  echo "$VM_ENTRA is on no lab host in the inventory and not defined here; see windows/docs/joined-machine.md" >&2
  return 1
}

vm_target_is_remote() { case "$1" in */*) return 0 ;; esac; return 1; }
vm_target_host() { vm_target_is_remote "$1" && echo "${1%%/*}"; }
vm_target_name() { echo "${1#*/}"; }

# vm_target_ip <target>: the guest's address (empty when it has none
# yet). Local: virsh domifaddr. Remote: the ip of vmtool info; a failure
# (an unreachable host, say) is a non-zero status.
vm_target_ip() {
  local t="$1" info
  if vm_target_is_remote "$t"; then
    info="$(vmtool_json "$(vm_target_host "$t")" info "$t")" || return 1
    jq -r '.ip // empty' <<<"$info"
  else
    virsh domifaddr "$t" 2>/dev/null | awk '/ipv4/{print $4}' | cut -d/ -f1
  fi
}

# vm_target_ssh_opts <target>: sets VM_TARGET_SSH_OPTS to the ssh and scp
# options a remote target needs (none for a local one).
vm_target_ssh_opts() {
  VM_TARGET_SSH_OPTS=()
  vm_target_is_remote "$1" || return 0
  local bin
  bin="$(vmtool_bin)" || return 1
  # shellcheck disable=SC2034 # read by the lib that called this
  VM_TARGET_SSH_OPTS=(-i "$VM_SSH_KEY" -o IdentitiesOnly=yes -o BatchMode=yes
    -o "ProxyCommand=env -C $(printf '%q' "$VMTOOL_DIR") $(printf '%q' "$bin") tunnel $1")
}
