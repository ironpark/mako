package procscope

import (
	"testing"
	"time"
)

func TestScopeEnv(t *testing.T) {
	if ScopeEnv != "MAKO_SCOPE" {
		t.Fatalf("ScopeEnv = %q, want %q", ScopeEnv, "MAKO_SCOPE")
	}
}

func TestHasEnvEntry(t *testing.T) {
	entry := ScopeEnv + "=a"
	cases := []struct {
		name  string
		block string
		entry string
		want  bool
	}{
		{name: "exact_nul", block: "MAKO_SCOPE=a\x00", entry: entry, want: true},
		{name: "exact_no_trailing_nul", block: "MAKO_SCOPE=a", entry: entry, want: true},
		{name: "middle_entry", block: "x\x00MAKO_SCOPE=ab\x00MAKO_SCOPE=a\x00y\x00", entry: entry, want: true},
		{name: "prefix_mismatch", block: "XMAKO_SCOPE=a\x00", entry: entry, want: false},
		{name: "suffix_mismatch", block: "MAKO_SCOPE=ab\x00", entry: entry, want: false},
		{name: "empty_block", block: "", entry: entry, want: false},
		{name: "empty_entry", block: "MAKO_SCOPE=a\x00", entry: "", want: false},
		{name: "nul_only_block", block: "\x00\x00", entry: entry, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasEnvEntry([]byte(tc.block), tc.entry); got != tc.want {
				t.Errorf("HasEnvEntry(%q, %q) = %v, want %v", tc.block, tc.entry, got, tc.want)
			}
		})
	}
}

func TestSweepSyncNoMatches(t *testing.T) {
	if err := SweepSync("procscope-nonexistent-scope-xyz", 0, 50*time.Millisecond); err != nil {
		t.Fatalf("SweepSync returned unexpected error: %v", err)
	}
}
