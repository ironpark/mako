#!/usr/bin/env bash
# check-smoke-macos.sh RUN_ID [RUN_ATTEMPT]
#
# Verifies that the smoke-macos job in RUN_ID either succeeded or was cancelled
# by GitHub Actions before any step started because no hosted macOS runner was
# available ("The job was not acquired by Runner of type hosted even after
# multiple attempts"). Any other conclusion, or a cancellation after a step
# started, fails the check.
set -euo pipefail

run=$1
attempt=${2:-1}
repo=${GH_REPO:-$GITHUB_REPOSITORY}

job=$(gh api --paginate "repos/$repo/actions/runs/$run/attempts/$attempt/jobs?per_page=100" \
  --jq '.jobs[] | select(.name == "smoke-macos") | [.id, (.conclusion // "unfinished"), (.steps | length), any(.labels[]?; startswith("macos"))] | @tsv' |
  head -n 1)

if [ -z "$job" ]; then
  echo "::error::smoke-macos job not found in run $run (attempt $attempt)"
  exit 1
fi

IFS=$'\t' read -r id conclusion steps macos <<<"$job"

case "$conclusion" in
  success)
    echo "smoke-macos succeeded (job $id)"
    exit 0
    ;;
  cancelled)
    why=""
    if [ "$steps" = 0 ] && [ "$macos" = true ]; then
      why=$(gh api "repos/$repo/check-runs/$id/annotations" --jq '.[].message')
    fi
    if [[ "$why" == *"was not acquired by Runner"* ]]; then
      echo "::warning::smoke-macos got no hosted macOS runner and did not run; proceeding based on build-macos verification"
      exit 0
    fi
    echo "::error::smoke-macos was cancelled (steps=$steps)"
    exit 1
    ;;
  *)
    echo "::error::smoke-macos ended with conclusion '$conclusion'"
    exit 1
    ;;
esac
