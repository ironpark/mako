package keymap_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/keymap"
)

func mustChord(t *testing.T, s string) keymap.Chord {
	t.Helper()
	c, err := keymap.ParseChord(s)
	if err != nil {
		t.Fatalf("ParseChord(%q): %v", s, err)
	}
	return c
}

func TestParseChordAndSequenceNormalization(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	cases := []struct {
		raw        string
		wantCanon  string
		wantDarwin string
		wantLinux  string
	}{
		{
			raw:        "ctrl+b>c",
			wantCanon:  "ctrl+b>c",
			wantDarwin: "⌃B › C",
			wantLinux:  "Ctrl+B › C",
		},
		{
			raw:        " Shift + Ctrl + B > % ",
			wantCanon:  "ctrl+shift+b>shift+digit5",
			wantDarwin: "⌃⇧B › ⇧5",
			wantLinux:  "Ctrl+Shift+B › Shift+5",
		},
		{
			raw:        "ctrl+b > shift+5",
			wantCanon:  "ctrl+b>shift+digit5",
			wantDarwin: "⌃B › ⇧5",
			wantLinux:  "Ctrl+B › Shift+5",
		},
		{
			raw:        "option+m > r",
			wantCanon:  "alt+m>r",
			wantDarwin: "⌥M › R",
			wantLinux:  "Alt+M › R",
		},
		{
			raw:        "ctrl+w > g > h",
			wantCanon:  "ctrl+w>g>h",
			wantDarwin: "⌃W › G › H",
			wantLinux:  "Ctrl+W › G › H",
		},
		{
			raw:        "cmd+,",
			wantCanon:  "cmd+comma",
			wantDarwin: "⌘,",
			wantLinux:  "Ctrl+,",
		},
		{
			raw:        "ctrl++",
			wantCanon:  "ctrl+equal",
			wantDarwin: "⌃=",
			wantLinux:  "Ctrl+=",
		},
	}

	for _, tc := range cases {
		seq, err := keymap.ParseSequence(tc.raw)
		if err != nil {
			t.Fatalf("ParseSequence(%q): %v", tc.raw, err)
		}
		if got := seq.String(); got != tc.wantCanon {
			t.Errorf("ParseSequence(%q).String() = %q, want %q", tc.raw, got, tc.wantCanon)
		}
		if got := seq.Label("darwin"); got != tc.wantDarwin {
			t.Errorf("ParseSequence(%q).Label(darwin) = %q, want %q", tc.raw, got, tc.wantDarwin)
		}
		if got := seq.Label("linux"); got != tc.wantLinux {
			t.Errorf("ParseSequence(%q).Label(linux) = %q, want %q", tc.raw, got, tc.wantLinux)
		}
	}

	invalid := []string{
		"",
		"   ",
		"ctrl+b>",
		">c",
		"ctrl+b>>c",
		"ctrl+",
		"ctrl+notakey",
		"shift",
		"controlleft",
	}
	for _, raw := range invalid {
		if _, err := keymap.ParseSequence(raw); err == nil {
			t.Errorf("ParseSequence(%q) succeeded, want error", raw)
		}
	}

	// Normal mode requires step 1 to be modified or a function key, whereas
	// modal modes allow bare keys.
	if _, err := keymap.ParseNormalSequence("a"); err == nil {
		t.Error("ParseNormalSequence(\"a\") succeeded, want rejection")
	}
	if _, err := keymap.ParseNormalSequence("g>g"); err == nil {
		t.Error("ParseNormalSequence(\"g>g\") succeeded, want rejection")
	}
	if _, err := keymap.ParseNormalSequence("f5>a"); err != nil {
		t.Errorf("ParseNormalSequence(\"f5>a\") unexpected error: %v", err)
	}
	if _, err := keymap.ParseModeSequence("h"); err != nil {
		t.Errorf("ParseModeSequence(\"h\") unexpected error: %v", err)
	}
	if _, err := keymap.ParseModeSequence("g>g"); err != nil {
		t.Errorf("ParseModeSequence(\"g>g\") unexpected error: %v", err)
	}
	if _, err := keymap.ParseModeSequence("escape"); err == nil {
		t.Error("ParseModeSequence(\"escape\") succeeded, want reserved-escape rejection")
	}
}

func TestResolvePlatformDefaultsAndConflicts(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// On darwin, cmd+b is Meta+B while ctrl+b>c starts with Ctrl+B: clean!
	// On linux, cmd+b resolves to Ctrl+B, so default toggle_sidebar shadows ctrl+b>c!
	cfg := keymap.FileConfig{
		KeySequences: map[string]string{
			"ctrl+b>c": "new_session",
		},
	}

	darwinKM, err := keymap.Resolve(cfg, "darwin")
	if err != nil {
		t.Fatalf("Resolve(darwin): %v", err)
	}
	if darwinKM.HasIssues() {
		t.Fatalf("darwin keymap had unexpected issues: %#v", darwinKM.Issues)
	}

	linuxKM, err := keymap.Resolve(cfg, "linux")
	if err != nil {
		t.Fatalf("Resolve(linux): %v", err)
	}
	if !slices.ContainsFunc(linuxKM.Issues, func(iss keymap.Issue) bool {
		return iss.Kind == keymap.IssuePrefixConflict && iss.Mode == "normal"
	}) {
		t.Fatalf("expected prefix_conflict on linux between cmd+b (Ctrl+B) and ctrl+b>c, got %#v", linuxKM.Issues)
	}

	// All conflict and validation classes in one config.
	badCfg := keymap.FileConfig{
		Shortcuts: map[string]string{
			"toggle_sidebar": "cmd+s",       // duplicate with default save_file (cmd+s)
			"close_tab":      "ctrl+b>",     // invalid empty step
			"bogus_action":   "cmd+shift+y", // unknown action
		},
		KeySequences: map[string]string{
			"ctrl+w":   "next_tab",
			"ctrl+w>h": "focus_pane_left",    // prefix conflict with ctrl+w
			"ctrl+b>m": "mode:enter:missing", // undefined target mode
		},
		KeyModes: map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h":       "resize_pane_left",
					"H":       "resize_pane_right", // duplicate of "h" (case-insensitive key name)
					"g":       "reset_pane_sizes",
					"g>g":     "focus_pane_up", // prefix conflict inside modal mode
					"x":       "no_such_action",
					"bad+key": "resize_pane_down",
				},
			},
		},
	}

	rep, err := keymap.Resolve(badCfg, "darwin")
	if err != nil {
		t.Fatalf("Resolve(badCfg): %v", err)
	}
	wantKinds := []keymap.IssueKind{
		keymap.IssueDuplicateConflict,
		keymap.IssuePrefixConflict,
		keymap.IssueInvalidSequence,
		keymap.IssueUnknownAction,
		keymap.IssueUndefinedMode,
	}
	for _, wk := range wantKinds {
		if !slices.ContainsFunc(rep.Issues, func(iss keymap.Issue) bool { return iss.Kind == wk }) {
			t.Errorf("missing issue kind %q in %#v", wk, rep.Issues)
		}
	}
}

func TestEngineSequencesTimeoutAndModalModes(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	cfg := keymap.FileConfig{
		SequenceTimeoutMs: 500,
		Shortcuts: map[string]string{
			"new_tab": "ctrl+b>c", // alias for new_session
		},
		KeySequences: map[string]string{
			"ctrl+b>r":       "mode:resize",
			"ctrl+b>g":       "mode:enter:goto",
			"ctrl+b>p":       "mode:passthrough",
			"ctrl+b>w>h":     "focus_pane_left",
			"ctrl+b>shift+5": "split_pane_right",
		},
		KeyModes: map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h": "resize_pane_left",
					"l": "resize_pane_right",
					"q": "mode:exit",
				},
			},
			"goto": {
				Exclusive: true,
				OneShot:   true,
				Bindings: map[string]string{
					"g>g": "focus_pane_up",
					"r":   "mode:resize",
				},
			},
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n": "next_tab",
				},
			},
		},
	}
	km, err := keymap.Resolve(cfg, "darwin")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if km.HasIssues() {
		t.Fatalf("unexpected issues: %#v", km.Issues)
	}

	eng := keymap.NewEngine(km)
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. Complete 2-step sequence ctrl+b > c -> new_session.
	r1 := eng.Step(mustChord(t, "ctrl+b"), t0)
	if !r1.Consumed || !r1.Pending || r1.Action != "" || r1.PendingSequence.String() != "ctrl+b" {
		t.Fatalf("step 1 ctrl+b = %#v", r1)
	}
	r2 := eng.Step(mustChord(t, "c"), t0.Add(100*time.Millisecond))
	if !r2.Consumed || r2.Pending || r2.Action != "new_session" {
		t.Fatalf("step 2 c = %#v", r2)
	}

	// 2. Escape cancels pending sequence and consumes Escape.
	eng.Step(mustChord(t, "ctrl+b"), t0)
	rEsc := eng.Step(mustChord(t, "escape"), t0.Add(50*time.Millisecond))
	if !rEsc.Consumed || !rEsc.CancelledSequence || eng.HasPending() {
		t.Fatalf("escape during pending = %#v, hasPending=%v", rEsc, eng.HasPending())
	}

	// 3. Timeout expires pending sequence cleanly.
	eng.Step(mustChord(t, "ctrl+b"), t0)
	rAfterTimeout := eng.Step(mustChord(t, "c"), t0.Add(600*time.Millisecond))
	if rAfterTimeout.Consumed || rAfterTimeout.Action != "" || eng.HasPending() {
		t.Fatalf("after timeout bare 'c' should not trigger sequence: %#v", rAfterTimeout)
	}

	// 4. 3-step sequence ctrl+b > w > h -> focus_pane_left.
	eng.Step(mustChord(t, "ctrl+b"), t0)
	rw := eng.Step(mustChord(t, "w"), t0.Add(200*time.Millisecond))
	if !rw.Consumed || !rw.Pending || rw.PendingSequence.String() != "ctrl+b>w" {
		t.Fatalf("step 2 w = %#v", rw)
	}
	rh := eng.Step(mustChord(t, "h"), t0.Add(350*time.Millisecond))
	if !rh.Consumed || rh.Action != "focus_pane_left" || eng.HasPending() {
		t.Fatalf("step 3 h = %#v", rh)
	}

	// 5. Sticky exclusive mode (`resize`): repeated actions stay in mode,
	// unmatched keys are consumed, and Escape exits cleanly.
	eng.Step(mustChord(t, "ctrl+b"), t0)
	rEnter := eng.Step(mustChord(t, "r"), t0.Add(50*time.Millisecond))
	if !rEnter.Consumed || rEnter.EnteredMode != "resize" || eng.ActiveMode() != "resize" {
		t.Fatalf("enter resize = %#v, active=%q", rEnter, eng.ActiveMode())
	}
	for i := range 2 {
		res := eng.Step(mustChord(t, "h"), t0.Add(time.Duration(i+1)*60*time.Millisecond))
		if !res.Consumed || res.Action != "resize_pane_left" || eng.ActiveMode() != "resize" {
			t.Fatalf("sticky resize #%d = %#v, active=%q", i, res, eng.ActiveMode())
		}
	}
	// Unmatched key 'z' in exclusive mode is consumed with no action.
	rz := eng.Step(mustChord(t, "z"), t0.Add(200*time.Millisecond))
	if !rz.Consumed || rz.Action != "" || eng.ActiveMode() != "resize" {
		t.Fatalf("unmatched key in exclusive mode = %#v", rz)
	}
	// Escape exits sticky modal mode cleanly and consumes Escape.
	rExit := eng.Step(mustChord(t, "escape"), t0.Add(250*time.Millisecond))
	if !rExit.Consumed || rExit.ExitedMode != "resize" || eng.ActiveMode() != "" {
		t.Fatalf("escape from resize = %#v, active=%q", rExit, eng.ActiveMode())
	}

	// 6. One-shot mode (`goto`) with multi-step sequence `g>g` exits automatically
	// after one action executes.
	eng.Step(mustChord(t, "ctrl+b"), t0)
	eng.Step(mustChord(t, "g"), t0.Add(20*time.Millisecond))
	if eng.ActiveMode() != "goto" {
		t.Fatalf("active mode = %q, want goto", eng.ActiveMode())
	}
	rg1 := eng.Step(mustChord(t, "g"), t0.Add(40*time.Millisecond))
	if !rg1.Consumed || !rg1.Pending || eng.ActiveMode() != "goto" {
		t.Fatalf("goto g1 = %#v", rg1)
	}
	rg2 := eng.Step(mustChord(t, "g"), t0.Add(60*time.Millisecond))
	if !rg2.Consumed || rg2.Action != "focus_pane_up" || rg2.ExitedMode != "goto" || eng.ActiveMode() != "" {
		t.Fatalf("goto g2 = %#v, active=%q", rg2, eng.ActiveMode())
	}

	// 7. One-shot mode transitioning into another mode (`r` -> `mode:resize`)
	// lands in `resize` instead of clearing it.
	eng.EnterMode("goto")
	rTrans := eng.Step(mustChord(t, "r"), t0)
	if !rTrans.Consumed || rTrans.EnteredMode != "resize" || eng.ActiveMode() != "resize" {
		t.Fatalf("transition goto->resize = %#v, active=%q", rTrans, eng.ActiveMode())
	}
	// `q` -> `mode:exit` exits cleanly.
	rQ := eng.Step(mustChord(t, "q"), t0)
	if !rQ.Consumed || rQ.ExitedMode != "resize" || eng.ActiveMode() != "" {
		t.Fatalf("q mode:exit = %#v, active=%q", rQ, eng.ActiveMode())
	}

	// 8. Non-exclusive mode (`passthrough`): matched 'n' runs action, unmatched
	// 'a' passes through (Consumed=false), normal shortcut cmd+k runs, and
	// Escape exits mode cleanly (Consumed=true).
	eng.EnterMode("passthrough")
	rn := eng.Step(mustChord(t, "n"), t0)
	if !rn.Consumed || rn.Action != "next_tab" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("passthrough n = %#v", rn)
	}
	ra := eng.Step(mustChord(t, "a"), t0)
	if ra.Consumed || ra.Action != "" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("passthrough unmatched 'a' should pass through, got %#v", ra)
	}
	rk := eng.Step(mustChord(t, "cmd+k"), t0)
	if !rk.Consumed || rk.Action != "command_palette" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("passthrough normal shortcut cmd+k = %#v", rk)
	}
	rPassthroughEsc := eng.Step(mustChord(t, "escape"), t0)
	if !rPassthroughEsc.Consumed || rPassthroughEsc.ExitedMode != "passthrough" || eng.ActiveMode() != "" {
		t.Fatalf("passthrough escape = %#v", rPassthroughEsc)
	}
}

func TestLoadFileMissingAndNormalize(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	cfg, loaded, err := keymap.LoadFile(filepath.Join(dir, "gui.json"))
	if err != nil || loaded || cfg.Shortcuts != nil {
		t.Fatalf("LoadFile missing = (%#v, %v, %v)", cfg, loaded, err)
	}

	norm := keymap.NormalizeConfig(keymap.FileConfig{
		Shortcuts: map[string]string{
			"new_tab":        " Ctrl+B > C ",
			"toggle_sidebar": "cmd+b", // default -> omitted
			"save_file":      "a",     // invalid bare key -> omitted
		},
		KeySequences: map[string]string{
			" ctrl+b > % ": "split_horizontal",
		},
		KeyModes: map[string]keymap.ModeConfig{
			" resize ": {
				Exclusive: true,
				Bindings: map[string]string{
					" H ": "resize_pane_left",
					" q ": "mode:exit",
				},
			},
		},
		SequenceTimeoutMs: 1500, // default -> omitted
	})
	if norm.SequenceTimeoutMs != 0 {
		t.Errorf("SequenceTimeoutMs = %d, want 0 (default omitted)", norm.SequenceTimeoutMs)
	}
	if got := norm.Shortcuts["new_session"]; got != "ctrl+b>c" {
		t.Errorf("Shortcuts[new_session] = %q, want ctrl+b>c", got)
	}
	if _, ok := norm.Shortcuts["toggle_sidebar"]; ok {
		t.Errorf("default toggle_sidebar should be omitted: %#v", norm.Shortcuts)
	}
	if got := norm.KeySequences["ctrl+b>shift+digit5"]; got != "split_pane_right" {
		t.Errorf("KeySequences = %#v", norm.KeySequences)
	}
	if got := norm.KeyModes["resize"].Bindings["h"]; got != "resize_pane_left" {
		t.Errorf("KeyModes[resize] = %#v", norm.KeyModes["resize"])
	}

	// Non-primary actions configured under `shortcuts` are preserved by
	// NormalizeConfig and intercepted by Engine.ShouldInterceptBeforeWidget.
	nonPrimaryNorm := keymap.NormalizeConfig(keymap.FileConfig{
		Shortcuts: map[string]string{
			"next_tab":         "alt+cmd+right",
			"split_horizontal": "ctrl+b>%",
		},
	})
	if got := nonPrimaryNorm.Shortcuts["next_tab"]; got != "cmd+alt+arrowright" {
		t.Errorf("Shortcuts[next_tab] = %q, want cmd+alt+arrowright", got)
	}
	if got := nonPrimaryNorm.Shortcuts["split_pane_right"]; got != "ctrl+b>shift+digit5" {
		t.Errorf("Shortcuts[split_pane_right] = %q, want ctrl+b>shift+digit5", got)
	}
	npKM, err := keymap.Resolve(nonPrimaryNorm, "darwin")
	if err != nil {
		t.Fatalf("Resolve(nonPrimaryNorm): %v", err)
	}
	npEng := keymap.NewEngine(npKM)
	chNext := keymap.Chord{Key: keymap.KeyArrowRight, Mods: keymap.Mods{Alt: true, Meta: true}}
	if !npEng.ShouldInterceptBeforeWidget(chNext, time.Now()) {
		t.Error("expected ShouldInterceptBeforeWidget=true for 1-step non-primary shortcut")
	}
	if res := npEng.Step(chNext, time.Now()); !res.Consumed || res.Action != "next_tab" {
		t.Errorf("Step(next_tab) = %#v", res)
	}
}

// A chord the user binds runs their action, also where a default has the chord.
func TestAUserBindingWinsOverADefaultOnItsChord(t *testing.T) {
	plain, err := keymap.Resolve(keymap.FileConfig{}, "darwin")
	if err != nil {
		t.Fatal(err)
	}
	was := keymap.NewEngine(plain).Step(mustChord(t, "cmd+t"), time.Now()).Action
	if was == "" || was == "toggle_details" {
		t.Fatalf("cmd+t is %q by default; the test needs a chord a default binds to something else", was)
	}
	km, err := keymap.Resolve(keymap.FileConfig{KeySequences: map[string]string{"cmd+t": "toggle_details"}}, "darwin")
	if err != nil {
		t.Fatal(err)
	}
	if got := keymap.NewEngine(km).Step(mustChord(t, "cmd+t"), time.Now()).Action; got != "toggle_details" {
		t.Fatalf("cmd+t ran %q, want the user's toggle_details (default: %q)", got, was)
	}
}

// On Linux and Windows, default toggle_sidebar ("cmd+b") resolves to Ctrl+B.
// User-defined multi-step sequences starting with Ctrl+B (ctrl+b>c, ctrl+b>%,
// ctrl+b>r) must enter pending-prefix state and fire the user's action rather
// than immediately triggering toggle_sidebar.
func TestUserMultiStepSequencePrefixWinsOverDefaultOnLinuxAndWindows(t *testing.T) {
	cfg := keymap.FileConfig{
		Shortcuts: map[string]string{
			"new_session": "ctrl+b>c",
		},
		KeySequences: map[string]string{
			"ctrl+b>%": "split_pane_right",
			"ctrl+b>r": "mode:resize",
			"ctrl+b>p": "mode:passthrough",
		},
		KeyModes: map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h": "resize_pane_left",
				},
			},
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n": "next_tab",
				},
			},
		},
	}

	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			// Verify default alone runs toggle_sidebar on Ctrl+B.
			plain, err := keymap.Resolve(keymap.FileConfig{}, platform)
			if err != nil {
				t.Fatalf("Resolve(plain, %q): %v", platform, err)
			}
			if got := keymap.NewEngine(plain).Step(mustChord(t, "ctrl+b"), time.Now()).Action; got != "toggle_sidebar" {
				t.Fatalf("plain ctrl+b on %s ran %q, want toggle_sidebar", platform, got)
			}

			km, err := keymap.Resolve(cfg, platform)
			if err != nil {
				t.Fatalf("Resolve(cfg, %q): %v", platform, err)
			}
			// Prefix conflict is reported with the user sequence shadowing the default.
			if !slices.ContainsFunc(km.Issues, func(iss keymap.Issue) bool {
				return iss.Kind == keymap.IssuePrefixConflict &&
					iss.Mode == "normal" &&
					iss.Sequence == "ctrl+b>c" &&
					iss.OtherSeq == "cmd+b"
			}) {
				t.Fatalf("expected prefix_conflict where ctrl+b>c shadows default cmd+b on %s, got %#v", platform, km.Issues)
			}

			eng := keymap.NewEngine(km)
			t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

			if !eng.ShouldInterceptBeforeWidget(mustChord(t, "ctrl+b"), t0) {
				t.Fatalf("ShouldInterceptBeforeWidget(ctrl+b) = false on %s, want true", platform)
			}

			// 1. ctrl+b > c enters pending state on ctrl+b and fires new_session on c.
			s1 := eng.Step(mustChord(t, "ctrl+b"), t0)
			if !s1.Consumed || !s1.Pending || s1.Action != "" || s1.PendingSequence.String() != "ctrl+b" {
				t.Fatalf("step 1 ctrl+b on %s = %#v, want pending without toggle_sidebar", platform, s1)
			}
			s2 := eng.Step(mustChord(t, "c"), t0.Add(40*time.Millisecond))
			if !s2.Consumed || s2.Pending || s2.Action != "new_session" {
				t.Fatalf("step 2 c on %s = %#v, want new_session", platform, s2)
			}

			// 2. ctrl+b > % fires split_pane_right without triggering toggle_sidebar.
			s1 = eng.Step(mustChord(t, "ctrl+b"), t0)
			if !s1.Consumed || !s1.Pending || s1.Action != "" {
				t.Fatalf("step 1 ctrl+b (for %%) on %s = %#v", platform, s1)
			}
			sPct := eng.Step(mustChord(t, "%"), t0.Add(40*time.Millisecond))
			if !sPct.Consumed || sPct.Pending || sPct.Action != "split_pane_right" {
				t.Fatalf("step 2 %% on %s = %#v, want split_pane_right", platform, sPct)
			}

			// 3. ctrl+b > p enters non-exclusive passthrough mode, and ctrl+b > c
			// still enters pending state and runs new_session inside passthrough mode.
			eng.Step(mustChord(t, "ctrl+b"), t0)
			sEnter := eng.Step(mustChord(t, "p"), t0.Add(40*time.Millisecond))
			if !sEnter.Consumed || sEnter.EnteredMode != "passthrough" || eng.ActiveMode() != "passthrough" {
				t.Fatalf("enter passthrough on %s = %#v", platform, sEnter)
			}
			sp1 := eng.Step(mustChord(t, "ctrl+b"), t0)
			if !sp1.Consumed || !sp1.Pending || sp1.Action != "" {
				t.Fatalf("passthrough step 1 ctrl+b on %s = %#v", platform, sp1)
			}
			sp2 := eng.Step(mustChord(t, "c"), t0.Add(40*time.Millisecond))
			if !sp2.Consumed || sp2.Pending || sp2.Action != "new_session" || eng.ActiveMode() != "passthrough" {
				t.Fatalf("passthrough step 2 c on %s = %#v, mode=%q", platform, sp2, eng.ActiveMode())
			}
		})
	}
}

func TestParsePlusAndGreaterThanEdgeCases(t *testing.T) {
	// 1. "+", "plus", "=", "equal", "ctrl++", "ctrl+plus" normalize consistently
	// without implicitly adding Shift on "+", while "shift++" preserves Shift.
	for _, raw := range []string{"+", "plus", "=", "equal"} {
		ch, err := keymap.ParseChord(raw)
		if err != nil {
			t.Fatalf("ParseChord(%q): %v", raw, err)
		}
		if got := ch.String(); got != "equal" {
			t.Errorf("ParseChord(%q) = %q, want %q", raw, got, "equal")
		}
	}
	for _, raw := range []string{"ctrl++", "ctrl+plus", "ctrl+=", "ctrl+equal"} {
		ch, err := keymap.ParseChord(raw)
		if err != nil {
			t.Fatalf("ParseChord(%q): %v", raw, err)
		}
		if got := ch.String(); got != "ctrl+equal" {
			t.Errorf("ParseChord(%q) = %q, want %q", raw, got, "ctrl+equal")
		}
	}
	shiftPlus, err := keymap.ParseChord("shift++")
	if err != nil || shiftPlus.String() != "shift+equal" {
		t.Fatalf("ParseChord(\"shift++\") = (%q, %v), want shift+equal", shiftPlus.String(), err)
	}

	// 2. Binding literal '>' inside ParseSequence via 'gt', 'greater', or '\>',
	// while keeping 'ctrl+\>c' parsed as 'ctrl+backslash>c'.
	seqCases := map[string]string{
		"ctrl+b>gt":        "ctrl+b>shift+period",
		"ctrl+b>greater":   "ctrl+b>shift+period",
		`ctrl+b>\>`:        "ctrl+b>shift+period",
		`ctrl+b > \> > c`:  "ctrl+b>shift+period>c",
		`\>`:               "shift+period",
		"ctrl+b>lt":        "ctrl+b>shift+comma",
		`ctrl+\>c`:         "ctrl+backslash>c",
		`ctrl+\ > \>`:      "ctrl+backslash>shift+period",
		"ctrl+tab":         "ctrl+tab",
		"ctrl+shift+tab":   "ctrl+shift+tab",
		"ctrl+b>tab":       "ctrl+b>tab",
		"ctrl+b>shift+tab": "ctrl+b>shift+tab",
	}
	for raw, want := range seqCases {
		seq, err := keymap.ParseSequence(raw)
		if err != nil {
			t.Fatalf("ParseSequence(%q): %v", raw, err)
		}
		if got := seq.String(); got != want {
			t.Errorf("ParseSequence(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNonExclusiveModeNormalSequencesOneShotAndTwoStepEscape(t *testing.T) {
	cfg := keymap.FileConfig{
		SequenceTimeoutMs: 500,
		Shortcuts: map[string]string{
			"new_session":   "ctrl+b>c",
			"action:deploy": "ctrl+b>d",
		},
		KeySequences: map[string]string{
			"ctrl+b>x":  "split_pane_right",
			"ctrl+x>1":  "focus_pane_left",
			"ctrl+b>m":  "action:custom_run",
			"ctrl+tab":  "next_tab",
			"ctrl+b>gt": "focus_pane_right",
		},
		KeyModes: map[string]keymap.ModeConfig{
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n":        "next_tab",
					"ctrl+b>n": "prev_tab", // shares 'ctrl+b' prefix with normal-mode ctrl+b>c!
				},
			},
			"oneshot_pass": {
				Exclusive: false,
				OneShot:   true,
				Bindings: map[string]string{
					"n":   "next_tab",
					"g>g": "focus_pane_up",
				},
			},
			"modonly_pass": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"ctrl+n": "next_tab",
				},
			},
		},
	}
	km, err := keymap.Resolve(cfg, "darwin")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if km.HasIssues() {
		t.Fatalf("unexpected issues: %#v", km.Issues)
	}

	eng := keymap.NewEngine(km)
	t0 := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)

	// SuppressesTextInput is false in normal mode and modified-only passthrough mode,
	// and true when pending or in a bare-key passthrough mode.
	if eng.SuppressesTextInput(t0) {
		t.Fatal("SuppressesTextInput should be false in idle normal mode")
	}
	eng.EnterMode("modonly_pass")
	if eng.SuppressesTextInput(t0) {
		t.Fatal("SuppressesTextInput should be false in modified-only non-exclusive mode")
	}
	eng.EnterMode("passthrough")
	if !eng.SuppressesTextInput(t0) {
		t.Fatal("SuppressesTextInput should be true in bare-key non-exclusive mode")
	}

	// 1. Inside non-exclusive `passthrough` mode, normal-mode sequence `ctrl+x>1`
	// (distinct prefix) completes cleanly without leaving `passthrough` mode.
	r1 := eng.Step(mustChord(t, "ctrl+x"), t0)
	if !r1.Consumed || !r1.Pending || eng.ActiveMode() != "passthrough" {
		t.Fatalf("passthrough ctrl+x step 1 = %#v, mode=%q", r1, eng.ActiveMode())
	}
	r2 := eng.Step(mustChord(t, "1"), t0.Add(50*time.Millisecond))
	if !r2.Consumed || r2.Action != "focus_pane_left" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("passthrough ctrl+x>1 step 2 = %#v, mode=%q", r2, eng.ActiveMode())
	}

	// 2. Shared prefix `ctrl+b`: `ctrl+b>n` matches mode's `prev_tab`, while
	// `ctrl+b>c` falls back to normal mode's `new_session`, and `ctrl+b>gt` (`>`)
	// falls back to normal mode's `focus_pane_right`!
	eng.Step(mustChord(t, "ctrl+b"), t0)
	if res := eng.Step(mustChord(t, "n"), t0.Add(40*time.Millisecond)); !res.Consumed || res.Action != "prev_tab" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("shared prefix mode match ctrl+b>n = %#v, mode=%q", res, eng.ActiveMode())
	}
	eng.Step(mustChord(t, "ctrl+b"), t0)
	if res := eng.Step(mustChord(t, "c"), t0.Add(40*time.Millisecond)); !res.Consumed || res.Action != "new_session" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("shared prefix normal fallback ctrl+b>c = %#v, mode=%q", res, eng.ActiveMode())
	}
	eng.Step(mustChord(t, "ctrl+b"), t0)
	if res := eng.Step(mustChord(t, ">"), t0.Add(40*time.Millisecond)); !res.Consumed || res.Action != "focus_pane_right" || eng.ActiveMode() != "passthrough" {
		t.Fatalf("ctrl+b>gt fallback = %#v, mode=%q", res, eng.ActiveMode())
	}

	// 3. `one_shot: true` non-exclusive mode (`oneshot_pass`) MUST NOT exit when a
	// normal-mode fallback (1-step `cmd+k` or multi-step `ctrl+b>c`) fires, and
	// MUST exit when its own mode binding (`n`) fires!
	eng.EnterMode("oneshot_pass")
	if res := eng.Step(mustChord(t, "cmd+k"), t0); !res.Consumed || res.Action != "command_palette" || res.ExitedMode != "" || eng.ActiveMode() != "oneshot_pass" {
		t.Fatalf("oneshot_pass normal 1-step fallback exited mode: %#v, mode=%q", res, eng.ActiveMode())
	}
	eng.Step(mustChord(t, "ctrl+b"), t0)
	if res := eng.Step(mustChord(t, "d"), t0.Add(30*time.Millisecond)); !res.Consumed || res.Action != "action:deploy" || res.ExitedMode != "" || eng.ActiveMode() != "oneshot_pass" {
		t.Fatalf("oneshot_pass normal multi-step fallback exited mode: %#v, mode=%q", res, eng.ActiveMode())
	}

	// 4. Two-step Escape: pressing Escape during a pending sequence `g` inside
	// `oneshot_pass` cancels ONLY the pending sequence while keeping `oneshot_pass`
	// active; pressing Escape a second time exits `oneshot_pass`!
	if res := eng.Step(mustChord(t, "g"), t0); !res.Pending || eng.ActiveMode() != "oneshot_pass" {
		t.Fatalf("oneshot_pass step 1 'g' = %#v", res)
	}
	rCancelSeq := eng.Step(mustChord(t, "escape"), t0.Add(20*time.Millisecond))
	if !rCancelSeq.Consumed || !rCancelSeq.CancelledSequence || rCancelSeq.ExitedMode != "" || eng.HasPending() || eng.ActiveMode() != "oneshot_pass" {
		t.Fatalf("first Escape during pending sequence in mode = %#v, pending=%v, mode=%q",
			rCancelSeq, eng.HasPending(), eng.ActiveMode())
	}
	// Now firing mode binding 'n' executes next_tab AND exits oneshot_pass.
	if res := eng.Step(mustChord(t, "n"), t0.Add(30*time.Millisecond)); !res.Consumed || res.Action != "next_tab" || res.ExitedMode != "oneshot_pass" || eng.ActiveMode() != "" {
		t.Fatalf("oneshot_pass mode binding 'n' = %#v, mode=%q", res, eng.ActiveMode())
	}
}

func TestNormalizeConfigDeterministicKeyModesAndCustomActions(t *testing.T) {
	// Whitespace-variant duplicate mode keys must normalize deterministically
	// across repeated runs instead of depending on Go map iteration order.
	cfg := keymap.FileConfig{
		Shortcuts: map[string]string{
			"Action:Run_Tests": " Cmd+Shift+Y ",
		},
		KeySequences: map[string]string{
			"ctrl+b>t": "action:triage",
		},
		KeyModes: map[string]keymap.ModeConfig{
			"resize":  {Description: "canonical", Exclusive: false, Bindings: map[string]string{"h": "resize_pane_left"}},
			" resize": {Description: "leading-space", Exclusive: true, Bindings: map[string]string{"h": "resize_pane_right"}},
		},
	}
	first := keymap.NormalizeConfig(cfg)
	for range 30 {
		got := keymap.NormalizeConfig(cfg)
		if got.KeyModes["resize"].Description != first.KeyModes["resize"].Description ||
			got.KeyModes["resize"].Exclusive != first.KeyModes["resize"].Exclusive ||
			got.KeyModes["resize"].Bindings["h"] != first.KeyModes["resize"].Bindings["h"] {
			t.Fatalf("NormalizeConfig KeyModes non-deterministic: %#v vs %#v", got.KeyModes, first.KeyModes)
		}
	}
	if got := first.Shortcuts["action:Run_Tests"]; got != "cmd+shift+y" {
		t.Fatalf("Shortcuts[action:Run_Tests] = %q, want cmd+shift+y", got)
	}
	if got := first.KeySequences["ctrl+b>t"]; got != "action:triage" {
		t.Fatalf("KeySequences[ctrl+b>t] = %q, want action:triage", got)
	}
}
