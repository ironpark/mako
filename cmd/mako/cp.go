package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const cpCmdUsage = `Usage:
  mako cp [-r|-R] [-p] [--json] <src>... <dst>

Copy files and directories atomically between local paths and remote Mako nodes
using scp-style <node>:<path> (or ssh:<id>:<path>) endpoints.

Examples:
  mako cp ./artifact.tar.gz build-box:~/releases/
  mako cp ssh:prod:/var/log/app.log ./app.log
  mako cp -rp laptop:~/project/dist prod:/srv/www/dist
`

const defaultCpChunkSize = 2 << 20 // 2 MiB per ReadFile/WriteFile RPC

type cpEndpoint struct {
	Raw           string
	Remote        bool
	NodeRef       string
	NodeID        string
	Path          string
	ResolvedPath  string
	TrailingSlash bool
}

type cpItemResult struct {
	Source          string `json:"source"`
	Destination     string `json:"destination"`
	SourceNode      string `json:"source_node,omitempty"`
	DestinationNode string `json:"destination_node,omitempty"`
	Bytes           int64  `json:"bytes"`
	Files           int    `json:"files"`
	Directories     int    `json:"directories"`
}

type cpReport struct {
	Items            []cpItemResult `json:"items"`
	TotalBytes       int64          `json:"total_bytes"`
	TotalFiles       int            `json:"total_files"`
	TotalDirectories int            `json:"total_directories"`
}

type cpOptions struct {
	chunkSize  int64
	cwd        string
	localOS    string                               // runtime.GOOS unless a test gives another
	afterChunk func(dst string, offset int64) error // test hook for mid-transfer failure injection
}

func cpIsOfflineArgs(args []string) bool {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	_ = fs.Bool("r", false, "")
	_ = fs.Bool("R", false, "")
	_ = fs.Bool("p", false, "")
	_ = fs.Bool("json", false, "")
	_, err := parseFlagsBeforeDashDash(fs, args)
	return errors.Is(err, flag.ErrHelp)
}

func cpOfflineCmd(stdout io.Writer) error {
	_, err := io.WriteString(stdout, cpCmdUsage)
	return err
}

func cpCmd(ctx context.Context, c *client.Client, args []string, stdout, stderr io.Writer) error {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runCp(sigCtx, c, cpOptions{}, args, stdout, stderr)
}

func ensureStrictNodeRevision(local *protocol.Node, nodes []*protocol.Node, targetNodeID string, minRev uint32, feature string) error {
	min := int64(minRev)
	if local != nil && local.GetRevision() < min {
		return fmt.Errorf("local daemon runs protocol revision %d (need >= %d for %s); upgrade and restart makod",
			local.GetRevision(), minRev, feature)
	}
	if targetNodeID == "" || (local != nil && local.GetId() == targetNodeID) {
		return nil
	}
	for _, n := range nodes {
		if n.GetId() != targetNodeID {
			continue
		}
		if rev := n.GetRevision(); rev < min {
			name := cmp.Or(n.GetName(), targetNodeID)
			return fmt.Errorf("node %s runs protocol revision %d (need >= %d for %s); upgrade and restart makod on that node",
				name, rev, minRev, feature)
		}
		return nil
	}
	return nil
}

func runCp(ctx context.Context, c *client.Client, opts cpOptions, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	recLower := fs.Bool("r", false, "copy directories recursively")
	recUpper := fs.Bool("R", false, "copy directories recursively")
	preserveFlag := fs.Bool("p", false, "preserve file permissions and modification times")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, cpCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) < 2 {
		return errors.New("cp requires at least one source and a destination (usage: mako cp [-r] [-p] <src>... <dst>)")
	}

	recursive := *recLower || *recUpper
	preserve := *preserveFlag
	chunkSize := opts.chunkSize
	if chunkSize <= 0 {
		chunkSize = defaultCpChunkSize
	}
	cwd := opts.cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}

	rawSrcs := pos[:len(pos)-1]
	rawDst := pos[len(pos)-1]

	srcs := make([]cpEndpoint, len(rawSrcs))
	hasRemote := false
	for i, raw := range rawSrcs {
		ep, err := parseCpEndpoint(raw)
		if err != nil {
			return err
		}
		if ep.Remote {
			hasRemote = true
		}
		srcs[i] = ep
	}
	dst, err := parseCpEndpoint(rawDst)
	if err != nil {
		return err
	}
	if dst.Remote {
		hasRemote = true
	}

	localID := ""
	if c != nil && c.Node() != nil {
		localID = c.Node().GetId()
	}

	eng := &cpEngine{
		c:           c,
		localNodeID: localID,
		localOS:     cmp.Or(opts.localOS, runtime.GOOS),
		chunkSize:   chunkSize,
		cwd:         cwd,
		preserve:    preserve,
		stderr:      stderr,
		afterChunk:  opts.afterChunk,
		remoteHome:  map[string]string{},
		nodeOS:      map[string]string{},
	}

	if hasRemote {
		if c == nil {
			return errors.New("cp: remote endpoint requires a daemon connection")
		}
		nodes, err := c.Nodes(ctx)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if id := n.GetId(); id != "" {
				eng.nodeOS[id] = strings.ToLower(strings.TrimSpace(n.GetOs()))
			}
		}
		if c.Node() != nil && localID != "" {
			eng.nodeOS[localID] = strings.ToLower(strings.TrimSpace(c.Node().GetOs()))
		}
		checkedSrcRev := map[string]bool{}
		checkedDstRev := map[string]bool{}
		resolveRemote := func(ep *cpEndpoint, isDst bool) error {
			if !ep.Remote {
				return nil
			}
			id, count := resolveNodeRef(localID, nodes, ep.NodeRef)
			switch {
			case count == 0:
				return fmt.Errorf("unknown node %q in %q", ep.NodeRef, ep.Raw)
			case count > 1:
				return fmt.Errorf("node %q in %q matches %d nodes; give more of its ID", ep.NodeRef, ep.Raw, count)
			}
			ep.NodeID = id
			if isDst {
				// Remote atomic temp-and-replace requires RevisionOpenAndAtomicCopy
				// (FileOp.Replace + WriteFile.Mode). Gate upfront before uploading
				// any .mako-cp-*.tmp chunks.
				if !checkedDstRev[id] {
					if err := ensureStrictNodeRevision(c.Node(), nodes, id, protocol.RevisionOpenAndAtomicCopy, "cp"); err != nil {
						return err
					}
					checkedDstRev[id] = true
				}
			} else if id != localID && !checkedSrcRev[id] {
				if err := ensureRevisionSupport(ctx, c, id, protocol.RevisionTransfers, "cp"); err != nil {
					return err
				}
				checkedSrcRev[id] = true
			}
			resolved, err := eng.resolveRemotePath(ctx, id, ep.Path)
			if err != nil {
				return fmt.Errorf("resolve %s: %w", ep.Raw, err)
			}
			ep.ResolvedPath = resolved
			return nil
		}
		for i := range srcs {
			if err := resolveRemote(&srcs[i], false); err != nil {
				return err
			}
		}
		if err := resolveRemote(&dst, true); err != nil {
			return err
		}
	}

	for i := range srcs {
		if !srcs[i].Remote {
			resolved, err := resolveLocalCpPath(srcs[i].Path, cwd)
			if err != nil {
				return err
			}
			srcs[i].ResolvedPath = resolved
		}
	}
	if !dst.Remote {
		resolved, err := resolveLocalCpPath(dst.Path, cwd)
		if err != nil {
			return err
		}
		dst.ResolvedPath = resolved
	}

	dstStat, err := eng.statEndpoint(ctx, dst)
	if err != nil {
		return err
	}
	if len(srcs) > 1 && (!dstStat.exists || !dstStat.isDir) {
		return fmt.Errorf("destination %q must be an existing directory when copying multiple sources", dst.Raw)
	}

	var report cpReport
	for _, src := range srcs {
		item, err := eng.copySource(ctx, src, dst, dstStat, len(srcs) > 1, recursive)
		if err != nil {
			return err
		}
		report.Items = append(report.Items, item)
		report.TotalBytes += item.Bytes
		report.TotalFiles += item.Files
		report.TotalDirectories += item.Directories
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	}
	if eng.left > 0 {
		return fmt.Errorf("%d not copied: %s cannot hold the names", eng.left, dst.Raw)
	}
	return nil
}

// splitRemoteNodePrefix splits `<node>:<path>` and `ssh:<id>:<path>` endpoints,
// returning ok=false when raw is a local path (including Windows drive letters,
// UNC paths, `~` paths, or paths with `/` or `\` before the node prefix).
func splitRemoteNodePrefix(raw string) (nodeRef, remotePath string, hasLeadingColon, ok bool) {
	if isWindowsDrivePath(raw) || isWindowsUNCPath(raw) || strings.HasPrefix(raw, "~") {
		return "", "", false, false
	}
	colon := strings.IndexByte(raw, ':')
	if colon < 0 {
		return "", "", false, false
	}
	if colon == 0 {
		return "", "", true, false
	}
	firstPrefix := raw[:colon]
	if strings.ContainsAny(firstPrefix, `/\`) {
		return "", "", false, false
	}
	rest := raw[colon+1:]
	if firstPrefix == strings.TrimSuffix(config.SSHNodePrefix, ":") && !strings.HasPrefix(rest, "//") {
		if colon2 := strings.IndexByte(rest, ':'); colon2 == 0 {
			return "", "", true, false
		} else if colon2 > 0 && !strings.ContainsAny(rest[:colon2], `/\`) {
			return raw[:colon+1+colon2], rest[colon2+1:], false, true
		}
	}
	return firstPrefix, rest, false, true
}

// parseCpEndpoint splits raw into either a local path endpoint or a remote
// <node>:<path> / ssh:<id>:<path> endpoint. Windows drive paths (C:\..., C:/...,
// D:rel), UNC paths (\\server\share), and paths containing '/' or '\' before the
// first ':' (such as ./foo:bar or /tmp/a:b) are always parsed as local paths.
func parseCpEndpoint(raw string) (cpEndpoint, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, 0) {
		return cpEndpoint{}, errors.New("empty or invalid path argument")
	}
	nodeRef, remotePath, leadingColon, isRemote := splitRemoteNodePrefix(raw)
	if leadingColon {
		return cpEndpoint{}, fmt.Errorf("missing node name before ':' in %q (use ./%s for a local file)", raw, raw)
	}
	if !isRemote {
		return cpEndpoint{
			Raw:           raw,
			Path:          raw,
			TrailingSlash: hasTrailingPathSep(raw),
		}, nil
	}
	trailing := hasTrailingPathSep(remotePath)
	if remotePath == "" {
		remotePath = "~"
		trailing = true
	}
	return cpEndpoint{
		Raw:           raw,
		Remote:        true,
		NodeRef:       nodeRef,
		Path:          remotePath,
		TrailingSlash: trailing,
	}, nil
}

func hasTrailingPathSep(p string) bool {
	if len(p) <= 1 {
		return false
	}
	last := p[len(p)-1]
	return last == '/' || last == '\\'
}

func resolveLocalCpPath(raw, cwd string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("invalid NUL byte in path %q", raw)
	}
	expanded := expandHome(raw)
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(cwd, expanded)
	}
	return filepath.Clean(expanded), nil
}

type endpointStat struct {
	exists  bool
	isDir   bool
	size    int64
	perm    fs.FileMode
	modTime time.Time
	dir     *protocol.Dir // cached listing when stat came from ListDir on a remote directory
}

type cpEngine struct {
	c           *client.Client
	localNodeID string
	localOS     string
	chunkSize   int64
	cwd         string
	preserve    bool
	stderr      io.Writer
	afterChunk  func(dst string, offset int64) error
	remoteHome  map[string]string
	nodeOS      map[string]string
	left        int // entries left out, as the destination has no such names
}

func (e *cpEngine) warnSkip(format string, args ...any) {
	if e != nil && e.stderr != nil {
		fmt.Fprintf(e.stderr, "mako cp: "+format+"\n", args...)
	}
}

// leaveOut says that src is not copied, as dstDir can have nothing of its name.
func (e *cpEngine) leaveOut(src, dstDir string) {
	e.left++
	e.warnSkip("not copied: %q has a name %s cannot hold", src, dstDir)
}

func (e *cpEngine) isWindowsRemote(nodeID string, paths ...string) bool {
	if e != nil && e.nodeOS[nodeID] != "" {
		return e.nodeOS[nodeID] == "windows"
	}
	for _, p := range paths {
		if isWindowsStylePath(p) {
			return true
		}
	}
	return false
}

// isWindowsSide reports whether ep, a source or the destination, is on Windows.
func (e *cpEngine) isWindowsSide(ep cpEndpoint, paths ...string) bool {
	if !ep.Remote {
		localOS := runtime.GOOS
		if e != nil && e.localOS != "" {
			localOS = e.localOS
		}
		return strings.EqualFold(localOS, "windows")
	}
	all := make([]string, 0, 2+len(paths))
	all = append(all, ep.ResolvedPath, ep.Path)
	all = append(all, paths...)
	return e.isWindowsRemote(ep.NodeID, all...)
}

// sanitizePermForSource masks synthetic Windows permission bits (where Go
// reports 0666 for writable regular files and 0777 for directories) so copying
// from Windows to a Unix destination never creates world- or group-writable
// files or directories.
func sanitizePermForSource(winSrc bool, perm fs.FileMode) fs.FileMode {
	perm &= 0o777
	if perm == 0 || !winSrc {
		return perm
	}
	return perm &^ 0o022
}

func (e *cpEngine) nodeHome(ctx context.Context, nodeID string) (string, error) {
	if home, ok := e.remoteHome[nodeID]; ok {
		return home, nil
	}
	dir, err := e.c.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: "~"})
	if err != nil {
		return "", err
	}
	home := strings.TrimSpace(dir.GetPath())
	if home == "" {
		return "", fmt.Errorf("daemon on node %s returned empty home path", short(nodeID))
	}
	e.remoteHome[nodeID] = home
	return home, nil
}

func (e *cpEngine) resolveRemotePath(ctx context.Context, nodeID, raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("invalid NUL byte in remote path %q", raw)
	}
	p := strings.TrimSpace(raw)
	if p == "" || p == "~" {
		return e.nodeHome(ctx, nodeID)
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := e.nodeHome(ctx, nodeID)
		if err != nil {
			return "", err
		}
		return joinRemotePath(home, p[2:]), nil
	}
	if isRemoteAbsPath(p) {
		return cleanRemotePath(p), nil
	}
	home, err := e.nodeHome(ctx, nodeID)
	if err != nil {
		return "", err
	}
	return joinRemotePath(home, p), nil
}

func isWindowsStylePath(p string) bool {
	return isWindowsDrivePath(p) || isWindowsUNCPath(p) || (strings.Contains(p, `\`) && !strings.HasPrefix(p, "/"))
}

// isUnixPath reports whether p is an absolute path of a Unix node, where a
// backslash is a character of a name.
func isUnixPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//")
}

func joinRemotePath(base, rel string) string {
	if isUnixPath(base) {
		return path.Join(base, rel)
	}
	win := isWindowsStylePath(base)
	bNorm := strings.ReplaceAll(base, `\`, `/`)
	rNorm := strings.ReplaceAll(rel, `\`, `/`)
	var joined string
	if isWindowsDrivePath(bNorm) {
		drive := strings.ToUpper(bNorm[:2])
		rest := bNorm[2:]
		if rest == "" {
			rest = "/"
		}
		joined = drive + path.Join(rest, rNorm)
	} else if strings.HasPrefix(bNorm, "//") {
		joined = "//" + strings.TrimPrefix(path.Join("/"+strings.TrimLeft(bNorm, "/"), rNorm), "/")
	} else {
		joined = path.Join(bNorm, rNorm)
	}
	if win {
		return strings.ReplaceAll(joined, `/`, `\`)
	}
	return joined
}

func splitRemoteParentBase(p string) (parent, base string) {
	win := isWindowsStylePath(p)
	norm := p
	if !isUnixPath(p) {
		norm = strings.ReplaceAll(p, `\`, `/`)
	}
	norm = strings.TrimRight(norm, "/")
	if norm == "" {
		return "/", ""
	}
	if isWindowsDrivePath(norm) && len(norm) == 2 {
		if win {
			return strings.ToUpper(norm) + `\`, ""
		}
		return strings.ToUpper(norm) + "/", ""
	}
	dir := path.Dir(norm)
	if strings.HasPrefix(norm, "//") {
		dir = "/" + path.Dir(norm[1:]) // a share, which path would clean to a folder
	}
	b := path.Base(norm)
	if b == "." || b == "/" {
		b = ""
	}
	if isWindowsDrivePath(dir) && len(dir) == 2 {
		dir += "/"
	}
	if win {
		dir = strings.ReplaceAll(dir, `/`, `\`)
	}
	return dir, b
}

func endpointBaseName(ep cpEndpoint) string {
	if ep.Remote {
		_, b := splitRemoteParentBase(ep.ResolvedPath)
		return b
	}
	b := filepath.Base(ep.ResolvedPath)
	if b == "." || b == string(filepath.Separator) || (isWindowsDrivePath(b) && len(b) <= 3) {
		return ""
	}
	return b
}

func isRemoteNotExistErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "file does not exist") ||
		strings.Contains(msg, "file not found:") ||
		strings.Contains(msg, "not a directory:") ||
		strings.Contains(msg, "the system cannot find the file specified") ||
		strings.Contains(msg, "the system cannot find the path specified")
}

func isRemoteSkippableEntryErr(err error, isLink bool) bool {
	if err == nil {
		return false
	}
	if isLink && isRemoteNotExistErr(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "file not found:") ||
		strings.Contains(msg, "no such device or address") ||
		strings.Contains(msg, "is a socket") ||
		strings.Contains(msg, "operation not supported") ||
		strings.Contains(msg, "invalid argument")
}

func (e *cpEngine) statEndpoint(ctx context.Context, ep cpEndpoint) (endpointStat, error) {
	if !ep.Remote {
		info, err := os.Stat(ep.ResolvedPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return endpointStat{exists: false}, nil
			}
			return endpointStat{}, err
		}
		return endpointStat{
			exists:  true,
			isDir:   info.IsDir(),
			size:    info.Size(),
			perm:    info.Mode().Perm(),
			modTime: info.ModTime(),
		}, nil
	}
	return e.statRemote(ctx, ep.NodeID, ep.ResolvedPath)
}

// heldBy looks up what dir, a listing of a folder on a node, holds by a name;
// a nil dir holds nothing.
func (e *cpEngine) heldBy(nodeID string, dir *protocol.Dir) func(name string) endpointStat {
	fold := func(name string) string { return name }
	if e.isWindowsRemote(nodeID, dir.GetPath()) {
		fold = strings.ToLower
	}
	held := make(map[string]*protocol.DirEntry, len(dir.GetEntries()))
	for _, entry := range dir.GetEntries() {
		held[fold(entry.GetName())] = entry
	}
	return func(name string) endpointStat {
		entry := held[fold(name)]
		if entry == nil {
			return endpointStat{}
		}
		return endpointStat{
			exists:  true,
			isDir:   entry.GetDir(),
			size:    entry.GetSize(),
			perm:    fs.FileMode(entry.GetMode() & 0o777),
			modTime: protocol.TimeOf(entry.GetModTime()),
		}
	}
}

// statRemote asks a node about one path. It may list the whole folder the path
// is in, so it is for the paths the user gives: what a copy finds below them
// is known from the listing of the folder, with heldBy.
func (e *cpEngine) statRemote(ctx context.Context, nodeID, remotePath string) (endpointStat, error) {
	// 1. Probe as directory via ListDir (also caches children when it is a directory).
	dir, err := e.c.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: remotePath})
	if err == nil {
		return endpointStat{exists: true, isDir: true, dir: dir}, nil
	}

	// 2. Check parent directory listing when readable.
	parent, base := splitRemoteParentBase(remotePath)
	if base != "" && parent != "" && parent != remotePath {
		if pdir, perr := e.c.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: parent}); perr == nil {
			st := e.heldBy(nodeID, pdir)(base)
			if st.isDir {
				return endpointStat{}, err
			}
			return st, nil
		}
	}

	// 3. Fallback when parent directory is not listable (e.g. 0711 /home): probe ReadFile.
	piece, rerr := e.c.ReadFile(ctx, &protocol.ReadFile{
		NodeId: nodeID,
		Path:   remotePath,
		Offset: 0,
		Raw:    true,
		Max:    1,
	})
	if rerr == nil {
		return endpointStat{
			exists:  true,
			isDir:   false,
			size:    piece.GetSize(),
			perm:    fs.FileMode(piece.GetMode() & 0o777),
			modTime: protocol.TimeOf(piece.GetModTime()),
		}, nil
	}
	if isRemoteNotExistErr(rerr) && isRemoteNotExistErr(err) {
		return endpointStat{exists: false}, nil
	}
	return endpointStat{}, rerr
}

func (e *cpEngine) effectiveNodeID(ep cpEndpoint) string {
	if ep.Remote {
		return ep.NodeID
	}
	return e.localNodeID
}

func evalLocalPathExistingPrefix(p string) string {
	clean := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(real)
	}
	var suffix []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			out := filepath.Clean(real)
			for i := len(suffix) - 1; i >= 0; i-- {
				out = filepath.Join(out, suffix[i])
			}
			return out
		}
	}
}

func (e *cpEngine) sameEndpointFile(src, dst cpEndpoint, dstPath string) bool {
	srcNode := e.effectiveNodeID(src)
	dstNode := e.effectiveNodeID(dst)
	onSameNode := (!src.Remote && !dst.Remote) || (srcNode != "" && srcNode == dstNode)
	if !onSameNode {
		return false
	}
	onLocalMachine := (!src.Remote && !dst.Remote) || (e.localNodeID != "" && srcNode == e.localNodeID)
	if onLocalMachine {
		p1 := filepath.Clean(src.ResolvedPath)
		p2 := filepath.Clean(dstPath)
		if p1 == p2 || (runtime.GOOS == "windows" && strings.EqualFold(p1, p2)) {
			return true
		}
		r1 := evalLocalPathExistingPrefix(p1)
		r2 := evalLocalPathExistingPrefix(p2)
		if r1 == r2 || (runtime.GOOS == "windows" && strings.EqualFold(r1, r2)) {
			return true
		}
		info1, err1 := os.Stat(p1)
		info2, err2 := os.Stat(p2)
		return err1 == nil && err2 == nil && os.SameFile(info1, info2)
	}
	c1, _ := canonicalRemotePath(src.ResolvedPath)
	c2, _ := canonicalRemotePath(dstPath)
	if c1 == "" || c2 == "" {
		return false
	}
	if e.isWindowsRemote(srcNode, src.ResolvedPath, dstPath) {
		return strings.EqualFold(c1, c2)
	}
	return c1 == c2
}

func (e *cpEngine) sameOrDescendantEndpointDir(src, dst cpEndpoint, dstDir string) bool {
	srcNode := e.effectiveNodeID(src)
	dstNode := e.effectiveNodeID(dst)
	onSameNode := (!src.Remote && !dst.Remote) || (srcNode != "" && srcNode == dstNode)
	if !onSameNode {
		return false
	}
	onLocalMachine := (!src.Remote && !dst.Remote) || (e.localNodeID != "" && srcNode == e.localNodeID)
	if onLocalMachine {
		cleanSrc := filepath.Clean(src.ResolvedPath)
		cleanDst := filepath.Clean(dstDir)
		if pathscope.Within(cleanDst, cleanSrc) || localPathWithinRoot(cleanDst, cleanSrc) {
			return true
		}
		pSrc := evalLocalPathExistingPrefix(cleanSrc)
		pDst := evalLocalPathExistingPrefix(cleanDst)
		return pathscope.Within(pDst, pSrc) || localPathWithinRoot(pDst, pSrc)
	}
	if e.isWindowsRemote(srcNode, src.ResolvedPath, dstDir) {
		return remotePathWithinRoot(strings.ToLower(dstDir), strings.ToLower(src.ResolvedPath))
	}
	return remotePathWithinRoot(dstDir, src.ResolvedPath)
}

func (e *cpEngine) copySource(ctx context.Context, src, dst cpEndpoint, dstStat endpointStat, multiSrc, recursive bool) (cpItemResult, error) {
	srcStat, err := e.statEndpoint(ctx, src)
	if err != nil {
		return cpItemResult{}, fmt.Errorf("%s: %w", src.Raw, err)
	}
	if !srcStat.exists {
		return cpItemResult{}, fmt.Errorf("%s: no such file or directory", src.Raw)
	}

	res := cpItemResult{
		Source:          src.ResolvedPath,
		SourceNode:      src.NodeID,
		DestinationNode: dst.NodeID,
	}

	if !srcStat.isDir {
		targetPath, target := dst.ResolvedPath, dstStat
		if dstStat.exists && dstStat.isDir {
			base := endpointBaseName(src)
			if base == "" {
				return cpItemResult{}, fmt.Errorf("cannot determine filename from source %q", src.Raw)
			}
			if !e.canHold(dst, dst.ResolvedPath, base) {
				return cpItemResult{}, fmt.Errorf("%s has a name %s cannot hold", src.Raw, dst.Raw)
			}
			targetPath = joinTargetPath(dst.Remote, dst.ResolvedPath, base)
			target = e.heldBy(dst.NodeID, dstStat.dir)(base)
		} else if dst.TrailingSlash || multiSrc {
			return cpItemResult{}, fmt.Errorf("destination directory %q does not exist", dst.Raw)
		}
		if e.sameEndpointFile(src, dst, targetPath) {
			return cpItemResult{}, fmt.Errorf("%q and %q refer to the same file", src.Raw, dst.Raw)
		}
		n, err := e.copySingleFile(ctx, src, src.ResolvedPath, srcStat.perm, srcStat.modTime, dst, targetPath, target)
		if err != nil {
			return cpItemResult{}, err
		}
		res.Destination = targetPath
		res.Bytes = n
		res.Files = 1
		return res, nil
	}

	if !recursive {
		return cpItemResult{}, fmt.Errorf("%s is a directory (use -r to copy directories)", src.Raw)
	}
	if dstStat.exists && !dstStat.isDir {
		return cpItemResult{}, fmt.Errorf("cannot overwrite non-directory %q with directory %q", dst.Raw, src.Raw)
	}

	targetDir := dst.ResolvedPath
	if dstStat.exists && dstStat.isDir {
		if base := endpointBaseName(src); base != "" {
			if !e.canHold(dst, dst.ResolvedPath, base) {
				return cpItemResult{}, fmt.Errorf("%s has a name %s cannot hold", src.Raw, dst.Raw)
			}
			targetDir = joinTargetPath(dst.Remote, dst.ResolvedPath, base)
		}
	}
	if e.sameOrDescendantEndpointDir(src, dst, targetDir) {
		return cpItemResult{}, fmt.Errorf("cannot copy directory %q into itself (%q)", src.Raw, targetDir)
	}

	res.Destination = targetDir
	if err := e.copyDirTree(ctx, src, src.ResolvedPath, srcStat.dir, srcStat.perm, dst, targetDir, &res); err != nil {
		return cpItemResult{}, err
	}
	return res, nil
}

// plainEntryName reports whether name is one path element on every system: a
// listing with one that is not would have a copy leave its folder.
func plainEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// windowsDevice matches the names Windows keeps for devices, in any folder and
// with any extension.
var windowsDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])\s*(\.|$)`)

// canHold reports whether dstDir can have an entry of this name, one path
// element. Windows takes some for a path, a stream of another file or a device,
// and drops a dot or space at the end; the protocol's strings are UTF-8.
func (e *cpEngine) canHold(dst cpEndpoint, dstDir, name string) bool {
	if dst.Remote && !utf8.ValidString(name) {
		return false
	}
	if !e.isWindowsSide(dst, dstDir) {
		return true
	}
	return !strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || strings.ContainsRune(`<>:"/\|?*`, r) }) &&
		!strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ") && !windowsDevice.MatchString(name)
}

// verifyChildWithinTarget ensures childDst is a strict descendant of dstDir
// (never equal to dstDir and never escaping outside dstDir).
func verifyChildWithinTarget(remote bool, dstDir, childDst string) error {
	if remote {
		cDir, _ := canonicalRemotePath(dstDir)
		cChild, _ := canonicalRemotePath(childDst)
		if cDir == "" || cChild == "" || cChild == cDir || !remotePathWithinRoot(childDst, dstDir) {
			return fmt.Errorf("refusing destination path %q escaping target directory %q", childDst, dstDir)
		}
		return nil
	}
	cleanDir := filepath.Clean(dstDir)
	cleanChild := filepath.Clean(childDst)
	if cleanChild == cleanDir || !pathscope.Within(cleanChild, cleanDir) || !localPathWithinRoot(cleanChild, cleanDir) {
		return fmt.Errorf("refusing destination path %q escaping target directory %q", childDst, dstDir)
	}
	return nil
}

func joinTargetPath(remote bool, dir, name string) string {
	if remote {
		return joinRemotePath(dir, name)
	}
	return filepath.Join(dir, name)
}

// ensureTargetDir makes the folder dirPath unless it is there. held is what one
// there on a node has in it, nil for one just made and for a local one.
func (e *cpEngine) ensureTargetDir(ctx context.Context, dst cpEndpoint, dirPath string, perm fs.FileMode) (created bool, held *protocol.Dir, err error) {
	if perm == 0 {
		perm = 0o755
	}
	if !dst.Remote {
		info, err := os.Stat(dirPath)
		if err == nil {
			if !info.IsDir() {
				return false, nil, fmt.Errorf("%s already exists and is not a directory", dirPath)
			}
			return false, nil, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, nil, err
		}
		if err := os.Mkdir(dirPath, perm|0o700); err != nil {
			return false, nil, err
		}
		return true, nil, nil
	}

	held, err = e.c.ListDir(ctx, &protocol.ListDir{NodeId: dst.NodeID, Path: dirPath})
	if err == nil {
		return false, held, nil
	}
	if !isRemoteNotExistErr(err) {
		return false, nil, fmt.Errorf("cannot copy into %s on %s: %w", dirPath, short(dst.NodeID), err)
	}
	if _, err := e.c.FileOp(ctx, &protocol.FileOp{
		NodeId: dst.NodeID,
		Op:     protocol.FileMkdir,
		Path:   dirPath,
	}); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

func (e *cpEngine) copyDirTree(ctx context.Context, src cpEndpoint, srcDir string, cachedDir *protocol.Dir, perm fs.FileMode, dst cpEndpoint, dstDir string, stats *cpItemResult) error {
	dirPerm := sanitizePermForSource(e.isWindowsSide(src, srcDir), perm)
	created, listing, err := e.ensureTargetDir(ctx, dst, dstDir, dirPerm)
	if err != nil {
		return err
	}
	held := e.heldBy(dst.NodeID, listing)
	if created {
		stats.Directories++
	}

	if !src.Remote {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if !plainEntryName(name) {
				return fmt.Errorf("%s lists an entry named %q, which is not a plain file name", srcDir, name)
			}
			childSrc := filepath.Join(srcDir, name)
			if !e.canHold(dst, dstDir, name) {
				e.leaveOut(childSrc, dstDir)
				continue
			}
			childDst := joinTargetPath(dst.Remote, dstDir, name)
			if err := verifyChildWithinTarget(dst.Remote, dstDir, childDst); err != nil {
				return err
			}
			isLink := entry.Type()&os.ModeSymlink != 0
			info, err := os.Stat(childSrc)
			if err != nil {
				if isLink && errors.Is(err, fs.ErrNotExist) {
					e.warnSkip("skipping dangling symlink %s", childSrc)
					continue
				}
				return err
			}
			if info.IsDir() {
				if isLink {
					e.warnSkip("skipping directory symlink %s", childSrc)
					continue
				}
				if err := e.copyDirTree(ctx, src, childSrc, nil, info.Mode().Perm(), dst, childDst, stats); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				e.warnSkip("skipping non-regular file %s", childSrc)
				continue
			}
			n, err := e.copySingleFile(ctx, src, childSrc, info.Mode().Perm(), info.ModTime(), dst, childDst, held(name))
			if err != nil {
				return err
			}
			stats.Bytes += n
			stats.Files++
		}
		return nil
	}

	dirListing := cachedDir
	if dirListing == nil {
		dirListing, err = e.c.ListDir(ctx, &protocol.ListDir{NodeId: src.NodeID, Path: srcDir})
		if err != nil {
			return err
		}
	}
	for _, entry := range dirListing.GetEntries() {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The listing is the other node's word: a name that is not strictly one
		// path element (or escapes dstDir) must be refused before recursing or writing.
		name := entry.GetName()
		if !plainEntryName(name) {
			return fmt.Errorf("%s lists an entry named %q, which is not a file name", srcDir, name)
		}
		childSrc := joinRemotePath(srcDir, name)
		if !e.canHold(dst, dstDir, name) {
			e.leaveOut(childSrc, dstDir)
			continue
		}
		childDst := joinTargetPath(dst.Remote, dstDir, name)
		if err := verifyChildWithinTarget(dst.Remote, dstDir, childDst); err != nil {
			return err
		}
		entryPerm := fs.FileMode(entry.GetMode() & 0o777)
		if entry.GetDir() {
			if entry.GetLink() {
				e.warnSkip("skipping remote directory symlink %s", childSrc)
				continue
			}
			if err := e.copyDirTree(ctx, src, childSrc, nil, cmp.Or(entryPerm, fs.FileMode(0o755)), dst, childDst, stats); err != nil {
				return err
			}
			continue
		}
		n, err := e.copySingleFile(ctx, src, childSrc, entryPerm, protocol.TimeOf(entry.GetModTime()), dst, childDst, held(name))
		if err != nil {
			if ctx.Err() == nil && isRemoteSkippableEntryErr(err, entry.GetLink()) {
				e.warnSkip("skipping remote non-regular or dangling entry %s: %v", childSrc, err)
				continue
			}
			return err
		}
		stats.Bytes += n
		stats.Files++
	}
	return nil
}

func newCpTempFileName() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return ".mako-cp-" + hex.EncodeToString(b[:]) + ".tmp"
}

// copySingleFile copies a file to dstPath. target is what the node of a remote
// dst has there; a local one is looked at as it is written.
func (e *cpEngine) copySingleFile(ctx context.Context, src cpEndpoint, srcPath string, srcPerm fs.FileMode, srcMod time.Time, dst cpEndpoint, dstPath string, target endpointStat) (int64, error) {
	if !dst.Remote {
		return e.copyToLocalAtomic(ctx, src, srcPath, srcPerm, srcMod, dstPath)
	}
	return e.copyToRemoteAtomic(ctx, src, srcPath, srcPerm, srcMod, dst.NodeID, dstPath, target)
}

// streamSourceFile streams chunks of srcPath (either local or remote) to
// onChunk(offset, chunk, totalSize, perm, modTime). For an empty 0-byte file,
// onChunk is invoked once with (0, nil, 0, ...) so destinations create the
// empty temp file.
func (e *cpEngine) streamSourceFile(
	ctx context.Context,
	src cpEndpoint,
	srcPath string,
	onChunk func(offset int64, data []byte, expectedSize int64, perm fs.FileMode, modTime time.Time) error,
) (int64, fs.FileMode, time.Time, error) {
	if !src.Remote {
		f, err := os.Open(srcPath)
		if err != nil {
			return 0, 0, time.Time{}, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return 0, 0, time.Time{}, err
		}
		if info.IsDir() {
			return 0, 0, time.Time{}, fmt.Errorf("%s is a directory", srcPath)
		}
		perm := info.Mode().Perm()
		modTime := info.ModTime()
		expected := info.Size()
		if expected == 0 {
			if err := onChunk(0, nil, 0, perm, modTime); err != nil {
				return 0, perm, modTime, err
			}
			return 0, perm, modTime, nil
		}
		buf := make([]byte, e.chunkSize)
		var off int64
		for {
			if err := ctx.Err(); err != nil {
				return off, perm, modTime, err
			}
			n, rerr := f.Read(buf)
			if n > 0 {
				if werr := onChunk(off, buf[:n], expected, perm, modTime); werr != nil {
					return off, perm, modTime, werr
				}
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				return off, perm, modTime, rerr
			}
		}
		if off != expected {
			return off, perm, modTime, fmt.Errorf("source file %s changed size during copy (%d -> %d)", srcPath, expected, off)
		}
		return off, perm, modTime, nil
	}

	var (
		off      int64
		expected int64 = -1
		perm     fs.FileMode
		modTime  time.Time
	)
	for {
		if err := ctx.Err(); err != nil {
			return off, perm, modTime, err
		}
		piece, err := e.c.ReadFile(ctx, &protocol.ReadFile{
			NodeId: src.NodeID,
			Path:   srcPath,
			Offset: off,
			Raw:    true,
			Max:    e.chunkSize,
		})
		if err != nil {
			return off, perm, modTime, err
		}
		if expected < 0 {
			expected = piece.GetSize()
			perm = fs.FileMode(piece.GetMode() & 0o777)
			modTime = protocol.TimeOf(piece.GetModTime())
			if expected == 0 && len(piece.GetData()) == 0 {
				if err := onChunk(0, nil, 0, perm, modTime); err != nil {
					return 0, perm, modTime, err
				}
				return 0, perm, modTime, nil
			}
		} else if piece.GetSize() != expected {
			return off, perm, modTime, fmt.Errorf("remote file %s changed size during copy (%d -> %d)", srcPath, expected, piece.GetSize())
		}
		data := piece.GetData()
		if len(data) > 0 {
			if err := onChunk(off, data, expected, perm, modTime); err != nil {
				return off, perm, modTime, err
			}
			off += int64(len(data))
		}
		if !piece.GetTruncated() {
			break
		}
		if len(data) == 0 {
			return off, perm, modTime, fmt.Errorf("unexpected empty chunk reading %s at offset %d", srcPath, off)
		}
	}
	if expected >= 0 && off != expected {
		return off, perm, modTime, fmt.Errorf("incomplete read of %s: got %d bytes, expected %d", srcPath, off, expected)
	}
	return off, perm, modTime, nil
}

func (e *cpEngine) copyToLocalAtomic(ctx context.Context, src cpEndpoint, srcPath string, srcPerm fs.FileMode, srcMod time.Time, dstPath string) (written int64, err error) {
	if dstInfo, statErr := os.Lstat(dstPath); statErr == nil && dstInfo.IsDir() {
		return 0, fmt.Errorf("%s is a directory", dstPath)
	}
	var existingDstPerm fs.FileMode
	if existing, statErr := os.Stat(dstPath); statErr == nil && !existing.IsDir() {
		existingDstPerm = existing.Mode().Perm()
	}

	parentDir := filepath.Dir(dstPath)
	var (
		tmpPath   string
		f         *os.File
		committed bool
	)
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if tmpPath != "" && !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	var expectedSize int64 = -1
	total, discoveredPerm, discoveredMod, err := e.streamSourceFile(ctx, src, srcPath, func(off int64, data []byte, expected int64, _ fs.FileMode, _ time.Time) error {
		expectedSize = expected
		if f == nil {
			// Delay creating the local temp file until the first source chunk
			// succeeds so skipped dangling/non-regular entries never touch disk.
			tmpPath = filepath.Join(parentDir, newCpTempFileName())
			var oerr error
			f, oerr = os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if oerr != nil {
				tmpPath = ""
				return oerr
			}
		}
		if len(data) > 0 {
			if _, werr := f.Write(data); werr != nil {
				return werr
			}
		}
		if e.afterChunk != nil {
			if herr := e.afterChunk(dstPath, off+int64(len(data))); herr != nil {
				return herr
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if f == nil {
		return 0, fmt.Errorf("failed to stage %s", dstPath)
	}
	if expectedSize >= 0 && total != expectedSize {
		return 0, fmt.Errorf("size mismatch writing %s: wrote %d bytes, expected %d", dstPath, total, expectedSize)
	}
	winSrc := e.isWindowsSide(src, srcPath)
	cleanSrcPerm := sanitizePermForSource(winSrc, cmp.Or(srcPerm, discoveredPerm))
	finalPerm := cmp.Or(cleanSrcPerm, existingDstPerm, fs.FileMode(0o644))
	if err := f.Sync(); err != nil {
		return 0, err
	}
	closeFile := f
	f = nil
	if err := closeFile.Close(); err != nil {
		return 0, err
	}
	if e.preserve {
		mod := srcMod
		if mod.IsZero() {
			mod = discoveredMod
		}
		if !mod.IsZero() {
			if err := os.Chtimes(tmpPath, mod, mod); err != nil {
				return 0, err
			}
		}
	}
	if err := os.Chmod(tmpPath, finalPerm); err != nil {
		return 0, err
	}
	if err := fsutil.ReplaceFile(tmpPath, dstPath); err != nil {
		return 0, err
	}
	committed = true
	fsutil.SyncDir(parentDir)
	return total, nil
}

func (e *cpEngine) copyToRemoteAtomic(ctx context.Context, src cpEndpoint, srcPath string, srcPerm fs.FileMode, srcMod time.Time, dstNodeID, dstPath string, target endpointStat) (written int64, err error) {
	parentDir, base := splitRemoteParentBase(dstPath)
	if base == "" {
		return 0, fmt.Errorf("invalid remote file destination %q", dstPath)
	}
	if target.isDir {
		return 0, fmt.Errorf("%s is a directory on %s", dstPath, short(dstNodeID))
	}

	tmpPath := joinRemotePath(cmp.Or(parentDir, "/"), newCpTempFileName())
	tempCreated := false
	committed := false
	defer func() {
		if tempCreated && !committed {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = e.c.FileOp(cleanupCtx, &protocol.FileOp{
				NodeId: dstNodeID,
				Op:     protocol.FileDelete,
				Path:   tmpPath,
			})
		}
	}()

	var (
		expectedSize int64 = -1
		lastRemoteSz int64 = -1
	)
	total, discoveredPerm, discoveredMod, err := e.streamSourceFile(ctx, src, srcPath, func(off int64, data []byte, expected int64, _ fs.FileMode, _ time.Time) error {
		expectedSize = expected
		var stageMode uint32
		if off == 0 {
			// Always stage the temporary file as 0600 across all chunks so
			// secret contents remain private and read-only sources (0444 / 0555)
			// remain writable for subsequent chunks.
			stageMode = 0o600
		}
		tempCreated = true
		reply, werr := e.c.WriteFile(ctx, &protocol.WriteFile{
			NodeId: dstNodeID,
			Path:   tmpPath,
			Data:   data,
			Offset: off,
			Mode:   stageMode,
		})
		if werr != nil {
			return werr
		}
		if reply != nil {
			lastRemoteSz = reply.GetSize()
		}
		if e.afterChunk != nil {
			if herr := e.afterChunk(dstPath, off+int64(len(data))); herr != nil {
				return herr
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if expectedSize >= 0 && total != expectedSize {
		return 0, fmt.Errorf("size mismatch staging %s on %s: sent %d bytes, expected %d", dstPath, short(dstNodeID), total, expectedSize)
	}
	if lastRemoteSz >= 0 && lastRemoteSz != total {
		return 0, fmt.Errorf("remote staged size mismatch for %s on %s: remote has %d bytes, expected %d", dstPath, short(dstNodeID), lastRemoteSz, total)
	}
	winSrc := e.isWindowsSide(src, srcPath)
	cleanSrcPerm := sanitizePermForSource(winSrc, cmp.Or(srcPerm, discoveredPerm))
	finalPerm := cmp.Or(cleanSrcPerm, target.perm, fs.FileMode(0o644))
	var mtimeNano int64
	if e.preserve {
		mod := srcMod
		if mod.IsZero() {
			mod = discoveredMod
		}
		if !mod.IsZero() {
			mtimeNano = mod.UnixNano()
			if mtimeNano == 0 {
				mtimeNano = 1
			}
		}
	}
	if _, err := e.c.FileOp(ctx, &protocol.FileOp{
		NodeId:        dstNodeID,
		Op:            protocol.FileRename,
		Path:          tmpPath,
		To:            dstPath,
		Replace:       true,
		MtimeUnixNano: mtimeNano,
		Mode:          uint32(finalPerm & 0o777),
	}); err != nil {
		return 0, err
	}
	committed = true
	return total, nil
}
