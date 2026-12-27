package codesearch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggrep"

	"github.com/ironpark/mako/pkg/fsutil"
)

// rootExt ends the name of the file kept beside an index with the root it is
// of: an index is named by a hash of its root, which does not say whether that
// is still there.
const rootExt = ".idx.root"

// indexFiles are the ends of the names of what is kept for a root: the index,
// what ggrep keeps beside it, and last the root, so that what is left of a
// removal cut short is found again.
var indexFiles = []string{".idx", ".idx.delta", ".idx.head", ".idx.lock", rootExt}

// noteRoot keeps the root of idx beside it.
func noteRoot(idx *ggrep.Index) error {
	st := idx.Stats()
	path := strings.TrimSuffix(st.IndexPath, ".idx") + rootExt
	if was, err := os.ReadFile(path); err == nil && string(was) == st.Root {
		return nil
	}
	return fsutil.Write(path, []byte(st.Root))
}

// dropGone removes from cacheDir the indexes of roots that are gone, as a
// worktree is once its branch is merged. One whose root was never noted stays.
func (p *Pool) dropGone(cacheDir string) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), rootExt)
		if !ok {
			continue
		}
		index := filepath.Join(cacheDir, name)
		root, err := os.ReadFile(index + rootExt)
		if err != nil || !rootGone(string(root)) {
			continue
		}
		p.mu.Lock()
		e := p.entries[string(root)]
		delete(p.entries, string(root))
		p.mu.Unlock()
		if e != nil {
			_ = e.idx.Close() // Windows keeps a file that is mapped
		}
		for _, ext := range indexFiles {
			if err := os.Remove(index + ext); err != nil && !errors.Is(err, fs.ErrNotExist) {
				break // the next one opened tries again
			}
		}
	}
}

// rootGone reports whether root is gone from a folder that is still there: on a
// drive not mounted now, the folder is missing too.
func rootGone(root string) bool {
	if !filepath.IsAbs(root) {
		return false
	}
	if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	parent, err := os.Stat(filepath.Dir(root))
	return err == nil && parent.IsDir()
}
