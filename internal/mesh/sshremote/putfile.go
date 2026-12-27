package sshremote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// StatFunc defines the POSIX sh function _stat, which reads the file $1, or
// the one a link names, into _mode, its permission bits in octal, _size,
// _own, its uid:gid, and _mtime, its seconds and their nine digits of
// fraction. A host has GNU's or busybox's stat, or BSD's, or neither, whose
// ls and date then tell it to the second. Whichever it is, the time reads
// the same each time, so one read can be held against another.
const StatFunc = `_stat() {
  _own= _mtime= _frac=
  if _s="$(LC_ALL=C stat -L -c '%a %s %u:%g %Y %y' -- "$1" 2>/dev/null)"; then
    set -- $_s
    _mode="$1" _size="$2" _own="$3" _mtime="$4"
    case "$6" in *.*) _frac="${6#*.}" ;; esac
  elif _s="$(LC_ALL=C stat -L -f '%Lp %z %u:%g %Fm' -- "$1" 2>/dev/null)"; then
    set -- $_s
    _mode="$1" _size="$2" _own="$3" _mtime="${4%.*}"
    case "$4" in *.*) _frac="${4#*.}" ;; esac
  else
    _mtime="$(date -r "$1" +%s 2>/dev/null)" || _mtime=
    set -- $(LC_ALL=C ls -Lldn -- "$1")
    _size="$5" _own="$3:$4" _s="${1#?}" _mode=
    for _i in 1 2 3; do
      _b=0
      case "$_s" in r*) _b=4 ;; esac
      case "$_s" in ?w*) _b=$((_b + 2)) ;; esac
      case "$_s" in ??[xst]*) _b=$((_b + 1)) ;; esac
      _mode="$_mode$_b" _s="${_s#???}"
    done
  fi
  case "$_mode" in ????*) _mode="${_mode#"${_mode%???}"}" ;; esac
  _frac="${_frac}000000000"
  [ -z "$_mtime" ] || _mtime="$_mtime.${_frac%"${_frac#?????????}"}"
}`

// StatLine prints what _stat read, for ParseStat, with the path it is of.
const StatLine = `printf 'STAT=%s %s %s %s\n' "$_mode" "$_size" "${_mtime:--}" "$_p"`

// FileStat is a remote file as StatFunc reads it.
type FileStat struct {
	Path    string
	Size    int64
	Mode    uint32
	ModTime time.Time // zero where the host cannot tell it
}

// ParseStat reads StatLine's line, the last of a script's output, after
// anything the user's startup files print.
func ParseStat(out string) (FileStat, error) {
	_, line, _ := strings.Cut(out, "STAT=")
	f := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 4)
	if len(f) != 4 {
		return FileStat{}, fmt.Errorf("unexpected answer from the remote host: %q", out)
	}
	mode, err1 := strconv.ParseUint(f[0], 8, 32)
	size, err2 := strconv.ParseInt(f[1], 10, 64)
	var mod time.Time
	var err3 error
	if f[2] != "-" {
		mod, err3 = parseStamp(f[2])
	}
	if err := errors.Join(err1, err2, err3); err != nil {
		return FileStat{}, fmt.Errorf("unexpected answer from the remote host: %w", err)
	}
	return FileStat{Path: f[3], Size: size, Mode: uint32(mode), ModTime: mod}, nil
}

// stamp is t as StatFunc writes a time.
func stamp(t time.Time) string { return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond()) }

func parseStamp(s string) (time.Time, error) {
	secs, frac, _ := strings.Cut(s, ".")
	sec, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	nsec, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(sec, nsec), nil
}

// Put is what PutFile writes, and to where.
type Put struct {
	Path string
	Data io.Reader
	Size int64 // what Data holds
	// Offset, unless 0, adds Data to the end of the file, which must be
	// that long; or else Data replaces the file.
	Offset int64
	// Mode is the file's permission bits. With 0 a file keeps its own, and
	// a new one has the remote user's default.
	Mode uint32
	// ModTime, unless zero, leaves alone a file changed since then.
	ModTime time.Time
	// ReplaceLink puts the file in a link's place, rather than in that of
	// the file the link names.
	ReplaceLink bool
	// PrivateDir makes the file's folder this user's alone.
	PrivateDir bool
}

// PutFile writes a file on h. What is sent goes to a file beside it first,
// and into its place only once it is there whole: to the remote command a
// connection lost halfway is the end of its input like any other, so it is
// told how much to expect. A write that fails leaves the file as it was.
func PutFile(ctx context.Context, h config.SSHHost, controlPath string, p Put) (FileStat, error) {
	out, err := RunSSHStdin(ctx, h, controlPath, putScript(p), p.Data)
	if err != nil {
		return FileStat{}, err
	}
	st, err := ParseStat(string(out))
	if err != nil && strings.HasSuffix(string(out), putChanged+"\n") {
		return FileStat{}, &protocol.CodedError{Code: protocol.CodeChanged, Message: "the file changed on disk since it was read"}
	}
	return st, err
}

// putChanged is the line putScript prints, and no other, for a file changed
// since Put.ModTime.
const putChanged = "CHANGED"

func putScript(p Put) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("set -e")
	line("%s", StatFunc)
	line("_fail() { echo \"$1\" >&2; exit 1; }")
	line("_p=%s", ShellQuote(p.Path))
	line("%s", ShellExpandRemotePath("_p", `"$HOME"`))
	line(`_f="$_p"`)
	if !p.ReplaceLink {
		line(`_n=0
while [ -L "$_f" ]; do
  _n=$((_n + 1))
  [ "$_n" -le 40 ] || _fail "too many levels of symbolic links"
  _l="$(readlink "$_f")"
  case "$_l" in /*) _f="$_l" ;; *) _f="$(dirname -- "$_f")/$_l" ;; esac
done`)
	}
	line(`[ ! -d "$_f" ] || _fail "a directory is not a file"`)
	line(`[ ! -e "$_f" ] || [ -f "$_f" ] || _fail "not a regular file"`)
	line(`_d="$(dirname -- "$_f")"`)
	if p.Offset == 0 {
		line(`mkdir -p -- "$_d"`)
		if p.PrivateDir {
			line(`chmod 700 "$_d"`)
		}
	} else {
		line(`[ -f "$_f" ] || _fail "no such file"`)
	}

	// Its name is random, and not followed if it is there. The signals are
	// caught for the file to be removed; PIPE, which saying why gets once the
	// connection is gone, ends some shells before they have, so it is ignored.
	line(`_t="$_d/.mako-%s"`, rand.Text())
	line(`trap 'rm -f -- "$_t"' EXIT
trap 'exit 1' HUP INT TERM
trap '' PIPE
(umask 077; set -C; cat > "$_t")
_got="$(wc -c < "$_t" | tr -d ' ')"`)
	line(`[ "$_got" = %d ] || _fail "the connection was lost: only $_got of %d bytes arrived"`, p.Size, p.Size)

	if p.Offset > 0 {
		line(`_have="$(wc -c < "$_f" | tr -d ' ')"
[ "$_have" = %d ] || _fail "$(basename -- "$_f") is $_have bytes long, not %d"
cat "$_t" >> "$_f"`, p.Offset, p.Offset)
	} else {
		line(`if [ -e "$_f" ]; then
  _stat "$_f"`)
		if !p.ModTime.IsZero() {
			line(`  [ "$_mtime" = %s ] || { echo %s; exit 0; }`, stamp(p.ModTime), putChanged)
		}
		// The owner is kept where this user may give files away, or else
		// the group where they are in it.
		line(`  chown "$_own" "$_t" 2>/dev/null || chgrp "${_own#*:}" "$_t" 2>/dev/null || :
else
  _mode="$(printf '%%o' $((0666 & ~0$(umask))))"
fi`)
		if p.Mode != 0 {
			line(`_mode=%o`, p.Mode)
		}
		line(`chmod "$_mode" "$_t"
mv -f -- "$_t" "$_f"`)
	}
	line(`_stat "$_f"`)
	line("%s", StatLine)
	return b.String()
}
