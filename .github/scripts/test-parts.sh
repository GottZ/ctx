#!/usr/bin/env bash
# The integration shards of ci.yml whose tests run in parts: one job, and so
# one runner and one package budget (go test -timeout), per part. A shard
# `guard` in two parts has the jobs guard-1 and guard-2 (job
# integration-tests) and the job guard (integration-tests-complete), which is
# green when both parts are and every test of the shard ran once. The nightly
# run on the production image has its shards in parts here too
# (production-store and so on); production-image.sh makes their jobs.
#
#   bash .github/scripts/test-parts.sh parts
#       the shards in parts and how many each has, one per line
#   bash .github/scripts/test-parts.sh flags <part> <list.log>
#       the go test flag that runs a part (guard-1) of the tests that
#       `go test -list .` lists
#   bash .github/scripts/test-parts.sh ran <go-test.log>
#       the top-level tests a `go test -v` log shows, one per line
#   bash .github/scripts/test-parts.sh seconds <go-test.log>
#       the same tests with their seconds
#   bash .github/scripts/test-parts.sh listed <list.log>
#       the tests of a `go test -list .` output that a test run executes
#   bash .github/scripts/test-parts.sh complete <shard> <dir>
#       fails unless <dir> holds the lists of every part (<dir>/<artifact of
#       the part>/{ran,listed,attempt}.txt) and the parts together ran every
#       listed test exactly once
#   bash .github/scripts/test-parts.sh budget <shard or part> <-timeout> <go-test.log>
#       says how much of its -timeout each package took, and how fast the runner
#       was against the record. An annotation when a package has grown past half
#       of it, measured without the speed of the runner, with the tests that are
#       slower than recorded; another one when this run came near the -timeout.
#       With OVER_BUDGET=error it fails then (the nightly run, ci.yml)
#   bash .github/scripts/test-parts.sh took <-timeout> <go-test.log>
#       the seconds of the longest package of a log and its budget
#   bash .github/scripts/test-parts.sh together <dir>
#       the same for a shard as a whole, from the took.txt of its parts: an
#       annotation when they took more than half of their budgets together, and
#       with OVER_BUDGET=error it fails then
#   bash .github/scripts/test-parts.sh record <dir>...
#       writes test-parts.seconds from runs of ci.yml, one directory per run
#       with the artifacts integration-tests-* somewhere below it
#       (docs/development.md)
#
# Inputs of `complete` (env): GITHUB_RUN_ATTEMPT, and PARTS_RESULT, the result
# of the job integration-tests in this attempt.
#
# Checked by .github/scripts/test-parts.test.sh (lint job).
set -euo pipefail

# The shards in parts, and in how many. One more part is one more here plus its
# row in the matrix.
#
# Which test runs in which part follows from its seconds in test-parts.seconds:
# the slowest first, each into the part with the least so far. A test the file
# does not name counts as much as the average of those it does not name. So
# every part grows with the package, wherever in the alphabet its new tests
# are. The parts were ranges of names before, and in two days one of the three
# of store went from 289 s to 533 s while the others stood still (2026-12-24).
#
# Every part computes the same cut: from the same commit's file and the same
# list. A cut by an old file is uneven, never wrong: what the parts ran is
# compared with the list (complete).
declare -A PARTS=(
  [handler]=3
  # Five since 2026-12-31: with the record written anew, four parts are about
  # 300 s each, and 1.5 times that is past half of the 15m.
  [store]=5
  [guard]=2
  [events]=2
  [oai]=2
  # The nightly run on the production image (production-image.sh), with rows of
  # their own: two tests that skip on the CI image took 134 of the 1303 s of
  # store there on 2026-12-24. So many parts that one takes about a third of
  # its 20m on a slow runner: the same 884 tests of store took 861, 1225 and
  # 1568 s in the nights of 2026-12-23 to 25.
  [production-store]=5
  [production-handler]=2
  [production-guard]=2
  [production-events]=2
)
RECORD=${RECORD:-${BASH_SOURCE[0]%.sh}.seconds}

fail() {
  echo "::error::test-parts: $*" >&2
  exit 1
}

# parts_of prints the number of parts of a shard.
parts_of() {
  [ -n "${PARTS[$1]:-}" ] || fail "shard $1 does not run in parts (those that do: ${!PARTS[*]})"
  echo "${PARTS[$1]}"
}

# assign prints "<part> <seconds> <test>" for every name of a listing.
assign() { # <shard> <list.log>
  local n names
  n=$(parts_of "$1")
  names=$(cmd_listed "$2")
  LC_ALL=C sort -u <<<"$names" | awk -v shard="$1" '
      from == "record" { if ($1 == shard) seconds[$2] = $3; next }
      !("*" in seconds) { seconds["*"] = 1 } # nothing recorded: even by number
      { printf "%.3f %s\n", ($1 in seconds) ? seconds[$1] : seconds["*"], $1 }' from=record "$RECORD" from=list - |
    LC_ALL=C sort -k1,1gr -k2,2 | awk -v n="$n" '
      { p = 1; for (i = 2; i <= n; i++) if (sum[i] < sum[p]) p = i
        sum[p] += $1; print p, $1, $2 }'
}

cmd_parts() {
  local shard
  for shard in "${!PARTS[@]}"; do echo "$shard ${PARTS[$shard]}"; done | LC_ALL=C sort
}

cmd_flags() {
  local part=${1:?part} list=${2:?go test -list output} shard n i all tests
  shard=${part%-*} i=${part##*-}
  n=$(parts_of "$shard")
  [[ "$i" =~ ^[1-9][0-9]*$ ]] && [ "$i" -le "$n" ] || fail "no part $part: $shard has the parts 1 to $n"
  all=$(assign "$shard" "$list")
  tests=$(awk -v i="$i" '$1 == i { print $3 }' <<<"$all" | LC_ALL=C sort | paste -sd '|' -)
  [ -n "$tests" ] || fail "no test for $part: $shard has fewer tests than parts"
  awk -v i="$i" -v part="$part" '$1 == i { n++; s += $2 }
    END { printf "%s runs %d of %d tests, %.0f s by the record\n", part, n, NR, s }' <<<"$all" >&2
  echo "-run=^($tests)\$"
}

cmd_ran() {
  local names
  names=$(awk '$1 == "===" && $2 == "RUN" && $3 !~ /\// { print $3 }' "${1:?go test log}")
  [ -n "$names" ] || fail "no test ran in $1 (not a go test -v log?)"
  echo "$names"
}

# The line of a subtest is indented. Two packages of a shard may each have a
# test of the same name; they run in the same part, so their seconds add up.
cmd_seconds() {
  awk '/^--- (PASS|FAIL|SKIP): / { s = $4; gsub(/[()s]/, "", s); sum[$3] += s }
    END { for (t in sum) printf "%s %.2f\n", t, sum[t] }' "${1:?go test log}" | LC_ALL=C sort
}

# Benchmarks are listed too and run only under -bench; the `ok <package>`
# lines of the listing are no names.
cmd_listed() {
  local names
  names=$(grep -E '^(Test|Fuzz|Example)[^[:space:]]*$' "${1:?go test -list output}") || fail "no test listed in $1"
  echo "$names"
}

cmd_complete() {
  local shard=${1:?shard} dir=${2:?directory} n i d diff bad=0
  local -a ran=()
  n=$(parts_of "$shard")
  for ((i = 1; i <= n; i++)); do
    d="$dir/integration-tests-$shard-$i"
    if [ ! -s "$d/ran.txt" ] || [ ! -s "$d/listed.txt" ]; then
      echo "::error::part $shard-$i left no list of its tests: it did not end green, or the matrix has no such row"
      bad=1
      continue
    fi
    echo "$shard-$i ran $(wc -l <"$d/ran.txt") of $(wc -l <"$d/listed.txt") tests in $(awk '{ s += $2 } END { printf "%.0f", s }' "$d/seconds.txt") s, in attempt $(cat "$d/attempt.txt")"
    # A re-run keeps the lists of earlier attempts. They stand for a part that
    # was green and not run again (`gh run rerun --failed`), or for one that ran
    # again and is red now; no list tells the two apart, so an old list counts
    # only in an attempt without a red shard.
    if [ "$(cat "$d/attempt.txt")" != "${GITHUB_RUN_ATTEMPT:?}" ] && [ "${PARTS_RESULT:?}" != success ]; then
      echo "::error::the lists of $shard-$i are from attempt $(cat "$d/attempt.txt"), and a shard is red in attempt $GITHUB_RUN_ATTEMPT: re-run the red ones"
      bad=1
      continue
    fi
    ran+=("$d/ran.txt")
  done
  [ "$bad" = 0 ] || fail "$shard is not complete"
  # Two packages of a shard may each have a test of the same name, so names
  # are compared with their number, not as a set. The parts build the same
  # commit: any part's listing is the shard's.
  diff=$(diff <(LC_ALL=C sort "$dir/integration-tests-$shard-1/listed.txt") <(LC_ALL=C sort "${ran[@]}")) || true
  if [ -n "$diff" ]; then
    echo "$diff" | sed -n 's/^< /in no part: /p; s/^> /more often than listed: /p'
    fail "the parts of $shard did not run every test exactly once"
  fi
  echo "ok: the $n parts of $shard ran every test of the shard exactly once"
}

# speed prints how many times its recorded seconds a test took on this runner,
# the median over the tests with a row, and the number of those tests. A test
# without a row says nothing about the runner, and the median does not follow
# one that grew. Under three tests it is no measure, and the factor is 0: the
# median of two follows either of them. (27 runs, 2026-12-25 to 31: a factor
# from two tests is off by 8 % on average, from three by 6 %, and seconds taken
# as they are by 10 %.)
speed() { # <shard>, the seconds of the tests on stdin
  awk -v shard="$1" '
      from == "record" { if ($1 == shard && $3 > 0) seconds[$2] = $3; next }
      $1 in seconds && $2 > 0 { print $2 / seconds[$1] }' from=record "$RECORD" from=log - | LC_ALL=C sort -g |
    awk '{ v[NR] = $1 } END { print NR < 3 ? 0 : (v[int((NR + 1) / 2)] + v[int((NR + 2) / 2)]) / 2, NR }'
}

# packages_of prints "<seconds> <package>", the longest first. go test prints a
# package's seconds when it ran into its -timeout too, and so do the tests that
# ended before that; the ones still running are in its panic.
packages_of() { # <go-test.log>
  awk '($1 == "ok" || $1 == "FAIL") && $3 ~ /^[0-9.]+s$/ { print substr($3, 1, length($3) - 1), $2 }' "$1" | LC_ALL=C sort -k1,1gr -k2,2
}

budget_seconds() { # <-timeout>
  [[ "$1" =~ ^[1-9][0-9]*m$ ]] || fail "budget $1: want whole minutes, 15m"
  echo $((${1%m} * 60))
}

# Two questions, and the title of an annotation says which one it answers.
#
# Has the package grown? Past half of the budget is where to act, and its
# seconds count without the speed of the runner: a part of store takes 0.69 to
# 1.65 times its recorded seconds, by the runner alone. In the night of
# 2026-12-31 that took store-3 past half, 454 s at 1.34 times the record.
#
# Did this run come near the -timeout? Its seconds count as they are, and the
# runners say what near is: a package that takes budget / S on a usual runner
# runs into the -timeout on the slowest runner in the runs the record was written
# from, which is S times as slow (the largest row `Slowest`, which cmd_record
# writes).
cmd_budget() {
  local name=${1:?shard or part} budget log=${3:?go test log} level=${OVER_BUDGET:-warning} shard=${1%-[0-9]*} packages factor tests slowest slower
  budget=$(budget_seconds "${2:?-timeout}")
  [ -f "$log" ] || { echo "$name: no test ran"; return 0; } # the step before is red
  packages=$(packages_of "$log")
  [ -n "$packages" ] || { echo "$name: no package ran to an end"; return 0; }
  read -r factor tests < <(cmd_seconds "$log" | speed "$shard")
  slowest=$(awk '$2 == "Slowest" && $3 > s { s = $3 } END { print s + 0 }' "$RECORD")
  slower=$(cmd_seconds "$log" | awk -v shard="$shard" -v factor="$factor" '
      from == "record" { if ($1 == shard) seconds[$2] = $3; next }
      !("*" in seconds) { next } # a shard without a record
      { known = $1 in seconds; more = (factor > 0 ? $2 / factor : $2) - (known ? seconds[$1] : seconds["*"])
        if (more > 0) printf "%.2f %s %.0f s (%s)\n", more, $1, $2, known ? sprintf("%.0f s recorded", seconds[$1]) : "not recorded" }' from=record "$RECORD" from=log - |
    LC_ALL=C sort -k1,1gr | awk 'NR <= 5 { sub(/^[^ ]* /, ""); printf "%s%s", sep, $0; sep = ", " }')
  awk -v name="$name" -v budget="$budget" -v level="$level" -v factor="$factor" -v tests="$tests" -v slowest="$slowest" -v slower="${slower:+ Slower than recorded: $slower.}" '
    BEGIN { todo = "What to do: docs/development.md, A package in parts" }
    { took = sprintf("%s took %.0f s of the %d s of go test -timeout (%.0f %%)", $2, $1, budget, 100 * $1 / budget)
      own = factor > 0 ? $1 / factor : $1
      without = factor > 0 ? sprintf(", %.0f s without the speed of the runner", own) : "" }
    NR == 1 {
      print name ": " took without
      if (factor > 0) printf "%s: a test took %.2f times its recorded seconds on this runner (the median of %d tests)\n", name, factor, tests
      else print name ": too few tests with recorded seconds (" tests ") to know the speed of this runner, the seconds count as they are"
    }
    own > budget / 2 { red = 1; print "::" level " title=" name " is past half of its time budget::" took without "." slower " " todo }
    slowest > 0 && $1 > budget / slowest {
      red = 1
      printf "::%s title=%s is near its time limit::%s. The slowest runner measured takes %.2f times the recorded seconds, so what takes %.0f s on a usual one runs into the limit there. %s\n", level, name, took, slowest, budget / slowest, todo
    }
    END { exit (red && level == "error") }' <<<"$packages"
}

cmd_took() {
  local budget
  budget=$(budget_seconds "${1:?-timeout}")
  packages_of "${2:?go test log}" | awk -v budget="$budget" 'NR == 1 { print $1, budget }'
}

# What one part cannot tell: tests that all got slower by the same factor look
# like a slow runner there. The parts have a runner each, so one slow runner is
# one slow part, and past half of the budgets together the shard has grown.
cmd_together() {
  local dir=${1:?directory} level=${OVER_BUDGET:-warning} shard n took red=0
  [ -d "$dir" ] || { echo "no part left its time"; return 0; } # the step before is red
  while read -r shard n; do
    took=$(find "$dir" -path "*/integration-tests-$shard-[0-9]*/took.txt" -exec cat {} +)
    [ -n "$took" ] || continue
    awk -v shard="$shard" -v n="$n" -v level="$level" '
      { s += $1; budget += $2 }
      END {
        if (NR != n) { print shard ": the time of " NR " of its " n " parts, nothing to say of them together"; exit }
        took = sprintf("its %d parts took %.0f s of the %d s they have together (%.0f %%)", n, s, budget, 100 * s / budget)
        print shard ": " took
        if (s <= budget / 2) exit
        print "::" level " title=" shard " is past half of its time budget in all its parts::" took ". What to do: docs/development.md, A package in parts"
        exit (level == "error")
      }' <<<"$took" || red=1
  done < <(cmd_parts)
  return "$red"
}

# A run counts for a shard when the seconds of its parts cover every listed
# test, in however many parts it ran; a shard without such a run keeps its
# rows. Per test the median of the runs. The tests slower than the average of
# the shard get a row, the others share the row `*`, their average. The row
# `Slowest` is the slowest runner of these runs, as `budget` measures it: the
# largest factor of their parts (no test has a name like that). A larger one that
# is there stays: these runs may all have had faster runners.
cmd_record() {
  local shard run d tmp runs factor slowest
  [ $# -gt 0 ] || fail "record: no directory"
  tmp=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  sed -n '/^#/p' "$RECORD" >"$tmp/new"
  for shard in $(printf '%s\n' "${!PARTS[@]}" | LC_ALL=C sort); do
    : >"$tmp/all"
    : >"$tmp/dirs"
    runs=0
    for run in "$@"; do
      : >"$tmp/run"
      : >"$tmp/listed"
      while read -r d; do
        cat "$d/seconds.txt" >>"$tmp/run"
        LC_ALL=C sort -u "$d/listed.txt" >"$tmp/listed"
      done < <(find "$run" -path "*/integration-tests-$shard-[0-9]*/seconds.txt" -printf '%h\n')
      [ -s "$tmp/run" ] || continue
      if [ -n "$(LC_ALL=C comm -23 "$tmp/listed" <(awk '{ print $1 }' "$tmp/run" | LC_ALL=C sort -u))" ]; then
        echo "$run: not every test of $shard has its seconds, the run does not count for it" >&2
        continue
      fi
      cat "$tmp/run" >>"$tmp/all"
      find "$run" -path "*/integration-tests-$shard-[0-9]*/seconds.txt" >>"$tmp/dirs"
      runs=$((runs + 1))
    done
    if [ "$runs" = 0 ]; then
      awk -v shard="$shard" '$1 == shard' "$RECORD" >>"$tmp/new"
      echo "$shard: no run, its rows stay" >&2
      continue
    fi
    LC_ALL=C sort -k1,1 -k2,2g "$tmp/all" | awk -v shard="$shard" '
      function median() { return (v[int((n + 1) / 2)] + v[int((n + 2) / 2)]) / 2 }
      function close_test() { if (n) { seconds[t] = median(); sum += seconds[t]; tests++ } }
      $1 != t { close_test(); t = $1; n = 0 }
      { v[++n] = $2 }
      END {
        close_test()
        for (t in seconds)
          if (seconds[t] > sum / tests) printf "%s %s %.1f\n", shard, t, seconds[t]
          else { rest += seconds[t]; others++ }
        printf "%s * %.3f\n", shard, rest / others
      }' | LC_ALL=C sort >"$tmp/shard"
    cat "$tmp/shard" >>"$tmp/new"
    slowest=$(awk -v shard="$shard" '$1 == shard && $2 == "Slowest" { print $3 }' "$RECORD")
    slowest=${slowest:-0}
    while read -r d; do
      factor=$(RECORD="$tmp/shard" speed "$shard" <"$d")
      slowest=$(awk -v a="$slowest" -v b="${factor% *}" 'BEGIN { print (a > b ? a : b) }')
    done <"$tmp/dirs"
    [ "$slowest" = 0 ] || printf '%s Slowest %.2f\n' "$shard" "$slowest" >>"$tmp/new"
    echo "$shard: $runs run(s), $(($(wc -l <"$tmp/shard") - 1)) tests with a row, slowest runner $slowest" >&2
  done
  cat "$tmp/new" >"$RECORD"
}

case "${1:-}" in
  parts) cmd_parts ;;
  flags) cmd_flags "${2:-}" "${3:-}" ;;
  ran) cmd_ran "${2:-}" ;;
  seconds) cmd_seconds "${2:-}" ;;
  listed) cmd_listed "${2:-}" ;;
  complete) cmd_complete "${2:-}" "${3:-}" ;;
  budget) cmd_budget "${2:-}" "${3:-}" "${4:-}" ;;
  took) cmd_took "${2:-}" "${3:-}" ;;
  together) cmd_together "${2:-}" ;;
  record) cmd_record "${@:2}" ;;
  *)
    echo "usage: $0 parts | flags <part> <list.log> | ran <go-test.log> | seconds <go-test.log> | listed <list.log> | complete <shard> <dir> | budget <shard or part> <-timeout> <go-test.log> | took <-timeout> <go-test.log> | together <dir> | record <dir>..." >&2
    exit 2
    ;;
esac
