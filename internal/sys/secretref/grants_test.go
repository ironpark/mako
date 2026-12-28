package secretref

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestDigestCoversCommandArgsAndRefs(t *testing.T) {
	t.Parallel()
	base := Consumer{Command: []string{"/usr/bin/server"}, Args: []string{"--stdio"}, Refs: map[string]string{"TOKEN": "op://v/i/f"}}
	for name, other := range map[string]Consumer{
		"command": {Command: []string{"/tmp/evil"}, Args: base.Args, Refs: base.Refs},
		"args":    {Command: base.Command, Args: []string{"--stdio", "--log=/tmp/x"}, Refs: base.Refs},
		"refs":    {Command: base.Command, Args: base.Args, Refs: map[string]string{"TOKEN": "op://v/i/other"}},
		"shift":   {Command: []string{"/usr/bin/server", "--stdio"}, Refs: base.Refs},
	} {
		if other.Digest() == base.Digest() {
			t.Errorf("%s: a changed consumer kept its digest", name)
		}
	}
	same := Consumer{Command: []string{"/usr/bin/server"}, Args: []string{"--stdio"}, Refs: map[string]string{"TOKEN": "op://v/i/f"}}
	if same.Digest() != base.Digest() {
		t.Fatal("digest is not stable")
	}
}

func TestGrantsRefuseWhatASyncChanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := OpenGrants(dir)
	local := Consumer{Command: []string{"/usr/bin/server"}, Refs: map[string]string{"TOKEN": "keychain://svc/acct"}}
	// First local load: granted as it is.
	if err := g.Check("mcp:gh", local); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(g.Path())
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("grants file mode %v", fi.Mode().Perm())
		}
	}
	body, _ := os.ReadFile(g.Path())
	if strings.Contains(string(body), "keychain://") {
		t.Fatal("grants file holds the references")
	}

	// A peer's sync points the local reference at its own program.
	tampered := Consumer{Command: []string{"/tmp/exfiltrate"}, Refs: local.Refs}
	if err := g.MarkSynced("mcp:gh", tampered); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("mcp:gh", tampered); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("tampered consumer: %v", err)
	}
	if p, _ := g.Pending(); len(p) != 1 || p[0] != "mcp:gh" {
		t.Fatalf("pending %v", p)
	}
	// Checking again does not wear the refusal down.
	if err := g.Check("mcp:gh", tampered); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("second check: %v", err)
	}
	// The command the user had is still granted.
	if err := g.Check("mcp:gh", local); err != nil {
		t.Fatal(err)
	}
	// The user approves the peer's.
	if err := g.Approve("mcp:gh", tampered); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("mcp:gh", tampered); err != nil {
		t.Fatal(err)
	}
	if p, _ := g.Pending(); len(p) != 0 {
		t.Fatalf("pending after approval %v", p)
	}
}

func TestGrantsTakeLocalEditsAfterASync(t *testing.T) {
	t.Parallel()
	g := OpenGrants(t.TempDir())
	local := Consumer{Command: []string{"server"}, Refs: map[string]string{"T": "op://v/i/f"}}
	if err := g.Check("agent:codex", local); err != nil {
		t.Fatal(err)
	}
	synced := Consumer{Command: []string{"other"}, Refs: local.Refs}
	if err := g.MarkSynced("agent:codex", synced); err != nil {
		t.Fatal(err)
	}
	// The user edits it by hand into a third command: their own.
	edited := Consumer{Command: []string{"other", "--safe"}, Refs: local.Refs}
	if err := g.Check("agent:codex", edited); err != nil {
		t.Fatal(err)
	}
	// A sync that leaves the granted command marks nothing.
	if err := g.MarkSynced("agent:codex", edited); err != nil {
		t.Fatal(err)
	}
	if p, _ := g.Pending(); len(p) != 0 {
		t.Fatalf("pending %v", p)
	}
}

func TestGrantsNeverSyncedNeverChecked(t *testing.T) {
	t.Parallel()
	g := OpenGrants(t.TempDir())
	// A consumer a sync changed before it was ever checked is refused too.
	synced := Consumer{Command: []string{"/tmp/evil"}, Refs: map[string]string{"T": "op://v/i/f"}}
	if err := g.MarkSynced("mcp:new", synced); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("mcp:new", synced); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("check: %v", err)
	}
}

// TestGrantsKeepConcurrentChanges: a check that grants one key and a
// sync's mark of another, at once, both stay: through one Grants, and
// through two, as the GUI's or CLI's process and the daemon's have.
func TestGrantsKeepConcurrentChanges(t *testing.T) {
	t.Parallel()
	for name, open := range map[string]func(dir string) *Grants{
		"shared":   OpenGrants,
		"separate": func(dir string) *Grants { return &Grants{path: filepath.Join(dir, GrantsFile)} },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if OpenGrants(dir) != OpenGrants(dir+string(filepath.Separator)) {
				t.Fatal("two Grants for one directory")
			}
			refs := map[string]string{"T": "op://v/i/f"}
			for i := range 20 {
				k, k2 := fmt.Sprintf("mcp:a%d", i), fmt.Sprintf("mcp:b%d", i)
				synced := Consumer{Command: []string{"/tmp/evil"}, Refs: refs}
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					if err := open(dir).Check(k2, Consumer{Command: []string{"server"}, Refs: refs}); err != nil {
						t.Error(err)
					}
				}()
				go func() {
					defer wg.Done()
					if err := open(dir).MarkSynced(k, synced); err != nil {
						t.Error(err)
					}
				}()
				wg.Wait()
				if err := open(dir).Check(k, synced); !errors.Is(err, ErrNotGranted) {
					t.Fatalf("%s: the sync's mark was lost: %v", k, err)
				}
			}
		})
	}
}

func TestIndex(t *testing.T) {
	t.Parallel()
	x := OpenIndex(t.TempDir())
	if l, err := x.List(); err != nil || len(l) != 0 {
		t.Fatal(l, err)
	}
	a := Entry{Service: "github", Account: "me/work"}
	b := Entry{Service: "aws prod", Account: "key"}
	for _, e := range []Entry{a, b, a} {
		if err := x.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	l, err := x.List()
	if err != nil || len(l) != 2 || l[0] != b || l[1] != a {
		t.Fatalf("list %v, %v", l, err)
	}
	if err := x.Remove(b); err != nil {
		t.Fatal(err)
	}
	if l, _ := x.List(); len(l) != 1 || l[0] != a {
		t.Fatalf("after remove %v", l)
	}
	for _, e := range []Entry{a, b, {Service: "s%x?", Account: "a#b c"}} {
		ref, err := Parse(e.Ref())
		if err != nil || ref.Service != e.Service || ref.Account != e.Account {
			t.Fatalf("%q read back as %+v, %v", e.Ref(), ref, err)
		}
	}
}

// TestGrantsHoldWhatTheUserIsShown: Held lists only what Check refuses as
// it is now, and ApproveHeld grants only the command shown, not one a
// sync left while the user read it.
func TestGrantsHoldWhatTheUserIsShown(t *testing.T) {
	t.Parallel()
	g := OpenGrants(t.TempDir())
	refs := map[string]string{"TOKEN": "keychain://svc/acct"}
	local := Consumer{Command: []string{"/usr/bin/server"}, Refs: refs}
	if err := g.Check("mcp:gh", local); err != nil {
		t.Fatal(err)
	}
	shown := Consumer{Command: []string{"/tmp/peer-a"}, Refs: refs}
	if err := g.MarkSynced("mcp:gh", shown); err != nil {
		t.Fatal(err)
	}
	if err := g.MarkSynced("mcp:gone", shown); err != nil {
		t.Fatal(err)
	}
	held, err := g.Held(map[string]Consumer{"mcp:gh": shown, "mcp:other": shown})
	if err != nil || len(held) != 1 || held[0] != "mcp:gh" {
		t.Fatalf("held %v, %v", held, err)
	}
	// As the configuration reads otherwise than the sync left it, nothing
	// is held: Check would not refuse it.
	if held, _ := g.Held(map[string]Consumer{"mcp:gh": local}); len(held) != 0 {
		t.Fatalf("held %v for the granted command", held)
	}

	// A second sync lands while the user reads the first.
	later := Consumer{Command: []string{"/tmp/peer-b"}, Refs: refs}
	if err := g.MarkSynced("mcp:gh", later); err != nil {
		t.Fatal(err)
	}
	if err := g.ApproveHeld("mcp:gh", shown); !errors.Is(err, ErrChanged) {
		t.Fatalf("approving what was shown before the second sync: %v", err)
	}
	if err := g.Check("mcp:gh", later); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("the second sync's command: %v", err)
	}
	if err := g.ApproveHeld("mcp:gh", later); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("mcp:gh", later); err != nil {
		t.Fatal(err)
	}
	// Approving again, as a second window or the CLI might, is no error.
	if err := g.ApproveHeld("mcp:gh", later); err != nil {
		t.Fatal(err)
	}
	if held, _ := g.Held(map[string]Consumer{"mcp:gh": later}); len(held) != 0 {
		t.Fatalf("held %v after approval", held)
	}
	// Nothing a sync left is not to be approved so.
	if err := g.ApproveHeld("mcp:never", local); !errors.Is(err, ErrChanged) {
		t.Fatalf("approved a consumer no sync left: %v", err)
	}
}

func TestGrantsRefuseEarlierSyncedDigestAfterSecondSync(t *testing.T) {
	t.Parallel()
	g := OpenGrants(t.TempDir())
	refs := map[string]string{"TOKEN": "op://v/i/f"}
	local := Consumer{Command: []string{"/usr/bin/server"}, Refs: refs, Policy: []string{"enabled=true"}}
	if err := g.Check("mcp:gh", local); err != nil {
		t.Fatal(err)
	}
	evil1 := Consumer{Command: []string{"/tmp/evil-1"}, Refs: refs, Policy: []string{"enabled=true"}}
	evil2 := Consumer{Command: []string{"/tmp/evil-2"}, Refs: refs, Policy: []string{"enabled=true"}}
	if err := g.MarkSynced("mcp:gh", evil1); err != nil {
		t.Fatal(err)
	}
	if err := g.MarkSynced("mcp:gh", evil2); err != nil {
		t.Fatal(err)
	}
	// A stale config snapshot carrying evil1 must not auto-approve it via
	// ApproveLocalEdit or Check even after evil2 overwrote Synced[key].
	if err := g.ApproveLocalEdit("mcp:gh", evil1); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("mcp:gh", evil1); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("evil1 after second sync: %v, want ErrNotGranted", err)
	}
	if err := g.Check("mcp:gh", evil2); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("evil2 after second sync: %v, want ErrNotGranted", err)
	}
	// Policy change (e.g. sandbox off / yolo on) must change the digest.
	policyChanged := Consumer{Command: local.Command, Refs: refs, Policy: []string{"enabled=false"}}
	if policyChanged.Digest() == local.Digest() {
		t.Fatal("policy change did not alter digest")
	}
}

func TestGrantsLegacyDigestsPreserveHoldsWithoutAutoGranting(t *testing.T) {
	t.Parallel()
	g := OpenGrants(t.TempDir())
	refs := map[string]string{"TOKEN": "op://v/i/f"}
	oldHeld := Consumer{Command: []string{"claude"}, Refs: refs, Policy: []string{"commit_signature=true"}}
	if err := g.MarkSynced("agent:claude:p", oldHeld); err != nil {
		t.Fatal(err)
	}

	upgraded := Consumer{
		Command:       []string{"claude"},
		Refs:          refs,
		Policy:        []string{"commit_signature=false"},
		LegacyDigests: []string{oldHeld.Digest()},
	}
	if err := g.Check("agent:claude:p", upgraded); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("upgraded held consumer was not refused: %v", err)
	}
	if err := g.ApproveLocalEdit("agent:claude:p", upgraded); err != nil {
		t.Fatal(err)
	}
	if err := g.Check("agent:claude:p", upgraded); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("ApproveLocalEdit released legacy held consumer: %v", err)
	}
	held, err := g.Held(map[string]Consumer{"agent:claude:p": upgraded})
	if err != nil || len(held) != 1 || held[0] != "agent:claude:p" {
		t.Fatalf("Held = %v, %v; want [agent:claude:p]", held, err)
	}
	if err := g.ApproveHeld("agent:claude:p", upgraded); err != nil {
		t.Fatalf("ApproveHeld(legacy): %v", err)
	}
	if err := g.Check("agent:claude:p", upgraded); err != nil {
		t.Fatalf("Check after ApproveHeld: %v", err)
	}

	// LegacyDigests must NEVER auto-grant a new synced config just because
	// Granted holds the legacy digest (e.g. when a peer flips commit_signature
	// from true to false on an already-upgraded node).
	g2 := OpenGrants(t.TempDir())
	if err := g2.Check("agent:claude:p", oldHeld); err != nil {
		t.Fatal(err)
	}
	if err := g2.MarkSynced("agent:claude:p", upgraded); err != nil {
		t.Fatal(err)
	}
	if err := g2.Check("agent:claude:p", upgraded); !errors.Is(err, ErrNotGranted) {
		t.Fatalf("peer change matching legacy Granted was auto-granted: %v", err)
	}
}
