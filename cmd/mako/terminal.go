package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// exitCodeError carries a child session's non-zero exit code back to main()
// without printing an extra error banner.
type exitCodeError struct {
	code int
}

func (e *exitCodeError) Error() string {
	return fmt.Sprintf("session exited with status %d", e.code)
}

func exitCodeForProcess(code int) int {
	if code < 0 {
		return 1
	}
	return code
}

// parseFlagsBeforeDashDash parses flags interleaved with positional arguments
// before the first "--" separator, preserving every argument after "--" verbatim.
func parseFlagsBeforeDashDash(fs *flag.FlagSet, args []string) ([]string, error) {
	before := args
	var after []string
	for i, a := range args {
		if a == "--" {
			before = args[:i]
			after = args[i+1:]
			break
		}
	}
	pos, err := parseInterleaved(fs, before)
	if err != nil {
		return nil, err
	}
	return append(pos, after...), nil
}

func sendCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdin io.Reader, stderr io.Writer) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	enter := fs.Bool("enter", false, "press Enter after sending text")
	raw := fs.Bool("raw", false, "write text directly to the PTY without bracketed paste or agent hooks")
	fromStdin := fs.Bool("stdin", false, "read text to send from standard input")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("send needs a session ID")
	}
	sessionID := pos[0]
	textArgs := pos[1:]

	var text string
	if *fromStdin {
		if len(textArgs) > 0 {
			return errors.New("send -stdin takes no text arguments")
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
		text = string(data)
	} else {
		text = strings.Join(textArgs, " ")
	}
	if text == "" && !*enter {
		return errors.New("send needs text, -stdin, or -enter")
	}

	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	req := &protocol.Send{
		NodeId:    nodeID,
		SessionId: sessionID,
		Text:      text,
		Raw:       *raw,
	}
	if *enter {
		req.KeyNames = []string{"Enter"}
	}
	_, err = c.Send(ctx, req)
	return err
}

func sendKeyCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("send-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	delay := fs.Duration("delay", 0, "delay between consecutive key presses")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if *delay < 0 {
		return errors.New("send-key -delay must be non-negative")
	}
	if len(pos) < 2 {
		return errors.New("send-key needs a session ID and at least one key name")
	}
	sessionID := pos[0]
	keys := pos[1:]

	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	if *delay == 0 || len(keys) == 1 {
		_, err = c.Send(ctx, &protocol.Send{
			NodeId:    nodeID,
			SessionId: sessionID,
			KeyNames:  keys,
			Raw:       true,
		})
		return err
	}
	for i, key := range keys {
		if i > 0 {
			select {
			case <-time.After(*delay):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if _, err := c.Send(ctx, &protocol.Send{
			NodeId:    nodeID,
			SessionId: sessionID,
			KeyNames:  []string{key},
			Raw:       true,
		}); err != nil {
			return err
		}
	}
	return nil
}

func normalizeCLICaptureFormat(format string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", protocol.CaptureFormatText, "plain":
		return protocol.CaptureFormatText, nil
	case protocol.CaptureFormatHTML:
		return protocol.CaptureFormatHTML, nil
	case protocol.CaptureFormatVT, "ansi":
		return protocol.CaptureFormatVT, nil
	default:
		return "", fmt.Errorf("unsupported capture format %q (use text, html, or vt)", format)
	}
}

func captureCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("capture", flag.ContinueOnError)
	fs.SetOutput(stderr)
	formatFlag := fs.String("format", protocol.CaptureFormatText, "output format: text, html, or vt")
	screenOnly := fs.Bool("screen", false, "capture only the visible screen without scrollback")
	unwrap := fs.Bool("unwrap", false, "join soft-wrapped terminal rows into logical lines")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("capture needs a session ID")
	}
	format, err := normalizeCLICaptureFormat(*formatFlag)
	if err != nil {
		return err
	}
	sessionID := pos[0]
	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	res, err := c.Capture(ctx, &protocol.CaptureSession{
		NodeId:     nodeID,
		SessionId:  sessionID,
		Format:     format,
		ScreenOnly: *screenOnly,
		Unwrap:     *unwrap,
	})
	if err != nil {
		return err
	}
	out := res.GetText()
	if _, err := io.WriteString(stdout, out); err != nil {
		return err
	}
	if format == protocol.CaptureFormatText && out != "" && !strings.HasSuffix(out, "\n") {
		_, err = io.WriteString(stdout, "\n")
		return err
	}
	return nil
}

func waitCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Duration("timeout", 0, "maximum time to wait before timing out")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if *timeout < 0 {
		return errors.New("wait -timeout must be non-negative")
	}
	if len(pos) != 1 {
		return errors.New("wait needs a session ID")
	}
	sessionID := pos[0]
	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	waitCtx := ctx
	if *timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	code, err := waitSession(waitCtx, c, nodeID, sessionID)
	if err != nil {
		return err
	}
	if code != 0 {
		return &exitCodeError{code: exitCodeForProcess(code)}
	}
	return nil
}

// waitSession blocks until sessionID on nodeID exits or stops and returns its
// exit code. It uses daemon watch notifications so fast exits are not missed.
func waitSession(ctx context.Context, c *client.Client, nodeID, sessionID string) (int, error) {
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		done     bool
		exitCode int
		waitErr  error
	)

	check := func() {
		if done {
			return
		}
		sessions, err := c.Sessions(watchCtx)
		if err != nil {
			if watchCtx.Err() != nil {
				return
			}
			waitErr = err
			done = true
			cancel()
			return
		}
		var matched *protocol.SessionInfo
		for _, s := range sessions {
			if s.GetId() != sessionID {
				continue
			}
			if nodeID != "" && s.GetNodeId() != nodeID {
				continue
			}
			matched = s
			break
		}
		if matched == nil {
			waitErr = fmt.Errorf("session %q was removed before exiting", sessionID)
			done = true
			cancel()
			return
		}
		switch matched.GetState() {
		case protocol.StateExited, protocol.StateStopped:
			if matched.ExitCode != nil {
				exitCode = int(matched.GetExitCode())
			}
			done = true
			cancel()
		}
	}

	err := c.Watch(watchCtx, func(ch *protocol.Changed) {
		if ch.GetSessions() {
			check()
		}
	})
	if done {
		return exitCode, waitErr
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 0, fmt.Errorf("timed out waiting for session %q", sessionID)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return 0, err
}
