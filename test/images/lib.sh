# Shared by the VM-test template recipes (fuse.sh, multi.sh, minio.sh): run as
# `bot` on a build VM (README.md in this folder has the flow). Sourced, not run.
# shellcheck shell=bash

die() { echo "${0##*/}: $*" >&2; exit 1; }

[[ $(id -un) == bot ]] || die "run as bot"

export DEBIAN_FRONTEND=noninteractive

# Go for the recipes that need it (1.27.0, the version test/linux/cloud-init.yaml installs).
GO_VERSION=1.27.0
GO_SHA256=675c26c449cbb18fc24b74650de1eabbae6e16f64326fd85a283fb3b58280685

# fetch URL SHA256 FILE: download and check, or exit.
fetch() {
  local url=$1 sum=$2 file=$3
  curl -fsSL --retry 3 -o "$file" "$url"
  echo "$sum  $file" | sha256sum -c - >/dev/null || die "checksum of $url differs"
}

# apt_install PACKAGE...: from the Ubuntu archive, as the cloud-init lists do.
apt_install() {
  sudo apt-get update -qq
  sudo apt-get install -y -qq "$@"
}

# install_go: the go.dev tarball in /usr/local/go, with go and gofmt in /usr/local/bin.
install_go() {
  if [[ -x /usr/local/go/bin/go ]] && /usr/local/go/bin/go version | grep -q "go${GO_VERSION} "; then
    return
  fi
  local t
  t=$(mktemp -d)
  fetch "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" "$GO_SHA256" "$t/go.tgz"
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf "$t/go.tgz"
  sudo ln -sf /usr/local/go/bin/go /usr/local/bin/go
  sudo ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
  rm -rf "$t"
}

# remove_go: the toolchain, its links, and bot's module and build caches.
remove_go() {
  if [[ -x /usr/local/go/bin/go ]]; then
    /usr/local/go/bin/go clean -modcache -cache 2>/dev/null || true
  fi
  sudo rm -rf /usr/local/go /usr/local/bin/go /usr/local/bin/gofmt "$HOME/go" "$HOME/.cache/go-build"
}

# enable_timesyncd: the guest keeps its clock (MinIO's signatures and the tests' times need it).
enable_timesyncd() {
  dpkg -s systemd-timesyncd >/dev/null 2>&1 || apt_install systemd-timesyncd
  sudo systemctl enable --now systemd-timesyncd
}

# MinIO, the throwaway S3 server of test/minio: built from its last release tag
# (dl.min.io no longer publishes binaries), installed as minio.service.
MINIO_TAG=RELEASE.2025-10-15T17-29-55Z
# The test keys test/minio/lib.sh defaults to (test-only).
MINIO_ACCESS_KEY=minioadmin
MINIO_SECRET_KEY=minioadmin

# install_minio enable|disable: /usr/local/bin/minio (built in ~/minio-src
# with Go, which it installs), minio-user, /var/lib/minio and minio.service.
# enable starts it now and at every boot (icbfs-minio-v2); disable leaves it
# stopped, for test/minio/lib.sh to start when a run puts its MinIO on that
# guest (icbfs-fuse-v3 and later). The caller removes ~/minio-src.
install_minio() {
  local mode=$1 src="$HOME/minio-src"
  [[ $mode == enable || $mode == disable ]] || die "install_minio enable|disable"
  if [[ ! -x /usr/local/bin/minio ]]; then
    install_go
    rm -rf "$src"
    git clone -q --depth 1 --branch "$MINIO_TAG" https://github.com/minio/minio.git "$src"
    (cd "$src" && CGO_ENABLED=0 go build -trimpath -o minio .)
    sudo install -m 0755 "$src/minio" /usr/local/bin/minio
  fi
  id minio-user >/dev/null 2>&1 || sudo useradd --system --no-create-home --shell /usr/sbin/nologin minio-user
  sudo install -d -o minio-user -g minio-user /var/lib/minio
  sudo tee /etc/systemd/system/minio.service >/dev/null <<UNIT
[Unit]
Description=MinIO (icbfs tests, ${MINIO_TAG})
Wants=network-online.target
After=network-online.target

[Service]
User=minio-user
Group=minio-user
Environment=MINIO_ROOT_USER=${MINIO_ACCESS_KEY}
Environment=MINIO_ROOT_PASSWORD=${MINIO_SECRET_KEY}
ExecStart=/usr/local/bin/minio server /var/lib/minio --address 0.0.0.0:9000 --console-address :9001
Restart=always
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT
  sudo systemctl daemon-reload
  if [[ $mode == enable ]]; then
    sudo systemctl enable --now minio
  else
    sudo systemctl disable --now minio 2>/dev/null || true
  fi
}

# clean_home: what no clone may share, then the checks that it is gone.
clean_home() {
  rm -rf "$HOME/.docker" "$HOME/.gitconfig" "$HOME/.config/git" "$HOME/.git-credentials" \
    "$HOME/.bash_history" "$HOME/.lesshst" "$HOME/.viminfo" "$HOME/.wget-hsts" \
    "$HOME/.python_history" "$HOME/.sudo_as_admin_successful" "$HOME/.config/go" "$HOME/.netrc"
  local extra
  extra=$(find "$HOME/.ssh" -type f ! -name authorized_keys 2>/dev/null || true)
  [[ -z $extra ]] || die "other files under ~/.ssh: $extra"
  extra=$(find "$HOME" -maxdepth 1 \( -name '.env' -o -name '.env.*' -o -name 'id_*' -o -name '*.pem' -o -name '*.key' -o -name '*.token' \) 2>/dev/null || true)
  [[ -z $extra ]] || die "secrets-looking files in ~: $extra"
  [[ ! -e /home/packer ]] || die "/home/packer exists"
  ! id ubuntu >/dev/null 2>&1 || die "the user ubuntu exists"
  sudo apt-get clean
}

# sent_dir: the folder this recipe was sent in (the logs of its runs are beside it).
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
  cd "$HOME" || die "cannot enter ~"
  rm -rf -- "$dir"
  echo "clean: removed $dir, the sent folder and its logs"
}

# sent_note: `all` ends with this; it leaves the folder so its own log can be read.
sent_note() {
  echo "all: done. $(sent_dir) and its logs are still here: run '${0##*/} clean' over ssh, not in tmux, to remove them."
}
