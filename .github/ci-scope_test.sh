#!/usr/bin/env bash
# Tests of ci-scope.sh: files, a space between, and what it must say of them.
set -euo pipefail
cd "$(dirname "$0")"

check() {
  local got
  got=$(tr ' ' '\n' <<<"$1" | ./ci-scope.sh | tr '\n' ';')
  if [ "$got" != "$2" ]; then
    printf 'files: %s\n  got  %s\n  want %s\n' "$1" "$got" "$2" >&2
    exit 1
  fi
}

gui='./cmd/mako-gui/... ./internal/app/gui/... ./internal/sys/makoenv/...'
check 'README.md docs/usage.md' 'code=false;race=false;packages=none;desktop=false;'
check 'docs/plugins.md' 'code=false;race=false;packages=./internal/plugin/...;desktop=false;'
check 'internal/app/gui/view.go docs/usage.md' "code=true;race=false;packages=$gui;desktop=false;"
check 'internal/app/gui/view.go docs/plugins.md' 'code=true;race=false;packages=./cmd/mako-gui/... ./internal/app/gui/... ./internal/plugin/... ./internal/sys/makoenv/...;desktop=false;'
check 'internal/app/gui/view.go internal/wire/guiprefs/settings.go' 'code=true;race=true;packages=./...;desktop=false;'
check '.github/test-shard.sh' 'code=true;race=true;packages=./...;desktop=false;'
check 'app/android/app/build.gradle.kts' 'code=false;race=false;packages=none;desktop=false;'
check 'app/android/app/src/test/resources/blocks/a.json' 'code=true;race=false;packages=./...;desktop=false;'
check 'app/mobile/mobile.go' 'code=true;race=true;packages=./...;desktop=false;'
check 'go.mod go.sum' 'code=true;race=true;packages=./...;desktop=true;'
check 'somewhere/new.txt' 'code=true;race=true;packages=./...;desktop=false;'
echo ok
