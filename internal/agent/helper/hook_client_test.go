package helper

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

func writeTestHookToken(t *testing.T, runDir, session, token string) {
	t.Helper()
	path := agentcli.HookTokenFile(runDir, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunHook_RetryTruePreservesSeq(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.HooksSock)
	sessionID := "sess-hook-retry"
	writeTestHookToken(t, runDir, sessionID, "hook-tok-1")
	t.Setenv("MAKO_SESSION", sessionID)

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var received []agentcli.HookMessage

	go func() {
		for i := 0; i < 3; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var msg agentcli.HookMessage
			if err := json.NewDecoder(conn).Decode(&msg); err != nil {
				_ = conn.Close()
				return
			}
			mu.Lock()
			received = append(received, msg)
			mu.Unlock()
			if i < 2 {
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Retry: true})
			} else {
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Decision: "allow"})
			}
			_ = conn.Close()
		}
	}()

	var out bytes.Buffer
	input := `{"hook_event_name":"PermissionRequest","tool_name":"Bash"}`
	runHookWithPolicy([]string{sock}, strings.NewReader(input), &out, hookRetryPolicy{
		minBackoff: 20 * time.Millisecond,
		maxBackoff: 50 * time.Millisecond,
		maxTotal:   3 * time.Second,
	})

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("expected 3 hook attempts, got %d", len(received))
	}
	wantSeq := received[0].Seq
	if wantSeq == 0 {
		t.Fatal("expected non-zero seq")
	}
	for i, msg := range received {
		if msg.Seq != wantSeq {
			t.Fatalf("attempt %d seq = %d, want %d", i, msg.Seq, wantSeq)
		}
		if string(msg.Input) != input {
			t.Fatalf("attempt %d input = %s, want %s", i, msg.Input, input)
		}
	}
	if !strings.Contains(out.String(), `"behavior":"allow"`) {
		t.Fatalf("expected permission allow output, got %q", out.String())
	}
}

func TestRunHook_PermissionRequestRetriesAfterLongWaitExceedingMaxTotal(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.HooksSock)
	sessionID := "sess-hook-longwait"
	writeTestHookToken(t, runDir, sessionID, "hook-tok-lw")
	t.Setenv("MAKO_SESSION", sessionID)

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var attempts int
	var mu sync.Mutex
	go func() {
		for i := 0; i < 2; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var msg agentcli.HookMessage
			if err := json.NewDecoder(conn).Decode(&msg); err != nil {
				_ = conn.Close()
				return
			}
			mu.Lock()
			attempts++
			mu.Unlock()
			if i == 0 {
				// Simulate approval sitting open longer than maxTotal before restart.
				time.Sleep(180 * time.Millisecond)
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Retry: true})
			} else {
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Decision: "allow"})
			}
			_ = conn.Close()
		}
	}()

	var out bytes.Buffer
	input := `{"hook_event_name":"PermissionRequest","tool_name":"Bash"}`
	runHookWithPolicy([]string{sock}, strings.NewReader(input), &out, hookRetryPolicy{
		minBackoff: 10 * time.Millisecond,
		maxBackoff: 30 * time.Millisecond,
		maxTotal:   100 * time.Millisecond,
	})

	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (retry window must reset after long wait)", attempts)
	}
	if !strings.Contains(out.String(), `"behavior":"allow"`) {
		t.Fatalf("expected allow output after retry, got %q", out.String())
	}
}

func TestRunHook_AbsentSocketRetriesPreservingSeq(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.HooksSock)
	sessionID := "sess-hook-absent"
	writeTestHookToken(t, runDir, sessionID, "hook-tok-2")
	t.Setenv("MAKO_SESSION", sessionID)

	gotMsg := make(chan agentcli.HookMessage, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			return
		}
		defer ln.Close()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var msg agentcli.HookMessage
		if json.NewDecoder(conn).Decode(&msg) == nil {
			gotMsg <- msg
		}
	}()

	var out bytes.Buffer
	input := `{"hook_event_name":"PostToolUse","mako_hook_seq":"987654321"}`
	runHookWithPolicy([]string{sock}, strings.NewReader(input), &out, hookRetryPolicy{
		minBackoff: 25 * time.Millisecond,
		maxBackoff: 60 * time.Millisecond,
		maxTotal:   3 * time.Second,
	})

	select {
	case msg := <-gotMsg:
		if msg.Seq != 987654321 {
			t.Fatalf("seq = %d, want 987654321", msg.Seq)
		}
		if msg.Token != "hook-tok-2" {
			t.Fatalf("token = %q, want hook-tok-2", msg.Token)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for retried hook delivery")
	}
}

func TestUserStatusLine_NoRegistry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	// Claude project local settings take precedence.
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.local.json"), []byte(`{"statusLine":{"type":"command","command":"echo local"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"cwd": project})
	if got := userStatusLine("claude", in); got != "echo local" {
		t.Fatalf("claude userStatusLine = %q, want %q", got, "echo local")
	}

	// Agy settings.json.
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"statusLine":{"type":"command","command":"agy-status"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := userStatusLine("agy", nil); got != "agy-status" {
		t.Fatalf("agy userStatusLine = %q, want %q", got, "agy-status")
	}
}

func TestWhatAClipboardToolCopies(t *testing.T) {
	for _, c := range []struct {
		tool string
		args []string
		want string // "" for no copy
	}{
		{"pbcopy", nil, "in"},
		{"xclip", []string{"-selection", "clipboard"}, "in"},
		{"xclip", []string{"-sel", "c", "-i"}, "in"},
		{"xclip", nil, ""}, // the primary selection
		{"xclip", []string{"-selection", "clipboard", "-o"}, ""},
		{"xclip", []string{"-selection", "clipboard", "-t", "image/png", "-out"}, ""},
		{"xsel", []string{"-bi"}, "in"},
		{"xsel", []string{"--clipboard", "--input"}, "in"},
		{"xsel", []string{"-bo"}, ""},
		{"xsel", []string{"-i"}, ""},
		{"wl-copy", nil, "in"},
		{"wl-copy", []string{"-t", "text/plain", "some", "words"}, "some words"},
		{"wl-copy", []string{"--clear"}, ""},
		{"wl-copy", []string{"--primary"}, ""},
	} {
		text, copying := ClipInput(c.tool, c.args, strings.NewReader("in"))
		if got := map[bool]string{true: string(text)}[copying]; got != c.want {
			t.Errorf("%s %v: %q, want %q", c.tool, c.args, got, c.want)
		}
	}
}
