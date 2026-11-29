package gitstat

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// Branch is the branch checked out in the work tree dir is in, read from
// its HEAD file alone so it is cheap to ask for often: the short hash when
// HEAD is detached, "" outside a repository.
func Branch(dir string) string {
	gitDir, _, _, ok := trustedGitDirs(dir)
	if !ok {
		return ""
	}
	return branchOf(gitDir)
}

// Head is the branch checked out where dir is, as Branch says, its
// repository, as Repo says, and of that repository's origin remote the
// owner, "github.com/ironpark" for git@github.com:ironpark/mako.git, and
// the repository it names, "github.com/ironpark/mako", finding the
// repository once. All are "" outside a repository.
func Head(dir string) (branch, repo, owner, remote string) {
	gitDir, top := findGitDir(dir)
	if gitDir == "" {
		return "", "", "", ""
	}
	common := commonDir(gitDir)
	if !trustedGitDir(gitDir, common, top) {
		return "", repoOf(gitDir, common, top), "", ""
	}
	url := originURL(common)
	return branchOf(gitDir), repoOf(gitDir, common, top), urlOwner(url), urlRemote(url)
}

// branchOf is Branch for the git directory gitDir, "" for none.
func branchOf(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(b))
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	return head[:min(len(head), 7)]
}

// Repo is the main work tree of the repository dir is in: the top of its
// work tree, or for a linked work tree, the one it was added to, so that a
// repository's worktrees and folders all name the same; "" outside a
// repository. Links in it are resolved, as git resolves the paths it
// records for a linked work tree. Like Branch it reads files alone.
//
// A work tree is taken for a linked one of a repository only when that
// repository lists it as one (see registered). A .git file, or a
// commondir file, is anyone's to write, and one that points into another
// repository's git directory does not make its folder that repository's:
// such a folder is its own. So what keys a repository's trust, its
// projects or its sessions by Repo is not led to another repository.
func Repo(dir string) string {
	gitDir, top := findGitDir(dir)
	if gitDir == "" {
		return ""
	}
	return repoOf(gitDir, commonDir(gitDir), top)
}

// WorkTreeRoot is the top of the work tree dir is in: for a linked work tree,
// that work tree's own folder rather than the main work tree Repo returns;
// "" outside a repository or when a linked work tree is not registered by its
// common repository. Links in it are resolved, as Repo does.
func WorkTreeRoot(dir string) string {
	_, _, top, ok := trustedGitDirs(dir)
	if !ok {
		return ""
	}
	if real, err := filepath.EvalSymlinks(top); err == nil {
		return real
	}
	return top
}

// WorkTree is the top of the work tree dir is in, linked or not, and the
// main work tree of its repository, as Repo says; both "" outside a
// repository. top is as dir names it, its links not resolved.
func WorkTree(dir string) (top, repo string) {
	gitDir, top := findGitDir(dir)
	if gitDir == "" {
		return "", ""
	}
	return top, repoOf(gitDir, commonDir(gitDir), top)
}

// originURL is the URL the origin remote in the config of the git
// directory common fetches from, or without an origin its first remote by
// name; "" without a remote.
func originURL(common string) string {
	cfg := configAt(common)
	if cfg == nil {
		return ""
	}
	return fetchURL(cfg)
}

// fetchURL is the URL a repository's config has it fetch from: its
// origin's, or without an origin its first remote's by name; "" without
// a remote.
func fetchURL(cfg *config.Config) string {
	remote := cfg.Remotes["origin"]
	if remote == nil {
		for _, name := range slices.Sorted(maps.Keys(cfg.Remotes)) {
			remote = cfg.Remotes[name]
			break
		}
	}
	if remote == nil || len(remote.URLs) == 0 {
		return ""
	}
	return remote.URLs[0] // its url, ahead of any pushurl
}

// urlOwner is the user or organization a remote URL's repository is
// under, with the host that serves it: "github.com/ironpark" for an
// scp-like git@github.com:ironpark/mako.git, as for a URL's on any host,
// GitHub's, a Forgejo's or GitLab's, and the folder alone for a local
// path's. The host tells apart the same name on two services.
func urlOwner(url string) string {
	if url == "" {
		return "" // which go-git takes for the folder it runs in
	}
	ep, err := transport.NewEndpoint(url)
	if err != nil {
		return ""
	}
	parts := strings.FieldsFunc(ep.Path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) < 2 {
		return ""
	}
	owner := parts[len(parts)-2]
	if ep.Host == "" {
		return owner
	}
	return strings.ToLower(ep.Host) + "/" + owner
}

// urlRemote names the repository a remote URL is of, the same whichever
// way it is reached: its host and path, without a port, credentials or
// .git, in lower case, as hosts match them: "github.com/ironpark/mako" for
// git@github.com:ironpark/mako.git and https://github.com/ironpark/Mako.
// A local path's is "": one machine's path is not another's.
func urlRemote(url string) string {
	if url == "" {
		return ""
	}
	ep, err := transport.NewEndpoint(url)
	if err != nil || ep.Host == "" {
		return ""
	}
	path := strings.TrimSuffix(strings.Trim(ep.Path, "/"), ".git")
	if path == "" {
		return ""
	}
	return strings.ToLower(ep.Host + "/" + path)
}

// repoOf is Repo for the git directory gitDir of the work tree at top,
// whose common git directory is common.
func repoOf(gitDir, common, top string) string {
	// One added to a bare repository, which has no work tree of its own,
	// stays its own, and so does one the repository does not list.
	if filepath.Clean(common) != filepath.Clean(gitDir) && filepath.Base(common) == ".git" && registered(gitDir, common, top) {
		top = filepath.Dir(common)
	}
	if real, err := filepath.EvalSymlinks(top); err == nil {
		return real
	}
	return top
}

// trustedGitDirs resolves the git directory, common git directory, and work
// tree top for dir. A symlinked .git, a .git folder with an external
// commondir, or a .git file that is neither a registered linked worktree nor
// a submodule pointing back to top is rejected so a crafted .git or commondir
// file cannot redirect reads into another repository.
func trustedGitDirs(dir string) (gitDir, common, top string, ok bool) {
	gitDir, top = findGitDir(dir)
	if gitDir == "" {
		return "", "", "", false
	}
	common = commonDir(gitDir)
	if !trustedGitDir(gitDir, common, top) {
		return "", "", "", false
	}
	return gitDir, common, top, true
}

func trustedGitDir(gitDir, common, top string) bool {
	fi, err := os.Lstat(filepath.Join(top, ".git"))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	same := filepath.Clean(common) == filepath.Clean(gitDir)
	if fi.IsDir() {
		return same
	}
	if !fi.Mode().IsRegular() {
		return false
	}
	if !same {
		return registered(gitDir, common, top)
	}
	return registeredSubmodule(gitDir, top)
}

// registeredSubmodule reports whether gitDir is a real git directory whose
// own config names top back via core.worktree, as git submodule records one.
// Rejecting symlinks on gitDir and its config prevents a crafted .git file
// pointing at another repository's .git or bare repository from passing.
func registeredSubmodule(gitDir, top string) bool {
	gdi, err := os.Lstat(gitDir)
	if err != nil || gdi.Mode()&os.ModeSymlink != 0 || !gdi.IsDir() {
		return false
	}
	cfgPath := filepath.Join(gitDir, "config")
	cfi, err := os.Lstat(cfgPath)
	if err != nil || cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
		return false
	}
	cfg := configAtFile(cfgPath)
	if cfg == nil {
		return false
	}
	wt := strings.TrimSpace(cfg.Raw.Section("core").Option("worktree"))
	if wt == "" {
		return false
	}
	if !filepath.IsAbs(wt) {
		wt = filepath.Join(gitDir, wt)
	}
	want, err := os.Stat(top)
	if err != nil {
		return false
	}
	got, err := os.Stat(wt)
	return err == nil && os.SameFile(want, got)
}

// registered reports whether the repository whose git directory is common
// lists the work tree at top, of the git directory gitDir, as one of its
// linked work trees, both ways as git worktree add records one: gitDir is
// a folder of common's worktrees folder, and its gitdir file names top's
// .git back. Only who can write the repository's git directory can make
// that so. top's .git must be that very file, not a link to it, which an
// archive can carry.
func registered(gitDir, common, top string) bool {
	worktrees, err := os.Stat(filepath.Join(common, "worktrees"))
	if err != nil || !worktrees.IsDir() {
		return false
	}
	parent, err := os.Stat(filepath.Dir(filepath.Clean(gitDir)))
	if err != nil || !os.SameFile(worktrees, parent) {
		return false
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return false
	}
	back := strings.TrimSpace(string(b))
	if back == "" {
		return false
	}
	if !filepath.IsAbs(back) {
		// As git writes it with worktree.useRelativePaths: from gitDir.
		back = filepath.Join(gitDir, back)
	}
	want, err := os.Lstat(filepath.Join(top, ".git"))
	if err != nil {
		return false
	}
	got, err := os.Lstat(back)
	return err == nil && os.SameFile(want, got)
}

// commonDir is the git directory a linked work tree's gitDir shares with
// the repository it was added to, or gitDir itself.
func commonDir(gitDir string) string {
	b, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	common := strings.TrimSpace(string(b))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return filepath.Clean(common)
}

// GitDir is the git directory of the work tree dir is in, "" outside one:
// a .git folder, or where a .git file, as a linked work tree has, points.
func GitDir(dir string) string {
	gitDir, _ := findGitDir(dir)
	return gitDir
}

// findGitDir is the git directory of the work tree dir is in, a .git
// folder or where a .git file, as a linked work tree or submodule has,
// points, and the top of that work tree.
func findGitDir(dir string) (gitDir, top string) {
	for dir != "" {
		p := filepath.Join(dir, ".git")
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				return p, dir
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return "", ""
			}
			line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
			rest, ok := strings.CutPrefix(line, "gitdir:")
			if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
				return "", ""
			}
			to := strings.TrimSpace(rest)
			if to == "" {
				return "", ""
			}
			if !filepath.IsAbs(to) {
				to = filepath.Join(dir, to)
			}
			return filepath.Clean(to), dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", ""
		}
		dir = up
	}
	return "", ""
}
