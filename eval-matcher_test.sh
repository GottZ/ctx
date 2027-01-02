#!/usr/bin/env bash
#
# Gate for eval.sh's negative-case matcher (Welle V-W2) and its "@last-week"
# keyword check (#709).
#
# Usage: bash eval-matcher_test.sh
#
# Sources eval.sh for negative_conf_ok, answer_is_refusal and
# answer_names_last_week only — eval.sh returns
# before its .env preflight when it is sourced rather than executed, so this
# test needs neither .env nor a running server and fires no query.
#
# The contract under test is the server's, not a guess:
#   * confidence enum         go/internal/llm/synthesize.go:123-125
#                             (confident | low_confidence | no_relevant_blocks_found)
#   * rejection text          go/internal/llm/synthesize.go:49  (NoRelevantReplacement)
#   * "the LLM rejected"      go/internal/llm/synthesize.go:841 (strings.HasPrefix)
#   * low_confidence != refusal
#                             go/internal/llm/synthesize.go:275-283 (ClassifyConfidence
#                             returns it for any mid-scoring query, real answer included)
#   * a request without an answer is not measured, never a pass (#472)

set -uo pipefail

TEST_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# shellcheck source=./eval.sh
source "${TEST_DIR}/eval.sh"

if ! declare -F negative_conf_ok >/dev/null; then
  echo "[FATAL] negative_conf_ok is not defined after sourcing eval.sh"
  exit 1
fi
if ! declare -F answer_is_refusal >/dev/null; then
  echo "[FATAL] answer_is_refusal is not defined after sourcing eval.sh"
  exit 1
fi

# The server's rejection text, verbatim (synthesize.go:49) and as eval.sh sees
# it after run_synthesis_test lowercases the answer (eval.sh:240).
REFUSAL="I don't know based on the available sources."
REFUSAL_LC="i don't know based on the available sources."
# The score-filter refusal (synthesize.go:54, noResultsTemplate) — the SAME
# opening words but a different sentence; it is emitted with
# no_relevant_blocks_found, never with low_confidence.
NO_RESULTS_LC="i don't know based on the available sources for: what is the recipe for kartoffelsuppe?"
# A real, non-refusing answer.
REAL_ANSWER="die migration 139 setzt den gen-17-tiebreak und ist die hoechste gelandete migration."

T_PASS=0
T_FAIL=0

# check <expected: ok|nok> <name> <confidence> <answer>
check() {
  local expected="$1" name="$2" confidence="$3" answer="$4"
  local got
  if negative_conf_ok "$confidence" "$answer"; then got="ok"; else got="nok"; fi
  if [[ "$got" == "$expected" ]]; then
    T_PASS=$(( T_PASS + 1 ))
    printf '[OK]   %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  else
    T_FAIL=$(( T_FAIL + 1 ))
    printf '[FAIL] %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  fi
}

echo "================================================================="
echo "  eval.sh negative-case matcher — gate (Welle V-W2)"
echo "================================================================="
echo ""

# --- low_confidence: accepted ONLY on the real rejection text ---------
check ok  "low_confidence + rejection text (as extracted, lowercased)" "low_confidence" "$REFUSAL_LC"
check ok  "low_confidence + rejection text (verbatim server casing)"   "low_confidence" "$REFUSAL"
check ok  "low_confidence + rejection text, leading whitespace"        "low_confidence" "   $REFUSAL_LC"
check ok  "low_confidence + rejection text + trailing prose (HasPrefix)" \
                                                                       "low_confidence" "$REFUSAL_LC but see block 42."

# MANDATORY negative probe: without it this wave would be a gate weakening.
check nok "low_confidence + REAL answer text"                          "low_confidence" "$REAL_ANSWER"
check nok "low_confidence + rejection text only as SUFFIX"             "low_confidence" "$REAL_ANSWER $REFUSAL_LC"
check nok "low_confidence + empty answer"                              "low_confidence" ""
# No regex rescue in the low_confidence branch: a real answer that happens to
# contain a rescue phrase must stay red.
check nok "low_confidence + real answer containing 'not relevant'"     "low_confidence" "the other blocks are not relevant here, but migration 139 is."
# Score-filter wording is a different sentence and never pairs with low_confidence.
check nok "low_confidence + score-filter wording (unreachable shape)"  "low_confidence" "$NO_RESULTS_LC"

# --- "low" was never emitted by the server and is gone ----------------
# Pinned twice: "low" is no longer an ACCEPTED ENUM VALUE — with no answer and
# with a real answer it is red, where the pre-V-W2 matcher passed it on the
# enum alone.
check nok "low (never emitted, deliberately removed)"                  "low" ""
check nok "low + REAL answer text"                                     "low" "$REAL_ANSWER"
# It does still reach the rescue regex, like every confidence outside the
# accepted set — and the regex now carries the rejection text. Documented, not
# an enum re-admission: the verdict comes from the ANSWER, not from "low".
check ok  "low + rejection text (via rescue regex, not via the enum)"  "low" "$REFUSAL_LC"

# --- unchanged behaviour for the remaining accepted values ------------
check ok  "none"                                                       "none" ""
check ok  "no_relevant_blocks_found"                                   "no_relevant_blocks_found" ""
check ok  "no_relevant_blocks_found + score-filter wording"            "no_relevant_blocks_found" "$NO_RESULTS_LC"
# --- a request without an answer is no pass (#472) ---------------------
# It never reaches the matcher: run_synthesis_test records its test as
# NOT_MEASURED (eval_no_answer_class, eval-noanswer_test.sh). The values the
# harness used to make of it, "error" and "timeout", passed here until #472;
# they are no confidence of the server and stay red on their own.
check nok "error (no longer made by the harness; was a pass)"          "error" ""
check nok "timeout (no longer made by the harness; was a pass)"        "timeout" ""
check nok "missing (an answer without a confidence field)"             "missing" ""

# --- confident: rescue regex, behaviour as before V-W2 ----------------
check ok  "confident + rejection text in body (regex rescue)"          "confident" "$REFUSAL_LC"
check ok  "confident + 'keine relevanten' (pre-V-W2 marker kept)"      "confident" "es gibt keine relevanten quellen dazu."
check nok "confident + real answer"                                    "confident" "$REAL_ANSWER"
check nok "confident + empty answer"                                   "confident" ""

# =====================================================================
# The "@last-week" keyword of T01 (#709)
# =====================================================================
#
# answer_names_last_week mirrors the server's rule for "letzte Woche": Monday
# to Sunday before this week's Monday (matchRelativeWeek, isoWeekBounds in
# go/internal/llm/temporal_rules.go). The clock is pinned per case.

if ! declare -F answer_names_last_week >/dev/null; then
  echo "[FATAL] answer_names_last_week is not defined after sourcing eval.sh"
  exit 1
fi

# check_week <expected: ok|nok> <name> <now> <answer>
check_week() {
  local expected="$1" name="$2" now="$3" answer="$4"
  local got
  if answer_names_last_week "$answer" "$now"; then got="ok"; else got="nok"; fi
  if [[ "$got" == "$expected" ]]; then
    T_PASS=$(( T_PASS + 1 ))
    printf '[OK]   %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  else
    T_FAIL=$(( T_FAIL + 1 ))
    printf '[FAIL] %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  fi
}

echo ""
echo "--- @last-week (T01) ---"

# Friday 2026-12-18: last week is 2026-12-07 (Monday) to 2026-12-13 (Sunday).
FRI="2026-12-18T11:00:00Z"
# The shape of the answer #709 reports as failed: right, and without "block",
# "store" or "context".
check_week ok  "week range in ISO dates (the answer of #709)"        "$FRI" "letzte woche (2026-12-07 bis 2026-12-13) wurde ctx v5.95.3 veröffentlicht."
check_week ok  "one day, German month name"                          "$FRI" "am 11. dezember wurde v5.95.3 deployed."
check_week ok  "one day, German numeric"                             "$FRI" "die änderung kam am 11.12. auf den server."
check_week ok  "German numeric with zero and year"                   "$FRI" "seit dem 07.12.2026 gilt die neue grenze."
check_week ok  "German range, the day before the month name"         "$FRI" "vom 7. bis 13. dezember gab es zwei releases."
check_week ok  "English month first, ordinal"                        "$FRI" "it was released on december 9th."
check_week ok  "English day first"                                   "$FRI" "released on 9 december after review."
check_week ok  "English short month"                                 "$FRI" "deployed dec 13, late in the evening."
check_week ok  "last day of the week (Sunday)"                       "$FRI" "stand 2026-12-13."
# MANDATORY negative probes: the old keywords alone no longer pass, and a date
# of another week is no date of last week.
check_week nok "old keywords, no date (block, store, context)"       "$FRI" "im context store wurde ein block geändert."
check_week nok "empty answer"                                        "$FRI" ""
check_week nok "this week's Monday"                                  "$FRI" "am 2026-12-14 wurde v5.96.0 veröffentlicht."
check_week nok "the Sunday before last week"                         "$FRI" "am 2026-12-06 wurde v5.95.0 veröffentlicht."
check_week nok "17.12. does not name the 7th"                        "$FRI" "am 17.12. wurde v5.100.0 deployed."
check_week nok "17. dezember does not name the 7th"                  "$FRI" "am 17. dezember wurde v5.100.0 deployed."
check_week nok "december 70 is no day"                               "$FRI" "december 70 items were moved."
check_week nok "a version number that ends like a date"              "$FRI" "v5.7.12. ist die neue version."
check_week nok "the same day of another month"                       "$FRI" "am 11. november wurde v5.60.0 deployed."
check_week nok "a decimal comma is no date"                          "$FRI" "die tabelle wuchs um 7,12 gb."

# Month and year turn. Wednesday 2027-01-06: last week is 2026-12-28 to 2027-01-03.
WED="2027-01-06T12:00:00Z"
check_week ok  "year turn: 31. dezember"                             "$WED" "am 31. dezember kam der letzte release des jahres."
check_week ok  "year turn: 1.1."                                     "$WED" "am 1.1. lief nur der nachtlauf."
check_week ok  "year turn: Sunday in ISO"                            "$WED" "stand 2027-01-03."
check_week nok "year turn: this week's Monday"                       "$WED" "stand 2027-01-04."

# The week's turn. Monday 2026-12-14 05:00 UTC: a server up to 14 hours behind
# UTC is still on Sunday and means 11-30 to 12-06; one on UTC means 12-07 to
# 12-13. Both pass, this week does not.
MON="2026-12-14T05:00:00Z"
check_week ok  "week turn: the week a server on UTC means"           "$MON" "stand 2026-12-08."
check_week ok  "week turn: the week a server behind UTC means"       "$MON" "stand 2026-12-01."
check_week nok "week turn: this week"                                "$MON" "stand 2026-12-15."
check_week nok "week turn: three weeks back"                         "$MON" "stand 2026-11-29."
# Away from the turn there is one week only.
MID="2026-12-16T12:00:00Z"
check_week ok  "mid-week: last week"                                 "$MID" "stand 2026-12-08."
check_week nok "mid-week: the week before last"                      "$MID" "stand 2026-12-01."

# A year beside the day belongs to the date: another year is another week.
check_week nok "German numeric, another year"                        "$FRI" "am 07.12.2025 wurde v5 veröffentlicht."
check_week nok "German numeric, another two-digit year"              "$FRI" "am 7.12.25 wurde v5 veröffentlicht."
check_week nok "German month name, another year"                     "$FRI" "am 7. dezember 2025 wurde v5 veröffentlicht."
check_week nok "English month first, another year"                   "$FRI" "released on december 7, 2025."
check_week nok "English day first, another year"                     "$FRI" "released on 7 december 2025."
check_week ok  "German numeric, two-digit year of the week"          "$FRI" "am 7.12.26 wurde v5.95.3 veröffentlicht."
check_week ok  "German month name with the week's year"              "$FRI" "am 7. dezember 2026 wurde v5.95.3 veröffentlicht."
check_week ok  "English month first with the week's year"            "$FRI" "released on december 7, 2026."
check_week ok  "English day first with the week's year"              "$FRI" "released on 7 december 2026."
check_week ok  "a number after the month that is no year"            "$FRI" "am 7. dezember 20 blöcke geändert."
# The year is read wherever it stands beside the day: after a space, after a
# comma without a space, after a dotted month abbreviation.
check_week nok "German numeric, a space before another year"         "$FRI" "am 7.12. 2025 wurde v5 veröffentlicht."
check_week nok "English, a comma without a space before the year"    "$FRI" "released on december 7,2025."
check_week nok "English day first, dotted month, another year"       "$FRI" "released on 7 dec. 2025."
check_week nok "German dotted month, another year"                   "$FRI" "am 7. dez. 2025 wurde v5 veröffentlicht."
check_week nok "English month first, no comma, another year"         "$FRI" "released on december 7 2025."
check_week ok  "German numeric, a space before the week's year"      "$FRI" "am 7.12. 2026 wurde v5.95.3 veröffentlicht."
check_week ok  "English, comma without space, the week's year"       "$FRI" "released on december 7,2026."
check_week ok  "English day first, dotted month, the week's year"    "$FRI" "released on 7 dec. 2026."
check_week ok  "German numeric, then a count that is no year"        "$FRI" "am 7.12. 20 blöcke geändert."
# A day ends where its number ends.
check_week nok "a letter attached to the English day"                "$FRI" "in december 7zip was updated."
check_week ok  "an ordinal attached to the English day"              "$FRI" "released on december 7th."
# The end of a sentence is no continuation of the number.
check_week ok  "English day at the end of a sentence"                "$FRI" "the context store changed on december 7."
check_week ok  "German numeric with year at the end of a sentence"   "$FRI" "die grenze gilt seit dem 07.12.2026."
check_week nok "English month before a decimal number"               "$FRI" "in december 7.5 gb were written."
check_week nok "a version number with a letter in front"             "$FRI" "v7.12. ist die neue version."
check_week nok "a longer version number"                             "$FRI" "die version 7.12.5 ist neu."
check_week nok "a version number with four parts"                    "$FRI" "die version 7.12.5.3 ist neu."
# A month name is a whole word. Friday 2026-05-15: last week is 05-04 to 05-10.
MAY="2026-05-15T12:00:00Z"
check_week ok  "German: 7. mai"                                      "$MAY" "am 7. mai kam der release."
check_week ok  "English: may 7."                                     "$MAY" "it shipped on may 7."
check_week nok "English: mayors is no month"                         "$MAY" "7 mayors signed off."
check_week nok "German: mail is no month"                            "$MAY" "die 7. mail wurde gesendet."
check_week nok "English: marchers is no month (week of 7 March)"     "2026-03-13T12:00:00Z" "5 marchers were counted."

# A question of two words forces no more than its own words: a keyword of I05
# that the question does not hold is a fact of the corpus of one day, and the
# case then turns with the notes stored since (#764). The row is read out of
# eval.sh, whose case table stands below the sourcing guard.
check_i05() {
  local row query keywords kw ok=0
  row=$(grep -E '^I05\|' "${TEST_DIR}/eval.sh")
  IFS='|' read -r _ _ query _ keywords _ <<< "$row"
  [[ -n "$keywords" ]] || ok=1
  IFS=',' read -ra kws <<< "$keywords"
  for kw in "${kws[@]}"; do
    [[ "${query,,}" == *"${kw,,}"* ]] || ok=1
  done
  if (( ok == 0 )); then
    T_PASS=$(( T_PASS + 1 ))
    printf '[OK]   %-58s\n' "I05 checks only words of its question"
  else
    T_FAIL=$(( T_FAIL + 1 ))
    printf '[FAIL] %-58s row=%s\n' "I05 checks only words of its question" "$row"
  fi
}
check_i05

# =====================================================================
# The sources of T01 (#980)
# =====================================================================
#
# A day of last week in the answer is not enough: "no changes between <Monday>
# and <Sunday>" names two. One source has to be from that week, or the store has
# to have nothing from it and the answer to say so.

# check_that <expected: ok|nok> <name> <command...>
check_that() {
  local expected="$1" name="$2"
  shift 2
  local got
  if "$@"; then got="ok"; else got="nok"; fi
  if [[ "$got" == "$expected" ]]; then
    T_PASS=$(( T_PASS + 1 ))
    printf '[OK]   %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  else
    T_FAIL=$(( T_FAIL + 1 ))
    printf '[FAIL] %-58s expected=%-3s got=%s\n' "$name" "$expected" "$got"
  fi
}
newest() { printf '%s' "$2" | store_has_no_last_week "$1"; }
# blocks <updated_at> <created_at> ... — an answer of /api/search with them.
blocks() {
  python3 -c '
import json, sys
a = sys.argv[1:]
print(json.dumps({"success": True, "results": [{"id": str(i), "updated_at": a[i], "created_at": a[i + 1]} for i in range(0, len(a), 2)]}))' "$@"
}

echo ""
echo "--- the sources of T01 ---"

# Friday 2026-12-18, 11:00 UTC: last week ended 4 days and 11 hours ago and
# began 11 days and 11 hours ago.
check_that ok  "a source of the week among older ones"               sources_from_last_week $'39\n12\n6\n44' "$FRI"
check_that ok  "the youngest age that lies in the week"              sources_from_last_week "5" "$FRI"
check_that ok  "the oldest age that lies in the week"                sources_from_last_week "10" "$FRI"
check_that nok "only older sources (the answer of #980)"             sources_from_last_week $'39\n12\n19\n44\n44' "$FRI"
check_that nok "only sources of this week"                           sources_from_last_week $'0\n3' "$FRI"
check_that nok "an age that reaches into this week"                  sources_from_last_week "4" "$FRI"
check_that nok "an age that reaches into the week before"            sources_from_last_week "11" "$FRI"
check_that nok "no source"                                           sources_from_last_week "" "$FRI"
check_that nok "a source without an age"                             sources_from_last_week "None" "$FRI"
check_that ok  "week turn: the week a server behind UTC means"       sources_from_last_week "10" "$MON"
check_that nok "week turn: three weeks back"                         sources_from_last_week "15" "$MON"

# A block of the week that was written again since: its age says this week, the
# day it was made says the week. A block written before the week ended cannot
# have been made after its last write, so only the younger ones are asked for.
since() { [[ "$(ids_written_since_last_week "$2" "$1" | tr '\n' ' ')" == "$3" ]]; }
made() { printf '{"action":"get","success":true,"block":{"id":"b1","created_at":"%s"}}' "$2" | made_last_week "$1"; }
check_that ok  "the sources written after the week"                  since "$FRI" $'a 0\nb 4\nc 5\nd 11\ne 40' "a b "
check_that ok  "none of them, and one without an age"                since "$FRI" $'a 5\nb None\nc ' ""
check_that ok  "week turn: a day later is after the older week"      since "$MON" $'a 0\nb 7\nc 40' "a b "
check_that ok  "a source made in the week and written since"         made "$FRI" 2026-12-10T08:00:00.5Z
check_that ok  "the first instant of the week"                       made "$FRI" 2026-12-07T00:00:00Z
check_that nok "a source made after the week"                        made "$FRI" 2026-12-14T00:00:00Z
check_that nok "a source made before the week and written since"     made "$FRI" 2026-12-06T23:59:59Z
check_that nok "a block without its day"                             made "$FRI" ""

OLD=(2026-12-06T22:00:00.123456Z 2026-11-20T10:00:00Z)
NEW=(2026-12-15T08:00:00Z 2026-12-15T08:00:00Z)
check_that ok  "a store without a block of the week"                 newest "$FRI" "$(blocks "${NEW[@]}" "${OLD[@]}")"
check_that ok  "an empty store"                                      newest "$FRI" '{"success":true,"results":[]}'
check_that nok "a block written in the week"                         newest "$FRI" "$(blocks "${NEW[@]}" 2026-12-10T08:00:00Z 2026-11-01T08:00:00Z "${OLD[@]}")"
check_that nok "a block made in the week and written since"          newest "$FRI" "$(blocks 2026-12-15T08:00:00Z 2026-12-10T08:00:00Z "${OLD[@]}")"
FULL=(); for _ in $(seq "$EVAL_NEWEST_BLOCKS"); do FULL+=("${NEW[@]}"); done
check_that nok "a full list that does not reach back to the week"    newest "$FRI" "$(blocks "${FULL[@]}")"
check_that ok  "a full list that reaches behind the week"            newest "$FRI" "$(blocks "${FULL[@]:2}" "${OLD[@]}")"
check_that nok "blocks without dates"                                newest "$FRI" '{"success":true,"results":[{"id":"b1"}]}'
check_that nok "no JSON"                                             newest "$FRI" "oops"

check_that ok  "an answer that says there is nothing, German"        answer_says_none "vom 7. bis 13. dezember gab es keine änderungen."
check_that ok  "an answer that says there is nothing, English"       answer_says_none "nothing changed between december 7 and 13."
check_that ok  "the refusal"                                         answer_says_none "$REFUSAL_LC"
check_that nok "an answer that names a change"                       answer_says_none "am 11. dezember wurde v5.95.3 deployed."
check_that nok "a word that only holds one of them"                  answer_says_none "am 11.12. kam der notfall-release."

echo ""
echo "-----------------------------------------------------------------"
printf '  %d passed, %d failed (%d cases)\n' "$T_PASS" "$T_FAIL" "$(( T_PASS + T_FAIL ))"
echo "-----------------------------------------------------------------"

if (( T_FAIL > 0 )); then
  exit 1
fi
exit 0
