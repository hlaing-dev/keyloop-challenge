#!/usr/bin/env bash
# Runs the whole test suite and prints a readable report: one line per area
# with passed / failed / skipped counts, the names of any failing tests, and
# a final PASS or FAIL line. The full go test output is kept in
# test-output.log for details.
#
# Usage: scripts/test-report.sh            (TEST_DATABASE_URL set: includes PostgreSQL)
set -uo pipefail

LOG=test-output.log
if [ -t 1 ]; then G=$'\e[32m'; R=$'\e[31m'; Y=$'\e[33m'; B=$'\e[1m'; N=$'\e[0m'; else G= R= Y= B= N=; fi

if [ -z "${TEST_DATABASE_URL:-}" ]; then
  echo "${Y}TEST_DATABASE_URL is not set: the PostgreSQL tests will be skipped (use make test-integration).${N}"
fi
echo "Running all tests with the race detector..."
go test -race -count=1 -v ./... >"$LOG" 2>&1
status=$?

awk -v G="$G" -v R="$R" -v Y="$Y" -v B="$B" -v N="$N" -v status="$status" '
  function area(p) {
    if (p ~ /internal\/domain$/)         return "Domain rules (opening hours, picking a technician and bay)"
    if (p ~ /internal\/booking$/)        return "Booking service (book, cancel, availability, replays)"
    if (p ~ /internal\/httpapi$/)        return "HTTP API (validation, errors, headers, contract, docs)"
    if (p ~ /internal\/store\/postgres$/) return "Real PostgreSQL (constraints, concurrency, races)"
    return p
  }
  /^[ \t]*--- PASS:/ { pass++ }
  /^[ \t]*--- FAIL:/ { fail++; sub(/^[ \t]*--- FAIL: /, ""); failed = failed "      " R "x " $1 N "\n" }
  /^[ \t]*--- SKIP:/ { skip++ }
  /^(ok|FAIL)[ \t]/ {
    if ($1 != "ok" && $1 != "FAIL") next
    pkg = $2
    mark = ($1 == "ok") ? G "PASS" N : R "FAIL" N
    printf "  %s  %-62s %s%4d passed%s", mark, area(pkg), G, pass, N
    if (fail) printf "  %s%d failed%s", R, fail, N
    if (skip) printf "  %s%d skipped%s", Y, skip, N
    printf "\n%s", failed
    tp += pass; tf += fail; ts += skip
    pass = fail = skip = 0; failed = ""
  }
  /^\?[ \t]/ { next }
  END {
    print ""
    if (status == 0 && tf == 0) {
      printf "%s%sALL TESTS PASSED%s  %d passed, 0 failed", B, G, N, tp
    } else {
      printf "%s%sTESTS FAILED%s  %d passed, %s%d failed%s", B, R, N, tp, R, tf, N
    }
    if (ts) printf ", %s%d skipped%s", Y, ts, N
    print "  (each test and sub-test counted; details in test-output.log)"
  }
' "$LOG"

if grep -q -- "--- FAIL" "$LOG"; then
  echo
  echo "${B}Why they failed:${N}"
  grep -B1 -A12 -- "--- FAIL" "$LOG" | grep -v -- "--- PASS"
elif [ "$status" -ne 0 ]; then
  echo "${R}go test failed before running tests (build error?). Last lines of $LOG:${N}"
  tail -20 "$LOG"
fi
exit "$status"
