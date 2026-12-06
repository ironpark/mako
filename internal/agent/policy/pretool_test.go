package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestShellWorkDirNoCwdDenyFalsePositive(t *testing.T) {
	prodDir := filepath.Join(t.TempDir(), "prod-app")
	subDir := filepath.Join(prodDir, "sub")
	outsideDir := t.TempDir()
	for _, d := range []string{prodDir, subDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	rules := []Rule{
		{ID: "deny-prod", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "*prod*"},
		{ID: "allow-ls", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "ls*"},
	}

	// Hook WorkDir in /.../prod-app with NO explicit tool cwd arg must NOT trigger Bash *prod*!
	dec := EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     prodDir,
		WorkDir: prodDir,
		Input:   map[string]any{"command": "ls -la"},
	})
	if !dec.Matched || dec.Action != ActionAllow {
		t.Fatalf("ls -la in prod-app with WorkDir only = %+v, want allow (no false deny from project dir name)", dec)
	}

	// WorkDir inside project subdir still allows.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     prodDir,
		WorkDir: subDir,
		Input:   map[string]any{"command": "ls -la"},
	})
	if !dec.Matched || dec.Action != ActionAllow {
		t.Fatalf("ls -la in prod-app/sub = %+v, want allow", dec)
	}

	// WorkDir outside project clears s.ok so allow rule does NOT auto-approve.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     prodDir,
		WorkDir: outsideDir,
		Input:   map[string]any{"command": "ls -la"},
	})
	if dec.Matched {
		t.Fatalf("ls -la with WorkDir outside project = %+v, want unmatched", dec)
	}

	// Explicit tool arg Cwd DOES participate in deny matching.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     outsideDir,
		WorkDir: outsideDir,
		Input:   map[string]any{"command": "ls -la", "cwd": prodDir},
	})
	if !dec.Matched || dec.Action != ActionDeny {
		t.Fatalf("explicit tool cwd=prod-app = %+v, want deny", dec)
	}
}

func TestDirectoryDestructiveRulesAndDescendantDeny(t *testing.T) {
	proj := t.TempDir()
	rules := []Rule{
		{ID: "allow-all-edit", Enabled: true, Action: ActionAllow, Tool: "Edit", Pattern: "*"},
		{ID: "deny-secrets-glob", Enabled: true, Action: ActionDeny, Tool: "Edit", Pattern: "secrets/*"},
		{ID: "deny-deep", Enabled: true, Action: ActionDeny, Tool: "Edit", Pattern: "vault/**"},
		{ID: "deny-specific", Enabled: true, Action: ActionDeny, Tool: "Edit", Pattern: "keys/prod/api.key"},
	}

	for _, tc := range []struct {
		name string
		call Call
		want Action
	}{
		{
			name: "delete_directory_matches_descendant_star",
			call: Call{Agent: "agy", Tool: "delete_directory", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": "secrets", "old": "__delete__", "dir_op": true}},
			want: ActionDeny,
		},
		{
			name: "delete_directory_matches_descendant_doublestar",
			call: Call{Agent: "agy", Tool: "delete_directory", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": "vault", "old": "__delete__", "dir_op": true}},
			want: ActionDeny,
		},
		{
			name: "move_parent_dir_matches_specific_nested_deny",
			call: Call{Agent: "agy", Tool: "move", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": "backup", "paths": []any{"keys", "backup"}, "dir_op": true}},
			want: ActionDeny,
		},
		{
			name: "delete_project_root_matches_relative_deny",
			call: Call{Agent: "agy", Tool: "delete_directory", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": ".", "old": "__delete__", "dir_op": true}},
			want: ActionDeny,
		},
		{
			name: "broad_allow_edit_star_never_approves_dir_op",
			call: Call{Agent: "agy", Tool: "delete_directory", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": "secrets-other", "old": "__delete__", "dir_op": true}},
			want: "",
		},
		{
			name: "broad_allow_edit_star_never_approves_move",
			call: Call{Agent: "agy", Tool: "move", Kind: protocol.ToolEdit, Dir: proj, Input: map[string]any{"path": "tmp/b", "paths": []any{"tmp/a", "tmp/b"}, "dir_op": true}},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := EvaluateRules(rules, tc.call)
			got := Action("")
			if dec.Matched {
				got = dec.Action
			}
			if got != tc.want {
				t.Fatalf("%s: got %q (%+v), want %q", tc.name, got, dec, tc.want)
			}
		})
	}
}

func TestDeterministicRuleIDsAndDropSessionFlush(t *testing.T) {
	cfgDir := t.TempDir()
	projDir := t.TempDir()

	// Hand-edited policies.json without rule IDs produces deterministic IDs across reloads.
	rawJSON := `[{"name":"allow reads","enabled":true,"action":"allow","tool":"Read"}]`
	if err := os.WriteFile(filepath.Join(cfgDir, "policies.json"), []byte(rawJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	r1, err := LoadRules(cfgDir)
	if err != nil || len(r1) != 1 {
		t.Fatalf("LoadRules 1 = (%+v, %v)", r1, err)
	}
	r2, err := LoadRules(cfgDir)
	if err != nil || len(r2) != 1 {
		t.Fatalf("LoadRules 2 = (%+v, %v)", r2, err)
	}
	if r1[0].ID == "" || r1[0].ID != r2[0].ID {
		t.Fatalf("ID-less JSON rule IDs not deterministic: %q vs %q", r1[0].ID, r2[0].ID)
	}

	// Same for hand-edited .mako/policy.toml without rule IDs.
	if err := os.MkdirAll(filepath.Join(projDir, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawTOML := "[[rule]]\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"rm *\"\n"
	if err := os.WriteFile(filepath.Join(projDir, ".mako", "policy.toml"), []byte(rawTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	p1, err := LoadProjectDenyRules(projDir)
	if err != nil || len(p1) != 1 {
		t.Fatalf("LoadProjectDenyRules 1 = (%+v, %v)", p1, err)
	}
	p2, err := LoadProjectDenyRules(projDir)
	if err != nil || len(p2) != 1 {
		t.Fatalf("LoadProjectDenyRules 2 = (%+v, %v)", p2, err)
	}
	if p1[0].ID == "" || p1[0].ID != p2[0].ID {
		t.Fatalf("ID-less TOML rule IDs not deterministic: %q vs %q", p1[0].ID, p2[0].ID)
	}

	// AllowCoalescer flushes suppressed count summaries on DropSession.
	c := NewAllowCoalescer(30 * time.Second)
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if ok, _ := c.RecordMeta("s1", r1[0].ID, "allow reads", "agy", "read_file", "a.go", t0); !ok {
		t.Fatal("first hit should log")
	}
	for i := 1; i <= 4; i++ {
		if ok, _ := c.RecordMeta("s1", r1[0].ID, "allow reads", "agy", "read_file", "b.go", t0.Add(time.Duration(i)*time.Second)); ok {
			t.Fatalf("hit %d should be suppressed", i)
		}
	}
	flushed := c.DropSession("s1")
	if len(flushed) != 1 || flushed[0].RuleID != r1[0].ID || flushed[0].Suppressed != 4 || flushed[0].Tool != "read_file" {
		t.Fatalf("DropSession flushed = %+v, want 1 summary with Suppressed=4", flushed)
	}
	if again := c.DropSession("s1"); len(again) != 0 {
		t.Fatalf("second DropSession = %+v, want empty", again)
	}
}

func TestRelativeWorkDirResolutionSymlinkEscapeTraversalAndShell(t *testing.T) {
	outer := t.TempDir()
	proj := filepath.Join(outer, "a", "b")
	sub := filepath.Join(proj, "sub")
	outside := filepath.Join(outer, "outside")
	for _, d := range []string{sub, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(proj, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.env", filepath.Join(sub, "link.txt")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(outside, filepath.Join(proj, "escape-dir")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	rules := []Rule{
		{ID: "deny-env", Enabled: true, Action: ActionDeny, Tool: "Read", Pattern: "*.env*"},
		{ID: "deny-passwd", Enabled: true, Action: ActionDeny, Tool: "Read", Pattern: "/etc/passwd"},
		{ID: "allow-sub-read", Enabled: true, Action: ActionAllow, Tool: "Read", Pattern: "sub/*"},
		{ID: "allow-ls", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "ls*"},
	}

	// 1. Relative WorkDir="sub" with symlink sub/link.txt -> ../.env MUST resolve
	//    against Dir, follow symlink, and match deny Read *.env* (NOT allow sub/*).
	dec := EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "read_file",
		Kind:    protocol.ToolRead,
		Dir:     proj,
		WorkDir: "sub",
		Input:   map[string]any{"path": "link.txt"},
	})
	if !dec.Matched || dec.Action != ActionDeny || dec.Rule.ID != "deny-env" {
		t.Fatalf("relative WorkDir symlink escape = %+v, want deny-env", dec)
	}

	// Even without deny-env, allow-sub-read MUST NOT allow sub/link.txt -> ../.env.
	allowOnly := []Rule{{ID: "allow-sub-read", Enabled: true, Action: ActionAllow, Tool: "Read", Pattern: "sub/*"}}
	if dec := EvaluateRules(allowOnly, Call{
		Agent:   "agy",
		Tool:    "read_file",
		Kind:    protocol.ToolRead,
		Dir:     proj,
		WorkDir: "sub",
		Input:   map[string]any{"path": "link.txt"},
	}); dec.Matched {
		t.Fatalf("allow-sub-read matched symlink escape = %+v, want unmatched", dec)
	}

	// 2. Relative WorkDir climbing out of Dir ("../../../../../../etc") resolves
	//    to /etc/passwd and matches deny Read /etc/passwd.
	upToEtc := strings.Repeat("../", 16) + "etc"
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "read_file",
		Kind:    protocol.ToolRead,
		Dir:     proj,
		WorkDir: upToEtc,
		Input:   map[string]any{"path": "passwd"},
	})
	if !dec.Matched || dec.Action != ActionDeny || dec.Rule.ID != "deny-passwd" {
		t.Fatalf("relative WorkDir traversal to /etc/passwd = %+v, want deny-passwd", dec)
	}

	// 3. ToolShell with relative WorkDir="sub" (inside Dir, not double-joined to sub/sub) allows ls.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     proj,
		WorkDir: "sub",
		Input:   map[string]any{"command": "ls -la"},
	})
	if !dec.Matched || dec.Action != ActionAllow {
		t.Fatalf("ToolShell relative WorkDir inside project = %+v, want allow", dec)
	}

	// 4. ToolShell with relative WorkDir="../../etc" (escaping Dir) clears s.ok -> NOT allowed.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     proj,
		WorkDir: "../../etc",
		Input:   map[string]any{"command": "ls -la"},
	})
	if dec.Matched {
		t.Fatalf("ToolShell relative WorkDir escaping project = %+v, want unmatched (s.ok=false)", dec)
	}

	// 5. ToolShell with relative WorkDir pointing through a symlink outside Dir clears s.ok -> NOT allowed.
	dec = EvaluateRules(rules, Call{
		Agent:   "agy",
		Tool:    "run_command",
		Kind:    protocol.ToolShell,
		Dir:     proj,
		WorkDir: "escape-dir",
		Input:   map[string]any{"command": "ls -la"},
	})
	if dec.Matched {
		t.Fatalf("ToolShell relative WorkDir symlink escaping project = %+v, want unmatched (s.ok=false)", dec)
	}
}
