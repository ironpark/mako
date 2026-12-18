package launchgate

import (
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
)

func TestSwitchCannotGrantSSHThroughAnExternalFloor(t *testing.T) {
	const ssh = agentspec.SandboxWorkspaceSSH
	switching := SandboxOrigin{Prior: ssh, PriorSwitch: true}
	if got := For(switching, ""); got != ssh {
		t.Fatalf("switch without external floors = %q, want prior %q", got, ssh)
	}
	plugin := SandboxOrigin{PluginFloor: ssh}
	for _, origin := range []SandboxOrigin{Merge(plugin, switching), Merge(switching, plugin)} {
		if got := For(origin, ""); got != agentspec.SandboxWorkspace {
			t.Fatalf("target without SSH opt-in = %q, want workspace", got)
		}
		if got := For(origin, ssh); got != ssh {
			t.Fatalf("target with SSH opt-in = %q, want %q", got, ssh)
		}
	}
}

func strictness(m string) int {
	switch NormalizeFloor(m) {
	case "":
		return 0
	case agentspec.SandboxWorkspaceSSH:
		return 1
	default:
		return 2
	}
}

// parentExecRef builds a real ExecRef whose immutable origin carries floor;
// when ended, the parent run is retired and deleted afterwards (#187-3).
func parentExecRef(t *testing.T, floor string, ended bool) sessionstore.ExecRef {
	t.Helper()
	st := sessionstore.New("", nil)
	lease, err := st.AcquireLease(t.Context(), "p", sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	var run *sessionstore.Run
	if err := st.Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, sessionstore.Definition{Sandbox: floor}, sessionstore.Place{}, sessionstore.ExecState{})
		return berr
	}); err != nil {
		t.Fatal(err)
	}
	ex, err := st.BeginExec(run, sessionstore.ScopeLive, "", sessionstore.ExecOrigin{SandboxFloor: floor})
	if err != nil {
		t.Fatal(err)
	}
	ref := ex.Ref()
	if ended {
		st.EndExec(ex, sessionstore.ErrExecEnded)
		_ = st.Commit(func(tx *sessionstore.Tx) error { return tx.DeleteSession(lease) })
	}
	return ref
}

// FuzzSandboxForLattice fuzzes For across every SandboxOrigin term and
// configured mode: the result is never weaker than any floor (monotonicity),
// an ended parent ExecRef still enforces its floor (#187-3), and the
// workspace-ssh truth table is preserved exactly.
func FuzzSandboxForLattice(f *testing.F) {
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), false, false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(1), false, false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), false, false, false, false)
	f.Add(uint8(2), uint8(1), uint8(1), uint8(1), uint8(1), uint8(1), false, false, true, false)
	f.Add(uint8(0), uint8(0), uint8(1), uint8(0), uint8(0), uint8(0), false, false, true, false)
	f.Add(uint8(0), uint8(0), uint8(1), uint8(0), uint8(0), uint8(2), false, true, false, false)
	f.Add(uint8(0), uint8(1), uint8(0), uint8(1), uint8(1), uint8(1), false, false, false, true)
	f.Add(uint8(3), uint8(0), uint8(0), uint8(0), uint8(3), uint8(0), false, false, false, false)
	// Ended (retired + deleted) parent ExecRef must still enforce its floor (#187-3).
	f.Add(uint8(2), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), true, false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), true, false, false, false)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(2), uint8(0), uint8(0), false, false, false, false)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(2), uint8(0), false, false, false, false)

	modes := []string{"", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace, "unknown-mode"}
	pick := func(b uint8) string { return modes[int(b)%len(modes)] }

	f.Fuzz(func(t *testing.T, parentExecB, parentFloorB, priorB, folderB, pluginB, cfgB uint8, parentEnded, priorPreserved, priorSwitch, noTools bool) {
		if priorPreserved && priorSwitch {
			priorSwitch = false
		}
		parentExecFloor := pick(parentExecB)
		parentFloor := pick(parentFloorB)
		prior := pick(priorB)
		folder := pick(folderB)
		pluginFloor := pick(pluginB)
		configured := pick(cfgB)

		var parentRef sessionstore.ExecRef
		if parentExecFloor != "" {
			parentRef = parentExecRef(t, parentExecFloor, parentEnded)
		}
		origin := SandboxOrigin{
			Parent:         parentRef,
			ParentFloor:    parentFloor,
			Prior:          prior,
			PriorPreserved: priorPreserved,
			PriorSwitch:    priorSwitch,
			FolderTaint:    folder,
			PluginFloor:    pluginFloor,
			NoTools:        noTools,
		}
		got := For(origin, configured)
		gotRank := strictness(got)

		// Monotonicity: result must be at least as strict as every floor source.
		for name, term := range map[string]string{
			"parentExec":  parentExecFloor,
			"parentFloor": parentFloor,
			"prior":       prior,
			"folder":      folder,
			"plugin":      pluginFloor,
		} {
			if gotRank < strictness(term) {
				t.Fatalf("For weakened %s=%q -> got=%q (origin=%+v cfg=%q)", name, term, got, origin, configured)
			}
		}
		if !priorPreserved && gotRank < strictness(configured) {
			t.Fatalf("For weakened configured=%q -> got=%q (origin=%+v)", configured, got, origin)
		}
		if noTools && got == agentspec.SandboxWorkspaceSSH {
			t.Fatal("For with NoTools=true returned workspace-ssh")
		}
		// workspace-ssh truth table: whenever an external floor is non-empty and
		// base target is unsandboxed (""), workspace-ssh must NEVER be granted.
		anyExternalFloor := parentExecFloor != "" || parentFloor != "" || folder != "" || pluginFloor != ""
		baseUnconfined := (!priorPreserved && !priorSwitch && prior == "" && configured == "") || (priorPreserved && prior == "")
		if anyExternalFloor && baseUnconfined && got != agentspec.SandboxWorkspace {
			t.Fatalf("workspace-ssh truth table violated: external floor with unconfined base returned %q, want workspace", got)
		}

		// Merge never drops a floor: For over Merge(origin, other) is at least
		// as strict as For over either side.
		other := SandboxOrigin{ParentFloor: pick(cfgB + 1), FolderTaint: pick(priorB + 2)}
		merged := For(Merge(origin, other), configured)
		if strictness(merged) < gotRank || strictness(merged) < strictness(For(other, configured)) {
			t.Fatalf("Merge weakened floors: For(merged)=%q For(origin)=%q For(other)=%q", merged, got, For(other, configured))
		}
	})
}

func TestIssuerIsTheOnlyMinter(t *testing.T) {
	var zero CheckedLaunch
	if zero.Valid() {
		t.Fatal("zero CheckedLaunch reported Valid() == true")
	}
	if _, err := zero.CommandArgv(); err == nil {
		t.Fatal("zero CheckedLaunch.CommandArgv() succeeded, want error")
	}
	for name, issuer := range map[string]*Issuer{"nil": nil, "zero": {}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s Issuer minted a CheckedLaunch", name)
				}
			}()
			issuer.Issue(Fields{Agent: "codex"})
		}()
	}

	issuer := NewIssuer()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("second NewIssuer did not panic")
			}
		}()
		NewIssuer()
	}()

	cl := issuer.Issue(Fields{
		Agent:  "codex",
		Launch: agentspec.Launch{Command: []string{"codex"}, Sandbox: agentspec.SandboxWorkspace},
	})
	if !cl.Valid() {
		t.Fatal("issued CheckedLaunch is not Valid")
	}
	// MutateLaunch must NEVER be able to clear or weaken Sandbox.
	if m := cl.MutateLaunch(func(l *agentspec.Launch) { l.Sandbox = "" }); m.Sandbox() != agentspec.SandboxWorkspace {
		t.Fatalf("MutateLaunch weakened Sandbox to %q", m.Sandbox())
	}
	// A sandboxed launch without a materialized box fails closed.
	if _, err := cl.CommandArgv(); err == nil {
		t.Fatal("sandboxed CheckedLaunch without materialized box must fail closed")
	}
}
