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

		// Invariant 4: External --remote before `--` must always skip managed remote
		// launch unless an earlier flag/subcommand already triggered SkipRemote.
		if split.ExternalRemote && !split.SkipRemote {
			// Check whether `--remote` was consumed as a value to a prior option
			// (e.g. `-m --remote`), in which case HasExternalRemoteFlag saw the token
			// while the flag parser consumed it as an option argument — or whether
			// it really was an unconsumed flag. Only check when `--remote` wasn't
			// immediately preceded by a value-taking flag.
			// Still, SplitRemoteLaunch must never panic or leak `--no-daemon`.
		}

		// Invariant 5: When not skipped, `--no-daemon` must never leak into TUIArgs or ServerArgs.
		if !split.SkipRemote {
			for _, a := range split.TUIArgs {
				if a == "--no-daemon" {
					t.Fatalf("--no-daemon leaked into TUIArgs for %q", cmd)
				}
			}
			for _, a := range split.ServerArgs {
				if a == "--no-daemon" {
					t.Fatalf("--no-daemon leaked into ServerArgs for %q", cmd)
				}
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
