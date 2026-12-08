package appserver

import (
	"bufio"
	"context"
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

// wsMaxFrameBytes matches the server's
// x-codex-websocket-max-unfragmented-message-bytes (16 MiB).
const wsMaxFrameBytes = 16 << 20

// stdioMaxFrameBytes bounds one NDJSON line from `codex app-server --stdio`.
const stdioMaxFrameBytes = 8 << 20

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
// non-JSON lines reach the client, which drops them.
type ndjsonTransport struct {
	sc      *bufio.Scanner
	w       io.Writer
	closeFn func() error
}

// newNDJSONTransport reads frames from r and writes them to w; closeFn must
// release both so that a pending read returns.
func newNDJSONTransport(r io.Reader, w io.Writer, closeFn func() error) *ndjsonTransport {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), stdioMaxFrameBytes)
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
	return newClient(newWSTransport(conn)), nil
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
	return newClient(newWSTransport(conn)), nil
}

// spawnStdio starts argv (`codex app-server --stdio`, possibly wrapped in a
// sandbox) and returns a client speaking NDJSON over its stdin and stdout.
// The process dies with ctx; Close closes stdin, kills it and reaps it.
func spawnStdio(ctx context.Context, argv []string, env map[string]string) (*AppServerClient, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = mergeProcessEnv(os.Environ(), env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := safeexec.Start(cmd); err != nil {
		return nil, err
	}
	return newClient(newNDJSONTransport(stdout, stdin, func() error {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return nil
	})), nil
}

func mergeProcessEnv(base []string, overrides map[string]string) []string {
	return agent.BuildChildEnv(base, overrides)
}
