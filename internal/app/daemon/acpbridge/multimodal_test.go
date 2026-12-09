package acpbridge

import (
	"slices"
	"testing"
)

func TestExtractPromptPathCandidates(t *testing.T) {
	got := extractPromptPathCandidates(`Don't touch 'dir/my'\''s file.png' "other/doc.md" ` + "`notes.txt`" + ` https://example.com/a.png -flag`)
	want := []string{"dir/my's file.png", "other/doc.md", "notes.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("extractPromptPathCandidates = %#v, want %#v", got, want)
	}
}
