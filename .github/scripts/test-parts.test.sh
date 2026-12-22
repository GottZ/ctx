#!/usr/bin/env bash
# Checks test-parts.sh: the flags of the parts, that `go test` with them runs
# every test of a package once (a throwaway module, its test names chosen to
# lie on both sides of the cut and outside its alphabet), that `complete`
# fails on every way a test can be lost, and that ci.yml has a row for every
# part and the job that checks them. Runs in the lint job of ci.yml and locally:
#
#   bash .github/scripts/test-parts.test.sh
#
# Prints one line per case and "test-parts.test: N failed"; exits 1 when a
# case failed.
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT=${SCRIPT:-$HERE/test-parts.sh}
CI_YML=${CI_YML:-$HERE/../workflows/ci.yml}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

failed=0 case_no=0 out="" rc=0
# The cases run on cuts of their own, so moving the real cut does not touch
# them: cut_as writes the script with the patterns given for handler.
cut_as() { sed "s/^  \[handler\]=.*/  [handler]='$1'/" "$SCRIPT"; } # <patterns>
cut_as '^Test[A-F]' >"$WORK/two.sh"
cut_as '^TestA ^Test[A-F]' >"$WORK/three.sh"
run() { out=$(bash "$WORK/two.sh" "$@" 2>&1) && rc=0 || rc=$?; }
check() { # name function [args]
  local name=$1
  shift
  case_no=$((case_no + 1))
  if "$@"; then
    echo "ok   $case_no $name"
  else
    echo "FAIL $case_no $name"
    printf '     rc=%s out: %s\n' "$rc" "$out"
    failed=$((failed + 1))
  fi
}
says() { [ "$rc" = "$1" ] && grep -qF -- "$2" <<<"$out"; } # <rc> <text>

export GITHUB_RUN_ATTEMPT=1 PARTS_RESULT=success

run flags handler-1
check "the first part runs its pattern" says 0 "-run=^Test[A-F]"
run flags handler-2
check "the last part runs what the pattern leaves" says 0 "-skip=^Test[A-F]"
run flags handler-3
check "a part behind the last is refused" says 1 "handler has the parts 1 to 2"
run flags oai-1
check "a shard without a cut is refused" says 1 "shard oai is not cut into parts"

# The rule for more than two parts: part 2 skips part 1,
# part 3 skips both.
three() {
  [ "$(bash "$WORK/three.sh" flags handler-1)" = "-run=^TestA" ] &&
    [ "$(bash "$WORK/three.sh" flags handler-2)" = "-run=^Test[A-F] -skip=^TestA" ] &&
    [ "$(bash "$WORK/three.sh" flags handler-3)" = "-skip=^TestA|^Test[A-F]" ]
}
check "three parts skip what the parts before them run" three

# A shard of two packages that share a test name, with names no letter range
# covers, a fuzz target, an example and a benchmark (listed, never run).
mkdir -p "$WORK/mod/sub"
printf 'module example.com/parts\n\ngo 1.24\n' >"$WORK/mod/go.mod"
cat >"$WORK/mod/a_test.go" <<'GO'
package parts

import (
	"fmt"
	"testing"
)

func TestAlpha(t *testing.T)  { t.Run("TestSub", func(*testing.T) {}) }
func TestFoo(t *testing.T)    {}
func TestGamma(t *testing.T)  { t.Run("TestAlpha", func(*testing.T) {}) }
func Test_lower(t *testing.T) {}
func TestÄrger(t *testing.T)  {}
func Test1st(t *testing.T)    {}
func FuzzAll(f *testing.F)    { f.Add(1); f.Fuzz(func(*testing.T, int) {}) }
func BenchmarkAll(b *testing.B) {}
func Example()                { fmt.Println("x") /* Output: x */ }
GO
cat >"$WORK/mod/sub/b_test.go" <<'GO'
package sub

import "testing"

func TestAlpha(t *testing.T) {}
func TestZulu(t *testing.T)  {}
GO
# parts <cut script>: runs every part of the module as ci.yml runs a shard and
# leaves the lists where the complete job finds them.
parts() {
  local script=$1 i n=$2 d
  local -a flags
  rm -rf "$WORK/lists"
  for ((i = 1; i <= n; i++)); do
    d="$WORK/lists/integration-tests-handler-$i"
    mkdir -p "$d"
    read -r -a flags <<<"$(bash "$script" flags "handler-$i")"
    (cd "$WORK/mod" && go test -v -count=1 "${flags[@]}" ./... >"$WORK/run.log" 2>&1 && go test -list . ./... >"$WORK/list.log") || {
      cat "$WORK/run.log"
      return 1
    }
    bash "$script" ran "$WORK/run.log" >"$d/ran.txt" && bash "$script" listed "$WORK/list.log" >"$d/listed.txt" || return 1
    echo 1 >"$d/attempt.txt"
  done
}
two_parts() {
  parts "$WORK/two.sh" 2 || return 1
  run complete handler "$WORK/lists"
  says 0 "the 2 parts of handler ran every test of the shard exactly once" &&
    says 0 "handler-1 ran 3 of 10 tests" && says 0 "handler-2 ran 7 of 10 tests"
}
check "two parts of a real go test run every test once" two_parts
cp -r "$WORK/lists" "$WORK/good"
three_parts() {
  parts "$WORK/three.sh" 3 || return 1
  out=$(bash "$WORK/three.sh" complete handler "$WORK/lists" 2>&1) && rc=0 || rc=$?
  says 0 "the 3 parts of handler ran every test of the shard exactly once"
}
check "three parts of a real go test run every test once" three_parts

broken() { rm -rf "$WORK/lists"; cp -r "$WORK/good" "$WORK/lists"; } # a fresh copy to break
P=$WORK/lists/integration-tests-handler
broken
sed -i '/^TestZulu$/d' "$P-2/ran.txt"
run complete handler "$WORK/lists"
check "a listed test that no part ran is red and named" says 1 "in no part: TestZulu"
broken
sed -i '0,/^TestAlpha$/{/^TestAlpha$/d}' "$P-1/ran.txt"
run complete handler "$WORK/lists"
check "one of two tests of the same name missing is red" says 1 "in no part: TestAlpha"
broken
echo TestAlpha >>"$P-2/ran.txt"
run complete handler "$WORK/lists"
check "a test that two parts ran is red and named" says 1 "more often than listed: TestAlpha"
broken
rm -r "$P-2"
run complete handler "$WORK/lists"
check "a part without its lists (red, or no such row) is red" says 1 "part handler-2 left no list"
rm -rf "$WORK/lists"
run complete handler "$WORK/lists"
check "no part at all is red" says 1 "part handler-1 left no list"

# Re-runs: part 1 kept the lists of attempt 1, part 2 ran again.
broken
echo 2 >"$P-2/attempt.txt"
GITHUB_RUN_ATTEMPT=2 run complete handler "$WORK/lists"
check "a part that was green and did not run again counts" says 0 "ran every test of the shard exactly once"
GITHUB_RUN_ATTEMPT=2 PARTS_RESULT=failure run complete handler "$WORK/lists"
check "an old list counts for nothing while a shard is red" says 1 "the lists of handler-1 are from attempt 1"
broken
PARTS_RESULT=failure run complete handler "$WORK/lists"
check "a red shard elsewhere leaves a shard green whose parts ran in this attempt" says 0 "ran every test of the shard exactly once"

echo "ok  	example.com/parts	0.1s" >"$WORK/quiet.log"
run ran "$WORK/quiet.log"
check "a log without -v is no list of tests" says 1 "no test ran in"

# ci.yml: a row in integration-tests for every part of every cut shard, and a
# row for the shard in integration-tests-complete.
job() { awk -v j="  $1:" '$0 == j { on = 1; next } on && /^  [A-Za-z_][A-Za-z0-9_-]*:$/ { exit } on' "$CI_YML"; }
rows_match_the_cut() {
  local shard part i want="" have
  while read -r shard; do
    i=1
    while part="$shard-$i" && bash "$SCRIPT" flags "$part" >/dev/null 2>&1; do
      want+="$part "
      i=$((i + 1))
    done
    out="no row for $shard in integration-tests-complete"
    job integration-tests-complete | grep -qE "^ +shard: \[(.*, )?$shard(, .*)?\]$" || return 1
  done < <(sed -n "s/^  \[\([a-z]*\)\]='.*/\1/p" "$SCRIPT")
  have=$(job integration-tests | awk '$1 == "-" && $2 == "shard:" { s = $3 } $1 == "part:" && $2 == "true" { printf "%s ", s }')
  out="ci.yml has the parts: $have— the cut: $want"
  [ -n "$want" ] && [ "$(tr ' ' '\n' <<<"$have" | sort)" = "$(tr ' ' '\n' <<<"$want" | sort)" ]
}
check "ci.yml runs every part of the cut and checks the shard" rows_match_the_cut

echo "test-parts.test: $failed failed"
[ "$failed" = 0 ]
