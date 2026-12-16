# The userland xfstests runs in against icbfs (run-xfstests.sh): Ubuntu 24.04,
# whose coreutils are GNU's, as xfstests' expected output is. The kernel is
# the guest's. Built on the guest as icbfs-xfstests:<tag> (run-xfstests.sh's
# xfstests_image_tag; the fuse template builds it in advance, fuse.sh).
FROM ubuntu@sha256:71ce974fca8456629225ce15108a7d8907a5a24da3afc1d45936d043dbf0d8eb

ARG XFSTESTS_REV
ENV DEBIAN_FRONTEND=noninteractive
# xfstests' build and run dependencies (the list test/images/fuse.sh installs
# on the guest), fuse3, and what the tests call besides.
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends \
      acl attr autoconf automake bc ca-certificates dbench dump e2fsprogs fio fuse3 gawk gcc git indent \
      kmod libacl1-dev libaio-dev libcap-dev libcap2-bin libgdbm-compat-dev libgdbm-dev libtool \
      libtool-bin liburing-dev libuuid1 make perl pkg-config procps psmisc python3 quota sed sqlite3 sudo \
      util-linux uuid-dev uuid-runtime xfslibs-dev xfsprogs >/dev/null && \
    rm -rf /var/lib/apt/lists/*
RUN test -n "$XFSTESTS_REV" && \
    git clone -q https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git /xfstests && \
    git -C /xfstests checkout -q "$XFSTESTS_REV" && \
    make -C /xfstests -j"$(nproc)" >/dev/null
# The users and group xfstests' permission tests want.
RUN useradd -m fsgqa && useradd 123456-fsgqa && useradd fsgqa2 && \
    (getent group fsgqa >/dev/null || groupadd fsgqa)
WORKDIR /xfstests
