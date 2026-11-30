package gui

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agentspec"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/gui/skin"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/secretref"
)

// A command of this node's configuration that reads secret references
// (op://, keychain://) reads none once a peer's agent sync has changed it,
// until this node's user approves it as it is (secretref.Grants). The
// Agents page shows each one waiting, as `mako secrets approve` does, and
// approves it as shown (config.HeldSecretConsumers).
//
// The window reads the configuration and the grants from this machine's
// configuration directory itself, as the CLI does, never through a
// daemon: no request of a peer's, or of a front end elsewhere, reaches an
// approval, which would have the node approve a command for whoever
// changed it. Grants are a node's own, so a phone, or a window linked to
// another node, has none to show.

// heldSecretsRefresh is how often the Agents page reads again what waits,
// so that a sync landing while it is open shows.
const heldSecretsRefresh = 5 * time.Second

// heldSecrets is what waits for approval, or why it could not be read.
type heldSecrets struct {
	List []config.HeldSecretConsumer
	Err  string
}

// loadHeldSecrets reads what waits from the configuration directory.
// Not on the UI goroutine: it holds the grants' file lock.
func loadHeldSecrets() (heldSecrets, error) {
	cfg, err := config.Load()
	if err != nil {
		return heldSecrets{}, err
	}
	grants, err := config.SecretGrants("")
	if err != nil {
		return heldSecrets{}, err
	}
	list, err := config.HeldSecretConsumers(grants, cfg)
	if err != nil {
		return heldSecrets{}, err
	}
	return heldSecrets{List: list}, nil
}

// approveHeldSecret lets h read its references as it was shown.
func approveHeldSecret(h config.HeldSecretConsumer) error {
	grants, err := config.SecretGrants("")
	if err != nil {
		return err
	}
	return h.Approve(grants)
}

// secretConsumerLabel names a consumer by its grants' key: an agent, a
// profile, the shell, or an MCP server.
func secretConsumerLabel(key string) string {
	if name, ok := strings.CutPrefix(key, "agent:"); ok {
		if name == agentspec.ShellName {
			return T("Shell")
		}
		return Tf("Agent %s", protocol.PrintableLine(name))
	}
	if id, ok := strings.CutPrefix(key, "mcp:"); ok {
		return Tf("MCP server %s", protocol.PrintableLine(id))
	}
	return protocol.PrintableLine(key)
}

// heldSecretsCard lists the commands a peer's sync changed that wait to
// read their secret references, each with its Approve; nothing while
// none waits. It is laid over what follows it, a page's gap apart.
func heldSecretsCard(m *model) ggui.Widget {
	// A read that finds what was shown changes nothing, so the card is
	// not built again every refresh.
	held := ggui.State(heldSecrets{}).WithEqual(func(a, b heldSecrets) bool { return reflect.DeepEqual(a, b) })
	note := ggui.State("")
	busy := ggui.State("") // the key whose approval is under way
	seq := 0
	load := func() {
		seq++
		n := seq
		ggui.Async(loadHeldSecrets, func(h heldSecrets, err error) {
			if n != seq {
				return // a later read is under way
			}
			if err != nil {
				h = heldSecrets{Err: err.Error()}
			}
			held.Set(h)
		})
	}
	ggui.Effect(func() ggui.Cleanup {
		load()
		return m.every(heldSecretsRefresh, load)
	})
	approve := func(h config.HeldSecretConsumer) {
		if ggui.Peek(busy) != "" {
			return
		}
		busy.Set(h.Key)
		note.Set("")
		label := secretConsumerLabel(h.Key)
		ggui.Async(func() (struct{}, error) {
			return struct{}{}, approveHeldSecret(h)
		}, func(_ struct{}, err error) {
			busy.Set("")
			switch {
			case errors.Is(err, secretref.ErrChanged):
				// Its row, as it was shown, goes until read again, so
				// that it cannot be approved again unread.
				shown := ggui.Peek(held)
				shown.List = slices.DeleteFunc(slices.Clone(shown.List), func(c config.HeldSecretConsumer) bool { return c.Key == h.Key })
				held.Set(shown)
				note.Set(Tf("%s changed since it was shown. Review it again.", label))
			case err != nil:
				note.Set(Tf("Could not approve %s: %v", label, err))
			default:
				note.Set(Tf("%s may read its secret references.", label))
			}
			load()
		})
	}

	return ggui.Reactive(func() ggui.Widget {
		h := held.Get()
		msg := note.Get()
		if len(h.List) == 0 && h.Err == "" && msg == "" {
			return widget.Box()
		}
		var body []ggui.Widget
		if msg != "" {
			body = append(body, widget.Text(msg).Size(12.5).Color(skin.AccentBright))
		}
		if h.Err != "" {
			body = append(body, muted(widget.Text(Tf("Could not read the commands waiting for approval: %s", h.Err)).Size(12.5)))
		}
		if len(h.List) > 0 {
			waiting := busy.Get()
			rows := make([]ggui.Widget, 0, len(h.List))
			for _, c := range h.List {
				rows = append(rows, heldSecretRow(c, waiting, approve))
			}
			body = append(body,
				muted(widget.Text(T("A peer's sync changed what these commands run. They read none of their secret references on this node until you approve them as they are now. Only the variables are shown, never the secrets.")).Size(12.5)),
				card(rows...))
		}
		return widget.Box(section(T("Waiting for approval"), body...)).Pad(0, 0, pageGap, 0)
	})
}

// heldSecretRow is one command that waits: what it is, what it runs and
// the variables it reads, with its Approve.
func heldSecretRow(c config.HeldSecretConsumer, busy string, approve func(config.HeldSecretConsumer)) ggui.Widget {
	label := secretConsumerLabel(c.Key)
	text := []ggui.Widget{
		widget.Text(label).Size(13.5).Weight(ggui.WeightMedium),
		widget.Text(Tf("Runs %s", protocol.PrintableLine(c.CommandLine()))).Size(12).Color(skin.Muted).Selectable(),
		widget.Text(Tf("Reads %s", protocol.PrintableLine(strings.Join(c.Vars(), ", ")))).Size(11.5).Color(skin.ExtraMuted).Selectable(),
	}
	button := ui.Button(T("Approve"), func() { approve(c) }).Name(Tf("Approve %s", label)).Disabled(busy != "")
	if busy == c.Key {
		button = ui.Button(T("Approving…"), func() {}).Name(Tf("Approve %s", label)).Disabled(true)
	}
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(text...).Gap(3).Stretch()),
		button,
	).Gap(16)).Pad(14, 16)
}
