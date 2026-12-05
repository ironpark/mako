package session

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseAndEncodeNamedKeys(t *testing.T) {
	term, err := gostty.NewTerminal(80, 24)
	if err != nil {
		t.Fatalf("NewTerminal: %v", err)
	}
	defer term.Close()

	cases := []struct {
		token string
		want  []byte
	}{
		{token: "Enter", want: []byte("\r")},
		{token: "return", want: []byte("\r")},
		{token: "Tab", want: []byte("\t")},
		{token: "Shift+Tab", want: []byte("\x1b[Z")},
		{token: "BTab", want: []byte("\x1b[Z")},
		{token: "Escape", want: []byte("\x1b")},
		{token: "esc", want: []byte("\x1b")},
		{token: "Space", want: []byte(" ")},
		{token: "Backspace", want: []byte("\x7f")},
		{token: "Delete", want: []byte("\x1b[3~")},
		{token: "Up", want: []byte("\x1b[A")},
		{token: "Down", want: []byte("\x1b[B")},
		{token: "Right", want: []byte("\x1b[C")},
		{token: "Left", want: []byte("\x1b[D")},
		{token: "Home", want: []byte("\x1b[H")},
		{token: "End", want: []byte("\x1b[F")},
		{token: "PageUp", want: []byte("\x1b[5~")},
		{token: "PageDown", want: []byte("\x1b[6~")},
		{token: "F1", want: []byte("\x1bOP")},
		{token: "Ctrl+C", want: []byte{0x03}},
		{token: "C-c", want: []byte{0x03}},
		{token: "^C", want: []byte{0x03}},
		{token: "Ctrl+D", want: []byte{0x04}},
		{token: "Ctrl+L", want: []byte{0x0c}},
		{token: "Alt+x", want: []byte("\x1bx")},
		{token: "M-x", want: []byte("\x1bx")},
		{token: "a", want: []byte("a")},
		{token: "A", want: []byte("A")},
		{token: "Shift+a", want: []byte("A")},
		{token: ":", want: []byte(":")},
		{token: "+", want: []byte("+")},
		{token: "-", want: []byte("-")},
	}

	for _, tc := range cases {
		t.Run(tc.token, func(t *testing.T) {
			ev, text, err := ParseKeyToken(tc.token)
			if err != nil {
				t.Fatalf("ParseKeyToken(%q): %v", tc.token, err)
			}
			var buf bytes.Buffer
			if err := encodeKeyToken(&buf, term, ev, text); err != nil {
				t.Fatalf("encodeKeyToken(%q): %v", tc.token, err)
			}
			if !bytes.Equal(buf.Bytes(), tc.want) {
				t.Errorf("EncodeKey(%q) = %q (%x), want %q (%x)", tc.token, buf.Bytes(), buf.Bytes(), tc.want, tc.want)
			}
		})
	}

	for _, bad := range []string{"", "   ", "NotAKey", "Ctrl+NotAKey"} {
		if _, _, err := ParseKeyToken(bad); err == nil {
			t.Errorf("ParseKeyToken(%q) succeeded, want error", bad)
		}
	}

	// Verify Kitty keyboard mode encoding stays intact without double-prefixing ESC.
	kittyTerm, err := gostty.New(80, 24)
	if err != nil {
		t.Fatalf("gostty.New: %v", err)
	}
	defer kittyTerm.Close()
	_, _ = kittyTerm.Write([]byte("\x1b[>5u"))
	ev, text, err := ParseKeyToken("Alt+x")
	if err != nil {
		t.Fatalf("ParseKeyToken(Alt+x): %v", err)
	}
	var kbuf bytes.Buffer
	if err := encodeKeyToken(&kbuf, kittyTerm.Terminal(), ev, text); err != nil {
		t.Fatalf("encodeKeyToken kitty Alt+x: %v", err)
	}
	if !strings.HasPrefix(kbuf.String(), "\x1b[") || strings.HasPrefix(kbuf.String(), "\x1b\x1b") {
		t.Errorf("kitty Alt+x encoded as %q, want single CSI-u sequence", kbuf.String())
	}
}

func FuzzParseKeyToken(f *testing.F) {
	for _, seed := range []string{
		"", "Enter", "Ctrl+C", "C-d", "M-x", "Shift+Tab", "^C", "+", "-", "Ctrl++", "Ctrl+-", "F12", "unknown", "Ctrl+",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, tok string) {
		_, _, _ = ParseKeyToken(tok)
	})
}

func TestCaptureFormatsScreenScrollbackAndExited(t *testing.T) {
	s, err := Start(Spec{
		ID:      "cap-1",
		NodeID:  "local",
		Agent:   "shell",
		Command: []string{"sh", "-c", `printf '\033[31mRED_HEADER\033[0m\n'; for i in $(seq 1 30); do printf 'line-%02d\n' "$i"; done; read dummy`},
		Cols:    40,
		Rows:    10,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		capText, err := s.Capture(protocol.CaptureFormatText, false, false)
		if err == nil && strings.Contains(capText.GetText(), "line-30") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	fullText, err := s.Capture("text", false, false)
	if err != nil {
		t.Fatalf("Capture text: %v", err)
	}
	if fullText.GetFormat() != protocol.CaptureFormatText {
		t.Errorf("format = %q, want text", fullText.GetFormat())
	}
	if !strings.Contains(fullText.GetText(), "RED_HEADER") || !strings.Contains(fullText.GetText(), "line-30") {
		t.Fatalf("full text capture missing scrollback or bottom line:\n%s", fullText.GetText())
	}

	screenText, err := s.Capture("text", true, false)
	if err != nil {
		t.Fatalf("Capture screen-only: %v", err)
	}
	if strings.Contains(screenText.GetText(), "RED_HEADER") {
		t.Errorf("screen-only capture unexpectedly included scrollback header:\n%s", screenText.GetText())
	}
	if !strings.Contains(screenText.GetText(), "line-30") {
		t.Errorf("screen-only capture missing visible bottom line:\n%s", screenText.GetText())
	}

	vtCap, err := s.Capture("vt", false, false)
	if err != nil {
		t.Fatalf("Capture vt: %v", err)
	}
	if !strings.Contains(vtCap.GetText(), "\x1b[") || !strings.Contains(vtCap.GetText(), "RED_HEADER") {
		t.Errorf("vt capture missing escape sequences or content: %q", vtCap.GetText())
	}

	htmlCap, err := s.Capture("html", false, false)
	if err != nil {
		t.Fatalf("Capture html: %v", err)
	}
	if !strings.Contains(htmlCap.GetText(), "<") || !strings.Contains(htmlCap.GetText(), "RED_HEADER") {
		t.Errorf("html capture missing HTML markup or content: %q", htmlCap.GetText())
	}

	if _, err := s.Capture("xml", false, false); err == nil {
		t.Error("expected error for unsupported capture format")
	}

	// Send Enter via EncodeNamedKeys to let `read dummy` finish and exit cleanly.
	enterBytes, err := s.EncodeNamedKeys([]string{"Enter"})
	if err != nil {
		t.Fatalf("EncodeNamedKeys(Enter): %v", err)
	}
	if _, err := s.Write(enterBytes); err != nil {
		t.Fatalf("Write(Enter): %v", err)
	}

	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session did not exit after Enter")
	}

	// Verify all three formats remain capturable after session exit.
	for _, format := range []string{"text", "vt", "html"} {
		exited, err := s.Capture(format, false, false)
		if err != nil {
			t.Fatalf("Capture(%q) after exit: %v", format, err)
		}
		if !strings.Contains(exited.GetText(), "RED_HEADER") || !strings.Contains(exited.GetText(), "line-30") {
			t.Errorf("Capture(%q) after exit missing expected text: %q", format, exited.GetText())
		}
	}
}
