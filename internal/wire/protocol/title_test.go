package protocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTitlesLoseTheirSpinner(t *testing.T) {
	for in, want := range map[string]string{
		"✳ Fix the login": "Fix the login",
		"⠋ Thinking":      "Thinking",
		"◐ ◑ 제외된 항목":      "제외된 항목",
		"* Claude Code":   "Claude Code",
		"plain title":     "plain title",
		"v1.2 · release":  "v1.2 · release",
	} {
		if got := BareTitle(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestCleanTitle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "   \n\t  ", want: ""},
		{in: "/help", want: ""},
		{in: "/clear", want: ""},
		{in: "!git status", want: ""},
		{in: "---\n===\n***", want: ""},
		{in: "//review src/auth.go", want: "review src/auth.go"},
		{in: "  ##   Fix   OAuth   token refresh race.  \nMore details below.", want: "Fix OAuth token refresh race"},
		{in: "- `Add mako skill setup/status/remove`", want: "Add mako skill setup/status/remove"},
		{in: "Title: \"Implement WebSocket reconnect backoff\"", want: "Implement WebSocket reconnect backoff"},
		{in: "[Mako project task: parent session s1.]\n\nAudit SQLite migration locking", want: "Audit SQLite migration locking"},
		{in: "```markdown\n# Build external hook installer\n```", want: "Build external hook installer"},
		{in: "◐ 세션 자동 이름 지정 기능 추가하기.", want: "세션 자동 이름 지정 기능 추가하기"},
		{
			in:   "Implement deterministic automatic session naming fallback when no lightweight text model is configured on this daemon",
			want: "Implement deterministic automatic session naming fallback…",
		},
	}
	for _, tc := range cases {
		got := CleanTitle(tc.in)
		if got != tc.want {
			t.Errorf("CleanTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if n := utf8.RuneCountInString(got); n > maxCleanTitleRunes {
			t.Errorf("CleanTitle(%q) length = %d runes > %d", tc.in, n, maxCleanTitleRunes)
		}
		if strings.ContainsAny(got, "\r\n\t") {
			t.Errorf("CleanTitle(%q) contains control whitespace: %q", tc.in, got)
		}
	}
}
