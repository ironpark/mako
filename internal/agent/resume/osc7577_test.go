package resume

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParserOSC7577FormatsAndTerminators(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		seq      string
		wantArgv []string
		wantCWD  string
	}{
		{
			name:     "json_bel",
			seq:      "\x1b]7577;{\"argv\":[\"nvim\",\"-S\",\"session.vim\"],\"cwd\":\"/work/repo\"}\x07",
			wantArgv: []string{"nvim", "-S", "session.vim"},
			wantCWD:  "/work/repo",
		},
		{
			name:     "json_st",
			seq:      "\x1b]7577;{\"argv\":[\"claude\",\"--resume\",\"abc-123\"],\"cwd\":\"/work/app\"}\x1b\\",
			wantArgv: []string{"claude", "--resume", "abc-123"},
			wantCWD:  "/work/app",
		},
		{
			name:     "kv_cmd_and_cwd",
			seq:      "\x1b]7577;v=1;cwd=/work/repo;cmd=nvim -S \"my session.vim\"\x07",
			wantArgv: []string{"nvim", "-S", "my session.vim"},
			wantCWD:  "/work/repo",
		},
		{
			name:     "kv_json_argv",
			seq:      "\x1b]7577;cwd=/work;argv=[\"codex\",\"resume\",\"sess_1\"]\x1b\\",
			wantArgv: []string{"codex", "resume", "sess_1"},
			wantCWD:  "/work",
		},
		{
			name:     "kv_unit_separator_argv",
			seq:      "\x1b]7577;cwd=/work;argv=nvim\x1f-S\x1fmy file.vim\x07",
			wantArgv: []string{"nvim", "-S", "my file.vim"},
			wantCWD:  "/work",
		},
		{
			name:     "plain_command",
			seq:      "\x1b]7577;ssh -p 2222 user@host\x07",
			wantArgv: []string{"ssh", "-p", "2222", "user@host"},
			wantCWD:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var p Parser
			changed, hint := p.Feed([]byte("hello"+tc.seq+"world"), now)
			if !changed || hint == nil {
				t.Fatalf("expected changed hint, got changed=%v hint=%+v", changed, hint)
			}
			if !slices.Equal(hint.Argv, tc.wantArgv) {
				t.Fatalf("argv = %q, want %q", hint.Argv, tc.wantArgv)
			}
			if hint.CWD != tc.wantCWD {
				t.Fatalf("cwd = %q, want %q", hint.CWD, tc.wantCWD)
			}
			if hint.Source != SourceOSC7577 {
				t.Fatalf("source = %q, want %q", hint.Source, SourceOSC7577)
			}
		})
	}
}

func TestParserStreamingSplitChunks(t *testing.T) {
	now := time.Now()
	seq := "prefix\x1b]0;Window Title\x07\x1b]9;4;1;50\x1b\\\x1b]7577;{\"argv\":[\"nvim\",\"-S\",\"s.vim\"],\"cwd\":\"/work\"}\x1b\\suffix"

	// Feed 1 byte at a time to exercise every possible chunk boundary.
	var p Parser
	var got *Hint
	changes := 0
	for i := 0; i < len(seq); i++ {
		changed, hint := p.Feed([]byte{seq[i]}, now)
		if changed {
			changes++
			got = hint
		}
	}
	if changes != 1 || got == nil {
		t.Fatalf("changes=%d got=%+v, want 1 change", changes, got)
	}
	if !slices.Equal(got.Argv, []string{"nvim", "-S", "s.vim"}) || got.CWD != "/work" {
		t.Fatalf("got=%+v", got)
	}

	// Identical repeat does not report a change.
	if changed, _ := p.Feed([]byte("\x1b]7577;{\"argv\":[\"nvim\",\"-S\",\"s.vim\"],\"cwd\":\"/work\"}\x07"), now.Add(time.Second)); changed {
		t.Fatal("duplicate hint should not report changed=true")
	}
}

func TestParserClearAndReset(t *testing.T) {
	now := time.Now()
	clears := []string{
		"\x1b]7577;\x07",
		"\x1b]7577\x07",
		"\x1b]7577;clear\x1b\\",
		"\x1b]7577;reset\x07",
		"\x1b]7577;-\x07",
		"\x1b]7577;{\"clear\":true}\x07",
		"\x1b]7577;clear=1\x07",
	}

	for _, clearSeq := range clears {
		var p Parser
		changed, hint := p.Feed([]byte("\x1b]7577;nvim -S s.vim\x07"), now)
		if !changed || hint == nil {
			t.Fatalf("failed to set initial hint")
		}
		changed, hint = p.Feed([]byte(clearSeq), now)
		if !changed || hint != nil {
			t.Fatalf("clear %q: got changed=%v hint=%+v, want changed=true hint=nil", clearSeq, changed, hint)
		}
		if p.Hint() != nil {
			t.Fatalf("clear %q: p.Hint() = %+v, want nil", clearSeq, p.Hint())
		}
		// Clearing again when already nil should be a no-op.
		if changed, _ := p.Feed([]byte(clearSeq), now); changed {
			t.Fatalf("second clear %q should not report changed=true", clearSeq)
		}
	}
}

func TestParserRejectsUnsafeAndOverlongPayloads(t *testing.T) {
	now := time.Now()

	bad := []string{
		"\x1b]7577;nvim; rm -rf /\x07",
		"\x1b]7577;nvim | cat\x07",
		"\x1b]7577;nvim && echo pwn\x07",
		"\x1b]7577;nvim $(whoami)\x07",
		"\x1b]7577;nvim `id`\x07",
		"\x1b]7577;nvim \"unclosed\x07",
		"\x1b]7577;{\"argv\":[\"\"]}\x07",
		"\x1b]7577;{\"argv\":[\"nvim\"],\"cwd\":\"/bad\x01dir\"}\x07",
		"\x1b]7577;{\"argv\":[\"nvim\",\"bad\narg\"]}\x07",
	}
	for _, seq := range bad {
		var p Parser
		if changed, hint := p.Feed([]byte(seq), now); changed || hint != nil {
			t.Fatalf("bad sequence %q accepted: changed=%v hint=%+v", seq, changed, hint)
		}
	}

	// Overlong payload is dropped without losing parser sync for subsequent sequences.
	var p Parser
	huge := "\x1b]7577;" + strings.Repeat("a", MaxPayloadBytes+100) + "\x07"
	if changed, hint := p.Feed([]byte(huge), now); changed || hint != nil {
		t.Fatalf("overlong payload should be dropped: changed=%v hint=%+v", changed, hint)
	}
	changed, hint := p.Feed([]byte("\x1b]7577;htop\x07"), now)
	if !changed || hint == nil || !slices.Equal(hint.Argv, []string{"htop"}) {
		t.Fatalf("parser failed to recover after overlong payload: changed=%v hint=%+v", changed, hint)
	}

	// CAN aborts an in-progress OSC 7577 cleanly.
	p.Reset()
	if changed, _ := p.Feed([]byte("\x1b]7577;nvim\x18\x07"), now); changed {
		t.Fatal("CAN should abort OSC 7577")
	}
}

func TestParserUTF8WithC1ContinuationBytes(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	// UTF-8 sequences containing raw 0x9c and 0x9d continuation bytes:
	//   “ = E2 80 9C, ” = E2 80 9D, ✓ = E2 9C 93, Korean words.
	var p Parser
	prefix := "“작업” ✓ "
	seq := "\x1b]7577;{\"argv\":[\"nvim\",\"“문서”✓.txt\"],\"cwd\":\"/work/“한글”\"}\x07"
	changed, hint := p.Feed([]byte(prefix+seq+"”완료"), now)
	if !changed || hint == nil {
		t.Fatalf("expected OSC 7577 hint after UTF-8 containing 0x9c/0x9d, got changed=%v hint=%+v", changed, hint)
	}
	if !slices.Equal(hint.Argv, []string{"nvim", "“문서”✓.txt"}) {
		t.Fatalf("argv = %q, want UTF-8 preserved", hint.Argv)
	}
	if hint.CWD != "/work/“한글”" {
		t.Fatalf("cwd = %q, want UTF-8 preserved", hint.CWD)
	}

	// Raw 8-bit C1 0x9d / 0x9c must NOT be treated as OSC start/terminator.
	var p2 Parser
	changed, hint = p2.Feed([]byte("\x9d7577;{\"argv\":[\"nvim\"]}\x9c"), now)
	if changed || hint != nil {
		t.Fatalf("raw 8-bit C1 sequence unexpectedly parsed: changed=%v hint=%+v", changed, hint)
	}
}
