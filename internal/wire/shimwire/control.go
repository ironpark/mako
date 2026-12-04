package shimwire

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
	"sync/atomic"
	"time"
)

func init() {
	CloseAllInDirFunc = closeAllInDir
}

// DialAndAuth connects to addr, authenticates with (token, sessionID, runID),
// and reads the initial FrameHello response. The caller owns the returned
// net.Conn on success.
func DialAndAuth(ctx context.Context, addr, token, sessionID, runID string) (net.Conn, HelloPayload, error) {
	conn, err := Dial(ctx, addr)
	if err != nil {
		return nil, HelloPayload{}, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	auth := AuthPayload{
		ProtoVersion: ProtoVersion,
		Token:        token,
		SessionID:    sessionID,
		RunID:        runID,
		DaemonPID:    os.Getpid(),
	}
	if err := WriteJSONFrame(conn, FrameAuth, auth); err != nil {
		_ = conn.Close()
		return nil, HelloPayload{}, err
	}
	frame, err := ReadFrame(conn)
	if err != nil {
		_ = conn.Close()
		return nil, HelloPayload{}, err
	}
	if frame.Type != FrameHello {
		_ = conn.Close()
		return nil, HelloPayload{}, fmt.Errorf("shimwire: expected FrameHello (0x%02x), got 0x%02x", uint8(FrameHello), uint8(frame.Type))
	}
	var hello HelloPayload
	if err := json.Unmarshal(frame.Payload, &hello); err != nil {
		_ = conn.Close()
		return nil, HelloPayload{}, fmt.Errorf("shimwire: decode FrameHello: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, hello, nil
}

func closeAllInDir(ctx context.Context, runDir string, grace time.Duration) (int, error) {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	cleanRun := filepath.Clean(runDir)
	paths, err := filepath.Glob(filepath.Join(cleanRun, "shims", "*.json"))
	if err != nil {
		return 0, err
	}
	if len(paths) == 0 {
		return 0, nil
	}

	var (
		wg     sync.WaitGroup
		closed atomic.Int64
		mu     sync.Mutex
		errs   []error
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
			didClose, cerr := closeOneShim(ctx, addr, meta, grace)
			if didClose {
				closed.Add(1)
			}
			if cerr != nil {
				mu.Lock()
				errs = append(errs, cerr)
				mu.Unlock()
			}
		}(meta, addr)
	}
	wg.Wait()
	return int(closed.Load()), errors.Join(errs...)
}

func closeOneShim(ctx context.Context, addr string, meta Metadata, grace time.Duration) (bool, error) {
	dialCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		dialCtx, cancel = context.WithTimeout(ctx, max(grace+5*time.Second, 5*time.Second))
		defer cancel()
	}

	conn, hello, err := DialAndAuth(dialCtx, addr, meta.Token, meta.SessionID, meta.RunID)
	if err != nil {
		// Dead/stale shim socket or exited shim whose socket is already gone.
		return false, nil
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

	// Wait cleanly for the shim to finish cleanup and close the connection.
	for {
		if _, err := ReadFrame(conn); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) {
				return true, nil
			}
			return true, nil
		}
	}
}
