package helper

import (
	"bytes"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

func TestRunAgentMsg_WaitReconnectPreservesAfterID(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	sessionID := "sess-msg-wait"
	writeTestAgentToken(t, runDir, sessionID, "msg-tok-1")
	t.Setenv("AGENT_MAKO_SESSION", sessionID)
	t.Setenv(agentcli.AgentMCPTokenEnv, "")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var reqs []agentcli.Request

	go func() {
		for i := 0; i < 2; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req agentcli.Request
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				_ = conn.Close()
				return
			}
			mu.Lock()
			reqs = append(reqs, req)
			mu.Unlock()
			if i == 0 {
				// Simulate daemon restart / EOF mid-wait.
				_ = conn.Close()
				continue
			}
			_ = json.NewEncoder(conn).Encode(agentcli.Response{
				OK:     true,
				Reason: "message",
				Messages: []agentcli.Message{
					{ID: 43, From: "peer-1", To: sessionID, Text: "hello after eof"},
				},
				NextAfterID: 43,
			})
			_ = conn.Close()
		}
	}()

	var stdout, stderr bytes.Buffer
	code := RunAgentMsg([]string{sock, "wait", "--after", "42", "--timeout", "10"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("RunAgentMsg exit=%d stderr=%s", code, stderr.String())
	}

	var resp agentcli.Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if !resp.OK || resp.NextAfterID != 43 || len(resp.Messages) != 1 || resp.Messages[0].Text != "hello after eof" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 wait requests, got %d", len(reqs))
	}
	if reqs[0].AfterID != 42 || reqs[1].AfterID != 42 {
		t.Fatalf("AfterID not preserved across reconnect: req1=%d req2=%d", reqs[0].AfterID, reqs[1].AfterID)
	}
}

func TestRunAgentMsg_SendRetriesDialOnlyNotAfterWrite(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	sessionID := "sess-msg-send"
	writeTestAgentToken(t, runDir, sessionID, "msg-tok-send")
	t.Setenv("AGENT_MAKO_SESSION", sessionID)
	t.Setenv(agentcli.AgentMCPTokenEnv, "")

	var mu sync.Mutex
	var receivedCount int

	// Server starts slightly later (tests Dial retry), receives one send, and drops without replying.
	// Send MUST NOT retry after sending the request.
	go func() {
		time.Sleep(80 * time.Millisecond)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			return
		}
		defer ln.Close()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req agentcli.Request
			if err := json.NewDecoder(conn).Decode(&req); err == nil {
				mu.Lock()
				receivedCount++
				mu.Unlock()
			}
			_ = conn.Close()
		}
	}()

	var stdout, stderr bytes.Buffer
	code := RunAgentMsg([]string{sock, "send", "peer-2", "once-only"}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when server dropped after receiving send, got 0 (stdout=%s)", stdout.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if receivedCount != 1 {
		t.Fatalf("send delivered %d times, want exactly 1 (must not retry after write)", receivedCount)
	}
}
