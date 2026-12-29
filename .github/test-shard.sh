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
# Otherwise runs tools/testfast on the shard's packages.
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
done < <(go list "${input_pkgs[@]}" | sort -u)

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

args=(-j "${TESTFAST_JOBS:-4}" -count=1 -title "test-$shard")
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  args+=(-summary "$GITHUB_STEP_SUMMARY")
fi
exec go run ./tools/testfast "${args[@]}" "${pkgs[@]}"
