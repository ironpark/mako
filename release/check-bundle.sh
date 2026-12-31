#!/bin/sh
# Checks the macOS .app bundle ggui build produced against ggui.toml (or a
# generated release config): bundle identifier, bundle version, code signature,
# executable, and native libraries.
set -eu

out="${1:-bin}"
cfg="${2:-ggui.toml}"

section_field() {
	awk -v sec="[$1]" -v key="$2" '
		{ line = $0; sub(/[[:space:]]*$/, "", line) }
		line == sec { in_sec = 1; next }
		/^\[/ { in_sec = 0 }
		in_sec && index($0, key " = \"") == 1 {
			sub(/^[^"]*"/, "")
			sub(/"[[:space:]]*$/, "")
			print
			exit
		}
	' "$cfg"
}

name=$(section_field app name)
id=$(section_field app id)
version="${3:-$(section_field app version)}"
arch=${4:-}
[ "$arch" != amd64 ] || arch=x86_64
renderer=$(section_field build renderer)
app="$out/$name.app"
plist="$app/Contents/Info.plist"

fail() { echo "check-bundle: $1" >&2; exit 1; }
[ -f "$plist" ] || fail "no bundle at $app"
case "$id" in
com.example.*|"") fail "ggui.toml's id is a placeholder: '$id'" ;;
esac

# Read a string key from Info.plist as plain text so this works on Linux too.
got() {
	awk -v key="<key>$1</key>" '
		found { gsub(/^[ \t]*<string>|<\/string>[ \t]*$/, ""); print; exit }
		index($0, key) { found = 1 }
	' "$plist"
}

[ "$(got CFBundleIdentifier)" = "$id" ] || fail "the bundle's identifier is $(got CFBundleIdentifier), not $id"
[ "$(got CFBundleShortVersionString)" = "$version" ] || fail "the bundle's version is $(got CFBundleShortVersionString), not $version"
[ -f "$app/Contents/_CodeSignature/CodeResources" ] || fail "the bundle is not signed, so macOS would call it damaged once downloaded"

exe="$app/Contents/MacOS/$(got CFBundleExecutable)"
[ -x "$exe" ] || fail "no executable at $exe"
makod="$app/Contents/MacOS/makod"
[ -x "$makod" ] || fail "no bundled daemon executable at $makod"
mako_core="$app/Contents/MacOS/mako-core"
[ -x "$mako_core" ] || fail "no bundled core executable at $mako_core"

for lib in libgostty_zigo.dylib libwasmtime.dylib; do
	[ -f "$app/Contents/Frameworks/$lib" ] || fail "missing Contents/Frameworks/$lib"
done

if [ "$renderer" = "zzfx" ]; then
	[ -f "$app/Contents/Frameworks/libzzfx_driver.dylib" ] || fail "the bundle has no Contents/Frameworks/libzzfx_driver.dylib"
fi

if command -v codesign >/dev/null 2>&1; then
	codesign --verify --deep --strict "$app" ||
		fail "codesign --verify --deep --strict failed for $app"

	for binary in "$exe" "$makod" "$mako_core" "$app"/Contents/Frameworks/*.dylib; do
		if [ -n "$arch" ]; then
			lipo "$binary" -verify_arch "$arch" || fail "$binary lacks the $arch slice"
		fi
		ents=$(codesign -d --entitlements - --xml "$binary" 2>/dev/null) || fail "cannot inspect $binary"
		case "$binary" in
		"$exe"|"$makod")
			printf '%s' "$ents" | tr -d '[:space:]' | grep -Fq '<key>com.apple.security.cs.allow-unsigned-executable-memory</key><true/>' ||
				fail "missing Wasmtime executable memory entitlement on $binary" ;;
		*)
			[ -z "$ents" ] || fail "unexpected entitlements on $binary" ;;
		esac
	done
fi

echo "check-bundle: $name $version ($id)"
