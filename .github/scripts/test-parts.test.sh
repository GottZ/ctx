#!/usr/bin/env bash
# Checks test-parts.sh: that the parts share a shard's tests by their recorded
# seconds, that `go test` with their flags runs every test of a package once (a
# throwaway module), that `complete` fails on every way a test can be lost,
# that `budget` speaks up past half of the time and names the tests that grew,
# that it tells a slow runner from a package that grew, and near the -timeout
# speaks up on either, that `together` sees what looks like a slow runner in
# one part, that `record` writes what the next cut reads, that ci.yml has a row for
# every part and the job that checks them, and that the nightly run on the
# production image (production-image.sh) has both too. Runs in the lint job of
# ci.yml and locally:
#
#   bash .github/scripts/test-parts.test.sh
#
# Prints one line per case and "test-parts.test: N failed"; exits 1 when a
# case failed.
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT=${SCRIPT:-$HERE/test-parts.sh}
IMAGE=${IMAGE:-$HERE/production-image.sh}
CI_YML=${CI_YML:-$HERE/../workflows/ci.yml}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

failed=0 case_no=0 out="" rc=0
# The cases run on numbers of parts and a record of their own, so a new part or
# a new record does not touch them.
in_parts() { sed "s/^  \[handler\]=.*/  [handler]=$1/" "$SCRIPT"; } # <parts>
in_parts 2 >"$WORK/two.sh"
in_parts 3 >"$WORK/three.sh"
export RECORD="$WORK/seconds"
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

# Five tests: the one with the last name takes longer than the others
# together, and TestNew has no row, so it counts 1 s, as the row `*` says.
cat >"$RECORD" <<'TXT'
# head
handler * 1.000
handler TestMid 6.0
handler TestSmallA 2.0
handler TestSmallB 2.0
handler TestWorst 12.0
store TestMid 100.0
TXT
printf '%s\n' TestSmallA TestWorst TestMid TestNew TestSmallB BenchmarkX "ok  	example.com/x	0.1s" >"$WORK/five.log"
run flags handler-1 "$WORK/five.log"
check "the slowest test fills a part" says 0 "-run=^(TestWorst)\$"
run flags handler-2 "$WORK/five.log"
check "the others share the next part, a test without a row among them" says 0 "-run=^(TestMid|TestNew|TestSmallA|TestSmallB)\$"
check "a part says how much the record gives it" says 0 "handler-2 runs 4 of 5 tests, 11 s by the record"
run flags handler-3 "$WORK/five.log"
check "a part behind the last is refused" says 1 "handler has the parts 1 to 2"
run flags rest-1 "$WORK/five.log"
check "a shard that does not run in parts is refused" says 1 "shard rest does not run in parts"
echo TestOne >"$WORK/one.log"
run flags handler-2 "$WORK/one.log"
check "a part without a test is refused, not run as a whole" says 1 "no test for handler-2"
# Tests of one initial, as a new feature brings them: no part gets them all.
growth() {
  local i n
  for ((i = 1; i <= 90; i++)); do echo "TestSearchNew$i"; done >"$WORK/growth.log"
  for i in 1 2 3; do
    n=$(bash "$WORK/three.sh" flags "handler-$i" "$WORK/growth.log" 2>/dev/null | tr '|' '\n' | grep -c New)
    [ "$n" = 30 ] || { out="part $i has $n of 90 new tests"; return 1; }
  done
}
check "ninety new tests of one initial spread over the parts" growth
printf '# head\n' >"$RECORD"
run flags handler-1 "$WORK/growth.log"
check "without a record the parts are even by number" says 0 "handler-1 runs 45 of 90 tests"

# A shard of two packages that share a test name, with names outside ASCII, a
# subtest named like a test, a fuzz target, an example and a benchmark (listed,
# never run).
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
# parts <script> <n>: runs every part of the module as ci.yml runs a shard and
# leaves the lists where the complete job finds them.
parts() {
  local script=$1 i n=$2 d flag
  rm -rf "$WORK/lists"
  (cd "$WORK/mod" && go test -list . ./... >"$WORK/list.log") || return 1
  for ((i = 1; i <= n; i++)); do
    d="$WORK/lists/integration-tests-handler-$i"
    mkdir -p "$d"
    flag=$(bash "$script" flags "handler-$i" "$WORK/list.log" 2>/dev/null) || return 1
    (cd "$WORK/mod" && go test -v -count=1 "$flag" ./... >"$WORK/run.log" 2>&1) || {
      cat "$WORK/run.log"
      return 1
    }
    bash "$script" ran "$WORK/run.log" >"$d/ran.txt" && bash "$script" seconds "$WORK/run.log" >"$d/seconds.txt" &&
      bash "$script" listed "$WORK/list.log" >"$d/listed.txt" || return 1
    echo 1 >"$d/attempt.txt"
  done
}
two_parts() {
  parts "$WORK/two.sh" 2 || return 1
  run complete handler "$WORK/lists"
  says 0 "the 2 parts of handler ran every test of the shard exactly once" &&
    says 0 "handler-1 ran 5 of 10 tests in 0 s" && says 0 "handler-2 ran 5 of 10 tests in 0 s"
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
sed -i '/^TestZulu$/d' "$P-1/ran.txt"
run complete handler "$WORK/lists"
check "a listed test that no part ran is red and named" says 1 "in no part: TestZulu"
broken
sed -i '0,/^TestAlpha$/{/^TestAlpha$/d}' "$P-2/ran.txt"
run complete handler "$WORK/lists"
check "one of two tests of the same name missing is red" says 1 "in no part: TestAlpha"
broken
echo TestAlpha >>"$P-1/ran.txt"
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

# The time against the budget, from the log of a package that ran into its
# -timeout of 15 minutes: one test grew, one is new, one took its usual time.
cat >"$RECORD" <<'TXT'
# head
handler * 0.100
handler TestBig 10.0
handler TestMid 6.0
TXT
log_of() { # <the package's line>
  printf '%s\n' '=== RUN   TestBig' '--- PASS: TestBig (400.25s)' '    --- PASS: TestBig/sub (400.00s)' '--- PASS: TestNew (20.00s)' \
    '--- FAIL: TestMid (3.00s)' '--- PASS: TestMid (2.00s)' "$1" 'ok  	example.com/small	1.0s' 'FAIL	example.com/broken [build failed]' >"$WORK/budget.log"
}
log_of 'FAIL	example.com/handler	900.2s'
run seconds "$WORK/budget.log"
check "the seconds of a log are those of its top-level tests, two of one name together" test "$out" = "$(printf '%s\n' 'TestBig 400.25' 'TestMid 5.00' 'TestNew 20.00')"
run budget handler-2 15m "$WORK/budget.log"
check "past half of the budget there is an annotation, and no red" says 0 "::warning title=handler-2 is past half of its time budget::example.com/handler took 900 s of the 900 s of go test -timeout (100 %)"
check "it names the tests that are slower than recorded, the worst first" says 0 "Slower than recorded: TestBig 400 s (10 s recorded), TestNew 20 s (not recorded)."
OVER_BUDGET=error run budget handler-2 15m "$WORK/budget.log"
check "the nightly run is red then" says 1 "::error title=handler-2 is past half of its time budget::"
log_of 'ok  	example.com/handler	450.0s	coverage: 50.0% of statements'
OVER_BUDGET=error run budget handler-2 15m "$WORK/budget.log"
in_budget() { says 0 "handler-2: example.com/handler took 450 s of the 900 s" && ! says 0 "::"; }
check "up to half of it there is the number alone" in_budget
log_of 'ok  	example.com/handler	450.9s	coverage: 50.0% of statements'
run budget handler-2 15m "$WORK/budget.log"
check "a green package just past half of it is one too" says 0 "::warning title=handler-2 is past half of its time budget::example.com/handler took 451 s"
printf 'ok  	example.com/second	500.0s\n' >>"$WORK/budget.log"
run budget rest 15m "$WORK/budget.log"
unrecorded() { says 0 "::example.com/handler took 451 s" && says 0 "::example.com/second took 500 s" && ! says 0 "Slower than recorded"; }
check "a shard without a record says the time of each such package" unrecorded
run budget handler-2 15m "$WORK/none.log"
check "without a log there is nothing to add to the red step before" says 0 "no test ran"
run budget handler-2 1h "$WORK/budget.log"
check "a budget in another unit is refused" says 1 "want whole minutes"
# Every package has the -timeout to itself, so a part with several leaves the
# time of the longest, wherever in the log that is.
log_of "$(printf 'ok  \texample.com/first\t300.0s\nok  \texample.com/handler\t450.0s')"
run took 15m "$WORK/budget.log"
check "the time a part leaves is that of its longest package" says 0 "450.0 900"

# A slow runner or a package that grew. The part takes 360 s on a usual runner:
# five tests with a row, 340 s together, and 20 s for the rest. The slowest
# runner measured, in whichever shard, is 1.6 times the record, so 900 / 1.6 =
# 562 s is near.
cat >"$RECORD" <<'TXT'
# head
handler * 0.100
handler TestA 100.0
handler TestB 80.0
handler TestC 70.0
handler TestD 50.0
handler TestE 40.0
handler Slowest 1.20
store Slowest 1.60
TXT
part_at() { # <runner> <A> <B> <C> <D> <E> <a test without a row>: seconds on a usual runner
  local t=(TestA TestB TestC TestD TestE TestAdded)
  awk -v names="${t[*]}" -v f="$1" -v secs="${*:2}" 'BEGIN {
    n = split(names, t, " "); split(secs, s, " "); total = 20
    for (i = 1; i <= n; i++) { total += s[i]; if (s[i] > 0) printf "=== RUN   %s\n--- PASS: %s (%.2fs)\n", t[i], t[i], f * s[i] }
    printf "ok  \texample.com/handler\t%.3fs\n", f * total }' >"$WORK/budget.log"
}
grown="title=handler-2 is past half of its time budget::" near="title=handler-2 is near its time limit::"
nightly() { OVER_BUDGET=error run budget handler-2 15m "$WORK/budget.log"; }
only() { says 1 "::error $1" && [ "$(grep -c '^::' <<<"$out")" = 1 ]; } # one question is red, the other is not
part_at 1 100 80 70 50 40 0
nightly
usual() { says 0 "handler-2: example.com/handler took 360 s of the 900 s" && says 0 "a test took 1.00 times its recorded seconds on this runner (the median of 5 tests)" && ! says 0 "::"; }
check "a usual runner: the time, the speed of the runner and no annotation" usual
part_at 1.5 100 80 70 50 40 0
nightly
slow_runner() { says 0 "took 540 s of the 900 s of go test -timeout (60 %), 360 s without the speed of the runner" && says 0 "a test took 1.50 times" && ! says 0 "::"; }
check "the same tests on a runner 1.5 times as slow are past half and have not grown" slow_runner
part_at 1.6 100 80 70 50 40 0
nightly
check "on the slowest runner they come near the -timeout, and that is what is red" only "$near"
check "it says which runner makes that near" says 1 "The slowest runner measured takes 1.60 times the recorded seconds, so what takes 562 s on a usual one"
run budget handler-2 15m "$WORK/budget.log"
check "outside the nightly run that is a warning" says 0 "::warning $near"
part_at 1 100 80 70 50 40 120
nightly
check "a third more by a long test without a row, on a usual runner, is growth" only "$grown"
check "it names that test" says 1 "Slower than recorded: TestAdded 120 s (not recorded)."
part_at 1 220 80 70 50 40 0
nightly
check "a third more by one test with a row is growth: the factor does not follow it" only "$grown"
check "it names that test alone" says 1 "Slower than recorded: TestA 220 s (100 s recorded)."
part_at 0.7 100 80 70 50 40 120
nightly
fast_runner() { only "$grown" && says 1 "took 336 s of the 900 s of go test -timeout (37 %), 480 s without the speed of the runner"; }
check "a fast runner does not hide growth" fast_runner
part_at 1.5 220 80 70 50 40 0
nightly
both() { says 1 "::error $grown" && says 1 "::error $near"; }
check "grown and on a slow runner is both" both
check "on a slow runner it still names the test that grew, not all of them" says 1 "Slower than recorded: TestA 330 s (100 s recorded)."
part_at 1.5 100 80 0 0 0 0
sed -i 's/handler\t.*/handler\t540.0s/' "$WORK/budget.log"
nightly
no_measure() { only "$grown" && says 1 "too few tests with recorded seconds (2) to know the speed of this runner, the seconds count as they are" && ! says 1 "without the speed"; }
check "two tests with a row are no measure of the runner: nothing is taken out, and the log says so" no_measure

# Every test a third slower looks like a slow runner to each part, not to the
# parts together.
whole() { # <runner of part 1> <of part 2> <growth of every test>
  local i
  rm -rf "$WORK/lists"
  for i in 1 2; do
    part_at "$(awk -v f="${!i}" -v g="$3" 'BEGIN { print f * g }')" 100 80 70 50 40 0
    mkdir -p "$WORK/lists/integration-tests-handler-$i"
    run budget "handler-$i" 15m "$WORK/budget.log"
    seen+=$(grep -c '^::' <<<"$out")
    run took 15m "$WORK/budget.log"
    echo "$out" >"$WORK/lists/integration-tests-handler-$i/took.txt"
  done
  OVER_BUDGET=${4:-error} run together "$WORK/lists"
}
seen=""
whole 1 1 1.333
all_grew() { [ "$seen" = 00 ] && says 1 "::error title=handler is past half of its time budget in all its parts::its 2 parts took 960 s of the 1800 s they have together (53 %)"; }
check "every test a third slower: no part can tell, the parts together are red" all_grew
whole 1 1 1.333 warning
check "outside the nightly run that is a warning too" says 0 "::warning title=handler is past half of its time budget in all its parts::"
whole 1.5 0.9 1
one_slow_part() { says 0 "handler: its 2 parts took 864 s of the 1800 s they have together (48 %)" && ! says 0 "::"; }
check "one slow runner is one slow part, and the parts together are green" one_slow_part
rm "$WORK/lists/integration-tests-handler-2/took.txt"
OVER_BUDGET=error run together "$WORK/lists"
check "without the time of a part there is nothing to say of them together" says 0 "handler: the time of 1 of its 2 parts, nothing to say of them together"
OVER_BUDGET=error run together "$WORK/none"
check "without any part there is nothing to add to the red step before" says 0 "no part left its time"
printf '# head\n' >"$RECORD"

# The record: the median of the runs, a row for each test slower than the
# average, the others in the row `*`; a run that lacks a part does not count,
# and a shard without a run keeps its rows.
ran_as() { # <run> <part> <seconds of TestBig> <of TestMid>
  mkdir -p "$WORK/runs/$1/integration-tests-handler-$2"
  printf '%s\n' TestBig TestMid TestNew >"$WORK/runs/$1/integration-tests-handler-$2/listed.txt"
  printf '%s\n' "TestBig $3" "TestMid $4" >"$WORK/runs/$1/integration-tests-handler-$2/seconds.txt"
}
big=(0 9.00 10.00 50.00)
for i in 1 2 3; do
  ran_as "$i" 1 "${big[i]}" 1.00
  mkdir -p "$WORK/runs/$i/integration-tests-handler-2"
  cp "$WORK/runs/$i/integration-tests-handler-1/listed.txt" "$WORK/runs/$i/integration-tests-handler-2/"
  echo "TestNew 0.50" >"$WORK/runs/$i/integration-tests-handler-2/seconds.txt"
done
ran_as 4 1 1000.00 1.00
printf 'store * 2.000\nstore TestKept 7.0\n' >>"$RECORD"
run record "$WORK"/runs/[1-4]
check "a run without one of the parts does not count" says 0 "runs/4: not every test of handler has its seconds"
check "the record is the median of the runs, and a shard without one keeps its rows" \
  diff "$RECORD" <(printf '%s\n' '# head' 'handler * 0.750' 'handler TestBig 10.0' 'store * 2.000' 'store TestKept 7.0')
# The slowest runner of the runs: the second took twice the median. A test that
# skipped there and one without a row say nothing.
printf '# head\n' >"$RECORD"
speed_of() { # <run> <A> <B> <C> <D> <a test without a row>
  local d=$WORK/speeds/$1/integration-tests-handler i
  mkdir -p "$d-1" "$d-2"
  printf 'TestA %s\nTestB %s\nTestC %s\nTestD %s\n' "${@:2:4}" >"$d-1/seconds.txt"
  printf 'TestTiny %s\nTestTiny2 1.00\n' "$6" >"$d-2/seconds.txt"
  for i in 1 2; do printf '%s\n' TestA TestB TestC TestD TestTiny TestTiny2 >"$d-$i/listed.txt"; done
}
speed_of 1 10.00 10.00 10.00 10.00 1.00
speed_of 2 18.00 20.00 22.00 0.00 1.00
speed_of 3 8.00 8.00 8.00 8.00 50.00
run record "$WORK"/speeds/[1-3]
check "the record has the slowest runner of the runs" \
  diff "$RECORD" <(printf '%s\n' '# head' 'handler * 1.000' 'handler TestA 10.0' 'handler TestB 10.0' 'handler TestC 10.0' 'handler TestD 8.0' 'handler Slowest 2.00')
# One run is one runner, and against its own seconds that is 1.00.
run record "$WORK"/speeds/1
check "a record from faster runners keeps the slowest one measured before" \
  diff "$RECORD" <(printf '%s\n' '# head' 'handler * 1.000' 'handler TestA 10.0' 'handler TestB 10.0' 'handler TestC 10.0' 'handler TestD 10.0' 'handler Slowest 2.00')
printf '%s\n' '# head' 'handler Slowest 1.50' 'store * 2.000' 'store Slowest 3.00' >"$RECORD"
run record "$WORK"/speeds/[1-3]
slower_than_before() { [ "$(grep Slowest "$RECORD")" = "$(printf '%s\n' 'handler Slowest 2.00' 'store Slowest 3.00')" ]; }
check "a slower one than before takes its place, in the row of its own shard" slower_than_before
unset RECORD

# The production image, on numbers of parts of its own: the rows of its matrix,
# and every way one of its parts can lose a test, a JIT test above all: it runs
# in no other job.
sed '/^declare -A PARTS=(/,/^)/c\declare -A PARTS=([handler]=9 [production-store]=3 [production-events]=2)' "$SCRIPT" >"$WORK/image-parts.sh"
image() { out=$(TEST_PARTS=${PARTS_SCRIPT:-$WORK/image-parts.sh} bash "$IMAGE" "$@" 2>&1) && rc=0 || rc=$?; }
image_matrix() {
  image matrix
  [ "$rc" = 0 ] || return 1
  out=$(jq -r '.include[] | select(.shard | test("^(store|handler|events)")) | "\(.shard) \(.part)"' <<<"$out" | paste -sd ' ' -)
  [ "$out" = "store-1 true store-2 true store-3 true handler false events-1 true events-2 true" ]
}
check "production image: a job for every part, one for a shard without parts" image_matrix
sed 's/\[production-events\]/[production-event]/' "$WORK/image-parts.sh" >"$WORK/no-shard.sh"
PARTS_SCRIPT="$WORK/no-shard.sh" image matrix
check "production image: parts of a shard it does not have are refused" says 1 "production-event has parts in test-parts.sh, but there is no shard event"
image packages stores-1
check "production image: a part of a shard it does not have is refused" says 1 "unknown shard stores-1"

jit=(TestMigration177_JitOfAFirstCallDoesNotStick TestTransitionTablePlansDoNotKeepJit TestMigration180ReplansABackendThatKeptJit)
printf '%s\n' "=== RUN   ${jit[0]}" "--- PASS: ${jit[0]} (2.80s)" >"$WORK/jit.log"
image jit-tests store-1 "$WORK/jit.log"
jit_of_a_part() { says 0 "ran: ${jit[0]}" && says 0 "not in store-1: ${jit[1]}"; }
check "production image: a part names the JIT tests it ran, and those it did not" jit_of_a_part
echo "--- SKIP: ${jit[1]} (0.00s)" >>"$WORK/jit.log"
image jit-tests store-1 "$WORK/jit.log"
check "production image: a JIT test that a part skipped is red" says 1 "::error::${jit[1]} skipped"
printf '%s\n' '=== RUN   TestNewJit' '    new_test.go:1: the server has no JIT (pg_jit_available() is false)' '--- SKIP: TestNewJit (0.00s)' >"$WORK/skip.log"
image jit-tests events-1 "$WORK/skip.log"
check "production image: any test that skipped for want of JIT is red" says 1 "a test skipped for want of JIT"
sed 's/ \[production-store\]=3//' "$WORK/image-parts.sh" >"$WORK/store-whole.sh"
PARTS_SCRIPT="$WORK/store-whole.sh" image jit-tests store "$WORK/jit.log"
check "production image: of the whole shard each JIT test has to run" says 1 "::error::${jit[2]} did not run"

I=$WORK/image/integration-tests-production
image_lists() { # every part of both shards ran its tests
  local shard i d
  rm -rf "$WORK/image"
  for i in 1 2 3; do
    mkdir -p "$I-store-$i"
    printf '%s\n' "${jit[i - 1]}" "TestStore$i" >"$I-store-$i/ran.txt"
  done
  for i in 1 2; do
    mkdir -p "$I-events-$i"
    echo "TestEvents$i" >"$I-events-$i/ran.txt"
  done
  for d in "$I"-*; do
    shard=${d%-*}
    cat "$shard"-*/ran.txt >"$d/listed.txt"
    sed 's/$/ 1.00/' "$d/ran.txt" >"$d/seconds.txt"
    echo 1 >"$d/attempt.txt"
  done
}
image_lists
image complete "$WORK/image"
image_whole() { says 0 "the 3 parts of production-store ran every test" && says 0 "the 2 parts of production-events ran every test"; }
check "production image: every shard in parts is checked" image_whole
sed -i '/^TestEvents2$/d' "$I-events-2/ran.txt"
echo TestOther >>"$I-events-2/ran.txt"
image complete "$WORK/image"
check "production image: a test in no part is red and named" says 1 "in no part: TestEvents2"
image_lists
rm -r "$I-store-1"
image complete "$WORK/image"
red_and_goes_on() {
  says 1 "part production-store-1 left no list" && says 1 "the 2 parts of production-events ran every test" &&
    ! grep -qF "ran in no part of" <<<"$out" # the JIT test of the missing part was not renamed
}
check "production image: a part without its lists is red, and the other shards are checked" red_and_goes_on
image_lists
sed -i "s/^${jit[1]}$/TestRenamed/" "$I"-store-*/{ran,listed}.txt
image complete "$WORK/image"
check "production image: a JIT test that was renamed is red" says 1 "::error::${jit[1]} ran in no part of store"
PARTS_SCRIPT="$WORK/none.sh" image complete "$WORK/image"
check "production image: without the numbers of parts it is red, not empty and green" test "$rc" != 0

# ci.yml: a row in integration-tests for every part of every shard, and a row
# for the shard in integration-tests-complete; the jobs of the production image
# take theirs from the script. And the record that is in the repository has
# rows for each of the shards and for no other.
job() { awk -v j="  $1:" '$0 == j { on = 1; next } on && /^  [A-Za-z_][A-Za-z0-9_-]*:$/ { exit } on' "$CI_YML"; }
all_shards=$(bash "$SCRIPT" parts)
shards=$(grep -v '^production-' <<<"$all_shards")
rows_match_the_parts() {
  local shard n i want="" have
  while read -r shard n; do
    for ((i = 1; i <= n; i++)); do want+="$shard-$i "; done
    out="no row for $shard in integration-tests-complete"
    job integration-tests-complete | grep -qE "^ +shard: \[(.*, )?$shard(, .*)?\]$" || return 1
  done <<<"$shards"
  have=$(job integration-tests | awk '$1 == "-" && $2 == "shard:" { s = $3 } $1 == "part:" && $2 == "true" { printf "%s ", s }')
  out="ci.yml has the parts: $have— the script: $want"
  [ -n "$shards" ] && [ "$(tr ' ' '\n' <<<"$have" | sort)" = "$(tr ' ' '\n' <<<"$want" | sort)" ]
}
check "ci.yml runs every part and checks the shard" rows_match_the_parts
rest_leaves_out_the_rows() {
  out=$(diff <(job integration-tests | sed -n 's/^ *packages: "\(.*\)"$/\1/p' | tr ' ' '\n' | sed -n 's#^\./\(.*\)/\.\.\.$#\1#p' | sort -u) \
    <(job integration-tests | sed -n "s#.*grep -vE '/(\(.*\))(/|[$])'.*#\1#p" | tr '|' '\n' | sort))
}
check "ci.yml: rest leaves out what the other rows name, and nothing else" rest_leaves_out_the_rows
image_rows_match_the_parts() {
  local want run whole line
  want=$(sed -n 's/^production-//p' <<<"$all_shards" | while read -r shard n; do seq -f "$shard-%.0f" 1 "$n"; done | sort)
  out="production-image.sh and test-parts.sh do not have the same parts"
  [ -n "$want" ] && [ "$(bash "$IMAGE" matrix | jq -r '.include[] | select(.part) | .shard' | sort)" = "$want" ] || return 1
  run=$(job integration-production-image-shards; job integration-production-image)
  whole=$(job integration-production-image-complete)
  while read -r line; do
    out="integration-production-image has no line: $line"
    grep -qF -- "$line" <<<"$run" || return 1
  done <<'YML'
MATRIX=$(bash .github/scripts/production-image.sh matrix)
matrix: ${{ fromJSON(needs.integration-production-image-shards.outputs.matrix) }}
PART: ${{ matrix.part && format('production-{0}', matrix.shard) || '' }}
-timeout="$PKG_TIMEOUT" "${part_flags[@]}" "${packages[@]}"
production-image.sh jit-tests "$SHARD" "$RUNNER_TEMP/go-test.log"
name: integration-tests-production-${{ matrix.shard }}
YML
  while read -r line; do
    out="integration-production-image-complete has no line: $line"
    grep -qF -- "$line" <<<"$whole" || return 1
  done <<'YML'
pattern: integration-tests-production-*
PARTS_RESULT: ${{ needs.integration-production-image.result }}
production-image.sh complete "$RUNNER_TEMP/parts"
YML
}
check "the nightly run on the production image runs every part and checks the shards" image_rows_match_the_parts
every_job_says_its_time() {
  local name
  for name in integration-tests: integration-production-image:production-; do
    out=$(job "${name%:*}" | grep -A6 'name: The time against the package budget')
    grep -qF "if: \${{ !cancelled() && steps.tests.outcome != 'skipped' }}" <<<"$out" &&
      grep -qF "OVER_BUDGET: \${{ github.event_name == 'schedule' && 'error' || 'warning' }}" <<<"$out" &&
      grep -qF "test-parts.sh budget \"${name#*:}\${{ matrix.shard }}\" \"\${{ matrix.pkg_timeout }}\"" <<<"$out" || return 1
  done
}
check "every integration job ends with its time, red in the nightly run alone" every_job_says_its_time
parts_leave_their_time() {
  local name
  for name in integration-tests integration-production-image; do
    out=$(job "$name" | grep -A12 'name: List the tests of the part')
    grep -qF "test-parts.sh took \"\${{ matrix.pkg_timeout }}\" \"\$RUNNER_TEMP/go-test.log\" > \"\$lists/took.txt\"" <<<"$out" || return 1
    out=$(job "$name-complete" | grep -A5 'name: The time of the parts together against their budgets')
    grep -qF "if: \${{ !cancelled() }}" <<<"$out" &&
      grep -qF "OVER_BUDGET: \${{ github.event_name == 'schedule' && 'error' || 'warning' }}" <<<"$out" &&
      grep -qF "test-parts.sh together \"\$RUNNER_TEMP/parts\"" <<<"$out" || return 1
  done
}
check "every part leaves its time, and the jobs behind them add it up" parts_leave_their_time
recorded_shards() {
  out=$(diff <(awk '!/^#/ && NF == 3 && $2 == "*" { print $1 }' "$HERE/test-parts.seconds" | sort) <(cut -d' ' -f1 <<<"$all_shards" | sort)) &&
    out=$(awk '!/^#/ && !(NF == 3 && $2 ~ /^([A-Z]|\*$)/ && $3 ~ /^[0-9]+\.[0-9]+$/)' "$HERE/test-parts.seconds") && [ -z "$out" ]
}
check "the record has every shard, and no other" recorded_shards
knows_the_runners() { out=$(awk '$2 == "Slowest" && $3 > 1' "$HERE/test-parts.seconds") && [ -n "$out" ]; }
check "the record knows how slow a runner gets" knows_the_runners

echo "test-parts.test: $failed failed"
[ "$failed" = 0 ]
