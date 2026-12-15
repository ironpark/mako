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

// maxSendStdinBytes caps `mako send -stdin` well below protocol.MaxFrameSize
// so piped input cannot trigger unbounded memory growth or frame overflows.
const maxSendStdinBytes = 4 << 20

// exitCodeError carries a non-zero exit code back to main(). When msg is empty
// (such as a child session's non-zero exit), main exits quietly with code; when
// msg is non-empty (such as a wait timeout with code 124), main prints msg to
// stderr before exiting.
type exitCodeError struct {
	code     int
	msg      string
	quietErr string
}

func (e *exitCodeError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	if e.quietErr != "" {
		return e.quietErr
	}
	return fmt.Sprintf("session exited with status %d", e.code)
}

func exitCodeForProcess(code int) int {
	if code < 0 || code > 255 {
		return 1
	}
	return code
}

func waitTimeoutError(sessionID string) error {
	return &exitCodeError{
		code: 124,
		msg:  fmt.Sprintf("timed out waiting for session %q", sessionID),
	}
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

func buildSendRequest(args []string, stdin io.Reader, stderr io.Writer) (*protocol.Send, error) {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	enter := fs.Bool("enter", false, "press Enter after sending text")
	raw := fs.Bool("raw", false, "write text directly to the PTY without bracketed paste or agent hooks")
	fromStdin := fs.Bool("stdin", false, "read text to send from standard input")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return nil, err
	}
	if len(pos) < 1 {
		return nil, usageErrorf("send needs a session ID")
	}
	sessionID := pos[0]
	textArgs := pos[1:]

	var text string
	if *fromStdin {
		if len(textArgs) > 0 {
			return nil, usageErrorf("send -stdin takes no text arguments")
		}
		data, err := io.ReadAll(io.LimitReader(stdin, maxSendStdinBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > maxSendStdinBytes {
			return nil, fmt.Errorf("stdin input exceeds maximum send size (%d bytes)", maxSendStdinBytes)
		}
		text = string(data)
	} else {
		text = strings.Join(textArgs, " ")
	}
	if text == "" && !*enter {
		return nil, usageErrorf("send needs text, -stdin, or -enter")
	}

	req := &protocol.Send{
		SessionId: sessionID,
		Text:      text,
		Raw:       *raw,
	}
	if *enter {
		if *raw {
			req.KeyNames = []string{"Enter"}
		} else {
			req.Keys = []byte("\r")
		}
	}
	return req, nil
}

func sendCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdin io.Reader, stderr io.Writer) error {
	req, err := buildSendRequest(args, stdin, stderr)
	if err != nil {
		return err
	}
	if nodeID, err = sessionNode(ctx, c, nodeID, req.GetSessionId()); err != nil {
		return err
	}
	if req.GetRaw() {
		if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionTerminalIO, "send --raw"); err != nil {
			return err
		}
	}
	req.NodeId = nodeID
	_, err = c.Send(ctx, req)
	return err
}

func sendKeyCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("send-key", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	delay := fs.Duration("delay", 0, "delay between consecutive key presses")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if *delay < 0 {
		return usageErrorf("send-key -delay must be non-negative")
	}
	if len(pos) < 2 {
		return usageErrorf("send-key needs a session ID and at least one key name")
	}
	sessionID := pos[0]
	keys := pos[1:]

	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionTerminalIO, "send-key"); err != nil {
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
	configureSubcommandFlagSet(fs, args, stderr)
	formatFlag := fs.String("format", protocol.CaptureFormatText, "output format: text, html, or vt")
	screenOnly := fs.Bool("screen", false, "capture only the visible screen without scrollback")
	unwrap := fs.Bool("unwrap", false, "join soft-wrapped terminal rows into logical lines")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErrorf("capture needs a session ID")
	}
	format, err := normalizeCLICaptureFormat(*formatFlag)
	if err != nil {
		return err
	}
	sessionID := pos[0]
	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionTerminalIO, "capture"); err != nil {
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
	configureSubcommandFlagSet(fs, args, stderr)
	timeout := fs.Duration("timeout", 0, "maximum time to wait before timing out")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if *timeout < 0 {
		return usageErrorf("wait -timeout must be non-negative")
	}
	if len(pos) != 1 {
		return usageErrorf("wait needs a session ID")
	}
	sessionID := pos[0]
	waitCtx := ctx
	if *timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	if nodeID, err = sessionNode(waitCtx, c, nodeID, sessionID); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return waitTimeoutError(sessionID)
		}
		return err
	}
	if err := ensureRevisionSupport(waitCtx, c, nodeID, protocol.RevisionTerminalIO, "wait"); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return waitTimeoutError(sessionID)
		}
		return err
	}
	return waitExit(waitCtx, c, nodeID, sessionID, 0)
}

// waitExit blocks until sessionID on nodeID exits via the daemon's WaitSession
// RPC. When timeout > 0, it derives a deadline from ctx. A wait timeout returns
// exitCodeError(124) with a diagnostic message; a non-zero child exit returns a
// quiet exitCodeError carrying the clamped exit code.
func waitExit(ctx context.Context, c *client.Client, nodeID, sessionID string, timeout time.Duration) error {
	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	exited, err := c.WaitSession(waitCtx, &protocol.WaitSession{
		NodeId:    nodeID,
		SessionId: sessionID,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return waitTimeoutError(sessionID)
		}
		return err
	}
	if code := int(exited.GetExitCode()); code != 0 {
		return &exitCodeError{code: exitCodeForProcess(code)}
	}
	return nil
}
