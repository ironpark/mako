package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func TestSidecarAppDataDirFromEnv(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"/Users/alice/.gemini/antigravity/sidecar_data/mako-bridge/data", "/Users/alice/.gemini/antigravity"},
		{"/Users/alice/.gemini/antigravity/sidecar_data/my-plugin/sub/data", "/Users/alice/.gemini/antigravity"},
		{"/Users/alice/.gemini/antigravity-cli/sidecar_data/mako-bridge/data", "/Users/alice/.gemini/antigravity-cli"},
		{"/Users/alice/.gemini/antigravity/logs", ""},
		{"/sidecar_data/mako-bridge/data", "/"},
	}
	for _, tc := range cases {
		if got := SidecarAppDataDirFromEnv(tc.in); got != tc.want {
			t.Errorf("SidecarAppDataDirFromEnv(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDeliverAgyMessage_VerifiedWakeAndRejectFalsePositives(t *testing.T) {
	type convRecord struct {
		exists     bool
		runState   string
		updateTime string
	}

	var mu sync.Mutex
	convs := map[string]*convRecord{
		"conv-running":   {exists: true, runState: "RUN_STATE_RUNNING", updateTime: "2026-12-15T01:00:00Z"},
		"conv-idle-wake": {exists: true, runState: "RUN_STATE_IDLE", updateTime: "2026-12-15T01:00:00Z"},
		"conv-idle-dead": {exists: true, runState: "RUN_STATE_IDLE", updateTime: "2026-12-15T01:00:00Z"},
	}
	lsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/product.v1.ConversationService/GetConversation" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-antigravity-csrf-token") != "secret-csrf" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"invalid csrf"}`))
			return
		}
		var req struct {
			ConversationID string `json:"conversationId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		rec, ok := convs[req.ConversationID]
		var snap convRecord
		if ok {
			snap = *rec
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok || !snap.exists {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"code":"not_found","message":"conversation %s not found"}`, req.ConversationID)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"state":{"runState":%q,"updateTime":%q}}`, req.ConversationID, snap.runState, snap.updateTime)
	}))
	defer lsSrv.Close()
	lsAddr := strings.TrimPrefix(lsSrv.URL, "http://")

	// Helper HTTP hook called by mock agentapi to simulate send-message waking conv-idle-wake.
	var sendCalls atomic.Int32
	wakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sendCalls.Add(1)
		id := r.URL.Query().Get("id")
		if id == "conv-idle-wake" {
			mu.Lock()
			convs["conv-idle-wake"].runState = "RUN_STATE_RUNNING"
			convs["conv-idle-wake"].updateTime = "2026-12-15T01:00:05Z"
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer wakeSrv.Close()

	home := t.TempDir()
	agentAPI := filepath.Join(home, ".gemini", "antigravity-cli", "bin", "agentapi")
	if err := os.MkdirAll(filepath.Dir(agentAPI), 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
sub="$1"
shift
if [ "$sub" = "get-conversation-metadata" ]; then
  id="$1"
  if [ "$id" = "conv-no-meta" ]; then
    printf '{"response":{},"error":"rpc error: code = NotFound desc = trajectory not found"}\n'
    exit 1
  fi
  printf '{"response":{"conversationMetadata":{"metadata":{}}}}\n'
  exit 0
fi
if [ "$sub" = "send-message" ]; then
  while [ "$#" -gt 2 ]; do shift; done
  id="$1"
  curl -fsS %q"?id=$id" >/dev/null 2>&1 || true
  if [ "$id" = "conv-send-json-err" ]; then
    printf '{"error":"rejected by server"}\n'
    exit 0
  fi
  if [ "$id" = "conv-send-wrong-id" ]; then
    printf '{"response":{"sendMessage":{"recipientId":"someone-else","content":"ok"}}}\n'
    exit 0
  fi
  printf '{"response":{"sendMessage":{"recipientId":"%%s","content":"ok"}}}\n' "$id"
  exit 0
fi
exit 1
`, wakeSrv.URL)
	if err := os.WriteFile(agentAPI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing LS credentials -> ErrSidecarDeliveryUnsupported, zero send-message calls.
	err := DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-running",
		Text:              "hello",
		Env:               map[string]string{"HOME": home},
		InheritProcessEnv: false,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("missing creds err = %v, want ErrSidecarDeliveryUnsupported", err)
	}

	// 2. Ambient LS env vars stripped when InheritProcessEnv is false.
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", lsAddr)
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "secret-csrf")
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-running",
		Text:              "hello",
		Env:               map[string]string{"HOME": home},
		InheritProcessEnv: false,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("ambient creds should be stripped when InheritProcessEnv=false, got %v", err)
	}

	// 3. Sidecar HOME mismatch rejected before touching LS or agentapi.
	t.Setenv("HOME", home)
	t.Setenv("ANTIGRAVITY_EXECUTABLE_DATA_DIR", filepath.Join(home, ".gemini", "antigravity", "sidecar_data", "mako-bridge", "data"))
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-running",
		Text:              "hello",
		TargetHome:        filepath.Join(home, "other-home"),
		TargetAppDataDir:  filepath.Join(home, ".gemini", "antigravity"),
		InheritProcessEnv: true,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("HOME mismatch err = %v, want ErrSidecarDeliveryUnsupported", err)
	}

	// 4. Sidecar runtime mismatch (Antigravity Desktop App ~/.gemini/antigravity vs
	// agy CLI ~/.gemini/antigravity-cli, even under the same HOME!) rejected before send.
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-running",
		Text:              "hello",
		TargetHome:        home,
		TargetAppDataDir:  filepath.Join(home, ".gemini", "antigravity-cli"),
		InheritProcessEnv: true,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("AppDataDir mismatch err = %v, want ErrSidecarDeliveryUnsupported", err)
	}
	if sendCalls.Load() != 0 {
		t.Fatalf("send-message was unexpectedly invoked %d times on rejected requests", sendCalls.Load())
	}

	// 5. Unknown conversation on LS (GetConversation 404) -> ErrSidecarDeliveryUnsupported,
	// never invokes send-message (preventing exit-0 silent drop!).
	baseEnv := map[string]string{
		"HOME":                   home,
		"ANTIGRAVITY_LS_ADDRESS": lsAddr,
		"ANTIGRAVITY_CSRF_TOKEN": "secret-csrf",
	}
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-does-not-exist",
		Text:              "hello",
		Env:               baseEnv,
		InheritProcessEnv: false,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("unknown conv err = %v, want ErrSidecarDeliveryUnsupported", err)
	}
	if sendCalls.Load() != 0 {
		t.Fatalf("send-message invoked %d times for unknown conversation", sendCalls.Load())
	}

	// 6. get-conversation-metadata failure -> ErrSidecarDeliveryUnsupported, never sends.
	mu.Lock()
	convs["conv-no-meta"] = &convRecord{exists: true, runState: "RUN_STATE_RUNNING", updateTime: "2026-12-15T01:00:00Z"}
	mu.Unlock()
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-no-meta",
		Text:              "hello",
		Env:               baseEnv,
		InheritProcessEnv: false,
	})
	if !errors.Is(err, ErrSidecarDeliveryUnsupported) {
		t.Fatalf("missing metadata err = %v, want ErrSidecarDeliveryUnsupported", err)
	}
	if sendCalls.Load() != 0 {
		t.Fatalf("send-message invoked %d times when metadata failed", sendCalls.Load())
	}

	// 7. Silent drop on idle conversation (send-message exits 0, but conversation
	// stays RUN_STATE_IDLE with unchanged updateTime) -> MUST NOT return nil!
	err = DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:    "conv-idle-dead",
		Text:              "wake up",
		Env:               baseEnv,
		InheritProcessEnv: false,
		WakePollTimeout:   150 * time.Millisecond,
		WakePollInterval:  25 * time.Millisecond,
	})
	if err == nil || errors.Is(err, ErrSidecarDeliveryUncertain) {
		t.Fatalf("unwoken idle conv err = %v, want non-nil non-uncertain error", err)
	}

	// 8. JSON error or mismatched recipientId on exit-0 send-message -> rejected.
	mu.Lock()
	convs["conv-send-json-err"] = &convRecord{exists: true, runState: "RUN_STATE_RUNNING", updateTime: "2026-12-15T01:00:00Z"}
	convs["conv-send-wrong-id"] = &convRecord{exists: true, runState: "RUN_STATE_RUNNING", updateTime: "2026-12-15T01:00:00Z"}
	mu.Unlock()
	if err := DeliverAgyMessage(t.Context(), AgyDeliverOptions{ConversationID: "conv-send-json-err", Text: "x", Env: baseEnv}); err == nil {
		t.Fatal("expected error when send-message returns JSON error field")
	}
	if err := DeliverAgyMessage(t.Context(), AgyDeliverOptions{ConversationID: "conv-send-wrong-id", Text: "x", Env: baseEnv}); err == nil {
		t.Fatal("expected error when send-message returns mismatched recipientId")
	}

	// 9. Already-running conversation owned by LS -> confirmed DeliveryAccepted (nil).
	if err := DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID: "conv-running",
		Title:          "From worker",
		Text:           "done",
		Env:            baseEnv,
	}); err != nil {
		t.Fatalf("running conv delivery failed: %v", err)
	}

	// 10. Idle conversation that actually wakes (IDLE -> RUNNING) -> confirmed DeliveryAccepted (nil).
	if err := DeliverAgyMessage(t.Context(), AgyDeliverOptions{
		ConversationID:   "conv-idle-wake",
		Title:            "From worker",
		Text:             "wake now",
		Env:              baseEnv,
		WakePollTimeout:  500 * time.Millisecond,
		WakePollInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("waking idle conv delivery failed: %v", err)
	}
}

func TestRunAgySidecar_SendsRuntimeMetaAndUnsupportedAck(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.AgentCLISock)
	tokenPath := filepath.Join(runDir, agentcli.SidecarTokenFile)
	if err := os.WriteFile(tokenPath, []byte("meta-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecarHome := t.TempDir()
	t.Setenv("HOME", sidecarHome)
	t.Setenv("ANTIGRAVITY_EXECUTABLE_DATA_DIR", filepath.Join(sidecarHome, ".gemini", "antigravity", "sidecar_data", "mako-bridge", "data"))

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotReq := make(chan agentcli.Request, 1)
	gotAck := make(chan agentcli.SidecarAck, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var req agentcli.Request
		if err := json.NewDecoder(br).Decode(&req); err != nil {
			return
		}
		gotReq <- req
		_ = json.NewEncoder(conn).Encode(agentcli.SidecarFrame{
			SidecarPush: agentcli.SidecarPush{
				ID:             99,
				SessionID:      "s-cli",
				ConversationID: "conv-cli",
				Text:           "hello",
				Home:           sidecarHome,
				AppDataDir:     filepath.Join(sidecarHome, ".gemini", "antigravity-cli"),
			},
		})
		var ack agentcli.SidecarAck
		if err := json.NewDecoder(br).Decode(&ack); err == nil {
			gotAck <- ack
		}
		cancel()
	}()

	var stderr bytes.Buffer
	_ = runAgySidecarLoop(ctx, sock, deliverAgyMessage, &stderr, sidecarRetryPolicy{initial: 10 * time.Millisecond, max: 20 * time.Millisecond})

	req := <-gotReq
	if req.SidecarHome != sidecarHome {
		t.Fatalf("SidecarHome = %q, want %q", req.SidecarHome, sidecarHome)
	}
	wantAppDir := filepath.Join(sidecarHome, ".gemini", "antigravity")
	if req.SidecarAppDataDir != wantAppDir {
		t.Fatalf("SidecarAppDataDir = %q, want %q", req.SidecarAppDataDir, wantAppDir)
	}
	ack := <-gotAck
	if ack.ID != 99 || ack.OK || !ack.Unsupported || ack.Uncertain {
		t.Fatalf("unexpected ack for cross-runtime push: %+v", ack)
	}
}

func FuzzParseAgyConversationState(f *testing.F) {
	f.Add(200, `{"id":"c1","state":{"runState":"RUN_STATE_RUNNING","updateTime":"2026-12-15T00:00:00Z"}}`, "c1")
	f.Add(404, `{"code":"not_found","message":"missing"}`, "c1")
	f.Add(200, `{"conversation":{"id":"c2","state":{"runState":"RUN_STATE_IDLE"}}}`, "c2")
	f.Add(200, `{}`, "c1")
	f.Add(500, `not json`, "c1")
	f.Fuzz(func(t *testing.T, status int, raw, wantID string) {
		st, err := parseAgyConversationState(status, []byte(raw), wantID)
		if err == nil {
			if status != http.StatusOK {
				t.Fatalf("accepted non-200 status %d", status)
			}
			if st.ID != wantID {
				t.Fatalf("returned ID %q != want %q", st.ID, wantID)
			}
		}
	})
}

func FuzzParseAgentAPISendResponse(f *testing.F) {
	f.Add(`{"response":{"sendMessage":{"recipientId":"c1","content":"hi"}}}`, "c1")
	f.Add(`{"error":"not found"}`, "c1")
	f.Add(`{"response":{"sendMessage":{"recipientId":"other"}}}`, "c1")
	f.Add(`{}`, "c1")
	f.Add(`not json`, "c1")
	f.Fuzz(func(t *testing.T, raw, wantID string) {
		_ = parseAgentAPISendResponse([]byte(raw), wantID)
	})
}

func FuzzSidecarAppDataDirFromEnv(f *testing.F) {
	f.Add("")
	f.Add("/Users/u/.gemini/antigravity/sidecar_data/mako-bridge/data")
	f.Add("sidecar_data/data")
	f.Add("/")
	f.Fuzz(func(t *testing.T, path string) {
		got := SidecarAppDataDirFromEnv(path)
		if got == "." {
			t.Fatalf("SidecarAppDataDirFromEnv(%q) returned '.'", path)
		}
	})
}
