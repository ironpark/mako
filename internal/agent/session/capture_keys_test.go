package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseAndEncodeNamedKeys(t *testing.T) {
	t.Parallel()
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
		{token: "Ctrl+A", want: []byte{0x01}},
		{token: "Ctrl+C", want: []byte{0x03}},
		{token: "C-c", want: []byte{0x03}},
		{token: "^C", want: []byte{0x03}},
		{token: "Ctrl+D", want: []byte{0x04}},
		{token: "Ctrl+L", want: []byte{0x0c}},
		{token: "Ctrl+Space", want: []byte{0x00}},
		{token: "Ctrl+\\", want: []byte{0x1c}},
		{token: "Ctrl+]", want: []byte{0x1d}},
		{token: "Ctrl+Shift+6", want: []byte{0x1e}},
		{token: "Ctrl+^", want: []byte{0x1e}},
		{token: "Ctrl+Shift+-", want: []byte{0x1f}},
		{token: "Ctrl+_", want: []byte{0x1f}},
		{token: "Ctrl+Shift+2", want: []byte{0x00}},
		{token: "Ctrl+@", want: []byte{0x00}},
		{token: "Alt+x", want: []byte("\x1bx")},
		{token: "M-x", want: []byte("\x1bx")},
		{token: "Alt+A", want: []byte("\x1bA")},
		{token: "Alt+Shift+a", want: []byte("\x1bA")},
		{token: "a", want: []byte("a")},
		{token: "A", want: []byte("A")},
		{token: "Shift+a", want: []byte("A")},
		{token: "Shift+-", want: []byte("_")},
		{token: "Shift+2", want: []byte("@")},
		{token: ":", want: []byte(":")},
		{token: "+", want: []byte("+")},
		{token: "-", want: []byte("-")},
		{token: "plus", want: []byte("+")},
		{token: "minus", want: []byte("-")},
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
}

func TestParseAndEncodeCaretNotation(t *testing.T) {
	t.Parallel()
	legacy, err := gostty.New(80, 24)
	if err != nil {
		t.Fatalf("gostty.New legacy: %v", err)
	}
	defer legacy.Close()

	kittyTerm, err := gostty.New(80, 24)
	if err != nil {
		t.Fatalf("gostty.New kitty: %v", err)
	}
	defer kittyTerm.Close()
	_, _ = kittyTerm.Write([]byte("\x1b[>31u"))

	// Full C0 range: ^@ (0x00) through ^_ (0x1f), plus ^? (0x7f).
	for b := byte('@'); b <= '_'; b++ {
		tok := "^" + string(b)
		want := []byte{b - '@'}
		t.Run(tok, func(t *testing.T) {
			ev, text, err := ParseKeyToken(tok)
			if err != nil {
				t.Fatalf("ParseKeyToken(%q): %v", tok, err)
			}
			var legBuf bytes.Buffer
			if err := encodeKeyToken(&legBuf, legacy.Terminal(), ev, text); err != nil {
				t.Fatalf("legacy encodeKeyToken(%q): %v", tok, err)
			}
			if !bytes.Equal(legBuf.Bytes(), want) {
				t.Errorf("legacy %q = %x, want %x", tok, legBuf.Bytes(), want)
			}
			var kittyBuf bytes.Buffer
			if err := encodeKeyToken(&kittyBuf, kittyTerm.Terminal(), ev, text); err != nil {
				t.Fatalf("kitty encodeKeyToken(%q): %v", tok, err)
			}
			if kittyBuf.Len() == 0 {
				t.Errorf("kitty %q encoded to 0 bytes", tok)
			}
		})
	}

	// Lowercase ^a..^z map to the same C0 bytes 0x01..0x1a.
	for b := byte('a'); b <= 'z'; b++ {
		tok := "^" + string(b)
		want := []byte{b - 'a' + 1}
		ev, text, err := ParseKeyToken(tok)
		if err != nil {
			t.Fatalf("ParseKeyToken(%q): %v", tok, err)
		}
		var legBuf bytes.Buffer
		if err := encodeKeyToken(&legBuf, legacy.Terminal(), ev, text); err != nil {
			t.Fatalf("legacy encodeKeyToken(%q): %v", tok, err)
		}
		if !bytes.Equal(legBuf.Bytes(), want) {
			t.Errorf("legacy %q = %x, want %x", tok, legBuf.Bytes(), want)
		}
	}

	// ^? maps to DEL (0x7f) in legacy mode and a valid Kitty sequence in Kitty mode.
	ev, text, err := ParseKeyToken("^?")
	if err != nil {
		t.Fatalf("ParseKeyToken(^?): %v", err)
	}
	var legBuf, kittyBuf bytes.Buffer
	if err := encodeKeyToken(&legBuf, legacy.Terminal(), ev, text); err != nil {
		t.Fatalf("legacy encodeKeyToken(^?): %v", err)
	}
	if !bytes.Equal(legBuf.Bytes(), []byte{0x7f}) {
		t.Errorf("legacy ^? = %x, want 7f", legBuf.Bytes())
	}
	if err := encodeKeyToken(&kittyBuf, kittyTerm.Terminal(), ev, text); err != nil {
		t.Fatalf("kitty encodeKeyToken(^?): %v", err)
	}
	if kittyBuf.Len() == 0 {
		t.Errorf("kitty ^? encoded to 0 bytes")
	}
}

func TestParseAndEncodeKittyMode(t *testing.T) {
	t.Parallel()
	kitty5, err := gostty.New(80, 24)
	if err != nil {
		t.Fatalf("gostty.New kitty5: %v", err)
	}
	defer kitty5.Close()
	_, _ = kitty5.Write([]byte("\x1b[>5u"))

	kitty31, err := gostty.New(80, 24)
	if err != nil {
		t.Fatalf("gostty.New kitty31: %v", err)
	}
	defer kitty31.Close()
	_, _ = kitty31.Write([]byte("\x1b[>31u"))

	cases := []struct {
		token  string
		want5  string
		want31 string
	}{
		{token: "Alt+x", want5: "\x1b[120;3u", want31: "\x1b[120;3u"},
		{token: "Alt+A", want5: "\x1b[97:65;4u", want31: "\x1b[97:65;4u"},
		{token: "Alt+Space", want5: "\x1b[32;3u", want31: "\x1b[32;3u"},
		{token: "Alt+!", want5: "\x1b[49:33;4u", want31: "\x1b[49:33;4u"},
		{token: "Alt+Shift+x", want5: "\x1b[120:88;4u", want31: "\x1b[120:88;4u"},
		{token: "Ctrl+A", want5: "\x1b[97;5u", want31: "\x1b[97;5u"},
		{token: "Ctrl+C", want5: "\x1b[99;5u", want31: "\x1b[99;5u"},
		{token: "Ctrl+]", want5: "\x1b[93;5u", want31: "\x1b[93;5u"},
		{token: "Ctrl+\\", want5: "\x1b[92;5u", want31: "\x1b[92;5u"},
		{token: "Ctrl+Shift+-", want5: "\x1b[45:95;6u", want31: "\x1b[45:95;6u"},
		{token: "Ctrl+Shift+2", want5: "\x1b[50:64;6u", want31: "\x1b[50:64;6u"},
		{token: "Ctrl+@", want5: "\x1b[50:64;6u", want31: "\x1b[50:64;6u"},
		{token: "Ctrl+Space", want5: "\x1b[32;5u", want31: "\x1b[32;5u"},
		{token: "Super+a", want5: "\x1b[97;9u", want31: "\x1b[97;9u"},
	}

	for _, tc := range cases {
		t.Run(tc.token, func(t *testing.T) {
			ev, text, err := ParseKeyToken(tc.token)
			if err != nil {
				t.Fatalf("ParseKeyToken(%q): %v", tc.token, err)
			}
			var b5, b31 bytes.Buffer
			if err := encodeKeyToken(&b5, kitty5.Terminal(), ev, text); err != nil {
				t.Fatalf("kitty5 encodeKeyToken(%q): %v", tc.token, err)
			}
			if b5.String() != tc.want5 {
				t.Errorf("kitty5 %q = %q, want %q", tc.token, b5.String(), tc.want5)
			}
			if err := encodeKeyToken(&b31, kitty31.Terminal(), ev, text); err != nil {
				t.Fatalf("kitty31 encodeKeyToken(%q): %v", tc.token, err)
			}
			if b31.String() != tc.want31 {
				t.Errorf("kitty31 %q = %q, want %q", tc.token, b31.String(), tc.want31)
			}
		})
	}

	// Standalone flag 16 (AssociatedText) and flag 17 (Disambiguate | AssociatedText)
	// omit AlternateKeys (flag 4), so Alt+A encodes without :65 and without ;65 text.
	for _, seq := range []string{"\x1b[>16u", "\x1b[>17u"} {
		vt, err := gostty.New(80, 24)
		if err != nil {
			t.Fatalf("gostty.New(%q): %v", seq, err)
		}
		_, _ = vt.Write([]byte(seq))
		for _, tc := range []struct {
			token string
			want  string
		}{
			{token: "Alt+x", want: "\x1b[120;3u"},
			{token: "Alt+A", want: "\x1b[97;4u"},
			{token: "Alt+Space", want: "\x1b[32;3u"},
			{token: "Alt+!", want: "\x1b[49;4u"},
			{token: "Alt+Shift+x", want: "\x1b[120;4u"},
		} {
			ev, text, err := ParseKeyToken(tc.token)
			if err != nil {
				t.Fatalf("ParseKeyToken(%q): %v", tc.token, err)
			}
			var buf bytes.Buffer
			if err := encodeKeyToken(&buf, vt.Terminal(), ev, text); err != nil {
				t.Fatalf("%q encodeKeyToken(%q): %v", seq, tc.token, err)
			}
			if buf.String() != tc.want {
				t.Errorf("%q %q = %q, want %q", seq, tc.token, buf.String(), tc.want)
			}
		}
		vt.Close()
	}

	// Direct unit checks on kittyWithoutText edge cases.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "\x1b[120;3;120u", want: "\x1b[120;3u"},
		{in: "\x1b[97:65;4;65u", want: "\x1b[97:65;4u"},
		{in: "\x1b[120;;120u", want: "\x1b[120u"},
		{in: "\x1b[3;3;120~", want: "\x1b[3;3~"},
		{in: "\x1b[3;;120~", want: "\x1b[3~"},
		{in: "\x1b[120;3u", want: "\x1b[120;3u"},
		{in: "\x1b[120u", want: "\x1b[120u"},
		{in: "\x1b[1;3A", want: "\x1b[1;3A"},
		{in: "\x1bx", want: "\x1bx"},
	} {
		if got := string(kittyWithoutText([]byte(tc.in))); got != tc.want {
			t.Errorf("kittyWithoutText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAltKeysInLegacyModes(t *testing.T) {
	t.Parallel()
	legacyModes := []struct {
		name string
		seq  string
	}{
		{name: "mode1036_on", seq: "\x1b[?1036h"},
		{name: "mode1036_off", seq: "\x1b[?1036l"},
	}
	legacyCases := []struct {
		token   string
		want    string
		wantErr bool
	}{
		{token: "Alt+x", want: "\x1bx"},
		{token: "Alt+A", want: "\x1bA"},
		{token: "Alt+Space", want: "\x1b "},
		{token: "Ctrl+Alt+x", want: "\x1b\x18"},
		{token: "Alt+Super+x", wantErr: true},
	}

	for _, mode := range legacyModes {
		t.Run(mode.name, func(t *testing.T) {
			vt, err := gostty.New(80, 24)
			if err != nil {
				t.Fatalf("gostty.New: %v", err)
			}
			defer vt.Close()
			_, _ = vt.Write([]byte(mode.seq))

			for _, tc := range legacyCases {
				t.Run(tc.token, func(t *testing.T) {
					ev, text, err := ParseKeyToken(tc.token)
					if err != nil {
						t.Fatalf("ParseKeyToken(%q): %v", tc.token, err)
					}
					var buf bytes.Buffer
					err = encodeKeyToken(&buf, vt.Terminal(), ev, text)
					if tc.wantErr {
						if !errors.Is(err, errNoKeyEncoding) {
							t.Errorf("encodeKeyToken(%q) = (%q, %v), want errNoKeyEncoding", tc.token, buf.String(), err)
						}
						return
					}
					if err != nil {
						t.Fatalf("encodeKeyToken(%q): %v", tc.token, err)
					}
					if buf.String() != tc.want {
						t.Errorf("encodeKeyToken(%q) = %q, want %q", tc.token, buf.String(), tc.want)
					}
				})
			}
		})
	}

	t.Run("modifyOtherKeys2", func(t *testing.T) {
		vt, err := gostty.New(80, 24)
		if err != nil {
			t.Fatalf("gostty.New: %v", err)
		}
		defer vt.Close()
		_, _ = vt.Write([]byte("\x1b[>4;2m"))

		mok2Cases := []struct {
			token   string
			want    string
			wantErr bool
		}{
			{token: "Alt+x", want: "\x1b[27;3;120~"},
			{token: "Alt+A", want: "\x1b[27;4;65~"},
			{token: "Alt+Space", want: "\x1b[27;3;32~"},
			{token: "Alt+!", want: "\x1b[27;4;33~"},
			{token: "Ctrl+Alt+x", want: "\x1b[27;7;120~"},
			{token: "Alt+Super+x", wantErr: true},
		}
		for _, tc := range mok2Cases {
			t.Run(tc.token, func(t *testing.T) {
				ev, text, err := ParseKeyToken(tc.token)
				if err != nil {
					t.Fatalf("ParseKeyToken(%q): %v", tc.token, err)
				}
				var buf bytes.Buffer
				err = encodeKeyToken(&buf, vt.Terminal(), ev, text)
				if tc.wantErr {
					if !errors.Is(err, errNoKeyEncoding) {
						t.Errorf("encodeKeyToken(%q) = (%q, %v), want errNoKeyEncoding", tc.token, buf.String(), err)
					}
					return
				}
				if err != nil {
					t.Fatalf("encodeKeyToken(%q): %v", tc.token, err)
				}
				if buf.String() != tc.want {
					t.Errorf("encodeKeyToken(%q) = %q, want %q", tc.token, buf.String(), tc.want)
				}
			})
		}
	})
}

func TestEncodeNamedKeysZeroByteReturnsError(t *testing.T) {
	t.Parallel()
	s, err := StartHeadless(Spec{ID: "keys-zero", NodeID: "local", Agent: "shell", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)

	// Super+a has no encoding in legacy terminal keyboard mode and must error
	// rather than silently dropping to 0 bytes.
	got, err := s.EncodeNamedKeys([]string{"Super+a"})
	if err == nil {
		t.Fatalf("EncodeNamedKeys(Super+a) = %q, want error in legacy mode", got)
	}
	if !strings.Contains(err.Error(), `"Super+a"`) || !strings.Contains(err.Error(), "no encoding") {
		t.Errorf("unexpected error message: %v", err)
	}

	// Direct encodeKeyToken must also report errNoKeyEncoding.
	ev, text, err := ParseKeyToken("Super+a")
	if err != nil {
		t.Fatalf("ParseKeyToken(Super+a): %v", err)
	}
	var buf bytes.Buffer
	if err := encodeKeyToken(&buf, s.term.Terminal(), ev, text); !errors.Is(err, errNoKeyEncoding) {
		t.Errorf("encodeKeyToken(Super+a) err = %v, want errNoKeyEncoding", err)
	}

	// Once Kitty keyboard protocol is enabled, Super+a encodes cleanly.
	s.FeedVirtual([]byte("\x1b[>31u"))
	got, err = s.EncodeNamedKeys([]string{"Super+a"})
	if err != nil {
		t.Fatalf("EncodeNamedKeys(Super+a) in Kitty mode: %v", err)
	}
	if string(got) != "\x1b[97;9u" {
		t.Errorf("Kitty Super+a = %q, want %q", got, "\x1b[97;9u")
	}
}

func FuzzParseKeyToken(f *testing.F) {
	for _, seed := range []string{
		"", " ", "Enter", "Ctrl+C", "C-d", "M-x", "Shift+Tab", "BTab",
		"^@", "^A", "^C", "^I", "^M", "^[", "^\\", "^]", "^^", "^_", "^?",
		"+", "-", "plus", "minus", "Ctrl++", "Ctrl+-", "Ctrl+Shift+-",
		"Ctrl+Shift+2", "Ctrl+@", "Ctrl+]", "Ctrl+\\", "Alt+A", "Super+a",
		"F12", "shiftleft", "unknown", "Ctrl+",
	} {
		f.Add(seed)
	}

	legacy, err := gostty.New(80, 24)
	if err != nil {
		f.Fatalf("gostty.New legacy: %v", err)
	}
	f.Cleanup(func() { legacy.Close() })

	kittyTerm, err := gostty.New(80, 24)
	if err != nil {
		f.Fatalf("gostty.New kitty: %v", err)
	}
	f.Cleanup(func() { kittyTerm.Close() })
	_, _ = kittyTerm.Write([]byte("\x1b[>31u"))

	f.Fuzz(func(t *testing.T, tok string) {
		ev, text, err := ParseKeyToken(tok)
		if err != nil {
			return
		}
		for _, mode := range []struct {
			name string
			term *gostty.Terminal
		}{
			{"legacy", legacy.Terminal()},
			{"kitty", kittyTerm.Terminal()},
		} {
			var buf bytes.Buffer
			encErr := encodeKeyToken(&buf, mode.term, ev, text)
			if encErr == nil && buf.Len() == 0 {
				t.Fatalf("ParseKeyToken(%q) succeeded but %s encodeKeyToken produced 0 bytes with nil error (ev=%+v text=%q)",
					tok, mode.name, ev, text)
			}
		}
	})
}

func FuzzAltKeyEncoding(f *testing.F) {
	for _, seed := range []struct {
		ch    byte
		mods  uint8
		flags uint8
	}{
		{'x', 0, 0},
		{'A', 0, 31},
		{' ', 0, 16},
		{'!', 1, 17},
		{'x', 2, 5},
		{'x', 4, 0},
		{'@', 3, 21},
		{'+', 0, 31},
		{'-', 1, 20},
	} {
		f.Add(seed.ch, seed.mods, seed.flags)
	}

	var vts [32]*gostty.Session
	for i := range vts {
		vt, err := gostty.New(80, 24)
		if err != nil {
			f.Fatalf("gostty.New(%d): %v", i, err)
		}
		if i != 0 {
			fmt.Fprintf(vt, "\x1b[>%du", i)
		}
		vts[i] = vt
	}
	f.Cleanup(func() {
		for _, vt := range vts {
			vt.Close()
		}
	})

	f.Fuzz(func(t *testing.T, ch byte, modBits uint8, rawFlags uint8) {
		ascii := byte(0x20 + int(ch)%95)
		kf := rawFlags & 31

		var tok strings.Builder
		tok.WriteString("Alt+")
		if modBits&1 != 0 {
			tok.WriteString("Shift+")
		}
		if modBits&2 != 0 {
			tok.WriteString("Ctrl+")
		}
		if modBits&4 != 0 {
			tok.WriteString("Super+")
		}
		if ascii == ' ' {
			tok.WriteString("Space")
		} else {
			tok.WriteByte(ascii)
		}

		ev, text, err := ParseKeyToken(tok.String())
		if err != nil {
			t.Fatalf("ParseKeyToken(%q): %v", tok.String(), err)
		}

		var buf bytes.Buffer
		encErr := encodeKeyToken(&buf, vts[kf].Terminal(), ev, text)

		// Property 1: Alt key encoding is identical for flags f and f &^ 16.
		// Note: pushing standalone flag 16 activates Kitty mode with implicit
		// Disambiguate (flag 1), so its non-AssociatedText peer is flag 1 rather
		// than legacy mode 0.
		baseFlags := kf &^ 16
		if kf == 16 {
			baseFlags = 1
		}
		var baseBuf bytes.Buffer
		baseErr := encodeKeyToken(&baseBuf, vts[baseFlags].Terminal(), ev, text)
		if (encErr == nil) != (baseErr == nil) || !bytes.Equal(buf.Bytes(), baseBuf.Bytes()) {
			t.Fatalf("flags=%d vs baseFlags=%d mismatch for %q: (%q, %v) vs (%q, %v)",
				kf, baseFlags, tok.String(), buf.String(), encErr, baseBuf.String(), baseErr)
		}

		// Property 2: In Kitty mode (kf != 0), Alt key output succeeds and has
		// no 3rd ';' parameter.
		if kf != 0 {
			if encErr != nil {
				t.Fatalf("kitty flags=%d encodeKeyToken(%q): %v", kf, tok.String(), encErr)
			}
			if bytes.Count(buf.Bytes(), []byte{';'}) > 1 {
				t.Fatalf("kitty flags=%d %q emitted 3rd parameter: %q", kf, tok.String(), buf.String())
			}
		}

		// Property 3: In normal legacy mode (kf == 0, no modifyOtherKeys2),
		// Alt+<char> (without Ctrl/Super) equals "\x1b" + text.
		if kf == 0 && !ev.Mods.Ctrl && !ev.Mods.Super {
			if encErr != nil {
				t.Fatalf("legacy encodeKeyToken(%q): %v", tok.String(), encErr)
			}
			want := "\x1b" + text
			if buf.String() != want {
				t.Fatalf("legacy %q = %q, want %q", tok.String(), buf.String(), want)
			}
		}
	})
}

func FuzzKittyWithoutText(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(""),
		[]byte("\x1b["),
		[]byte("\x1b[u"),
		[]byte("\x1b[120u"),
		[]byte("\x1b[120;3u"),
		[]byte("\x1b[120;3;120u"),
		[]byte("\x1b[120;;120u"),
		[]byte("\x1b[97:65;4;65u"),
		[]byte("\x1b[3;3;120~"),
		[]byte("\x1b[3;;120~"),
		[]byte("\x1b[1;2;3;4u"),
		[]byte("\x1b[;;u"),
		[]byte("\x1b[1;3;120A"),
		[]byte("\x1b[1;2u\x1b[3;4u"),
		[]byte("\x1bx"),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, b []byte) {
		orig := append([]byte(nil), b...)
		got := kittyWithoutText(b)
		if !bytes.Equal(b, orig) {
			t.Fatalf("kittyWithoutText mutated input: %q -> %q", orig, b)
		}
		if len(got) > len(b) {
			t.Fatalf("kittyWithoutText(%q) increased length: %q", b, got)
		}
		again := kittyWithoutText(got)
		if !bytes.Equal(again, got) {
			t.Fatalf("kittyWithoutText not idempotent: f(%q)=%q, f(f(%q))=%q", b, got, b, again)
		}
		if !bytes.Equal(got, b) {
			if len(b) < 4 || b[0] != '\x1b' || b[1] != '[' {
				t.Fatalf("modified non-CSI input %q -> %q", b, got)
			}
			final := b[len(b)-1]
			if final != 'u' && final != '~' {
				t.Fatalf("modified non-u/tilde CSI input %q -> %q", b, got)
			}
			params := b[2 : len(b)-1]
			if bytes.Count(params, []byte{';'}) < 2 {
				t.Fatalf("modified CSI with < 3 parameters %q -> %q", b, got)
			}
		}
	})
}

func TestCaptureFormatsScreenScrollbackAndExited(t *testing.T) {
	t.Parallel()
	// Include ANSI color, a soft-wrapped line longer than 40 cols, and 30 lines of scrollback.
	longLine := "WRAP_START_" + strings.Repeat("0123456789", 5) + "_WRAP_END"
	cmd := fmt.Sprintf(
		`printf '\033[31mRED_HEADER\033[0m\n%s\n'; for i in $(seq 1 30); do printf 'line-%%02d\n' "$i"; done; read dummy`,
		longLine,
	)
	s, err := Start(Spec{
		ID:      "cap-1",
		NodeID:  "local",
		Agent:   "shell",
		Command: []string{"sh", "-c", cmd},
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

	// Capture every combination while live so we can verify exited replay matches exactly.
	type combo struct {
		format     string
		screenOnly bool
		unwrap     bool
	}
	var combos []combo
	for _, format := range []string{"text", "vt", "html"} {
		for _, screenOnly := range []bool{false, true} {
			for _, unwrap := range []bool{false, true} {
				combos = append(combos, combo{format: format, screenOnly: screenOnly, unwrap: unwrap})
			}
		}
	}

	liveResults := make(map[combo]string, len(combos))
	for _, c := range combos {
		res, err := s.Capture(c.format, c.screenOnly, c.unwrap)
		if err != nil {
			t.Fatalf("live Capture(%+v): %v", c, err)
		}
		liveResults[c] = res.GetText()
	}

	// Sanity checks on live captures.
	fullText := liveResults[combo{"text", false, false}]
	if !strings.Contains(fullText, "RED_HEADER") || !strings.Contains(fullText, "line-30") {
		t.Fatalf("full text capture missing scrollback or bottom line:\n%s", fullText)
	}
	if strings.Contains(fullText, longLine) {
		t.Errorf("wrapped capture unexpectedly joined long line without unwrap")
	}
	unwrappedText := liveResults[combo{"text", false, true}]
	if !strings.Contains(unwrappedText, longLine) {
		t.Errorf("unwrapped capture missing joined long line:\n%s", unwrappedText)
	}

	screenText := liveResults[combo{"text", true, false}]
	if strings.Contains(screenText, "RED_HEADER") {
		t.Errorf("screen-only capture unexpectedly included scrollback header:\n%s", screenText)
	}
	if !strings.Contains(screenText, "line-30") {
		t.Errorf("screen-only capture missing visible bottom line:\n%s", screenText)
	}

	if !strings.Contains(liveResults[combo{"vt", false, false}], "\x1b[") {
		t.Errorf("vt capture missing escape sequences")
	}
	if !strings.Contains(liveResults[combo{"html", false, false}], "<") {
		t.Errorf("html capture missing HTML markup")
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

	// After exit, every format/screenOnly/unwrap combination must match the live capture
	// (accounting for the Enter newline echoed by the PTY when read consumed Enter).
	// Wait: Enter is not echoed after `read` exits or adds at most one blank line; check
	// all structural invariants and use a headless session test for strict byte equality.
	for _, c := range combos {
		exited, err := s.Capture(c.format, c.screenOnly, c.unwrap)
		if err != nil {
			t.Fatalf("exited Capture(%+v): %v", c, err)
		}
		if c.screenOnly {
			if strings.Contains(exited.GetText(), "RED_HEADER") {
				t.Errorf("exited screen-only Capture(%+v) included scrollback header", c)
			}
			if !strings.Contains(exited.GetText(), "line-30") {
				t.Errorf("exited screen-only Capture(%+v) missing line-30: %q", c, exited.GetText())
			}
		} else {
			if !strings.Contains(exited.GetText(), "RED_HEADER") || !strings.Contains(exited.GetText(), "line-30") {
				t.Errorf("exited Capture(%+v) missing expected text", c)
			}
		}
		if c.format == "text" && !c.screenOnly {
			if c.unwrap && !strings.Contains(exited.GetText(), longLine) {
				t.Errorf("exited unwrapped Capture(%+v) did not unwrap long line:\n%s", c, exited.GetText())
			}
			if !c.unwrap && strings.Contains(exited.GetText(), longLine) {
				t.Errorf("exited wrapped Capture(%+v) unexpectedly unwrapped long line", c)
			}
		}
	}
}

func TestCaptureExitedByteIdenticalToLive(t *testing.T) {
	t.Parallel()
	s, err := StartHeadless(Spec{ID: "cap-exact", NodeID: "local", Agent: "shell", Cols: 20, Rows: 5})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	s.SetColors(&protocol.TerminalColors{
		Foreground: 0x112233,
		Background: 0x445566,
		Palette:    []uint32{0x000000, 0xaabbcc},
		Dark:       true,
	})
	longLine := "WRAPPED_0123456789_ABCDEFGHIJ_END"
	s.FeedVirtual([]byte(
		"\x1b[31mCOLOR_TOP\x1b[0m\r\n" +
			longLine + "\r\n" +
			"row-1\r\nrow-2\r\nrow-3\r\nrow-4\r\nrow-5\r\n",
	))

	type combo struct {
		format     string
		screenOnly bool
		unwrap     bool
	}
	var combos []combo
	for _, format := range []string{"text", "vt", "html"} {
		for _, screenOnly := range []bool{false, true} {
			for _, unwrap := range []bool{false, true} {
				combos = append(combos, combo{format: format, screenOnly: screenOnly, unwrap: unwrap})
			}
		}
	}

	live := make(map[combo]string, len(combos))
	for _, c := range combos {
		res, err := s.Capture(c.format, c.screenOnly, c.unwrap)
		if err != nil {
			t.Fatalf("live Capture(%+v): %v", c, err)
		}
		live[c] = res.GetText()
	}

	s.ExitHeadless(0)

	for _, c := range combos {
		exited, err := s.Capture(c.format, c.screenOnly, c.unwrap)
		if err != nil {
			t.Fatalf("exited Capture(%+v): %v", c, err)
		}
		if exited.GetText() != live[c] {
			t.Errorf("exited Capture(%+v) differed from live:\ngot:  %q\nwant: %q", c, exited.GetText(), live[c])
		}
	}
}

func TestCaptureExitedEmptyAndZeroDimensions(t *testing.T) {
	t.Parallel()
	s := &Session{
		spec:  Spec{ID: "empty-exited", Cols: 0, Rows: 0},
		state: protocol.StateExited,
	}
	for _, format := range []string{"text", "vt", "html"} {
		res, err := s.Capture(format, true, true)
		if err != nil {
			t.Fatalf("Capture(%q) on empty exited session: %v", format, err)
		}
		if res.GetText() != "" {
			t.Errorf("Capture(%q) text = %q, want empty", format, res.GetText())
		}
	}

	// Non-empty VT with zero cols/rows must fall back safely to 80x24.
	s.finalCaptureVT = "fallback-line\r\nsecond-line"
	res, err := s.Capture("text", false, false)
	if err != nil {
		t.Fatalf("Capture with zero cols/rows fallback: %v", err)
	}
	if !strings.Contains(res.GetText(), "fallback-line") || !strings.Contains(res.GetText(), "second-line") {
		t.Errorf("unexpected fallback capture text: %q", res.GetText())
	}
}

func TestCaptureFrameSizeLimit(t *testing.T) {
	t.Parallel()
	oversized := &protocol.CapturedScreen{
		SessionId: "big",
		Format:    protocol.CaptureFormatHTML,
		Text:      strings.Repeat("x", protocol.MaxFrameSize),
	}
	err := checkCaptureSize(oversized)
	if err == nil {
		t.Fatal("expected error for oversized capture")
	}
	if !strings.Contains(err.Error(), "-screen") || !strings.Contains(err.Error(), "-format text") {
		t.Errorf("error missing narrowing hint: %v", err)
	}

	// Verify Capture itself rejects an oversized rendered output on an exited session
	// while still succeeding when narrowed with -screen or -format text.
	s := &Session{
		spec:           Spec{ID: "big-exited", Cols: 200, Rows: 24},
		state:          protocol.StateExited,
		finalCaptureVT: strings.Repeat("\x1b[1;3;4;38;2;1;2;3;48;2;9;8;7mA\x1b[0;38;2;4;5;6;48;2;1;2;3mB", 150000),
	}
	if _, err := s.Capture("html", false, false); err == nil {
		t.Fatal("expected Capture(html) exceeding MaxFrameSize to fail")
	} else if !strings.Contains(err.Error(), "-screen") || !strings.Contains(err.Error(), "-format text") {
		t.Errorf("unexpected frame-size error: %v", err)
	}
	if _, err := s.Capture("html", true, false); err != nil {
		t.Errorf("narrowed Capture(html, screenOnly=true) failed: %v", err)
	}
	if _, err := s.Capture("text", false, false); err != nil {
		t.Errorf("narrowed Capture(text) failed: %v", err)
	}
}

func TestCaptureExitedConcurrentReplayNoDeadlockOrRace(t *testing.T) {
	t.Parallel()
	s, err := StartHeadless(Spec{ID: "cap-race", NodeID: "local", Agent: "shell", Cols: 40, Rows: 10})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	var payload strings.Builder
	for i := range 200 {
		fmt.Fprintf(&payload, "\x1b[32mline-%03d\x1b[0m %s\r\n", i, strings.Repeat("a", 50))
	}
	s.FeedVirtual([]byte(payload.String()))
	s.ExitHeadless(0)

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			formats := []string{"text", "vt", "html"}
			for j := range 5 {
				res, err := s.Capture(formats[(idx+j)%len(formats)], j%2 == 0, j%3 == 0)
				if err != nil {
					t.Errorf("Capture failed: %v", err)
					return
				}
				if res.GetText() == "" {
					t.Errorf("Capture returned empty text")
					return
				}
			}
		}(i)
	}
	wg.Go(func() {
		for range 50 {
			_ = s.Info()
			_, _ = s.Snapshot(false)
			_, _ = s.Snapshot(true)
		}
	})
	wg.Wait()
}
