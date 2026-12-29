#!/usr/bin/env bash
# Verifies that .github/test-shard.sh partitions 100% of packages with zero
# gaps and zero overlap for ./..., GUI-only, plugin-only, and mixed PR scopes.
set -euo pipefail
cd "$(dirname "$0")/.."

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

check_partition() {
  local label="$1"
  shift
  go list "$@" | sort -u > "$tmp/all"
  bash .github/test-shard.sh --list daemon "$@" > "$tmp/daemon"
  bash .github/test-shard.sh --list gui "$@" > "$tmp/gui"
  bash .github/test-shard.sh --list other "$@" > "$tmp/other"

  local overlap
  overlap=$(comm -12 "$tmp/daemon" "$tmp/gui")
  if [ -n "$overlap" ]; then
    printf '%s: overlap between daemon and gui:\n%s\n' "$label" "$overlap" >&2
    exit 1
  fi
  overlap=$(comm -12 "$tmp/daemon" "$tmp/other")
  if [ -n "$overlap" ]; then
    printf '%s: overlap between daemon and other:\n%s\n' "$label" "$overlap" >&2
    exit 1
  fi
  overlap=$(comm -12 "$tmp/gui" "$tmp/other")
  if [ -n "$overlap" ]; then
    printf '%s: overlap between gui and other:\n%s\n' "$label" "$overlap" >&2
    exit 1
  fi

  cat "$tmp/daemon" "$tmp/gui" "$tmp/other" | sort > "$tmp/union"
  if ! diff -u "$tmp/all" "$tmp/union" >&2; then
    printf '%s: shard union does not equal go list\n' "$label" >&2
    exit 1
  fi
}

# 1. Full workspace (./...): all three shards non-empty, exact partition.
check_partition "all" ./...
for s in daemon gui other; do
  if [ ! -s "$tmp/$s" ]; then
    printf 'all: shard %s is unexpectedly empty\n' "$s" >&2
    exit 1
  fi
done

# 2. GUI-only PR scope: only gui shard non-empty.
check_partition "gui-only" ./cmd/mako-gui/... ./internal/app/gui/... ./internal/sys/makoenv/...
if [ -s "$tmp/daemon" ] || [ -s "$tmp/other" ] || [ ! -s "$tmp/gui" ]; then
  printf 'gui-only: expected only gui shard to be non-empty\n' >&2
  exit 1
fi

# 3. Plugin-only PR scope: only other shard non-empty.
check_partition "plugin-only" ./internal/plugin/...
if [ -s "$tmp/daemon" ] || [ -s "$tmp/gui" ] || [ ! -s "$tmp/other" ]; then
  printf 'plugin-only: expected only other shard to be non-empty\n' >&2
  exit 1
fi

# 4. Mixed GUI + plugin PR scope: gui and other both non-empty, daemon empty, zero overlap.
check_partition "mixed-gui-plugin" ./cmd/mako-gui/... ./internal/app/gui/... ./internal/plugin/... ./internal/sys/makoenv/...
if [ -s "$tmp/daemon" ] || [ ! -s "$tmp/gui" ] || [ ! -s "$tmp/other" ]; then
  printf 'mixed-gui-plugin: expected gui and other non-empty, daemon empty\n' >&2
  exit 1
fi

# 5. Invalid package pattern must fail loudly (process-substitution exit codes must not be masked).
if bash .github/test-shard.sh --list other ./nonexistent/package/path >/dev/null 2>&1; then
  printf 'invalid-pkg: expected test-shard.sh to fail on invalid package pattern\n' >&2
  exit 1
fi

echo ok
