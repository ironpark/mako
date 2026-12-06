package policy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDecidePreToolMatrix(t *testing.T) {
	boom := errors.New("corrupt policy file")
	allowDec := Decision{Matched: true, Action: ActionAllow}
	denyDec := Decision{Matched: true, Action: ActionDeny, Reason: "blocked"}
	noneDec := Decision{}

	cases := []struct {
		name        string
		dec         Decision
		evalErr     error
		interactive bool
		want        PreToolVerdict
	}{
		{"interactive_ignores_deny", denyDec, nil, true, VerdictPass},
		{"interactive_ignores_allow", allowDec, nil, true, VerdictPass},
		{"interactive_ignores_error", noneDec, boom, true, VerdictPass},
		{"deny_wins_without_error", denyDec, nil, false, VerdictDeny},
		{"deny_wins_even_with_error", denyDec, boom, false, VerdictDeny},
		{"error_without_deny_fails_closed", noneDec, boom, false, VerdictFallback},
		{"error_overrides_allow_to_fallback", allowDec, boom, false, VerdictFallback},
		{"allow_without_error", allowDec, nil, false, VerdictAllow},
		{"unmatched_without_error", noneDec, nil, false, VerdictPass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecidePreTool(tc.dec, tc.evalErr, tc.interactive); got != tc.want {
				t.Fatalf("DecidePreTool(%+v, %v, %v) = %v, want %v", tc.dec, tc.evalErr, tc.interactive, got, tc.want)
			}
		})
	}
}

func TestHasActiveDenyRules(t *testing.T) {
	cfgDir := t.TempDir()
	projDir := t.TempDir()

	has, err := HasActiveDenyRules(cfgDir, projDir, "agy")
	if err != nil || has {
		t.Fatalf("empty dirs: (%v, %v), want (false, nil)", has, err)
	}

	// Global deny scoped to claude only does not trigger for agy.
	if err := SaveRules(cfgDir, []Rule{
		{ID: "d1", Enabled: true, Action: ActionDeny, Agents: []string{"claude"}, Tool: "Bash"},
		{ID: "a1", Enabled: true, Action: ActionAllow, Agents: []string{"agy"}, Tool: "Read"},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := HasActiveDenyRules(cfgDir, projDir, "agy"); err != nil || has {
		t.Fatalf("claude-only deny for agy: (%v, %v), want (false, nil)", has, err)
	}
	if has, err := HasActiveDenyRules(cfgDir, projDir, "claude"); err != nil || !has {
		t.Fatalf("claude-only deny for claude: (%v, %v), want (true, nil)", has, err)
	}

	// Project .mako/policy.toml deny targeting all agents triggers for agy.
	if err := os.MkdirAll(filepath.Join(projDir, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[[rule]]\nid = \"proj-deny\"\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"rm *\"\n"
	if err := os.WriteFile(filepath.Join(projDir, ".mako", "policy.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	if has, err := HasActiveDenyRules(cfgDir, projDir, "agy"); err != nil || !has {
		t.Fatalf("project deny for agy: (%v, %v), want (true, nil)", has, err)
	}

	// Corrupt policies.json returns non-nil error so callers fail closed.
	if err := os.WriteFile(filepath.Join(cfgDir, "policies.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := HasActiveDenyRules(cfgDir, t.TempDir(), "agy"); err == nil {
		t.Fatal("expected error for corrupt policies.json")
	}
}

func TestMatchWorkDirAndMultiPathMove(t *testing.T) {
	proj := t.TempDir()
	sub := filepath.Join(proj, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	rules := []Rule{
		{ID: "deny-env", Enabled: true, Action: ActionDeny, Tool: "Edit", Pattern: "*.env*"},
		{ID: "allow-sub", Enabled: true, Action: ActionAllow, Tool: "Edit", Pattern: "sub/*"},
	}

	// Relative path inside sub WorkDir resolves to sub/ok.go -> matches allow-sub.
	dec := EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "edit_file",
		Kind:    protocol.ToolEdit,
		Dir:     proj,
		WorkDir: sub,
		Input:   map[string]any{"path": "ok.go", "old": "a", "new": "b"},
	})
	if !dec.Matched || dec.Action != ActionAllow {
		t.Fatalf("sub/ok.go edit = %+v, want allow", dec)
	}

	// Relative path climbing from sub to project root ../.env -> matches deny-env.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "edit_file",
		Kind:    protocol.ToolEdit,
		Dir:     proj,
		WorkDir: sub,
		Input:   map[string]any{"path": "../.env", "old": "a", "new": "b"},
	})
	if !dec.Matched || dec.Action != ActionDeny {
		t.Fatalf("sub/../.env edit = %+v, want deny", dec)
	}

	// Multi-target move: src in sub/*, dst in .env -> denied even though src matches allow-sub.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "move",
		Kind:    protocol.ToolEdit,
		Dir:     proj,
		WorkDir: sub,
		Input:   map[string]any{"path": "../.env", "paths": []any{"ok.go", "../.env"}},
	})
	if !dec.Matched || dec.Action != ActionDeny {
		t.Fatalf("move sub/ok.go -> ../.env = %+v, want deny", dec)
	}

	// Multi-target move: src is .env, dst in sub/copy.txt -> denied on source path!
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "move",
		Kind:    protocol.ToolEdit,
		Dir:     proj,
		WorkDir: sub,
		Input:   map[string]any{"path": "copy.txt", "paths": []any{"../.env", "copy.txt"}},
	})
	if !dec.Matched || dec.Action != ActionDeny {
		t.Fatalf("move ../.env -> sub/copy.txt = %+v, want deny", dec)
	}

	// Multi-target move: src in sub/, dst outside sub/ (root/other.txt) -> NOT allowed by allow-sub.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "move",
		Kind:    protocol.ToolEdit,
		Dir:     proj,
		WorkDir: sub,
		Input:   map[string]any{"path": "../other.txt", "paths": []any{"ok.go", "../other.txt"}},
	})
	if dec.Matched {
		t.Fatalf("move leaving sub/* = %+v, want unmatched", dec)
	}
}

func TestAllowCoalescer(t *testing.T) {
	c := NewAllowCoalescer(10 * time.Second)
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	if ok, sup := c.Record("s1", "r1", t0); !ok || sup != 0 {
		t.Fatalf("first hit = (%v, %d), want (true, 0)", ok, sup)
	}
	for i := 1; i <= 5; i++ {
		if ok, sup := c.Record("s1", "r1", t0.Add(time.Duration(i)*time.Second)); ok || sup != 0 {
			t.Fatalf("hit %d inside window = (%v, %d), want (false, 0)", i, ok, sup)
		}
	}
	// Different rule or different session logs immediately.
	if ok, sup := c.Record("s1", "r2", t0.Add(2*time.Second)); !ok || sup != 0 {
		t.Fatalf("different rule = (%v, %d), want (true, 0)", ok, sup)
	}
	if ok, sup := c.Record("s2", "r1", t0.Add(2*time.Second)); !ok || sup != 0 {
		t.Fatalf("different session = (%v, %d), want (true, 0)", ok, sup)
	}
	// After window elapses, logs summary with suppressed count.
	if ok, sup := c.Record("s1", "r1", t0.Add(11*time.Second)); !ok || sup != 5 {
		t.Fatalf("after window = (%v, %d), want (true, 5)", ok, sup)
	}
	// Dropping session resets state.
	c.DropSession("s1")
	if ok, sup := c.Record("s1", "r1", t0.Add(12*time.Second)); !ok || sup != 0 {
		t.Fatalf("after DropSession = (%v, %d), want (true, 0)", ok, sup)
	}
}

func TestRuleParseCacheObservesNewAndEditedFiles(t *testing.T) {
	proj := t.TempDir()
	// Initially no .mako/policy.toml.
	rules, err := LoadProjectDenyRules(proj)
	if err != nil || len(rules) != 0 {
		t.Fatalf("initial = (%v, %v), want empty", rules, err)
	}
	// Create .mako/policy.toml -> immediately observed.
	if err := os.MkdirAll(filepath.Join(proj, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(proj, ".mako", "policy.toml")
	if err := os.WriteFile(p, []byte("[[rule]]\nid = \"r1\"\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"rm *\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err = LoadProjectDenyRules(proj)
	if err != nil || len(rules) != 1 || rules[0].Pattern != "rm *" {
		t.Fatalf("after create = (%+v, %v)", rules, err)
	}
	// Edit same byte length -> SHA-256 changes, immediately observed.
	if err := os.WriteFile(p, []byte("[[rule]]\nid = \"r1\"\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"mv *\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err = LoadProjectDenyRules(proj)
	if err != nil || len(rules) != 1 || rules[0].Pattern != "mv *" {
		t.Fatalf("after same-size edit = (%+v, %v)", rules, err)
	}
}
