#!/bin/bash
# The harness for test/linux/xfstests-shorten.sh: a fake xfstests checkout
# (a git repository holding the three tests' lines the script edits, and a
# fake src/nametest), and each case checks the files it leaves.
#
#   test/linux/xfstests-shorten_test.sh
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
X="$T/xfstests-dev"
mkdir -p "$X/tests/generic" "$X/src"
printf 'seed=1\niterations=100000\nnum_filenames=100\n$here/src/nametest -l $sourcefile -s $seed -i $iterations -z\n' >"$X/tests/generic/007"
printf 'QA output created by 007\nupstream 100000\n' >"$X/tests/generic/007.out"
printf 'count=1000\nprocs=20\n' >"$X/tests/generic/013"
for s in 1024 2048 4096 65536; do
  echo "_test_block_boundaries $s fzero _filter_xfs_io_unique \$testfile"
done >"$X/tests/generic/008"
{ echo "QA output created by 008"; for s in 1024 2048 4096 65536; do printf 'zero 0, 1\nsection %s\n' "$s"; done; } >"$X/tests/generic/008.out"
# The fake nametest prints its arguments, the names file's first and last
# lines and how many it has, and whether it ran in an empty folder.
cat >"$X/src/nametest" <<'EOF'
#!/bin/bash
l=""; while [ $# -gt 0 ]; do [ "$1" = -l ] && l="$2"; shift; done
echo "nametest $(ls -A | wc -l) in cwd"
echo "names $(head -1 "$l") .. $(tail -1 "$l") ($(wc -l <"$l"))"
EOF
chmod +x "$X/src/nametest"
git -C "$X" init -q
git -C "$X" add -A
git -C "$X" -c user.name=t -c user.email=t@t commit -q -m upstream

fails=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; fails=$((fails+1)); }
run() {
  env -u XFSTESTS_007_ITERATIONS -u XFSTESTS_013_COUNT -u XFSTESTS_008_SIZES "$@" \
    bash "$HERE/xfstests-shorten.sh" "$X" >"$T/out" 2>"$T/err"
  rc=$?
}
g() { cat "$X/tests/generic/$1"; }

run
if [ $rc = 0 ] && grep -qx 'iterations=10000' "$X/tests/generic/007" &&
  [ "$(g 007.out)" = "$(printf 'QA output created by 007\nnametest 0 in cwd\nnames nametest.1 .. nametest.100 (100)')" ] &&
  grep -qx 'count=200' "$X/tests/generic/013" &&
  [ "$(g 008)" = '_test_block_boundaries 4096 fzero _filter_xfs_io_unique $testfile' ] &&
  [ "$(g 008.out)" = "$(printf 'QA output created by 008\nzero 0, 1\nsection 4096')" ]; then
  pass "defaults: 007 at 10000 iterations with its output made by nametest in an empty folder, 013 at count 200, 008 at 4096 only with its section"
else fail "defaults: rc=$rc $(cat "$T/err")"; fi

run XFSTESTS_007_ITERATIONS=30000 XFSTESTS_013_COUNT=100 XFSTESTS_008_SIZES="2048 65536"
if [ $rc = 0 ] && grep -qx 'iterations=30000' "$X/tests/generic/007" && ! grep -q 'iterations=10000' "$X/tests/generic/007" &&
  grep -qx 'count=100' "$X/tests/generic/013" &&
  [ "$(grep -c _test_block_boundaries "$X/tests/generic/008")" = 2 ] &&
  [ "$(g 008.out)" = "$(printf 'QA output created by 008\nzero 0, 1\nsection 2048\nzero 0, 1\nsection 65536')" ]; then
  pass "a second run with other values starts from the upstream files"
else fail "second run: rc=$rc $(cat "$T/err")"; fi

run XFSTESTS_007_ITERATIONS=100000 XFSTESTS_013_COUNT=1000 XFSTESTS_008_SIZES="1024 2048 4096 65536"
if [ $rc = 0 ] && [ -z "$(git -C "$X" status --porcelain)" ]; then
  pass "the upstream values leave the upstream files"
else fail "upstream values: rc=$rc $(git -C "$X" status --porcelain) $(cat "$T/err")"; fi

for bad in "XFSTESTS_008_SIZES=512" "XFSTESTS_008_SIZES=4096,65536" "XFSTESTS_007_ITERATIONS=0" "XFSTESTS_013_COUNT=many"; do
  run "$bad"
  if [ $rc != 0 ] && [ -s "$T/err" ] && [ -z "$(git -C "$X" status --porcelain)" ]; then
    pass "$bad is refused, with a message, before any change"
  else fail "$bad: rc=$rc $(git -C "$X" status --porcelain)"; fi
done

sed -i 's/^iterations=100000$/iterations=5/' "$X/tests/generic/007"
git -C "$X" -c user.name=t -c user.email=t@t commit -q -am "upstream changed"
run
if [ $rc != 0 ] && grep -q 'generic/007' "$T/err" && [ -z "$(git -C "$X" status --porcelain)" ]; then
  pass "an upstream 007 without iterations=100000 is refused, not edited"
else fail "changed upstream: rc=$rc $(cat "$T/err")"; fi

echo
if [ $fails = 0 ]; then echo "xfstests-shorten_test: all passed"; else echo "xfstests-shorten_test: $fails failed"; exit 1; fi
