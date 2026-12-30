package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var (
	// ErrSymlink reports that a confined walk or leaf check encountered a
	// symbolic link or a concurrent symlink swap between Lstat and OpenRoot.
	ErrSymlink = errors.New("symbolic link traversal denied")

	// ErrProtectedPath reports that a confined walk or leaf check targeted a
	// protected control directory or file, either lexically or by file identity.
	ErrProtectedPath = errors.New("protected control path")
)

// ConfinedDirOptions configures OpenConfinedDir.
type ConfinedDirOptions struct {
	// CreateDirs creates missing directory components along relDir.
	CreateDirs bool
	// DirPerm is the permission mode for newly created directories (defaults to 0o755).
	DirPerm fs.FileMode
	// DenyProtected refuses to traverse or create any directory matching
	// ProtectedDirs (at any depth) or ProtectedTopDirs (at depth 0), both
	// lexically and by file identity (os.SameFile). It also blocks non-lexical
	// aliases (e.g. Windows 8.3 short names) of parent directories of
	// slash-containing ProtectedFiles (such as ".cargo").
	DenyProtected bool
	// DenyGit refuses to traverse or create ".git" at any depth, both lexically
	// and by file identity (os.SameFile). Implied by DenyProtected.
	DenyGit bool
}

// ConfinedLeafOptions configures CheckConfinedLeafWithOptions.
type ConfinedLeafOptions struct {
	// AtRoot indicates dirRoot is the workspace/project root (depth 0),
	// activating ProtectedTopDirs and ProtectedTopFiles checks.
	AtRoot bool
	// DenyProtected enforces ProtectedDirs, ProtectedTopDirs (when AtRoot),
	// ProtectedFiles, and ProtectedTopFiles (when AtRoot), both lexically and
	// by file identity (os.SameFile).
	DenyProtected bool
	// DenyGit blocks ".git" at the leaf (e.g. a worktree .git file or 8.3 alias),
	// both lexically and by file identity. Implied by DenyProtected.
	DenyGit bool
}

// ConfinedWriteOptions configures WriteConfinedFile and WriteConfinedLeaf.
type ConfinedWriteOptions struct {
	// CreateDirs creates missing parent directory components (used by WriteConfinedFile).
	CreateDirs bool
	// DirPerm is the permission mode for newly created directories (defaults to 0o755).
	DirPerm fs.FileMode
	// FilePerm is the permission mode for newly created files (defaults to 0o644).
	FilePerm fs.FileMode
	// PreservePerm keeps an existing regular file's permission bits instead of FilePerm.
	PreservePerm bool
	// DenyProtected enforces ProtectedDirs, ProtectedTopDirs, ProtectedFiles,
	// and ProtectedTopFiles (both lexically and by file identity).
	DenyProtected bool
	// DenyGit blocks ".git" directories and files at any depth (both lexically
	// and by file identity). Implied by DenyProtected.
	DenyGit bool
	// TempPrefix overrides the temporary file name prefix (defaults to ".mako-tmp-").
	TempPrefix string
}

type namedFileInfo struct {
	name string
	info fs.FileInfo
}

// OpenConfinedDir walks each component of relDir beneath root using nested
// *os.Root handles, refusing to traverse any symbolic link (including
// intra-root symlinks) and verifying after each OpenRoot that the opened
// directory handle is the exact same non-symlink directory observed by Lstat
// (os.SameFile) and does not alias any protected directory by file identity.
func OpenConfinedDir(root *os.Root, relDir string, opts ConfinedDirOptions) (*os.Root, error) {
	return openConfinedDir(root, relDir, opts, nil)
}

func openConfinedDir(root *os.Root, relDir string, opts ConfinedDirOptions, beforeOpenRoot func(seg string)) (*os.Root, error) {
	if root == nil {
		return nil, errors.New("sandbox: nil root")
	}
	slash, err := normalizeConfinedRel(relDir, true)
	if err != nil {
		return nil, err
	}
	if slash == "." {
		r, err := root.OpenRoot(".")
		if err != nil {
			return nil, unwrapPathErr(err)
		}
		return r, nil
	}

	segs := strings.Split(slash, "/")
	denyProtected := opts.DenyProtected
	denyGit := opts.DenyGit || opts.DenyProtected

	// Validate every segment lexically before creating any directory so a
	// rejected path never leaves empty parent directories behind.
	prefix := ""
	for depth, seg := range segs {
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		if matched, ok := matchProtectedDirLexical(seg, depth == 0, denyProtected, denyGit); ok {
			return nil, fmt.Errorf("%s matches protected path %q: %w", prefix, matched, ErrProtectedPath)
		}
	}

	dirPerm := opts.DirPerm
	if dirPerm == 0 {
		dirPerm = 0o755
	}

	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, unwrapPathErr(err)
	}

	prefix = ""
	for depth, seg := range segs {
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}

		// Snapshot existing protected directories at cur before opening seg so
		// we catch Windows 8.3 short-name aliases (e.g. GIT~1 -> .git) and
		// non-lexical aliases of slash-protected parent dirs (e.g. CARGO~1 -> .cargo).
		protectedInfos := statProtectedDirs(cur, depth == 0, denyProtected, denyGit)
		var guardedParentInfos []namedFileInfo
		if denyProtected {
			guardedParentInfos = statSlashProtectedParentDirs(cur, seg)
		}

		lstatInfo, err := cur.Lstat(seg)
		switch {
		case errors.Is(err, fs.ErrNotExist) && opts.CreateDirs:
			if mkErr := cur.Mkdir(seg, dirPerm); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				_ = cur.Close()
				return nil, fmt.Errorf("%s: %w", prefix, unwrapPathErr(mkErr))
			}
			lstatInfo, err = cur.Lstat(seg)
			if err != nil {
				_ = cur.Close()
				return nil, fmt.Errorf("%s: %w", prefix, unwrapPathErr(err))
			}
		case err != nil:
			_ = cur.Close()
			return nil, fmt.Errorf("%s: %w", prefix, unwrapPathErr(err))
		}

		if lstatInfo.Mode()&fs.ModeSymlink != 0 {
			_ = cur.Close()
			return nil, fmt.Errorf("%s is a symbolic link: %w", prefix, ErrSymlink)
		}
		if !lstatInfo.IsDir() {
			_ = cur.Close()
			return nil, fmt.Errorf("%s is not a directory", prefix)
		}
		if matched, ok := matchProtectedFileInfo(lstatInfo, protectedInfos); ok {
			_ = cur.Close()
			return nil, fmt.Errorf("%s aliases protected directory %q: %w", prefix, matched, ErrProtectedPath)
		}
		if matched, ok := matchProtectedFileInfo(lstatInfo, guardedParentInfos); ok {
			_ = cur.Close()
			return nil, fmt.Errorf("%s aliases protected directory %q: %w", prefix, matched, ErrProtectedPath)
		}

		if beforeOpenRoot != nil {
			beforeOpenRoot(seg)
		}

		next, err := cur.OpenRoot(seg)
		_ = cur.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", prefix, unwrapPathErr(err))
		}

		openedInfo, err := next.Stat(".")
		if err != nil {
			_ = next.Close()
			return nil, fmt.Errorf("%s: %w", prefix, unwrapPathErr(err))
		}
		if openedInfo.Mode()&fs.ModeSymlink != 0 || !openedInfo.IsDir() || !os.SameFile(lstatInfo, openedInfo) {
			_ = next.Close()
			return nil, fmt.Errorf("%s changed during open (possible symlink swap): %w", prefix, ErrSymlink)
		}
		if matched, ok := matchProtectedFileInfo(openedInfo, protectedInfos); ok {
			_ = next.Close()
			return nil, fmt.Errorf("%s aliases protected directory %q: %w", prefix, matched, ErrProtectedPath)
		}
		if matched, ok := matchProtectedFileInfo(openedInfo, guardedParentInfos); ok {
			_ = next.Close()
			return nil, fmt.Errorf("%s aliases protected directory %q: %w", prefix, matched, ErrProtectedPath)
		}

		cur = next
	}
	return cur, nil
}

// CheckConfinedLeaf validates a leaf filename base inside dirRoot.
// When base does not exist, it returns (nil, nil) after lexical validation.
// When base exists, it rejects symlinks and non-regular files, and when
// denyProtected is true it rejects both lexical matches and os.SameFile aliases
// of ProtectedFiles (including slash-prefixed paths such as .cargo/config.toml),
// ProtectedDirs, and (when atRoot is true) ProtectedTopFiles / ProtectedTopDirs.
func CheckConfinedLeaf(dirRoot *os.Root, base string, atRoot bool, denyProtected bool) (fs.FileInfo, error) {
	return CheckConfinedLeafWithOptions(dirRoot, base, ConfinedLeafOptions{
		AtRoot:        atRoot,
		DenyProtected: denyProtected,
	})
}

// CheckConfinedLeafWithOptions validates a leaf filename base inside dirRoot
// according to opts. When base does not exist, it returns (nil, nil) after
// lexical validation.
func CheckConfinedLeafWithOptions(dirRoot *os.Root, base string, opts ConfinedLeafOptions) (fs.FileInfo, error) {
	if dirRoot == nil {
		return nil, errors.New("sandbox: nil root")
	}
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, "/\\\x00") {
		return nil, fmt.Errorf("%q is not a valid filename", base)
	}

	denyProtected := opts.DenyProtected
	denyGit := opts.DenyGit || opts.DenyProtected

	if matched, ok := matchProtectedLeafLexical(dirRoot, base, opts.AtRoot, denyProtected, denyGit); ok {
		return nil, fmt.Errorf("%s matches protected path %q: %w", base, matched, ErrProtectedPath)
	}

	info, err := dirRoot.Lstat(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", base, unwrapPathErr(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link (not a regular file): %w", base, ErrSymlink)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", base)
	}

	if denyProtected || denyGit {
		protectedInfos := statProtectedLeaves(dirRoot, opts.AtRoot, denyProtected, denyGit)
		if matched, ok := matchProtectedFileInfo(info, protectedInfos); ok {
			return nil, fmt.Errorf("%s aliases protected path %q: %w", base, matched, ErrProtectedPath)
		}
	}
	return info, nil
}

// WriteConfinedLeaf atomically writes data to base inside dirRoot using a
// random O_EXCL temporary file, Sync, Close, leaf re-verification, and Rename.
func WriteConfinedLeaf(dirRoot *os.Root, base string, data []byte, atRoot bool, opts ConfinedWriteOptions) error {
	leafOpts := ConfinedLeafOptions{
		AtRoot:        atRoot,
		DenyProtected: opts.DenyProtected,
		DenyGit:       opts.DenyGit,
	}
	info, err := CheckConfinedLeafWithOptions(dirRoot, base, leafOpts)
	if err != nil {
		return err
	}

	perm := opts.FilePerm
	if perm == 0 {
		perm = 0o644
	}
	if opts.PreservePerm && info != nil {
		perm = info.Mode().Perm()
	}

	tempPrefix := opts.TempPrefix
	if tempPrefix == "" {
		tempPrefix = ".mako-tmp-"
	}
	if strings.ContainsAny(tempPrefix, "/\\\x00") {
		return fmt.Errorf("sandbox: invalid temp prefix %q", tempPrefix)
	}

	var rnd [8]byte
	var tmp string
	var f *os.File
	for range 32 {
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return rerr
		}
		tmp = tempPrefix + hex.EncodeToString(rnd[:]) + ".tmp"
		f, err = dirRoot.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s: %w", base, unwrapPathErr(err))
		}
	}
	if f == nil {
		return errors.New("sandbox: could not create temporary file")
	}

	writeErr := func() error {
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		// Re-check leaf right before Rename so a concurrent swap of base into
		// a symlink, non-regular file, or protected alias is rejected.
		if _, err := CheckConfinedLeafWithOptions(dirRoot, base, leafOpts); err != nil {
			return err
		}
		return dirRoot.Rename(tmp, base)
	}()
	if writeErr != nil {
		_ = dirRoot.Remove(tmp)
		if errors.Is(writeErr, ErrSymlink) || errors.Is(writeErr, ErrProtectedPath) {
			return writeErr
		}
		return fmt.Errorf("%s: %w", base, unwrapPathErr(writeErr))
	}
	return nil
}

// WriteConfinedFile atomically writes data to relPath beneath root using
// OpenConfinedDir, CheckConfinedLeafWithOptions, and WriteConfinedLeaf.
func WriteConfinedFile(root *os.Root, relPath string, data []byte, opts ConfinedWriteOptions) error {
	return writeConfinedFile(root, relPath, data, opts, nil)
}

func writeConfinedFile(root *os.Root, relPath string, data []byte, opts ConfinedWriteOptions, beforeOpenRoot func(seg string)) error {
	if root == nil {
		return errors.New("sandbox: nil root")
	}
	slash, err := normalizeConfinedRel(relPath, false)
	if err != nil {
		return err
	}
	if opts.DenyProtected {
		if err := CheckProtectedRelPath(slash); err != nil {
			return fmt.Errorf("%w: %w", ErrProtectedPath, err)
		}
	}
	dir := path.Dir(slash)
	base := path.Base(slash)
	if base == "" || base == "." || base == ".." {
		return fmt.Errorf("%q is not a valid relative file path", relPath)
	}
	if opts.DenyGit && strings.EqualFold(base, ".git") {
		return fmt.Errorf("%s matches protected path %q: %w", relPath, ".git", ErrProtectedPath)
	}

	dirRoot, err := openConfinedDir(root, dir, ConfinedDirOptions{
		CreateDirs:    opts.CreateDirs,
		DirPerm:       opts.DirPerm,
		DenyProtected: opts.DenyProtected,
		DenyGit:       opts.DenyGit,
	}, beforeOpenRoot)
	if err != nil {
		return err
	}
	defer dirRoot.Close()

	return WriteConfinedLeaf(dirRoot, base, data, dir == ".", opts)
}

func normalizeConfinedRel(rel string, allowDot bool) (string, error) {
	if strings.ContainsRune(rel, '\x00') {
		return "", fmt.Errorf("%q is not a valid relative path", rel)
	}
	if allowDot && (rel == "" || rel == ".") {
		return ".", nil
	}
	if rel == "" || rel == "." {
		return "", fmt.Errorf("%q is not a valid relative path", rel)
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("%q is not a valid relative path", rel)
	}
	slash := filepath.ToSlash(rel)
	if allowDot && len(slash) > 1 && strings.HasSuffix(slash, "/") {
		slash = strings.TrimSuffix(slash, "/")
	}
	if strings.HasPrefix(slash, "/") || strings.HasPrefix(slash, "\\") {
		return "", fmt.Errorf("%q is not a valid relative path", rel)
	}
	if len(slash) >= 2 && ((slash[0] >= 'a' && slash[0] <= 'z') || (slash[0] >= 'A' && slash[0] <= 'Z')) && slash[1] == ':' {
		return "", fmt.Errorf("%q is not a valid relative path", rel)
	}
	for seg := range strings.SplitSeq(slash, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\") {
			return "", fmt.Errorf("%q is not a valid relative path", rel)
		}
	}
	return slash, nil
}

func matchProtectedDirLexical(seg string, atRoot, denyProtected, denyGit bool) (string, bool) {
	if denyProtected {
		for _, dir := range ProtectedDirs {
			if strings.EqualFold(seg, dir) {
				return dir, true
			}
		}
		if atRoot {
			for _, dir := range ProtectedTopDirs {
				if strings.EqualFold(seg, dir) {
					return dir, true
				}
			}
		}
		return "", false
	}
	if denyGit && strings.EqualFold(seg, ".git") {
		return ".git", true
	}
	return "", false
}

func matchProtectedLeafLexical(dirRoot *os.Root, base string, atRoot, denyProtected, denyGit bool) (string, bool) {
	if denyProtected {
		for _, dir := range ProtectedDirs {
			if strings.EqualFold(base, dir) {
				return dir, true
			}
		}
		if atRoot {
			for _, dir := range ProtectedTopDirs {
				if strings.EqualFold(base, dir) {
					return dir, true
				}
			}
			for _, pf := range ProtectedTopFiles {
				if strings.EqualFold(base, pf) {
					return pf, true
				}
			}
		}
		for _, pf := range ProtectedFiles {
			if idx := strings.LastIndex(pf, "/"); idx >= 0 {
				pfDir := pf[:idx]
				pfLeaf := pf[idx+1:]
				if !atRoot && dirRootMatchesSuffix(dirRoot, pfDir) && strings.EqualFold(base, pfLeaf) {
					return pf, true
				}
				continue
			}
			if strings.EqualFold(base, pf) {
				return pf, true
			}
		}
		return "", false
	}
	if denyGit && strings.EqualFold(base, ".git") {
		return ".git", true
	}
	return "", false
}

func statProtectedDirs(cur *os.Root, atRoot, denyProtected, denyGit bool) []namedFileInfo {
	if !denyProtected && !denyGit {
		return nil
	}
	var out []namedFileInfo
	add := func(name string) {
		if info, err := cur.Lstat(name); err == nil {
			out = append(out, namedFileInfo{name: name, info: info})
		}
	}
	if denyProtected {
		for _, dir := range ProtectedDirs {
			add(dir)
		}
		if atRoot {
			for _, dir := range ProtectedTopDirs {
				add(dir)
			}
		}
		return out
	}
	add(".git")
	return out
}

// statSlashProtectedParentDirs collects FileInfos of parent directories referenced
// by slash-containing ProtectedFiles (such as ".cargo" for ".cargo/config.toml")
// whenever seg does not match them lexically, preventing non-lexical aliases
// (such as Windows 8.3 short names like CARGO~1) from bypassing leaf checks.
func statSlashProtectedParentDirs(cur *os.Root, seg string) []namedFileInfo {
	var out []namedFileInfo
	seen := make(map[string]bool)
	for _, pf := range ProtectedFiles {
		idx := strings.Index(pf, "/")
		if idx <= 0 {
			continue
		}
		parent := pf[:idx]
		lower := strings.ToLower(parent)
		if seen[lower] || strings.EqualFold(seg, parent) {
			continue
		}
		seen[lower] = true
		if info, err := cur.Lstat(parent); err == nil {
			out = append(out, namedFileInfo{name: parent, info: info})
		}
	}
	return out
}

func statProtectedLeaves(dirRoot *os.Root, atRoot, denyProtected, denyGit bool) []namedFileInfo {
	if !denyProtected && !denyGit {
		return nil
	}
	var out []namedFileInfo
	add := func(display, entryName string) {
		if info, err := dirRoot.Lstat(entryName); err == nil {
			out = append(out, namedFileInfo{name: display, info: info})
		}
	}
	if denyProtected {
		for _, dir := range ProtectedDirs {
			add(dir, dir)
		}
		if atRoot {
			for _, dir := range ProtectedTopDirs {
				add(dir, dir)
			}
			for _, pf := range ProtectedTopFiles {
				add(pf, pf)
			}
		}
		for _, pf := range ProtectedFiles {
			if idx := strings.LastIndex(pf, "/"); idx >= 0 {
				pfDir := pf[:idx]
				pfLeaf := pf[idx+1:]
				if !atRoot && dirRootMatchesSuffix(dirRoot, pfDir) {
					add(pf, pfLeaf)
				}
				continue
			}
			add(pf, pf)
		}
		return out
	}
	add(".git", ".git")
	return out
}

func matchProtectedFileInfo(info fs.FileInfo, protected []namedFileInfo) (string, bool) {
	for _, p := range protected {
		if os.SameFile(info, p.info) {
			return p.name, true
		}
	}
	return "", false
}

func dirRootMatchesSuffix(dirRoot *os.Root, slashSuffix string) bool {
	name := strings.ToLower(filepath.ToSlash(filepath.Clean(dirRoot.Name())))
	suffix := strings.ToLower(slashSuffix)
	return name == suffix || strings.HasSuffix(name, "/"+suffix)
}

func unwrapPathErr(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err
	}
	if le, ok := errors.AsType[*os.LinkError](err); ok {
		return le.Err
	}
	return err
}
