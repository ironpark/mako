package spec

import (
	"errors"
	"maps"
	"testing"
)

func TestParseAndFormatEnvEquivalenceAndRoundTrip(t *testing.T) {
	// Distinct textual spellings that must read as the exact same map.
	forms := []string{
		"FOO=bar\nNUM=42\nWIN=C:\\Program Files\\Tool",
		"  # comment\n\nNUM = \"42\" \nFOO = 'bar'\nWIN=\"C:\\Program Files\\Tool\" # path\n",
		"WIN='C:\\Program Files\\Tool'\r\nFOO=\"bar\"\r\nNUM=42\r\n",
	}
	want := map[string]string{
		"FOO": "bar",
		"NUM": "42",
		"WIN": `C:\Program Files\Tool`,
	}
	for i, in := range forms {
		got, err := ParseEnv(in)
		if err != nil {
			t.Fatalf("form %d ParseEnv error: %v", i, err)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("form %d got %#v, want %#v", i, got, want)
		}
	}

	// Bijection across tricky values (leading/trailing spaces, literal quotes,
	// backslashes, newlines, tabs, # in unquoted URLs/refs, empty values).
	tricky := map[string]string{
		"EMPTY":         "",
		"PLAIN":         "value",
		"HASH_REF":      "op://vault/item#section",
		"LEADING_SPACE": "  padded",
		"TRAIL_SPACE":   "padded  ",
		"DQUOTED":       `"already quoted"`,
		"SQUOTED":       `'single quoted'`,
		"MULTILINE":     "line 1\nline 2\r\n\tend",
		"BACKSLASH_END": `C:\new\path `,
		"WIN_UNQUOTED":  `C:\new\path`,
	}
	formatted := FormatEnv(tricky)
	roundTrip, err := ParseEnv(formatted)
	if err != nil {
		t.Fatalf("round-trip ParseEnv(%q) failed: %v", formatted, err)
	}
	if !maps.Equal(roundTrip, tricky) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v\ntext:\n%s", roundTrip, tricky, formatted)
	}
}

func TestParseEnvRejectsMalformedLines(t *testing.T) {
	bad := []struct {
		in       string
		wantLine int
		unclosed rune
	}{
		{"NO_EQUALS", 1, 0},
		{"A=1\n=val", 2, 0},
		{"BAD KEY=val", 1, 0},
		{"A=\"unterminated", 1, '"'},
		{"A='unterminated", 1, '\''},
		{"A=\" trailing\\", 1, '"'},
		{"A=\"closed\" extra", 1, 0},
		{"A='closed' extra", 1, 0},
	}
	for _, tc := range bad {
		_, err := ParseEnv(tc.in)
		if err == nil {
			t.Errorf("ParseEnv(%q) succeeded; want error", tc.in)
			continue
		}
		var perr *EnvParseError
		if !errors.As(err, &perr) {
			t.Errorf("ParseEnv(%q) err = %T (%v); want *EnvParseError", tc.in, err, err)
			continue
		}
		if perr.Line != tc.wantLine || perr.Unclosed != tc.unclosed {
			t.Errorf("ParseEnv(%q) = %+v; want line=%d unclosed=%q", tc.in, perr, tc.wantLine, tc.unclosed)
		}
	}
}
