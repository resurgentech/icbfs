# Lab VM templates

How the lab's Linux templates for icbfs's tests are built, and what each holds.
One script a template, run on its build VM as `bot`. The commands are vmtool's
(`./vmtool` in its checkout; `--help` of each has the options). A template is
named for what it is for, with a version (`icbfs-ci-v2`; a rebuild is `-v3`),
never for a roadmap step.

## The flow

vmtool's README, "What a template must be" and "The author's flow", is the
authority; this is how it is used here.

1. Claim the host (`lab_claim`, `lab_wait` until usable). Check the thin pool has
   room: a template's virtual size is every clone's minimum.
2. The build VM, from the base image, on the thin pool, with `bot`:
   `vmtool create <host>/<name>-build ubuntu2604.qcow2 --pool nvme-thin --disk-size N --memory M --playbook setup_bot.yml --comment "<who, why, claim id>"`.
   The base image's login must already be recorded (`vmtool images creds`, by a
   person). Never pass a login on the command line.
3. `vmtool ssh-config` writes the block that makes `<vm>.<host>.vmtool` work
   with ssh, scp and rsync as `bot`. Write it to a file and use `ssh -F`; do not
   edit `~/.ssh/config`.
4. Send the script (and a tree, if it warms caches) with `rsync -a -e "ssh -F <file>"`,
   and run it as `bot` in a detached tmux session with its log and exit code in
   files on the guest. Read those files to see it finish.
5. Clean what no clone may share (the script's `clean`): shell histories, git and
   Docker credentials, tokens, keys other than bot's `authorized_keys`, the sent
   tree. Run `clean` last and directly over ssh, not in tmux: its last act
   removes the folder the script was sent in, with the run logs beside it, so
   its output must come back over ssh. Send the script in a folder of its own
   below `~bot` (`all` cleans too but leaves that folder, so its log can be
   read; `clean` after it removes it). Check by hand; nothing else can.
6. `vmtool playbook <host>/<name>-build ansible/playbooks/image_reset.yml` (from
   vmtool's checkout), then `vmtool info` until the VM is shut off. Do not boot
   it again before the save.
7. `vmtool templates save <host>/<name>-build <template>`, then
   `vmtool templates export <host>/<template> --push`; `vmtool images list --store --json`
   shows it with its size and SHA-256.
8. Smoke: a clone with `--playbook rotate_bot.yml` (so it has its own bot key),
   then what the template is for. Delete the clone and, once green, the build VM.
   Release the claim.

Every clone is made with `--playbook rotate_bot.yml` and no `--no-wait`.

## icbfs-ci-v2

The gate template: what every module's `just ci` needs, so a clone runs a gate
with nothing to install. Built by `ci.sh` (`install`, `warm`, `clean`, `all`;
`versions` lists what is in it) on a build VM of 40 GiB, 16 GiB memory and 8
vCPUs (`--disk-size 40` because the suite has used 11.7 GiB and the template's
size is every clone's minimum). It holds Go (the go.dev tarball in
`/usr/local/go`, on every login's `PATH` through `/etc/profile.d/icbfs-ci.sh`),
`gcc`, Docker with `bot` in its group and the MinIO image
`cgr.dev/chainguard/minio:latest` already pulled, `just`, `fuse3`, `curl`, `git`,
`jq`, `rsync`, `tmux`, the .NET 10 SDK (telemetry off), `shellcheck` v0.10.0,
and linger for `bot` so a job outlives its ssh session. Pinned versions and
checksums are at the top of `ci.sh`. The Go module cache (`~bot/go`) and the
NuGet cache (`~bot/.nuget`) are warm for every module of a repo built on icbfs, from one tar
of its tree at main with `icbfs/` filled in; the tree is removed again and the
build cache cleared. Not in it: `gh`, `protoc` and code generators, Node, GTK
headers.

## The VM-test templates

The guests the VM-test scripts create for themselves on `ICBFS_VM_HOST`
(`test/vm/target.sh`, `vm_image_for`) are clones of these three, each made with
`--playbook rotate_bot.yml` and reached as `bot` at `<vm>.<host>.vmtool`. Each is
built from `ubuntu2604.qcow2` by its script (`lib.sh` holds what they share:
the Go download with its checksum, timesyncd, the clean and its checks). Their
contents follow the cloud-init lists the local guests use, with `bot` in place
of `ubuntu`; none has a `ubuntu` user, a workstation key or `packer`.

The scripts create an `icbfs-minio` or `icbfs-minio-*` guest with
`--disk-size 160` (GiB) and a fuse guest with `--disk-size 80`, whatever the
template's size; the multi guests are made at their template's size. A guest that already exists is not resized:
for an older one, run `vmtool resize-disk <host>/<vm> 160`.

### icbfs-fuse-v4

The guest of the `test/linux` runs (`icbfs-fuse-test`, `icbfs-fuse-test-2`).
Send `fuse.sh`, `lib.sh` and `test/linux/xfstests/Dockerfile` in one folder,
and write the run's log into that folder, so `clean` removes it.
Built by `fuse.sh` (`install`, `build`, `clean`, `all`, `versions`) on a build
VM of `--disk-size 30 --memory 6` (the base's 10 GB is too small for Go, Docker,
xfstests and their build; MinIO's compile was OOM-killed at 2 GiB). Since v3 it
also holds MinIO, built as for `icbfs-minio-v2` (`install_minio` in `lib.sh`),
with `minio.service` installed but stopped and off at boot: `test/minio/lib.sh`
starts it when a run sets `ICBFS_MINIO_VM=self`. MinIO's sources and the
modules its build fetched are removed again. It holds `test/linux/cloud-init.yaml`'s packages,
Go 1.27.0 in `/usr/local/go` (with `go` and `gofmt` in `/usr/local/bin`), Docker
enabled with `bot` in its group, `systemd-timesyncd` enabled, and, as `bot`
under `/home/bot` where the runners look, xfstests at the revision
`run-xfstests.sh` pins (its build dependencies installed, and the
`~/.xfstests-deps` marker that skips its apt step) and cthon04 at the revision
`run-cthon.sh` pins, both built. A runner rebuilds either only if its pin moves.
Since v4 it also holds the Docker image `icbfs-xfstests:<tag>` that
`run-xfstests.sh` runs xfstests in (Ubuntu 24.04, GNU coreutils, xfstests at
the same pin; the tag is `run-xfstests.sh`'s `xfstests_image_tag`). The
guest's own xfstests stays for `test/multi`, which copies its `fsstress`.

### icbfs-multi-v2

The machines of `test/multi` (`icbfs-multi-1`, `-2`, ...). Built by `multi.sh`
(`install`, `clean`, `all`, `versions`) on a build VM of `--memory 2`. It holds
`test/multi/cloud-init.yaml`'s packages and nothing else: the runner copies
icbfs and `fsstress` in itself.

### icbfs-minio-v2

The throwaway S3 server of `test/minio` (the guest `icbfs-minio`). Built by
`minio.sh` (`install`, `clean`, `all`, `versions`) on a build VM of
`--memory 6` (the compile was OOM-killed at 2). MinIO no longer publishes
binaries (dl.min.io answers 410), so the script builds its last release tag
(`MINIO_TAG`) from source with Go 1.27.0 and removes Go and the sources again.
`minio.service` runs it as `minio-user` on `0.0.0.0:9000` (console `:9001`),
data in `/var/lib/minio`, with the test keys `test/minio/lib.sh` defaults to;
`systemd-timesyncd` is enabled. `minio --version` says `DEVELOPMENT.GOGET`: the
version is the tag the script checks out.
