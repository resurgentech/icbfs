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
# remote Windows guest is the key already in it (ICBFS_VM_SSH_KEY, default
# ~/.ssh/id_ed25519), through `vmtool tunnel` as ProxyCommand; so is a
# local guest's, as ubuntu. A remote Linux guest is reached as bot at
# <name>.<host>.vmtool through the block `vmtool ssh-config` prints,
# written once a run to a file and used with ssh -F and scp -F; it has no
# ICBFS_VM_SSH_KEY and no ubuntu. Never `vmtool ssh` or `vmtool exec`.
# Where the guest keeps its files is vm_target_home: /home/bot for a
# remote Linux guest, /home/ubuntu for a local one.
#
# vmtool reads config.yml from its working directory, so it is always run
# in $VMTOOL_DIR (the vmtool checkout).

# The machine running the test, as the lab's inventory names it: its own
# guests are local virsh. ICBFS_VM_LOCAL_HOST, else the short host name.
VM_LOCAL_HOST="${ICBFS_VM_LOCAL_HOST:-$(hostname -s)}"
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
    if [ "$code" = not_found ]; then
      # Status 3: the VM is not there. VMTOOL_QUIET_NOT_FOUND keeps it quiet.
      [ -n "${VMTOOL_QUIET_NOT_FOUND:-}" ] || echo "vmtool $*: $msg" >&2
      return 3
    fi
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

# vm_target_is_windows <target>: the guest is a Windows one, by its name.
vm_target_is_windows() { case "$(vm_target_name "$1")" in icbfs-win*) return 0 ;; esac; return 1; }

# vm_target_is_bot <target>: a remote Linux guest, which is reached as bot
# at <name>.<host>.vmtool through the ssh config.
vm_target_is_bot() { vm_target_is_remote "$1" && ! vm_target_is_windows "$1"; }

# vm_target_home <target>: the guest's home, where its files are.
vm_target_home() {
  if vm_target_is_bot "$1"; then echo /home/bot; else echo /home/ubuntu; fi
}

# vm_target_dest <target> <ip>: the user@host the ssh and scp of a Linux
# guest name: bot@<name>.<host>.vmtool for a remote one (the address is
# not used), else ubuntu@<ip>. An empty target is a local guest.
vm_target_dest() {
  if [ -n "$1" ] && vm_target_is_bot "$1"; then
    echo "bot@$(vm_target_name "$1").$(vm_target_host "$1").vmtool"
  else
    echo "ubuntu@$2"
  fi
}

# vm_ssh_config: sets VM_SSH_CONFIG to the file holding the block `vmtool
# ssh-config` prints, writing it once a run (the variable is exported, so
# the scripts a run starts use the same file). It is under
# $ICBFS_TEST_HOME/test/vm/work. The block has no login in it: its key is
# the one in each VM's folder in the vmtool checkout.
vm_ssh_config() {
  if [ -n "${VM_SSH_CONFIG:-}" ] && [ -s "$VM_SSH_CONFIG" ]; then return 0; fi
  local dir out tmp
  # shellcheck disable=SC1091
  source "$(dirname "${BASH_SOURCE[0]}")/../home.sh"
  dir="$ICBFS_TEST_HOME/test/vm/work"
  mkdir -p "$dir" || return 1
  out="$(vmtool_json "" ssh-config)" || return 1
  tmp="$dir/ssh-config.$$"
  jq -r '.config // empty' <<<"$out" >"$tmp"
  if [ ! -s "$tmp" ]; then
    rm -f "$tmp"
    echo "vmtool ssh-config printed no block" >&2
    return 1
  fi
  mv -f "$tmp" "$dir/ssh-config"
  VM_SSH_CONFIG="$dir/ssh-config"
  export VM_SSH_CONFIG
}

# vm_target_ssh_opts <target>: sets VM_TARGET_SSH_OPTS to the ssh and scp
# options a remote target needs (none for a local one): -F the ssh config
# for a remote Linux guest, the key and a tunnel for a remote Windows one.
vm_target_ssh_opts() {
  VM_TARGET_SSH_OPTS=()
  vm_target_is_remote "$1" || return 0
  if vm_target_is_bot "$1"; then
    vm_ssh_config || return 1
    # shellcheck disable=SC2034 # read by the lib that called this
    VM_TARGET_SSH_OPTS=(-F "$VM_SSH_CONFIG")
    return 0
  fi
  local bin
  bin="$(vmtool_bin)" || return 1
  # shellcheck disable=SC2034 # read by the lib that called this
  VM_TARGET_SSH_OPTS=(-i "$VM_SSH_KEY" -o IdentitiesOnly=yes -o BatchMode=yes
    -o "ProxyCommand=env -C $(printf '%q' "$VMTOOL_DIR") $(printf '%q' "$bin") tunnel $1")
}

# --- start, stop, screenshot, create and delete ---
#
# A remote guest is started with vmtool start and stopped with vmtool
# stop; a local one with virsh. A Windows guest ignores ACPI while
# auto-logon holds its console (test/windows/README.md), so its lib passes
# vm_target_stop a command that shuts it down from inside; nothing here
# powers a guest off. icbfs-win11-entra is never created, cloned or
# deleted here, only started and stopped like any other guest.

# vm_image_for <name>: "<store image> <memory GiB> <vcpus> <disk GiB or -> [firmware]" for
# a guest a remote run may create, or failure for any other name. Windows
# stays BIOS (those disks were installed that way); the Linux images are
# the -v2 templates of the store (test/images), which take what their base
# boots with, vmtool's default unless ICBFS_VM_LINUX_FIRMWARE names another.
# The disk field is a root size in GiB for vmtool create's --disk-size, or "-"
# for none (the template's own size). It sits before firmware, which is often
# empty, because read -r splits on whitespace and a blank field in the middle
# would shift the rest; "-" keeps every field present. The MinIO guests
# (icbfs-minio, icbfs-minio-*, so a per-run icbfs-minio-multi-<hex> too) get
# 160; the fuse guests 80, with 6 GiB, room for a MinIO of their own
# (ICBFS_MINIO_VM=self, test/minio/lib.sh); the others are created at their
# template's size.
vm_image_for() {
  local fw="${ICBFS_VM_LINUX_FIRMWARE:-}"
  case "$1" in
  icbfs-fuse-test | icbfs-fuse-test-*) echo "icbfs-fuse-v3 6 2 80 $fw" ;;
  icbfs-multi-*) echo "icbfs-multi-v2 1 1 - $fw" ;;
  icbfs-minio | icbfs-minio-*) echo "icbfs-minio-v2 2 1 160 $fw" ;;
  icbfs-win11-test | icbfs-win11-test-*) echo "icbfs-win11-v2 8 4 - bios" ;;
  icbfs-winfsp-test | icbfs-winfsp-test-*) echo "icbfs-winfsp-v2 8 4 - bios" ;;
  *) return 1 ;;
  esac
}

# vm_target_state <target>: prints running, "shut off" or missing (or
# another state as the hypervisor names it). A host vmtool cannot reach
# is a non-zero status and the line that says so.
vm_target_state() {
  local t="$1" info rc s
  if vm_target_is_remote "$t"; then
    info="$(VMTOOL_QUIET_NOT_FOUND=1 vmtool_json "$(vm_target_host "$t")" info "$t")"
    rc=$?
    if [ $rc = 3 ]; then echo missing; return 0; fi
    [ $rc = 0 ] || return 1
    s="$(jq -r '.state // empty' <<<"$info")"
  else
    virsh dominfo "$t" >/dev/null 2>&1 || { echo missing; return 0; }
    s="$(virsh domstate "$t" 2>/dev/null)"
  fi
  case "$s" in
  shutoff | "shut off") echo "shut off" ;;
  *) echo "$s" ;;
  esac
}

vm_target_start() {
  if vm_target_is_remote "$1"; then
    vmtool_json "$(vm_target_host "$1")" start "$1" >/dev/null
  else
    virsh start "$1" >/dev/null
  fi
}

# vm_target_stop <target> [seconds] [command...]: asks the guest to shut
# down and waits up to seconds (default 120) for it to be shut off. If it
# is still running and a command is given, runs it (an in-guest shutdown)
# and waits as long again.
vm_target_stop() {
  local t="$1" secs="${2:-120}" i state _try
  shift 2 2>/dev/null || shift $#
  if vm_target_is_remote "$t"; then
    vmtool_json "$(vm_target_host "$t")" stop "$t" >/dev/null || return 1
  else
    virsh shutdown "$t" >/dev/null 2>&1
  fi
  for _try in first fallback; do
    if [ "$_try" = fallback ]; then
      [ $# -gt 0 ] || break
      echo "$t is still running after an ACPI shutdown; shutting it down from inside" >&2
      "$@" || true
    fi
    for ((i = 0; i < secs; i += 2)); do
      state="$(vm_target_state "$t")" || return 1
      [ "$state" = "shut off" ] && return 0
      sleep 2
    done
  done
  echo "$t did not shut off (it is ${state:-unknown})" >&2
  return 1
}

# vm_target_screenshot <target> <file>: the guest's display into file on
# this machine: vmtool screenshot for a remote guest, virsh for a local one.
vm_target_screenshot() {
  local t="$1" file="$2" bin
  case "$file" in /*) ;; *) file="$PWD/$file" ;; esac
  if vm_target_is_remote "$t"; then
    bin="$(vmtool_bin)" || return 1
    env -C "$VMTOOL_DIR" "$bin" screenshot "$t" "$file" >/dev/null
  else
    virsh screenshot "$t" "$file" >/dev/null
  fi
}

# vm_ensure_target <target>: succeeds when the guest exists. A missing
# remote Linux guest is created from its store image (vm_image_for) with
# --playbook rotate_bot.yml, which waits for it and gives it its own bot
# key (vmtool refuses --no-wait with a playbook); a Windows one with
# --no-wait, which leaves it starting. ICBFS_VM_COMMENT, when set, is the
# new guest's --comment. A missing local one, and a missing
# icbfs-win11-entra anywhere, is an error: the run path creates neither.
vm_ensure_target() {
  local t="$1" name state spec image mem cpus disk fw
  name="$(vm_target_name "$t")"
  state="$(vm_target_state "$t")" || return 1
  [ "$state" != missing ] && return 0
  if [ "$name" = "$VM_ENTRA" ]; then
    echo "$t does not exist; $VM_ENTRA is never created by a script (windows/docs/joined-machine.md)" >&2
    return 1
  fi
  if ! vm_target_is_remote "$t"; then
    echo "$t is not defined in this machine's libvirt, and the run path does not create local guests (set ICBFS_VM_HOST, or name <host>/$name)" >&2
    return 1
  fi
  spec="$(vm_image_for "$name")" || { echo "$t does not exist, and no store image is known for $name" >&2; return 1; }
  read -r image mem cpus disk fw <<<"$spec"
  [ "$disk" = - ] && disk=
  echo "creating $t from $image" >&2
  local pre=() post=(--playbook rotate_bot.yml)
  if vm_target_is_windows "$t"; then pre=(--no-wait); post=(); fi
  vmtool_json "$(vm_target_host "$t")" create "$t" "$image" "${pre[@]}" --pool "${ICBFS_VM_POOL:-nvme-thin}" \
    --memory "$mem" --vcpus "$cpus" ${disk:+--disk-size "$disk"} ${fw:+--firmware "$fw"} "${post[@]}" ${ICBFS_VM_COMMENT:+--comment "$ICBFS_VM_COMMENT"} >/dev/null
}

# vm_target_delete <target>: a remote guest is vmtool delete; a local one
# is virsh destroy and undefine (its disk is the caller's). Refuses
# icbfs-win11-entra, local or remote, before doing anything.
vm_target_delete() {
  local t="$1"
  if [ "$(vm_target_name "$t")" = "$VM_ENTRA" ]; then
    echo "refusing to delete $VM_ENTRA: it is never deleted by a script (windows/docs/joined-machine.md)" >&2
    return 1
  fi
  if vm_target_is_remote "$t"; then
    vmtool_json "$(vm_target_host "$t")" delete "$t" >/dev/null
  else
    virsh destroy "$t" >/dev/null 2>&1 || true
    virsh undefine "$t" --snapshots-metadata >/dev/null 2>&1 || true
  fi
}

# vm_target_list <host> <prefix> [all]: names starting with prefix on that
# host (empty, or jetfire: local virsh), running ones unless "all".
vm_target_list() {
  local host="$1" prefix="$2" which="${3:-running}" out
  if [ -n "$host" ] && [ "$host" != "$VM_LOCAL_HOST" ]; then
    out="$(vmtool_json "$host" list "$host")" || return 1
    jq -r --arg p "$prefix" --arg w "$which" \
      '.vms[]? | select(.name | startswith($p)) | select($w == "all" or .state == "running") | .name' <<<"$out"
  elif [ "$which" = all ]; then
    virsh list --all --name | grep "^$prefix" || true
  else
    virsh list --name | grep "^$prefix" || true
  fi
}
