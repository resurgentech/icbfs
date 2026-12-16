# Testing

icbfs is tested in layers:

- its own Go tests, against a real MinIO and real FUSE mounts;
- independently written conformance suites, against real mounts on
  disposable VMs;
- end-to-end runs of the real binaries.

## Latest results

Each run is against a fresh bucket on a MinIO VM unless the row says
otherwise; the runs before December had MinIO in a container on the
machine that ran them. Dates are UTC.

| suite | when | where | result |
|---|---|---|---|
| Go tests (`-race`): `just ci`, and `just pre-merge` in four jobs | 2026-12-12 and 13 | Ubuntu 26.04 VM, 8 CPUs; MinIO in a container (`test/minio/gotest.sh`) | every package with tests passes; every part of `pre-merge` passes |
| pjdfstest | 2026-12-12 | Ubuntu 26.04 VM, FUSE, root | 238 files, 8,798 assertions; 0 unexpected failures, 4 accepted |
| pjdfstest, on AWS S3 and on Azure | 2026-10-18 | Linux VM, FUSE, root | the same on each: 0 unexpected failures, 4 accepted |
| the mount helper | 2026-12-12 | Ubuntu 26.04 VM | 10 / 10 checks pass |
| xfstests `-g quick` | 2026-12-12 to 13 | Ubuntu 26.04 VM, FUSE | did not finish in its 8-hour cap: 10 tests ran with no failure, 5 were not run (see [xfstests](#xfstests-linux)) |
| several machines | 2026-12-13 | Ubuntu 26.04 VM and two small VMs, on a MinIO VM of its own | 3 machines: every workload passes (cthon in all groups); `fs check` clean |
| several machines, on AWS S3 and on Azure | 2026-10-18 | 3 Linux VMs | all 8 workloads on each, fsstress at 2,000 operations per machine; `fs check` clean |
| Connectathon (cthon04), one machine | 2026-12-12 | Ubuntu 26.04 VM, FUSE | basic, general, special and lock tests all pass; one warning (lock 13.1, mandatory locking) |
| Connectathon, on AWS S3 and on Azure | 2026-10-18 | Linux VM, FUSE | all groups pass on each; the same warning |
| winfsp-tests `--external`, case-insensitive | 2026-12-12 | Windows Server 2025 VM | 78 / 78 pass (2026-10-17: also at `-meta-cache 0`) |
| winfsp-tests `--external`, case-sensitive | 2026-12-13 | Windows Server 2025 VM | 77 / 78 pass; `getfileinfo_name_test` fails, as on WinFsp's memfs |
| winfsp-tests on WinFsp's own memfs (`cmemfs-ci`, `cmemfs-cs`), the baseline | 2026-12-13 | Windows Server 2025 VM | `cmemfs-ci`: 78 pass, nothing else; `cmemfs-cs`: 77 pass, and `getfileinfo_name_test` fails, accepted as on `icbfs-cs` |
| icbfs-sync end to end | 2026-12-12 | Windows Server 2025 VM | 12 / 12 checks pass; its Go tests pass on NTFS |
| names Windows can't hold (`just names-test`) | 2026-12-12 | Windows Server 2025 VM | 443 checks pass, `RESULT done` |
| names Windows can't hold (`just names-test`) | 2026-12-13 | Windows 11 LTSC 2024 VM | `RESULT done` |
| the Windows package | 2026-10-28 | Windows Server 2025 VM | install, every check, repair and uninstall pass (`check-msi.ps1`); a real sign-in started the task in the user's session, without a window, with the user's key and the default log |
| large files (6 GiB, opt-in) | 2026-12-12 | Ubuntu 26.04 VM | 7 / 7 checks pass (6 GiB written in 41 s; a one-byte edit in 30 s) |
| metadata copies (test/metadata) | 2026-10-24 | Ubuntu 24.04 VM, FUSE, root | `cp -a`, `cp -rp`, `rsync -aAXH(U)`, `tar --xattrs --acls`: all keep exactly what they keep on tmpfs |
| metadata copies (test/metadata) | 2026-10-24 | Windows 11 VM, WinFsp | robocopy (`/COPY:DAT /DCOPY:DAT` and `/COPY:DATSO`), Copy-Item and DISM keep exactly what they keep on NTFS; hard links not compared (WinFsp can't make them); xcopy `/O` fails: WinFsp drops the inherited entries of an ACL given at create, leaving an empty DACL |

## Go tests

```sh
just test                     # go test ./... (needs Docker; the FUSE tests need /dev/fuse and fusermount3)
just test-short               # -short: skips the long tests (the erase tests, the settle sweeps, a 65 MiB mirror write)
just test-ci                  # with -race, as CI does
just test-windows             # the packages that run on Windows without Docker
just ci                       # the everyday gate: checks, build, test-ci
just pre-merge                # ci, then every long test ci leaves out, then the rows the tests prove
just rows                     # the docs/STATES.md rows (interloc) whose tests are here
```

### Where a Go test's store comes from

A Go test that needs a store does not start a MinIO. The run does: the
recipes above go through `test/minio/gotest.sh run`, which starts one MinIO
(no published port) for the run, puts its address in the environment
(`ICBFS_GOTEST_MINIO_ENDPOINT` and siblings), runs the command and removes
the server when it ends. `miniotest.Start` and `Store` give each test a new
versioned bucket on that server, `t-<run id>-<12 hex of the test name's
hash>-<count>`; no test removes its bucket, and a test's log names it. A
test that needs a server of its own asks for it with `miniotest.OwnServer`.

Run one test by hand through the same route:

```sh
just test -run TestName                                  # every package, the tests of that name (the recipe adds ./...)
test/minio/gotest.sh run go test -run TestName ./pkg/...  # one package or tree: the script itself
test/minio/gotest.sh list                                # test servers on this machine: directory, run, created, alive or stale
```

Started outside the command, a test that needs a store fails at once and
names it; it never starts a server of its own. The rows are TM-1 to TM-16 in
`docs/STATES.md`.


### Which gate when

| recipe | what it runs | how long (Ubuntu 26.04 VM, 8 CPUs, 18–20 GiB) | when |
|---|---|---|---|
| `just ci` | gofmt, `go mod tidy`, vet (Linux and Windows), build, `only-helper` (no Go file outside `internal/testutil/miniotest` imports the container library), `gotest-script` (`test/minio/gotest.sh`'s own test, on Docker), `setup-vm-test` (a text test of `test/windows/setup-vm.ps1`), `test-ci`: every package under `-race`, `pkg/drive/icbfsdrive` in six processes (the settle's `TestSettle*` and `TestST*` a process each) and `internal/icbfs` in two, split by test name, checked to have run each test once; the settle's short cases (`TestST9_LF17_ImmediateStopCutsTheSettle` for the sweeps, `TestST27_…` at three reads, the rows' own tests) | about 10 min (2026-12-12) | while working, and before a commit |
| `just pre-merge` | `ci`; then `test-erase-full` (`EraseAll` at 100,000 entries on S3 and Azure fakes); then under `-race` with `ICBFS_PRE_MERGE=1`: `TestTreeMemory` (a walk and a hash rebuild over 30,000 items hold one folder), `TestZZFanout` at 2,000 files; then the settle's long tests under `-race` with `ICBFS_PRE_MERGE=1` (`TestBound16_…` batches against one call, `TestModelTwoLevels`, `TestST27_…` at every read); then `TestT838_NoViewDiffers` without `-race` (eight shapes of items older than their folder built, every view compared at every date with the views of the code before rule 1.6-8, recorded once in `pkg/drive/icbfsdrive/testdata/t838-base-views.txt`: about a minute); then `TestMountSmallWritesAreQuick` alone (a timing test); then `TestIT28_DatedWriteKilledIsDatedAtTheNextStart` at every request of a move, a removal, an add and a new version, in a folder of one block and of blocks of 4, without `-race` (about 2.5 min; five kill points in `ci`); then `just rows`. Before the body: `test-settle` (the settle's request and heap gates, cut sweeps, killed-write sweep and models, without `-race`) and `test-settle-review` (an immediate stop at every request, in one folder and a split one; the mutations) | `ci` and about 47 min more, measured as jobs (2026-12-12 and 13): `test-settle` 21, `test-settle-review` 12, `test-erase-full` and the body 14; past a 60-minute job, so on the lab run it as jobs: `ci`; `test-erase-full` and the body; `test-settle`; `test-settle-review` | once, before a merge that touches icbfs |
| the VM suites below | pjdfstest, several machines, winfsp-tests, sync; xfstests only as an optional run of more than 8 hours (see [xfstests](#xfstests-linux)) | hours | before a release, or a change to the mount |

Where a new test belongs:

- **In `ci`**, as it is, if it takes seconds under `-race` and does not
  depend on how busy the machine is.
- **Short in `ci`, full in `pre-merge`**: a test whose size is what makes
  it long (rows, items, commits) reads `ICBFS_PRE_MERGE` and runs a short
  case in `ci` that checks the same thing (say which, in its comment),
  and its full size in `pre-merge`.
- **Only in `pre-merge`**: a heap gate, a random model, a sweep that cuts
  at every request, anything of minutes. It skips in `ci` unless
  `ICBFS_PRE_MERGE` is set and is named in the `pre-merge` recipe, or has
  a recipe of its own that `pre-merge` depends on (the settle's
  `test-settle` and `test-settle-review`).
- **A timing test** (a bound in wall time) runs only in `pre-merge`,
  alone, after the rest. A wait for something to happen is a wait on a
  condition with a generous bound, not a fixed sleep and a tight one.

`pkg/drive/icbfsdrive` (six) and `internal/icbfs` (two) run in `ci` as `go test` processes split by
test name (`scripts/split-gotest.sh`): the last process runs every test
the other patterns do not match, so a new test always runs, and the
script fails unless the tests `go test -list` names are exactly the ones
the processes ran, each once.

A test that proves a row of interloc's `docs/STATES.md` carries the
row's id at the start of its name (`TestLF4_KilledBetweenTheWriteAndItsRows`,
`TestPL2_PL3_…` for two) or in a `// STATES: LF-4` comment beside it;
`just rows`, the last step of `pre-merge`, lists the ids this module's
tests carry.

A MinIO that answers its liveness check can refuse the first request for a
moment, so each test's first request is retried for up to a minute.

On Ubuntu 25.04 and later the AppArmor profile of `fusermount3` allows
FUSE mounts only under `$HOME`, `/mnt`, `/media`, `/run/user` and `/tmp`:
with `TMPDIR` elsewhere (`/var/tmp`, say) `internal/fuseserver`'s tests
fail at the mount ("fusermount3: mount failed: Permission denied").

CI runs `just ci` on every push to `main` and every pull request, on GitHub's Linux
runners (Docker and FUSE available), and `just build-windows` and
`just test-windows` on Windows runners.

`just test-settle-review` (in `pre-merge`, not in `ci`) proves rows ST-1, ST-9, ST-15 and LF-17 of interloc's `docs/STATES.md` at every request of a settle (`TestST9_ImmediateStopAtEveryRequest`, in one folder and in a split one), and that the tests of rows ST-3, ST-5, ST-6, ST-7, ST-9, ST-11, ST-14, ST-16, ST-19, ST-20, ST-22, ST-24, ST-27, ST-26, LF-2 (`icbfsat`), LF-27, LF-28, CH-4, CH-5 (a record of many app keys), CH-13 and PS-31 (the settle's progress reports, T83-9) each fail when that row is broken (`test/settle-mutations/run.sh`).

- Each test that needs storage gets a new versioned bucket on the run's
  MinIO (`internal/testutil/miniotest`; see "Where a Go test's store comes
  from").
- `internal/fuseserver`'s tests mount real FUSE filesystems in the test
  process, and run helper processes for the cross-process lock tests.

What they cover:

| package | covers |
|---|---|
| `internal/block` | block encoding, splits, case-folded order |
| `internal/objstore` | conditional writes, versions, delete markers, as-of views, the server clock |
| `internal/icbfs` | the filesystem core: directories, links, rename, CAS races, retry and escalation, locks and leases, the master block, names, trash, purge, streams, max file size, multipart edits, the disk cache |
| `internal/fuseserver` | real mounts: permissions, POSIX ACLs (enforcement, inheritance, `chmod`), extended attributes, rename, `flock`/`fcntl` across processes, lease renewal, notifications, logging |
| `internal/winfspserver` | path resolution and case folding (portable parts); on Windows only, ACL control flags and inheritance marks (`security_test.go`, run by `test/metadata/run-windows.sh`); the driver itself is tested by winfsp-tests |
| `internal/acl` | the Windows access check and inheritance |
| `internal/notify/...` | MinIO notifications for real; SQS and Azure against fakes |
| `pkg/drive/...` | the drive library, the icbfs backend, drafts, copy, diff, mirroring, times, and a ceiling on the store requests each mirror operation and a listing take |
| `pkg/history` | a filesystem's past for programs browsing it, and that revisiting a moment costs no store requests |
| `internal/namecache` | the mounts' name cache |
| `internal/storeconfig`, `pkg/storeflags` | store configurations and the store flags |
| `cmd/icbfs` | the mount(8) helper's options |
| `internal/syncer/...`, `cmd/icbfs-sync` | the sync planner and engine, the folder and drive sides, the command's pass |

## Conformance suites

### pjdfstest (POSIX)

[pjdfstest](https://github.com/pjd/pjdfstest) checks POSIX syscall
behavior, down to the errno, for `chmod`, `chown`, `link`, `mkdir`,
`mkfifo`, `mknod`, `open`, `rename`, `rmdir`, `symlink`, `truncate`,
`unlink` and `utimensat`, as root and as other users.

```
test/linux/run-pjdfstest.sh <vm-ip>
```

A run passes when every failing assertion is listed in
`test/linux/pjdfstest-known.txt`. One is listed:

- `rename/24.t` 4–5, 8–9: a directory's link count is always 1, as on
  Btrfs. icbfs stores no `.` or `..` entries, and directories can't be
  hard-linked. pjdfstest marks the same assertions as expected failures
  on Btrfs.

### xfstests (Linux)

[xfstests](https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git) (fstests)
is the Linux filesystems' own regression suite. It runs against icbfs's
FUSE mount on the Linux VM, through the mount helper, with a test and a
scratch filesystem on a throwaway MinIO, mounted `-o allow_other,dev,suid`
(the tests use device nodes and setuid binaries):

```
test/linux/run-xfstests.sh <vm-ip> [check arguments]   (default: -g quick)
```

xfstests runs in a container on the VM (`test/linux/xfstests/Dockerfile`:
Ubuntu 24.04 with xfstests pinned to a commit), privileged and on the
VM's network, against the VM's own kernel. The container is there for
its GNU coreutils: Ubuntu 26.04's are the Rust ones (`rust-coreutils`),
whose messages xfstests' expected output does not match (generic/193,
294, 452, 597 and 634 failed on them alone, 2026-12-15); the container
refuses to run with any other `ls`. The fuse template has the image;
on an older guest the first run builds it. Each mount's daemon log comes
back with the results (`results/daemon/`). Failures
not listed, with a reason, in `test/linux/xfstests-known.txt` fail the
run. The script stops `check` after `XFSTESTS_TIMEOUT` (default `8h`);
`XFSTESTS_FROM=generic/426` carries on a stopped run from that test.

**An optional run, and its time.** xfstests is not one of the routine VM
suites (`just vm-tests` leaves it out): it is run when a change calls for
it, with its time planned for. At upstream's sizes most of the time goes
on three tests (2026-12-12 to 13): generic/007 about 4.3 hours (15,459 s),
generic/013 1.8 hours, generic/008 1 hour; generic/011 and generic/006 take
about 12 minutes each. The runner therefore shortens those three on the VM
(`test/linux/xfstests-shorten.sh`): generic/007 at 10,000 nametest
iterations, its expected output made again by the same nametest on the
VM's own disk; generic/013 at fsstress count 200; generic/008 at block size
4096 only. They check the same things fewer times: on a lab guest
(2026-12-15) 195 s, 7 s and 70 s. Upstream's sizes: `XFSTESTS_007_ITERATIONS=100000
XFSTESTS_013_COUNT=1000 XFSTESTS_008_SIZES="1024 2048 4096 65536"`. The
whole quick group has not been timed in one run since; `XFSTESTS_TIMEOUT`
(default 8h) bounds it. A run of a named few takes minutes: `just xfstests
generic/001 generic/184 generic/633` ran its three tests in under two
minutes (2026-12-13; generic/001 107 s).

On Ubuntu 26.04 the guest's `fusermount3` AppArmor profile lets a mount
under `/mnt` through only with `nosuid,nodev`, and xfstests mounts as root
with `dev,suid`. The script's guest setup therefore adds one rule to
`/etc/apparmor.d/local/fusermount3` (once) and reloads the profile; a guest
without the profile (24.04) is left alone. It also adds two lines,
`deny capability dac_override,` and `deny capability setuid,`, so the
capabilities the helper asks for as root are refused quietly and the
mount leaves no `DENIED` lines in the kernel log.

**Now** (2026-12-12 to 13, Ubuntu 26.04 VM, a MinIO VM of 1 CPU and 2
GiB): `-g quick` reached its 8-hour cap (28,918 s) after about 15 tests.
10 ran with no failure: generic/001–003, 005–008, 011, 013 and 016. 5
were not run, each for lack of a feature: generic/004 (`O_TMPFILE`), 009
and 012 (fiemap), 014 (sparse files) and 015 (`_scratch_mkfs_sized`).

**Ruled out: the MinIO VM's size.** generic/007 alone took 14,484 s with
the MinIO VM at 8 CPUs and 8 GiB, and 13,974 s at 1 CPU and 2 GiB. The
test is a long serial run of creates, renames and unlinks; its time is
per operation.

**Open: why it is slower than in October.** The cause is not known. One
comparison is proposed and has not been run: generic/007 alone on
October's icbfs and on today's, on the same guests.

**History.** On 2026-10-16 (Ubuntu 24.04 VM, MinIO in a container on the
machine running the tests) the quick group ran to the end. Of its 647 tests,
169 passed and 467 didn't run: reflink and dedupe, block-device and
shutdown tests, quotas, encryption, fs-verity, swap files and the like.
11 failed, each listed with its reason in `xfstests-known.txt`, all
outside icbfs's reach: opening by file handle (go-fuse has no FUSE export
support), FIBMAP, the kernel FUSE side's setgid rule on writes, FUSE's
asynchronous release of OFD locks, `/proc/locks`, and the declared size
not being enforced. On 2026-10-18 (MinIO) a run stopped at its 8-hour
limit partway through the group: 98 passed, and generic/103 and
generic/213 failed, both a preallocation past the space left, which want
`ENOSPC` and got `EFBIG`. That is fixed since (2026-10-19, with a Go test
of its own), but xfstests has not confirmed it: the December run never
reached those two tests.

### Connectathon (NFS)

[cthon04](https://git.linux-nfs.org/?p=steved/cthon04.git), the
Connectathon NFS test suite, pinned to a commit: basic (create, remove,
lookups, setattr, read and write, readdir, links, rename, symlinks,
statfs), general (compiles programs on the filesystem, a large file),
special (open-then-delete, renames, holes, truncation, exclusive create,
negative seeks) and lock tests (fcntl ranges up to the last possible
byte, between a parent and a child process).

```
test/linux/run-cthon.sh <vm-ip>                 # one machine; CTHON_TESTS=-b etc. for one group
test/multi/run-multi.sh cthon                   # every machine at once, a directory each
```

The first run clones and builds it on the Linux test VM; the
multi-machine workload copies that build to every machine. Like
pjdfstest, `ICBFS_TEST_STORE=s3` or `azure` runs on a real store.

On 2026-10-17, on MinIO: every group passes on one machine, with one
warning (lock test 13.1: mapping a locked file isn't refused, which is
mandatory locking, as on Linux's NFS). It found two bugs: rewinding an
open directory showed it as it was at the open, not as it is
(rewinddir), and a lock range at the last possible byte, 2^63-1, wasn't
told apart from one to the end of the file.

### Several machines

Several Linux machines mount one filesystem on a throwaway MinIO, locking
on, and run each workload at the same time; each workload's result is
checked from every machine, and at the end, unmounted, `icbfs-cli fs
check` must find nothing wrong. The machines are the Linux VM and small
VMs (1 vCPU, 1 GiB) made for it:

```
just multi-vms [n]          # icbfs-multi-1..n, once (default 2)
just multi-test [workload]  # test/multi/run-multi.sh
```

| workload | each machine | checked |
|---|---|---|
| smoke | one machine creates, writes, renames, links, symlinks, `chmod`s, sets an xattr and an ACL, takes a `flock`, and writes a 20 MB file | each step, and another machine reads the 20 MB file intact |
| storm | creates 300 names in one shared directory | all are there, and every machine lists the same |
| exclusive | creates the same 100 names with `O_EXCL` | each is created exactly once |
| counter | increments one file 40 times under `flock` | none is lost |
| append | appends 100 lines to one file under `flock` | none is lost or torn |
| rename | moves 50 files between two shared directories 4 times | none is lost or doubled |
| fsstress | 2,000 random operations in a directory of its own | `fs check` |
| cthon | Connectathon's basic, general, special and lock tests, in a directory of its own (built by `test/linux/run-cthon.sh`) | every group passes everywhere |

fsstress and cthon are skipped (a `SKIP` line) unless xfstests (`just
xfstests`) and cthon04 (`test/linux/run-cthon.sh`) were built on the Linux
VM first.

**The MinIO guest of a multi-test run, and its space.** On a remote run
(`ICBFS_VM_HOST` set) that names no MinIO (`ICBFS_MINIO_VM`,
`ICBFS_MINIO_VM_ENDPOINT`), `run-multi.sh` runs on a guest of its own,
`<host>/icbfs-minio-multi-<8 hex>`, made at the `icbfs-minio-*` size
(160 GiB) and deleted when the run ends, on pass, fail, Ctrl-C and TERM;
it never deletes a guest that existed when it started, nor `icbfs-minio`.
Why: cthon's `bigfile2` writes ten `O_SYNC` writes at the 2 and 4 GiB
edges, each a whole-file version, about 31 GiB a machine, and a store
shared with other runs fills. The run needs `24 + 32 x N` GiB with cthon
among the workloads (N machines; 120 for three), 24 otherwise. Before
mounting anything it reads the free space of the MinIO guest's
`/var/lib/minio` (`df -BG`) and exits with one line if it is under the
need; this also holds for a guest you name with `ICBFS_MINIO_VM` (a bare
`ICBFS_MINIO_VM_ENDPOINT` is not checked). At the end it logs the
guest's used and free space ("minio space:"). Measured on a lab host
(2026-12-13), three machines, every workload: the guest's data folder
peaked at 107 GiB used (44 free) of its 160 GiB disk, against the
computed need of 120; it started at 11 GiB used, so cthon's special
group took about 31 GiB a machine, as estimated.
A run killed with SIGKILL leaves its guest. Its comment says it is a run's
and may be deleted; find one with `vmtool list <host>` (names
`icbfs-minio-multi-*`, `vmtool info` shows the comment, the run's start
time) and remove it with `vmtool delete <host>/<name>` once its run is
gone. No run deletes another run's leftover.

### Real stores: AWS S3 and Azure Blob Storage

The object store's conformance tests (`internal/objstore`: conditional
writes and their 412, put-if-absent, multipart writes under `If-Match`,
version listings and deletes, past views, the server's clock) run against
a real bucket or container as well as MinIO:

```
test/aws/run-conformance.sh     # .env.aws names the bucket; keys from the aws CLI
test/azure/run-conformance.sh   # .env.azure names the account; key from the az CLI
ICBFS_TEST_AZURE_AUTH=login test/azure/run-conformance.sh   # the az CLI's sign-in, no key
```

The Azure suite runs two ways: with the account key, and with the az
CLI's sign-in as an Entra ID token (the SDK's default credential chain),
which is the run that proves the store needs no key and the account's
shared keys can be off. The identity needs Storage Blob Data Owner on the
container, not Contributor: erasing a blob version is an action of its
own that only Owner has.

The Azure account itself is declared in `test/azure/tofu/` and made by
`test/azure/tofu.sh plan` then `apply`, from the names in `.env.azure`:
blob versioning on, a two-day expiry rule, and the roles the Entra ID
sign-in modes need (whoever applies gets Storage Blob Data Owner; the
tenant's `icbfs-test-readers` and `icbfs-test-writers` groups get Reader
and Contributor). `TF_VAR_shared_keys=false` turns the account's shared
keys off; the key run then fails and the sign-in run must not.
`tofu.sh env` prints the `.env.azure` lines for the account it made.
State is local and gitignored.

`.env.aws` and `.env.azure` are gitignored and hold names only. Each test
writes under a prefix of its own, and the bucket's and account's lifecycle
rules expire what's left after two days. The multi-machine tests run on
either with `ICBFS_MULTI_STORE=s3` or `azure`. `MULTI_MACHINES` limits how
many machines take part, `ICBFS_MULTI_ONLY=1` leaves out the Linux VM (the
small VMs alone), and `STORM`, `EXCL`, `COUNT`, `APPEND`, `RENAMES` and
`FSSTRESS_OPS` size the workloads.

**Shared test state.** What the test scripts keep outside git (`.env.aws`,
`.env.azure`, and each VM kind's `work/`: the Windows VMs' password and
answer ISO, downloaded images, logs) is under `ICBFS_TEST_HOME`, by
default the checkout itself (`test/home.sh`). Another checkout of icbfs,
a submodule in a repo built on it, shares one set by naming the first in
a gitignored `.env.test` at its root: `ICBFS_TEST_HOME=/path/to/icbfs`.

On 2026-10-17, against AWS S3 (us-east-1) and Azure (westus2): all 14
conformance tests pass on each, and on two machines the smoke, storm,
exclusive and counter workloads pass, with `fs check` clean. On
2026-10-18, on each: pjdfstest and Connectathon on a FUSE mount, and the
full multi-machine set on three machines, all pass (see Latest results). Where the
stores differ (Azure moves the ETag on a metadata change and has no
minimum part size; AWS and Azure enforce `If-Match` on deletes, MinIO
doesn't), the tests record each behaviour. Locks are slow on a remote
store: a locked increment took about 5 seconds on S3, every lock, unlock
and close-to-open read being a round trip.

### winfsp-tests (Windows)

[winfsp-tests](https://github.com/winfsp/winfsp/wiki/WinFsp-Testing) is
WinFsp's own conformance suite. In `--external` mode it runs against a
third-party filesystem, with NTFS behavior as the reference. It covers:

- create, open, overwrite and delete, including pending deletes;
- file information, attributes and times;
- security descriptors;
- directory queries and change notifications;
- reparse points and symlinks;
- named streams;
- rename;
- reads and writes: cached, uncached, overlapped and memory-mapped.

```
test/windows/run-winfsp-tests.sh             # case-insensitive
test/windows/run-winfsp-tests.sh icbfs-cs    # case-sensitive
```

**Case-sensitive:** `getfileinfo_name_test` fails, because it reopens a
file under a different case. WinFsp's own memfs fails it the same way when
case-sensitive. The runner accepts that one failure on `icbfs-cs` and
`cmemfs-cs`, and says so if it starts passing.

## End-to-end runs

- **icbfs-sync** (`test/windows/run-sync-test.sh`): the real
  `icbfs-sync.exe`, checked through a real mount. Twelve checks:
  - capability detection;
  - seeding;
  - content and ACLs arriving;
  - renames by ID and by hash;
  - an editor's save becoming a new version;
  - a missing marker holding the pass;
  - an unchanged pass doing nothing.
- **Large files** (`test/linux/run-largefile-test.sh`, opt-in): a 6 GiB
  multipart file, a one-byte edit in the middle, and the max-file-size
  limit.
- **Metadata copies** ([test/metadata](../test/metadata/README.md)):
  `test/metadata/run-linux.sh <vm-ip>` and `test/metadata/run-windows.sh`
  copy a reference tree onto a mount and onto a local disk with each
  platform's ordinary tools, and compare the copies field by field.
- **Two Windows mounts as two machines** (`test/windows/run-consistency.sh`):
  what one changes, an open on the other sees at once, and the other's
  listings within `-meta-cache`.
- **Names Windows can't hold** (`test/windows/run-names-test.sh`, `just
  names-test`): a primary-POSIX filesystem holding `< > : " | ? * \`,
  control characters, a trailing dot or space, `CON`, `NUL.txt`, `com1`
  and `LPT¹`, made through the core, then listed, opened, renamed and
  deleted through a WinFsp mount (plain, `\\?\` and NT paths; `dir`,
  `Get-ChildItem` and Explorer's Shell namespace), with a primary-Windows
  mount as the control. Since T164 it asserts, for each name, that it is
  listed by its shown name (Cygwin's mapping: the character plus 0xF000),
  opens, reads, renames (to a plain name and to another forbidden one) and
  deletes, and that what is stored, read through the core, is the raw name;
  that names created in Windows with a substitute are stored raw; and that a
  primary-Windows mount translates nothing. It prints `RESULT done` only if
  every check passed (443 checks, 2026-11-13, Windows 11 LTSC 2024).
- **Timings on Windows** (`test/windows/run-bench.sh`): what Explorer and
  Office do to a mount (listing many files, opening small ones, a deep
  path, an Office-style save, copying a folder in) and the mount's peak
  memory, once per `-meta-cache` value.
- **The Windows package** (`packaging/windows/check-msi.ps1`, on a
  Windows machine with WinFsp, as an administrator): installs an MSI
  with every setting, checks the files, their version resources, the
  registry key and the sign-in task, repairs it without settings (they
  must stay), and uninstalls it (everything must go); with `-Signed`,
  that the MSI and the commands carry a signature. The release
  workflow runs it on a GitHub-hosted runner, after checking that the
  installer refuses without WinFsp; `just package-test` runs it on the
  Windows VM against the package `just package` built. The sign-in
  itself is checked by
  hand: install with a real account, put the key in the user's
  environment, turn auto-logon on (`test/windows/enable-autologon.sh`)
  and restart; the task's last run time, the `icbfs-winfsp` process in
  the console session and `%LOCALAPPDATA%\icbfs\icbfs-winfsp.log` say
  what happened.

From the repository root, `just pjdfstest`, `just xfstests [tests]`,
`just mount-helper-test`, `just largefile-test`,
`just winfsp-tests [icbfs-ci|icbfs-cs|cmemfs-ci|cmemfs-cs]` and `just sync-test`
run the VM suites (the Linux ones find the VM's address themselves).
`just vm-tests` runs pjdfstest, the mount-helper test, the
multi-machine set, both winfsp-tests runs and the sync test: not the
large-file test, xfstests (optional: its quick group runs more than 8
hours, see [xfstests](#xfstests-linux)), the single-machine Connectathon
run (`test/linux/run-cthon.sh`), or the metadata copies.

The VMs are guests on a lab host, described in
[test/linux](../test/linux/README.md) and
[test/windows](../test/windows/README.md). In short:

- A VM is a target (`test/vm/target.sh`): `<host>/<name>` through
  `$VMTOOL_DIR/vmtool`, or a bare name, which `ICBFS_VM_HOST` puts on
  that host (unset: this machine's own libvirt).
- The scripts do not claim the host: claim it and wait until it is
  usable first; they say so when vmtool cannot reach it.
- A missing guest is created from its store image only by
  `test/linux/wait-for-ssh.sh` and `test/windows/wait-for-ssh.sh`,
  `just multi-vms`, and the MinIO runs (for the MinIO guest). The run
  scripts (`just pjdfstest` and the rest) only look up the guest's
  address, and fail at once on a host without it, so on a fresh host run
  `wait-for-ssh.sh` first. A guest is made as a thin clone in
  `${ICBFS_VM_POOL:-nvme-thin}`, with no `--disk-size` except for the MinIO
  guest (`icbfs-minio`, `icbfs-minio-*`), which is made with
  `--disk-size 160` (GiB), and the fuse guests, made with `--disk-size 80`
  and 6 GiB for a MinIO of their own (`ICBFS_MINIO_VM=self`). A guest that already exists is never resized;
  for an older MinIO guest run `vmtool resize-disk <host>/<vm> 160`. The Linux images
  are the templates `icbfs-fuse-v4`, `icbfs-multi-v2` and
  `icbfs-minio-v2` (vmtool's default firmware), created with
  `--playbook rotate_bot.yml` and no `--no-wait`, so each clone has a
  `bot` key of its own; the fourth, `icbfs-ci-v2`, is the gate template
  the modules' `just ci` runs on. Their build recipes are
  [test/images](../test/images/README.md). The Windows images are
  `icbfs-winfsp-v2` (for `icbfs-winfsp-test` and `icbfs-winfsp-test-*`)
  and `icbfs-win11-v2` (for `icbfs-win11-test` and `icbfs-win11-test-*`),
  both made with `--firmware bios`. The old `icbfs-win11-test.qcow2` stays in the store as
  the way back until `icbfs-win11-v2` has passed the smoke and one ordinary
  Windows chain (names-test and a `just bundle` deploy), then a later step
  removes it on the maintainers' word. The old `icbfs-winfsp-test.qcow2` stays
  the same way until `icbfs-winfsp-v2` has passed the smoke and one ordinary Windows chain,
  and is then removed by a later step on the maintainers' word.
  A guest's way back is delete and create again.
- Both Windows images carry WinFsp's memfs (`setup-vm.ps1` installs the
  MSI's `F.Developer` feature), so the `cmemfs` targets run WinFsp's own
  baseline. On a fresh `icbfs-winfsp-v2` clone (2026-12-13):
  `cmemfs-ci` OK 78, nothing else; `cmemfs-cs` OK 77 and one KO,
  `getfileinfo_name_test` (the case-sensitive reopen under another case),
  which the runner accepts on `cmemfs-cs` as on `icbfs-cs`, so both exit 0.
- SSH to a Linux guest is `bot` at `<name>.<host>.vmtool` through the
  block `vmtool ssh-config` prints (the scripts write it to a file and
  use `ssh -F`); its paths are under `/home/bot`. `ICBFS_VM_SSH_KEY`
  (default `~/.ssh/id_ed25519`) is the key for a Windows guest on a lab
  host (given to ssh with `-i`, `vmtool tunnel` as the ProxyCommand) and
  the key a Windows guest in this machine's own libvirt is made to let
  in (its public half goes on the answer ISO). A screenshot is `vmtool screenshot`.

Every VM run makes a bucket of its own on the MinIO guest
(`test/minio/with-minio.sh`) and deletes it afterwards, however the run
ends, so Linux and Windows runs can go at the same time. The guest is
`ICBFS_MINIO_VM`, by default `$ICBFS_VM_HOST/icbfs-minio`, created from
`icbfs-minio-v2` when missing and started when shut off; it outlives
the run, and each run sets its clock to this machine's. A run has two
endpoints: `ICBFS_MINIO_ENDPOINT` is this machine's end of an `ssh -N -L`
forward through the vmtool tunnel to the guest's `127.0.0.1:9000`, and
`ICBFS_MINIO_VM_ENDPOINT` is the guest's own address (`http://<ip>:9000`),
which the test guests on the same host use. `ICBFS_MINIO_VM=self` puts
the MinIO on the run's own test guest instead (`ICBFS_TEST_VM`, else
`icbfs-fuse-test`; `icbfs-fuse-v4` holds a stopped MinIO, started for
the run), so a Linux run needs one guest, and several runs on separate
guests share nothing. The Go tests do not use it (above). For a bucket to use by hand:

```
eval "$(test/minio/up.sh)"     # prints ICBFS_MINIO_ENDPOINT, _VM_ENDPOINT, _BUCKET, _ACCESS_KEY, _SECRET_KEY
test/minio/down.sh             # delete the bucket and stop the forward; the guest stays
```

## Known issues

- **Locks on Windows mounts are local to the machine** (see
  [architecture.md](architecture.md#locking)).
- **Directories don't shrink.** Blocks are split, never merged, so a
  directory that grew and then emptied keeps all its blocks: listing it
  stays slow (see [architecture.md](architecture.md#files-and-directories)
  for why, and the planned fix).
- **Case-sensitive Windows mounts** fail winfsp-tests'
  `getfileinfo_name_test`, as WinFsp's own memfs does.

## Not tested

- **xfstests' quick group to the end, since October:** the last run that
  finished it was on 2026-10-16; the December run stopped at its 8-hour cap
  (see [xfstests](#xfstests-linux)).
- **xfstests on AWS S3 and Azure:** it has run against MinIO only. SQS
  notifications and Azure's change feed are tested against fakes.
- **xfstests beyond the quick group**, and long fsx and fsstress runs.
- **A real WebDAV drive** for icbfs-sync. The test VM has no WebDAV
  client, so a folder that behaves as one stands in.
- **The icbfs-sync tray's menus**, by hand.
- **Scale and performance:** directories of millions of entries, long
  histories, many machines writing at once, and throughput.
