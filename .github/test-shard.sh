#!/usr/bin/env bash
# test-shard.sh [--list] <daemon|gui|other> [packages...]
#
# Partitions the packages named by the arguments (or $TEST_PACKAGES, defaulting
# to ./...) into three disjoint shards whose union is 100% of `go list`:
#
#   daemon  internal/app/daemon/...
#   gui     internal/app/gui/..., cmd/mako-gui/..., internal/sys/makoenv/...
#   other   everything else
#
# With --list, prints the resolved import paths in the shard (one per line).
# Otherwise runs testfast (from ggstaxx/tools) on the shard's packages.
set -euo pipefail

list_only=false
if [ "${1:-}" = "--list" ]; then
  list_only=true
  shift
fi

shard="${1:?usage: test-shard.sh [--list] <daemon|gui|other> [packages...]}"
shift

if (( $# == 0 )); then
  read -ra input_pkgs <<<"${TEST_PACKAGES:-./...}"
else
  input_pkgs=("$@")
fi

mod=$(GOWORK=off go list -m)

in_daemon() {
  case "$1" in
    "$mod/internal/app/daemon" | "$mod/internal/app/daemon"/*) return 0 ;;
    *) return 1 ;;
  esac
}

in_gui() {
  case "$1" in
    "$mod/internal/app/gui" | "$mod/internal/app/gui"/* | \
    "$mod/cmd/mako-gui" | "$mod/cmd/mako-gui"/* | \
    "$mod/internal/sys/makoenv" | "$mod/internal/sys/makoenv"/*) return 0 ;;
    *) return 1 ;;
  esac
}

pkg_list=$(go list "${input_pkgs[@]}")
if [ -z "$pkg_list" ]; then
  echo "test-shard($shard): go list returned no packages for: ${input_pkgs[*]}" >&2
  exit 1
fi

pkgs=()
while IFS= read -r pkg; do
  [ -z "$pkg" ] && continue
  case "$shard" in
    daemon)
      if in_daemon "$pkg"; then pkgs+=("$pkg"); fi
      ;;
    gui)
      if in_gui "$pkg"; then pkgs+=("$pkg"); fi
      ;;
    other)
      if ! in_daemon "$pkg" && ! in_gui "$pkg"; then pkgs+=("$pkg"); fi
      ;;
    *)
      echo "test-shard.sh: unknown shard: $shard" >&2
      exit 2
      ;;
  esac
done < <(printf '%s\n' "$pkg_list" | sort -u)

if $list_only; then
  if (( ${#pkgs[@]} > 0 )); then
    printf '%s\n' "${pkgs[@]}"
  fi
  exit 0
fi

if (( ${#pkgs[@]} == 0 )); then
  echo "test-shard($shard): no packages to test"
  exit 0
fi

run_testfast() {
  if command -v testfast >/dev/null 2>&1; then
    testfast "$@"
  else
    go run github.com/ggstaxx/tools/cmd/testfast@v0.2.2 "$@"
  fi
}

run_testimpact() {
  if command -v testimpact >/dev/null 2>&1; then
    testimpact "$@"
  else
    go run github.com/ggstaxx/tools/cmd/testimpact@v0.2.2 "$@"
  fi
}

args=(-j "${TESTFAST_JOBS:-4}" -count=1 -title "test-$shard")
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  args+=(-summary "$GITHUB_STEP_SUMMARY")
fi

tia_mode="${TIA_MODE:-off}"
tia_plan="${TIA_PLAN:-}"

if [ -n "$tia_plan" ] && [ -f "$tia_plan" ] && [ "$tia_mode" = "impact" ]; then
  args+=(-plan "$tia_plan")
  run_testfast "${args[@]}" "${pkgs[@]}"
  exit $?
fi

if [ -n "$tia_plan" ] && [ -f "$tia_plan" ] && [ "$tia_mode" = "shadow" ]; then
  events_file=$(mktemp "${TMPDIR:-/tmp}/testfast-events-${shard}-XXXXXX.jsonl")
  trap 'rm -f "$events_file"' EXIT
  args+=(-events "$events_file")
  set +e
  run_testfast "${args[@]}" "${pkgs[@]}"
  rc=$?
  set -e
  if [ -f "$events_file" ]; then
    shadow_json=$(run_testimpact shadow -plan "$tia_plan" -events "$events_file" || true)
    if [ -n "$shadow_json" ]; then
      echo "test-shard($shard) shadow evaluation:"
      echo "$shadow_json"
      if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
        {
          echo "#### TIA Shadow Evaluation (\`test-$shard\`)"
          echo '```json'
          echo "$shadow_json"
          echo '```'
          echo ""
        } >> "$GITHUB_STEP_SUMMARY"
      fi
    fi
  fi
  exit "$rc"
fi

run_testfast "${args[@]}" "${pkgs[@]}"
