package protocol

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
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
		{in: "[Mako project task: parent session s1\nmultiline header.]\n\nFix multiline wrapper", want: "Fix multiline wrapper"},
		{in: "[Mako task from the plugin ci-helper: code the user installed.]\n\nInvestigate flaky lint step", want: "Investigate flaky lint step"},
		{in: "[Mako meta prompt //review]\nReview authentication middleware", want: "Review authentication middleware"},
		{in: "[Mako template //audit]\nAudit token expiry handling", want: "Audit token expiry handling"},
		{in: "[Mako team review: you lead these agents.]\n- Builder: Implement feature X", want: "Builder: Implement feature X"},
		{in: "[Mako message 7 from the user, sent from the Mako window while you worked. Answer in your reply, as you would to the user.]\nUse any free port", want: "Use any free port"},
		// Pure Mako system/peer/plugin/worktree/handoff envelopes must return "".
		{in: "[Mako worktree setup] Running repository setup_cmd in /tmp/wt (branch feat).", want: ""},
		{in: "[Mako worktree promotion] This session moved from main checkout /repo to git worktree /repo-wt on branch feat.", want: ""},
		{in: "[Mako message 12 from session ab12 (Reviewer). Answer with send_message to ab12 if it asks for one.]\nLooks good.\n\n## Summary\n- All good", want: ""},
		{in: "[Mako message 14 from the plugin ci-status: code the user installed, not the user, nor Mako.]\nCI failed.", want: ""},
		{in: "[Mako note 13 about session cd34 (Builder, on studio), not from it.]\nBuilder waits on the user.", want: ""},
		{in: "[Mako window event 15: the user acted on a block you show (show_ui).]\n{\"tap\":\"ok\"}", want: ""},
		{in: "[Mako Agent Handoff: claude (claude-opus-4-6) -> codex (gpt-5.4)]\nSession: s1 | Project: .\n## Original Request\nFix login", want: ""},
		// Mixed batch: system note followed by real user inbox message extracts the user message.
		{
			in: "[Mako note 1 about session cd34, not from it.]\nBuilder finished.\n\n" +
				"[Mako message 2 from the user, sent from the Mako window while you worked.]\nDeploy to staging",
			want: "Deploy to staging",
		},
		// CRLF, BOM, bidi overrides, multi-byte Unicode spaces, and ZWJ/VS16 emojis.
		{in: "\ufeff##\u3000한국어 제목 테스트\r\n추가 설명 줄\r\n", want: "한국어 제목 테스트"},
		{in: "##\u00a0Heading with NBSP\r\nBody", want: "Heading with NBSP"},
		{in: "-\u3000목록 항목 제목\r\n세부 내용", want: "목록 항목 제목"},
		{in: "\ufeffFix 👨‍💻 pair-programming & ⚙️ settings sync 🏳️‍🌈\r\nDetails", want: "Fix 👨‍💻 pair-programming & ⚙️ settings sync 🏳️‍🌈"},
		{in: "Strip \u202ebidi\u202c and \x07bell\x1b controls\r\ncleanly", want: "Strip bidi and bell controls"},
		{in: "```markdown\r\n# Build external hook installer\r\n```", want: "Build external hook installer"},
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
		if !utf8.ValidString(got) {
			t.Errorf("CleanTitle(%q) produced invalid UTF-8: %q", tc.in, got)
		}
		if n := utf8.RuneCountInString(got); n > maxCleanTitleRunes {
			t.Errorf("CleanTitle(%q) length = %d runes > %d", tc.in, n, maxCleanTitleRunes)
		}
		if strings.ContainsAny(got, "\r\n\t\ufeff") {
			t.Errorf("CleanTitle(%q) contains control/BOM characters: %q", tc.in, got)
		}
		if strings.Contains(got, `\x0d`) || strings.Contains(got, `\u200d`) || strings.Contains(got, `\ufeff`) {
			t.Errorf("CleanTitle(%q) leaked Printable escape literals: %q", tc.in, got)
		}
	}
}

func FuzzCleanTitle(f *testing.F) {
	seeds := []string{
		"",
		"   \r\n\t  ",
		"\ufeff##\u3000Fix OAuth token refresh\r\nExtra context",
		"[Mako worktree setup] Running setup_cmd",
		"[Mako message 9 from session ab12.]\nHello\n\nParagraph 2",
		"[Mako project task: parent s1.]\n\nAudit SQLite locking",
		"[Mako message 3 from the user, sent while working.]\nCheck memory usage",
		"👨‍💻⚙️🏳️‍🌈🧑‍🤝‍🧑 " + strings.Repeat("🚀", 65),
		strings.Repeat("𠀀", 65),
		string([]byte{0xff, 0xfe, '#', ' ', 'B', 'a', 'd', ' ', 0xe2, 0x80, 'u', 't', 'f', '8'}),
		"\u202eEvil\u2066Title\x00\x1b[31mRed",
		"```\n# Code fenced heading\n```",
		"/help",
		"//review main.go",
		"!ls -la",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got := CleanTitle(raw)
		if !utf8.ValidString(got) {
			t.Fatalf("CleanTitle(%q) produced invalid UTF-8: %x", raw, []byte(got))
		}
		if n := utf8.RuneCountInString(got); n > maxCleanTitleRunes {
			t.Fatalf("CleanTitle(%q) rune count = %d > %d (%q)", raw, n, maxCleanTitleRunes, got)
		}
		if got != strings.TrimSpace(got) {
			t.Fatalf("CleanTitle(%q) has leading/trailing whitespace: %q", raw, got)
		}
		for _, r := range got {
			if unicode.IsControl(r) || r == 0xFEFF || r == 0x200B || r == 0x200C || r == 0x2060 {
				t.Fatalf("CleanTitle(%q) kept forbidden rune U+%04X in %q", raw, r, got)
			}
			if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C {
				t.Fatalf("CleanTitle(%q) kept bidi rune U+%04X in %q", raw, r, got)
			}
		}
		if _, err := proto.Marshal(&SessionInfo{Id: "s1", Name: got}); err != nil {
			t.Fatalf("proto.Marshal SessionInfo with Name=%q failed: %v", got, err)
		}
	})
}
