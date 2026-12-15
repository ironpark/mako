package diag

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxConfigFileBytes     = 4 << 20
	maxProviderKeysBytes   = 1 << 20
	maxPluginManifestBytes = 256 << 10
	maxMetaPromptFileBytes = 1 << 20
	maxCoreShimMetaBytes   = 64 << 10
)

var (
	errConfinedSymlink    = errors.New("symbolic link rejected")
	errConfinedNotRegular = errors.New("not a regular file")
	errConfinedTooLarge   = errors.New("file exceeds diagnostic read limit")
)

func openConfinedDirRoot(baseDir string) (*os.Root, error) {
	clean := filepath.Clean(baseDir)
	lfi, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", clean, errConfinedSymlink)
	}
	if !lfi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", clean)
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		return nil, err
	}
	ofi, err := root.Stat(".")
	if err != nil || !ofi.IsDir() || !os.SameFile(lfi, ofi) {
		_ = root.Close()
		return nil, fmt.Errorf("%s changed during open: %w", clean, errConfinedSymlink)
	}
	return root, nil
}

func validateConfinedSegment(seg string) error {
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\\x00") {
		return fmt.Errorf("invalid path segment %q", seg)
	}
	return nil
}

func openConfinedSubdir(parent *os.Root, rel string) (*os.Root, error) {
	if parent == nil {
		return nil, errors.New("nil root")
	}
	slash := filepath.ToSlash(strings.TrimSpace(rel))
	slash = strings.Trim(slash, "/")
	if slash == "" || slash == "." {
		return parent.OpenRoot(".")
	}
	segs := strings.Split(slash, "/")
	for _, seg := range segs {
		if err := validateConfinedSegment(seg); err != nil {
			return nil, err
		}
	}

	cur, err := parent.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		lfi, err := cur.Lstat(seg)
		if err != nil {
			_ = cur.Close()
			return nil, err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			_ = cur.Close()
			return nil, fmt.Errorf("%s: %w", seg, errConfinedSymlink)
		}
		if !lfi.IsDir() {
			_ = cur.Close()
			return nil, fmt.Errorf("%s is not a directory", seg)
		}
		next, err := cur.OpenRoot(seg)
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
		ofi, err := next.Stat(".")
		if err != nil || !ofi.IsDir() || !os.SameFile(lfi, ofi) {
			_ = next.Close()
			return nil, fmt.Errorf("%s changed during open: %w", seg, errConfinedSymlink)
		}
		cur = next
	}
	return cur, nil
}

func readConfinedRegularFile(dirRoot *os.Root, leaf string, maxBytes int64) ([]byte, error) {
	if dirRoot == nil {
		return nil, errors.New("nil root")
	}
	if err := validateConfinedSegment(leaf); err != nil {
		return nil, err
	}
	lfi, err := dirRoot.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", leaf, errConfinedSymlink)
	}
	if !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", leaf, errConfinedNotRegular)
	}
	if lfi.Size() > maxBytes {
		return nil, fmt.Errorf("%s (%d bytes): %w", leaf, lfi.Size(), errConfinedTooLarge)
	}

	f, err := dirRoot.Open(leaf)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return nil, fmt.Errorf("%s changed during open: %w", leaf, errConfinedNotRegular)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s: %w", leaf, errConfinedTooLarge)
	}
	return data, nil
}

func statConfinedRegularRel(dirRoot *os.Root, relPath string) error {
	slash := filepath.ToSlash(strings.TrimSpace(relPath))
	slash = strings.TrimPrefix(slash, "./")
	if slash == "" || strings.HasPrefix(slash, "/") {
		return fmt.Errorf("invalid relative path %q", relPath)
	}
	segs := strings.Split(slash, "/")
	for _, seg := range segs {
		if err := validateConfinedSegment(seg); err != nil {
			return err
		}
	}
	targetRoot := dirRoot
	if len(segs) > 1 {
		sub, err := openConfinedSubdir(dirRoot, strings.Join(segs[:len(segs)-1], "/"))
		if err != nil {
			return err
		}
		defer sub.Close()
		targetRoot = sub
	}
	leaf := segs[len(segs)-1]
	lfi, err := targetRoot.Lstat(leaf)
	if err != nil {
		return err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s: %w", relPath, errConfinedSymlink)
	}
	if !lfi.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", relPath, errConfinedNotRegular)
	}
	return nil
}

func readConfinedFileTail(dirRoot *os.Root, leaf string, maxBytes int64) (data []byte, truncated bool, ok bool) {
	if dirRoot == nil || maxBytes <= 0 {
		return nil, false, false
	}
	if validateConfinedSegment(leaf) != nil {
		return nil, false, false
	}
	lfi, err := dirRoot.Lstat(leaf)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, false, false
	}
	f, err := dirRoot.Open(leaf)
	if err != nil {
		return nil, false, false
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return nil, false, false
	}
	size := ffi.Size()
	if size == 0 {
		return []byte{}, false, true
	}
	offset := int64(0)
	if size > maxBytes {
		offset = size - maxBytes
		truncated = true
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, false, false
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false, false
	}
	if truncated {
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 && nl+1 < len(raw) {
			raw = raw[nl+1:]
		}
	}
	return raw, truncated, true
}

func readConfinedDirEntries(dirRoot *os.Root) ([]os.DirEntry, error) {
	if dirRoot == nil {
		return nil, errors.New("nil root")
	}
	f, err := dirRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func dirTreeHasNoSymlinks(dirRoot *os.Root, maxDepth int) bool {
	if dirRoot == nil || maxDepth < 0 {
		return false
	}
	entries, err := readConfinedDirEntries(dirRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		lfi, err := dirRoot.Lstat(entry.Name())
		if err != nil || lfi.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if lfi.IsDir() {
			sub, err := openConfinedSubdir(dirRoot, entry.Name())
			if err != nil {
				return false
			}
			clean := dirTreeHasNoSymlinks(sub, maxDepth-1)
			_ = sub.Close()
			if !clean {
				return false
			}
		} else if !lfi.Mode().IsRegular() {
			return false
		}
	}
	return true
}
