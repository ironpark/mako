package gui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

func FuzzScanAndAnalyzeMetaPromptCall(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"hello",
		`files=["a b", "c d"] prod`,
		`["a b", "c d"] dev`,
		`files=["nested [1, 2]", "esc \"quote\""] next`,
		`files=["unclosed`,
		`[unbalanced`,
		`a="hello world" b='it'\''s ok'`,
		`a="unterminated`,
		`a='unterminated`,
		`a=foo\ bar\ baz`,
		`trailing\`,
		`a,b,"c,d",'e,f', src/x`,
		`"a,b`,
		`tab	value`,
		"line1\nline2",
		`$HOME "a\"b\\c\$d"`,
		`"" ''`,
		`files=[] env=staging`,
		`name==value`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	schemas := []*spec.MetaPrompt{
		{
			Name: "domain",
			Args: []spec.Arg{
				{Name: "env", Type: spec.Select, Options: []string{"dev", "staging", "prod"}},
				{Name: "files", Type: spec.Files},
				{Name: "target", Type: spec.File},
				{Name: "flag", Type: spec.Boolean},
			},
		},
		{
			Name: "resttext",
			Args: []spec.Arg{
				{Name: "mode", Type: spec.Select, Options: []string{"fast", "deep"}},
				{Name: "text", Type: spec.Text, Rest: true},
			},
		},
		{
			Name: "restfiles",
			Args: []spec.Arg{
				{Name: "files", Type: spec.Files, Rest: true},
			},
		},
	}

	textMP := &spec.MetaPrompt{
		Name: "roundtrip",
		Args: []spec.Arg{
			{Name: "v", Type: spec.Text},
		},
	}

	f.Fuzz(func(t *testing.T, s string) {
		// 1. scanArgTokens: no panics, valid non-overlapping byte slices.
		completed, curRaw, curStart, hasCur := scanArgTokens(s)
		if curStart < 0 || curStart > len(s) {
			t.Fatalf("curStart=%d out of range [0,%d] for %q", curStart, len(s), s)
		}
		if hasCur {
			if curRaw == "" || curRaw != s[curStart:] {
				t.Fatalf("hasCur=true: curRaw=%q != s[%d:]=%q for %q", curRaw, curStart, s[curStart:], s)
			}
		} else {
			if curRaw != "" || curStart != len(s) {
				t.Fatalf("hasCur=false: curRaw=%q curStart=%d len=%d for %q", curRaw, curStart, len(s), s)
			}
		}
		prevEnd := -1
		for i, tok := range completed {
			if tok.raw == "" {
				t.Fatalf("completed[%d].raw is empty for %q", i, s)
			}
			end := tok.start + len(tok.raw)
			if tok.start < 0 || end > len(s) {
				t.Fatalf("completed[%d] [%d:%d] out of range [0,%d] for %q", i, tok.start, end, len(s), s)
			}
			if tok.start <= prevEnd {
				t.Fatalf("completed[%d].start=%d <= prevEnd=%d for %q", i, tok.start, prevEnd, s)
			}
			if s[tok.start:end] != tok.raw {
				t.Fatalf("completed[%d].raw=%q != s[%d:%d]=%q", i, tok.raw, tok.start, end, s[tok.start:end])
			}
			prevEnd = end
		}
		if hasCur && prevEnd >= curStart {
			t.Fatalf("last completed end %d >= curStart %d for %q", prevEnd, curStart, s)
		}

		// 2. splitMultiArgToken: no panics and prefix is a valid slice prefix.
		prefix, _ := splitMultiArgToken(s)
		if !strings.HasPrefix(s, prefix) {
			t.Fatalf("splitMultiArgToken(%q) prefix=%q is not a prefix", s, prefix)
		}

		// 3. analyzeMetaPromptCall: no panics and valid headPrefix / active invariants.
		for _, mp := range schemas {
			draft := "//" + mp.Name + " " + s
			call, ok := spec.ParseDraft(draft)
			if !ok {
				t.Fatalf("ParseDraft(%q) returned ok=false", draft)
			}
			an := analyzeMetaPromptCall(mp, draft, call)
			if !strings.HasPrefix(draft, an.headPrefix) {
				t.Fatalf("analyzeMetaPromptCall(%s, %q): headPrefix=%q is not a prefix of draft", mp.Name, draft, an.headPrefix)
			}
			if an.namedValueMode {
				if an.namedArg == "" || an.active == nil || an.active.Name != an.namedArg {
					t.Fatalf("analyzeMetaPromptCall(%s, %q): inconsistent namedValueMode: namedArg=%q active=%+v", mp.Name, draft, an.namedArg, an.active)
				}
			}
		}

		// 4. formatArgWord & formatMultiArgItem round-trip invariants for valid UTF-8.
		if utf8.ValidString(s) {
			word := formatArgWord(s)
			words, err := agentspec.SplitArgs(word)
			if err != nil || len(words) != 1 || words[0] != s {
				t.Fatalf("SplitArgs(formatArgWord(%q)) -> SplitArgs(%q) = (%q, %v)", s, word, words, err)
			}
			bound, err := textMP.BindArgs("v=" + word)
			if err != nil || bound["v"] != s {
				t.Fatalf("BindArgs(v=%s) for %q = (%#v, %v)", word, s, bound, err)
			}

			item := formatMultiArgItem(s)
			items, err := spec.ParseMultiValue(item)
			if err != nil || len(items) != 1 || items[0] != s {
				t.Fatalf("ParseMultiValue(formatMultiArgItem(%q)) -> ParseMultiValue(%q) = (%q, %v)", s, item, items, err)
			}
		}
	})
}
