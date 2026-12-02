package migrate

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/pkg/fsutil"
)

type journalKind uint8

const (
	journalMoved journalKind = iota + 1
	journalReplacedTarget
	journalRemovedDir
	journalCreatedDir
	journalCreatedFile
	journalSnapshotFile
)

type journalEntry struct {
	kind    journalKind
	src     string
	dst     string
	path    string
	backup  string
	mode    fs.FileMode
	existed bool
	data    []byte
}

type journal struct {
	entries  []journalEntry
	backedUp map[string]bool
}

func (j *journal) record(e journalEntry) {
	if j == nil {
		return
	}
	j.entries = append(j.entries, e)
}

func (j *journal) mkdirAll(dir string, perm fs.FileMode) error {
	dir = filepath.Clean(dir)
	if dir == "" || dir == "." || dir == string(filepath.Separator) {
		return nil
	}
	if fi, err := os.Lstat(dir); err == nil {
		if fi.IsDir() {
			return nil
		}
		return os.Mkdir(dir, perm)
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := j.mkdirAll(parent, perm); err != nil {
			return err
		}
	}
	err := os.Mkdir(dir, perm)
	if err == nil {
		j.record(journalEntry{kind: journalCreatedDir, path: dir})
		return nil
	}
	if os.IsExist(err) {
		if fi, statErr := os.Lstat(dir); statErr == nil && fi.IsDir() {
			return nil
		}
	}
	return err
}

func (j *journal) ensureAgyIsolatedHome(isoRoot string) error {
	isoRoot = filepath.Clean(isoRoot)
	if err := j.mkdirAll(filepath.Dir(isoRoot), 0o700); err != nil {
		return err
	}
	_, isoStatErr := os.Lstat(isoRoot)
	isoExisted := isoStatErr == nil
	preTop := map[string]bool{}
	if isoExisted {
		if entries, err := os.ReadDir(isoRoot); err == nil {
			for _, e := range entries {
				preTop[e.Name()] = true
			}
		}
	}
	geminiSubs := []string{
		".gemini",
		filepath.Join(".gemini", "antigravity-cli"),
		filepath.Join(".gemini", "config"),
		filepath.Join(".gemini", "config", "skills"),
	}
	preGemini := make(map[string]bool, len(geminiSubs))
	for _, sub := range geminiSubs {
		_, err := os.Lstat(filepath.Join(isoRoot, sub))
		preGemini[sub] = err == nil
	}
	skillsDir := filepath.Join(isoRoot, ".gemini", "config", "skills")
	preSkillPaths := map[string]bool{}
	if preGemini[filepath.Join(".gemini", "config", "skills")] {
		_ = filepath.WalkDir(skillsDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			preSkillPaths[p] = true
			if !d.IsDir() && d.Type()&os.ModeSymlink == 0 {
				_ = j.snapshotFile(p)
			}
			return nil
		})
	}

	ensureErr := agentspec.EnsureAgyIsolatedHome(isoRoot)

	if !isoExisted {
		if _, err := os.Lstat(isoRoot); err == nil {
			j.record(journalEntry{kind: journalCreatedDir, path: isoRoot})
		}
	}
	for _, sub := range geminiSubs {
		if !preGemini[sub] {
			p := filepath.Join(isoRoot, sub)
			if _, err := os.Lstat(p); err == nil {
				j.record(journalEntry{kind: journalCreatedDir, path: p})
			}
		}
	}
	if _, err := os.Lstat(skillsDir); err == nil {
		_ = filepath.WalkDir(skillsDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || p == skillsDir || preSkillPaths[p] {
				return nil
			}
			if d.IsDir() {
				j.record(journalEntry{kind: journalCreatedDir, path: p})
			} else {
				j.record(journalEntry{kind: journalCreatedFile, path: p})
			}
			return nil
		})
	}
	if entries, err := os.ReadDir(isoRoot); err == nil {
		for _, e := range entries {
			if e.Name() == ".gemini" || preTop[e.Name()] {
				continue
			}
			p := filepath.Join(isoRoot, e.Name())
			if e.IsDir() {
				j.record(journalEntry{kind: journalCreatedDir, path: p})
			} else {
				j.record(journalEntry{kind: journalCreatedFile, path: p})
			}
		}
	}
	return ensureErr
}

func (j *journal) move(src, dst string) error {
	return movePathJournaled(j, src, dst)
}

func (j *journal) snapshotFile(path string) error {
	if j == nil || j.backedUp[path] {
		return nil
	}
	info, statErr := os.Lstat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			if j.backedUp == nil {
				j.backedUp = map[string]bool{}
			}
			j.backedUp[path] = true
			j.record(journalEntry{kind: journalSnapshotFile, path: path, existed: false})
			return nil
		}
		return statErr
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if j.backedUp == nil {
		j.backedUp = map[string]bool{}
	}
	j.backedUp[path] = true
	j.record(journalEntry{
		kind:    journalSnapshotFile,
		path:    path,
		existed: true,
		data:    data,
		mode:    info.Mode().Perm(),
	})
	return nil
}

func (j *journal) cleanup() {
	if j == nil {
		return
	}
	for i := range j.entries {
		if j.entries[i].kind == journalReplacedTarget && j.entries[i].backup != "" {
			_ = os.Remove(j.entries[i].backup)
			j.entries[i].backup = ""
		}
	}
}

func (j *journal) rollback() error {
	if j == nil {
		return nil
	}
	var errs []error
	for _, e := range slices.Backward(j.entries) {

		switch e.kind {
		case journalSnapshotFile:
			if !e.existed {
				if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if err := fsutil.Write(e.path, e.data); err != nil {
				errs = append(errs, err)
			} else if e.mode != 0 {
				if err := os.Chmod(e.path, e.mode); err != nil {
					errs = append(errs, err)
				}
			}
		case journalCreatedFile:
			if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		case journalCreatedDir:
			if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		case journalRemovedDir:
			if err := os.MkdirAll(e.path, e.mode); err != nil {
				errs = append(errs, err)
			} else if err := os.Chmod(e.path, e.mode); err != nil {
				errs = append(errs, err)
			}
		case journalMoved:
			if err := movePathRaw(e.dst, e.src); err != nil {
				errs = append(errs, err)
			}
		case journalReplacedTarget:
			if e.backup != "" {
				if err := os.Rename(e.backup, e.dst); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func copyPathIfMissing(j *journal, src, dst string) (bool, error) {
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		if _, err := os.Lstat(dst); err == nil {
			return false, nil
		}
		if err := copyMigrateFile(j, src, dst, info.Mode().Perm()); err != nil {
			return false, err
		}
		return true, nil
	}
	copied := false
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return j.mkdirAll(target, 0o755)
		}
		if _, err := os.Lstat(target); err == nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := copyMigrateFile(j, p, target, fi.Mode().Perm()); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		copied = true
		return nil
	})
	return copied, err
}

func copyMigrateFile(j *journal, src, dst string, mode fs.FileMode) error {
	if err := j.mkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		return errors.Join(copyErr, closeErr)
	}
	j.record(journalEntry{kind: journalCreatedFile, path: dst})
	return nil
}

func stageExistingTarget(dst string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".mako-bak-*")
	if err != nil {
		return "", err
	}
	bak := tmp.Name()
	_ = tmp.Close()
	if err := os.Rename(dst, bak); err != nil {
		_ = os.Remove(bak)
		return "", err
	}
	return bak, nil
}

func movePathJournaled(j *journal, src, dst string) error {
	src = filepath.Clean(src)
	dst = filepath.Clean(dst)
	if src == dst {
		return nil
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Lstat(dst); err == nil {
		if srcInfo.IsDir() && dstInfo.IsDir() {
			entries, err := os.ReadDir(src)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := movePathJournaled(j, filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
					return err
				}
			}
			if err := os.Remove(src); err != nil {
				return err
			}
			j.record(journalEntry{kind: journalRemovedDir, path: src, mode: srcInfo.Mode().Perm()})
			return nil
		}
		if srcInfo.IsDir() != dstInfo.IsDir() {
			// Return the platform ENOTDIR/EISDIR error without touching dst.
			return os.Rename(src, dst)
		}
		bak, err := stageExistingTarget(dst)
		if err != nil {
			return err
		}
		if err := movePathRaw(src, dst); err != nil {
			_ = os.Rename(bak, dst)
			return err
		}
		j.record(journalEntry{kind: journalReplacedTarget, dst: dst, backup: bak})
		j.record(journalEntry{kind: journalMoved, src: src, dst: dst})
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := j.mkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := movePathRaw(src, dst); err != nil {
		return err
	}
	j.record(journalEntry{kind: journalMoved, src: src, dst: dst})
	return nil
}

func movePathRaw(src, dst string) error {
	if filepath.Clean(src) == filepath.Clean(dst) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(link, dst); err != nil {
			return err
		}
		return os.Remove(src)
	}
	if !info.IsDir() {
		if err := copyFileOverwrite(src, dst, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Remove(src)
	}
	_, dstStatErr := os.Lstat(dst)
	dstExisted := dstStatErr == nil
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return copyFileOverwrite(p, target, fi.Mode().Perm())
	})
	if err != nil {
		if !dstExisted {
			_ = os.RemoveAll(dst)
		}
		return err
	}
	return os.RemoveAll(src)
}

func copyFileOverwrite(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".mako-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	keep = true
	return nil
}
