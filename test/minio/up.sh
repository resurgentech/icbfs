#!/bin/bash
# Ready the MinIO guest and a bucket for a run by hand, and print the
# variables a run needs (lib.sh). Prefer with-minio.sh, which also
# guarantees teardown; if you use this, remove the bucket and the forward
# with down.sh, in the same shell, when you're done:
#
#   eval "$(test/minio/up.sh)"
#   ...
#   test/minio/down.sh
set -u
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
minio_up || exit 1
for v in ICBFS_MINIO_VM ICBFS_MINIO_FORWARD_PID ICBFS_MINIO_ENDPOINT ICBFS_MINIO_VM_ENDPOINT \
         ICBFS_MINIO_BUCKET ICBFS_MINIO_CREATED ICBFS_MINIO_ACCESS_KEY ICBFS_MINIO_SECRET_KEY; do
  printf 'export %s=%q\n' "$v" "${!v}"
done
