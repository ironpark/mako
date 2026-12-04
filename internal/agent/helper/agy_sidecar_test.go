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
		for attempt := 0; attempt < 3; attempt++ {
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
				SidecarPush: agentcli.SidecarPush{
					ID:             7,
					SessionID:      "s1",
					ConversationID: "conv-1",
					Title:          "hi",
					Text:           "payload",
				},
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
		maxMissing:     time.Second,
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
		maxMissing:     time.Second,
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

func TestRunAgySidecar_ExitsWhenSocketGoneAndStopsWhenTokenUnreadable(t *testing.T) {
	dir := t.TempDir()
	missingSock := filepath.Join(dir, "agent-cli.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- runAgySidecarLoop(context.Background(), missingSock, func(context.Context, string, string, string, map[string]string) error {
			return nil
		}, bytes.NewBuffer(nil), sidecarRetryPolicy{
			initial:    15 * time.Millisecond,
			max:        30 * time.Millisecond,
			maxMissing: 80 * time.Millisecond,
		})
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error when sidecar socket is missing")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runAgySidecarLoop did not exit when socket stayed missing")
	}

	if os.Getuid() != 0 {
		dir2 := t.TempDir()
		token := filepath.Join(dir2, agentcli.SidecarTokenFile)
		if err := os.WriteFile(token, []byte("x"), 0o000); err != nil {
			t.Fatal(err)
		}
		authCh := make(chan error, 1)
		go func() {
			authCh <- runAgySidecarLoop(context.Background(), filepath.Join(dir2, "agent-cli.sock"), func(context.Context, string, string, string, map[string]string) error {
				return nil
			}, bytes.NewBuffer(nil), sidecarRetryPolicy{
				initial: time.Second, max: time.Second, maxMissing: time.Minute,
			})
		}()
		select {
		case err := <-authCh:
			if !errors.Is(err, errSidecarUnauthorized) {
				t.Fatalf("runAgySidecarLoop = %v, want errSidecarUnauthorized", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the sidecar kept trying without its token")
		}
	}
}
