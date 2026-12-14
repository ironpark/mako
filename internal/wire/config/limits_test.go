package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLimitsLoadDocumentAndMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")

	raw := `{
  "node_id": "limits-node",
  "name": "limits-box",
  "limits": {
    "max_sessions": 12,
    "max_detached_log_bytes": 1048576
  }
}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Limits.MaxSessions != 12 || cfg.Limits.MaxDetachedLogBytes != 1048576 {
		t.Fatalf("Limits = %+v, want {12, 1048576}", cfg.Limits)
	}

	// Unrelated Edit preserves limits verbatim; explicit Edit updates limits cleanly.
	if _, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		doc.Config.Name = "renamed-box"
		doc.MarkSection("name")
		return MergeReport{}, nil
	}); err != nil {
		t.Fatalf("Edit name: %v", err)
	}
	reloaded, err := Load()
	if err != nil {
		t.Fatalf("Load after name edit: %v", err)
	}
	if !SameLimits(reloaded.Limits, Limits{MaxSessions: 12, MaxDetachedLogBytes: 1048576}) {
		t.Fatalf("Limits after unrelated edit = %+v", reloaded.Limits)
	}

	// 3-way merge of independent fields and conflicting fields.
	base := Limits{MaxSessions: 10, MaxDetachedLogBytes: 4 << 20}
	ours := Limits{MaxSessions: 20, MaxDetachedLogBytes: 4 << 20}
	theirs := Limits{MaxSessions: 10, MaxDetachedLogBytes: 2 << 20}
	var rep MergeReport
	merged := MergeLimits(base, ours, theirs, &rep)
	want := Limits{MaxSessions: 20, MaxDetachedLogBytes: 2 << 20}
	if !SameLimits(merged, want) || !rep.Empty() {
		t.Fatalf("MergeLimits independent = %+v (rep=%+v), want %+v", merged, rep, want)
	}

	// Conflicting edits on max_sessions record Overrode and keep ours.
	var conflictRep MergeReport
	conflictMerged := MergeLimits(
		Limits{MaxSessions: 10, MaxDetachedLogBytes: 4 << 20},
		Limits{MaxSessions: 25, MaxDetachedLogBytes: 4 << 20},
		Limits{MaxSessions: 15, MaxDetachedLogBytes: 4 << 20},
		&conflictRep,
	)
	if conflictMerged.MaxSessions != 25 || !slices.Equal(conflictRep.Overrode, []string{"limits.max_sessions"}) {
		t.Fatalf("MergeLimits conflict = %+v (rep=%+v)", conflictMerged, conflictRep)
	}

	// Clearing limits omits the section when zero.
	if _, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		doc.Config.Limits = Limits{}
		doc.MarkSection("limits")
		return MergeReport{}, nil
	}); err != nil {
		t.Fatalf("Edit clear limits: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"limits"`) {
		t.Fatalf("expected zero limits to be omitted:\n%s", string(body))
	}

	// Negative limits fail Load and record a section error in ParseDocument.
	badRaw := `{"node_id":"n1","limits":{"max_sessions":-1}}`
	if err := os.WriteFile(path, []byte(badRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("expected Load to reject negative limits.max_sessions")
	}
	doc, err := ParseDocument([]byte(badRaw))
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	if doc.SectionError("limits") == nil {
		t.Fatal("expected SectionError(\"limits\") for negative max_sessions")
	}
}
