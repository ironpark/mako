package helper

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

func shortSockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako-helper-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func writeTestAgentToken(t *testing.T, runDir, session, token string) {
	t.Helper()
	path := agentcli.AgentTokenFile(runDir, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunAgentMCP_ReconnectReplayAndInFlightError(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentsSock)
	sessionID := "sess-mcp-1"
	writeTestAgentToken(t, runDir, sessionID, "tok-1")
	t.Setenv("MAKO_SESSION", sessionID)
	t.Setenv(agentcli.AgentMCPTokenEnv, "")

	ln1, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	type connRecord struct {
		hello  agentcli.AgentMCPHello
		msgs   []string
		conn   net.Conn
		closed chan struct{}
	}

	var mu sync.Mutex
	var conns []*connRecord

	serveConn := func(conn net.Conn, initResult string, dropOnMethod string, afterDrop func()) {
		rec := &connRecord{conn: conn, closed: make(chan struct{})}
		br := bufio.NewReader(conn)
		helloLine, err := br.ReadBytes('\n')
		if err != nil {
			_ = conn.Close()
			close(rec.closed)
			return
		}
		_ = json.Unmarshal(helloLine, &rec.hello)

		mu.Lock()
		conns = append(conns, rec)
		mu.Unlock()

		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				close(rec.closed)
				return
			}
			msg := strings.TrimSpace(string(line))
			if msg == "" {
				continue
			}
			mu.Lock()
			rec.msgs = append(rec.msgs, msg)
			mu.Unlock()

			var env mcpEnvelope
			_ = json.Unmarshal([]byte(msg), &env)
			switch env.Method {
			case "initialize":
				_, _ = writeLine(conn, []byte(`{"jsonrpc":"2.0","id":`+string(env.ID)+`,"result":`+initResult+`}`))
			case dropOnMethod:
				// Leave the request in-flight and simulate daemon restart by closing socket & listener.
				_ = conn.Close()
				close(rec.closed)
				if afterDrop != nil {
					afterDrop()
				}
				return
			case "tools/call":
				_, _ = writeLine(conn, []byte(`{"jsonrpc":"2.0","id":`+string(env.ID)+`,"result":{"content":[{"type":"text","text":"ok-after-restart"}]}}`))
			}
		}
	}

	server2Ready := make(chan struct{})
	go func() {
		conn1, err := ln1.Accept()
		if err != nil {
			return
		}
		serveConn(conn1, `{"serverInfo":{"name":"daemon-1"}}`, "tools/call", func() {
			_ = ln1.Close()
			_ = os.Remove(sock)

			// Simulate brief daemon downtime before starting server 2 with a rotated token.
			time.Sleep(80 * time.Millisecond)
			writeTestAgentToken(t, runDir, sessionID, "tok-2")
			ln2, err := net.Listen("unix", sock)
			if err != nil {
				t.Errorf("listen server 2: %v", err)
				return
			}
			defer ln2.Close()
			close(server2Ready)
			conn2, err := ln2.Accept()
			if err != nil {
				return
			}
			serveConn(conn2, `{"serverInfo":{"name":"daemon-2"}}`, "", nil)
		})
	}()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	proxyErr := make(chan error, 1)
	go func() {
		proxyErr <- runAgentMCPWithPolicy([]string{sock}, stdinR, stdoutW, mcpProxyPolicy{
			initialBackoff: 30 * time.Millisecond,
			maxBackoff:     100 * time.Millisecond,
			dialTimeout:    time.Second,
		})
		_ = stdoutW.Close()
	}()

	outScanner := bufio.NewScanner(stdoutR)
	readOutLine := func() string {
		t.Helper()
		ch := make(chan string, 1)
		go func() {
			if outScanner.Scan() {
				ch <- outScanner.Text()
			} else {
				ch <- ""
			}
		}()
		select {
		case s := <-ch:
			if s == "" {
				t.Fatalf("unexpected stdout EOF (err=%v)", outScanner.Err())
			}
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stdout line")
			return ""
		}
	}

	// 1. Send initialize & notifications/initialized.
	_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`+"\n")
	initResp := readOutLine()
	if !strings.Contains(initResp, `"daemon-1"`) {
		t.Fatalf("unexpected initialize response: %s", initResp)
	}
	_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")

	// 2. Send an in-flight tools/call that triggers server 1 crash.
	_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents"}}`+"\n")

	// Expect immediate -32000 error for id=2.
	errResp := readOutLine()
	var parsedErr mcpErrorResponse
	if err := json.Unmarshal([]byte(errResp), &parsedErr); err != nil {
		t.Fatalf("unmarshal -32000 response %q: %v", errResp, err)
	}
	if string(parsedErr.ID) != "2" || parsedErr.Error.Code != -32000 || !strings.Contains(parsedErr.Error.Message, "mako daemon restarted") {
		t.Fatalf("unexpected -32000 response: %+v", parsedErr)
	}

	// Wait for server 2 to start, then expect synthetic list_changed (and NO duplicate initialize response!).
	<-server2Ready
	listChanged := readOutLine()
	if listChanged != mcpToolsListChangedNotification {
		t.Fatalf("expected %s, got %s", mcpToolsListChangedNotification, listChanged)
	}

	// 3. Send a new tools/call on the reconnected server 2.
	_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_agents"}}`+"\n")
	callResp := readOutLine()
	if !strings.Contains(callResp, `"id":3`) || !strings.Contains(callResp, "ok-after-restart") {
		t.Fatalf("unexpected post-reconnect response: %s", callResp)
	}

	// Close stdin to terminate proxy cleanly.
	_ = stdinW.Close()
	if err := <-proxyErr; err != nil {
		t.Fatalf("RunAgentMCP returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(conns) != 2 {
		t.Fatalf("expected 2 server connections, got %d", len(conns))
	}
	if conns[0].hello.Token != "tok-1" || conns[1].hello.Token != "tok-2" {
		t.Fatalf("expected token refresh across reconnect: conn1=%q conn2=%q", conns[0].hello.Token, conns[1].hello.Token)
	}
	if len(conns[1].msgs) < 3 {
		t.Fatalf("expected initialize + notifications/initialized + tools/call on conn2, got %v", conns[1].msgs)
	}
	if !strings.Contains(conns[1].msgs[0], `"method":"initialize"`) {
		t.Fatalf("conn2 first message = %q, want initialize", conns[1].msgs[0])
	}
	if !strings.Contains(conns[1].msgs[1], `"method":"notifications/initialized"`) {
		t.Fatalf("conn2 second message = %q, want notifications/initialized", conns[1].msgs[1])
	}
	if !strings.Contains(conns[1].msgs[2], `"id":3`) {
		t.Fatalf("conn2 third message = %q, want id=3", conns[1].msgs[2])
	}
}
