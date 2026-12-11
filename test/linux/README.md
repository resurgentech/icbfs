# Linux test VM

A disposable KVM/libvirt VM (`icbfs-fuse-test`) for the test suites that
need a real FUSE mount and root. Each run deploys the working tree to the
VM, builds it there, and uses a bucket of its own on the MinIO guest
(`test/minio/with-minio.sh`), deleted when the run ends. See
[docs/testing.md](../../docs/testing.md) for what each suite covers, and
for the latest results.

## Where the VM is

The VM is a guest on a lab host (a veritech), reached through vmtool.
`ICBFS_TEST_VM` (default `icbfs-fuse-test`; `icbfs-fuse-test-2` for a
second run at once) names it as a target (`test/vm/target.sh`):
`<host>/<name>` is that guest on that lab host, through
`$VMTOOL_DIR/vmtool` (`VMTOOL_DIR` names the vmtool checkout); a bare
name is `$ICBFS_VM_HOST/<name>` when `ICBFS_VM_HOST` is set, otherwise a
guest in this machine's own libvirt (`virsh`); `jetfire/<name>` is the
same as a bare name on jetfire.

**Claim the host first.** The scripts never claim a lab host or wait for
one. Whoever runs them (a person with `pwrwrdn`, an agent with the
labtwo tools) claims the veritech and waits until it is usable; a host
vmtool cannot reach ends the script with a line that says so. Release
the claim afterwards: a host with no claim powers down.

**A missing guest is a thin clone of a store image.** On a lab host,
`wait-for-ssh.sh` (run it before the runners, which only look up the
address), `test/multi/create-vms.sh` and `test/minio` create a missing
guest and start a shut-off one:

| guest | store image | memory GiB | vCPUs |
|---|---|---|---|
| `icbfs-fuse-test`, `icbfs-fuse-test-*` | `icbfs-fuse-test.qcow2` | 4 | 2 |
| `icbfs-multi-*` (test/multi) | `icbfs-multi.qcow2` | 1 | 1 |
| `icbfs-minio` (test/minio) | `icbfs-minio.qcow2` | 2 | 1 |

with `vmtool create <host>/<name> <image> --no-wait --pool
${ICBFS_VM_POOL:-nvme-thin} --memory <m> --vcpus <n>`. No `--disk-size`,
so create does not log in to grow the disk; no `--firmware`, so the
images boot under vmtool's default (EFI; `ICBFS_VM_LINUX_FIRMWARE` names
another). `ICBFS_VM_POOL` defaults to `nvme-thin`. The images are Ubuntu
26.04 with a `ubuntu` user holding the key, passwordless `sudo`, and
cloud-init's packages. A run never creates a guest in this machine's
libvirt.

The fuse image carries xfstests and cthon04 already built, at the
revisions `run-xfstests.sh` (`XFSTESTS_REV`) and `run-cthon.sh`
(`CTHON_REV`) pin. When a pin moves, the image is rebuilt and pushed
again; until then the first xfstests or Connectathon run on a clone
rebuilds at the new revision there. The multi-machine workloads copy
fsstress and cthon04 from this VM, and print SKIP for either on a VM
where it has not been built.

**SSH** is the key already in the guest, as `ubuntu`:
`~/.ssh/id_ed25519`, or the private key `ICBFS_VM_SSH_KEY` names (a
trailing `.pub` is dropped), through `vmtool tunnel <host>/<name>` as
the ProxyCommand. Not `vmtool ssh` or `vmtool exec`: those log in as the
image's packer user, which the scripts never use.

**A screenshot** of a lab guest is `vmtool screenshot <host>/<name>
<file>`.

**The way back** for a lab guest is to delete it (`destroy-vm.sh`, or
`vmtool delete`) and let the next run create it again from the store
image.

## Building the VM in your own libvirt

This is how the original guest was made. A run does not provision a VM
this way.

Requirements: libvirt and `virt-install`, and an SSH key at
`~/.ssh/id_ed25519.pub`.

```
./create-vm.sh         # downloads the cloud image once; unattended install via cloud-init
./wait-for-ssh.sh      # prints the VM's IP once SSH is up
./destroy-vm.sh        # removes the VM, keeping the downloaded image
```

- `create-vm.sh` stages the Ubuntu 24.04 cloud image into
  `/var/lib/libvirt/images`, because qemu can't read from `$HOME`. It
  writes the SSH key into a generated copy of `cloud-init.yaml`.

## On either

- Log in as `ubuntu`, with key auth and passwordless `sudo`.
- `work/` (gitignored) holds downloads and each run's logs.
- Every run first sets the VM's clock to the host's and lets timesyncd
  make its first correction (`sync_vm_clock` in `lib.sh`). A freshly
  booted VM can run a second or more behind until that correction,
  which otherwise lands mid-run and puts a status change before a
  creation the store timed.

## Runs

```
./run-pjdfstest.sh <ip>          # pjdfstest against a fresh mount, as root (~7 min)
./run-xfstests.sh <ip> [args]    # xfstests, -g quick by default (most of a day)
./run-cthon.sh <ip>              # Connectathon: basic, general, special and lock tests
./run-mount-helper-test.sh <ip>  # mount -t fuse.icbfs through the helper
./run-largefile-test.sh <ip>     # 6 GiB file; opt-in (~10 min, ~20 GB of traffic)
../metadata/run-linux.sh <ip>    # metadata copies (see test/metadata)
```

`ICBFS_TEST_STORE=s3` or `azure` runs pjdfstest or Connectathon on the
real bucket or container instead of MinIO (`test/store.sh`).

**pjdfstest** builds pjdfstest on the VM, mounts a fresh filesystem under
`/mnt` with `-allow-other`, and runs the whole suite with `prove -r`.
`pjdfstest-check.sh` then judges the log:

- assertions listed, with reasons, in `pjdfstest-known.txt` are accepted;
- anything else fails the run: an unlisted failure, a test file that
  crashed, or a run that didn't finish;
- listed assertions that have started passing are reported, so the list
  doesn't go stale.

Re-check a saved log with `./pjdfstest-check.sh work/<log>`.


**The large-file test** is not part of the regular runs. Run it after
changing the content write path (flush, multipart uploads, truncate, the
max file size). On an 8 GiB-limit filesystem it checks:

- a 6 GiB file reads back intact;
- a one-byte edit in the middle leaves every other byte alone;
- growing the file past 8 GiB fails with `EFBIG`.

It needs about 13 GB free on the VM.

## Notes

- The mount must be under a path every test uid can traverse.
  `/home/ubuntu` is `0750`, so pjdfstest mounts under `/mnt`.
- The mount also needs `-allow-other`. Without it, FUSE refuses every uid
  but the mounting one, whatever the modes say.
- For a guest in your own libvirt, a `clean-base` snapshot (`virsh
  snapshot-create-as icbfs-fuse-test clean-base`) taken right after
  cloud-init finishes is a quick way back to a fresh VM. After a revert,
  pjdfstest is rebuilt on the next run. A vmtool clone on a lab host has
  no snapshot; its way back is delete and create again.
