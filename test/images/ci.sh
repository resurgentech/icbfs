#!/usr/bin/env bash
# What the gate template icbfs-ci-v2 holds: installs the tools every module's
# `just ci` needs, warms the Go and NuGet caches, and cleans what no clone may
# share. Run on the build VM as `bot` (README.md in this folder has the flow).
#
#   ci.sh install              the packages and tools
#   ci.sh warm TREE.tar        the Go module cache and the NuGet cache, from icbfs-pro's tree
#   ci.sh clean [TREE.tar]     what no clone may share; also removes TREE.tar if given, then the folder it was sent in
#   ci.sh all TREE.tar         the three, in that order
#   ci.sh versions             what is installed, one line each
#
# Every step can run again. The tree is icbfs-pro at main with icbfs/ filled in,
# sent as one tar and removed again by `clean`.
set -euo pipefail

GO_VERSION=1.27.3
GO_SHA256=65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40
JUST_VERSION=1.45.0
JUST_SHA256=dc3f958aaf8c6506dd90426e9b03f86dd15e74a6467ee0e54929f750af3d9e49
SHELLCHECK_VERSION=0.10.0
SHELLCHECK_SHA256=6c881ab0698e4e6ea235245f22832860544f17ba386442fe7e9d629f8cbedf87
MINIO_IMAGE=cgr.dev/chainguard/minio:latest

# Modules whose Go dependencies are downloaded, and the one with .NET.
GO_MODULES=(icbfs git mirror server ui connectors/clio connectors/local connectors/sharepoint)
DOTNET_MODULE=windows

die() { echo "ci.sh: $*" >&2; exit 1; }

[[ $(id -un) == bot ]] || die "run as bot"

export DEBIAN_FRONTEND=noninteractive

# fetch URL SHA256 FILE: download and check, or exit.
fetch() {
  local url=$1 sum=$2 file=$3
  curl -fsSL --retry 3 -o "$file" "$url"
  echo "$sum  $file" | sha256sum -c - >/dev/null || die "checksum of $url differs"
}

install_packages() {
  sudo apt-get update -qq
  sudo apt-get install -y -qq --no-install-recommends \
    build-essential ca-certificates curl docker.io dotnet-sdk-10.0 fuse3 git jq rsync tmux xz-utils
  sudo systemctl enable --now docker
  sudo usermod -aG docker bot
  sudo loginctl enable-linger bot
}

install_go() {
  if [[ -x /usr/local/go/bin/go ]] && /usr/local/go/bin/go version | grep -q "go${GO_VERSION} "; then
    return
  fi
  local t
  t=$(mktemp -d)
  fetch "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" "$GO_SHA256" "$t/go.tgz"
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf "$t/go.tgz"
  rm -rf "$t"
}

install_just() {
  if command -v just >/dev/null && [[ $(just --version) == "just ${JUST_VERSION}" ]]; then
    return
  fi
  local t
  t=$(mktemp -d)
  fetch "https://github.com/casey/just/releases/download/${JUST_VERSION}/just-${JUST_VERSION}-x86_64-unknown-linux-musl.tar.gz" "$JUST_SHA256" "$t/just.tgz"
  tar -C "$t" -xzf "$t/just.tgz" just
  sudo install -m 0755 "$t/just" /usr/local/bin/just
  rm -rf "$t"
}

install_shellcheck() {
  if command -v shellcheck >/dev/null && shellcheck --version | grep -q "^version: ${SHELLCHECK_VERSION}$"; then
    return
  fi
  local t
  t=$(mktemp -d)
  fetch "https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.xz" "$SHELLCHECK_SHA256" "$t/sc.txz"
  tar -C "$t" -xJf "$t/sc.txz"
  sudo install -m 0755 "$t/shellcheck-v${SHELLCHECK_VERSION}/shellcheck" /usr/local/bin/shellcheck
  rm -rf "$t"
}

install_profile() {
  sudo tee /etc/profile.d/icbfs-ci.sh >/dev/null <<'PROFILE'
# The gate template's tools (test/images/ci.sh in icbfs).
export PATH="$PATH:/usr/local/go/bin"
export DOTNET_CLI_TELEMETRY_OPTOUT=1
export DOTNET_NOLOGO=1
export DOTNET_GENERATE_ASPNET_CERTIFICATE=false
PROFILE
}

install_minio_image() {
  # sudo: bot is not in the docker group until its next login. The pull needs no login.
  sudo docker pull "$MINIO_IMAGE"
}

do_install() {
  install_packages
  install_go
  install_just
  install_shellcheck
  install_profile
  install_minio_image
}

# warm TREE.tar: unpack the tree, download every module's dependencies, remove the tree.
do_warm() {
  local tar=${1:-}
  [[ -f $tar ]] || die "warm needs the tree's tar"
  export PATH="$PATH:/usr/local/go/bin"
  export DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_GENERATE_ASPNET_CERTIFICATE=false
  local t m
  t=$(mktemp -d "$HOME/tree.XXXXXX")
  tar -C "$t" -xf "$tar"
  for m in "${GO_MODULES[@]}"; do
    echo "== go mod download: $m"
    (cd "$t/$m" && go mod download)
  done
  echo "== dotnet restore: $DOTNET_MODULE"
  (
    cd "$t/$DOTNET_MODULE"
    dotnet restore tests/IcbfsTokenHelper.Tests/IcbfsTokenHelper.Tests.csproj
    # `just ci` publishes for these two; each needs its own runtime pack.
    for rid in win-x64 win-arm64; do
      dotnet restore cmd/icbfs-token-helper/icbfs-token-helper.csproj -r "$rid"
    done
  )
  rm -rf "$t"
  go clean -cache
}

do_clean() {
  local tar=${1:-}
  [[ -z $tar ]] || rm -f "$tar"
  export PATH="$PATH:/usr/local/go/bin"
  go clean -cache
  rm -rf "$HOME/.docker" "$HOME/.gitconfig" "$HOME/.config/git" "$HOME/.git-credentials" \
    "$HOME/.bash_history" "$HOME/.lesshst" "$HOME/.viminfo" "$HOME/.wget-hsts" \
    "$HOME/.python_history" "$HOME/.sudo_as_admin_successful" "$HOME/.local/share/NuGet" \
    "$HOME/.dotnet/TelemetryStorageService" "$HOME/.dotnet/corefx" "$HOME/.config/go" "$HOME/.config/NuGet/NuGet.Config" "$HOME/.netrc"
  rm -rf "$HOME"/tree.*
  # bot's keys: its authorized_keys only.
  local extra
  extra=$(find "$HOME/.ssh" -type f ! -name authorized_keys 2>/dev/null || true)
  [[ -z $extra ]] || die "other files under ~/.ssh: $extra"
  extra=$(find "$HOME" -maxdepth 1 \( -name '.env' -o -name '.env.*' -o -name 'id_*' -o -name '*.pem' -o -name '*.key' -o -name '*.token' \) 2>/dev/null || true)
  [[ -z $extra ]] || die "secrets-looking files in ~: $extra"
  [[ ! -e /home/packer ]] || die "/home/packer exists"
  sudo apt-get clean
}

# sent_dir, remove_sent, sent_note: as in lib.sh, which this script does not source.
sent_dir() { (cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P); }

# remove_sent: the last act of `clean`. Removes the folder the recipe was sent
# in, the run logs beside it included, so no clone holds them. It refuses a
# folder that is not below ~ and one inside a git checkout, so it cannot delete
# a working tree.
remove_sent() {
  local dir up
  dir=$(sent_dir)
  [[ $dir == "$(cd "$HOME" && pwd -P)"/* ]] || die "the sent folder $dir is not below ~; remove it by hand"
  up=$dir
  while [[ -n $up ]]; do
    [[ ! -e $up/.git ]] || die "the sent folder $dir is inside a git checkout ($up); not removed"
    up=${up%/*}
  done
  cd "$HOME"
  rm -rf -- "$dir"
  echo "clean: removed $dir, the sent folder and its logs"
}

# sent_note: `all` ends with this; it leaves the folder so its own log can be read.
sent_note() {
  echo "all: done. $(sent_dir) and its logs are still here: run '${0##*/} clean' over ssh, not in tmux, to remove them."
}

do_versions() {
  export PATH="$PATH:/usr/local/go/bin"
  go version
  just --version
  shellcheck --version | sed -n 2p
  echo "dotnet $(dotnet --version)"
  docker --version
  tmux -V
  jq --version
  rsync --version | head -1
  git --version
  curl --version | head -1
  fusermount3 --version
  gcc --version | head -1
  echo "minio image $(sudo docker image inspect "$MINIO_IMAGE" --format '{{index .RepoDigests 0}}')"
}

case ${1:-} in
  install) do_install ;;
  warm) do_warm "${2:-}" ;;
  clean) do_clean "${2:-}"; remove_sent ;;
  all) do_install; do_warm "${2:-}"; do_clean "${2:-}"; sent_note ;;
  versions) do_versions ;;
  *) die "usage: ci.sh install | warm TREE.tar | clean [TREE.tar] | all TREE.tar | versions" ;;
esac
