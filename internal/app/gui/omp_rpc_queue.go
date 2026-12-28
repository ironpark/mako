package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *model) ompQueueInline(id string, open ggui.Binding[bool]) ggui.Widget {
	count := ggui.Derived(func(read ggui.Read) uint32 {
		if !m.ompRPCControls(id) {
			return 0
		}
		s, _ := sessionIn(m.sessions.list(), id)
		return s.GetOmpQueueCount()
	})
	return ggui.View(count, func(count uint32) ggui.Widget {
		if count == 0 {
			return widget.EmptyBox()
		}
		label := Tf("OMP queue (%d)", count)
		button := ui.ButtonWith(composerChip("list", label, false), func(turn ggui.UI) { turn.Set(open, true) }).
			Ghost().Pad(0).Name(label)
		return widget.Box(widget.Row(button).Align(widget.AlignCenter)).Pad(0, 0, 4, 0)
	})
}

func (m *model) ompSteerButton(id string, state *chatState, disabled ggui.Readable[bool]) ggui.Widget {
	visible := ggui.Derived(func(read ggui.Read) bool {
		s, _ := sessionIn(m.sessions.list(), id)
		return m.ompRPCControls(id) && s.GetStatus() == protocol.AgentWorking && state.sendable()
	})
	blocked := ggui.Derived(func(read ggui.Read) bool { return read.Get(disabled) || read.Get(state.ompSteering) })
	return ggui.If(visible, func() ggui.Widget {
		label := T("Steer with draft")
		return ui.Tooltip(ui.ButtonWith(icon("send-horizontal").Size(16).Color(skin.Muted), func(ggui.UI) { m.steerOMPQueue(id, state) }).
			Ghost().Pad(5).Radius(8).Name(label).BindDisabled(blocked), label)
	})
}

func (m *model) steerOMPQueue(id string, state *chatState) {
	draft := m.composerDraft(id)
	attached := signal.Peek(state.attached)
	if signal.Peek(state.ompSteering) || state.sendingMarks || (strings.TrimSpace(draft) == "" && len(attached) == 0) {
		return
	}
	m.expandDraft(m.chatMetaPrompts(id, state), draft, func(prompt string) {
		steerable := func() bool {
			s, _ := m.session(id)
			return m.ompRPCControls(id) && s.GetStatus() == protocol.AgentWorking && !signal.Peek(state.ompSteering)
		}
		if !steerable() || m.composerDraft(id) != draft || !slices.Equal(signal.Peek(state.attached), attached) {
			return
		}
		taken := state.takeFiles()
		m.withMarks(id, state, taken, func(out outgoing) {
			if !steerable() {
				state.putBack(taken)
				return
			}
			s, _ := m.session(id)
			var imagePaths, files []string
			for _, p := range out.files {
				if ompMediaImagePath(p) {
					imagePaths = append(imagePaths, p)
				} else {
					files = append(files, p)
				}
			}
			message := out.message(prompt, files, s.GetProject())
			node := m.remoteID(s.GetNodeId())
			local := m.onThisMachine(s.GetNodeId())
			hostDraft := state.host.host
			signal.Set(state.ompSteering, true)
			state.host.setSendNote("")
			prev, done := submitAfter(id)
			signal.Async(func() (struct{}, error) {
				defer submitDone(id, done)
				<-prev
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				c, err := m.link.client(ctx)
				if err != nil {
					return struct{}{}, err
				}
				images, err := prepareOMPMediaImages(ctx, c, node, imagePaths, local)
				if err != nil {
					return struct{}{}, err
				}
				return callOMPAction[struct{}](ctx, c, node, id, "queue.steer", ompview.QueueSteerRequest{Message: message, Images: images})
			}, func(_ struct{}, err error) {
				signal.Set(state.ompSteering, false)
				if !m.sessions.isCurrentChat(id, state) {
					return
				}
				if err != nil {
					state.putBack(taken)
					state.host.setSendNote(Tf("Could not confirm steering: %s", nodeErr(err)))
					return
				}
				latest := state.host.host
				unchanged := m.composerDraft(id) == draft
				newRemoteDraft := unchanged && !proto.Equal(hostDraft, latest) && latest.GetClientId() != hostClient.id && latest.GetText() != draft
				if unchanged && !newRemoteDraft && m.hostable(id) && (latest.GetClientId() == hostClient.id || latest.GetText() == draft) {
					m.commitDraft(id, state, "")
				}
				m.finishComposerPrompt(id, state, draft, message)
				if newRemoteDraft {
					m.takeDraft(id, state, latest.GetText())
				}
				m.link.pollNow()
			})
		})
	})
}

// abortOMPQueue stops the turn of session id, and calls failed as interruptTurn
// does.
func (m *model) abortOMPQueue(id string, failed func(err error, unsure bool)) {
	if !m.ompRPCControls(id) {
		failed(errUnsent, false)
		return
	}
	state := m.chatState(id)
	if signal.Peek(state.ompSteering) {
		failed(errUnsent, false)
		return
	}
	sent := false
	s, _ := m.session(id)
	node := m.remoteID(s.GetNodeId())
	signal.Set(state.ompSteering, true)
	state.host.setSendNote("")
	prev, done := submitAfter(id)
	signal.Async(func() (ompview.QueueRestored, error) {
		defer submitDone(id, done)
		<-prev
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return ompview.QueueRestored{}, err
		}
		sent = true
		result, err := callOMPAction[ompview.QueueRestored](ctx, c, node, id, "queue.abort", nil)
		if err != nil || result.TextFile == "" {
			return result, err
		}
		var text strings.Builder
		if err := readPieces(ctx, c, node, result.TextFile, func(_ int64, piece *protocol.File) error {
			p := piece.GetData()
			_, err := text.Write(p)
			return err
		}); err == nil {
			result.Messages = []string{text.String()}
			result.TextFile = ""
		}
		return result, nil
	}, func(r ompview.QueueRestored, err error) {
		signal.Set(state.ompSteering, false)
		state := m.chatState(id)
		if err != nil {
			failed(err, sent && mayHaveSent(err))
			state.host.setSendNote(Tf("Could not confirm the stop: %s", nodeErr(err)))
			return
		}
		if len(r.Messages) > 0 {
			text := strings.Join(r.Messages, "\n\n")
			if draft := m.composerDraft(id); draft != "" {
				text += "\n\n" + draft
			}
			m.setComposerDraft(id, text)
		}
		if r.TextFile != "" {
			r.Attachments = append(r.Attachments, r.TextFile)
		}
		if len(r.Attachments) > 0 {
			m.attachTo(id, r.Attachments)
		}
		switch {
		case r.Truncated:
			state.host.setSendNote(T("OMP could restore only part of the queue because it was too large."))
		case r.TextFile != "":
			state.host.setSendNote(T("The restored queue is attached as a text file."))
		case r.ImagesDropped:
			state.host.setSendNote(T("Some queued images could not be restored."))
		}
		m.link.pollNow()
	})
}

func (m *model) ompQueuePanel(id string, open ggui.Binding[bool]) ggui.Widget {
	return ggui.If(open, func() ggui.Widget {
		view := ggui.State(ompview.QueueView{})
		note := ggui.State("")
		busy := ggui.State(false)
		revision := ggui.Distinct(ggui.Map(m.sessions.Sessions, func(sessions []*protocol.SessionInfo) uint64 {
			s, _ := sessionIn(sessions, id)
			return s.GetOmpQueueRevision()
		}), func(a, b uint64) bool { return a == b })
		var reads uint64
		refresh := func() {
			if !signal.Peek(open) {
				return
			}
			reads++
			request := reads
			ompAction(m, id, "queue.get", nil, func(v ompview.QueueView, err error) {
				if request != reads {
					return
				}
				if err != nil {
					signal.Set(note, nodeErr(err))
				} else if v.Revision >= signal.Peek(view).Revision {
					signal.Set(view, v)
				}
			})
		}
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			read.Get(revision)
			signal.Untrack(func() struct{} { refresh(); return struct{}{} })
			return nil
		})
		edit := func(op string, req ompview.QueueEditRequest) {
			if signal.Peek(busy) {
				return
			}
			signal.Set(busy, true)
			signal.Set(note, "")
			ompAction(m, id, op, req, func(result ompview.QueueEditResult, err error) {
				signal.Set(busy, false)
				if err != nil {
					signal.Set(note, nodeErr(err))
				} else if !result.Applied {
					signal.Set(note, T("That message is no longer editable. The queue may have changed."))
				}
				refresh()
				m.link.pollNow()
			})
		}
		setMode := func(queue ompview.QueueKind, mode ompview.QueueMode) {
			if signal.Peek(busy) {
				return
			}
			signal.Set(busy, true)
			signal.Set(note, "")
			ompAction(m, id, "queue.mode", ompview.QueueModeRequest{Queue: queue, Mode: mode}, func(v ompview.QueueView, err error) {
				signal.Set(busy, false)
				if err != nil {
					signal.Set(note, nodeErr(err))
				} else {
					reads++
					vNow := signal.Peek(view)
					if vNow.Revision > v.Revision {
						vNow.SteeringMode, vNow.FollowUpMode, vNow.InterruptMode = v.SteeringMode, v.FollowUpMode, v.InterruptMode
						v = vNow
					}
					signal.Set(view, v)
				}
			})
		}
		body := ggui.Reactive(func() ggui.Widget {
			v := signal.Get(view)
			var parts []ggui.Widget
			if message := signal.Get(note); message != "" {
				parts = append(parts, muted(widget.Text(message).Size(13)))
			}
			if v.Revision == 0 {
				if signal.Get(note) == "" {
					parts = append(parts, widget.Row(ui.Spinner(), muted(widget.Text(T("Loading queue…")).Size(13))).Gap(8).Align(widget.AlignCenter))
				}
				return widget.Column(parts...).Gap(8).Stretch()
			}
			parts = append(parts,
				ompQueueLane(T("Steering"), ompview.QueueSteering, v.Revision, v.Steering, v.LiveSteered, busy, edit),
				ompQueueLane(T("Follow-ups"), ompview.QueueFollowUp, v.Revision, v.FollowUp, 0, busy, edit),
				hline(),
				ompQueueModeRow(T("Steering delivery"), ompview.QueueSteering, v.SteeringMode, busy, setMode),
				ompQueueModeRow(T("Follow-up delivery"), ompview.QueueFollowUp, v.FollowUpMode, busy, setMode),
				ompQueueModeRow(T("Interrupt tools"), ompview.QueueInterrupt, v.InterruptMode, busy, setMode),
			)
			if len(v.Steering)+len(v.FollowUp) > 0 {
				blocked := ggui.Derived(func(read ggui.Read) bool { return read.Get(busy) || read.Get(m.chatState(id).ompSteering) })
				parts = append(parts, widget.Row(ui.Button(T("Stop and restore to draft"), func(turn ggui.UI) {
					m.abortOMPQueue(id, func(error, bool) {})
					turn.Set(open, false)
				}).Outline().BindDisabled(blocked)))
			}
			return widget.Column(parts...).Gap(10).Stretch()
		})
		return surface.Present(open, ui.Dialog(T("OMP queue"), skin.ScrollControls(widget.Box(skin.Scroll(body)).MaxHeight(500).Pad(16))).Width(540))
	})
}

func ompQueueLane(label string, queue ompview.QueueKind, revision uint64, messages []string, live int, blocked ggui.Readable[bool], edit func(string, ompview.QueueEditRequest)) ggui.Widget {
	rows := []ggui.Widget{widget.Text(label).Size(13).Weight(ggui.WeightMedium)}
	if len(messages) == 0 {
		rows = append(rows, muted(widget.Text(T("No queued messages")).Size(12)))
	}
	seen := make(map[string]bool)
	for i, message := range messages {
		text := message
		if text == "" {
			text = T("Image attachment")
		}
		row := []ggui.Widget{widget.Expanded(widget.Text(text).Size(13))}
		switch {
		case i < live:
			row = append(row, muted(widget.Text(T("Delivering")).Size(12)))
		case seen[message]:
			row = append(row, muted(widget.Text(T("Edit the first match")).Size(12)))
		default:
			req := ompview.QueueEditRequest{Revision: revision, Queue: queue, Position: i + 1}
			if queue == ompview.QueueFollowUp {
				row = append(row, ompQueueRowButton("arrow-up", T("Move to steering"), blocked, func() { edit("queue.promote", req) }))
			}
			row = append(row, ompQueueRowButton("x", T("Remove queued message"), blocked, func() { edit("queue.remove", req) }))
		}
		if i >= live {
			seen[message] = true
		}
		rows = append(rows, widget.Box(widget.Row(row...).Gap(6).Align(widget.AlignCenter)).Fill(skin.Surface2).Radius(8).Pad(5, 8))
	}
	return widget.Column(rows...).Gap(4).Stretch()
}

func ompQueueRowButton(glyph, label string, blocked ggui.Readable[bool], click func()) ggui.Widget {
	return ui.Tooltip(ui.ButtonWith(icon(glyph).Size(14).Color(skin.Muted), signal.Action(click)).Ghost().Pad(4).Name(label).BindDisabled(blocked), label)
}

func ompQueueModeRow(label string, queue ompview.QueueKind, active ompview.QueueMode, blocked ggui.Readable[bool], set func(ompview.QueueKind, ompview.QueueMode)) ggui.Widget {
	if active == "" {
		return widget.EmptyBox()
	}
	options := [2]ompview.QueueMode{ompview.QueueAll, ompview.QueueOneAtATime}
	if queue == ompview.QueueInterrupt {
		options = [2]ompview.QueueMode{ompview.QueueImmediate, ompview.QueueWait}
	}
	rows := []ggui.Widget{widget.Expanded(muted(widget.Text(label).Size(13)))}
	for _, mode := range options {
		button := ui.Button(ompQueueModeLabel(mode), func(ggui.UI) { set(queue, mode) }).Pad(4, 8).Radius(6).BindDisabled(blocked)
		if mode == active {
			button.Outline()
		} else {
			button.Ghost()
		}
		rows = append(rows, button)
	}
	return widget.Row(rows...).Gap(4).Align(widget.AlignCenter)
}

func ompQueueModeLabel(mode ompview.QueueMode) string {
	switch mode {
	case ompview.QueueAll:
		return T("All at once")
	case ompview.QueueOneAtATime:
		return T("One at a time")
	case ompview.QueueImmediate:
		return T("Immediately")
	default:
		return T("Wait for tools")
	}
}
