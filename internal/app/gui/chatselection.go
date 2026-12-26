package gui

import (
	"encoding/json"
	"log"
	"path/filepath"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The Definition plugin defines what the reader highlights in a chat, which
// a plugin cannot see. chatSelectionFile, in the run folder, tells its
// helper, which deletes it once read.
const (
	definitionPlugin  = "definition"
	chatSelectionFile = "chat-selection.json"
	// chatSelectionMost is the longest told, in bytes: more is selected to
	// be copied, not defined.
	chatSelectionMost = 1000
)

// chatSelection is chatSelectionFile.
type chatSelection struct {
	Session string `json:"session"`
	Text    string `json:"text"`
}

// selectionTeller is a session's chat, child, that tells what a press in it
// has selected of area once the button is let go.
type selectionTeller struct {
	m       *model
	id      string
	window  *ggui.Window // nil under a Probe
	area    *widget.SelectionAreaWidget
	child   ggui.Widget
	pressed bool // a press in the chat is held, or was let go since the last frame
}

func tellSelection(m *model, id string, area *widget.SelectionAreaWidget, child ggui.Widget) ggui.Widget {
	return surface.Widget(&selectionTeller{m: m, id: id, window: ggui.CurrentWindow(), area: area, child: child})
}

func (s *selectionTeller) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *selectionTeller) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst.TakesInput() {
		dst.HitWithin(r, s)
	}
	dst.Paint(s.child, r)
	if !s.pressed {
		return
	}
	if dst.PointerPressed() {
		s.repaint() // until it is let go, which paints nothing by itself
		return
	}
	s.pressed = false
	s.m.tellChatSelection(s.id, s.area.SelectedText())
}

func (s *selectionTeller) repaint() {
	if s.window != nil {
		s.window.Repaint()
	}
}

// HandlePointerWithin notes a press that may select.
func (s *selectionTeller) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerDown {
		s.pressed = ev.Button == ggui.MouseButtonLeft && s.m.definitionOn()
		if s.pressed {
			s.repaint()
		}
	}
	return false
}

func (m *model) definitionOn() bool {
	return slices.ContainsFunc(signal.Peek(m.plugins.List), func(p *protocol.PluginInfo) bool {
		return p.GetId() == definitionPlugin && p.GetState() != protocol.PluginDisabled
	})
}

// tellChatSelection writes chatSelectionFile for text selected in session
// id's chat, if any is.
func (m *model) tellChatSelection(id, text string) {
	if text == "" || len(text) > chatSelectionMost {
		return
	}
	dir, err := configFile("run")
	if err != nil {
		log.Printf("mako: chat selection: %v", err)
		return
	}
	body, err := json.Marshal(chatSelection{Session: id, Text: text})
	if err != nil {
		log.Printf("mako: chat selection: %v", err)
		return
	}
	m.highlight.write(filepath.Join(dir, chatSelectionFile), body)
}
