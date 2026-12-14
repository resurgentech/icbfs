# Windows test VMs

Disposable KVM/libvirt VMs for the suites that need a real WinFsp mount:

- `icbfs-winfsp-test`: Windows Server 2025 evaluation, with no desktop
  (Server Core), the default.
- `icbfs-win11-test`: Windows 11 Enterprise LTSC 2024 evaluation, with a
  desktop and Explorer, for anything with a window. Every script here
  takes it with `ICBFS_WIN_VM=icbfs-win11-test`.

Each run copies the working tree to `C:\icbfs-test` on the VM, builds it
there with the VM's own Go, and uses a bucket of its own on the MinIO
guest (`test/minio/with-minio.sh`), deleted when the run ends. See
[docs/testing.md](../../docs/testing.md) for what each suite covers, and
for the latest results.

## Where the VMs are

The VMs are guests on a lab host, reached through vmtool.
`ICBFS_WIN_VM` names one as a target (`test/vm/target.sh`):

- `<host>/<name>`, such as `<host>/icbfs-win11-test`: that guest on
  that lab host, through `$VMTOOL_DIR/vmtool` (`VMTOOL_DIR` names the
  vmtool checkout, which holds its `config.yml`).
- A bare name: `$ICBFS_VM_HOST/<name>` when `ICBFS_VM_HOST` is set;
  otherwise a guest in this machine's own libvirt (`virsh`).
  `<local host>/<name>`, for the machine `VM_LOCAL_HOST` in
  `test/vm/target.sh` names, is the same as a bare name on that machine.
- `icbfs-win11-entra` (the Entra-joined machine of a repo built on
  icbfs) is the
  exception: a bare `icbfs-win11-entra` is found from the store's
  inventory (`vmtool inventory --json`), never from `ICBFS_VM_HOST`.

**Claim the host first.** The scripts never claim a lab host or wait for
one. Whoever runs them (a person with `pwrwrdn`, an agent with the
lab's tools) claims the lab host and waits until it is usable; a host
vmtool cannot reach ends the script with a line that says so. Release
the claim afterwards: a host with no claim powers down.

**A missing guest is a thin clone of a store image.** The first script
that needs a guest the lab host does not have (`wait-for-ssh.sh`, which
the runners call) creates it with `vmtool create <host>/<name> <image>
--no-wait --pool ${ICBFS_VM_POOL:-nvme-thin} --memory 8 --vcpus 4
--firmware bios`. There is no `--disk-size`, so create does not log in to
grow the disk. `ICBFS_VM_POOL` defaults to `nvme-thin`.

| guest | store image |
|---|---|
| `icbfs-winfsp-test`, `icbfs-winfsp-test-*` | `icbfs-winfsp-v2` (template) |
| `icbfs-win11-test`, `icbfs-win11-test-*` | `icbfs-win11-v2` (template) |

`icbfs-winfsp-v2` is a vmtool template, built from the old
`icbfs-winfsp-test.qcow2` on a claimed lab host:

1. `vmtool create <host>/icbfs-winfsp-build icbfs-winfsp-test.qcow2
   --no-wait --pool nvme-thin --memory 8 --vcpus 4 --firmware bios
   --comment ...`
2. `test/windows/wait-for-ssh.sh`, then `test/windows/setup-vm.sh`, both with
   `ICBFS_WIN_VM=<host>/icbfs-winfsp-build`. `setup-vm.ps1` installs WinFsp
   with the F.Developer feature and checks that memfs runs.
3. The setup downloads are removed from `C:\Windows\Temp` (winfsp-tests
   stays), then `Stop-Computer -Force` over SSH.
4. Once the VM is shut off: `vmtool templates save
   <host>/icbfs-winfsp-build icbfs-winfsp-v2`, then `vmtool templates export
   <host>/icbfs-winfsp-v2 --push`. The build VM is deleted.

It is not sysprepped, as the old image was not. The old
`icbfs-winfsp-test.qcow2` stays in the store as the way back until
`icbfs-winfsp-v2` has passed the VM smoke and one ordinary Windows chain;
a later step, on the maintainers' word, removes it.

`icbfs-win11-v2` is built the same way as `icbfs-winfsp-v2`, with
`icbfs-win11-build` from `icbfs-win11-test.qcow2` (and
`ICBFS_WIN_VM=<host>/icbfs-win11-build` for the scripts). Administrator's
auto-logon is left as the image has it. The old `icbfs-win11-test.qcow2`
stays in the store as the way back until `icbfs-win11-v2` has passed the
VM smoke and one ordinary Windows chain on it (names-test and a `just bundle`
deploy); a later step, on the maintainers' word, removes it.
`icbfs-win11-entra` matches neither pattern and is never created by a
script.

The images are the disks of the VMs `create-vm.sh` and `setup-vm.sh`
built (below), moved to virtio disk and network, so a clone has what
`setup-vm.sh` installs and the Administrator key. Windows stays BIOS
because they were installed that way. A run never creates a guest in
this machine's libvirt.

**SSH** is the key already in the guest, as Administrator:
`~/.ssh/id_ed25519`, or the private key `ICBFS_VM_SSH_KEY` names (a
trailing `.pub` is dropped), through `vmtool tunnel <host>/<name>` as
the ProxyCommand. Not `vmtool ssh` or `vmtool exec`: those log in as the
image's packer user, which these guests do not have.

**A screenshot** of a lab guest is `vmtool screenshot <host>/<name>
<file>` (written on this machine); the scripts use it, and `virsh
screenshot` for a local guest.

**The way back** for a lab guest is to delete it (`destroy-vm.sh`, or
`vmtool delete`) and let the next run create it again from the store
image. A snapshot is for a guest in your own libvirt (below).

## Building a VM from an ISO

This is how the original guests, and so the store images, were made, in
a machine's own libvirt. A run does not provision a VM this way.

Requirements: libvirt and `virt-install`, `xorriso` (for the answer-file
ISO), and an SSH key pair: `~/.ssh/id_ed25519`, or the private key
`$ICBFS_VM_SSH_KEY` names, whose `.pub` half goes into the answer file.

The only manual step is downloading the ISO.

- **Windows Server 2025:** behind a registration form at the [Evaluation
  Center](https://www.microsoft.com/en-us/evalcenter/evaluate-windows-server-2025).
- **Windows 11 Enterprise LTSC 2024:** a direct link, with no form
  (5.1 GB):
  `curl -L -o win11-ltsc-2024-eval-en-us.iso 'https://go.microsoft.com/fwlink/?linkid=2289029&clcid=0x409&culture=en-us&country=us'`.

`create-vm.sh` tells the two apart by the ISO's name (`CLIENT`, as in
Microsoft's own file names, means Windows 11).

```
./create-vm.sh /path/to/windows-eval.iso   # unattended install
ip=$(./wait-for-ssh.sh)                    # prints the IP once SSH is up
./setup-vm.sh "$ip"                        # Go, WinFsp, winfsp-tests
./check-eval-expiry.sh "$ip"               # when the evaluation runs out
ssh Administrator@"$ip"                    # logs in with your SSH key
./destroy-vm.sh
```

For the Windows 11 VM, put `ICBFS_WIN_VM=icbfs-win11-test` before each.

- `autounattend.xml` installs Windows with an MBR layout (this libvirt
  profile boots SeaBIOS) on emulated SATA and e1000e, so no drivers are
  needed. It logs on automatically once, to enable OpenSSH and install your
  SSH key for Administrator.
- `build-answer-iso.sh` fills your key and a generated Administrator
  password into a copy of `autounattend.xml` under `work/`. The password is
  kept in `work/vm-password` (gitignored); the scripts never use it.
- `wait-for-ssh.sh` restarts the VM, up to six times, if it stops before
  SSH is up. libvirtd has been seen to SIGTERM the VM during install, for
  reasons not found.
- `work/` (gitignored) holds the ISOs and each run's logs.

### What the VM needs installed

`setup-vm.sh` installs these (`setup-vm.ps1`; the versions are at the top
of `setup-vm.sh`). Then shut the VM down. For a guest in your own
libvirt, a `clean-base` snapshot (`virsh snapshot-create-as <vm>
clean-base`) is a way back; a vmtool clone on a lab host has none, and
its way back is delete and create again. With Administrator logged on
(auto-logon), an ACPI shutdown (`virsh shutdown`, `vmtool stop`) is
ignored; shut it down from inside: `Stop-Computer -Force` over SSH. The
scripts do that when ACPI does not work (`vm_stop` in `lib.sh`).

- **Go**, on the machine `Path`, for the native builds.
- **WinFsp**, from [WinFsp's
  releases](https://github.com/winfsp/winfsp/releases/latest), with
  `C:\Program Files (x86)\WinFsp\bin` added to the machine `Path`, which
  its installer doesn't do. Installed with the MSI's **Developer**
  feature (`ADDLOCAL=F.Main,F.User,F.Developer`), which the default
  install leaves out: it carries `memfs-x64.exe` and the launcher entry
  `memfs64`, which the `cmemfs-ci` and `cmemfs-cs` baselines of
  `run-winfsp-tests.sh` run. `setup-vm.ps1` run again adds the feature
  to a guest that has WinFsp without it, and fails at its end if
  `memfs-x64.exe` or the `memfs64` entry is missing.
  `setup_vm_test.sh` (in `just ci`) checks the script's text.
- **winfsp-tests**, from the same release, unzipped to
  `C:\Windows\Temp\winfsp-tests\`.
- **The .NET SDK** and **llvm-mingw** (a C compiler, for cgo), on the
  machine `Path`, for building native Windows programs on icbfs.
- **Defender exclusions** for the Go module cache, the build cache and
  `C:\icbfs-test`. Defender takes a generated file in `modernc.org/sqlite`
  (`sqlite_g_*.go`) for malware (`TrojanDropper:VBS/Mikey.A!MSR`) and
  blocks the build, so the script also allows that one signature. Go
  remembers a blocked read in its build cache: after a block, run
  `go clean -cache` as well.

## Seeing the Windows 11 desktop

A program started over SSH runs in a session with no desktop, and a GUI
one fails there. So `autounattend.xml` logs Administrator on at the
console at every boot. For a VM made before it did, run
`./enable-autologon.sh` once; the password goes over as a file, never on
a command line.

```
./run-in-desktop.sh 'C:\path\to\app.exe' [shot.png] [seconds]
```

starts a program on that desktop (with a scheduled task that runs only
while Administrator is logged on), waits, and saves a screenshot of the
console (`vmtool screenshot` on a lab host, `virsh screenshot` for a
local guest), by default to `work/desktop.png`. A fourth
argument is the program's arguments. `ICBFS_WIN_DESKTOP_USER` names
another logged-on user to run it as; that user can't read
C:\Windows\Temp's files or write there, so a script run this way keeps
its files under `C:\icbfs-test`. A script that drives a window (by UI
Automation, say) runs this way too, through PowerShell with
`-WindowStyle Hidden`, or its console window takes the clicks.

The VM's clock is the host's local time read as UTC (libvirt's default
for Windows), hours off unless the runners have set it (`sync_vm_clock`
in `lib.sh`).

To use the desktop of a guest in your own libvirt, connect with Remmina
(or any RDP client) to the VM's address (`virsh domifaddr
icbfs-win11-test`) as `Administrator`, with the password in
`work/vm-password`. Remote Desktop takes over the console session: while
you're connected, the console shows the lock screen. `virt-manager`
shows the console as well, but slowly. A guest on a lab host is on that
host's private network; its console is Virtual Machine Manager over
`qemu+ssh://<you>@<lab host>/system`, with the host claimed.

Windows 11 Setup's TPM 2.0 and Secure Boot checks are skipped
(`LabConfig` in `autounattend.xml`), so this VM boots as the Server one
does: SeaBIOS, MBR, no TPM.

## The evaluation clock

`check-eval-expiry.sh` asks Windows (`slmgr`) when the evaluation runs
out: 180 days for Windows Server, 90 for Windows 11 Enterprise LTSC.

- When expiry is near, `slmgr /rearm` and a reboot reset the clock once.
  Then re-take the snapshot (a local guest).
- After that, `destroy-vm.sh` and `create-vm.sh` again. The install is
  unattended.
- A clone on a lab host starts with the evaluation where its store image
  left it; a new clone does not reset it.

## Runs

```
./run-winfsp-tests.sh                    # winfsp-tests --external, case-insensitive mount (~5 min)
./run-winfsp-tests.sh icbfs-cs           # the same, -case-insensitive=false
./run-winfsp-tests.sh cmemfs-ci          # WinFsp's own memfs, as a baseline
./run-winfsp-tests.sh icbfs-cs -- -Only querydir_test,stream_create_test
./run-winfsp-tests.sh --no-deploy ...    # skip the copy and rebuild
./run-sync-test.sh [--no-deploy]         # icbfs-sync's Go tests on NTFS, then end to end
./run-consistency.sh                     # two mounts as two machines (after a deploy)
./run-bench.sh [--no-deploy]             # timings of what Explorer and Office do
../metadata/run-windows.sh               # metadata copies (Windows 11 VM; see test/metadata)
```

Both runners first set the VM's clock to the host's: a snapshot saved
running brings back the clock it was saved with, and tests that compare
file times with the store's would fail.

**winfsp-tests** runs every test in `winfsp-tests --list` through
`run-winfsp-tests.ps1`.

- Each test gets a fresh filesystem and mount, runs with its working
  directory on the mount, uses `--external --resilient --no-abort`, and
  has a 300-second timeout.
- The run prints the passing count, and any test that failed, timed out or
  couldn't mount. It exits non-zero if there were any.
- The result is saved in `work/`.

**The sync test** (`run-sync-test.ps1`) runs the real `icbfs-sync.exe`
against MinIO, and checks the results through a real mount. It covers
three pairs:

- an NTFS folder;
- an NTFS folder forced to behave as a WebDAV drive does (no IDs, no ACLs,
  whole seconds);
- a drive seeded with robocopy through a mount.

## Mounting by hand

`eval "$(../minio/up.sh)"` readies the MinIO guest and a bucket on it,
and prints its address as the VM sees it (`ICBFS_MINIO_VM_ENDPOINT`), its
bucket and its keys. `../minio/down.sh` deletes the bucket; the guest
stays.

- A drive letter mounted in one SSH session is visible only in that logon
  session. Mount, use, and unmount within one `ssh` command:
  `Start-Process icbfs-winfsp.exe -ArgumentList ...`, then the commands,
  then `Stop-Process`.
- Go's boolean flags need `-flag=value` in an `-ArgumentList`. A separate
  `"false"` is read as the mount point.
