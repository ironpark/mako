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
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const cpCmdUsage = `Usage:
  mako cp [-r|-R] [--json] <src>... <dst>

Copy files and directories atomically between local paths and remote Mako nodes
using scp-style <node>:<path> endpoints.

Examples:
  mako cp ./artifact.tar.gz build-box:~/releases/
  mako cp build-box:/var/log/app.log ./app.log
  mako cp -r laptop:~/project/dist prod:/srv/www/dist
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
	afterChunk func(dst string, offset int64) error // test hook for mid-transfer failure injection
}

func cpCmd(ctx context.Context, c *client.Client, args []string, stdout, stderr io.Writer) error {
	return runCp(ctx, c, cpOptions{}, args, stdout, stderr)
}

func runCp(ctx context.Context, c *client.Client, opts cpOptions, args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "--help" || a == "help" {
			_, err := io.WriteString(stdout, cpCmdUsage)
			return err
		}
	}

	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	recLower := fs.Bool("r", false, "copy directories recursively")
	recUpper := fs.Bool("R", false, "copy directories recursively")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return errors.New("cp requires at least one source and a destination (usage: mako cp [-r] <src>... <dst>)")
	}

	recursive := *recLower || *recUpper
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

	eng := &cpEngine{
		c:          c,
		chunkSize:  chunkSize,
		cwd:        cwd,
		afterChunk: opts.afterChunk,
		remoteHome: map[string]string{},
	}

	if hasRemote {
		if c == nil {
			return errors.New("cp: remote endpoint requires a daemon connection")
		}
		localID := ""
		if c.Node() != nil {
			localID = c.Node().GetId()
		}
		nodes, err := c.Nodes(ctx)
		if err != nil {
			return err
		}
		checkedRev := map[string]bool{}
		resolveRemote := func(ep *cpEndpoint) error {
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
			if id != localID && !checkedRev[id] {
				if err := ensureRevisionSupport(ctx, c, id, protocol.RevisionTransfers, "cp"); err != nil {
					return err
				}
				checkedRev[id] = true
			}
			resolved, err := eng.resolveRemotePath(ctx, id, ep.Path)
			if err != nil {
				return fmt.Errorf("resolve %s: %w", ep.Raw, err)
			}
			ep.ResolvedPath = resolved
			return nil
		}
		for i := range srcs {
			if err := resolveRemote(&srcs[i]); err != nil {
				return err
			}
		}
		if err := resolveRemote(&dst); err != nil {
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
		return enc.Encode(report)
	}
	return nil
}

// parseCpEndpoint splits raw into either a local path endpoint or a remote
// <node>:<path> endpoint. Windows drive paths (C:\..., C:/..., D:rel), UNC
// paths (\\server\share), and paths containing '/' or '\' before the first ':'
// (such as ./foo:bar or /tmp/a:b) are always parsed as local paths.
func parseCpEndpoint(raw string) (cpEndpoint, error) {
	if strings.TrimSpace(raw) == "" {
		return cpEndpoint{}, errors.New("empty path argument")
	}
	if isWindowsDrivePath(raw) || isWindowsUNCPath(raw) {
		return cpEndpoint{
			Raw:           raw,
			Path:          raw,
			TrailingSlash: hasTrailingPathSep(raw),
		}, nil
	}
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 || strings.ContainsAny(raw[:colon], `/\`) || raw[0] == '~' {
		if colon == 0 {
			return cpEndpoint{}, fmt.Errorf("missing node name before ':' in %q (use ./%s for a local file)", raw, raw)
		}
		return cpEndpoint{
			Raw:           raw,
			Path:          raw,
			TrailingSlash: hasTrailingPathSep(raw),
		}, nil
	}
	nodeRef := raw[:colon]
	remotePath := raw[colon+1:]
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
	expanded := expandHome(raw)
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(cwd, expanded)
	}
	return filepath.Clean(expanded), nil
}

type endpointStat struct {
	exists bool
	isDir  bool
	size   int64
	perm   fs.FileMode
	dir    *protocol.Dir // cached listing when stat came from ListDir on a remote directory
}

type cpEngine struct {
	c          *client.Client
	chunkSize  int64
	cwd        string
	afterChunk func(dst string, offset int64) error
	remoteHome map[string]string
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

func joinRemotePath(base, rel string) string {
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
	norm := strings.ReplaceAll(p, `\`, `/`)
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
		strings.Contains(msg, "the system cannot find the file specified") ||
		strings.Contains(msg, "the system cannot find the path specified")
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
			exists: true,
			isDir:  info.IsDir(),
			size:   info.Size(),
			perm:   info.Mode().Perm(),
		}, nil
	}
	return e.statRemote(ctx, ep.NodeID, ep.ResolvedPath)
}

func (e *cpEngine) statRemote(ctx context.Context, nodeID, remotePath string) (endpointStat, error) {
	// 1. Probe as directory via ListDir (also caches children when it is a directory).
	if dir, err := e.c.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: remotePath}); err == nil {
		return endpointStat{exists: true, isDir: true, dir: dir}, nil
	} else {
		// 2. Check parent directory listing when readable.
		parent, base := splitRemoteParentBase(remotePath)
		if base != "" && parent != "" && parent != remotePath {
			if pdir, perr := e.c.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: parent}); perr == nil {
				for _, entry := range pdir.GetEntries() {
					if entry.GetName() == base {
						if entry.GetDir() {
							return endpointStat{}, err
						}
						return endpointStat{
							exists: true,
							isDir:  false,
							size:   entry.GetSize(),
						}, nil
					}
				}
				return endpointStat{exists: false}, nil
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
				exists: true,
				isDir:  false,
				size:   piece.GetSize(),
			}, nil
		}
		if isRemoteNotExistErr(rerr) && isRemoteNotExistErr(err) {
			return endpointStat{exists: false}, nil
		}
		return endpointStat{}, rerr
	}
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
		targetPath := dst.ResolvedPath
		if dstStat.exists && dstStat.isDir {
			base := endpointBaseName(src)
			if base == "" {
				return cpItemResult{}, fmt.Errorf("cannot determine filename from source %q", src.Raw)
			}
			targetPath = joinTargetPath(dst.Remote, dst.ResolvedPath, base)
		} else if dst.TrailingSlash || multiSrc {
			return cpItemResult{}, fmt.Errorf("destination directory %q does not exist", dst.Raw)
		}
		if sameEndpointFile(src, dst, targetPath) {
			return cpItemResult{}, fmt.Errorf("%q and %q refer to the same file", src.Raw, dst.Raw)
		}
		n, err := e.copySingleFile(ctx, src, src.ResolvedPath, srcStat.perm, dst, targetPath)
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
			targetDir = joinTargetPath(dst.Remote, dst.ResolvedPath, base)
		}
	}
	if sameOrDescendantEndpointDir(src, dst, targetDir) {
		return cpItemResult{}, fmt.Errorf("cannot copy directory %q into itself (%q)", src.Raw, targetDir)
	}

	res.Destination = targetDir
	if err := e.copyDirTree(ctx, src, src.ResolvedPath, srcStat.dir, srcStat.perm, dst, targetDir, &res); err != nil {
		return cpItemResult{}, err
	}
	return res, nil
}

// plainEntryName reports whether name is one path element on every platform a
// copy may write to.
func plainEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func joinTargetPath(remote bool, dir, name string) string {
	if remote {
		return joinRemotePath(dir, name)
	}
	return filepath.Join(dir, name)
}

func sameEndpointFile(src, dst cpEndpoint, dstPath string) bool {
	if src.Remote != dst.Remote {
		return false
	}
	if src.Remote {
		if src.NodeID != dst.NodeID {
			return false
		}
		c1, _ := canonicalRemotePath(src.ResolvedPath)
		c2, _ := canonicalRemotePath(dstPath)
		return c1 != "" && c1 == c2
	}
	return filepath.Clean(src.ResolvedPath) == filepath.Clean(dstPath)
}

func sameOrDescendantEndpointDir(src, dst cpEndpoint, dstDir string) bool {
	if src.Remote != dst.Remote {
		return false
	}
	if src.Remote {
		if src.NodeID != dst.NodeID {
			return false
		}
		return remotePathWithinRoot(dstDir, src.ResolvedPath)
	}
	return localPathWithinRoot(filepath.Clean(dstDir), filepath.Clean(src.ResolvedPath))
}

func (e *cpEngine) ensureTargetDir(ctx context.Context, dst cpEndpoint, dirPath string, perm fs.FileMode) (created bool, err error) {
	if perm == 0 {
		perm = 0o755
	}
	if !dst.Remote {
		info, err := os.Stat(dirPath)
		if err == nil {
			if !info.IsDir() {
				return false, fmt.Errorf("%s already exists and is not a directory", dirPath)
			}
			return false, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if err := os.Mkdir(dirPath, perm|0o700); err != nil {
			return false, err
		}
		return true, nil
	}

	st, err := e.statRemote(ctx, dst.NodeID, dirPath)
	if err != nil {
		return false, err
	}
	if st.exists {
		if !st.isDir {
			return false, fmt.Errorf("%s already exists on %s and is not a directory", dirPath, short(dst.NodeID))
		}
		return false, nil
	}
	if _, err := e.c.FileOp(ctx, &protocol.FileOp{
		NodeId: dst.NodeID,
		Op:     protocol.FileMkdir,
		Path:   dirPath,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (e *cpEngine) copyDirTree(ctx context.Context, src cpEndpoint, srcDir string, cachedDir *protocol.Dir, perm fs.FileMode, dst cpEndpoint, dstDir string, stats *cpItemResult) error {
	created, err := e.ensureTargetDir(ctx, dst, dstDir, perm)
	if err != nil {
		return err
	}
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
			childSrc := filepath.Join(srcDir, entry.Name())
			childDst := joinTargetPath(dst.Remote, dstDir, entry.Name())
			isLink := entry.Type()&os.ModeSymlink != 0
			info, err := os.Stat(childSrc)
			if err != nil {
				if isLink && errors.Is(err, fs.ErrNotExist) {
					continue // skip dangling symlink inside tree
				}
				return err
			}
			if info.IsDir() {
				if isLink {
					// Do not recurse into symlinked directories inside a tree to prevent cycles.
					continue
				}
				if err := e.copyDirTree(ctx, src, childSrc, nil, info.Mode().Perm(), dst, childDst, stats); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			n, err := e.copySingleFile(ctx, src, childSrc, info.Mode().Perm(), dst, childDst)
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
		// The listing is the other node's word: a name that is more than one
		// path element would be written outside the destination.
		if !plainEntryName(entry.GetName()) {
			return fmt.Errorf("%s lists an entry named %q, which is not a file name", srcDir, entry.GetName())
		}
		childSrc := joinRemotePath(srcDir, entry.GetName())
		childDst := joinTargetPath(dst.Remote, dstDir, entry.GetName())
		if entry.GetDir() {
			if entry.GetLink() {
				// Avoid cyclic traversal through symlinked directories.
				continue
			}
			if err := e.copyDirTree(ctx, src, childSrc, nil, 0o755, dst, childDst, stats); err != nil {
				return err
			}
			continue
		}
		n, err := e.copySingleFile(ctx, src, childSrc, 0, dst, childDst)
		if err != nil {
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

func (e *cpEngine) copySingleFile(ctx context.Context, src cpEndpoint, srcPath string, srcPerm fs.FileMode, dst cpEndpoint, dstPath string) (int64, error) {
	if !dst.Remote {
		return e.copyToLocalAtomic(ctx, src, srcPath, srcPerm, dstPath)
	}
	return e.copyToRemoteAtomic(ctx, src, srcPath, dst.NodeID, dstPath)
}

// streamSourceFile streams chunks of srcPath (either local or remote) to
// onChunk(offset, chunk, totalSize). For an empty 0-byte file, onChunk is
// invoked once with (0, nil, 0) so destinations create the empty temp file.
func (e *cpEngine) streamSourceFile(ctx context.Context, src cpEndpoint, srcPath string, onChunk func(offset int64, data []byte, expectedSize int64) error) (int64, error) {
	if !src.Remote {
		f, err := os.Open(srcPath)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return 0, err
		}
		if info.IsDir() {
			return 0, fmt.Errorf("%s is a directory", srcPath)
		}
		expected := info.Size()
		if expected == 0 {
			if err := onChunk(0, nil, 0); err != nil {
				return 0, err
			}
			return 0, nil
		}
		buf := make([]byte, e.chunkSize)
		var off int64
		for {
			if err := ctx.Err(); err != nil {
				return off, err
			}
			n, rerr := f.Read(buf)
			if n > 0 {
				if werr := onChunk(off, buf[:n], expected); werr != nil {
					return off, werr
				}
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				return off, rerr
			}
		}
		if off != expected {
			return off, fmt.Errorf("source file %s changed size during copy (%d -> %d)", srcPath, expected, off)
		}
		return off, nil
	}

	var (
		off      int64
		expected int64 = -1
	)
	for {
		if err := ctx.Err(); err != nil {
			return off, err
		}
		piece, err := e.c.ReadFile(ctx, &protocol.ReadFile{
			NodeId: src.NodeID,
			Path:   srcPath,
			Offset: off,
			Raw:    true,
			Max:    e.chunkSize,
		})
		if err != nil {
			return off, err
		}
		if expected < 0 {
			expected = piece.GetSize()
			if expected == 0 && len(piece.GetData()) == 0 {
				if err := onChunk(0, nil, 0); err != nil {
					return 0, err
				}
				return 0, nil
			}
		} else if piece.GetSize() != expected {
			return off, fmt.Errorf("remote file %s changed size during copy (%d -> %d)", srcPath, expected, piece.GetSize())
		}
		data := piece.GetData()
		if len(data) > 0 {
			if err := onChunk(off, data, expected); err != nil {
				return off, err
			}
			off += int64(len(data))
		}
		if !piece.GetTruncated() {
			break
		}
		if len(data) == 0 {
			return off, fmt.Errorf("unexpected empty chunk reading %s at offset %d", srcPath, off)
		}
	}
	if expected >= 0 && off != expected {
		return off, fmt.Errorf("incomplete read of %s: got %d bytes, expected %d", srcPath, off, expected)
	}
	return off, nil
}

func (e *cpEngine) copyToLocalAtomic(ctx context.Context, src cpEndpoint, srcPath string, srcPerm fs.FileMode, dstPath string) (written int64, err error) {
	if dstInfo, statErr := os.Lstat(dstPath); statErr == nil && dstInfo.IsDir() {
		return 0, fmt.Errorf("%s is a directory", dstPath)
	}
	finalPerm := srcPerm
	if finalPerm == 0 {
		if existing, statErr := os.Stat(dstPath); statErr == nil && !existing.IsDir() {
			finalPerm = existing.Mode().Perm()
		} else {
			finalPerm = 0o644
		}
	}

	parentDir := filepath.Dir(dstPath)
	tmpPath := filepath.Join(parentDir, newCpTempFileName())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	var expectedSize int64 = -1
	total, err := e.streamSourceFile(ctx, src, srcPath, func(off int64, data []byte, expected int64) error {
		expectedSize = expected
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
	if expectedSize >= 0 && total != expectedSize {
		return 0, fmt.Errorf("size mismatch writing %s: wrote %d bytes, expected %d", dstPath, total, expectedSize)
	}
	if err := f.Chmod(finalPerm); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	closeFile := f
	f = nil
	if err := closeFile.Close(); err != nil {
		return 0, err
	}
	if err := renameLocalAtomic(tmpPath, dstPath); err != nil {
		return 0, err
	}
	committed = true
	return total, nil
}

func renameLocalAtomic(from, to string) error {
	err := os.Rename(from, to)
	if err != nil && runtime.GOOS == "windows" {
		if info, serr := os.Lstat(to); serr == nil && !info.IsDir() {
			_ = os.Chmod(to, 0o600)
			err = os.Rename(from, to)
		}
	}
	return err
}

func (e *cpEngine) copyToRemoteAtomic(ctx context.Context, src cpEndpoint, srcPath string, dstNodeID, dstPath string) (written int64, err error) {
	parentDir, base := splitRemoteParentBase(dstPath)
	if base == "" {
		return 0, fmt.Errorf("invalid remote file destination %q", dstPath)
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
	total, err := e.streamSourceFile(ctx, src, srcPath, func(off int64, data []byte, expected int64) error {
		expectedSize = expected
		tempCreated = true
		reply, werr := e.c.WriteFile(ctx, &protocol.WriteFile{
			NodeId: dstNodeID,
			Path:   tmpPath,
			Data:   data,
			Offset: off,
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
	if _, err := e.c.FileOp(ctx, &protocol.FileOp{
		NodeId:  dstNodeID,
		Op:      protocol.FileRename,
		Path:    tmpPath,
		To:      dstPath,
		Replace: true,
	}); err != nil {
		return 0, err
	}
	committed = true
	return total, nil
}
