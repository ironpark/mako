package appserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

// transport carries whole JSON-RPC 2.0 frames between AppServerClient and
// codex app-server; it owns framing only, never ids or dispatch.
//
// readFrame is called from the client's read loop alone, and the returned
// frame stays valid only until the next readFrame. writeFrame calls are
// serialized by the client. close may run concurrently with both and must
// make a blocked readFrame return.
type transport interface {
	readFrame() ([]byte, error)
	writeFrame(frame []byte) error
	close() error
}

// wsMaxFrameBytes bounds one message, however many WebSocket fragments it
// comes in; a longer one ends the connection. The server's 16 MiB
// x-codex-websocket-max-unfragmented-message-bytes is only where it starts to
// fragment, so what can grow without end must be asked for in pages.
const wsMaxFrameBytes = 16 << 20

// stdioMaxFrameBytes bounds one NDJSON line from `codex app-server --stdio`.
const stdioMaxFrameBytes = 8 << 20

// stdioAuthMaxFrameBytes bounds one NDJSON line during one-shot auth probes (1 MiB).
const stdioAuthMaxFrameBytes = 1 << 20

// wsTransport frames one JSON-RPC message per WebSocket text message.
type wsTransport struct{ conn *websocket.Conn }

func newWSTransport(conn *websocket.Conn) wsTransport {
	conn.SetReadLimit(wsMaxFrameBytes)
	return wsTransport{conn: conn}
}

func (t wsTransport) readFrame() ([]byte, error) {
	// ReadMessage yields only text and binary messages; gorilla answers
	// control frames itself.
	_, data, err := t.conn.ReadMessage()
	return data, err
}

func (t wsTransport) writeFrame(frame []byte) error {
	return t.conn.WriteMessage(websocket.TextMessage, frame)
}

func (t wsTransport) close() error {
	_ = t.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(200*time.Millisecond),
	)
	return t.conn.Close()
}

// ndjsonTransport frames one JSON-RPC message per newline-terminated line, as
// `codex app-server --stdio` does. A trailing "\r" is stripped and blank or
// non-JSON lines reach the client, which drops them. A line, line ending
// excluded, must be shorter than maxFrame bytes; a longer one fails the read
// with bufio.ErrTooLong, ending the connection.
type ndjsonTransport struct {
	sc      *bufio.Scanner
	w       io.Writer
	closeFn func() error
}

// newNDJSONTransport reads frames from r and writes them to w; closeFn must
// release both so that a pending read returns.
func newNDJSONTransport(r io.Reader, w io.Writer, maxFrame int, closeFn func() error) *ndjsonTransport {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64<<10, maxFrame)), maxFrame)
	return &ndjsonTransport{sc: sc, w: w, closeFn: closeFn}
}

func (t *ndjsonTransport) readFrame() ([]byte, error) {
	if t.sc.Scan() {
		return t.sc.Bytes(), nil
	}
	if err := t.sc.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func (t *ndjsonTransport) writeFrame(frame []byte) error {
	// One Write per frame keeps a line whole on the pipe.
	line := make([]byte, 0, len(frame)+1)
	line = append(append(line, frame...), '\n')
	_, err := t.w.Write(line)
	return err
}

func (t *ndjsonTransport) close() error { return t.closeFn() }

// DialAppServerUnix connects to a codex app-server listening on unix://<sockPath>.
func DialAppServerUnix(ctx context.Context, sockPath string) (*AppServerClient, error) {
	dialer := websocket.Dialer{
		NetDialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "unix", sockPath)
		},
	}
	conn, _, err := dialer.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		return nil, fmt.Errorf("dial codex app-server unix %s: %w", sockPath, err)
	}
	return newClient(newWSTransport(conn), liveNotifications), nil
}

// DialAppServerWS connects to a codex app-server listening on ws://host:port,
// sending an Authorization: Bearer header when bearerToken is non-empty.
func DialAppServerWS(ctx context.Context, wsURL, bearerToken string) (*AppServerClient, error) {
	var hdr http.Header
	if bearerToken != "" {
		hdr = http.Header{"Authorization": []string{"Bearer " + bearerToken}}
	}
	dialer := websocket.Dialer{}
	conn, _, err := dialer.DialContext(ctx, wsURL, hdr)
	if err != nil {
		return nil, fmt.Errorf("dial codex app-server ws %s: %w", wsURL, err)
	}
	return newClient(newWSTransport(conn), liveNotifications), nil
}

// spawnStdio starts argv (`codex app-server --stdio`, possibly wrapped in a
// sandbox) and returns a one-shot client speaking NDJSON over its stdin and
// stdout; it discards notifications, which one-shot callers never read. The
// process dies with ctx; Close closes stdin, kills it and reaps it.
//
// stdin and stdout are plain pipes and stderr is the null device, so os/exec
// runs no copy goroutines and Wait never waits on descendants that inherited
// one of them. Every pipe end is closed on every path.
func spawnStdio(ctx context.Context, argv []string, env map[string]string) (*AppServerClient, error) {
	return spawnStdioWithLimit(ctx, argv, env, stdioMaxFrameBytes)
}

func spawnStdioWithLimit(ctx context.Context, argv []string, env map[string]string, maxFrame int) (*AppServerClient, error) {
	if len(argv) == 0 {
		return nil, errors.New("codex app-server: empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 250 * time.Millisecond
	configureStdioCmd(cmd)
	cmd.Env = mergeProcessEnv(os.Environ(), env)
	if err := safeexec.Preflight(cmd); err != nil {
		return nil, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout = inR, outW
	safeexec.HideConsole(cmd)
	err = cmd.Start()
	// The child holds its own copies now (or never started).
	_ = inR.Close()
	_ = outW.Close()
	if err != nil {
		_ = inW.Close()
		_ = outR.Close()
		return nil, err
	}
	return newClient(newNDJSONTransport(outR, inW, maxFrame, func() error {
		_ = inW.Close()
		killStdioCmd(cmd)
		_ = cmd.Wait()
		// Unblocks the read loop even if a descendant still holds stdout.
		return outR.Close()
	}), discardNotifications), nil
}

func mergeProcessEnv(base []string, overrides map[string]string) []string {
	return agent.BuildChildEnv(base, overrides)
}
