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

func worktreeCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "promote" {
		return fmt.Errorf("usage: mako worktree promote <session-id> [-branch <name>] [-base <branch>] [-keep-main] [-setup-sync]")
	}
	parsed, err := parseWorktreePromoteArgs(args[1:])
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

func runWorktreeCmd(ctx context.Context, c *client.Client, nodeID string, args []string) error {
	return worktreeCmd(ctx, c, nodeID, args, os.Stdout, os.Stderr)
}
