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
   tree. Check by hand; nothing else can.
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
NuGet cache (`~bot/.nuget`) are warm for every module of icbfs-pro, from one tar
of its tree at main with `icbfs/` filled in; the tree is removed again and the
build cache cleared. Not in it: `gh`, `protoc` and code generators, Node, GTK
headers.

<!-- Further templates (fuse, multi, minio) get a paragraph here each. -->
