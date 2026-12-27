package corewire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

func init() {
	CloseAllInDirFunc = closeAllInDir
}

type dialError struct{ err error }

func (e dialError) Error() string { return e.err.Error() }
func (e dialError) Unwrap() error { return e.err }

// DialAndAuth connects to addr, authenticates with (token, sessionID, runID),
// and reads the initial FrameHello response. The caller owns the returned
// net.Conn on success.
func DialAndAuth(ctx context.Context, addr, token, sessionID, runID string) (net.Conn, HelloPayload, error) {
	conn, err := Dial(ctx, addr)
	if err != nil {
		return nil, HelloPayload{}, dialError{err: err}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	auth := AuthPayload{
		ProtoVersion: ProtoVersion,
		Token:        token,
		SessionID:    sessionID,
		RunID:        runID,
		DaemonPID:    os.Getpid(),
		LongMessages: true,
	}
	if err := WriteJSONFrame(conn, FrameAuth, auth); err != nil {
		stopped := stopCancel()
		_ = conn.Close()
		if !stopped && ctx.Err() != nil {
			return nil, HelloPayload{}, ctx.Err()
		}
		return nil, HelloPayload{}, err
	}
	frame, err := ReadFrame(conn)
	stopped := stopCancel()
	if !stopped {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, HelloPayload{}, ctx.Err()
		}
		return nil, HelloPayload{}, err
	}
	if err != nil {
		_ = conn.Close()
		return nil, HelloPayload{}, err
	}
	if frame.Type != FrameHello {
		_ = conn.Close()
		return nil, HelloPayload{}, fmt.Errorf("corewire: expected FrameHello (0x%02x), got 0x%02x", uint8(FrameHello), uint8(frame.Type))
	}
	var hello HelloPayload
	if err := json.Unmarshal(frame.Payload, &hello); err != nil {
		_ = conn.Close()
		return nil, HelloPayload{}, fmt.Errorf("corewire: decode FrameHello: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, hello, nil
}

func closeAllInDir(ctx context.Context, runDir string, grace time.Duration) (int, error) {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	cleanRun := filepath.Clean(runDir)
	paths, err := filepath.Glob(filepath.Join(cleanRun, "cores", "*.json"))
	if err != nil {
		return 0, err
	}
	if len(paths) == 0 {
		return 0, nil
	}

	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		closedSessions = make(map[string]struct{})
		errs           []error
	)
	for _, metaPath := range paths {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta Metadata
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		key, err := FileKey(meta.SessionID, meta.RunID)
		if err != nil || key+".json" != filepath.Base(metaPath) {
			continue
		}
		addr, err := SocketAddr(cleanRun, meta.SessionID, meta.RunID)
		if err != nil {
			continue
		}

		wg.Add(1)
		go func(meta Metadata, addr string) {
			defer wg.Done()
			didClose, cerr := closeOneCore(ctx, addr, meta, grace)
			mu.Lock()
			if didClose {
				closedSessions[meta.SessionID] = struct{}{}
			}
			if cerr != nil {
				errs = append(errs, cerr)
			}
			mu.Unlock()
		}(meta, addr)
	}
	wg.Wait()
	return len(closedSessions), errors.Join(errs...)
}

// IsMissingEndpoint reports whether err indicates a core socket/pipe does not
// exist or is no longer accepting connections (not an auth, protocol, or timeout error).
func IsMissingEndpoint(err error) bool {
	if _, ok := errors.AsType[dialError](err); !ok {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return false
	}
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// CloseOneCore authenticates with and closes (or reaps if exited) a single
// mako-core process described by meta under runDir.
func CloseOneCore(ctx context.Context, runDir string, meta Metadata, grace time.Duration) (bool, error) {
	addr, err := SocketAddr(filepath.Clean(runDir), meta.SessionID, meta.RunID)
	if err != nil {
		return false, err
	}
	return closeOneCore(ctx, addr, meta, grace)
}

func closeOneCore(ctx context.Context, addr string, meta Metadata, grace time.Duration) (bool, error) {
	dialCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		dialCtx, cancel = context.WithTimeout(ctx, max(grace+5*time.Second, 5*time.Second))
		defer cancel()
	}

	conn, hello, err := DialAndAuth(dialCtx, addr, meta.Token, meta.SessionID, meta.RunID)
	if err != nil {
		if IsMissingEndpoint(err) {
			// Dead/stale core socket or exited core whose socket is already gone.
			return false, nil
		}
		return false, err
	}
	defer conn.Close()

	if dl, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	if meta.Exited || hello.Exited {
		if err := WriteFrame(conn, FrameReap, 0, []byte("{}")); err != nil {
			return false, err
		}
	} else {
		if err := WriteJSONFrame(conn, FrameClose, ClosePayload{GraceMS: grace.Milliseconds()}); err != nil {
			return false, err
		}
	}

	// Wait cleanly for the core to finish cleanup and close the connection.
	for {
		if _, err := ReadFrame(conn); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
				return true, nil
			}
			return false, err
		}
	}
}
