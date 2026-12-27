package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// A treeSwap changes the files of a work tree someone may be saving files in
// meanwhile. No file is overwritten, nor removed on the strength of an
// earlier look at it: what is at a path is moved aside first, looked at
// where no save by name reaches it, and put back unless it is what the
// snapshot has. A new file only ever goes where there is none. What is left
// is a program that opened the file before the move and writes to it after
// the look, which no file system call can rule out.
type treeSwap struct {
	dir   *os.Root
	stage string // folder under dir for the files to come (new) and those moved aside (old), which git ignores
	moved int
	kept  []string // what was not changed, as it is not as the snapshot has it
}

// applyChanges makes changes, which restoreChanges found between the
// snapshot just taken of the work tree at root and commit to. A file that is
// no longer as the snapshot has it is left as it is, and named in kept.
func applyChanges(ctx context.Context, root, to string, changes []treeChange) (kept []string, err error) {
	if len(changes) == 0 {
		return nil, nil
	}
	out, err := gitOut(ctx, root, nil, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(string(out), "\n") // of root in its work tree
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	stage, err := os.MkdirTemp(root, ".mako-restore-*")
	if err != nil {
		return nil, err
	}
	s := &treeSwap{dir: dir, stage: filepath.Base(stage)}
	defer s.close()
	if err := dir.WriteFile(filepath.Join(s.stage, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return nil, err
	}
	for _, name := range []string{"new", "old"} {
		if err := dir.Mkdir(filepath.Join(s.stage, name), 0o700); err != nil {
			return nil, err
		}
	}
	if err := s.checkout(ctx, root, to, changes); err != nil {
		return nil, err
	}

	// The states are taken before git compares the files, so that a state
	// is of what git compared, or of what no longer is there.
	states := make(map[string]string, len(changes))
	for _, c := range changes {
		if !c.Added {
			states[c.Path] = fileState(dir, c.Path)
		}
	}
	changed, err := changedSince(ctx, root, prefix, changes)
	if err != nil {
		return nil, err
	}
	for p := range changed {
		states[p] = ""
	}
	// Removals come first: a file may be written where a folder was.
	for _, c := range changes {
		if c.Remove {
			if err := s.remove(c.Path, states[c.Path]); err != nil {
				return s.kept, err
			}
		}
	}
	for _, c := range changes {
		if !c.Remove {
			if err := s.write(path.Join(s.stage, "new", prefix, c.Path), c, states[c.Path]); err != nil {
				return s.kept, err
			}
		}
	}
	return s.kept, nil
}

// checkout writes the files changes takes from commit to into the stage, as
// git checks them out at their own paths: with to's attributes, not those of
// the work tree, which may be about to change too.
func (s *treeSwap) checkout(ctx context.Context, root, to string, changes []treeChange) error {
	var write strings.Builder
	for _, c := range changes {
		if !c.Remove {
			write.WriteString(c.Path + "\x00")
		}
	}
	if write.Len() == 0 {
		return nil
	}
	index, done, err := tempIndex()
	if err != nil {
		return err
	}
	defer done()
	env := append(checkpointEnv(index), "GIT_ATTR_SOURCE="+to)
	if _, err := gitEnvOut(ctx, root, env, nil, "read-tree", to); err != nil {
		return fmt.Errorf("read-tree: %w", err)
	}
	abs, err := filepath.Abs(filepath.Join(root, s.stage, "new"))
	if err != nil {
		return err
	}
	// Paths are read relative to root, as the changes are.
	if _, err := gitEnvOut(ctx, root, env, []byte(write.String()), "checkout-index", "--prefix="+filepath.ToSlash(abs)+"/", "-z", "--stdin"); err != nil {
		return fmt.Errorf("checkout-index: %w", err)
	}
	return nil
}

// changedSince is which of the files changes replaces or removes are not as
// the snapshot has them, as git compares files: by mode, kind and content,
// that as its filters and line endings have it. prefix is root's in its work
// tree.
func changedSince(ctx context.Context, root, prefix string, changes []treeChange) (map[string]bool, error) {
	var entries strings.Builder
	for _, c := range changes {
		if !c.Added {
			fmt.Fprintf(&entries, "%s %s\t%s%s\x00", c.Mode, c.SHA, prefix, c.Path)
		}
	}
	if entries.Len() == 0 {
		return nil, nil
	}
	index, done, err := tempIndex()
	if err != nil {
		return nil, err
	}
	defer done()
	env := checkpointEnv(index)
	if _, err := gitEnvOut(ctx, root, env, []byte(entries.String()), "update-index", "-z", "--index-info"); err != nil {
		return nil, fmt.Errorf("update-index: %w", err)
	}
	// It fails for files that differ, which diff-files then names.
	_, _ = gitEnvOut(ctx, root, env, nil, "update-index", "-q", "--refresh")
	out, err := gitEnvOut(ctx, root, env, nil, "diff-files", "--name-only", "--relative", "-z")
	if err != nil {
		return nil, fmt.Errorf("diff-files: %w", err)
	}
	changed := map[string]bool{}
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			changed[p] = true
		}
	}
	return changed, nil
}

// fileState is the mode and content of the file at p, or its target if it is
// a link; "" for none that can be told, one being written among them.
func fileState(dir *os.Root, p string) string {
	name := filepath.FromSlash(p)
	info, err := dir.Lstat(name)
	if err != nil || info.IsDir() {
		return ""
	}
	digest, err := hashBootstrapEntry(dir, p)
	if err != nil {
		return ""
	}
	now, err := dir.Lstat(name)
	if err != nil || now.Mode() != info.Mode() || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return ""
	}
	return info.Mode().String() + " " + digest
}

// remove removes the file at p if its state is want, and the folders that
// leaves empty.
func (s *treeSwap) remove(p, want string) error {
	old, err := s.take(p, want)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil // gone already
	case err != nil || old == "":
		return err
	}
	if err := s.dir.Remove(old); err != nil {
		return err
	}
	removeEmptyParents(s.dir, p)
	return nil
}

// write puts the staged file from at c's path, in place of the one there if
// its state is want, or of none for one the snapshot does not have.
func (s *treeSwap) write(from string, c treeChange, want string) error {
	if checkNoIntermediateSymlink(s.dir, c.Path, c.Path) != nil {
		s.keep(c.Path) // a file, or a link, is where its folder was
		return nil
	}
	old := ""
	if c.Added {
		removeEmptyTree(s.dir, c.Path)
	} else {
		var err error
		old, err = s.take(c.Path, want)
		// One that is not there, which a sparse checkout leaves out or
		// someone just removed, is written: that loses nothing.
		if !errors.Is(err, fs.ErrNotExist) && (err != nil || old == "") {
			return err
		}
	}
	err := s.dir.MkdirAll(filepath.FromSlash(path.Dir(c.Path)), 0o777)
	if err == nil {
		err = s.place(from, c.Path)
	}
	switch {
	case errors.Is(err, fs.ErrExist):
		s.keep(c.Path) // saved just now
	case err != nil && old != "":
		return errors.Join(err, s.putBack(old, c.Path))
	case err != nil:
		return err
	}
	if old != "" {
		return s.dir.Remove(old)
	}
	return nil
}

// take moves the file at p aside and returns where it is, if its state is
// want. Any other is kept: it stays, or is put back, and old is "".
func (s *treeSwap) take(p, want string) (old string, err error) {
	name := filepath.FromSlash(p)
	info, err := s.dir.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || checkNoIntermediateSymlink(s.dir, p, p) == nil {
			return "", err
		}
		s.keep(p) // a file is where its folder was
		return "", nil
	}
	if want == "" || info.IsDir() || checkNoIntermediateSymlink(s.dir, p, p) != nil {
		s.keep(p)
		return "", nil
	}
	old = filepath.Join(s.stage, "old", strconv.Itoa(s.moved))
	s.moved++
	if err := s.dir.Rename(name, old); err != nil {
		return "", err
	}
	if fileState(s.dir, filepath.ToSlash(old)) == want {
		return old, nil
	}
	return "", s.putBack(old, p)
}

// putBack returns the file moved aside to old to p, and keeps it there. With
// another saved at p since, both are kept, each where it is.
func (s *treeSwap) putBack(old, p string) error {
	err := s.place(old, p)
	switch {
	case errors.Is(err, fs.ErrExist):
		s.keep(fmt.Sprintf("%s (and as it was just before in %s)", p, filepath.ToSlash(old)))
		return nil
	case err != nil:
		return fmt.Errorf("%s is now at %s: %w", p, filepath.ToSlash(old), err)
	}
	s.keep(p)
	return nil
}

func (s *treeSwap) keep(what string) { s.kept = append(s.kept, what) }

// place moves the file at from to p, failing with fs.ErrExist if there is
// anything at p: unlike a rename, a link never replaces.
func (s *treeSwap) place(from, p string) error {
	from, p = filepath.FromSlash(from), filepath.FromSlash(p)
	info, err := s.dir.Lstat(from)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := s.dir.Readlink(from)
		if err != nil {
			return err
		}
		if err := s.dir.Symlink(target, p); err != nil {
			return err
		}
		return s.dir.Remove(from)
	}
	err = s.dir.Link(from, p)
	if err == nil {
		return s.dir.Remove(from)
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	// A file system without hard links: look, then rename.
	if _, err := s.dir.Lstat(p); err == nil {
		return &fs.PathError{Op: "place", Path: p, Err: fs.ErrExist}
	}
	return s.dir.Rename(from, p)
}

// close removes the stage, but for a file moved aside that could not be put
// back: that stays, no longer hidden from git status.
func (s *treeSwap) close() {
	_ = s.dir.RemoveAll(filepath.Join(s.stage, "new"))
	_ = s.dir.Remove(filepath.Join(s.stage, ".gitignore"))
	_ = s.dir.Remove(filepath.Join(s.stage, "old"))
	_ = s.dir.Remove(s.stage)
}

// removeEmptyTree removes the folder at p if there are only folders in it.
func removeEmptyTree(dir *os.Root, p string) {
	name := filepath.FromSlash(p)
	if info, err := dir.Lstat(name); err != nil || !info.IsDir() {
		return
	}
	if entries, err := fs.ReadDir(dir.FS(), p); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				return
			}
			removeEmptyTree(dir, path.Join(p, e.Name()))
		}
	}
	_ = dir.Remove(name)
}

// someOf names the first few of names, and how many more there are.
func someOf(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}
