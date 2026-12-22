#!/usr/bin/env bash
# The integration shards of ci.yml whose tests run in parts: one job, and so
# one runner and one package budget (go test -timeout), per part. A shard
# `handler` in two parts has the jobs handler-1 and handler-2 (job
# integration-tests) and the job handler (integration-tests-complete), which
# is green when both parts are and every test of the shard ran once.
#
#   bash .github/scripts/test-parts.sh flags <part>
#       the go test flags of a part (handler-1), on one line
#   bash .github/scripts/test-parts.sh ran <go-test.log>
#       the top-level tests a `go test -v` log shows, one per line
#   bash .github/scripts/test-parts.sh listed <list.log>
#       the tests of a `go test -list .` output that a test run executes
#   bash .github/scripts/test-parts.sh complete <shard> <dir>
#       fails unless <dir> holds the lists of every part (<dir>/<artifact of
#       the part>/{ran,listed,attempt}.txt) and the parts together ran every
#       listed test exactly once
#
# Inputs of `complete` (env): GITHUB_RUN_ATTEMPT, and PARTS_RESULT, the result
# of the job integration-tests in this attempt.
#
# Checked by .github/scripts/test-parts.test.sh (lint job).
set -euo pipefail

# The cut: per shard the -run pattern of every part but the last, separated
# by spaces. Part i runs what its pattern matches and no earlier part's does;
# the last part has no pattern and runs the rest. So the parts are disjoint
# and leave no test out whatever a new test is called, and a third part is
# one more pattern here plus its row in the matrix. A pattern has no space
# and no `/` (go test would match the part behind it against subtests).
#
# Placed by the seconds per test, in per cent of the package: store 36/31/33,
# guard 48/52 and events 40/60 in the nightly run 50959841313, handler 50/50 in
# run 51021396010, after #809 took the waits and seeds out of its first part.
# The log of a part shows the seconds per test (it runs with -v), for the next
# cut.
declare -A CUT=(
  [handler]='^Test[A-H]'
  [store]='^Test[A-L] ^TestM'
  [guard]='^Test[A-G]'
  [events]='^Test[A-D]'
)

fail() {
  echo "::error::test-parts: $*" >&2
  exit 1
}

# parts_of prints the number of parts of a shard.
parts_of() {
  [ -n "${CUT[$1]:-}" ] || fail "shard $1 is not cut into parts (cut: ${!CUT[*]})"
  local -a patterns
  read -r -a patterns <<<"${CUT[$1]}"
  echo $((${#patterns[@]} + 1))
}

cmd_flags() {
  local part=${1:?part} shard n i flags="" skip
  local -a patterns
  shard=${part%-*} i=${part##*-}
  n=$(parts_of "$shard")
  [[ "$i" =~ ^[1-9][0-9]*$ ]] && [ "$i" -le "$n" ] || fail "no part $part: $shard has the parts 1 to $n"
  read -r -a patterns <<<"${CUT[$shard]}"
  [ "$i" = "$n" ] || flags="-run=${patterns[i - 1]}"
  if [ "$i" -gt 1 ]; then
    skip=$(IFS='|'; echo "${patterns[*]:0:i-1}")
    flags+="${flags:+ }-skip=$skip"
  fi
  echo "$flags"
}

cmd_ran() {
  local names
  names=$(awk '$1 == "===" && $2 == "RUN" && $3 !~ /\// { print $3 }' "${1:?go test log}")
  [ -n "$names" ] || fail "no test ran in $1 (not a go test -v log?)"
  echo "$names"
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
      echo "::error::part $shard-$i left no list of its tests: it did not end green, or the matrix of integration-tests has no such row"
      bad=1
      continue
    fi
    echo "$shard-$i ran $(wc -l <"$d/ran.txt") of $(wc -l <"$d/listed.txt") tests, in attempt $(cat "$d/attempt.txt")"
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

case "${1:-}" in
  flags) cmd_flags "${2:-}" ;;
  ran) cmd_ran "${2:-}" ;;
  listed) cmd_listed "${2:-}" ;;
  complete) cmd_complete "${2:-}" "${3:-}" ;;
  *)
    echo "usage: $0 flags <part> | ran <go-test.log> | listed <list.log> | complete <shard> <dir>" >&2
    exit 2
    ;;
esac
