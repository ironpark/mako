package helper

import (
	"bytes"
	"encoding/base64"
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
		for i := range 3 {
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
		for i := range 2 {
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

func TestRunHook_TrailingFlags_NonMakoAndAgentMakoSession(t *testing.T) {
	runDir := shortSockDir(t)
	sock := filepath.Join(runDir, agentcli.HooksSock)
	fallback := `{"decision":"deny","reason":"fallback"}` + "\n"
	nonMako := `{"decision":"allow"}` + "\n"
	fbB64 := base64.RawURLEncoding.EncodeToString([]byte(fallback))
	nmB64 := base64.RawURLEncoding.EncodeToString([]byte(nonMako))

	// Outside Mako (neither MAKO_SESSION nor AGENT_MAKO_SESSION set):
	// emits --non-mako-b64 immediately without dialing the absent socket.
	t.Setenv("MAKO_SESSION", "")
	t.Setenv("AGENT_MAKO_SESSION", "")
	var out bytes.Buffer
	start := time.Now()
	RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64, "--non-mako-b64", nmB64}, strings.NewReader(`{"toolCall":{"name":"run_command"}}`), &out)
	if out.String() != nonMako {
		t.Fatalf("non-mako output = %q, want %q", out.String(), nonMako)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("non-mako hook took %v, want immediate exit", elapsed)
	}

	// Empty --non-mako-b64 emits empty stdout (agy pass-through).
	out.Reset()
	RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64}, strings.NewReader(`{"toolCall":{"name":"run_command"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("non-mako without --non-mako-b64 emitted %q, want empty", out.String())
	}

	// AGENT_MAKO_SESSION is honored when MAKO_SESSION is unset.
	sessionID := "sess-agent-env"
	writeTestHookToken(t, runDir, sessionID, "tok-agent")
	t.Setenv("MAKO_SESSION", "")
	t.Setenv("AGENT_MAKO_SESSION", sessionID)

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	gotSess := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var msg agentcli.HookMessage
		if json.NewDecoder(conn).Decode(&msg) == nil {
			gotSess <- msg.Session
			_ = json.NewEncoder(conn).Encode(agentcli.HookReply{
				Output: json.RawMessage(`{"decision":"allow"}`),
			})
		}
	}()

	out.Reset()
	RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64}, strings.NewReader(`{"toolCall":{"name":"run_command"}}`), &out)
	if s := <-gotSess; s != sessionID {
		t.Fatalf("received session = %q, want %q", s, sessionID)
	}
	if strings.TrimSpace(out.String()) != `{"decision":"allow"}` {
		t.Fatalf("reply.Output with empty Decision = %q, want verbatim JSON", out.String())
	}
}

func TestRunHook_ReplyMonotonicDeadlineAndFailClosedFallbacks(t *testing.T) {
	fallback := `{"decision":"deny","reason":"unavailable"}` + "\n"
	fbB64 := base64.RawURLEncoding.EncodeToString([]byte(fallback))

	t.Run("unreachable_socket_with_live_token_emits_fallback_within_deadline", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		writeTestHookToken(t, runDir, "sess-down", "tok-live")
		t.Setenv("MAKO_SESSION", "sess-down")
		var out bytes.Buffer
		start := time.Now()
		runHookWithPolicy(
			[]string{sock, "PreToolUse", "--reply", "--timeout-ms", "250", "--fallback-b64", fbB64},
			strings.NewReader(`{"toolCall":{"name":"run_command"}}`),
			&out,
			hookRetryPolicy{minBackoff: 30 * time.Millisecond, maxBackoff: 60 * time.Millisecond, maxTotal: 5 * time.Second},
		)
		if out.String() != fallback {
			t.Fatalf("out = %q, want fallback %q", out.String(), fallback)
		}
		if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
			t.Fatalf("took %v, exceeded monotonic deadline", elapsed)
		}
	})

	t.Run("slow_daemon_and_retries_never_exceed_deadline", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		writeTestHookToken(t, runDir, "sess-slow", "tok")
		t.Setenv("MAKO_SESSION", "sess-slow")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for i := range 4 {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				var msg agentcli.HookMessage
				_ = json.NewDecoder(conn).Decode(&msg)
				if i == 0 {
					_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Retry: true})
					_ = conn.Close()
					continue
				}
				time.Sleep(time.Second)
				_ = conn.Close()
			}
		}()

		var out bytes.Buffer
		start := time.Now()
		runHookWithPolicy(
			[]string{sock, "PreToolUse", "--reply", "--timeout-ms", "300", "--fallback-b64", fbB64},
			strings.NewReader(`{"toolCall":{"name":"run_command"}}`),
			&out,
			hookRetryPolicy{minBackoff: 20 * time.Millisecond, maxBackoff: 40 * time.Millisecond, maxTotal: 5 * time.Second},
		)
		if out.String() != fallback {
			t.Fatalf("out = %q, want fallback %q", out.String(), fallback)
		}
		if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
			t.Fatalf("took %v, exceeded monotonic deadline", elapsed)
		}
	})

	t.Run("wrong_token_eof_emits_fallback", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		t.Setenv("MAKO_SESSION", "sess-badtok")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				var msg agentcli.HookMessage
				_ = json.NewDecoder(conn).Decode(&msg)
				_ = conn.Close() // immediate EOF on wrong token
			}
		}()

		var out bytes.Buffer
		start := time.Now()
		runHookWithPolicy(
			[]string{sock, "PreToolUse", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64},
			strings.NewReader(`{"toolCall":{"name":"run_command"}}`),
			&out,
			hookRetryPolicy{minBackoff: 20 * time.Millisecond, maxBackoff: 40 * time.Millisecond, maxTotal: 5 * time.Second},
		)
		if out.String() != fallback {
			t.Fatalf("out = %q, want fallback %q", out.String(), fallback)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("wrong-token EOF took %v, expected fast fail-closed", elapsed)
		}
	})

	t.Run("oversized_and_malformed_and_stalled_stdin_emit_fallback", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		t.Setenv("MAKO_SESSION", "sess-badin")

		// Oversized input (> hookLimit)
		big := `{"pad":"` + strings.Repeat("a", hookLimit+64) + `"}`
		var out bytes.Buffer
		RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "500", "--fallback-b64", fbB64}, strings.NewReader(big), &out)
		if out.String() != fallback {
			t.Fatalf("oversized stdin out = %q, want fallback", out.String())
		}

		// Malformed JSON
		out.Reset()
		RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "500", "--fallback-b64", fbB64}, strings.NewReader("{bad"), &out)
		if out.String() != fallback {
			t.Fatalf("malformed stdin out = %q, want fallback", out.String())
		}

		// Stalled stdin exceeding deadline
		pr, pw := io.Pipe()
		defer pw.Close()
		out.Reset()
		start := time.Now()
		RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "120", "--fallback-b64", fbB64}, pr, &out)
		if out.String() != fallback {
			t.Fatalf("stalled stdin out = %q, want fallback", out.String())
		}
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("stalled stdin took %v", elapsed)
		}
	})

	t.Run("valid_empty_reply_does_not_emit_fallback_or_claude_synthesis", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		writeTestHookToken(t, runDir, "sess-pass", "tok")
		t.Setenv("MAKO_SESSION", "sess-pass")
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
			var msg agentcli.HookMessage
			_ = json.NewDecoder(conn).Decode(&msg)
			// Explicit pass reply: valid JSON HookReply with empty Output.
			_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Decision: "allow"})
		}()

		var out bytes.Buffer
		RunHook([]string{sock, "PreToolUse", "--reply", "--timeout-ms", "1000", "--fallback-b64", fbB64}, strings.NewReader(`{"toolCall":{"name":"run_command"}}`), &out)
		// Even with Decision="allow" and empty Output, PreToolUse must NOT synthesize Claude's PermissionRequest JSON and must NOT emit fallback.
		if out.Len() != 0 {
			t.Fatalf("PreToolUse with empty Output emitted %q, want empty", out.String())
		}
	})
}

func TestRunHook_ProbeNonMakoStdinStaleEnvMalformedArgsAndNoHTMLEscape(t *testing.T) {
	fallback := `{"decision":"deny","reason":"unavailable"}` + "\n"
	nonMako := `{"decision":"allow"}` + "\n"
	fbB64 := base64.RawURLEncoding.EncodeToString([]byte(fallback))
	nmB64 := base64.RawURLEncoding.EncodeToString([]byte(nonMako))

	t.Run("probe_pretool_outputs_capability_marker", func(t *testing.T) {
		var out bytes.Buffer
		RunHook([]string{PreToolProbeFlag}, strings.NewReader(""), &out)
		if strings.TrimSpace(out.String()) != PreToolProbeReply {
			t.Fatalf("probe output = %q, want %q", out.String(), PreToolProbeReply)
		}
	})

	t.Run("non_mako_does_not_drain_unclosed_stdin", func(t *testing.T) {
		t.Setenv("MAKO_SESSION", "")
		t.Setenv("AGENT_MAKO_SESSION", "")
		pr, pw := io.Pipe()
		defer pw.Close()
		var out bytes.Buffer
		start := time.Now()
		RunHook([]string{"/nonexistent/hooks.sock", "PreToolUse", "--agent", "agy", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64, "--non-mako-b64", nmB64}, pr, &out)
		if out.String() != nonMako {
			t.Fatalf("out = %q, want %q", out.String(), nonMako)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("non-mako blocked on unclosed stdin for %v", elapsed)
		}
	})

	t.Run("stale_session_missing_token_and_socket_passes_through", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		t.Setenv("MAKO_SESSION", "stale-closed-session")
		var out bytes.Buffer
		start := time.Now()
		runHookWithPolicy(
			[]string{sock, "PreToolUse", "--agent", "agy", "--reply", "--timeout-ms", "2000", "--fallback-b64", fbB64},
			strings.NewReader(`{"toolCall":{"name":"run_command"}}`),
			&out,
			hookRetryPolicy{minBackoff: 20 * time.Millisecond, maxBackoff: 50 * time.Millisecond, maxTotal: 5 * time.Second},
		)
		if out.Len() != 0 {
			t.Fatalf("stale session with missing token & socket emitted %q, want empty pass-through", out.String())
		}
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Fatalf("stale session pass-through took %v, want immediate return", elapsed)
		}
	})

	t.Run("non_regular_token_file_fails_closed_on_unreachable_daemon", func(t *testing.T) {
		runDir := shortSockDir(t)
		sock := filepath.Join(runDir, agentcli.HooksSock)
		sess := "sess-dir-token"
		tokPath := agentcli.HookTokenFile(runDir, sess)
		if err := os.MkdirAll(tokPath, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MAKO_SESSION", sess)
		var out bytes.Buffer
		runHookWithPolicy(
			[]string{sock, "PreToolUse", "--agent", "agy", "--reply", "--timeout-ms", "150", "--fallback-b64", fbB64},
			strings.NewReader(`{"toolCall":{"name":"run_command"}}`),
			&out,
			hookRetryPolicy{minBackoff: 20 * time.Millisecond, maxBackoff: 40 * time.Millisecond, maxTotal: 5 * time.Second},
		)
		if out.String() != fallback {
			t.Fatalf("non-regular token file out = %q, want fallback %q", out.String(), fallback)
		}
	})

	t.Run("malformed_pretool_args_emit_builtin_deny", func(t *testing.T) {
		cases := [][]string{
			{"/sock", "PreToolUse", "--reply", "--fallback-b64", "!!!bad-base64!!!"},
			{"/sock", "PreToolUse", "--reply", "--timeout-ms", "not-a-num"},
			{"/sock", "PreToolUse", "--reply", "--timeout-ms", "0"},
			{"/sock", "PreToolUse", "--reply", "--timeout-ms", "-1"},
			{"/sock", "PreToolUse", "--reply", "--timeout-ms", "9223372036855"},
			{"/sock", "PreToolUse", "--reply", "--timeout-ms", "18446744073710"},
			{"/sock", "PreToolUse", "--unknown-flag"},
			{"/sock", "--reply", "--agent"},
		}
		for _, args := range cases {
			pr, pw := io.Pipe()
			var out bytes.Buffer
			RunHook(args, pr, &out)
			_ = pw.Close()
			if out.String() != malformedHookArgsReply {
				t.Fatalf("args %q: out = %q, want %q", args, out.String(), malformedHookArgsReply)
			}
		}
		// Max safe millisecond value (math.MaxInt64 / int64(time.Millisecond)) parses cleanly without overflow.
		if opts, ok := parseHookArgs([]string{"/sock", "PreToolUse", "--reply", "--timeout-ms", "9223372036854"}); !ok || opts.timeout <= 0 {
			t.Fatalf("max valid --timeout-ms parseHookArgs = (%+v, %v), want positive duration", opts, ok)
		}
	})

	t.Run("named_event_disables_html_escaping_and_checks_hook_limit", func(t *testing.T) {
		payload := []byte(`{"toolCall":{"name":"write_file","args":{"Content":"<div class=\"a\">&amp;></div>"}}}`)
		got, err := NamedEvent(payload, "PreToolUse")
		if err != nil {
			t.Fatalf("NamedEvent: %v", err)
		}
		if bytes.Contains(got, []byte(`\u003c`)) || bytes.Contains(got, []byte(`\u003e`)) || bytes.Contains(got, []byte(`\u0026`)) {
			t.Fatalf("NamedEvent HTML-escaped characters: %s", got)
		}
		if !bytes.Contains(got, []byte(`<div`)) || !bytes.Contains(got, []byte(`&amp;>`)) {
			t.Fatalf("NamedEvent lost characters: %s", got)
		}
		// Large payload near hookLimit full of '<' must stay under hookLimit without HTML expansion.
		nearLimit := []byte(`{"x":"` + strings.Repeat("<", hookLimit-200) + `"}`)
		if _, err := NamedEvent(nearLimit, "PreToolUse"); err != nil {
			t.Fatalf("NamedEvent rejected near-limit '<' payload due to expansion: %v", err)
		}
		// Payload that genuinely crosses hookLimit after adding hook_event_name returns an error.
		tooBig := []byte(`{"x":"` + strings.Repeat("a", hookLimit-10) + `"}`)
		if _, err := NamedEvent(tooBig, "PreToolUse"); err == nil {
			t.Fatal("NamedEvent accepted payload exceeding hookLimit")
		}
	})
}

func FuzzParseHookArgs(f *testing.F) {
	f.Add("/tmp/hooks.sock PreToolUse --agent agy --reply --timeout-ms 8000 --fallback-b64 e30")
	f.Add("/tmp/hooks.sock Stop --agent=agy")
	f.Add("/tmp/hooks.sock Stop --agent agy --inject")
	f.Add("/tmp/hooks.sock PreToolUse --reply=true --timeout-ms=-1")
	f.Add("/tmp/hooks.sock PreToolUse --reply=true --timeout-ms=0")
	f.Add("/tmp/hooks.sock PreToolUse --reply=true --timeout-ms=9223372036855")
	f.Add("/tmp/hooks.sock PreToolUse --reply=true --timeout-ms=18446744073710")
	f.Add("/tmp/hooks.sock PreToolUse --fallback-b64 !!!")
	f.Add("--reply")
	f.Add("")
	f.Fuzz(func(t *testing.T, raw string) {
		args := strings.Fields(raw)
		opts, ok := parseHookArgs(args)
		if ok {
			if opts.socket == "" {
				t.Fatalf("ok=true with empty socket for args %q", args)
			}
			if opts.timeout < 0 {
				t.Fatalf("negative timeout %v for args %q", opts.timeout, args)
			}
		}
	})
}
