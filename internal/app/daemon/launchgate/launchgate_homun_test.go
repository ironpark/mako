package launchgate

import (
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

func genSandboxMode() homun.Gen[string] {
	return gen.OneOf("", "", "", "", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace, "unknown-mode")
}

func genSandboxOrigin() homun.Gen[SandboxOrigin] {
	return homun.Custom(func(s *homun.Source) SandboxOrigin {
		return SandboxOrigin{
			ParentFloor:    s.Draw(genSandboxMode()),
			Prior:          s.Draw(genSandboxMode()),
			PriorPreserved: s.Draw(gen.Bool()),
			PriorSwitch:    s.Draw(gen.Bool()),
			FolderTaint:    s.Draw(genSandboxMode()),
			PluginFloor:    s.Draw(genSandboxMode()),
			NoTools:        s.Draw(gen.Bool()),
		}
	})
}

func TestLaunchGateLatticeAlgebraHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		a := t.Draw("a", genSandboxMode())
		b := t.Draw("b", genSandboxMode())
		c := t.Draw("c", genSandboxMode())

		// 1. JoinFloors semilattice laws: idempotent, commutative, associative, monotone.
		if got, want := JoinFloors(a, a), NormalizeFloor(a); got != want {
			t.Fatalf("JoinFloors(%q, %q) = %q, want NormalizeFloor = %q", a, a, got, want)
		}
		if ab, ba := JoinFloors(a, b), JoinFloors(b, a); ab != ba {
			t.Fatalf("JoinFloors not commutative: (%q,%q)=%q vs (%q,%q)=%q", a, b, ab, b, a, ba)
		}
		if lhs, rhs := JoinFloors(JoinFloors(a, b), c), JoinFloors(a, JoinFloors(b, c)); lhs != rhs {
			t.Fatalf("JoinFloors not associative for (%q,%q,%q): %q vs %q", a, b, c, lhs, rhs)
		}
		j := JoinFloors(a, b)
		if strictness(j) < strictness(NormalizeFloor(a)) || strictness(j) < strictness(NormalizeFloor(b)) {
			t.Fatalf("JoinFloors(%q, %q) = %q weakened floor", a, b, j)
		}

		// 2. Unknown non-empty modes MUST fail closed to SandboxWorkspace.
		if NormalizeFloor("unrecognized-mode") != agentspec.SandboxWorkspace {
			t.Fatalf("NormalizeFloor failed to fail-closed on unknown mode")
		}

		// 3. Merge + For monotonicity: merging two non-PriorPreserved origins
		// NEVER weakens For(..., cfg) (PriorPreserved explicitly opts into keeping
		// a prior empty mode over configured on in-place resume).
		o1 := t.Draw("o1", genSandboxOrigin())
		o2 := t.Draw("o2", genSandboxOrigin())
		o1.PriorPreserved = false
		o2.PriorPreserved = false
		cfg := t.Draw("configured", genSandboxMode())
		f1 := For(o1, cfg)
		f2 := For(o2, cfg)
		fm := For(Merge(o1, o2), cfg)
		if strictness(fm) < strictness(f1) || strictness(fm) < strictness(f2) {
			t.Fatalf("For(Merge(%+v,%+v), %q) = %q weakened f1=%q / f2=%q", o1, o2, cfg, fm, f1, f2)
		}

		t.Cover("launchgate:merge_strengthened", 10, strictness(fm) > strictness(f1) || strictness(fm) > strictness(f2))
	}, homun.WithChecks(300), homun.WithPropID("launchgate_lattice"))
}

func TestCheckedLaunchImmutabilityAndIsolationHomun(t *testing.T) {
	// Use an internal sealed Issuer directly so TestIssuerIsTheOnlyMinter keeps owning NewIssuer().
	issuer := &Issuer{sealed: true}

	homun.Check(t, func(t *homun.T) {
		mode := t.Draw("mode", gen.OneOf("", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace))
		cmd := t.Draw("cmd", gen.SliceOf(gen.StringAlphaNum(1, 8), 1, 4))
		extras := t.Draw("extras", gen.SliceOf(gen.StringAlphaNum(1, 8), 0, 3))
		envVal := t.Draw("env_val", gen.StringAlphaNum(1, 10))
		ports := t.Draw("ports", gen.SliceOf(gen.IntRange(1024, 65535), 0, 3))

		src := issuer.Issue(Fields{
			Agent:     "claude",
			Profile:   "default",
			Dir:       "/repo/app",
			ExtraDirs: extras,
			Roots:     Roots("/repo/app", extras),
			Launch: agentspec.Launch{
				Sandbox: mode,
				Command: cmd,
				Shown:   slices.Clone(cmd),
				Env:     map[string]string{"K": envVal},
			},
		}).WithSandboxSpec(&sandbox.Spec{
			Roots:             []string{"/repo/app"},
			DenyLoopbackPorts: ports,
		})
		if !src.Valid() {
			t.Fatalf("issued CheckedLaunch reported Valid() == false")
		}

		// 1. Mutating returned slices/maps/box must NEVER alias internal state.
		gotCmd := src.Command()
		gotCmd[0] = "MUTATED"
		if src.Command()[0] == "MUTATED" {
			t.Fatalf("Command() aliased internal slice")
		}
		gotEnv := src.Env()
		gotEnv["K"] = "MUTATED"
		gotEnv["INJECT"] = "BAD"
		if src.Env()["K"] != envVal || src.Env()["INJECT"] != "" {
			t.Fatalf("Env() aliased internal map")
		}
		gotBox := src.Box()
		gotBox.Roots[0] = "/evil"
		if src.Box().Roots[0] != "/repo/app" {
			t.Fatalf("Box() aliased internal sandbox.Spec")
		}

		// 2. MutateLaunch MUST keep validated Sandbox strictly immutable even if callback tries to clear/weaken it.
		derived := src.MutateLaunch(func(l *agentspec.Launch) {
			l.Sandbox = ""
			l.Env["EXTRA"] = "1"
		})
		if derived.Sandbox() != mode {
			t.Fatalf("MutateLaunch weakened Sandbox from %q to %q", mode, derived.Sandbox())
		}
		if src.Env()["EXTRA"] != "" {
			t.Fatalf("MutateLaunch mutated source CheckedLaunch.Env")
		}

		// 3. WithBoxMutated clones Box without mutating source.
		derivedBox := src.WithBoxMutated(func(b *sandbox.Spec) {
			b.DenyLoopbackPorts = append(b.DenyLoopbackPorts, 9999)
		})
		if len(derivedBox.Box().DenyLoopbackPorts) != len(ports)+1 || len(src.Box().DenyLoopbackPorts) != len(ports) {
			t.Fatalf("WithBoxMutated aliased DenyLoopbackPorts")
		}

		// 4. Zero-value CheckedLaunch must always be invalid and refuse WrapCommand.
		var forged CheckedLaunch
		if forged.Valid() {
			t.Fatalf("zero-value CheckedLaunch reported Valid() == true")
		}
		if _, err := forged.WrapCommand([]string{"sh"}); err == nil {
			t.Fatalf("zero-value CheckedLaunch allowed WrapCommand")
		}
	}, homun.WithChecks(200), homun.WithPropID("launchgate_immutability"))
}
