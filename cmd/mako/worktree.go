package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type promoteArgs struct {
	sessionID string
	branch    string
	base      string
	keepMain  bool
	setupSync bool
}

func parseWorktreePromoteArgs(args []string) (promoteArgs, error) {
	var out promoteArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-keep-main" || a == "--keep-main":
			out.keepMain = true
		case a == "-setup-sync" || a == "--setup-sync":
			out.setupSync = true
		case a == "-branch" || a == "--branch":
			if i+1 >= len(args) {
				return promoteArgs{}, fmt.Errorf("%s requires a value", a)
			}
			i++
			out.branch = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "-branch="):
			out.branch = strings.TrimSpace(strings.TrimPrefix(a, "-branch="))
		case strings.HasPrefix(a, "--branch="):
			out.branch = strings.TrimSpace(strings.TrimPrefix(a, "--branch="))
		case a == "-base" || a == "--base":
			if i+1 >= len(args) {
				return promoteArgs{}, fmt.Errorf("%s requires a value", a)
			}
			i++
			out.base = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "-base="):
			out.base = strings.TrimSpace(strings.TrimPrefix(a, "-base="))
		case strings.HasPrefix(a, "--base="):
			out.base = strings.TrimSpace(strings.TrimPrefix(a, "--base="))
		case strings.HasPrefix(a, "-"):
			return promoteArgs{}, fmt.Errorf("unknown flag %q", a)
		case out.sessionID == "":
			out.sessionID = strings.TrimSpace(a)
		default:
			return promoteArgs{}, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if out.sessionID == "" {
		return promoteArgs{}, fmt.Errorf("worktree promote needs a session ID")
	}
	return out, nil
}

type runCmdArgs struct {
	agent       string
	extraArgs   []string
	useWorktree bool
	branch      string
	setupSync   bool
	wait        bool
	timeout     time.Duration
	autoName    bool
}

// parseRunCmdArgs parses optional run-scoped flags placed after `mako run`
// (such as `mako run -worktree -setup-sync -wait claude -- ...`) in addition
// to the top-level flags parsed before the subcommand.
func parseRunCmdArgs(args []string, useWorktree bool, branch string, setupSync bool, wait bool) (runCmdArgs, error) {
	out := runCmdArgs{
		useWorktree: useWorktree,
		branch:      branch,
		setupSync:   setupSync,
		wait:        wait,
	}
	timeoutSet := false
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "--":
			i++
			goto doneFlags
		case a == "-worktree" || a == "--worktree":
			out.useWorktree = true
			i++
		case a == "-setup-sync" || a == "--setup-sync":
			out.setupSync = true
			i++
		case a == "-wait" || a == "--wait":
			out.wait = true
			i++
		case a == "-auto-name" || a == "--auto-name":
			out.autoName = true
			i++
		case a == "-timeout" || a == "--timeout":
			if i+1 >= len(args) {
				return runCmdArgs{}, fmt.Errorf("%s requires a value", a)
			}
			d, err := time.ParseDuration(strings.TrimSpace(args[i+1]))
			if err != nil || d < 0 {
				return runCmdArgs{}, fmt.Errorf("invalid %s duration %q", a, args[i+1])
			}
			out.timeout = d
			timeoutSet = true
			i += 2
		case strings.HasPrefix(a, "-timeout="):
			raw := strings.TrimSpace(strings.TrimPrefix(a, "-timeout="))
			d, err := time.ParseDuration(raw)
			if err != nil || d < 0 {
				return runCmdArgs{}, fmt.Errorf("invalid -timeout duration %q", raw)
			}
			out.timeout = d
			timeoutSet = true
			i++
		case strings.HasPrefix(a, "--timeout="):
			raw := strings.TrimSpace(strings.TrimPrefix(a, "--timeout="))
			d, err := time.ParseDuration(raw)
			if err != nil || d < 0 {
				return runCmdArgs{}, fmt.Errorf("invalid --timeout duration %q", raw)
			}
			out.timeout = d
			timeoutSet = true
			i++
		case a == "-branch" || a == "--branch":
			if i+1 >= len(args) {
				return runCmdArgs{}, fmt.Errorf("%s requires a value", a)
			}
			out.branch = strings.TrimSpace(args[i+1])
			if out.branch != "" {
				out.useWorktree = true
			}
			i += 2
		case strings.HasPrefix(a, "-branch="):
			out.branch = strings.TrimSpace(strings.TrimPrefix(a, "-branch="))
			if out.branch != "" {
				out.useWorktree = true
			}
			i++
		case strings.HasPrefix(a, "--branch="):
			out.branch = strings.TrimSpace(strings.TrimPrefix(a, "--branch="))
			if out.branch != "" {
				out.useWorktree = true
			}
			i++
		case strings.HasPrefix(a, "-"):
			return runCmdArgs{}, fmt.Errorf("unknown run flag %q (pass agent flags after --)", a)
		default:
			goto doneFlags
		}
	}
doneFlags:
	if timeoutSet && !out.wait {
		return runCmdArgs{}, errors.New("run -timeout requires -wait")
	}
	if i >= len(args) {
		return runCmdArgs{}, fmt.Errorf("run needs an agent name")
	}
	out.agent = args[i]
	if i+1 < len(args) {
		out.extraArgs = args[i+1:]
	}
	return out, nil
}

func checkRevisionSupport(local *protocol.Node, nodes []*protocol.Node, targetNodeID string, minRev uint32, feature string) error {
	min := int64(minRev)
	if local != nil && local.GetRevision() > 0 && local.GetRevision() < min {
		return fmt.Errorf("local daemon runs protocol revision %d (need >= %d for %s); upgrade and restart makod",
			local.GetRevision(), minRev, feature)
	}
	if targetNodeID == "" || (local != nil && local.GetId() == targetNodeID) {
		return nil
	}
	for _, n := range nodes {
		if n.GetId() != targetNodeID {
			continue
		}
		if rev := n.GetRevision(); rev > 0 && rev < min {
			name := n.GetName()
			if name == "" {
				name = targetNodeID
			}
			return fmt.Errorf("node %s runs protocol revision %d (need >= %d for %s); upgrade and restart makod on that node",
				name, rev, minRev, feature)
		}
		return nil
	}
	return nil
}

func ensureRevisionSupport(ctx context.Context, c *client.Client, targetNodeID string, minRev uint32, feature string) error {
	local := c.Node()
	if err := checkRevisionSupport(local, nil, "", minRev, feature); err != nil {
		return err
	}
	if targetNodeID == "" || (local != nil && local.GetId() == targetNodeID) {
		return nil
	}
	nodes, err := c.Nodes(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	return checkRevisionSupport(local, nodes, targetNodeID, minRev, feature)
}

func checkWorktreeLifecycleSupport(local *protocol.Node, nodes []*protocol.Node, targetNodeID string) error {
	return checkRevisionSupport(local, nodes, targetNodeID, protocol.RevisionWorktreeLifecycle, "worktree promotion")
}

type leftoversArgs struct {
	sub            string // "list", "adopt", "keep", "retire"
	token          string
	repo           string
	sessionID      string
	allowModified  bool
	allowUntracked bool
	allowIgnored   bool
	deleteBranch   bool
}

func parseWorktreeLeftoversArgs(args []string) (leftoversArgs, error) {
	out := leftoversArgs{sub: "list"}
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "list", "adopt", "keep", "retire":
			out.sub = args[0]
			rest = args[1:]
		default:
			return leftoversArgs{}, fmt.Errorf("unknown leftovers subcommand %q (want list, adopt, keep, or retire)", args[0])
		}
	}
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "-allow-modified" || a == "--allow-modified":
			out.allowModified = true
		case a == "-allow-untracked" || a == "--allow-untracked":
			out.allowUntracked = true
		case a == "-allow-ignored" || a == "--allow-ignored":
			out.allowIgnored = true
		case a == "-delete-branch" || a == "--delete-branch":
			out.deleteBranch = true
		case a == "-repo" || a == "--repo":
			if i+1 >= len(rest) {
				return leftoversArgs{}, fmt.Errorf("%s requires a value", a)
			}
			i++
			out.repo = strings.TrimSpace(rest[i])
		case strings.HasPrefix(a, "-repo="):
			out.repo = strings.TrimSpace(strings.TrimPrefix(a, "-repo="))
		case strings.HasPrefix(a, "--repo="):
			out.repo = strings.TrimSpace(strings.TrimPrefix(a, "--repo="))
		case a == "-session" || a == "--session":
			if i+1 >= len(rest) {
				return leftoversArgs{}, fmt.Errorf("%s requires a value", a)
			}
			i++
			out.sessionID = strings.TrimSpace(rest[i])
		case strings.HasPrefix(a, "-session="):
			out.sessionID = strings.TrimSpace(strings.TrimPrefix(a, "-session="))
		case strings.HasPrefix(a, "--session="):
			out.sessionID = strings.TrimSpace(strings.TrimPrefix(a, "--session="))
		case strings.HasPrefix(a, "-"):
			return leftoversArgs{}, fmt.Errorf("unknown flag %q", a)
		case out.sub != "list" && out.token == "":
			out.token = strings.TrimSpace(a)
		default:
			return leftoversArgs{}, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if out.sub != "list" && out.token == "" {
		return leftoversArgs{}, fmt.Errorf("worktree leftovers %s needs a token", out.sub)
	}
	return out, nil
}

func worktreeCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	const usage = "usage: mako worktree <promote|leftovers> [args]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "promote":
		return worktreePromoteCmd(ctx, c, nodeID, args[1:], stdout, stderr)
	case "leftovers":
		return worktreeLeftoversCmd(ctx, c, nodeID, args[1:], stdout, stderr)
	default:
		return errors.New(usage)
	}
}

func worktreePromoteCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	parsed, err := parseWorktreePromoteArgs(args)
	if err != nil {
		return err
	}
	if nodeID, err = sessionNode(ctx, c, nodeID, parsed.sessionID); err != nil {
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionWorktreeLifecycle, "worktree promotion"); err != nil {
		return err
	}
	req := &protocol.PromoteToWorktree{
		NodeId:          nodeID,
		SessionId:       parsed.sessionID,
		Branch:          parsed.branch,
		Base:            parsed.base,
		KeepMainChanges: parsed.keepMain,
	}
	if parsed.setupSync {
		req.SetupAsync = new(false)
	}
	callCtx, cancel := context.WithTimeout(ctx, worktreeOpenWait)
	defer cancel()
	res, err := c.PromoteToWorktree(callCtx, req)
	if err != nil {
		return err
	}
	info := res.GetSession()
	wt := info.GetWorktree()
	fmt.Fprintf(stdout, "promoted %s -> %s (branch %s, mode %s, moved %d files)\n",
		info.GetId(), wt.GetPath(), wt.GetBranch(), res.GetMode(), res.GetMovedFiles())
	if notice := skippedHooksNotice(nodeID, wt); notice != "" {
		fmt.Fprint(stderr, notice)
	}
	for _, w := range res.GetWarnings() {
		fmt.Fprintf(stderr, "warning: %s\n", protocol.Printable(w))
	}
	return nil
}

func worktreeLeftoversCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	parsed, err := parseWorktreeLeftoversArgs(args)
	if err != nil {
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionWorktreeLeftovers, "worktree leftovers"); err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, worktreeOpenWait)
	defer cancel()

	if parsed.sub == "list" {
		res, err := c.ListWorktreeLeftovers(callCtx, &protocol.ListWorktreeLeftovers{
			NodeId:    nodeID,
			Repo:      parsed.repo,
			SessionId: parsed.sessionID,
		})
		if err != nil {
			return err
		}
		items := res.GetLeftovers()
		if len(items) == 0 {
			fmt.Fprintln(stdout, "no worktree leftovers")
			return nil
		}
		for _, it := range items {
			fmt.Fprintf(stdout, "%s\tbranch=%s\tphase=%s\tsession=%s\tpath=%s\n",
				it.GetToken(), it.GetBranch(), it.GetPhase(), it.GetSessionId(), it.GetWorktreePath())
			if r := strings.TrimSpace(it.GetOrphanReason()); r != "" {
				fmt.Fprintf(stdout, "  reason: %s\n", protocol.Printable(r))
			}
			if len(it.GetModifiedFiles()) > 0 {
				fmt.Fprintf(stdout, "  modified (%d): %s\n", len(it.GetModifiedFiles()), strings.Join(it.GetModifiedFiles(), ", "))
			}
			if len(it.GetUntrackedFiles()) > 0 {
				fmt.Fprintf(stdout, "  untracked (%d): %s\n", len(it.GetUntrackedFiles()), strings.Join(it.GetUntrackedFiles(), ", "))
			}
			if len(it.GetIgnoredFiles()) > 0 {
				fmt.Fprintf(stdout, "  ignored (%d): %s\n", len(it.GetIgnoredFiles()), strings.Join(it.GetIgnoredFiles(), ", "))
			}
			if ie := strings.TrimSpace(it.GetInspectError()); ie != "" {
				fmt.Fprintf(stdout, "  inspect error: %s\n", protocol.Printable(ie))
			}
		}
		return nil
	}

	action := parsed.sub
	if action == "adopt" {
		action = protocol.LeftoverActionResumeMove
	}
	res, err := c.ResolveWorktreeLeftover(callCtx, &protocol.ResolveWorktreeLeftover{
		NodeId:         nodeID,
		Token:          parsed.token,
		Action:         action,
		AllowModified:  parsed.allowModified,
		AllowUntracked: parsed.allowUntracked,
		AllowIgnored:   parsed.allowIgnored,
		DeleteBranch:   parsed.deleteBranch,
	})
	if err != nil {
		return err
	}
	if !res.GetResolved() {
		if len(res.GetModifiedFiles()) > 0 {
			fmt.Fprintf(stderr, "modified files (%d): %s\n", len(res.GetModifiedFiles()), strings.Join(res.GetModifiedFiles(), ", "))
		}
		if len(res.GetUntrackedFiles()) > 0 {
			fmt.Fprintf(stderr, "untracked files (%d): %s\n", len(res.GetUntrackedFiles()), strings.Join(res.GetUntrackedFiles(), ", "))
		}
		if len(res.GetIgnoredFiles()) > 0 {
			fmt.Fprintf(stderr, "ignored files (%d): %s\n", len(res.GetIgnoredFiles()), strings.Join(res.GetIgnoredFiles(), ", "))
		}
		return fmt.Errorf("%s", protocol.Printable(res.GetMessage()))
	}
	fmt.Fprintln(stdout, protocol.Printable(res.GetMessage()))
	for _, w := range res.GetWarnings() {
		fmt.Fprintf(stderr, "warning: %s\n", protocol.Printable(w))
	}
	return nil
}

func runWorktreeCmd(ctx context.Context, c *client.Client, nodeID string, args []string) error {
	return worktreeCmd(ctx, c, nodeID, args, os.Stdout, os.Stderr)
}
