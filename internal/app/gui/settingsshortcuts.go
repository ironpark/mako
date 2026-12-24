package gui

import (
	"image/color"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/keymap"
)

// Settings ▸ Shortcuts: Mako's own, by what they are for, each to be
// recorded anew; the terminal's, which are fixed; and the sequences and
// modes gui.json sets.

// shortcutGroups say which of the shortcuts to list under a heading, in
// order. Those to an agent by number, and any in none of these, are listed
// with the agents and the window.
var shortcutGroups = struct{ sessions, waiting, files []string }{
	sessions: []string{"new_session", "close_tab", "reopen_session", "rename_session", "toggle_chat", "side_question"},
	waiting:  []string{"next_waiting", "open_inbox", "allow_approval", "deny_approval"},
	files: []string{"quick_open", "search_project", "find_in_session", "find_next", "find_prev", "save_file",
		"toggle_preview", "next_diff", "prev_diff"},
}

// specsOf are the shortcuts of ids.
func specsOf(ids []string) []shortcutSpec {
	out := make([]shortcutSpec, 0, len(ids))
	for _, id := range ids {
		if spec, ok := shortcutByID(id); ok {
			out = append(out, spec)
		}
	}
	return out
}

// otherShortcuts are the shortcuts no group lists: those to an agent by
// number, or the rest, which are the window's.
func otherShortcuts(agents bool) []shortcutSpec {
	listed := slices.Concat(shortcutGroups.sessions, shortcutGroups.waiting, shortcutGroups.files)
	var out []shortcutSpec
	for _, spec := range shortcutList {
		if _, ok := agentSlotOf(spec.ID); ok == agents && !slices.Contains(listed, spec.ID) {
			out = append(out, spec)
		}
	}
	return out
}

func shortcutsSettings(m *model) ggui.Widget {
	st := shortcutStateOf(m)
	type viewState struct {
		prefs     prefs
		recording string
		hint      string
	}
	state := ggui.Derived(func(read ggui.Read) viewState {
		return viewState{
			prefs:     read.Get(m.Prefs),
			recording: read.Get(st.recording),
			hint:      read.Get(st.recordingHint),
		}
	})
	rows := func(specs []shortcutSpec) ggui.Widget {
		return ggui.View(state, func(vs viewState) ggui.Widget {
			conflicts := shortcutConflicts(vs.prefs)
			out := make([]ggui.Widget, len(specs))
			for i, spec := range specs {
				effective := shortcutChordOf(vs.prefs, spec.ID)
				out[i] = shortcutRow(m, st, spec, effective, vs.recording == spec.ID, !sameShortcutChord(effective, spec.Chord), conflicts[spec.ID], vs.hint)
			}
			return card(out...)
		})
	}
	clash := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		if len(shortcutConflicts(p)) == 0 {
			return widget.EmptyBox()
		}
		return keymapWarning(T("Some shortcuts use the same key combination. Change one so both can be triggered separately."))
	})
	// Always there, so a shortcut recorded does not move the others down.
	reset := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		changed := slices.ContainsFunc(shortcutList, func(spec shortcutSpec) bool { return !sameShortcutChord(shortcutChordOf(p, spec.ID), spec.Chord) })
		says := pick(changed, T("You have changed some of these."), T("These are the defaults."))
		return widget.Row(widget.Expanded(muted(widget.Text(says).Size(12.5))),
			ui.Button(T("Reset all to defaults"), signal.Action(m.resetAllShortcuts)).Outline().Disabled(!changed)).Gap(12).Align(widget.AlignCenter)
	})
	return page(
		clash,
		keymapIssues(m),
		reset,
		twoColumns([]ggui.Widget{
			section(T("Sessions"), rows(specsOf(shortcutGroups.sessions))),
			section(T("Waiting for you"), rows(specsOf(shortcutGroups.waiting))),
			section(T("Agents"), rows(otherShortcuts(true))),
			section(T("Files and search"), rows(specsOf(shortcutGroups.files))),
			section(T("Window"), rows(otherShortcuts(false))),
		}, []int{0, 1, 2}, []int{3, 4}),
	)
}

// keymapWarning is a line on what is wrong with the shortcuts.
func keymapWarning(text string) ggui.Widget {
	return widget.Box(widget.Row(
		iconColored("shield-alert", skin.DotWaiting).Size(15),
		widget.Expanded(widget.Text(text).Size(12.5).Color(skin.DotWaiting)),
	).Gap(10).Align(widget.AlignCenter)).Pad(10, 14).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(8)
}

// keymapIssues warns of what the keymap has wrong but for shortcuts that
// clash, which are marked themselves; nothing while there is none.
func keymapIssues(m *model) ggui.Widget {
	return ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		resolved, _ := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
		if !slices.ContainsFunc(resolved.Issues, func(iss keymap.Issue) bool { return !coveredByPrimaryConflictBanner(iss) }) {
			return widget.EmptyBox()
		}
		return keymapWarning(T("Keymap conflicts or invalid bindings were detected. Run `mako keymap conflicts` for details."))
	})
}

func terminalKeysSettings() ggui.Widget {
	chord := func(c string) ggui.Widget { return ui.Kbd(chordLabel(c)) }
	term := []ggui.Widget{
		row(T("Copy selection"), "", chord(termChord("c"))),
		row(T("Paste"), T("Bracketed when the program asks for it."), chord(termChord("v"))),
		row(T("Select all"), T("The whole scrollback."), chord(termChord("a"))),
		row(T("Select a word, a line"), T("Double-click, triple-click. Alt+drag selects a block."), ui.Kbd("2× / 3×")),
		row(T("Select in a mouse program"), T("Hold Shift to select where the program has the mouse."), ui.Kbd("⇧ drag")),
	}
	return page(card(term...))
}

func keySequencesSettings(m *model) ggui.Widget {
	seqTimeoutBinding := ggui.Bind(
		func(read ggui.Read) float64 {
			return float64(keymap.EffectiveTimeoutMs(read.Get(m.Prefs).SequenceTimeoutMs))
		},
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs {
				p.SequenceTimeoutMs = int(v)
				return p.normalized()
			})
		},
	)

	sequencesBody := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		resolved, _ := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
		var seqRows []ggui.Widget
		for _, b := range resolved.Bindings {
			_, isPrimary := shortcutByID(b.Action)
			if b.Steps < 2 && b.Source != "key_sequences" && (b.Source != "shortcuts" || isPrimary) {
				continue
			}
			seqRows = append(seqRows, keymapBindingRow(b))
		}
		if len(seqRows) == 0 {
			seqRows = append(seqRows, widget.Box(muted(widget.Text(T("No multi-step key sequences configured in gui.json.")).Size(12))).Pad(14, 16))
		}
		allRows := append([]ggui.Widget{
			row(T("Sequence timeout"), T("Milliseconds to wait for the next key in a multi-step sequence."),
				widget.Box(ui.NumberInput(seqTimeoutBinding).Range(keymap.MinSequenceTimeoutMs, keymap.MaxSequenceTimeoutMs).Step(100).Name(T("Sequence timeout"))).Width(120)),
		}, seqRows...)
		return card(allRows...)
	})
	modesBody := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		resolved, _ := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
		if len(resolved.Modes) == 0 {
			return card(
				row(T("Modal key modes"), T("Named temporary key modes configured under key_modes in gui.json. Press Esc to exit any active mode."),
					muted(widget.Text(T("No modal key modes configured in gui.json.")).Size(12))),
			)
		}
		modeCards := make([]ggui.Widget, 0, len(resolved.Modes)+1)
		modeCards = append(modeCards, card(
			row(T("Modal key modes"), T("Named temporary key modes configured under key_modes in gui.json. Press Esc to exit any active mode."),
				ui.Kbd("Esc")),
		))
		for _, mode := range resolved.Modes {
			modeCards = append(modeCards, keymapModeCard(mode))
		}
		return widget.Column(modeCards...).Gap(10).Stretch()
	})
	return page(
		keymapIssues(m),
		twoColumns([]ggui.Widget{
			section(T("Key sequences"), sequencesBody),
			section(T("Modal key modes"), modesBody),
		}, []int{0}, []int{1}),
	)
}

func keymapBindingRow(b keymap.ResolvedBinding) ggui.Widget {
	lines := []ggui.Widget{widget.Text(translatedActionLabel(b.Action)).Size(13.5)}
	conflicts := localizedBindingConflicts(b)
	if len(conflicts) > 0 {
		lines = append(lines, widget.Text(strings.Join(conflicts, " · ")).Size(12).Color(skin.DotWaiting))
	}
	badgeBorder := skin.Border
	if len(conflicts) > 0 {
		badgeBorder = skin.DotWaiting
	}
	badge := widget.Box(ui.Kbd(chordLabel(b.Sequence))).Pad(4, 8).Radius(6).Border(1, badgeBorder)
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(lines...).Gap(3).Stretch()),
		badge,
	).Gap(16).Align(widget.AlignCenter)).Pad(12, 16)
}

func keymapModeCard(mode keymap.ResolvedMode) ggui.Widget {
	exclLabel := pick(mode.Exclusive, T("Exclusive"), T("Passthrough"))
	shotLabel := pick(mode.OneShot, T("One-shot"), T("Sticky"))
	tag := func(s string, accent bool) ggui.Widget {
		fg := pick[color.Color](accent, skin.AccentBright, skin.Muted)
		bd := pick[color.Color](accent, skin.BorderAccent, skin.Border)
		return widget.Box(widget.Text(s).Size(10.5).Color(fg).NoWrap()).Pad(1, 6).Radius(4).Border(1, bd)
	}
	headLeft := []ggui.Widget{
		widget.Text(mode.Name).Size(13.5).Weight(ggui.WeightSemibold),
	}
	if mode.Description != "" {
		headLeft = append(headLeft, muted(widget.Text(mode.Description).Size(12)))
	}
	header := widget.Box(widget.Row(
		widget.Expanded(widget.Column(headLeft...).Gap(2).Stretch()),
		widget.Row(tag(exclLabel, mode.Exclusive), tag(shotLabel, mode.OneShot), tag(T("Esc exits"), false)).Gap(6).Align(widget.AlignCenter),
	).Gap(12).Align(widget.AlignCenter)).Pad(12, 16)

	rows := []ggui.Widget{header}
	if len(mode.Bindings) == 0 {
		rows = append(rows, widget.Box(muted(widget.Text(T("No bindings configured in this mode.")).Size(12))).Pad(12, 16))
	} else {
		for _, b := range mode.Bindings {
			rows = append(rows, keymapBindingRow(b))
		}
	}
	return card(rows...)
}

func shortcutRow(m *model, st *shortcutState, spec shortcutSpec, chord string, recording, customized bool, conflictIDs []string, hint string) ggui.Widget {
	text := []ggui.Widget{widget.Text(T(spec.Action)).Size(13.5)}
	switch {
	case recording && hint != "":
		text = append(text, widget.Text(hint).Size(12).Color(skin.DotWaiting))
	case recording:
		text = append(text, widget.Text(T("Press a key combination · Esc to cancel · Backspace to reset")).Size(12).Color(skin.AccentBright))
	case len(conflictIDs) > 0:
		names := make([]string, 0, len(conflictIDs))
		for _, id := range conflictIDs {
			names = append(names, translatedActionLabel(id))
		}
		text = append(text, widget.Text(Tf("Conflicts with %s", strings.Join(names, ", "))).Size(12).Color(skin.DotWaiting))
	case customized:
		text = append(text, muted(widget.Text(Tf("Default: %s", chordLabel(spec.Chord))).Size(12)))
	}

	var controls []ggui.Widget
	if customized {
		id := spec.ID
		controls = append(controls,
			ui.Button(T("Reset"), func(ggui.UI) { m.resetShortcut(id) }).Ghost().Pad(4, 8).Radius(6).Name(Tf("Reset %s", T(spec.Action))),
		)
	}
	controls = append(controls, surface.Widget(newShortcutRecorder(m, st, spec, chord, recording, len(conflictIDs) > 0)))
	return surface.Widget(&settingsRow{title: T(spec.Action), child: widget.Box(widget.Row(
		widget.Expanded(widget.Column(text...).Gap(3).Stretch()),
		widget.Row(controls...).Gap(8).Align(widget.AlignCenter),
	).Gap(24).Align(widget.AlignCenter)).Pad(14, 16)})
}
