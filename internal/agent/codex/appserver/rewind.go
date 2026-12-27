package appserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/ironpark/ggrep/regexp"
)

// RewindThreadOptions configures a non-destructive Codex conversation fork
// immediately before UserTurnIndex (0-based).
type RewindThreadOptions struct {
	ThreadID        string
	UserTurnIndex   int
	ServerUserAgent string
	Cwd             string
	Model           string
	ApprovalPolicy  string
	Sandbox         string
	ServerArgs      []string
}

// RewindThreadResult describes the forked thread created by RewindThread.
type RewindThreadResult struct {
	ThreadID  string
	Path      string
	ZeroTurns bool
}

// check validates opts and reports whether the rewind targets turn 0, which
// needs no server round trip: the caller starts a fresh conversation.
func (o RewindThreadOptions) check() (zeroTurns bool, err error) {
	if o.ThreadID == "" {
		return false, errors.New("codex rewind: missing thread id")
	}
	if o.UserTurnIndex < 0 {
		return false, fmt.Errorf("codex rewind: invalid turn index %d", o.UserTurnIndex)
	}
	return o.UserTurnIndex == 0, nil
}

var codexSemverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// codexVersionAtLeast reports whether a codex userAgent string contains a
// semantic version >= (major, minor, patch).
func codexVersionAtLeast(userAgent string, major, minor, patch int) bool {
	m := codexSemverRe.FindStringSubmatch(userAgent)
	if len(m) != 4 {
		return false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if maj != major {
		return maj > major
	}
	if min != minor {
		return min > minor
	}
	return pat >= patch
}

// RewindThread forks an existing Codex thread just before UserTurnIndex. On
// Codex >=0.156 (by opts.ServerUserAgent) or paginated history threads it uses
// `thread/fork` with `beforeTurnId`; on legacy threads it uses `thread/fork`
// followed by `thread/rollback`. Each path falls back to the other when the
// server rejects it.
func (c *AppServerClient) RewindThread(ctx context.Context, opts RewindThreadOptions) (RewindThreadResult, error) {
	if zero, err := opts.check(); err != nil || zero {
		return RewindThreadResult{ZeroTurns: zero}, err
	}
	return c.rewindThread(ctx, opts)
}

func (c *AppServerClient) rewindThread(ctx context.Context, opts RewindThreadOptions) (RewindThreadResult, error) {
	readRes, err := c.ThreadRead(ctx, opts.ThreadID, false)
	if err != nil {
		return RewindThreadResult{}, fmt.Errorf("codex rewind: thread/read: %w", err)
	}
	turns, err := c.ThreadTurns(ctx, opts.ThreadID)
	if err != nil {
		return RewindThreadResult{}, fmt.Errorf("codex rewind: list turns: %w", err)
	}
	if opts.UserTurnIndex >= len(turns) {
		return RewindThreadResult{}, fmt.Errorf("codex rewind: turn index %d out of range (%d turns)", opts.UserTurnIndex, len(turns))
	}
	targetTurnID := turns[opts.UserTurnIndex].ID
	numTurns := len(turns) - opts.UserTurnIndex

	baseFork := ThreadForkParams{
		ThreadID:               opts.ThreadID,
		Cwd:                    opts.Cwd,
		Model:                  opts.Model,
		ApprovalPolicy:         opts.ApprovalPolicy,
		Sandbox:                opts.Sandbox,
		ExcludeTurns:           true,
		PersistExtendedHistory: true,
	}
	beforeTurn := baseFork
	beforeTurn.BeforeTurnID = targetTurnID

	preferBeforeTurn := readRes.Thread.HistoryMode == "paginated" || codexVersionAtLeast(opts.ServerUserAgent, 0, 156, 0)
	if preferBeforeTurn && targetTurnID != "" {
		forked, err := c.ThreadFork(ctx, beforeTurn)
		if err == nil {
			if forked.Thread.ID == "" {
				return RewindThreadResult{}, errors.New("codex rewind: thread/fork returned empty thread id")
			}
			return RewindThreadResult{ThreadID: forked.Thread.ID, Path: forked.Thread.Path}, nil
		}
		if !IsInvalidRequest(err) {
			return RewindThreadResult{}, fmt.Errorf("codex rewind: thread/fork: %w", err)
		}
		// Fall through to legacy fork + rollback if server rejected beforeTurnId.
	}

	forked, err := c.ThreadFork(ctx, baseFork)
	if err != nil {
		return RewindThreadResult{}, fmt.Errorf("codex rewind: thread/fork: %w", err)
	}
	if forked.Thread.ID == "" {
		return RewindThreadResult{}, errors.New("codex rewind: thread/fork returned empty thread id")
	}
	rolled, err := c.ThreadRollback(ctx, forked.Thread.ID, numTurns)
	if err != nil {
		// If Codex 0.156+ dropped thread/rollback despite an unrecognized User-Agent,
		// retry via beforeTurnId.
		if IsMethodNotFound(err) && targetTurnID != "" {
			fork2, err2 := c.ThreadFork(ctx, beforeTurn)
			if err2 == nil && fork2.Thread.ID != "" {
				return RewindThreadResult{ThreadID: fork2.Thread.ID, Path: fork2.Thread.Path}, nil
			}
			if err2 == nil {
				err2 = errors.New("returned empty thread id")
			}
			// Keep the retry's error too: an uncertain retry may have
			// created a fork, and callers must be able to see that.
			return RewindThreadResult{}, fmt.Errorf("codex rewind: thread/rollback: %w; retry thread/fork with beforeTurnId: %w", err, err2)
		}
		return RewindThreadResult{}, fmt.Errorf("codex rewind: thread/rollback: %w", err)
	}
	return RewindThreadResult{
		ThreadID: cmp.Or(rolled.Thread.ID, forked.Thread.ID),
		Path:     cmp.Or(rolled.Thread.Path, forked.Thread.Path),
	}, nil
}

// RewindThreadStdio runs a short-lived `codex app-server --stdio` subprocess to
// rewind a thread when no live per-session app-server bridge is attached. The
// server's own User-Agent stands in when opts.ServerUserAgent is empty.
// wrap, when not nil, gives the command that runs it, in a sandbox say.
func RewindThreadStdio(ctx context.Context, program string, env map[string]string, opts RewindThreadOptions, wrap func([]string) ([]string, error)) (RewindThreadResult, error) {
	if zero, err := opts.check(); err != nil || zero {
		return RewindThreadResult{ZeroTurns: zero}, err
	}
	if program == "" {
		return RewindThreadResult{}, errors.New("codex rewind: empty program")
	}
	argv, err := BuildServerArgv(RemoteLaunchSplit{
		Program:    program,
		ServerArgs: opts.ServerArgs,
	}, "", nil, false)
	if err != nil {
		return RewindThreadResult{}, err
	}
	if wrap != nil {
		if argv, err = wrap(argv); err != nil {
			return RewindThreadResult{}, err
		}
	}
	return RewindThreadCommand(ctx, argv, env, opts)
}

// RewindThreadCommand runs a pre-built (and sandbox-wrapped when confined)
// `codex app-server --stdio` argv constructed by the daemon's single
// buildCodexServerCommand gate (Invariant I9, #184-5).
func RewindThreadCommand(ctx context.Context, argv []string, env map[string]string, opts RewindThreadOptions) (RewindThreadResult, error) {
	if zero, err := opts.check(); err != nil || zero {
		return RewindThreadResult{ZeroTurns: zero}, err
	}
	c, err := spawnStdio(ctx, argv, env)
	if err != nil {
		return RewindThreadResult{}, err
	}
	defer c.Close()
	return rewindThreadOneShot(ctx, c, opts)
}

// rewindThreadOneShot handshakes a fresh client as Codex's non-originating
// daemon identity and rewinds on it.
func rewindThreadOneShot(ctx context.Context, c *AppServerClient, opts RewindThreadOptions) (RewindThreadResult, error) {
	initRes, err := c.Initialize(ctx, NonOriginatingClientName, "", true)
	if err != nil {
		return RewindThreadResult{}, fmt.Errorf("codex rewind: initialize: %w", err)
	}
	opts.ServerUserAgent = cmp.Or(opts.ServerUserAgent, initRes.UserAgent)
	return c.rewindThread(ctx, opts)
}
