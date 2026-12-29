#!/bin/sh
# Builds the builtin grammar pack: each pinned tree-sitter grammar compiled
# to a wasm side module in the format Zed ships (dylink.0, PIC, memory,
# table, globals and libc imported from env), gzipped, with the grammar
# repo's own queries and LICENSE beside it under grammars/<name>/.
#
# Needs curl, tar, gzip, shasum (or sha256sum) and zig (tested with 0.17).
set -eu

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# fetch <id> <github repo> <tag> <sha256>: unpack a release into $work/<id>.
fetch() {
  curl -sSLf -o "$work/$1.tar.gz" "https://github.com/$2/archive/refs/tags/$3.tar.gz"
  sum=$(sha256 "$work/$1.tar.gz")
  if [ "$sum" != "$4" ]; then
    echo "$2 $3: checksum mismatch: $sum" >&2
    exit 1
  fi
  mkdir "$work/$1"
  tar -xzf "$work/$1.tar.gz" -C "$work/$1" --strip-components=1
}

fetch dockerfile camdencheek/tree-sitter-dockerfile       v0.2.0  8cbdf50838cc55e841aa9585a1a09e5b8c41454ae30ce0a93a7bd71adb140818
fetch java       tree-sitter/tree-sitter-java             v0.23.5 cb199e0faae4b2c08425f88cbb51c1a9319612e7b96315a174a624db9bf3d9f0
fetch ruby       tree-sitter/tree-sitter-ruby             v0.23.1 e7e49577ddc1f2de8e42d42353b477e338c15bbb95b2558e123ddc13d88789f0
fetch php        tree-sitter/tree-sitter-php              v0.25.1 1377ac7d40474e002af12fe098287e065fac6d818d43376dc6617dbc94836ad8

# grammar <name> <src dir> <highlights> <injections> <licenses>
# Query and license lists are space-separated <archive>:<path> entries;
# highlights are concatenated base language first, as Neovim and Helix do,
# since later patterns take precedence. (tree-sitter.json lists
# typescript's own queries before javascript's, an order from when
# earlier patterns won.)
grammar() {
  name=$1 src=$work/$2 out=$here/grammars/$1
  rm -rf "$out"
  mkdir -p "$out"
  objs=""
  for f in parser scanner; do
    [ -f "$src/$f.c" ] || continue
    zig cc -target wasm32-wasi -fPIC -Os -std=c11 -fvisibility=hidden -mno-extended-const \
      -I "$src" -c "$src/$f.c" -o "$work/$name-$f.o"
    objs="$objs $work/$name-$f.o"
  done
  # wazero lacks extended-const, which PIC data offsets would otherwise
  # use. Undefined libc symbols become env imports, resolved by the runtime.
  # shellcheck disable=SC2086
  zig wasm-ld -shared --experimental-pic --no-entry \
    --unresolved-symbols=import-dynamic --export="tree_sitter_$name" \
    --strip-debug $objs -o "$work/$name.wasm"
  gzip -9 -n -c "$work/$name.wasm" > "$out/$name.wasm.gz"

  concat "$3" "$out/highlights.scm"
  [ -z "$4" ] || concat "$4" "$out/injections.scm"
  for l in $5; do
    if [ "$l" = "${5%% *}" ]; then
      cp "$work/${l%%:*}/${l#*:}" "$out/LICENSE"
    else
      cp "$work/${l%%:*}/${l#*:}" "$out/LICENSE.${l%%:*}"
    fi
  done
}

concat() {
  : > "$2"
  for q in $1; do
    printf '; From %s/%s\n\n' "${q%%:*}" "${q#*:}" >> "$2"
    cat "$work/${q%%:*}/${q#*:}" >> "$2"
    printf '\n' >> "$2"
  done
}

grammar dockerfile dockerfile/src "dockerfile:queries/highlights.scm" "" "dockerfile:LICENSE"
grammar java java/src "java:queries/highlights.scm" "" "java:LICENSE"
grammar ruby ruby/src "ruby:queries/highlights.scm" "" "ruby:LICENSE"
grammar php php/php/src "php:queries/highlights.scm" \
  "php:queries/injections.scm php:queries/injections-text.scm" "php:LICENSE"
