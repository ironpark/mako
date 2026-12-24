package termview

import (
	"runtime"
	"sync"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggwd"
	"github.com/ironpark/gostty/input"
)

// terminalKey names a ggui key in the terminal's key set. Both speak W3C key
// codes -- ggfx's String is the code with the letters' "Key" prefix dropped
// -- so the table is a translation rather than a list kept in step by hand.
func terminalKey(k ggui.KeyboardKey) (input.Key, bool) {
	table := keyTable()
	if int(k) >= 0 && int(k) < len(table) {
		named := table[k]
		return named, named != input.KeyUnidentified
	}
	return input.KeyUnidentified, false
}

var keyTable = sync.OnceValue(func() []input.Key {
	table := make([]input.Key, ggwd.KeyMax+1)
	for k := ggwd.Key(0); k <= ggwd.KeyMax; k++ {
		name := k.String()
		if len(name) == 1 && name[0] >= 'A' && name[0] <= 'Z' {
			name = "Key" + name
		}
		if named, ok := input.KeyFromW3C(name); ok {
			table[k] = named
		}
	}
	return table
})

// altMakesText reports whether Option/Alt produces characters, as it does on
// a Mac keyboard: there an Alt+letter arrives as text and is sent as such.
var altMakesText = runtime.GOOS == "darwin"

func keyMods(m ggui.Mods) input.KeyMods {
	return input.KeyMods{Shift: m.Shift, Ctrl: m.Ctrl, Alt: m.Alt, Super: m.Meta}
}

// Dedicated clipboard chords use Command on macOS and Ctrl+Shift elsewhere.
func isPaste(ev ggui.KeyEvent) bool     { return terminalChord(ev, ggui.KeyV) }
func isCopy(ev ggui.KeyEvent) bool      { return terminalChord(ev, ggui.KeyC) }
func isSelectAll(ev ggui.KeyEvent) bool { return terminalChord(ev, ggui.KeyA) }

// isOtherSubmit reports the chord that submits the other way than Enter.
func isOtherSubmit(ev ggui.KeyEvent) bool {
	mods := ggui.Mods{Ctrl: true}
	if runtime.GOOS == "darwin" {
		mods = ggui.Mods{Meta: true}
	}
	return ev.Kind == ggui.KeyPress && ev.Mods == mods && (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter)
}

// ctrlCCopies is whether Ctrl+C copies what is selected, as a Windows
// terminal does, and interrupts only when nothing is.
var ctrlCCopies = runtime.GOOS == "windows"

// isCtrlC reports a press of Ctrl+C alone: with Shift it is the copy chord,
// and with Alt it is AltGr's.
func isCtrlC(ev ggui.KeyEvent) bool {
	return ev.Kind == ggui.KeyPress && ev.Key == ggui.KeyC && ev.Mods == (ggui.Mods{Ctrl: true})
}

func terminalChord(ev ggui.KeyEvent, key ggui.KeyboardKey) bool {
	if ev.Kind != ggui.KeyPress || ev.Key != key || ev.Mods.Alt {
		return false
	}
	if runtime.GOOS == "darwin" {
		return ev.Mods.Meta && !ev.Mods.Ctrl
	}
	return ev.Mods.Ctrl && ev.Mods.Shift
}
