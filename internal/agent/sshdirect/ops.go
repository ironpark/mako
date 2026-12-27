package sshdirect

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	maxRemoteRead  = 4 << 20
	maxRemoteImage = 5 << 20
)

// ListDir lists entries of dirPath on the remote SSH host. Leading "~" is
// expanded against remoteHome.
func ListDir(ctx context.Context, h config.SSHHost, controlPath, remoteHome, dirPath string) (*protocol.Dir, error) {
	target := sshremote.ExpandRemotePath(dirPath, remoteHome)
	if target == "" {
		target = "~"
	}
	// Use python3 when present for exact, fast, NUL-free metadata; otherwise
	// fall back to portable POSIX sh + ls/stat.
	script := fmt.Sprintf(`%s; _p=%s
%s
if [ ! -d "$_p" ]; then echo "not a directory: $_p" >&2; exit 1; fi
_abs="$(cd "$_p" 2>/dev/null && pwd -P)" || _abs="$_p"
printf 'PATH=%%s\n' "$_abs"
if command -v python3 >/dev/null 2>&1; then
  python3 - "$_abs" <<'PY'
import os, sys
root = sys.argv[1]
try:
    it = list(os.scandir(root))
except Exception as e:
    sys.stderr.write(str(e) + "\n")
    sys.exit(1)
for e in it:
    try:
        is_link = e.is_symlink()
        st = os.stat(e.path) if is_link else e.stat(follow_symlinks=False)
        is_dir = e.is_dir(follow_symlinks=True)
        size = 0 if is_dir else st.st_size
        mtime = int(st.st_mtime)
        mode = st.st_mode & 0o777
    except OSError:
        is_dir, is_link, size, mtime, mode = False, e.is_symlink(), 0, 0, 0
    name = e.name.replace("\n", "")
    print(f"E\t{1 if is_dir else 0}\t{1 if is_link else 0}\t{size}\t{mtime}\t{mode}\t{name}")
PY
else
  for _f in "$_abs"/* "$_abs"/.[!.]* "$_abs"/..?*; do
    [ -e "$_f" ] || [ -L "$_f" ] || continue
    _n="${_f##*/}"
    _d=0; [ -d "$_f" ] && _d=1
    _l=0; [ -L "$_f" ] && _l=1
    _s=0; [ "$_d" = "0" ] && _s="$(wc -c < "$_f" 2>/dev/null | tr -d ' ' || echo 0)"
    printf 'E\t%%s\t%%s\t%%s\t0\t0\t%%s\n' "$_d" "$_l" "$_s" "$_n"
  done
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_p", `"$HOME"`))

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	return parseListDirOutput(string(out), target), nil
}

func parseListDirOutput(raw, fallbackPath string) *protocol.Dir {
	dir := &protocol.Dir{Path: fallbackPath}
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if p, ok := strings.CutPrefix(line, "PATH="); ok {
			dir.Path = p
			continue
		}
		if !strings.HasPrefix(line, "E\t") {
			continue
		}
		parts := strings.SplitN(line, "\t", 7)
		var namePart string
		var mode uint64
		if len(parts) == 7 {
			mode, _ = strconv.ParseUint(parts[5], 10, 32)
			namePart = parts[6]
		} else if len(parts) == 6 {
			namePart = parts[5]
		}
		if namePart == "" {
			continue
		}
		size, _ := strconv.ParseInt(parts[3], 10, 64)
		mtime, _ := strconv.ParseInt(parts[4], 10, 64)
		entry := &protocol.DirEntry{
			Name: namePart,
			Dir:  parts[1] == "1",
			Link: parts[2] == "1",
			Size: size,
			Mode: uint32(mode) & 0o777,
		}
		if mtime > 0 {
			entry.ModTime = timestamppb.New(time.Unix(mtime, 0))
		}
		dir.Entries = append(dir.Entries, entry)
	}
	sort.Slice(dir.Entries, func(i, j int) bool {
		a, b := dir.Entries[i], dir.Entries[j]
		if a.GetDir() != b.GetDir() {
			return a.GetDir()
		}
		return strings.ToLower(a.GetName()) < strings.ToLower(b.GetName())
	})
	return dir
}

// ReadFile reads a file (or raw byte chunk / image) from the remote SSH host.
func ReadFile(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.ReadFile) (*protocol.File, error) {
	target := sshremote.ExpandRemotePath(req.GetPath(), remoteHome)
	limit := int(req.GetMax())
	if req.GetImage() {
		limit = maxRemoteImage
	} else if limit <= 0 || limit > maxRemoteRead {
		limit = maxRemoteRead
	}

	// First stat the file to get size and mtime.
	statScript := fmt.Sprintf(`_p=%s
%s
if [ ! -f "$_p" ]; then echo "file not found: $_p" >&2; exit 1; fi
if command -v python3 >/dev/null 2>&1; then
  python3 - "$_p" <<'PY'
import os, sys
st = os.stat(sys.argv[1])
print(f"{st.st_size}\t{int(st.st_mtime)}\t{st.st_mode & 0o777}\t{os.path.realpath(sys.argv[1])}")
PY
else
  _sz="$(wc -c < "$_p" | tr -d ' ')"
  printf '%%s\t0\t0\t%%s\n' "$_sz" "$_p"
fi`, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_p", `"$HOME"`))

	statOut, err := sshremote.RunSSH(ctx, h, controlPath, statScript)
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(strings.TrimSpace(string(statOut)), "\t", 4)
	if len(parts) < 2 {
		return nil, fmt.Errorf("failed to stat remote file %q", target)
	}
	size, _ := strconv.ParseInt(parts[0], 10, 64)
	mtime, _ := strconv.ParseInt(parts[1], 10, 64)
	var fileMode uint64
	resolvedPath := target
	if len(parts) == 4 {
		fileMode, _ = strconv.ParseUint(parts[2], 10, 32)
		if parts[3] != "" {
			resolvedPath = parts[3]
		}
	} else if len(parts) == 3 && parts[2] != "" {
		resolvedPath = parts[2]
	}

	offset := req.GetOffset()
	if req.GetRaw() && offset < 0 {
		offset = max(size+offset, 0)
	}
	if offset < 0 {
		offset = 0
	}
	if req.GetImage() && size > maxRemoteImage {
		return nil, fmt.Errorf("image exceeds %d MB limit", maxRemoteImage>>20)
	}

	// Read bytes from offset up to limit+1 so we know if truncated.
	readCount := limit + 1
	if req.GetRaw() || req.GetImage() {
		readCount = limit
	}
	// Open the file as stdin so unreadable/missing files always fail, seek in
	// place with dd count=0 (which lseeks regular files without copying bytes
	// and handles >4 GiB offsets on macOS, GNU, and BusyBox), and let head own
	// both the payload and the exit status without a pipeline masking errors.
	var readScript string
	switch {
	case offset >= size:
		readScript = fmt.Sprintf(`_p=%s
%s
exec <"$_p" || exit 1`, sshremote.ShellQuote(resolvedPath), sshremote.ShellExpandRemotePath("_p", `"$HOME"`))
	case offset > 0:
		readScript = fmt.Sprintf(`_p=%s
%s
exec <"$_p" || exit 1
dd bs=1 skip=%d count=0 2>/dev/null || exit 1
head -c %d`, sshremote.ShellQuote(resolvedPath), sshremote.ShellExpandRemotePath("_p", `"$HOME"`), offset, readCount)
	default:
		readScript = fmt.Sprintf(`_p=%s
%s
exec <"$_p" || exit 1
head -c %d`, sshremote.ShellQuote(resolvedPath), sshremote.ShellExpandRemotePath("_p", `"$HOME"`), readCount)
	}

	data, err := sshremote.RunSSH(ctx, h, controlPath, readScript)
	if err != nil {
		return nil, err
	}

	res := &protocol.File{
		Path: resolvedPath,
		Size: size,
		Mode: uint32(fileMode) & 0o777,
	}
	if mtime > 0 {
		res.ModTime = timestamppb.New(time.Unix(mtime, 0))
	}
	if req.GetRaw() || req.GetImage() {
		res.Data = data
		res.Truncated = offset+int64(len(data)) < size
		return res, nil
	}
	if len(data) > limit {
		res.Truncated = true
		data = data[:limit]
	}
	if isBinaryData(data) {
		res.Binary = true
		return res, nil
	}
	res.Data = data
	return res, nil
}

func isBinaryData(data []byte) bool {
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	return len(sample) > 0 && !utf8.Valid(sample)
}

// WriteFile writes or appends bytes to a file on the remote SSH host.
func WriteFile(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.WriteFile) (*protocol.File, error) {
	target, err := sshremote.ValidateRemoteFileOpPath(req.GetPath())
	if err != nil {
		return nil, err
	}
	var script string
	if req.GetOffset() > 0 {
		// Append chunk at offset for chunked uploads.
		script = fmt.Sprintf(`set -e
_p=%s
cat >> "$_p"
_sz="$(wc -c < "$_p" | tr -d ' ')"
printf '%%s\n' "$_sz"`, sshremote.ShellQuote(target))
	} else if perm := req.GetMode() & 0o777; perm != 0 {
		script = fmt.Sprintf(`set -e
_p=%s
mkdir -p -- "$(dirname -- "$_p")"
_tmp="$_p.mako.tmp.$$"
trap 'rm -f -- "$_tmp"' EXIT
(umask 077 && cat > "$_tmp")
chmod %o "$_tmp"
mv -f -- "$_tmp" "$_p"
trap - EXIT
_sz="$(wc -c < "$_p" | tr -d ' ')"
printf '%%s\n' "$_sz"`, sshremote.ShellQuote(target), perm)
	} else {
		// With Mode == 0, preserve an existing file's permissions in place and
		// let newly created files inherit the remote shell's default umask.
		script = fmt.Sprintf(`set -e
_p=%s
mkdir -p -- "$(dirname -- "$_p")"
cat > "$_p"
_sz="$(wc -c < "$_p" | tr -d ' ')"
printf '%%s\n' "$_sz"`, sshremote.ShellQuote(target))
	}
	out, err := sshremote.RunSSHStdin(ctx, h, controlPath, script, bytes.NewReader(req.GetData()))
	if err != nil {
		return nil, err
	}
	size, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return &protocol.File{
		Path:    target,
		Size:    size,
		ModTime: timestamppb.Now(),
		Mode:    req.GetMode() & 0o777,
	}, nil
}

// FileOp performs create, mkdir, rename, delete, or copy on the remote SSH host.
func FileOp(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.FileOp) (*protocol.File, error) {
	p, err := sshremote.ValidateRemoteFileOpPath(req.GetPath())
	if err != nil {
		return nil, err
	}
	var to string
	var script string
	switch req.GetOp() {
	case protocol.FileCreate:
		script = fmt.Sprintf(`_p=%s; [ ! -e "$_p" ] || { echo "already exists" >&2; exit 1; }; mkdir -p -- "$(dirname -- "$_p")" && : > "$_p"`, sshremote.ShellQuote(p))
	case protocol.FileMkdir:
		script = fmt.Sprintf(`_p=%s; [ ! -e "$_p" ] || { echo "already exists" >&2; exit 1; }; mkdir -p -- "$_p"`, sshremote.ShellQuote(p))
	case protocol.FileRename:
		to, err = sshremote.ValidateRemoteFileOpPath(req.GetTo())
		if err != nil {
			return nil, err
		}
		perm := req.GetMode() & 0o777
		mtimeNS := req.GetMtimeUnixNano()
		metaSnippet := ""
		if mtimeNS != 0 || perm != 0 {
			var b strings.Builder
			b.WriteString("\nif [ -L \"$_p\" ]; then echo \"cannot apply mode or mtime to symlink\" >&2; exit 1; fi\n")
			b.WriteString("if command -v python3 >/dev/null 2>&1; then\n")
			fmt.Fprintf(&b, "  python3 -c 'import os, sys\np, m, ns = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])\nif os.path.islink(p):\n    sys.exit(1)\nif ns != 0:\n    os.utime(p, ns=(ns, ns))\nif m != 0:\n    os.chmod(p, m)\n' \"$_p\" %d %d\n", perm, mtimeNS)
			b.WriteString("else\n")
			if mtimeNS != 0 {
				tm := time.Unix(0, mtimeNS).UTC()
				if y := tm.Year(); y >= 1970 && y <= 9999 {
					fmt.Fprintf(&b, "  TZ=UTC0 touch -m -t %s \"$_p\"\n", tm.Format("200601021504.05"))
				}
			}
			if perm != 0 {
				fmt.Fprintf(&b, "  chmod %o \"$_p\"\n", perm)
			}
			b.WriteString("fi")
			metaSnippet = b.String()
		}
		if req.GetReplace() {
			script = fmt.Sprintf(`set -e
_p=%s; _to=%s
if [ -d "$_to" ] && [ ! -L "$_to" ]; then echo "destination is a directory" >&2; exit 1; fi
if [ -e "$_to" ] && [ -d "$_p" ] && [ ! -L "$_p" ]; then echo "cannot replace file with directory" >&2; exit 1; fi
mkdir -p -- "$(dirname -- "$_to")"%s
if command -v python3 >/dev/null 2>&1; then
  python3 -c 'import os, sys; os.replace(sys.argv[1], sys.argv[2])' "$_p" "$_to"
else
  if [ -L "$_to" ] && [ -d "$_to" ]; then rm -f -- "$_to"; fi
  mv -f -- "$_p" "$_to"
fi`, sshremote.ShellQuote(p), sshremote.ShellQuote(to), metaSnippet)
		} else {
			script = fmt.Sprintf(`set -e
_p=%s; _to=%s
[ ! -e "$_to" ] && [ ! -L "$_to" ] || { echo "destination exists" >&2; exit 1; }
mkdir -p -- "$(dirname -- "$_to")"%s
mv -- "$_p" "$_to"`, sshremote.ShellQuote(p), sshremote.ShellQuote(to), metaSnippet)
		}
	case protocol.FileDelete:
		if home := strings.TrimSpace(remoteHome); home != "" && sshremote.IsRemoteAbsPath(home) && sshremote.SameRemotePath(p, home) {
			return nil, errors.New("not the home directory")
		}
		script = fmt.Sprintf(`_p=%s; _h="${HOME%%/}"; [ -n "$_h" ] && [ "$_p" = "$_h" ] && { echo "not the home directory" >&2; exit 1; }; rm -rf -- "$_p"`, sshremote.ShellQuote(p))
	case protocol.FileCopy:
		to, err = sshremote.ValidateRemoteFileOpPath(req.GetTo())
		if err != nil {
			return nil, err
		}
		if sshremote.IsRemoteSubPath(to, p) {
			return nil, errors.New("a folder cannot be copied into itself")
		}
		script = fmt.Sprintf(`_p=%s; _to=%s; [ ! -e "$_to" ] || { echo "destination exists" >&2; exit 1; }; mkdir -p -- "$(dirname -- "$_to")" && cp -R -- "$_p" "$_to"`, sshremote.ShellQuote(p), sshremote.ShellQuote(to))
	default:
		return nil, fmt.Errorf("unsupported file op %q", req.GetOp())
	}
	if _, err := sshremote.RunSSH(ctx, h, controlPath, script); err != nil {
		return nil, err
	}
	resPath := p
	if to != "" && (req.GetOp() == protocol.FileRename || req.GetOp() == protocol.FileCopy) {
		resPath = to
	}
	res := &protocol.File{Path: resPath, ModTime: timestamppb.Now()}
	if req.GetMtimeUnixNano() != 0 {
		res.ModTime = timestamppb.New(time.Unix(0, req.GetMtimeUnixNano()))
	}
	if perm := req.GetMode() & 0o777; perm != 0 {
		res.Mode = perm
	}
	return res, nil
}

// StageFile uploads a dropped file/image chunk to ~/.cache/mako/mako-drops on
// the remote SSH host so remote agents can read it by path.
func StageFile(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.StageFile) (*protocol.Staged, error) {
	remotePath := strings.TrimSpace(req.GetPath())
	if remotePath == "" {
		name := path.Base(path.Clean("/" + req.GetName()))
		if name == "/" || name == "." || name == "" {
			return nil, errors.New("a staged file needs a name")
		}
		var id [8]byte
		_, _ = rand.Read(id[:])
		base := sshremote.ExpandRemotePath("~/.cache/mako/mako-drops", remoteHome)
		remotePath = sshremote.JoinRemotePath(base, path.Join(time.Now().Format("20060102-150405")+"-"+hex.EncodeToString(id[:]), name))
	} else {
		remotePath = sshremote.ExpandRemotePath(remotePath, remoteHome)
	}
	var script string
	if req.GetOffset() > 0 {
		script = fmt.Sprintf(`_p=%s; %s; cat >> "$_p" && printf '%%s\t%%s\n' "$(wc -c < "$_p" | tr -d ' ')" "$_p"`, sshremote.ShellQuote(remotePath), sshremote.ShellExpandRemotePath("_p", `"$HOME"`))
	} else {
		script = fmt.Sprintf(`_p=%s; %s; _d="$(dirname -- "$_p")"; mkdir -p -- "$_d" && chmod 700 "$_d" && cat > "$_p" && chmod 600 "$_p" && printf '%%s\t%%s\n' "$(wc -c < "$_p" | tr -d ' ')" "$_p"`, sshremote.ShellQuote(remotePath), sshremote.ShellExpandRemotePath("_p", `"$HOME"`))
	}
	out, err := sshremote.RunSSHStdin(ctx, h, controlPath, script, bytes.NewReader(req.GetData()))
	if err != nil {
		return nil, err
	}
	line := strings.TrimRight(string(out), "\r\n")
	sizeStr, resolvedPath, hasTab := strings.Cut(line, "\t")
	size, _ := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64)
	if hasTab && resolvedPath != "" {
		remotePath = resolvedPath
	}
	return &protocol.Staged{Path: remotePath, Size: size}, nil
}

// Search lists project files or searches text inside root on the remote SSH host.
func Search(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.Search) (*protocol.SearchResult, error) {
	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	if req.GetFiles() {
		script := fmt.Sprintf(`%s; _r=%s; %s
if git -C "$_r" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  git -C "$_r" ls-files -co --exclude-standard | head -n 50001
else
  cd "$_r" && find . -maxdepth 8 \( -name .git -o -name node_modules -o -name target -o -name vendor \) -prune -o -type f -print | sed 's|^\./||' | head -n 50001
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`))
		out, err := sshremote.RunSSH(ctx, h, controlPath, script)
		if err != nil {
			return nil, err
		}
		res := &protocol.SearchResult{}
		for line := range strings.SplitSeq(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if len(res.Files) >= 50000 {
				res.Truncated = true
				break
			}
			res.Files = append(res.Files, line)
		}
		return res, nil
	}

	q := strings.TrimSpace(req.GetQuery())
	if q == "" {
		return nil, errors.New("nothing to search for")
	}
	script := fmt.Sprintf(`%s; _r=%s; %s; _q=%s
if command -v rg >/dev/null 2>&1; then
  cd "$_r" && rg --no-heading --line-number --column --color never --fixed-strings --smart-case --no-require-git --path-separator / --glob '!node_modules/' --max-count 100 --max-columns 300 -- "$_q" . || true
elif git -C "$_r" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  git -C "$_r" grep -n --column -I -i --untracked --fixed-strings -e "$_q" || true
else
  cd "$_r" && grep -rnI -F --exclude-dir=.git --exclude-dir=node_modules -- "$_q" . || true
fi | head -n 1001`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`), sshremote.ShellQuote(q))

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	return parseSearchMatches(string(out)), nil
}

func parseSearchMatches(raw string) *protocol.SearchResult {
	res := &protocol.SearchResult{}
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		if len(res.Matches) >= 1000 {
			res.Truncated = true
			break
		}
		p, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		p = strings.TrimPrefix(p, "./")
		lineStr, rest, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		lineNo, err := strconv.Atoi(lineStr)
		if err != nil {
			continue
		}
		col := 1
		text := rest
		if colStr, afterCol, ok := strings.Cut(rest, ":"); ok {
			if c, err := strconv.Atoi(colStr); err == nil && c > 0 {
				col = c
				text = afterCol
			}
		}
		if len(text) > 300 {
			text = text[:300]
		}
		res.Matches = append(res.Matches, &protocol.SearchMatch{
			Path: p,
			Line: int64(lineNo),
			Col:  int64(col),
			Text: text,
		})
	}
	return res
}

// RemoteGitHead describes a remote repository's branch, root, owner, remote,
// and head stamp for sidebar project grouping.
type RemoteGitHead struct {
	Branch string
	Repo   string
	Owner  string
	Remote string
	Stamp  string
}

// GitHead queries branch, toplevel, origin remote URL, and HEAD stamp on the
// remote SSH host in a single roundtrip.
func GitHead(ctx context.Context, h config.SSHHost, controlPath, remoteHome, dir string) RemoteGitHead {
	target := sshremote.ExpandRemotePath(dir, remoteHome)
	if target == "" {
		return RemoteGitHead{}
	}
	script := fmt.Sprintf(`%s; _d=%s; %s
_r="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel 2>/dev/null)" || exit 0
_b="$(git -C "$_r" --no-optional-locks symbolic-ref --short HEAD 2>/dev/null || git -C "$_r" --no-optional-locks rev-parse --short HEAD 2>/dev/null || true)"
_u="$(git -C "$_r" --no-optional-locks remote get-url origin 2>/dev/null || true)"
_h="$(git -C "$_r" --no-optional-locks rev-parse HEAD 2>/dev/null || true)"
printf 'ROOT=%%s\nBRANCH=%%s\nURL=%%s\nHEAD=%%s\n' "$_r" "$_b" "$_u" "$_h"`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`))

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return RemoteGitHead{}
	}
	var head RemoteGitHead
	var originURL string
	for line := range strings.SplitSeq(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "ROOT":
			head.Repo = v
		case "BRANCH":
			head.Branch = v
		case "URL":
			originURL = v
		case "HEAD":
			head.Stamp = v
		}
	}
	if originURL != "" {
		if _, owner, remote, err := gitops.ParseGitURL(originURL); err == nil {
			head.Owner = owner
			head.Remote = remote
		}
	}
	return head
}

// GitStatus reads git status, branches, upstream ahead/behind, stashes, and
// diff line counts on the remote SSH host. When req.Base is non-empty, it
// computes the work tree's changes since merge-base(req.Base, HEAD), matching
// gitops.BaseStatus.
func GitStatus(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitStatus) (*protocol.GitChanges, error) {
	return GitStatusIn(ctx, h, controlPath, remoteHome, req, "")
}

// GitStatusIn is GitStatus optionally restricting branch-base comparisons to a
// literal repo-relative subfolder prefix.
func GitStatusIn(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitStatus, pathPrefix string) (*protocol.GitChanges, error) {
	ch, err := gitStatusIn(ctx, h, controlPath, remoteHome, req, pathPrefix)
	if err != nil || ch.GetNotRepo() || !req.GetWorktrees() {
		return ch, err
	}
	// Worktrees are extra: a host whose git cannot list them as -z (before
	// 2.36) or fails to still answers with the rest.
	ch.Worktrees, _ = gitWorktrees(ctx, h, controlPath, cmp.Or(ch.GetRoot(), sshremote.ExpandRemotePath(req.GetPath(), remoteHome)))
	return ch, nil
}

// gitWorktrees lists the worktrees of the repository at root on the remote
// host, as gitops.ListWorktrees does on this one: read with -z, so that a
// path holding a newline is not read as another worktree, then each live one
// asked for its changes.
func gitWorktrees(ctx context.Context, h config.SSHHost, controlPath, root string) ([]*protocol.GitWorktreeListEntry, error) {
	script := fmt.Sprintf(`%s; _r=%s; %s
git -C "$_r" --no-optional-locks worktree list --porcelain -z`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`))
	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	list := gitops.ParseWorktreeList(out, gitops.MaxWorktreeList)
	var b strings.Builder
	for i, e := range list {
		if e.GetBare() || e.GetPrunable() || !strings.HasPrefix(e.GetPath(), "/") {
			continue
		}
		fmt.Fprintf(&b, "[ -n \"$(git -C %s --no-optional-locks status --porcelain --untracked-files=normal 2>/dev/null | head -c 1)\" ] && echo %d\n",
			sshremote.ShellQuote(e.GetPath()), i)
	}
	if b.Len() == 0 {
		return list, nil
	}
	out, err = sshremote.RunSSH(ctx, h, controlPath, sshremote.RemotePathPrelude+"\n"+b.String()+"true")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if i, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && i >= 0 && i < len(list) {
			list[i].Dirty = true
		}
	}
	return list, nil
}

func gitStatusIn(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitStatus, pathPrefix string) (*protocol.GitChanges, error) {
	if base := strings.TrimSpace(req.GetBase()); base != "" {
		return gitBaseStatusIn(ctx, h, controlPath, remoteHome, req.GetPath(), base, pathPrefix)
	}
	target := sshremote.ExpandRemotePath(req.GetPath(), remoteHome)
	script := fmt.Sprintf(`%s; _d=%s; %s
_r="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel 2>/dev/null)" || { printf 'NOT_REPO=1\n'; exit 0; }
printf 'ROOT=%%s\n' "$_r"
printf '===STATUS===\n'
git -C "$_r" --no-optional-locks status --porcelain=v2 --branch -uall 2>/dev/null || true
printf '===NUMSTAT===\n'
git -C "$_r" --no-optional-locks diff --numstat HEAD 2>/dev/null || git -C "$_r" --no-optional-locks diff --numstat 2>/dev/null || true
printf '===BRANCHES===\n'
git -C "$_r" --no-optional-locks for-each-ref --format='%%(refname:short)' refs/heads 2>/dev/null || true
printf '===REMOTES===\n'
git -C "$_r" --no-optional-locks for-each-ref --format='%%(refname:short)' refs/remotes 2>/dev/null || true
printf '===STASH===\n'
git -C "$_r" --no-optional-locks stash list --format='%%gd%%x09%%ct%%x09%%gs' 2>/dev/null || true`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`))

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	return ParseGitStatusOutput(string(out)), nil
}

func errSSHLatestTurnUnsupported() error {
	return &protocol.CodedError{
		Code:    protocol.CodeUnsupported,
		Message: "Turn checkpoints require makod on the remote host.",
	}
}

func validateRemoteRelPath(p string, allowEmpty bool) error {
	if p == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("path is empty")
	}
	if strings.ContainsAny(p, "\x00\\") || strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q is not in the work tree", p)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%q is not in the work tree", p)
	}
	return nil
}

// remoteUntrackedDiffSnippet emits a unified diff (or binary sentinel) for a
// single verified untracked file _f inside _top after verifying physical
// containment under realpath(_top), supporting final symlinks as link text and
// bounding regular file reads to 4 MiB.
const remoteUntrackedDiffHelper = `
_mako_untracked_diff() {
  _t="$1"; _rel="$2"
  _listed="$(git -C "$_t" --no-optional-locks --literal-pathspecs ls-files --others --exclude-standard -- "$_rel" 2>/dev/null || true)"
  [ -n "$_listed" ] || return 0
  if command -v python3 >/dev/null 2>&1; then
    python3 -c '
import os, stat, sys
top, rel = sys.argv[1], sys.argv[2]
real_top = os.path.realpath(top)
fp = os.path.join(real_top, rel)
parent = os.path.realpath(os.path.dirname(fp))
if parent != real_top and not parent.startswith(real_top + os.sep):
    sys.exit(1)
try:
    st = os.lstat(fp)
except OSError:
    sys.exit(0)
if stat.S_ISDIR(st.st_mode):
    sys.exit(0)
if stat.S_ISLNK(st.st_mode):
    text = os.readlink(fp)
    lines = text.splitlines() or [text]
    sys.stdout.write(f"--- /dev/null\n+++ b/{rel}\n@@ -0,0 +1,{len(lines)} @@\n")
    for l in lines:
        sys.stdout.write("+" + l + "\n")
    sys.exit(0)
if not stat.S_ISREG(st.st_mode) or st.st_size > 4 * 1024 * 1024:
    sys.stdout.write(f"Binary files /dev/null and b/{rel} differ\n")
    sys.exit(0)
flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
fd = os.open(fp, flags)
try:
    fst = os.fstat(fd)
    if not stat.S_ISREG(fst.st_mode) or fst.st_size > 4 * 1024 * 1024:
        sys.stdout.write(f"Binary files /dev/null and b/{rel} differ\n")
        sys.exit(0)
    with os.fdopen(fd, "rb") as f:
        data = f.read(4 * 1024 * 1024 + 1)
except Exception:
    os.close(fd)
    raise
if len(data) > 4 * 1024 * 1024 or b"\0" in data[:8000]:
    sys.stdout.write(f"Binary files /dev/null and b/{rel} differ\n")
    sys.exit(0)
text = data.decode("utf-8", "replace")
lines = text.splitlines()
if not lines:
    sys.exit(0)
sys.stdout.write(f"--- /dev/null\n+++ b/{rel}\n@@ -0,0 +1,{len(lines)} @@\n")
for l in lines:
    sys.stdout.write("+" + l + "\n")
' "$_t" "$_rel"
  else
    _real_t="$(cd "$_t" && pwd -P)"
    _dir="$(dirname "$_rel")"
    _real_p="$(cd "$_real_t/$_dir" 2>/dev/null && pwd -P)" || return 1
    case "$_real_p" in
      "$_real_t"|"$_real_t"/*) ;;
      *) return 1 ;;
    esac
    _fp="$_real_p/$(basename "$_rel")"
    if [ -L "$_fp" ]; then
      _lt="$(readlink "$_fp" 2>/dev/null || true)"
      printf -- '--- /dev/null\n+++ b/%s\n@@ -0,0 +1,1 @@\n+%s\n' "$_rel" "$_lt"
      return 0
    fi
    [ -f "$_fp" ] || return 0
    _sz="$(wc -c < "$_fp" 2>/dev/null | tr -d ' ' || echo 99999999)"
    if [ "$_sz" -gt 4194304 ] 2>/dev/null; then
      printf 'Binary files /dev/null and b/%s differ\n' "$_rel"
      return 0
    fi
    git -C "$_t" --no-optional-locks --literal-pathspecs diff --no-index -U3 -- /dev/null "$_fp" || [ "$?" -eq 1 ]
  fi
}
`

func gitBaseStatusIn(ctx context.Context, h config.SSHHost, controlPath, remoteHome, rawPath, base, pathPrefix string) (*protocol.GitChanges, error) {
	if strings.HasPrefix(base, "-") || base == "" {
		return nil, fmt.Errorf("%q is not a branch or commit", base)
	}
	if err := validateRemoteRelPath(pathPrefix, true); err != nil {
		return nil, err
	}
	target := sshremote.ExpandRemotePath(rawPath, remoteHome)
	diffPathSpec := ""
	lsPathSpec := "-- :/"
	litFlag := ""
	if pathPrefix != "" {
		litFlag = "--literal-pathspecs "
		diffPathSpec = " -- " + sshremote.ShellQuote(pathPrefix)
		lsPathSpec = "-- " + sshremote.ShellQuote(pathPrefix)
	}
	script := fmt.Sprintf(`%s; set -e; _d=%s; %s
_r="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel)"
_mb="$(git -C "$_r" --no-optional-locks merge-base %s HEAD)"
_br="$(git -C "$_r" --no-optional-locks symbolic-ref --quiet --short HEAD 2>/dev/null || true)"
printf 'ROOT=%%s\0BRANCH=%%s\0===NAMESTATUS===\0' "$_r" "$_br"
git -C "$_r" --no-optional-locks %sdiff -M --name-status -z "$_mb"%s
printf '\0===NUMSTAT===\0'
git -C "$_r" --no-optional-locks %sdiff -M --numstat -z "$_mb"%s
printf '\0===UNTRACKED===\0'
if command -v python3 >/dev/null 2>&1; then
  git -C "$_r" --no-optional-locks %sls-files --others --exclude-standard --full-name -z %s | python3 -c '
import os, stat, sys
real_root = os.path.realpath(sys.argv[1])
max_bytes = 4 * 1024 * 1024
flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
raw = sys.stdin.buffer.read().split(b"\0")
for item in raw:
    if not item:
        continue
    rel = item.decode("utf-8", "surrogateescape")
    fp = os.path.join(real_root, rel)
    try:
        parent = os.path.realpath(os.path.dirname(fp))
        if parent != real_root and not parent.startswith(real_root + os.sep):
            continue
        st = os.lstat(fp)
        if not stat.S_ISREG(st.st_mode) or st.st_size > max_bytes:
            continue
        fd = os.open(fp, flags)
        try:
            fst = os.fstat(fd)
            if not stat.S_ISREG(fst.st_mode) or fst.st_size > max_bytes:
                continue
            with os.fdopen(fd, "rb") as f:
                fd = -1
                data = f.read(max_bytes + 1)
        finally:
            if fd >= 0:
                os.close(fd)
        if len(data) > max_bytes or b"\0" in data[:8000]:
            continue
        lines = data.count(b"\n") + (1 if data and not data.endswith(b"\n") else 0)
        sys.stdout.buffer.write(str(lines).encode() + b"\t" + item + b"\0")
    except OSError:
        continue
' "$_r"
else
  _real_r="$(cd "$_r" && pwd -P)"
  git -C "$_r" --no-optional-locks %sls-files --others --exclude-standard --full-name -z %s | while IFS= read -r -d '' _u; do
    _dir="$(dirname "$_u")"
    _real_p="$(cd "$_real_r/$_dir" 2>/dev/null && pwd -P)" || continue
    case "$_real_p" in
      "$_real_r"|"$_real_r"/*) ;;
      *) continue ;;
    esac
    _fp="$_real_p/$(basename "$_u")"
    [ ! -L "$_fp" ] && [ -f "$_fp" ] || continue
    _sz="$(head -c 4194305 "$_fp" 2>/dev/null | wc -c | tr -d ' ')"
    [ "$_sz" -le 4194304 ] 2>/dev/null || continue
    _n="$(head -c 4194304 "$_fp" 2>/dev/null | wc -l | tr -d ' ')"
    printf '%%s\t%%s\0' "$_n" "$_u"
  done
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), sshremote.ShellQuote(base),
		litFlag, diffPathSpec, litFlag, diffPathSpec, litFlag, lsPathSpec, litFlag, lsPathSpec)

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	return parseGitBaseStatusOutput(out), nil
}

func parseGitBaseStatusOutput(raw []byte) *protocol.GitChanges {
	const (
		namestatusMark = "\x00===NAMESTATUS===\x00"
		numstatMark    = "\x00===NUMSTAT===\x00"
		untrackedMark  = "\x00===UNTRACKED===\x00"
	)
	s := string(raw)
	i1 := strings.Index(s, namestatusMark)
	i2 := strings.Index(s, numstatMark)
	i3 := strings.Index(s, untrackedMark)
	if i1 < 0 || i2 < i1 || i3 < i2 {
		return &protocol.GitChanges{}
	}
	header := s[:i1]
	names := s[i1+len(namestatusMark) : i2]
	nums := s[i2+len(numstatMark) : i3]
	untracked := s[i3+len(untrackedMark):]

	ch := &protocol.GitChanges{}
	for tok := range strings.SplitSeq(header, "\x00") {
		if r, ok := strings.CutPrefix(tok, "ROOT="); ok {
			ch.Root = r
		} else if b, ok := strings.CutPrefix(tok, "BRANCH="); ok {
			ch.Branch = b
		}
	}

	var files []*protocol.GitFile
	at := map[string]int{}
	f := strings.Split(names, "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		if f[i] == "" {
			continue
		}
		file := &protocol.GitFile{Path: f[i+1]}
		switch f[i][0] {
		case 'A':
			file.Status = protocol.GitAdded
		case 'D':
			file.Status = protocol.GitDeleted
		case 'R', 'C':
			if i+2 >= len(f) {
				continue
			}
			file.Status, file.From, file.Path = protocol.GitRenamed, f[i+1], f[i+2]
			if f[i][0] == 'C' {
				file.Status, file.From = protocol.GitAdded, ""
			}
			i++
		default:
			file.Status = protocol.GitModified
		}
		at[file.GetPath()] = len(files)
		files = append(files, file)
	}

	n := strings.Split(nums, "\x00")
	for i := 0; i < len(n); i++ {
		parts := strings.SplitN(n[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		p := parts[2]
		if p == "" && i+2 < len(n) {
			p = n[i+2]
			i += 2
		}
		j, ok := at[p]
		if !ok {
			continue
		}
		if parts[0] == "-" || parts[1] == "-" {
			files[j].Binary = true
			continue
		}
		files[j].Added, _ = strconv.ParseInt(parts[0], 10, 64)
		files[j].Removed, _ = strconv.ParseInt(parts[1], 10, 64)
	}

	for rec := range strings.SplitSeq(untracked, "\x00") {
		if rec == "" {
			continue
		}
		cnt, p, ok := strings.Cut(rec, "\t")
		if !ok || p == "" {
			continue
		}
		gf := &protocol.GitFile{Path: p, Status: protocol.GitAdded}
		if cnt == "-" {
			gf.Binary = true
		} else {
			gf.Added, _ = strconv.ParseInt(cnt, 10, 64)
		}
		files = append(files, gf)
	}
	ch.Files = files
	return ch
}

// GitWorkTreeScope describes the physical directory of a remote Git target,
// its enclosing worktree root, and the physical realpaths of candidate paths.
type GitWorkTreeScope struct {
	Folder        string
	Top           string
	ResolvedPaths []string
}

// ResolveGitWorkTree resolves the physical paths of rawTarget, its enclosing
// Git worktree top-level, and each top-relative candidate path on the SSH host.
func ResolveGitWorkTree(ctx context.Context, h config.SSHHost, controlPath, remoteHome, rawTarget string, relPaths []string) (GitWorkTreeScope, error) {
	target := sshremote.ExpandRemotePath(rawTarget, remoteHome)
	var pathArgs strings.Builder
	for _, p := range relPaths {
		pathArgs.WriteByte(' ')
		pathArgs.WriteString(sshremote.ShellQuote(p))
	}
	script := fmt.Sprintf(`%s; set -e; _d=%s; %s
if [ ! -d "$_d" ]; then echo "not a directory: $_d" >&2; exit 1; fi
_folder="$(cd "$_d" && pwd -P)"
_top=""
if _rawtop="$(git -C "$_folder" --no-optional-locks rev-parse --show-toplevel 2>/dev/null)"; then
  _top="$(cd "$_rawtop" 2>/dev/null && pwd -P || printf '%%s' "$_rawtop")"
fi
printf 'FOLDER=%%s\0TOP=%%s\0' "$_folder" "$_top"
if [ -n "$_top" ]; then
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_top"%s <<'PY'
import os, sys
top = sys.argv[1]
for rel in sys.argv[2:]:
    sys.stdout.buffer.write(b"P=" + os.path.realpath(os.path.join(top, rel)).encode("utf-8", "surrogateescape") + b"\0")
PY
  else
    for _rel in%s; do
      _full="$_top/$_rel"
      _dir="$(dirname -- "$_full")"
      _base="$(basename -- "$_full")"
      if _pdir="$(cd "$_dir" 2>/dev/null && pwd -P)"; then
        if [ -L "$_pdir/$_base" ] && _plink="$(cd "$_pdir/$_base" 2>/dev/null && pwd -P)"; then
          printf 'P=%%s\0' "$_plink"
        else
          printf 'P=%%s\0' "$_pdir/$_base"
        fi
      else
        printf 'P=%%s\0' "$_full"
      fi
    done
  fi
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), pathArgs.String(), pathArgs.String())

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return GitWorkTreeScope{}, err
	}
	var sc GitWorkTreeScope
	for tok := range strings.SplitSeq(string(out), "\x00") {
		if v, ok := strings.CutPrefix(tok, "FOLDER="); ok {
			sc.Folder = v
		} else if v, ok := strings.CutPrefix(tok, "TOP="); ok {
			sc.Top = v
		} else if v, ok := strings.CutPrefix(tok, "P="); ok {
			sc.ResolvedPaths = append(sc.ResolvedPaths, v)
		}
	}
	return sc, nil
}

// ParseGitStatusOutput parses the multi-section output produced by GitStatus.
func ParseGitStatusOutput(raw string) *protocol.GitChanges {
	ch := &protocol.GitChanges{}
	section := ""
	type statNum struct {
		added, removed int64
		binary         bool
	}
	nums := map[string]statNum{}

	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		switch line {
		case "NOT_REPO=1":
			return &protocol.GitChanges{NotRepo: true}
		case "===STATUS===", "===NUMSTAT===", "===BRANCHES===", "===REMOTES===", "===STASH===":
			section = line
			continue
		}
		if section == "" {
			if r, ok := strings.CutPrefix(line, "ROOT="); ok {
				ch.Root = r
			}
			continue
		}
		switch section {
		case "===STATUS===":
			parsePorcelainV2Line(ch, line)
		case "===NUMSTAT===":
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) == 3 {
				if parts[0] == "-" || parts[1] == "-" {
					nums[parts[2]] = statNum{binary: true}
				} else {
					a, _ := strconv.ParseInt(parts[0], 10, 64)
					r, _ := strconv.ParseInt(parts[1], 10, 64)
					nums[parts[2]] = statNum{added: a, removed: r}
				}
			}
		case "===BRANCHES===":
			if b := strings.TrimSpace(line); b != "" {
				ch.Branches = append(ch.Branches, b)
			}
		case "===REMOTES===":
			if b := strings.TrimSpace(line); b != "" && !strings.HasSuffix(b, "/HEAD") {
				ch.RemoteBranches = append(ch.RemoteBranches, b)
			}
		case "===STASH===":
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) == 3 {
				idx := int64(len(ch.Stashes))
				if open := strings.IndexByte(parts[0], '{'); open >= 0 {
					if close := strings.IndexByte(parts[0][open:], '}'); close > 1 {
						if parsed, err := strconv.ParseInt(parts[0][open+1:open+close], 10, 64); err == nil {
							idx = parsed
						}
					}
				}
				ts, _ := strconv.ParseInt(parts[1], 10, 64)
				st := &protocol.GitStash{Index: idx, Message: parts[2]}
				if ts > 0 {
					st.Time = timestamppb.New(time.Unix(ts, 0))
				}
				ch.Stashes = append(ch.Stashes, st)
			}
		}
	}

	for _, f := range ch.Files {
		if n, ok := nums[f.GetPath()]; ok {
			f.Added, f.Removed, f.Binary = n.added, n.removed, n.binary
		}
	}
	slices.Sort(ch.Branches)
	slices.Sort(ch.RemoteBranches)
	sort.Slice(ch.Files, func(i, j int) bool { return ch.Files[i].GetPath() < ch.Files[j].GetPath() })
	return ch
}

func parsePorcelainV2Line(ch *protocol.GitChanges, line string) {
	switch {
	case strings.HasPrefix(line, "# branch.head "):
		b := strings.TrimPrefix(line, "# branch.head ")
		if b != "(detached)" {
			ch.Branch = b
		}
	case strings.HasPrefix(line, "# branch.upstream "):
		ch.Upstream = strings.TrimPrefix(line, "# branch.upstream ")
	case strings.HasPrefix(line, "# branch.ab "):
		fields := strings.Fields(strings.TrimPrefix(line, "# branch.ab "))
		if len(fields) >= 2 {
			ch.Ahead, _ = strconv.ParseInt(strings.TrimPrefix(fields[0], "+"), 10, 64)
			ch.Behind, _ = strconv.ParseInt(strings.TrimPrefix(fields[1], "-"), 10, 64)
		}
	case strings.HasPrefix(line, "? "):
		p := strings.TrimPrefix(line, "? ")
		ch.Files = append(ch.Files, &protocol.GitFile{Path: p, Status: protocol.GitAdded})
	case strings.HasPrefix(line, "1 "):
		fields := strings.SplitN(line, " ", 9)
		if len(fields) == 9 {
			ch.Files = append(ch.Files, &protocol.GitFile{Path: fields[8], Status: xyStatus(fields[1])})
		}
	case strings.HasPrefix(line, "2 "):
		fields := strings.SplitN(line, " ", 10)
		if len(fields) == 10 {
			to, from, _ := strings.Cut(fields[9], "\t")
			ch.Files = append(ch.Files, &protocol.GitFile{Path: to, From: from, Status: protocol.GitRenamed})
		}
	case strings.HasPrefix(line, "u "):
		fields := strings.SplitN(line, " ", 11)
		if len(fields) == 11 {
			ch.Files = append(ch.Files, &protocol.GitFile{Path: fields[10], Status: protocol.GitConflicted})
		}
	}
}

func xyStatus(xy string) string {
	if len(xy) < 2 {
		return protocol.GitModified
	}
	if xy[0] == 'D' || xy[1] == 'D' {
		return protocol.GitDeleted
	}
	if xy[0] == 'A' || xy[1] == 'A' {
		return protocol.GitAdded
	}
	if xy[0] == 'R' || xy[1] == 'R' {
		return protocol.GitRenamed
	}
	return protocol.GitModified
}

func rejectLeadingDash(field, v string) error {
	if strings.HasPrefix(strings.TrimSpace(v), "-") {
		return fmt.Errorf("invalid %s %q", field, v)
	}
	return nil
}

// GitDiff computes the unified diff for one file on the remote SSH host.
func GitDiff(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitDiff) (*protocol.Diff, error) {
	if err := validateRemoteRelPath(req.GetPath(), false); err != nil {
		return nil, err
	}
	if err := validateRemoteRelPath(req.GetFrom(), true); err != nil {
		return nil, err
	}
	if err := rejectLeadingDash("commit", req.GetCommit()); err != nil {
		return nil, err
	}
	if err := rejectLeadingDash("base", req.GetBase()); err != nil {
		return nil, err
	}
	if err := rejectLeadingDash("checkpoint", req.GetCheckpoint()); err != nil {
		return nil, err
	}
	if err := rejectLeadingDash("checkpoint_to", req.GetCheckpointTo()); err != nil {
		return nil, err
	}
	if req.GetCheckpoint() != "" || req.GetSessionId() != "" {
		return nil, errSSHLatestTurnUnsupported()
	}
	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	pathArgs := []string{req.GetPath()}
	if req.GetFrom() != "" && req.GetFrom() != req.GetPath() {
		pathArgs = append(pathArgs, req.GetFrom())
	}
	var (
		script    string
		diffScope string
	)
	switch {
	case req.GetCommit() != "":
		diffScope = protocol.DiffScopeCommit
		// Compare against first parent (or empty tree for root) matching commit
		// search and commit file list, including merge commits.
		script = fmt.Sprintf(`%s; set -e; _r=%s; %s; _h=%s
_top="$(git -C "$_r" --no-optional-locks rev-parse --show-toplevel)"
_p="$(git -C "$_top" --no-optional-locks rev-parse --verify -q "$_h^" 2>/dev/null || echo 4b825dc642cb6eb9a060e54bf8d69288fbee4904)"
git -C "$_top" --no-optional-locks --literal-pathspecs diff-tree -p -r -M -U3 --root "$_p" "$_h" -- %s`,
			sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`),
			sshremote.ShellQuote(req.GetCommit()), sshremote.ShellJoin(pathArgs))
	case req.GetBase() != "":
		diffScope = protocol.DiffScopeBranch
		base := strings.TrimSpace(req.GetBase())
		if base == "auto" {
			resolved, _, _, _, _, disabled, err := resolveRemoteBase(ctx, h, controlPath, remoteHome, req.GetRoot(), "")
			if err != nil {
				return nil, err
			}
			if disabled != "" {
				return nil, errors.New(disabled)
			}
			base = resolved
		}
		// Align with local BaseDiff: diff merge-base(base, HEAD) -> working tree.
		script = fmt.Sprintf(`%s; set -e
%s
_r=%s; %s; _f=%s; _b=%s
_top="$(git -C "$_r" --no-optional-locks rev-parse --show-toplevel)"
_mb="$(git -C "$_top" --no-optional-locks merge-base "$_b" HEAD)"
_out="$(git -C "$_top" --no-optional-locks --literal-pathspecs diff -M -U3 "$_mb" -- %s)"
if [ -n "$_out" ]; then
  printf '%%s\n' "$_out"
else
  _mako_untracked_diff "$_top" "$_f"
fi`, sshremote.RemotePathPrelude, remoteUntrackedDiffHelper, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`),
			sshremote.ShellQuote(req.GetPath()), sshremote.ShellQuote(base), sshremote.ShellJoin(pathArgs))
	default:
		diffScope = protocol.DiffScopeUncommitted
		script = fmt.Sprintf(`%s; set -e
%s
_r=%s; %s; _f=%s
_top="$(git -C "$_r" --no-optional-locks rev-parse --show-toplevel)"
if git -C "$_top" --no-optional-locks rev-parse --verify -q HEAD >/dev/null 2>&1; then
  _base="HEAD"
else
  _base="4b825dc642cb6eb9a060e54bf8d69288fbee4904"
fi
_out="$(git -C "$_top" --no-optional-locks --literal-pathspecs diff -M -U3 "$_base" -- %s)"
if [ -n "$_out" ]; then
  printf '%%s\n' "$_out"
else
  _mako_untracked_diff "$_top" "$_f"
fi`, sshremote.RemotePathPrelude, remoteUntrackedDiffHelper, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`),
			sshremote.ShellQuote(req.GetPath()), sshremote.ShellJoin(pathArgs))
	}

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	d := oneFileDiff(req.GetPath(), string(out))
	d.DiffScope = diffScope
	return d, nil
}

// oneFileDiff is the diff of the file at path that raw, a unified diff of
// it alone, holds; one with no lines where raw holds none.
func oneFileDiff(path, raw string) *protocol.Diff {
	d := &protocol.Diff{}
	if files := gitref.ParseUnifiedDiff(raw); len(files) > 0 {
		d = files[0]
	}
	d.Path = path
	return d
}

// GitLog lists recent commits on the remote SSH host. When req.Base is set,
// it lists --first-parent <merge-base>..HEAD (or recent HEAD commits if on base).
func GitLog(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitLog) (*protocol.GitHistory, error) {
	if err := rejectLeadingDash("base", req.GetBase()); err != nil {
		return nil, err
	}
	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	limit := int(req.GetMax())
	if limit <= 0 {
		limit = 100
	}
	base := strings.TrimSpace(req.GetBase())
	var script string
	if base != "" {
		explicit := ""
		if base != "auto" {
			explicit = base
		}
		resolved, onBase, _, _, _, disabled, err := resolveRemoteBase(ctx, h, controlPath, remoteHome, req.GetRoot(), explicit)
		if err != nil {
			return nil, err
		}
		if disabled != "" {
			return &protocol.GitHistory{
				ResolvedBase:   resolved,
				OnBaseBranch:   onBase,
				DisabledReason: disabled,
			}, nil
		}
		onBaseFlag := "0"
		if onBase {
			onBaseFlag = "1"
		}
		script = fmt.Sprintf(`%s; _r=%s; %s; _base=%s; _onbase=%s
_top="$(git -C "$_r" --no-optional-locks rev-parse --show-toplevel 2>/dev/null || printf '%%s' "$_r")"
_cur="$(git -C "$_top" --no-optional-locks rev-parse HEAD 2>/dev/null || true)"
printf 'CUR=%%s\n' "$_cur"
printf 'RESOLVED_BASE=%%s\n' "$_base"
if [ "$_onbase" = "1" ]; then
  printf 'ON_BASE=1\n'
  git -C "$_top" --no-optional-locks log --first-parent -n %d --format='%%H%%x1f%%P%%x1f%%an%%x1f%%ct%%x1f%%s%%x1f%%D' HEAD 2>/dev/null || true
else
  _mb="$(git -C "$_top" --no-optional-locks merge-base "$_base" HEAD 2>/dev/null || true)"
  if [ -z "$_mb" ]; then
    printf 'DISABLED=Cannot determine merge-base.\n'
    exit 0
  fi
  git -C "$_top" --no-optional-locks log --first-parent -n %d --format='%%H%%x1f%%P%%x1f%%an%%x1f%%ct%%x1f%%s%%x1f%%D' "$_mb..HEAD" 2>/dev/null || true
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`), sshremote.ShellQuote(resolved), onBaseFlag, limit+1, limit+1)
	} else {
		script = fmt.Sprintf(`%s; _r=%s; %s
_cur="$(git -C "$_r" --no-optional-locks rev-parse HEAD 2>/dev/null || true)"
printf 'CUR=%%s\n' "$_cur"
git -C "$_r" --no-optional-locks log -n %d --format='%%H%%x1f%%P%%x1f%%an%%x1f%%ct%%x1f%%s%%x1f%%D' 2>/dev/null || true`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`), limit+1)
	}

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	return parseGitLogOutput(string(out), limit, req.GetKnown(), base), nil
}

func parseGitLogOutput(out string, limit int, known, base string) *protocol.GitHistory {
	hist := &protocol.GitHistory{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if cur, ok := strings.CutPrefix(line, "CUR="); ok {
			hist.Current = cur
			hist.Fingerprint = cur
			continue
		}
		if line == "UNCHANGED=1" {
			hist.Unchanged = true
			continue
		}
		if rb, ok := strings.CutPrefix(line, "RESOLVED_BASE="); ok {
			hist.ResolvedBase = rb
			continue
		}
		if line == "ON_BASE=1" {
			hist.OnBaseBranch = true
			continue
		}
		if dis, ok := strings.CutPrefix(line, "DISABLED="); ok {
			hist.DisabledReason = dis
			continue
		}
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) < 6 {
			continue
		}
		if len(hist.Commits) >= limit {
			hist.More = true
			break
		}
		ts, _ := strconv.ParseInt(parts[3], 10, 64)
		var parents []string
		if parts[1] != "" {
			parents = strings.Fields(parts[1])
		}
		var refs []string
		if parts[5] != "" {
			for ref := range strings.SplitSeq(parts[5], ",") {
				ref = strings.TrimSpace(ref)
				ref = strings.TrimPrefix(ref, "HEAD -> ")
				if ref != "" && ref != "HEAD" {
					refs = append(refs, ref)
				}
			}
		}
		c := &protocol.GitCommit{
			Hash:    parts[0],
			Parents: parents,
			Author:  parts[2],
			Subject: parts[4],
			Refs:    refs,
		}
		if ts > 0 {
			c.Time = timestamppb.New(time.Unix(ts, 0))
		}
		hist.Commits = append(hist.Commits, c)
	}
	if hist.Unchanged || (known != "" && known == hist.Fingerprint && base == "") {
		return &protocol.GitHistory{Fingerprint: hist.Fingerprint, Current: hist.Current, Unchanged: true}
	}
	return hist
}

// GitSnapshot bundles status, optional worktrees, optional commit history, and
// optional scoped changes or branch commits over direct SSH, combining the
// common status + history read into a single SSH round-trip.
func GitSnapshot(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
	return GitSnapshotIn(ctx, h, controlPath, remoteHome, req, "")
}

// GitSnapshotIn is GitSnapshot optionally restricted to a literal repo-relative
// subfolder prefix for base-compared queries.
func GitSnapshotIn(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitSnapshot, pathPrefix string) (*protocol.GitSnapshotResult, error) {
	res := &protocol.GitSnapshotResult{}
	base := strings.TrimSpace(req.GetBase())
	histLimit := int(req.GetHistoryMax())
	if histLimit <= 0 {
		histLimit = 500
	}
	branchCommitsLimit := int(req.GetBranchCommitsMax())
	if branchCommitsLimit <= 0 {
		branchCommitsLimit = 100
	}
	diffScope := strings.TrimSpace(req.GetDiffScope())

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	// Fast path: combine status + history into a single SSH round-trip when
	// reading the default working tree (base == "").
	combinedStatusHistory := base == "" && req.GetIncludeHistory()
	if combinedStatusHistory {
		wg.Go(func() {
			target := sshremote.ExpandRemotePath(req.GetPath(), remoteHome)
			known := req.GetHistoryKnown()
			script := fmt.Sprintf(`%s; _d=%s; %s; _known=%s
_r="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel 2>/dev/null)" || { printf 'NOT_REPO=1\n'; exit 0; }
printf 'ROOT=%%s\n' "$_r"
printf '===STATUS===\n'
git -C "$_r" --no-optional-locks status --porcelain=v2 --branch -uall 2>/dev/null || true
printf '===NUMSTAT===\n'
git -C "$_r" --no-optional-locks diff --numstat HEAD 2>/dev/null || git -C "$_r" --no-optional-locks diff --numstat 2>/dev/null || true
printf '===BRANCHES===\n'
git -C "$_r" --no-optional-locks for-each-ref --format='%%(refname:short)' refs/heads 2>/dev/null || true
printf '===REMOTES===\n'
git -C "$_r" --no-optional-locks for-each-ref --format='%%(refname:short)' refs/remotes 2>/dev/null || true
printf '===STASH===\n'
git -C "$_r" --no-optional-locks stash list --format='%%gd%%x09%%ct%%x09%%gs' 2>/dev/null || true
printf '===HISTORY===\n'
_cur="$(git -C "$_r" --no-optional-locks rev-parse HEAD 2>/dev/null || true)"
printf 'CUR=%%s\n' "$_cur"
if [ -n "$_known" ] && [ "$_cur" = "$_known" ]; then
  printf 'UNCHANGED=1\n'
else
  git -C "$_r" --no-optional-locks log -n %d --format='%%H%%x1f%%P%%x1f%%an%%x1f%%ct%%x1f%%s%%x1f%%D' 2>/dev/null || true
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), sshremote.ShellQuote(known), histLimit+1)

			out, err := sshremote.RunSSH(ctx, h, controlPath, script)
			if err != nil {
				mu.Lock()
				res.StatusError = err.Error()
				res.HistoryError = err.Error()
				mu.Unlock()
				return
			}
			statusPart, histPart, hasHist := strings.Cut(string(out), "===HISTORY===\n")
			ch := ParseGitStatusOutput(statusPart)
			if !ch.GetNotRepo() && req.GetWorktrees() {
				ch.Worktrees, _ = gitWorktrees(ctx, h, controlPath, cmp.Or(ch.GetRoot(), target))
			}
			mu.Lock()
			res.Status = ch
			if hasHist && !ch.GetNotRepo() {
				res.History = parseGitLogOutput(histPart, histLimit, known, "")
			}
			mu.Unlock()
		})
	} else {
		wg.Go(func() {
			ch, err := GitStatusIn(ctx, h, controlPath, remoteHome, &protocol.GitStatus{
				Path:      req.GetPath(),
				Base:      base,
				Worktrees: req.GetWorktrees(),
			}, pathPrefix)
			mu.Lock()
			if err != nil {
				res.StatusError = err.Error()
			} else {
				res.Status = ch
			}
			mu.Unlock()
		})
		if req.GetIncludeHistory() {
			wg.Go(func() {
				hist, err := GitLog(ctx, h, controlPath, remoteHome, &protocol.GitLog{
					Root:  req.GetPath(),
					Max:   int64(histLimit),
					Known: req.GetHistoryKnown(),
				})
				mu.Lock()
				if err != nil {
					res.HistoryError = err.Error()
				} else {
					res.History = hist
				}
				mu.Unlock()
			})
		}
	}

	switch diffScope {
	case protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch:
		wg.Go(func() {
			scoped, err := GitScopedChangesIn(ctx, h, controlPath, remoteHome, &protocol.GitScopedChanges{
				Path:       req.GetPath(),
				DiffScope:  diffScope,
				Base:       req.GetScopeBase(),
				SessionId:  req.GetSessionId(),
				Checkpoint: req.GetCheckpoint(),
			}, pathPrefix)
			mu.Lock()
			if err != nil {
				res.ScopedError = err.Error()
			} else {
				res.Scoped = scoped
			}
			mu.Unlock()
		})
	case "commits":
		wg.Go(func() {
			bc, err := GitLog(ctx, h, controlPath, remoteHome, &protocol.GitLog{
				Root: req.GetPath(),
				Max:  int64(branchCommitsLimit),
				Base: cmp.Or(strings.TrimSpace(req.GetScopeBase()), "auto"),
			})
			mu.Lock()
			if err != nil {
				res.BranchCommitsError = err.Error()
			} else {
				res.BranchCommits = bc
			}
			mu.Unlock()
		})
	}

	wg.Wait()
	return res, nil
}

// GitScopedChanges reads scoped changes ("branch" or "latest_turn") on the remote SSH host.
func GitScopedChanges(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	return GitScopedChangesIn(ctx, h, controlPath, remoteHome, req, "")
}

// GitScopedChangesIn is GitScopedChanges optionally restricted to a literal
// repo-relative subfolder prefix while keeping returned paths repo-relative.
func GitScopedChangesIn(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitScopedChanges, pathPrefix string) (*protocol.GitScopedChangesResult, error) {
	switch req.GetDiffScope() {
	case protocol.DiffScopeBranch:
		base := strings.TrimSpace(req.GetBase())
		explicit := ""
		if base != "" && base != "auto" {
			explicit = base
		}
		resolved, onBase, up, ahead, behind, disabled, err := resolveRemoteBase(ctx, h, controlPath, remoteHome, req.GetPath(), explicit)
		if err != nil {
			return nil, err
		}
		out := &protocol.GitScopedChangesResult{
			DiffScope:      protocol.DiffScopeBranch,
			ResolvedBase:   resolved,
			OnBaseBranch:   onBase,
			Upstream:       up,
			Ahead:          ahead,
			Behind:         behind,
			DisabledReason: disabled,
		}
		if disabled != "" {
			return out, nil
		}
		ch, err := gitBaseStatusIn(ctx, h, controlPath, remoteHome, req.GetPath(), resolved, pathPrefix)
		if err != nil {
			out.DisabledReason = err.Error()
			return out, nil
		}
		out.Root, out.Branch, out.Files = ch.GetRoot(), ch.GetBranch(), ch.GetFiles()
		return out, nil

	case protocol.DiffScopeLatestTurn:
		return nil, errSSHLatestTurnUnsupported()

	default:
		return nil, fmt.Errorf("unknown diff_scope %q", req.GetDiffScope())
	}
}

func resolveRemoteBase(ctx context.Context, h config.SSHHost, controlPath, remoteHome, rawPath, explicitBase string) (resolved string, onBase bool, upstream string, ahead, behind int64, disabled string, err error) {
	if err := rejectLeadingDash("base", explicitBase); err != nil {
		return "", false, "", 0, 0, err.Error(), nil
	}
	target := sshremote.ExpandRemotePath(rawPath, remoteHome)
	script := fmt.Sprintf(`%s; _d=%s; %s; _exp=%s
_top="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel 2>/dev/null)" || { printf 'DISABLED=Not a git repository.\n'; exit 0; }
if ! git -C "$_top" --no-optional-locks rev-parse --verify -q HEAD >/dev/null 2>&1; then
  printf 'DISABLED=No commits yet.\n'
  exit 0
fi
_br="$(git -C "$_top" --no-optional-locks symbolic-ref --quiet --short HEAD 2>/dev/null || true)"
_up="$(git -C "$_top" --no-optional-locks rev-parse --abbrev-ref --symbolic-full-name @{u} 2>/dev/null || true)"
printf 'UP=%%s\n' "$_up"
_ahead=0
if [ -n "$_up" ]; then
  _ab="$(git -C "$_top" --no-optional-locks rev-list --left-right --count "@{u}...HEAD" 2>/dev/null || true)"
  printf 'AB=%%s\n' "$_ab"
  _ahead="$(printf '%%s' "$_ab" | awk '{print $2+0}')"
fi
_rem="origin"
case "$_up" in
  */*) _rem="${_up%%/*}" ;;
esac
_base=""
if [ -n "$_exp" ]; then
  if git -C "$_top" --no-optional-locks merge-base "$_exp" HEAD >/dev/null 2>&1; then
    _base="$_exp"
  else
    printf 'DISABLED=Cannot resolve base branch "%%s".\n' "$_exp"
    exit 0
  fi
else
  if [ -z "$_br" ]; then
    printf 'DISABLED=HEAD is detached.\n'
    exit 0
  fi
  _def="$(git -C "$_top" --no-optional-locks symbolic-ref --quiet --short "refs/remotes/$_rem/HEAD" 2>/dev/null || true)"
  for _c in "$_def" "$_rem/main" "$_rem/master" "main" "master"; do
    [ -n "$_c" ] || continue
    if git -C "$_top" --no-optional-locks rev-parse --verify -q "$_c^{commit}" >/dev/null 2>&1 && git -C "$_top" --no-optional-locks merge-base "$_c" HEAD >/dev/null 2>&1; then
      _base="$_c"
      break
    fi
  done
  if [ -z "$_base" ]; then
    printf 'DISABLED=No base branch found.\n'
    exit 0
  fi
fi
_on=0
if [ -n "$_br" ] && { [ "$_base" = "$_br" ] || [ "$_base" = "$_rem/$_br" ]; }; then
  _on=1
  printf 'ON_BASE=1\n'
fi
if [ "$_on" = "1" ] && [ -n "$_up" ] && [ "$_ahead" -gt 0 ] 2>/dev/null; then
  _base="$_up"
fi
printf 'BASE=%%s\n' "$_base"`, sshremote.RemotePathPrelude, sshremote.ShellQuote(target), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), sshremote.ShellQuote(explicitBase))
	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return "", false, "", 0, 0, "", err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "BASE="):
			resolved = strings.TrimPrefix(line, "BASE=")
		case line == "ON_BASE=1":
			onBase = true
		case strings.HasPrefix(line, "UP="):
			upstream = strings.TrimPrefix(line, "UP=")
		case strings.HasPrefix(line, "AB="):
			f := strings.Fields(strings.TrimPrefix(line, "AB="))
			if len(f) >= 2 {
				behind, _ = strconv.ParseInt(f[0], 10, 64)
				ahead, _ = strconv.ParseInt(f[1], 10, 64)
			}
		case strings.HasPrefix(line, "DISABLED="):
			disabled = strings.TrimPrefix(line, "DISABLED=")
		}
	}
	return resolved, onBase, upstream, ahead, behind, disabled, nil
}

// GitDiffSearch streams cross-file diff search on a direct-SSH remote host,
// parsing tracked unified diffs directly from SSH stdout (cancelling & reaping
// early at MaxMatches) and streaming eligible untracked files under the same
// budget for uncommitted and branch scopes.
func GitDiffSearch(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitDiffSearch) (*protocol.GitDiffSearchResult, error) {
	query := req.GetQuery()
	if query == "" {
		return nil, errors.New("search query is empty")
	}
	if err := rejectLeadingDash("base", req.GetBase()); err != nil {
		return nil, err
	}
	if err := rejectLeadingDash("commit", req.GetCommit()); err != nil {
		return nil, err
	}
	scope := strings.TrimSpace(req.GetDiffScope())
	if scope == "" {
		scope = protocol.DiffScopeUncommitted
	}
	if scope == protocol.DiffScopeLatestTurn {
		return nil, errSSHLatestTurnUnsupported()
	}

	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	const flags = `-c core.quotePath=false --no-optional-locks`
	const dflags = `--no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ --ignore-submodules --no-color --unified=3`

	// Compute literal subfolder restriction inside the remote shell whenever _d
	// resolves to a proper subdirectory of _top, preventing folder-scoped
	// searches from widening to sibling directories.
	const subfolderPrelude = `
_top="$(git -C "$_d" --no-optional-locks rev-parse --show-toplevel)"
_real_d="$(cd "$_d" && pwd -P)"
_real_top="$(cd "$_top" && pwd -P)"
_sub=""
case "$_real_d" in
  "$_real_top"/*) _sub="${_real_d#"$_real_top/"}" ;;
esac`

	var (
		script        string
		scanUntracked bool
		resolvedBase  string
	)
	switch scope {
	case protocol.DiffScopeUncommitted:
		scanUntracked = true
		script = fmt.Sprintf(`%s; set -e; _d=%s; %s%s
if git -C "$_top" --no-optional-locks rev-parse --verify -q HEAD >/dev/null 2>&1; then
  _base="HEAD"
else
  _base="4b825dc642cb6eb9a060e54bf8d69288fbee4904"
fi
if [ -n "$_sub" ]; then
  git -C "$_top" %s --literal-pathspecs diff -M %s "$_base" -- "$_sub"
else
  git -C "$_top" %s diff -M %s "$_base"
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), subfolderPrelude, flags, dflags, flags, dflags)

	case protocol.DiffScopeCommit:
		script = fmt.Sprintf(`%s; set -e; _d=%s; %s; _h=%s%s
_p="$(git -C "$_top" --no-optional-locks rev-parse --verify -q "$_h^" 2>/dev/null || echo 4b825dc642cb6eb9a060e54bf8d69288fbee4904)"
if [ -n "$_sub" ]; then
  git -C "$_top" %s --literal-pathspecs diff-tree -p -r -M --root %s "$_p" "$_h" -- "$_sub"
else
  git -C "$_top" %s diff-tree -p -r -M --root %s "$_p" "$_h"
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), sshremote.ShellQuote(req.GetCommit()), subfolderPrelude, flags, dflags, flags, dflags)

	case protocol.DiffScopeBranch:
		scanUntracked = true
		base := strings.TrimSpace(req.GetBase())
		explicit := ""
		if base != "" && base != "auto" {
			explicit = base
		}
		resolved, _, _, _, _, disabled, err := resolveRemoteBase(ctx, h, controlPath, remoteHome, req.GetRoot(), explicit)
		if err != nil {
			return nil, err
		}
		resolvedBase = resolved
		if disabled != "" {
			return &protocol.GitDiffSearchResult{
				DiffScope:      scope,
				ResolvedBase:   resolvedBase,
				DisabledReason: disabled,
			}, nil
		}
		script = fmt.Sprintf(`%s; set -e; _d=%s; %s; _b=%s%s
_mb="$(git -C "$_top" --no-optional-locks merge-base "$_b" HEAD)"
if [ -n "$_sub" ]; then
  git -C "$_top" %s --literal-pathspecs diff -M %s "$_mb" -- "$_sub"
else
  git -C "$_top" %s diff -M %s "$_mb"
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), sshremote.ShellQuote(resolved), subfolderPrelude, flags, dflags, flags, dflags)

	default:
		return nil, fmt.Errorf("unknown diff_scope %q", scope)
	}

	opts := gitref.DiffSearchOptions{
		MaxMatches: int(req.GetMaxMatches()),
	}
	var parsed gitref.DiffSearchOutput
	if err := sshremote.StreamSSH(ctx, h, controlPath, script, func(r io.Reader) (bool, error) {
		var err error
		parsed, err = gitref.ParseDiffSearchStreamCtx(ctx, r, query, opts)
		return parsed.BudgetReached, err
	}); err != nil {
		return nil, err
	}

	if scanUntracked {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := streamRemoteUntrackedSearch(ctx, h, controlPath, root, subfolderPrelude, query, opts, &parsed); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &protocol.GitDiffSearchResult{
		DiffScope:    scope,
		Matches:      parsed.Matches,
		TotalFiles:   int32(parsed.TotalFiles),
		Truncated:    parsed.Truncated,
		ResolvedBase: resolvedBase,
	}, nil
}

// streamRemoteUntrackedSearch streams eligible non-ignored untracked files
// (regular, non-symlink, inside realpath(_top), <= 4 MiB, non-binary) over SSH
// framed as "<path>\0<size>\0<bytes>" and feeds each into SearchUntrackedReaderCtx.
func streamRemoteUntrackedSearch(ctx context.Context, h config.SSHHost, controlPath, root, subfolderPrelude, query string, opts gitref.DiffSearchOptions, out *gitref.DiffSearchOutput) error {
	script := fmt.Sprintf(`%s; set -e; _d=%s; %s%s
if [ -n "$_sub" ]; then
  _ls() { git -C "$_top" --no-optional-locks --literal-pathspecs ls-files --others --exclude-standard --full-name -z -- "$_sub"; }
else
  _ls() { git -C "$_top" --no-optional-locks ls-files --others --exclude-standard --full-name -z -- :/; }
fi
if command -v python3 >/dev/null 2>&1; then
  _ls | python3 -c '
import os, stat, sys
real_root = os.path.realpath(sys.argv[1])
max_bytes = 4 * 1024 * 1024
flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
raw = sys.stdin.buffer.read().split(b"\0")
for item in raw:
    if not item:
        continue
    rel = item.decode("utf-8", "surrogateescape")
    fp = os.path.join(real_root, rel)
    try:
        parent = os.path.realpath(os.path.dirname(fp))
        if parent != real_root and not parent.startswith(real_root + os.sep):
            continue
        st = os.lstat(fp)
        if not stat.S_ISREG(st.st_mode) or st.st_size > max_bytes:
            continue
        fd = os.open(fp, flags)
        try:
            fst = os.fstat(fd)
            if not stat.S_ISREG(fst.st_mode) or fst.st_size > max_bytes:
                continue
            with os.fdopen(fd, "rb") as f:
                fd = -1
                data = f.read(max_bytes + 1)
        finally:
            if fd >= 0:
                os.close(fd)
        if len(data) > max_bytes or b"\0" in data[:8000]:
            continue
        sys.stdout.buffer.write(item + b"\0" + str(len(data)).encode() + b"\0" + data)
        sys.stdout.buffer.flush()
    except OSError:
        continue
' "$_top"
else
  _ls | while IFS= read -r -d '' _u; do
    _dir="$(dirname "$_u")"
    _real_p="$(cd "$_real_top/$_dir" 2>/dev/null && pwd -P)" || continue
    case "$_real_p" in
      "$_real_top"|"$_real_top"/*) ;;
      *) continue ;;
    esac
    _fp="$_real_p/$(basename "$_u")"
    [ ! -L "$_fp" ] && [ -f "$_fp" ] || continue
    _sz="$(head -c 4194305 "$_fp" 2>/dev/null | wc -c | tr -d ' ')"
    [ "$_sz" -le 4194304 ] 2>/dev/null || continue
    printf '%%s\0%%s\0' "$_u" "$_sz"
    head -c "$_sz" "$_fp"
  done
fi`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_d", `"$HOME"`), subfolderPrelude)

	return sshremote.StreamSSH(ctx, h, controlPath, script, func(r io.Reader) (bool, error) {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			pBytes, err := br.ReadBytes(0)
			if len(pBytes) == 0 && err == io.EOF {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			filePath := string(pBytes[:len(pBytes)-1])
			szBytes, err := br.ReadBytes(0)
			if err != nil {
				return false, err
			}
			sz, err := strconv.ParseInt(string(szBytes[:len(szBytes)-1]), 10, 64)
			if err != nil || sz < 0 || sz > gitref.MaxSearchFileBytes {
				return false, fmt.Errorf("invalid untracked frame size %q", string(szBytes))
			}
			if out.BudgetReached {
				out.Truncated = true
				return true, nil
			}
			lr := io.LimitReader(br, sz)
			if err := gitref.SearchUntrackedReaderCtx(ctx, filePath, query, lr, opts, out); err != nil {
				return false, err
			}
			// Drain any unread remainder of this file frame so the next frame aligns cleanly.
			if _, err := io.Copy(io.Discard, lr); err != nil {
				return false, err
			}
			if out.BudgetReached {
				return true, nil
			}
		}
	})
}

// GitShow inspects a single commit on the remote SSH host.
func GitShow(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitShow) (*protocol.GitCommitInfo, error) {
	if err := rejectLeadingDash("commit hash", req.GetHash()); err != nil {
		return nil, err
	}
	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	script := fmt.Sprintf(`%s; set -e; _r=%s; %s; _h=%s
_top="$(git -C "$_r" --no-optional-locks rev-parse --show-toplevel)"
git -C "$_top" --no-optional-locks show -s --format='%%H%%x1f%%P%%x1f%%an%%x1f%%ae%%x1f%%ct%%x1f%%s%%x1f%%b' "$_h" --
printf '\n===FILES===\n'
_p="$(git -C "$_top" --no-optional-locks rev-parse --verify -q "$_h^" 2>/dev/null || echo 4b825dc642cb6eb9a060e54bf8d69288fbee4904)"
git -C "$_top" --no-optional-locks diff-tree --no-commit-id --name-status -r -M --root "$_p" "$_h" --`, sshremote.RemotePathPrelude, sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`), sshremote.ShellQuote(req.GetHash()))
	if gitops.IsStashRef(req.GetHash()) {
		// A stash keeps its untracked files in its rootless third parent.
		script += `
if git -C "$_top" --no-optional-locks rev-parse --verify -q "$_h^3" >/dev/null 2>&1; then
git -C "$_top" --no-optional-locks diff-tree --no-commit-id --name-status -r --root 4b825dc642cb6eb9a060e54bf8d69288fbee4904 "$_h^3" --
fi`
	}

	out, err := sshremote.RunSSH(ctx, h, controlPath, script)
	if err != nil {
		return nil, err
	}
	metaPart, filesPart, _ := strings.Cut(string(out), "\n===FILES===\n")
	parts := strings.Split(strings.TrimRight(metaPart, "\r\n"), "\x1f")
	info := &protocol.GitCommitInfo{Commit: &protocol.GitCommit{Hash: req.GetHash()}}
	if len(parts) >= 6 {
		info.Commit.Hash = parts[0]
		if parts[1] != "" {
			info.Commit.Parents = strings.Fields(parts[1])
		}
		info.Commit.Author = parts[2]
		info.Email = parts[3]
		if ts, err := strconv.ParseInt(parts[4], 10, 64); err == nil && ts > 0 {
			info.Commit.Time = timestamppb.New(time.Unix(ts, 0))
		}
		info.Commit.Subject = parts[5]
		if len(parts) >= 7 {
			info.Body = strings.TrimSpace(parts[6])
		}
	}
	for line := range strings.SplitSeq(filesPart, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 {
			continue
		}
		if slices.ContainsFunc(info.Files, func(g *protocol.GitFile) bool { return g.GetPath() == f[len(f)-1] }) {
			continue // a stash's untracked file listed again
		}
		gf := &protocol.GitFile{Path: f[1], Status: protocol.GitModified}
		switch {
		case strings.HasPrefix(f[0], "A"):
			gf.Status = protocol.GitAdded
		case strings.HasPrefix(f[0], "D"):
			gf.Status = protocol.GitDeleted
		case strings.HasPrefix(f[0], "R") && len(f) >= 3:
			gf.Status = protocol.GitRenamed
			gf.From = f[1]
			gf.Path = f[2]
		}
		info.Files = append(info.Files, gf)
	}
	return info, nil
}

// GitRun executes a git operation (commit, push, pull, fetch, checkout, branch,
// stash, discard, clone, etc.) on the remote SSH host.
func GitRun(ctx context.Context, h config.SSHHost, controlPath, remoteHome string, req *protocol.GitRun) (*protocol.GitResult, error) {
	root := sshremote.ExpandRemotePath(req.GetRoot(), remoteHome)
	cmd, err := gitRunCommand(root, req)
	if err != nil {
		return nil, err
	}
	out, err := sshremote.RunSSH(ctx, h, controlPath, cmd)
	if err != nil {
		return nil, err
	}
	return &protocol.GitResult{Output: strings.TrimSpace(string(out))}, nil
}

func gitRunCommand(root string, req *protocol.GitRun) (string, error) {
	absRoot := sshremote.IsRemoteAbsPath(root)
	prefix := sshremote.RemotePathPrelude + "; "
	if !absRoot {
		prefix += fmt.Sprintf("_r=%s; %s; ", sshremote.ShellQuote(root), sshremote.ShellExpandRemotePath("_r", `"$HOME"`))
	}
	gitCmd := func(args ...string) string {
		if absRoot {
			return sshremote.ShellJoin(append([]string{"git", "-C", root}, args...))
		}
		return `git -C "$_r" ` + sshremote.ShellJoin(args)
	}
	switch req.GetOp() {
	case protocol.GitOpCommit:
		var b strings.Builder
		b.WriteString(prefix + "set -e; ")
		b.WriteString("unmerged=$(" + gitCmd("ls-files", "-u", "--", ":/") + "); ")
		b.WriteString(`if [ -n "$unmerged" ]; then echo 'resolve conflicts before committing' >&2; exit 1; fi; `)
		paths := req.GetPaths()
		cargs := []string{"--literal-pathspecs", "commit"}
		if req.GetAmend() {
			cargs = append(cargs, "--amend")
		}
		if msg := strings.TrimSpace(req.GetMessage()); msg != "" {
			cargs = append(cargs, "-m", msg)
		} else if req.GetAmend() {
			cargs = append(cargs, "--no-edit")
		} else {
			return "", errors.New("a commit needs a message")
		}
		if len(paths) > 0 {
			b.WriteString(gitCmd(append([]string{"--literal-pathspecs", "add", "-A", "--"}, paths...)...) + "; ")
			cargs = append(append(cargs, "--"), paths...)
		} else if req.GetAmend() {
			cargs = append(cargs, "--only", "--allow-empty")
		} else {
			b.WriteString(gitCmd("add", "-A") + "; ")
		}
		b.WriteString(gitCmd(cargs...))
		return b.String(), nil
	case protocol.GitOpPush:
		if req.GetForce() {
			return "", errors.New("force push is not supported in direct SSH mode (install makod on the remote host)")
		}
		return prefix + gitCmd("push"), nil
	case protocol.GitOpPull:
		args := []string{"pull"}
		if req.GetRebase() {
			args = append(args, "--rebase")
		} else {
			args = append(args, "--ff-only")
		}
		return prefix + gitCmd(args...), nil
	case protocol.GitOpFetch:
		return prefix + gitCmd("fetch", "--all", "--prune"), nil
	case protocol.GitOpCheckout:
		if err := rejectLeadingDash("branch", req.GetBranch()); err != nil {
			return "", err
		}
		return prefix + gitCmd("checkout", "--ignore-other-worktrees", req.GetBranch(), "--"), nil
	case protocol.GitOpBranch:
		if err := rejectLeadingDash("branch", req.GetBranch()); err != nil {
			return "", err
		}
		if err := rejectLeadingDash("commit", req.GetCommit()); err != nil {
			return "", err
		}
		args := []string{"checkout", "-b", req.GetBranch()}
		if req.GetCommit() != "" {
			args = append(args, req.GetCommit())
		}
		return prefix + gitCmd(args...), nil
	case protocol.GitOpStash:
		paths := req.GetPaths()
		if len(paths) == 0 {
			args := []string{"stash", "push", "-u"}
			if req.GetMessage() != "" {
				args = append(args, "-m", req.GetMessage())
			}
			return prefix + gitCmd(args...), nil
		}
		// The paths are the root's; git stash push reads its pathspecs from
		// the top of the work tree, so each is made the top's.
		args := []string{"--literal-pathspecs", "stash", "push", "--include-untracked"}
		if msg := strings.TrimSpace(req.GetMessage()); msg != "" {
			args = append(args, "-m", msg)
		}
		var b strings.Builder
		b.WriteString(prefix + "set -e; ")
		b.WriteString("_top=\"$(" + gitCmd("rev-parse", "--show-toplevel") + ")\"; ")
		b.WriteString("_pfx=\"$(" + gitCmd("rev-parse", "--show-prefix") + ")\"; ")
		b.WriteString(`git -C "$_top" ` + sshremote.ShellJoin(append(args, "--")))
		for _, p := range paths {
			if err := validateRemoteRelPath(p, false); err != nil {
				return "", err
			}
			if slices.ContainsFunc(strings.Split(path.Clean(p), "/"), func(seg string) bool { return strings.EqualFold(seg, ".git") }) {
				return "", fmt.Errorf("%q is not a file in the work tree", p)
			}
			b.WriteString(` "$_pfx"` + sshremote.ShellQuote(path.Clean(p)))
		}
		return b.String(), nil
	case protocol.GitOpStashApply:
		return prefix + gitCmd("stash", "apply", fmt.Sprintf("stash@{%d}", req.GetStash())), nil
	case protocol.GitOpStashPop:
		return prefix + gitCmd("stash", "pop", fmt.Sprintf("stash@{%d}", req.GetStash())), nil
	case protocol.GitOpStashDrop:
		return prefix + gitCmd("stash", "drop", fmt.Sprintf("stash@{%d}", req.GetStash())), nil
	case protocol.GitOpDiscardFiles:
		return prefix + gitCmd(append([]string{"checkout", "--"}, req.GetPaths()...)...), nil
	case protocol.GitOpDeleteBranch:
		if err := rejectLeadingDash("branch", req.GetBranch()); err != nil {
			return "", err
		}
		flag := "-d"
		if req.GetForce() {
			flag = "-D"
		}
		return prefix + gitCmd("branch", flag, "--", req.GetBranch()), nil
	case protocol.GitOpClone:
		if err := rejectLeadingDash("clone URL", req.GetMessage()); err != nil {
			return "", err
		}
		if absRoot {
			return fmt.Sprintf(`%smkdir -p -- "$(dirname -- %s)" && git clone -- %s %s`, prefix, sshremote.ShellQuote(root), sshremote.ShellQuote(req.GetMessage()), sshremote.ShellQuote(root)), nil
		}
		return fmt.Sprintf(`%smkdir -p -- "$(dirname -- "$_r")" && git clone -- %s "$_r"`, prefix, sshremote.ShellQuote(req.GetMessage())), nil
	default:
		return "", fmt.Errorf("git op %q is not supported in direct SSH mode (install makod on the remote host for full git operations)", req.GetOp())
	}
}
