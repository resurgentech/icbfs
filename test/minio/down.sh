#!/bin/bash
# Delete the bucket up.sh made and stop its forward, from the variables
# up.sh printed (ICBFS_MINIO_BUCKET, ICBFS_MINIO_ENDPOINT,
# ICBFS_MINIO_FORWARD_PID). The MinIO guest stays (up.sh never asks for
# its deletion).
#
#   test/minio/down.sh
set -u
# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
minio_down
