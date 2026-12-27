package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// A linked worktree has submodules of its own: their repositories are in its
// administrative directory, and go with it, commits and stashes and all. git
// moves no worktree that has any, and removes one only by force, unlooked at;
// what is here looks, and moves it.

// submodulesIn is what the work tree at root has at the paths its index has
// submodules at: those checked out, and the files in the folders of others,
// which git status does not show.
func submodulesIn(ctx context.Context, root string) (subs, stray []string, err error) {
	out, err := submoduleGit(ctx, root, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(meta, gitlinkMode+" ") || checkNoIntermediateSymlink(dir, p, p) != nil {
			continue
		}
		if info, err := dir.Lstat(filepath.FromSlash(p)); err != nil || !info.IsDir() {
			continue // git status has what is there instead
		}
		if _, err := dir.Lstat(filepath.FromSlash(path.Join(p, ".git"))); err == nil {
			subs = append(subs, p)
			continue
		}
		left, err := expandDirEntries(dir, p)
		if err != nil {
			return nil, nil, err
		}
		stray = append(stray, left...)
	}
	return subs, stray, nil
}

// submoduleGit runs git in the work tree at root, a submodule's maybe. Its
// repository says where that is by a path that no longer leads there once
// the worktree it is in was moved.
func submoduleGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	return gitEnvOut(ctx, root, []string{"GIT_WORK_TREE=" + root}, nil, args...)
}

// inspectSubmodules adds to files what removing the worktree at wtPath, whose
// administrative directory is adminDir, would lose of its submodules: files
// as git status has them, and commits, among the modified.
func inspectSubmodules(ctx context.Context, wtPath, adminDir string, files *WorktreeDirtyFiles) error {
	if err := inspectSubmodulesIn(ctx, wtPath, "", files); err != nil {
		return err
	}
	// The repositories of all, those of another branch's submodules too.
	modules := filepath.Join(adminDir, "modules")
	repos, err := moduleRepos(modules)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		name, err := filepath.Rel(modules, repo)
		if err != nil {
			return err
		}
		// A nested one is at <outer>/modules/<inner>.
		noteUnpushed(ctx, repo, strings.ReplaceAll(filepath.ToSlash(name), "/modules/", "/"), files)
	}
	return ctx.Err()
}

func inspectSubmodulesIn(ctx context.Context, root, prefix string, files *WorktreeDirtyFiles) error {
	subs, stray, err := submodulesIn(ctx, root)
	if err != nil {
		return err
	}
	for _, p := range stray {
		files.Untracked = append(files.Untracked, prefix+p)
	}
	for _, p := range subs {
		sub, name := filepath.Join(root, filepath.FromSlash(p)), prefix+p
		out, err := submoduleGit(ctx, sub, statusArgs...)
		if err == nil {
			modified, untracked, ignored := parsePorcelainV2Dirty(out)
			for _, f := range modified {
				files.Modified = append(files.Modified, name+"/"+f)
			}
			for _, f := range untracked {
				files.Untracked = append(files.Untracked, name+"/"+f)
			}
			for _, f := range ignored {
				files.Ignored = append(files.Ignored, name+"/"+f)
			}
			err = inspectSubmodulesIn(ctx, sub, name+"/", files)
		}
		if err != nil {
			noteUnreadable(name, err, files)
			continue
		}
		if own := filepath.Join(sub, ".git"); isDir(own) {
			noteUnpushed(ctx, own, name, files)
		}
	}
	return ctx.Err()
}

// noteUnpushed adds name to files if the submodule's repository at gitDir has
// commits, on a branch, stashed or checked out, that no remote is known to
// have.
func noteUnpushed(ctx context.Context, gitDir, name string, files *WorktreeDirtyFiles) {
	// Not in its work tree, which may be gone.
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + gitDir}
	// A glob without a wildcard would be of what is under refs/stash.
	args := []string{"rev-list", "--max-count=1", "--branches", "--glob=refs/stas[h]"}
	if _, err := gitEnvOut(ctx, gitDir, env, nil, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		args = append(args, "HEAD")
	}
	args = append(append(args, "--not", "--remotes"), fetchedCommits(gitDir)...)
	out, err := gitEnvOut(ctx, gitDir, env, nil, args...)
	switch {
	case err != nil:
		noteUnreadable(name, err, files)
	case len(out) > 0:
		files.Modified = append(files.Modified, name+" (commits not pushed)")
	}
}

// noteUnreadable has files name a submodule that cannot be looked at: only a
// removal that takes changes along may take that.
func noteUnreadable(name string, err error, files *WorktreeDirtyFiles) {
	why, _, _ := strings.Cut(err.Error(), "\n")
	files.Modified = append(files.Modified, fmt.Sprintf("%s (cannot be checked: %s)", name, why))
}

// fetchedCommits is what gitDir last fetched from elsewhere. A submodule's
// commit may be on no branch of its remote, and is then fetched by its hash
// alone, which no ref keeps.
func fetchedCommits(gitDir string) []string {
	data, err := os.ReadFile(filepath.Join(gitDir, "FETCH_HEAD"))
	if err != nil {
		return nil
	}
	var commits []string
	for line := range strings.Lines(string(data)) {
		hash, from, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && checkHash(hash) == nil && !strings.HasSuffix(from, " of .") && !strings.HasSuffix(from, "\t.") {
			commits = append(commits, hash)
		}
	}
	return commits
}

// moduleRepos is the submodules' repositories under modules, a git
// directory's folder for them, and under those, a nested one's. Their names
// may have slashes.
func moduleRepos(modules string) ([]string, error) {
	var repos []string
	err := filepath.WalkDir(modules, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == modules {
			return nil
		}
		if err != nil || !d.IsDir() || p == modules || !isDir(filepath.Join(p, "objects")) || !isDir(filepath.Join(p, "refs")) {
			return err
		}
		repos = append(repos, p)
		nested, err := moduleRepos(filepath.Join(p, "modules"))
		if err != nil {
			return err
		}
		repos = append(repos, nested...)
		return fs.SkipDir
	})
	return repos, err
}

func isDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

// hasSubmodules reports whether the worktree at wtPath has submodules, now or
// once, or files where one would be, neither of which git removes unforced.
func hasSubmodules(ctx context.Context, wtPath string) (bool, error) {
	adminDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return false, err
	}
	if isDir(filepath.Join(adminDir, "modules")) {
		return true, nil
	}
	subs, stray, err := submodulesIn(ctx, wtPath)
	return len(subs)+len(stray) > 0, err
}

// moveWorktree is git worktree move, for a worktree with submodules too. One
// of those has to stay in the same parent folder, as its submodules find
// their repositories by relative paths.
func moveWorktree(ctx context.Context, repo, from, to string) error {
	subs, err := hasSubmodules(ctx, from)
	if err != nil {
		return err
	}
	if !subs {
		_, err := run(ctx, repo, nil, "worktree", "move", "--", from, to)
		return err
	}
	adminDir, err := worktreeGitDir(ctx, from)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(adminDir, "locked")); err == nil {
		return fmt.Errorf("cannot move a locked working tree: %s", from)
	}
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%s is taken", to)
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	// Until git knows of the move, it takes the worktree to be gone.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	register := func(at string) error {
		if _, err := run(rctx, repo, nil, "worktree", "repair", at); err != nil {
			return err
		}
		return checkRegistered(rctx, repo, at)
	}
	if err := register(to); err != nil {
		if back := os.Rename(to, from); back != nil {
			return fmt.Errorf("%w; the worktree is at %s: %w", err, to, back)
		}
		return errors.Join(err, register(from))
	}
	return nil
}
