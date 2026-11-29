package gitstat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/protocol"
)

// A stack is branches each of which starts where the one below it ends, a
// pull request of each into the one below: the bottom's into a base, as
// main. Restacking moves each onto the one below it as that one is now,
// bottom first, so that a change low in the stack, or the base moving on,
// reaches the branches above.

// maxStack bounds the branches one restack moves.
const maxStack = 16

// restack rebases r.Branches, bottom first, each onto the one below it and
// the bottom onto r.Branch, a remote one fetched first. Each brings only
// its own commits, those since where it forked from the one below as that
// was before: the fork point by the reflog, as git rebase finds it, else
// their merge base. With r.Force the branches moved are pushed to their
// upstreams, with a lease. The branch checked out is checked out again; a
// conflict leaves a rebase under way, its branch checked out, and says
// which, for continue or abort to end and a restack again to go on from.
func restack(ctx context.Context, r *protocol.GitRun) (string, error) {
	root := r.GetRoot()
	branches := r.GetBranches()
	if len(branches) == 0 || len(branches) > maxStack {
		return "", fmt.Errorf("a stack is 1 to %d branches", maxStack)
	}
	base := strings.TrimSpace(r.GetBranch())
	if base == "" || strings.HasPrefix(base, "-") {
		return "", errors.New("no base for the stack named")
	}
	for i, b := range branches {
		if _, err := branchArg(ctx, root, b); err != nil {
			return "", err
		}
		if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err != nil {
			return "", fmt.Errorf("there is no branch %s here", b)
		}
		if b == base || slices.Contains(branches[:i], b) {
			return "", fmt.Errorf("%s is in the stack twice", b)
		}
	}
	if op := Operation(ctx, root); op != "" {
		return "", fmt.Errorf("a %s is under way: continue or abort it first", op)
	}
	var log []string
	if remote, name, ok := remoteBranch(ctx, root, base); ok {
		out, err := run(ctx, root, nil, "fetch", "--no-tags", remote, name)
		if err != nil {
			return out, err
		}
	}
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		return "", fmt.Errorf("there is no %s here to stack on", base)
	}
	back, _ := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	detached := ""
	if len(back) == 0 {
		head, err := gitOut(ctx, root, nil, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		detached = strings.TrimSpace(string(head))
	}

	// Where each forked, and was, before any moves.
	below := append([]string{base}, branches[:len(branches)-1]...)
	forks := make([]string, len(branches))
	tips := make([]string, len(branches))
	for i, b := range branches {
		fork, err := gitOut(ctx, root, nil, "merge-base", "--fork-point", below[i], b)
		if err != nil || len(strings.TrimSpace(string(fork))) == 0 {
			if fork, err = gitOut(ctx, root, nil, "merge-base", below[i], b); err != nil {
				return "", fmt.Errorf("%s and %s have nothing in common", below[i], b)
			}
		}
		forks[i] = strings.TrimSpace(string(fork))
		tips[i] = revParse(ctx, root, "refs/heads/"+b)
	}

	var moved []string
	for i, b := range branches {
		out, err := run(ctx, root, nil, "rebase", "--onto", below[i], forks[i], b)
		if err != nil {
			if Operation(ctx, root) == "rebase" {
				log = append(log, fmt.Sprintf("Stopped at %s, onto %s: resolve its conflicts and continue, then restack again for the rest.", b, below[i]))
			}
			return strings.Join(append(log, out), "\n"), err
		}
		if revParse(ctx, root, "refs/heads/"+b) != tips[i] {
			moved = append(moved, b)
			log = append(log, fmt.Sprintf("Moved %s onto %s.", b, below[i]))
		}
	}
	if len(back) > 0 {
		_, err := run(ctx, root, nil, "switch", "--ignore-other-worktrees", strings.TrimSpace(string(back)))
		if err != nil {
			return strings.Join(log, "\n"), err
		}
	} else if detached != "" {
		if _, err := run(ctx, root, nil, "switch", "--detach", detached); err != nil {
			return strings.Join(log, "\n"), err
		}
	}
	if len(moved) == 0 {
		log = append(log, "The stack is up to date.")
	}
	if r.GetForce() {
		for _, b := range moved {
			remote := Config(root, "branch", b, "remote")
			if remote == "" || remote == "." {
				log = append(log, fmt.Sprintf("%s has no upstream to push to.", b))
				continue
			}
			dst := Config(root, "branch", b, "merge")
			if !strings.HasPrefix(dst, "refs/heads/") {
				dst = "refs/heads/" + b
			}
			out, err := run(ctx, root, nil, "push", "--force-with-lease", remote, "refs/heads/"+b+":"+dst)
			if err != nil {
				return strings.Join(append(log, out), "\n"), err
			}
			log = append(log, fmt.Sprintf("Pushed %s.", b))
		}
	}
	return strings.Join(log, "\n"), nil
}

// remoteBranch splits ref when it is a remote's branch, as origin/main.
func remoteBranch(ctx context.Context, root, ref string) (remote, name string, ok bool) {
	remote, name, ok = strings.Cut(ref, "/")
	if !ok || name == "" {
		return "", "", false
	}
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
		return "", "", false
	}
	remotes, err := gitOut(ctx, root, nil, "remote")
	if err != nil || !slices.Contains(strings.Fields(string(remotes)), remote) {
		return "", "", false
	}
	return remote, name, true
}

// revParse is the commit rev names, "" for none.
func revParse(ctx context.Context, root, rev string) string {
	out, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", rev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
