package appserver

import (
	"slices"
	"strings"
	"testing"
)

// FuzzSplitRemoteLaunch verifies structural invariants of SplitRemoteLaunch and
// HasExternalRemoteFlag across arbitrary CLI argument sequences.
func FuzzSplitRemoteLaunch(f *testing.F) {
	f.Add("codex\x00--model\x00o3\x00--add-dir\x00/tmp/a\x00hello")
	f.Add("codex\x00--remote\x00ws://10.0.0.1:8765\x00hello")
	f.Add("codex\x00--remote=ws://10.0.0.1:8765")
	f.Add("codex\x00--remote-auth-token-env\x00MY_TOKEN")
	f.Add("codex\x00--\x00--remote\x00ws://not-a-flag")
	f.Add("codex\x00-c\x00service_tier=\"fast\"\x00--no-daemon\x00-sdanger-full-access\x00resume\x00th-123\x00fix it")
	f.Add("codex\x00--yolo\x00-a\x00on-request\x00-s\x00workspace-write\x00--strict-config\x00--enable\x00foo\x00--disable=bar")
	f.Add("codex\x00exec\x00--remote\x00ws://127.0.0.1:9999")
	f.Add("codex\x00-cservice_tier='priority'\x00--approve-for-me\x00--full-auto\x00-C\x00/repo")
	f.Add("codex\x00-s\x00--remote")
	f.Add("codex\x00-s\x00--\x00--remote")
	f.Add("codex\x00--sandbox\x00--\x00--remote")
	f.Add("codex\x00-c\x00--\x00--remote")
	f.Add("codex\x00-m\x00-s\x00--remote")
	f.Add("codex\x00-c--no-daemon")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		var cmd []string
		if raw != "" {
			cmd = strings.Split(raw, "\x00")
		}
		orig := slices.Clone(cmd)
		split := SplitRemoteLaunch(cmd)

		// Invariant 1: SplitRemoteLaunch must never mutate caller's slice.
		if !slices.Equal(cmd, orig) {
			t.Fatalf("SplitRemoteLaunch mutated input slice: got %q, want %q", cmd, orig)
		}

		// Invariant 2: Empty command always sets SkipRemote and leaves ExternalRemote false.
		if len(cmd) == 0 {
			if !split.SkipRemote || split.ExternalRemote {
				t.Fatalf("empty command: SkipRemote=%v ExternalRemote=%v", split.SkipRemote, split.ExternalRemote)
			}
			return
		}

		// Invariant 3: ExternalRemote matches HasExternalRemoteFlag(cmd[1:]) exactly.
		wantExt := HasExternalRemoteFlag(cmd[1:])
		if split.ExternalRemote != wantExt {
			t.Fatalf("ExternalRemote=%v != HasExternalRemoteFlag=%v for %q", split.ExternalRemote, wantExt, cmd)
		}

		// Invariant 4: External --remote before `--` (and not consumed as an
		// option value) must always skip managed remote launch.
		if split.ExternalRemote && !split.SkipRemote {
			t.Fatalf("ExternalRemote=true but SkipRemote=false for %q", cmd)
		}

		// Invariant 5: When not skipped, standalone `--no-daemon` flag must never
		// leak into TUIArgs or ServerArgs (skipping values of value-taking flags).
		if !split.SkipRemote {
			hasStandaloneNoDaemon := func(args []string) bool {
				for i := 0; i < len(args); i++ {
					arg := args[i]
					if arg == "--" {
						return false
					}
					if arg == "--no-daemon" {
						return true
					}
					name, _, hasEq := strings.Cut(arg, "=")
					if !hasEq && codexFlagTakesValue(name) && i+1 < len(args) && args[i+1] != "--" {
						i++
					}
				}
				return false
			}
			if hasStandaloneNoDaemon(split.TUIArgs) {
				t.Fatalf("--no-daemon leaked into TUIArgs for %q -> %q", cmd, split.TUIArgs)
			}
			if hasStandaloneNoDaemon(split.ServerArgs) {
				t.Fatalf("--no-daemon leaked into ServerArgs for %q -> %q", cmd, split.ServerArgs)
			}
		}

		// Invariant 6: WithoutOwnSandbox and WithoutOwnSandboxTopLevel must never
		// mutate input or lose ExternalRemote classification.
		stripped := WithoutOwnSandbox(cmd)
		if !slices.Equal(cmd, orig) {
			t.Fatalf("WithoutOwnSandbox mutated input slice: got %q, want %q", cmd, orig)
		}
		if HasExternalRemoteFlag(stripped[1:]) != wantExt {
			t.Fatalf("WithoutOwnSandbox changed ExternalRemote from %v for %q -> %q", wantExt, cmd, stripped)
		}
		top := WithoutOwnSandboxTopLevel(cmd)
		if !slices.Equal(cmd, orig) {
			t.Fatalf("WithoutOwnSandboxTopLevel mutated input slice: got %q, want %q", cmd, orig)
		}
		if HasExternalRemoteFlag(top[1:]) != wantExt {
			t.Fatalf("WithoutOwnSandboxTopLevel changed ExternalRemote from %v for %q -> %q", wantExt, cmd, top)
		}
	})
}

func TestSplitRemoteLaunchFlagValueAndDoubleDashRegressions(t *testing.T) {
	cases := []struct {
		name           string
		cmd            []string
		wantExternal   bool
		wantSkip       bool
		wantDoubleDash bool
	}{
		{
			name:         "sandbox value is --remote",
			cmd:          []string{"codex", "-s", "--remote"},
			wantExternal: false,
			wantSkip:     false,
		},
		{
			name:           "dangling -s before -- preserves end-of-options separator",
			cmd:            []string{"codex", "-s", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:           "dangling --sandbox before -- preserves end-of-options separator",
			cmd:            []string{"codex", "--sandbox", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:           "dangling -c before -- preserves end-of-options separator",
			cmd:            []string{"codex", "-c", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:         "model value is -s followed by real --remote",
			cmd:          []string{"codex", "-m", "-s", "--remote"},
			wantExternal: true,
			wantSkip:     true,
		},
		{
			name:         "approval value is --remote",
			cmd:          []string{"codex", "-a", "--remote"},
			wantExternal: false,
			wantSkip:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasExternalRemoteFlag(tc.cmd[1:]); got != tc.wantExternal {
				t.Fatalf("HasExternalRemoteFlag(%q) = %v, want %v", tc.cmd[1:], got, tc.wantExternal)
			}
			split := SplitRemoteLaunch(tc.cmd)
			if split.ExternalRemote != tc.wantExternal || split.SkipRemote != tc.wantSkip {
				t.Fatalf("SplitRemoteLaunch(%q) = (ExternalRemote=%v, SkipRemote=%v), want (%v, %v)",
					tc.cmd, split.ExternalRemote, split.SkipRemote, tc.wantExternal, tc.wantSkip)
			}
			stripped := WithoutOwnSandbox(tc.cmd)
			if got := HasExternalRemoteFlag(stripped[1:]); got != tc.wantExternal {
				t.Fatalf("WithoutOwnSandbox(%q) -> %q changed HasExternalRemoteFlag to %v, want %v",
					tc.cmd, stripped, got, tc.wantExternal)
			}
			top := WithoutOwnSandboxTopLevel(tc.cmd)
			if got := HasExternalRemoteFlag(top[1:]); got != tc.wantExternal {
				t.Fatalf("WithoutOwnSandboxTopLevel(%q) -> %q changed HasExternalRemoteFlag to %v, want %v",
					tc.cmd, top, got, tc.wantExternal)
			}
			if tc.wantDoubleDash {
				idx := slices.Index(stripped, "--")
				if idx < 0 || idx+1 >= len(stripped) || stripped[idx+1] != "--remote" {
					t.Fatalf("WithoutOwnSandbox(%q) -> %q did not preserve '-- --remote'", tc.cmd, stripped)
				}
			}
		})
	}
}
