package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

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
