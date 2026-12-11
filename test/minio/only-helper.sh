#!/bin/bash
# TM-16: one way to start MinIO. Fails, naming each file, if a Go file
# under the module directory outside internal/testutil/miniotest imports
# anything containing "testcontainers".
#
#   test/minio/only-helper.sh <module directory>
set -uo pipefail
DIR="${1:?usage: only-helper.sh <module directory>}"
[ -d "$DIR" ] || {
  echo "only-helper: $DIR is not a directory" >&2
  exit 2
}
bad=0
while IFS= read -r -d '' f; do
  # An import is a quoted path on an import line, or on a line inside an
  # import ( ... ) group.
  if awk '
    /^[[:space:]]*import[[:space:]]*\(/ { grp = 1; next }
    grp && /^[[:space:]]*\)/ { grp = 0; next }
    grp && /"[^"]*testcontainers[^"]*"/ { found = 1 }
    /^[[:space:]]*import[[:space:]]+([A-Za-z_.][A-Za-z0-9_]*[[:space:]]+)?"[^"]*testcontainers[^"]*"/ { found = 1 }
    END { exit found ? 0 : 1 }
  ' "$f"; then
    echo "only-helper: $f imports testcontainers; only internal/testutil/miniotest may" >&2
    bad=1
  fi
done < <(find "$DIR" -name '*.go' -not -path '*/internal/testutil/miniotest/*' -print0)
exit "$bad"
