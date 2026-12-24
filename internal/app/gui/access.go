package gui

import (
	"context"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Access: who this node's daemon lets in, the nodes asking to be, and
// asking another node to let this one in. Trust runs one way: a node
// that lets this one in can be driven from here, and one this node lets
// in can drive it.

// changeAccess sends the daemon an access change, and shows how it went
// under Your devices: done, or the error.
func (m *model) changeAccess(req *protocol.Access, done string) {
	m.answerAccess(req, done, nil)
}

// answerAccess is changeAccess, telling failed of an error as well, for
// an answer given away from the settings.
func (m *model) answerAccess(req *protocol.Access, done string, failed func(error)) {
	signal.Set(m.settings.AccessNote, "")
	signal.Async(func() (*protocol.AccessInfo, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.Access(ctx, req)
	}, func(info *protocol.AccessInfo, err error) {
		if err != nil {
			signal.Set(m.settings.AccessNote, err.Error())
			if failed != nil {
				failed(err)
			}
			return
		}
		signal.Set(m.settings.Access, info)
		signal.Set(m.settings.AccessNote, done)
	})
}

// noteRequests tells the user of each request new since the last poll,
// as a toast and, unless turned off, on the desktop. The toast stays until
// the request is answered, and lets the node in from its button; one
// answered elsewhere takes its toast with it. UI goroutine.
func (m *model) noteRequests(info *protocol.AccessInfo) {
	waiting := map[string]toastID{}
	for _, r := range info.GetRequests() {
		id := r.GetNode().GetId() + " " + r.GetKey().GetFingerprint()
		if toast, ok := m.settings.askedToast(id); ok {
			waiting[id] = toast
			continue
		}
		node := r.GetNode()
		body := Tf("%s asks to be let in. Settings ▸ Your devices answers it.", node.GetName())
		ask := Tf("%s asks to be let in. Allow it here, or answer in Settings ▸ Your devices.", node.GetName())
		waiting[id] = m.toaster.Push(ui.Toast(T("Access requested"), ask).Duration(0).Action(T("Allow"), func(ggui.UI) {
			m.answerAccess(&protocol.Access{Op: "allow", NodeId: node.GetId()}, Tf("%s is let in.", node.GetName()), func(err error) {
				m.toaster.Push(ui.Toast(T("Could not change access"), err.Error()).Destructive())
			})
		}))
		if signal.Peek(m.Prefs).Notify {
			m.notify(T("Access requested"), body, settingsTarget("devices"))
		}
	}
	for _, toast := range m.settings.replaceAskedToasts(waiting) {
		m.toaster.Dismiss(toast)
	}
}

// accessNote is how the last change to who is let in went.
func accessNote(m *model) ggui.Widget {
	return ggui.View(m.settings.AccessNote, func(s string) ggui.Widget {
		if s == "" {
			return widget.EmptyBox()
		}
		return widget.Text(s).Size(12.5).Color(skin.AccentBright)
	})
}

// requestsSection is the devices asking to be let in, while there are any.
func requestsSection(m *model) ggui.Widget {
	return ggui.View(m.settings.Access, func(info *protocol.AccessInfo) ggui.Widget {
		if len(info.GetRequests()) == 0 {
			return widget.EmptyBox()
		}
		return section(T("Waiting for you"), requestList(m, info.GetRequests()))
	})
}

// letInSection is who this computer lets in, by their keys.
func letInSection(m *model) ggui.Widget {
	return section(T("Who may use this computer"),
		ggui.View(m.settings.Access, func(info *protocol.AccessInfo) ggui.Widget {
			if info == nil {
				return muted(widget.Text(T("The daemon is not on IVNP, or cannot be reached.")).Size(12.5))
			}
			return keyList(m, info.GetKeys())
		}),
		footnote(T("They can start programs and read and write files here. Trust runs one way: to use one of them from here, it must let this computer in too.")),
	)
}

// The kinds of device there are to add.
const (
	addPhone    = "phone"
	addComputer = "computer"
)

// addDevice is the last row of the devices: a phone, which a code lets in,
// another computer, by its key and its address, or a server over SSH.
func addDevice(m *model) ggui.Widget {
	kind := ggui.State("")
	// A code already shown is shown again.
	if signal.Peek(m.settings.Access).GetPairing() != nil {
		signal.Set(kind, addPhone)
	}
	choice := func(id, glyph, label string) ggui.Widget {
		return ggui.View(kind, func(cur string) ggui.Widget {
			b := ui.ButtonWith(widget.Row(icon(glyph).Size(14), widget.Text(label).Size(13).NoWrap()).Gap(6).Align(widget.AlignCenter),
				func(turn ggui.UI) { turn.Set(kind, pick(turn.Peek(kind) == id, "", id)) }).Name(label)
			if cur == id {
				return b.Variant(ui.ButtonSecondary)
			}
			return b.Outline()
		})
	}
	return ruled(
		row(T("Add a device"), T("A phone, another computer with Mako, or any SSH server."), widget.Row(
			choice(addPhone, "smartphone", T("Phone")),
			choice(addComputer, "monitor", T("Computer")),
			ui.ButtonWith(widget.Row(icon("server").Size(14), widget.Text(T("SSH server…")).Size(13).NoWrap()).Gap(6).Align(widget.AlignCenter),
				func(ggui.UI) { m.openAddSSHHost(nil) }).Outline().Name(T("Add SSH host…")),
		).Gap(6)),
		ggui.View(kind, func(kind string) ggui.Widget {
			switch kind {
			case addPhone:
				return ggui.View(m.settings.Access, func(info *protocol.AccessInfo) ggui.Widget {
					if info == nil {
						return row(T("Pair a phone"), T("The daemon is not on IVNP, or cannot be reached."), widget.EmptyBox())
					}
					return pairingSettings(m, info.GetPairing())
				})
			case addComputer:
				return ruled(letKeyIn(m),
					row(T("To use it from here"), T("Add its address to the ones always connected to. It then has to let this computer in."),
						ui.Button(T("Open Network"), func(ggui.UI) { m.settings.show("network", "Always connect to") }).Outline()))
			}
			return widget.EmptyBox()
		}),
	)
}

// keysCard is the keys other devices know this computer by: its own, and the
// SSH key that vouches for it.
func keysCard(m *model) ggui.Widget {
	keys := ggui.View(m.settings.Access, func(info *protocol.AccessInfo) ggui.Widget {
		if info == nil {
			return row(T("Key"), T("The daemon is not on IVNP, or cannot be reached."), widget.EmptyBox())
		}
		return ruled(
			keyRow(m, T("Key"), T("Another device lets this one in by it."), info.GetKey()),
			ownerRow(m, info.GetOwner()),
		)
	})
	return card(
		keys,
		stackedRow(T("Vouch with an SSH key"), T("Devices that trust this key trust every computer it vouches for. Its private half is in the SSH agent, or beside it without a passphrase."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.SSHKey })).Placeholder("~/.ssh/id_ed25519.pub").Name(T("SSH key"))),
	)
}

// keyRow shows a key with a button that copies its line, for another
// node's authorized_keys.
func keyRow(m *model, title, hint string, key *protocol.AccessKey) ggui.Widget {
	return row(title, hint, widget.Row(
		widget.Shrinkable(widget.Text(key.GetFingerprint()).Size(12).Color(skin.Muted).Selectable().NoWrap().Ellipsis()),
		copyButton(m, key.GetLine()),
	).Gap(8))
}

func ownerRow(m *model, owner *protocol.AccessKey) ggui.Widget {
	if owner == nil {
		return row(T("Vouched for by"), T("No SSH key vouches for this computer."), widget.EmptyBox())
	}
	return keyRow(m, T("Vouched for by"), "", owner)
}

// requestList is the nodes asking to be let in, each with its answers.
func requestList(m *model, requests []*protocol.AccessRequest) ggui.Widget {
	rows := make([]ggui.Widget, 0, len(requests))
	for _, r := range requests {
		node := r.GetNode()
		detail := Tf("key %s", r.GetKey().GetFingerprint())
		if r.GetOwner() != nil {
			detail += " · " + Tf("SSH key %s", r.GetOwner().GetFingerprint())
		}
		text := []ggui.Widget{
			widget.Text(node.GetName()).Size(13.5).Weight(ggui.WeightMedium),
			widget.Text(detail).Size(11.5).Color(skin.ExtraMuted).Selectable(),
		}
		if r.GetNote() != "" {
			text = append(text, muted(widget.Text("“"+r.GetNote()+"”").Size(12.5)))
		}
		buttons := []ggui.Widget{
			ui.Button(T("Allow"), func(ggui.UI) {
				m.changeAccess(&protocol.Access{Op: "allow", NodeId: node.GetId()}, Tf("%s is let in.", node.GetName()))
			}),
		}
		if r.GetOwner() != nil {
			buttons = append(buttons, ui.Button(T("Allow the SSH key"), func(ggui.UI) {
				m.changeAccess(&protocol.Access{Op: "allow", NodeId: node.GetId(), Owner: true}, Tf("%s's SSH key is let in, with every node it vouches for.", node.GetName()))
			}).Outline())
		}
		buttons = append(buttons, ui.Button(T("Deny"), func(ggui.UI) {
			m.changeAccess(&protocol.Access{Op: "deny", NodeId: node.GetId()}, "")
		}).Outline())
		rows = append(rows, widget.Box(widget.Row(
			widget.Expanded(widget.Column(text...).Gap(3).Stretch()),
			widget.Row(buttons...).Gap(6),
		).Gap(16)).Pad(14, 16))
	}
	return card(rows...)
}

// keyList shows the keys let in, each with a button that takes it out.
func keyList(m *model, keys []*protocol.AccessKey) ggui.Widget {
	var rows []ggui.Widget
	for _, k := range keys {
		name := k.GetComment()
		if name == "" {
			name = k.GetType()
		}
		if k.GetSource() != "" {
			// A key of the user's own SSH file is taken out there.
			rows = append(rows, row(name, k.GetFingerprint()+" · "+Tf("from %s", k.GetSource()), widget.EmptyBox()))
			continue
		}
		rows = append(rows, row(name, k.GetFingerprint(), ui.Button(T("Revoke"), func(ggui.UI) {
			m.changeAccess(&protocol.Access{Op: "revoke", Key: k.GetFingerprint()}, Tf("%s is let out.", name))
		}).Outline()))
	}
	if len(rows) == 0 {
		rows = append(rows, row(T("No key is let in yet."), T("Allow a request, or add the device above."), widget.EmptyBox()))
	}
	return card(rows...)
}

// letKeyIn is a field that lets a device in by its key, before it asks.
func letKeyIn(m *model) ggui.Widget {
	return stackedRow(T("Let a key in"), T("Its key, from Settings ▸ This computer on it, or an SSH key. It is let in before it asks."),
		widget.Row(
			widget.Expanded(ui.TextField(m.settings.AccessKey).Placeholder("ssh-ed25519 AAAA… name").Name(T("Let a key in"))),
			ui.Button(T("Add"), func(turn ggui.UI) {
				line := turn.Peek(m.settings.AccessKey)
				turn.Set(m.settings.AccessKey, "")
				m.changeAccess(&protocol.Access{Op: "add", Key: line}, T("The key is let in."))
			}).BindDisabled(ggui.Map(m.settings.AccessKey, func(s string) bool { return s == "" })),
		).Gap(8))
}

// requestAccess asks node to let this one in.
func (m *model) requestAccess(node *protocol.Node) {
	m.changeAccess(&protocol.Access{Op: "request", NodeId: node.GetId()}, Tf("Asked %s to let this node in.", node.GetName()))
}

// reachable reports whether the window can drive node: this daemon, a
// node that lets it in, or one reached through nodes that do.
func reachable(n *protocol.Node) bool {
	s := n.Standing()
	return s == protocol.StandingSelf || s == protocol.StandingBoth || s == protocol.StandingUs || s == protocol.StandingVia
}
