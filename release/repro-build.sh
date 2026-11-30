#!/bin/sh
# Deterministic build driver for mako releases and local verification.
#
# Usage:
#   release/repro-build.sh install-ggui [BINDIR]
#   release/repro-build.sh cli GOOS GOARCH VERSION OUTDIR
#   release/repro-build.sh package TARGET ARCH VERSION OUTDIR [GGUI_FLAGS...]
#   release/repro-build.sh verify-binary BINARY GOOS GOARCH
#
# Reads pinned toolchain settings from release/toolchain.env, normalizes umask,
# scrubs ambient environment variables, disables cgo for application builds,
# strips paths and build IDs, and packs archives with release/repro-pack.go
# using SOURCE_DATE_EPOCH so archives match bit for bit across hosts.
set -eu
umask 022

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
# shellcheck source=release/toolchain.env
. "$repo_root/release/toolchain.env"

go_bin=${GO:-go}
go_path=$(command -v "$go_bin") || { echo "repro-build: go not found on PATH" >&2; exit 1; }
gobin_dir=$(dirname -- "$go_path")
goproxy=${MAKO_GOPROXY:-$GOPROXY}
gosumdb=${MAKO_GOSUMDB:-$GOSUMDB}
toolchain="go$GO_VERSION"
gomodcache=${GOMODCACHE:-$("$go_bin" env GOMODCACHE)}
gocache=${GOCACHE:-$("$go_bin" env GOCACHE)}
home_dir=${HOME:-/tmp}
tmp_dir=${TMPDIR:-/tmp}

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
	' "$repo_root/ggui.toml"
}

app_name=$(section_field app name)
app_id=$(section_field app id)
app_version=$(section_field app version)
build_renderer=$(section_field build renderer)
[ -n "$app_name" ] || { echo "repro-build: ggui.toml has no [app] name" >&2; exit 1; }
[ -n "$app_id" ] || { echo "repro-build: ggui.toml has no [app] id" >&2; exit 1; }
[ -n "$app_version" ] || { echo "repro-build: ggui.toml has no [app] version" >&2; exit 1; }

resolve_epoch() {
	if [ -n "${SOURCE_DATE_EPOCH:-}" ]; then
		printf '%s\n' "$SOURCE_DATE_EPOCH"
		return
	fi
	git -C "$repo_root" log -1 --format=%ct
}

# Plain X.Y.Z numeric version for Info.plist, Windows PE version info, and
# Debian/RPM package metadata.
bundle_version_of() {
	v=$(printf '%s' "$1" | sed 's/^v//' | grep -oE '^[0-9]+(\.[0-9]+){0,2}' || true)
	if [ -n "$v" ]; then
		printf '%s\n' "$v"
	else
		printf '%s\n' "$app_version"
	fi
}

arch_goamd64() {
	case "$1" in
	linux) printf '%s\n' "$GOAMD64_LINUX" ;;
	windows) printf '%s\n' "$GOAMD64_WINDOWS" ;;
	*) printf '%s\n' "$GOAMD64_DEFAULT" ;;
	esac
}

arch_goarm64() {
	case "$1" in
	darwin|macos) printf '%s\n' "$GOARM64_DARWIN" ;;
	windows) printf '%s\n' "$GOARM64_WINDOWS" ;;
	*) printf '%s\n' "$GOARM64_LINUX" ;;
	esac
}

run_repro_pack() {
	env -i \
		PATH="$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
		HOME="$home_dir" \
		TMPDIR="$tmp_dir" \
		LC_ALL=C \
		TZ=UTC \
		GOMODCACHE="$gomodcache" \
		GOCACHE="$gocache" \
		GOENV=off \
		GOWORK=off \
		GO111MODULE=on \
		GOPROXY="$goproxy" \
		GOSUMDB="$gosumdb" \
		GOTOOLCHAIN="$toolchain" \
		GOTELEMETRY=off \
		GOFIPS140=off \
		GOEXPERIMENT= \
		GODEBUG= \
		GOFLAGS= \
		CGO_ENABLED=0 \
		${SYSTEMROOT:+SYSTEMROOT="$SYSTEMROOT"} \
		${USERPROFILE:+USERPROFILE="$USERPROFILE"} \
		${LOCALAPPDATA:+LOCALAPPDATA="$LOCALAPPDATA"} \
		"$go_bin" run "$repo_root/release/repro-pack.go" "$@"
}

verify_binary() {
	bin=$1
	want_os=$2
	want_arch=$3
	meta=$(GOTOOLCHAIN="$toolchain" "$go_bin" version -m "$bin")
	fail() {
		echo "repro-build: verify-binary failed for $bin: $1" >&2
		printf '%s\n' "$meta" >&2
		exit 1
	}
	printf '%s\n' "$meta" | head -n 1 | grep -Fq "$toolchain" || fail "expected toolchain $toolchain"
	printf '%s\n' "$meta" | grep -Fq -- "-buildmode=exe" || fail "expected -buildmode=exe"
	printf '%s\n' "$meta" | grep -Fq -- "-compiler=gc" || fail "expected -compiler=gc"
	printf '%s\n' "$meta" | grep -Fq -- "-trimpath=true" || fail "expected -trimpath=true"
	printf '%s\n' "$meta" | grep -Fq "CGO_ENABLED=0" || fail "expected CGO_ENABLED=0"
	printf '%s\n' "$meta" | grep -Fq "GOOS=$want_os" || fail "expected GOOS=$want_os"
	printf '%s\n' "$meta" | grep -Fq "GOARCH=$want_arch" || fail "expected GOARCH=$want_arch"
	if [ "$want_arch" = amd64 ]; then
		want_level="GOAMD64=$(arch_goamd64 "$want_os")"
		printf '%s\n' "$meta" | grep -Fq "$want_level" || fail "expected $want_level"
	elif [ "$want_arch" = arm64 ]; then
		want_level="GOARM64=$(arch_goarm64 "$want_os")"
		printf '%s\n' "$meta" | grep -Fq "$want_level" || fail "expected $want_level"
	else
		want_level="default"
	fi
	if printf '%s\n' "$meta" | grep -Eq '^[[:space:]]+build[[:space:]]+vcs\.'; then
		fail "unexpected VCS metadata embedded in binary"
	fi
	bid=$(GOTOOLCHAIN="$toolchain" "$go_bin" tool buildid "$bin")
	if [ -n "$bid" ]; then
		fail "expected empty Go build ID (-buildid=), got '$bid'"
	fi
	echo "verify-binary: $bin ($toolchain $want_os/$want_arch, $want_level, buildid=empty)"
}

cmd=${1:?usage: repro-build.sh <install-ggui|cli|package|verify-binary> ...}
shift

case "$cmd" in
install-ggui)
	bindir=${1:-$("$go_bin" env GOPATH)/bin}
	mkdir -p -- "$bindir"
	bindir_abs=$(CDPATH= cd -- "$bindir" && pwd)
	ggui_cgo=${GGUI_CGO:-0}
	exec env -i \
		PATH="$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
		HOME="$home_dir" \
		TMPDIR="$tmp_dir" \
		LC_ALL=C \
		TZ=UTC \
		GOMODCACHE="$gomodcache" \
		GOCACHE="$gocache" \
		GOBIN="$bindir_abs" \
		GOENV=off \
		GOWORK=off \
		GO111MODULE=on \
		GOPROXY="$goproxy" \
		GOSUMDB="$gosumdb" \
		GOTOOLCHAIN="$toolchain" \
		GOTELEMETRY=off \
		GOFIPS140=off \
		GOEXPERIMENT= \
		GODEBUG= \
		GOFLAGS= \
		CGO_ENABLED="$ggui_cgo" \
		${SYSTEMROOT:+SYSTEMROOT="$SYSTEMROOT"} \
		${USERPROFILE:+USERPROFILE="$USERPROFILE"} \
		${LOCALAPPDATA:+LOCALAPPDATA="$LOCALAPPDATA"} \
		"$go_bin" install \
			-trimpath \
			-pgo=off \
			-compiler=gc \
			-ldflags="-s -w -buildid=" \
			-- "github.com/ironpark/ggui/cmd/ggui@$GGUI_VERSION"
	;;

cli)
	goos=${1:?usage: repro-build.sh cli GOOS GOARCH VERSION OUTDIR}
	goarch=${2:?usage: repro-build.sh cli GOOS GOARCH VERSION OUTDIR}
	version=${3:?usage: repro-build.sh cli GOOS GOARCH VERSION OUTDIR}
	outdir=${4:?usage: repro-build.sh cli GOOS GOARCH VERSION OUTDIR}
	ver_plain="${version#v}"
	epoch=$(resolve_epoch)
	goamd64=$(arch_goamd64 "$goos")
	goarm64=$(arch_goarm64 "$goos")
	ext=""
	[ "$goos" = windows ] && ext=".exe"

	mkdir -p -- "$outdir"
	outdir_abs=$(CDPATH= cd -- "$outdir" && pwd)
	stage=$(mktemp -d)
	trap 'rm -rf "$stage"' EXIT

	ldflags="-s -w -buildid= -X github.com/ironpark/mako/internal/config.Version=$version"
	for bin in mako makod; do
		out_bin="$stage/${bin}${ext}"
		env -i \
			PATH="$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
			HOME="$home_dir" \
			TMPDIR="$tmp_dir" \
			LC_ALL=C \
			TZ=UTC \
			GOMODCACHE="$gomodcache" \
			GOCACHE="$gocache" \
			GOENV=off \
			GOWORK=off \
			GO111MODULE=on \
			GOPROXY="$goproxy" \
			GOSUMDB="$gosumdb" \
			GOTOOLCHAIN="$toolchain" \
			GOTELEMETRY=off \
			GOFIPS140=off \
			GOEXPERIMENT= \
			GODEBUG= \
			GOFLAGS= \
			CGO_ENABLED=0 \
			GOOS="$goos" \
			GOARCH="$goarch" \
			GOAMD64="$goamd64" \
			GOARM64="$goarm64" \
			${SYSTEMROOT:+SYSTEMROOT="$SYSTEMROOT"} \
			${USERPROFILE:+USERPROFILE="$USERPROFILE"} \
			${LOCALAPPDATA:+LOCALAPPDATA="$LOCALAPPDATA"} \
			"$go_bin" build \
				-C "$repo_root" \
				-mod=readonly \
				-pgo=off \
				-buildvcs=false \
				-trimpath \
				-buildmode=exe \
				-compiler=gc \
				-ldflags="$ldflags" \
				-o "$out_bin" \
				"./cmd/$bin"
		verify_binary "$out_bin" "$goos" "$goarch"
	done

	host_os=$(GOTOOLCHAIN="$toolchain" "$go_bin" env GOHOSTOS)
	host_arch=$(GOTOOLCHAIN="$toolchain" "$go_bin" env GOHOSTARCH)
	if [ "$host_os/$host_arch" = "$goos/$goarch" ]; then
		ver_out=$("$stage/makod${ext}" -version)
		echo "makod -version: $ver_out"
		if [ "$ver_out" != "makod $version" ]; then
			echo "repro-build: makod -version returned '$ver_out', expected 'makod $version'" >&2
			exit 1
		fi
	fi

	cp "$repo_root/README.md" "$stage/README.md"
	name="mako-cli-${ver_plain}-${goos}-${goarch}"
	if [ "$goos" = windows ]; then
		zip_stage=$(mktemp -d)
		trap 'rm -rf "$stage" "$zip_stage"' EXIT
		mkdir -p "$zip_stage/$name"
		cp -f "$stage/mako.exe" "$stage/makod.exe" "$stage/README.md" "$zip_stage/$name/"
		archive="$outdir_abs/${name}.zip"
		rm -f "$archive"
		run_repro_pack zip "$epoch" "$archive" "$zip_stage"
	else
		archive="$outdir_abs/${name}.tar.gz"
		rm -f "$archive"
		run_repro_pack tar "$epoch" "$archive" "$stage" "$name"
	fi
	echo "built: $archive"
	;;

package)
	target=${1:?usage: repro-build.sh package TARGET ARCH VERSION OUTDIR [GGUI_FLAGS...]}
	arch=${2:?usage: repro-build.sh package TARGET ARCH VERSION OUTDIR [GGUI_FLAGS...]}
	version=${3:?usage: repro-build.sh package TARGET ARCH VERSION OUTDIR [GGUI_FLAGS...]}
	outdir=${4:?usage: repro-build.sh package TARGET ARCH VERSION OUTDIR [GGUI_FLAGS...]}
	shift 4

	ver_plain="${version#v}"
	bver=$(bundle_version_of "$version")

	if [ -n "${GGUI:-}" ]; then
		ggui_bin=$GGUI
	elif [ -x "$("$go_bin" env GOPATH)/bin/ggui" ]; then
		ggui_bin="$("$go_bin" env GOPATH)/bin/ggui"
	else
		ggui_bin=$(command -v ggui 2>/dev/null || true)
	fi
	[ -n "$ggui_bin" ] && [ -x "$ggui_bin" ] || {
		echo "repro-build: ggui not found; run ./release/repro-build.sh install-ggui first" >&2
		exit 1
	}

	ggui_meta=$(GOTOOLCHAIN="$toolchain" "$go_bin" version -m "$ggui_bin")
	if ! printf '%s\n' "$ggui_meta" | awk -v ver="$GGUI_VERSION" '$1 == "mod" && $2 == "github.com/ironpark/ggui/cmd/ggui" && $3 == ver { found = 1 } END { exit !found }'; then
		echo "repro-build: $ggui_bin does not match pinned ggui $GGUI_VERSION; run ./release/repro-build.sh install-ggui" >&2
		exit 1
	fi

	ggui_dir=$(dirname -- "$ggui_bin")
	epoch=$(resolve_epoch)
	goamd64=$(arch_goamd64 "$target")
	goarm64=$(arch_goarm64 "$target")
	mkdir -p -- "$outdir"
	outdir_abs=$(CDPATH= cd -- "$outdir" && pwd)

	cfg_tmp=""
	zip_stage=""
	cleanup_package() {
		if [ -n "$cfg_tmp" ]; then
			rm -f "$cfg_tmp"
		fi
		if [ -n "$zip_stage" ]; then
			rm -rf "$zip_stage"
		fi
	}
	trap cleanup_package EXIT
	if [ "$bver" = "$app_version" ]; then
		cfg_file="$repo_root/ggui.toml"
	else
		cfg_tmp=$(mktemp "$repo_root/.ggui-release.XXXXXX")
		sed -E "s/^version = \".*\"/version = \"${bver}\"/" "$repo_root/ggui.toml" > "$cfg_tmp"
		cfg_file="$cfg_tmp"
	fi

	run_ggui() {
		env -i \
			PATH="$ggui_dir:$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
			HOME="$home_dir" \
			TMPDIR="$tmp_dir" \
			LC_ALL=C \
			TZ=UTC \
			SOURCE_DATE_EPOCH="$epoch" \
			GOMODCACHE="$gomodcache" \
			GOCACHE="$gocache" \
			GOENV=off \
			GOWORK=off \
			GO111MODULE=on \
			GOPROXY="$goproxy" \
			GOSUMDB="$gosumdb" \
			GOTOOLCHAIN="$toolchain" \
			GOTELEMETRY=off \
			GOFIPS140=off \
			GOEXPERIMENT= \
			GODEBUG= \
			GOFLAGS="-mod=readonly -pgo=off -buildvcs=false" \
			CGO_ENABLED=0 \
			GOARCH="$arch" \
			GOAMD64="$goamd64" \
			GOARM64="$goarm64" \
			${SYSTEMROOT:+SYSTEMROOT="$SYSTEMROOT"} \
			${USERPROFILE:+USERPROFILE="$USERPROFILE"} \
			${LOCALAPPDATA:+LOCALAPPDATA="$LOCALAPPDATA"} \
			${GGUI_P12_BASE64:+GGUI_P12_BASE64="$GGUI_P12_BASE64"} \
			${GGUI_P12_PASSWORD:+GGUI_P12_PASSWORD="$GGUI_P12_PASSWORD"} \
			${GGUI_NOTARY_PASSWORD:+GGUI_NOTARY_PASSWORD="$GGUI_NOTARY_PASSWORD"} \
			"$ggui_bin" "$@"
	}

	ldflags="-buildid= -X github.com/ironpark/mako/internal/config.Version=$version"

	case "$target" in
	macos)
		(
			cd "$repo_root"
			run_ggui build --target macos --dmg --config "$cfg_file" --out "$outdir_abs" --ldflags "$ldflags" "$@" ./cmd/mako-gui
			"$repo_root/release/check-bundle.sh" "$outdir_abs" "$cfg_file"
		)
		verify_binary "$outdir_abs/$app_name.app/Contents/MacOS/mako-gui" darwin "$arch"
		dmg="mako-${ver_plain}-macos-${arch}.dmg"
		mv -f "$outdir_abs/$app_name.dmg" "$outdir_abs/$dmg"
		;;
	windows)
		zip_stage=$(mktemp -d)
		win_extra=$(mktemp -d)
		cleanup_win() {
			rm -rf "$win_extra"
			cleanup_package
		}
		trap cleanup_win EXIT
		env -i \
			PATH="$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
			HOME="$home_dir" \
			TMPDIR="$tmp_dir" \
			LC_ALL=C \
			TZ=UTC \
			GOMODCACHE="$gomodcache" \
			GOCACHE="$gocache" \
			GOENV=off \
			GOWORK=off \
			GO111MODULE=on \
			GOPROXY="$goproxy" \
			GOSUMDB="$gosumdb" \
			GOTOOLCHAIN="$toolchain" \
			GOTELEMETRY=off \
			GOFIPS140=off \
			GOEXPERIMENT= \
			GODEBUG= \
			GOFLAGS= \
			CGO_ENABLED=0 \
			GOOS=windows \
			GOARCH="$arch" \
			GOAMD64="$goamd64" \
			GOARM64="$goarm64" \
			${SYSTEMROOT:+SYSTEMROOT="$SYSTEMROOT"} \
			${USERPROFILE:+USERPROFILE="$USERPROFILE"} \
			${LOCALAPPDATA:+LOCALAPPDATA="$LOCALAPPDATA"} \
			"$go_bin" build \
				-C "$repo_root" \
				-mod=readonly \
				-pgo=off \
				-buildvcs=false \
				-trimpath \
				-buildmode=exe \
				-compiler=gc \
				-ldflags="-s -w $ldflags" \
				-o "$win_extra/makod.exe" \
				./cmd/makod
		verify_binary "$win_extra/makod.exe" windows "$arch"
		(
			cd "$repo_root"
			run_ggui build --target windows --installer --installer-extra-dir "$win_extra" --config "$cfg_file" --out "$outdir_abs" --ldflags "$ldflags" "$@" ./cmd/mako-gui
		)
		exe="$outdir_abs/$app_name.exe"
		dll="$outdir_abs/ggfx_driver.dll"
		setup_raw="$outdir_abs/$app_name-Setup.exe"
		if [ ! -f "$dll" ] && [ "$build_renderer" = zig ]; then
			echo "repro-build: expected $dll beside $exe for renderer=zig" >&2
			exit 1
		fi
		if [ ! -f "$setup_raw" ]; then
			echo "repro-build: expected $setup_raw from ggui build --target windows --installer" >&2
			exit 1
		fi
		verify_binary "$exe" windows "$arch"
		verify_binary "$setup_raw" windows "$arch"
		setup="$outdir_abs/mako-${ver_plain}-windows-${arch}-setup.exe"
		mv -f "$setup_raw" "$setup"
		cp -f "$exe" "$zip_stage/$app_name.exe"
		cp -f "$win_extra/makod.exe" "$zip_stage/makod.exe"
		if [ -f "$dll" ]; then
			cp -f "$dll" "$zip_stage/ggfx_driver.dll"
		fi
		cp -f "$repo_root/README.md" "$zip_stage/README.md"
		zip="$outdir_abs/mako-${ver_plain}-windows-${arch}.zip"
		rm -f "$zip"
		run_repro_pack zip "$epoch" "$zip" "$zip_stage"
		;;
	linux)
		(
			cd "$repo_root"
			run_ggui build --target linux --format deb,rpm --config "$cfg_file" --out "$outdir_abs" --ldflags "$ldflags" "$@" ./cmd/mako-gui
		)
		tree="$outdir_abs/mako-linux-$arch"
		if [ "$build_renderer" = zig ] && [ ! -f "$tree/usr/lib/mako/libggfx_driver.so" ]; then
			echo "repro-build: expected $tree/usr/lib/mako/libggfx_driver.so for renderer=zig" >&2
			exit 1
		fi
		verify_binary "$tree/usr/bin/mako" linux "$arch"
		env -i \
			PATH="$gobin_dir:/usr/local/bin:/usr/bin:/bin" \
			HOME="$home_dir" \
			TMPDIR="$tmp_dir" \
			LC_ALL=C \
			TZ=UTC \
			GOMODCACHE="$gomodcache" \
			GOCACHE="$gocache" \
			GOENV=off \
			GOWORK=off \
			GO111MODULE=on \
			GOPROXY="$goproxy" \
			GOSUMDB="$gosumdb" \
			GOTOOLCHAIN="$toolchain" \
			GOTELEMETRY=off \
			GOFIPS140=off \
			GOEXPERIMENT= \
			GODEBUG= \
			GOFLAGS= \
			CGO_ENABLED=0 \
			GOOS=linux \
			GOARCH="$arch" \
			GOAMD64="$goamd64" \
			GOARM64="$goarm64" \
			"$go_bin" build \
				-C "$repo_root" \
				-mod=readonly \
				-pgo=off \
				-buildvcs=false \
				-trimpath \
				-buildmode=exe \
				-compiler=gc \
				-ldflags="-s -w $ldflags" \
				-o "$tree/usr/bin/makod" \
				./cmd/makod
		verify_binary "$tree/usr/bin/makod" linux "$arch"
		tarball="$outdir_abs/mako-${ver_plain}-linux-${arch}.tar.gz"
		rm -f "$tarball"
		run_repro_pack tar "$epoch" "$tarball" "$tree"
		if [ "$ver_plain" != "$bver" ]; then
			deb_raw="$outdir_abs/mako_${bver}_${arch}.deb"
			if [ -f "$deb_raw" ]; then
				mv -f "$deb_raw" "$outdir_abs/mako_${ver_plain}_${arch}.deb"
			fi
			case "$arch" in
			amd64) rpm_arch="x86_64" ;;
			arm64) rpm_arch="aarch64" ;;
			*) rpm_arch="$arch" ;;
			esac
			rpm_raw="$outdir_abs/mako-${bver}-1.${rpm_arch}.rpm"
			if [ -f "$rpm_raw" ]; then
				mv -f "$rpm_raw" "$outdir_abs/mako-${ver_plain}-1.${rpm_arch}.rpm"
			fi
		fi
		;;
	*)
		echo "repro-build: unknown target '$target' (expected macos, windows, or linux)" >&2
		exit 1
		;;
	esac
	;;

verify-binary)
	bin=${1:?usage: repro-build.sh verify-binary BINARY GOOS GOARCH}
	want_os=${2:?usage: repro-build.sh verify-binary BINARY GOOS GOARCH}
	want_arch=${3:?usage: repro-build.sh verify-binary BINARY GOOS GOARCH}
	verify_binary "$bin" "$want_os" "$want_arch"
	;;

*)
	echo "repro-build: unknown command '$cmd'" >&2
	exit 1
	;;
esac
