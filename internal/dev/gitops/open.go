package gitops

import (
	"errors"
	"path/filepath"
	"sync"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"
)

// openRepo opens the repository at dir, as git.PlainOpenWithOptions does
// with EnableDotGitCommonDir and DetectDotGit set to detectDotGit,
// verifying the .git / commondir layout through openTrustedGitDirs so a
// crafted .git pointer cannot redirect reads to another repository, and
// reading its config as configAt does: go-git refuses a config whole for
// one branch whose upstream is not a branch, as gh pr checkout sets
// (refs/pull/n/head), and every read of the repository with it, where git
// reads the rest.
func openRepo(dir string, detectDotGit bool) (*git.Repository, error) {
	if dir == "" {
		return nil, git.ErrRepositoryNotExists
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	tg, err := openTrustedGitDirs(dir, detectDotGit)
	if err != nil {
		if errors.Is(err, errIncompleteRepo) {
			return nil, git.ErrRepositoryIncomplete
		}
		return nil, git.ErrRepositoryNotExists
	}
	defer tg.close()
	dot := osfs.New(tg.gitDir)
	fs := dot
	if filepath.Clean(tg.common) != filepath.Clean(tg.gitDir) {
		fs = dotgit.NewRepositoryFilesystem(dot, osfs.New(tg.common))
	}
	s := &tolerantStorage{Storage: filesystem.NewStorage(fs, cache.NewObjectLRUDefault()), common: tg.common}
	return git.Open(s, osfs.New(tg.top))
}

// tolerantStorage is a repository's storage whose config is read as
// configAt reads it, cached for the lifetime of the open.
type tolerantStorage struct {
	*filesystem.Storage
	common string

	once sync.Once
	cfg  *config.Config
	err  error
}

func (s *tolerantStorage) Config() (*config.Config, error) {
	s.once.Do(func() {
		s.cfg, s.err = s.Storage.Config()
		if s.err != nil {
			if tolerant := configAt(s.common); tolerant != nil {
				s.cfg, s.err = tolerant, nil
			}
		}
	})
	return s.cfg, s.err
}
