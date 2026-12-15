#!/bin/bash
# Shortens xfstests' three longest quick tests in a checkout on the test
# VM; run-xfstests.sh runs it there before each check. Against an object
# store each costs hours at upstream's size (2026-12: generic/007 4.3 h,
# 013 1.8 h, 008 1 h); shortened they check the same things, fewer times.
#
#   xfstests-shorten.sh <xfstests dir>
#
# An unset or empty setting is its default; the upstream value restores
# the test as upstream has it.
#
#   XFSTESTS_007_ITERATIONS  nametest's iterations in generic/007 (default
#                            10000; upstream 100000). The expected output
#                            holds the counts, so it is made again by the
#                            same nametest run in an empty folder on the
#                            VM's own disk.
#   XFSTESTS_013_COUNT       fsstress's operations a process in generic/013
#                            (default 200; upstream 1000). The expected
#                            output holds no count.
#   XFSTESTS_008_SIZES       the block sizes generic/008 runs, from 1024
#                            2048 4096 65536 (default 4096; upstream all
#                            four). The expected output keeps their sections.
#
# Each run starts from the checkout's own files (git checkout), so a value
# can go back up. A setting out of range, or an upstream test whose lines
# have moved on, is refused before anything changes.
set -euo pipefail
X="$(cd "${1:?usage: xfstests-shorten.sh <xfstests dir>}" && pwd)"
N007="${XFSTESTS_007_ITERATIONS:-10000}"
C013="${XFSTESTS_013_COUNT:-200}"
S008="${XFSTESTS_008_SIZES:-4096}"
UP008="1024 2048 4096 65536"
die() { echo "xfstests-shorten.sh: $*" >&2; exit 1; }

[[ $N007 =~ ^[1-9][0-9]*$ ]] || die "XFSTESTS_007_ITERATIONS=$N007 is not a count"
[[ $C013 =~ ^[1-9][0-9]*$ ]] || die "XFSTESTS_013_COUNT=$C013 is not a count"
for s in $S008; do
  case " $UP008 " in *" $s "*) ;; *) die "XFSTESTS_008_SIZES: $s is not one of $UP008" ;; esac
done

cd "$X"
FILES=(tests/generic/007 tests/generic/007.out tests/generic/008 tests/generic/008.out tests/generic/013)
git checkout -q -- "${FILES[@]}"
for l in iterations=100000 num_filenames=100 seed=1; do
  grep -qx "$l" tests/generic/007 || die "generic/007 has no line $l: upstream changed; look again"
done
grep -qx count=1000 tests/generic/013 || die "generic/013 has no line count=1000: upstream changed; look again"
[ "$(grep -o '^_test_block_boundaries [0-9]*' tests/generic/008 | cut -d' ' -f2 | xargs)" = "$UP008" ] &&
  [ "$(grep -cx 'zero 0, 1' tests/generic/008.out)" = 4 ] ||
  die "generic/008 is not four sections of $UP008: upstream changed; look again"

if [ "$N007" != 100000 ]; then
  sed -i "s/^iterations=100000\$/iterations=$N007/" tests/generic/007
  d="$(mktemp -d)"
  trap 'rm -rf "$d"' EXIT
  seq 1 100 | sed 's/^/nametest./' >"$d/names"
  mkdir "$d/run"
  { echo "QA output created by 007"; (cd "$d/run" && "$X/src/nametest" -l "$d/names" -s 1 -i "$N007" -z); } >"$d/out"
  cp "$d/out" tests/generic/007.out
fi

[ "$C013" = 1000 ] || sed -i "s/^count=1000\$/count=$C013/" tests/generic/013

if [ "$(xargs <<<"$S008")" != "$UP008" ]; then
  keep=""
  i=0
  for s in $UP008; do
    i=$((i + 1))
    case " $S008 " in
    *" $s "*) keep="$keep $i" ;;
    *) sed -i "/^_test_block_boundaries $s /d" tests/generic/008 ;;
    esac
  done
  awk -v keep="$keep " 'NR == 1 { print; next } $0 == "zero 0, 1" { sec++ } index(keep, " " sec " ") { print }' \
    tests/generic/008.out >tests/generic/008.out.new
  mv tests/generic/008.out.new tests/generic/008.out
fi
echo "xfstests shortened: generic/007 at $N007 iterations, 013 at count $C013, 008 at block sizes $(xargs <<<"$S008")" >&2
