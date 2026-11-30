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
