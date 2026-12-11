package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

func TestRunAgySidecar_TokenRotationRetry(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	tokenPath := filepath.Join(runDir, agentcli.SidecarTokenFile)

	if err := os.WriteFile(tokenPath, []byte("stale-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var delivered []string
	var acks []agentcli.SidecarAck
	var seenTokens []string

	go func() {
		for attempt := range 3 {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			br := bufio.NewReader(conn)
			var req agentcli.Request
			if err := json.NewDecoder(br).Decode(&req); err != nil {
				_ = conn.Close()
				return
			}
			mu.Lock()
			seenTokens = append(seenTokens, req.Token)
			mu.Unlock()

			if attempt < 2 {
				if attempt == 1 {
					// Rotate token on disk before attempt 2.
					_ = os.WriteFile(tokenPath, []byte("fresh-token\n"), 0o600)
				}
				_ = json.NewEncoder(conn).Encode(agentcli.SidecarFrame{Error: "unauthorized sidecar subscription"})
				_ = conn.Close()
				continue
			}

			// Attempt 2: accept fresh token, push message, read ack, then cancel context.
			_ = json.NewEncoder(conn).Encode(agentcli.SidecarFrame{
				ID:             7,
				SessionID:      "s1",
				ConversationID: "conv-1",
				Title:          "hi",
				Text:           "payload",
			})
			var ack agentcli.SidecarAck
			if err := json.NewDecoder(br).Decode(&ack); err == nil {
				mu.Lock()
				acks = append(acks, ack)
				mu.Unlock()
			}
			_ = conn.Close()
			cancel()
			return
		}
	}()

	var stderr bytes.Buffer
	err = runAgySidecarLoop(ctx, sock, func(_ context.Context, convID, title, text string, _ map[string]string) error {
		mu.Lock()
		delivered = append(delivered, convID+":"+title+":"+text)
		mu.Unlock()
		return nil
	}, &stderr, sidecarRetryPolicy{
		initial:        20 * time.Millisecond,
		max:            100 * time.Millisecond,
		unauthBackoff:  20 * time.Millisecond,
		maxUnauthRetry: 3,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after successful delivery, got %v (stderr=%s)", err, stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 3 || seenTokens[0] != "stale-token" || seenTokens[2] != "fresh-token" {
		t.Fatalf("unexpected seen tokens: %v", seenTokens)
	}
	if len(delivered) != 1 || delivered[0] != "conv-1:hi:payload" {
		t.Fatalf("unexpected deliveries: %v", delivered)
	}
	if len(acks) != 1 || acks[0].ID != 7 || !acks[0].OK {
		t.Fatalf("unexpected acks: %+v", acks)
	}
}

func TestRunAgySidecar_ExhaustsUnauthorizedRetries(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	tokenPath := filepath.Join(runDir, agentcli.SidecarTokenFile)
	if err := os.WriteFile(tokenPath, []byte("bad-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var attempts int
	var mu sync.Mutex
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			attempts++
			mu.Unlock()
			var req agentcli.Request
			_ = json.NewDecoder(conn).Decode(&req)
			_ = json.NewEncoder(conn).Encode(agentcli.SidecarFrame{Error: "unauthorized sidecar subscription"})
			_ = conn.Close()
		}
	}()

	var stderr bytes.Buffer
	err = runAgySidecarLoop(context.Background(), sock, func(context.Context, string, string, string, map[string]string) error {
		return nil
	}, &stderr, sidecarRetryPolicy{
		initial:        20 * time.Millisecond,
		max:            100 * time.Millisecond,
		unauthBackoff:  10 * time.Millisecond,
		maxUnauthRetry: 3,
	})
	if !errors.Is(err, errSidecarUnauthorized) {
		t.Fatalf("expected errSidecarUnauthorized, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	// 1 initial + 3 retries = 4 total attempts.
	if attempts != 4 {
		t.Fatalf("expected 4 attempts (1 initial + 3 retries), got %d", attempts)
	}
	if !strings.Contains(stderr.String(), "unauthorized sidecar subscription") {
		t.Fatalf("expected unauthorized message in stderr, got %q", stderr.String())
	}
}

// While the daemon is down the sidecar waits for it, telling why once
// rather than at every try, and serves it as soon as it is up.
func TestRunAgySidecarWaitsForTheDaemonAndTellsWhyOnce(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr syncBuffer
	delivered := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runAgySidecarLoop(ctx, sock, func(_ context.Context, convID, _, text string, _ map[string]string) error {
			delivered <- convID + ":" + text
			return nil
		}, &stderr, sidecarRetryPolicy{initial: 5 * time.Millisecond, max: 10 * time.Millisecond})
	}()

	time.Sleep(150 * time.Millisecond) // many tries at 10ms
	select {
	case err := <-done:
		t.Fatalf("the sidecar gave up while the daemon was down: %v", err)
	default:
	}
	if n := strings.Count(stderr.String(), "\n"); n != 1 {
		t.Fatalf("told %d lines while the daemon was down, want 1:\n%s", n, stderr.String())
	}

	if err := os.WriteFile(filepath.Join(runDir, agentcli.SidecarTokenFile), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var req agentcli.Request
		if json.NewDecoder(br).Decode(&req) != nil || req.Token != "tok" {
			return
		}
		_ = json.NewEncoder(conn).Encode(agentcli.SidecarFrame{ID: 1, ConversationID: "conv", Text: "up"})
		var ack agentcli.SidecarAck
		_ = json.NewDecoder(br).Decode(&ack)
	}()
	select {
	case got := <-delivered:
		if got != "conv:up" {
			t.Fatalf("delivered %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the sidecar did not serve the daemon once it was up:\n%s", stderr.String())
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("runAgySidecarLoop = %v, want context.Canceled", err)
	}
}

func TestRunAgySidecarStopsWhenTokenUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file of mode 0")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, agentcli.SidecarTokenFile), []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- runAgySidecarLoop(context.Background(), filepath.Join(dir, agentcli.AgentCLISock), func(context.Context, string, string, string, map[string]string) error {
			return nil
		}, bytes.NewBuffer(nil), sidecarRetryPolicy{initial: time.Second, max: time.Second})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errSidecarUnauthorized) {
			t.Fatalf("runAgySidecarLoop = %v, want errSidecarUnauthorized", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the sidecar kept trying without its token")
	}
}

// syncBuffer is a bytes.Buffer the sidecar may write while a test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
