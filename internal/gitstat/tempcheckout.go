package gitstat

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// TempCheckout checks out commit of the repository at root in a new
// folder of its own, detached, as a linked work tree that shares the
// repository's objects, without running its hooks; remove takes it away
// again, worktree and folder. The commit must be in the repository.
func TempCheckout(ctx context.Context, root, commit string) (dir string, remove func(), err error) {
	c, err := commitArg(strings.ToLower(strings.TrimSpace(commit)))
	if err != nil {
		return "", nil, err
	}
	if _, err := gitOut(ctx, root, nil, "cat-file", "-e", c+"^{commit}"); err != nil {
		return "", nil, fmt.Errorf("the commit %s is not in the repository", c)
	}
	dir, err = os.MkdirTemp("", "mako-checkout-")
	if err != nil {
		return "", nil, err
	}
	if _, err := gitOut(ctx, root, nil, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", dir, c); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	remove = func() {
		// Not the asker's context, which may be done already.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Only this work tree's: a prune would take away too what git
		// keeps of others whose folders are gone a while, on a drive not
		// plugged in, say.
		if _, err := gitOut(ctx, root, nil, "worktree", "remove", "--force", dir); err != nil {
			slog.Warn("cannot remove a temporary checkout", "dir", dir, "err", err)
		}
		_ = os.RemoveAll(dir)
	}
	return dir, remove, nil
}
