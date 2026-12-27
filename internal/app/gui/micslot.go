package gui

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The Dictation plugin's microphone is drawn by an app of its own, over this
// window, as a plugin cannot record. The message box and a new session's box
// keep a place free for it, and micSlotFile says where that is, or that
// neither box shows.

// dictationPlugin is the plugin the place is kept for.
const dictationPlugin = "dictation"

// micSlotSize is how wide the place is, and micSlotFile where it is told, in
// the run folder.
const (
	micSlotSize = 28
	micSlotFile = "mic-slot.json"
)

// micSlots are the places kept in the main window, by the tab they are in.
// UI goroutine only.
type micSlots struct {
	at     map[string]*micPlace
	told   micReport
	writer *fileWriter
}

// micPlace is where one is, from the window's right and bottom edges to its
// own, in a window as wide as Window.
type micPlace struct {
	Right  float64 `json:"right"`
	Bottom float64 `json:"bottom"`
	Window float64 `json:"window"`
}

// micReport is micSlotFile. Slot is nil while no box shows.
type micReport struct {
	Pid  int       `json:"pid"`
	Slot *micPlace `json:"slot"`
}

// dictates says whether the plugin is among list, and may run.
func dictates(list []*protocol.PluginInfo) bool {
	return slices.ContainsFunc(list, func(p *protocol.PluginInfo) bool {
		return p.GetId() == dictationPlugin && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})
}

// micSlot is the place kept in tab id's box, nothing without the plugin.
func micSlot(m *model, id string) ggui.Widget {
	return ggui.If(ggui.Map(m.plugins.List, dictates), func() ggui.Widget {
		own := &micPlace{}
		signal.OnCleanup(func() {
			if m.mic.at[id] == own {
				delete(m.mic.at, id)
				m.tellMicSlot()
			}
		})
		return surface.Widget(&paintHook{child: widget.Box(widget.EmptyBox()).Width(micSlotSize).Height(roundButtonSize), fn: func(dst *ggui.Canvas, r ggui.Rect) {
			at, ok := dst.WindowRect(r)
			if !ok || dst.Window() != m.window {
				return
			}
			size := dst.Size()
			now := micPlace{
				Right:  size.W - at.Origin.X - at.Size.W,
				Bottom: size.H - at.Origin.Y - at.Size.H,
				Window: size.W,
			}
			if m.mic.at[id] == own && *own == now {
				return
			}
			*own, m.mic.at[id] = now, own
			m.tellMicSlot()
		}})
	})
}

// followMicSlot tells of the place anew as another tab, view or page shows.
func followMicSlot(m *model) {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		read.Get(m.plugins.List)
		m.micSlotShown()
		signal.UntrackDo(m.tellMicSlot)
		return nil
	})
}

// micSlotShown is the tab whose box the place would be in, "" for none.
// Reactive.
func (m *model) micSlotShown() string {
	id := m.layout.activeTab()
	if signal.Get(m.settings.Page) == "settings" || !isLaunchTab(id) && !m.chatOn(id) {
		return ""
	}
	return id
}

// tellMicSlot writes micSlotFile when what it says changed. A window that
// never had the plugin on writes none.
func (m *model) tellMicSlot() {
	now := micReport{Pid: os.Getpid()}
	if own := m.mic.at[signal.Untrack(m.micSlotShown)]; own != nil {
		at := *own
		now.Slot = &at
	}
	if told := m.mic.told; told.Pid == now.Pid && (told.Slot == nil) == (now.Slot == nil) && (now.Slot == nil || *told.Slot == *now.Slot) {
		return
	}
	if m.mic.told.Pid == 0 && !dictates(signal.Peek(m.plugins.List)) {
		return
	}
	m.mic.told = now
	dir, err := configFile("run")
	if err != nil {
		log.Printf("mako: microphone's place: %v", err)
		return
	}
	body, err := json.Marshal(now)
	if err != nil {
		log.Printf("mako: microphone's place: %v", err)
		return
	}
	m.mic.writer.write(filepath.Join(dir, micSlotFile), body)
}
