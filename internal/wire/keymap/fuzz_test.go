package keymap_test

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/keymap"
)

func FuzzParseChord(f *testing.F) {
	seeds := []string{
		"",
		"+",
		"plus",
		"=",
		"ctrl++",
		"ctrl+plus",
		"shift++",
		"cmd+,",
		"cmd+shift+p",
		"ctrl+alt+shift+meta+f12",
		"gt",
		"greater",
		`\>`,
		`ctrl+\`,
		"option+arrowleft",
		"escape",
		"ctrl+tab",
		"ctrl+shift+tab",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		ch, err := keymap.ParseChord(raw)
		if err != nil {
			return
		}
		if ch.Key == keymap.KeyNone {
			t.Fatalf("ParseChord(%q) returned KeyNone without error", raw)
		}
		canon := ch.String()
		ch2, err := keymap.ParseChord(canon)
		if err != nil {
			t.Fatalf("re-parse canonical chord %q (from %q) failed: %v", canon, raw, err)
		}
		if ch2 != ch {
			t.Fatalf("canonical round-trip mismatch for %q -> %q: got %+v, want %+v", raw, canon, ch2, ch)
		}
		for _, plat := range []string{"darwin", "linux", "windows"} {
			if ch.Label(plat) == "" {
				t.Fatalf("empty Label(%s) for %+v", plat, ch)
			}
			if !ch.SameOn(ch2, plat) {
				t.Fatalf("SameOn(%s) false for identical round-tripped chord %+v", plat, ch)
			}
		}
	})
}

func FuzzParseSequence(f *testing.F) {
	seeds := []string{
		"",
		"ctrl+b>c",
		"ctrl+b>%",
		`ctrl+b>\>`,
		`ctrl+b>gt`,
		`ctrl+\>c`,
		"ctrl+w > g > h",
		"f5>a>b",
		"ctrl+b>>c",
		"ctrl+b>",
		">c",
		`\>`,
		"ctrl+tab",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		seq, err := keymap.ParseSequence(raw)
		if err != nil {
			return
		}
		if len(seq.Steps) == 0 {
			t.Fatalf("ParseSequence(%q) returned 0 steps without error", raw)
		}
		canon := seq.String()
		seq2, err := keymap.ParseSequence(canon)
		if err != nil {
			t.Fatalf("re-parse canonical sequence %q (from %q) failed: %v", canon, raw, err)
		}
		if seq2.String() != canon {
			t.Fatalf("canonical sequence round-trip mismatch for %q: %q vs %q", raw, canon, seq2.String())
		}
		for _, plat := range []string{"darwin", "linux", "windows"} {
			if seq.Label(plat) == "" {
				t.Fatalf("empty sequence Label(%s) for %q", plat, canon)
			}
			if !seq.SameOn(seq2, plat) {
				t.Fatalf("SameOn(%s) false for round-tripped sequence %q", plat, canon)
			}
		}
		_, _ = keymap.ParseNormalSequence(raw)
		_, _ = keymap.ParseModeSequence(raw)
	})
}

func FuzzEngineStep(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{10, 0, 11, 2, 255, 3, 12, 0})
	f.Add([]byte{4, 1, 4, 1, 9, 0})
	f.Add([]byte("201080\xef0"))

	cfg := keymap.FileConfig{
		SequenceTimeoutMs: 300,
		Shortcuts: map[string]string{
			"new_session": "ctrl+b>c",
		},
		KeySequences: map[string]string{
			"ctrl+b>r":   "mode:resize",
			"ctrl+b>p":   "mode:passthrough",
			"ctrl+b>o":   "mode:oneshot_pass",
			"ctrl+b>w>h": "focus_pane_left",
			"ctrl+tab":   "next_tab",
		},
		KeyModes: map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h":   "resize_pane_left",
					"g>g": "focus_pane_up",
					"q":   "mode:exit",
				},
			},
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n":   "next_tab",
					"g>d": "toggle_details",
				},
			},
			"oneshot_pass": {
				Exclusive: false,
				OneShot:   true,
				Bindings: map[string]string{
					"n": "next_tab",
				},
			},
		},
	}
	km, err := keymap.Resolve(cfg, "darwin")
	if err != nil {
		f.Fatalf("Resolve seed keymap: %v", err)
	}
	palette := []keymap.Chord{
		{Key: keymap.KeyEscape},
		{Key: keymap.KeyB, Mods: keymap.Mods{Ctrl: true}},
		{Key: keymap.KeyK, Mods: keymap.Mods{Meta: true}},
		{Key: keymap.KeyTab, Mods: keymap.Mods{Ctrl: true}},
		{Key: keymap.KeyC},
		{Key: keymap.KeyR},
		{Key: keymap.KeyP},
		{Key: keymap.KeyO},
		{Key: keymap.KeyW},
		{Key: keymap.KeyH},
		{Key: keymap.KeyG},
		{Key: keymap.KeyD},
		{Key: keymap.KeyN},
		{Key: keymap.KeyQ},
		{Key: keymap.KeyZ},
		{},
	}

	f.Fuzz(func(t *testing.T, stream []byte) {
		eng := keymap.NewEngine(km)
		now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i+1 < len(stream); i += 2 {
			ch := palette[int(stream[i])%len(palette)]
			dt := time.Duration(stream[i+1]) * 5 * time.Millisecond
			now = now.Add(dt)

			_ = eng.ShouldInterceptBeforeWidget(ch, now)
			_ = eng.SuppressesTextInput(now)
			wasPending := eng.HasPending()
			wasMode := eng.ActiveMode()
			res := eng.Step(ch, now)

			if res.ActiveMode != eng.ActiveMode() {
				t.Fatalf("StepResult.ActiveMode=%q != eng.ActiveMode()=%q", res.ActiveMode, eng.ActiveMode())
			}
			if res.Pending != eng.HasPending() {
				t.Fatalf("StepResult.Pending=%v != eng.HasPending()=%v", res.Pending, eng.HasPending())
			}
			// Invariant: plain Escape always cancels pending sequence first (if pending
			// had not timed out) or exits active mode when no sequence was pending.
			if ch.IsPlainEscape() {
				if eng.HasPending() {
					t.Fatal("plain Escape left a pending sequence active")
				}
				if !wasPending && wasMode != "" && eng.ActiveMode() != "" {
					t.Fatalf("plain Escape with no pending sequence failed to exit mode %q", wasMode)
				}
			}
		}
	})
}

// FuzzBindingOf checks BindingOf against the engine: the keys it gives for an
// action run that action, and it gives none only where no binding's keys do.
func FuzzBindingOf(f *testing.F) {
	f.Add("cmd+1", "toggle_sidebar", "cmd+2>a", "next_tab", "cmd+3")
	f.Add("ctrl+1", "go_to_agent_2", "ctrl+b>1", "go_to_agent_1", "ctrl+b")
	f.Add("cmd+4>a", "go_to_agent_4", "cmd+4>a>b", "go_to_agent_5", "cmd+4")
	f.Add("f1", "action:deploy", "f1>f2", "go_to_agent_1", "f1>f2")

	f.Fuzz(func(t *testing.T, seqA, actA, seqB, actB, chord string) {
		cfg := keymap.FileConfig{
			Shortcuts:    map[string]string{"go_to_agent_1": chord},
			KeySequences: map[string]string{seqA: actA, seqB: actB},
		}
		for _, plat := range []string{"darwin", "linux"} {
			km, err := keymap.Resolve(cfg, plat)
			if err != nil {
				t.Fatal(err)
			}
			runs := func(b keymap.ResolvedBinding) bool {
				eng, now := keymap.NewEngine(km), time.Now()
				steps := b.ParsedSequence().Steps
				for i, ch := range steps {
					res := eng.Step(ch, now)
					if i == len(steps)-1 {
						return res.Action == b.Action
					}
					if !res.Pending {
						return false
					}
				}
				return false
			}
			for _, spec := range keymap.PrimaryActions() {
				got, ok := km.BindingOf(spec.ID)
				if ok && !runs(got) {
					t.Fatalf("%s: BindingOf(%s) = %q, which does not run it", plat, spec.ID, got.Sequence)
				}
				if ok {
					continue
				}
				for _, b := range km.Bindings {
					if b.Action == spec.ID && runs(b) {
						t.Fatalf("%s: BindingOf(%s) found none, but %q runs it", plat, spec.ID, b.Sequence)
					}
				}
			}
		}
	})
}
