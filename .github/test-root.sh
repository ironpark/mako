#!/usr/bin/env bash
# Test the packages TEST_PACKAGES names, all of them unless it is set.
# Keep the ordinary package log compact and report slow daemon tests even on failure.
set -euo pipefail
read -ra packages <<<"${TEST_PACKAGES:-./...}"
events=$(mktemp)
trap 'rm -f "$events"' EXIT
status=0
go test -json "$@" "${packages[@]}" | tee "$events" |
  jq -jr 'select(.Test == null and .Output != "PASS\n") | .Output // empty' || status=$?

if (( status != 0 )); then
  # Include all test output from failing packages, including panic stacks.
  failed=$(jq 'select(.Action == "fail" and .Test == null) | .Package' "$events" | jq -sc '.')
  jq -jr --argjson failed "$failed" '
    select(.Test and (.Package as $p | $failed | index($p))) | .Output // empty
  ' "$events"
fi

{
  echo '### Slowest daemon tests'
  echo
  echo '| Seconds | Test |'
  echo '| ---: | --- |'
  jq -r 'select(.Package == "github.com/ironpark/mako/internal/app/daemon"
    and (.Action == "pass" or .Action == "fail") and .Test and (.Test | contains("/") | not))
    | [.Elapsed, .Test] | @tsv' "$events" |
    sort -nr | awk 'NR <= 10 {printf "| %.2f | `%s` |\n", $1, $2}'
} >> "${GITHUB_STEP_SUMMARY:-/dev/stdout}"
exit "$status"
