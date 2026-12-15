package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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

// loadHeldSecrets reads what waits from dir without creating files when none
// exist yet. Not on the UI goroutine: when consumers exist it holds the
// grants' file lock.
func loadHeldSecrets(dir string) (heldSecrets, error) {
	if dir == "" {
		var err error
		if dir, err = config.Dir(); err != nil {
			return heldSecrets{}, err
		}
	}
	path := filepath.Join(dir, "config.json")
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return heldSecrets{}, nil
	}
	if err != nil {
		return heldSecrets{}, err
	}
	cfg := config.Default()
	cfg.SSHKey = config.DefaultSSHKey()
	if err := json.Unmarshal(body, cfg); err != nil {
		return heldSecrets{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(cfg.SecretConsumers()) == 0 {
		return heldSecrets{}, nil
	}
	grants, err := config.SecretGrants(dir)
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
func approveHeldSecret(dir string, h config.HeldSecretConsumer) error {
	grants, err := config.SecretGrants(dir)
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
	// staleKeys marks keys already displayed whose digest on disk changed
	// during an automatic refresh: keeping their shown snapshot pinned and
	// disabling Approve until the user explicitly reloads prevents a
	// click-race TOCTOU against ApproveHeld.
	staleKeys := ggui.State(map[string]bool(nil)).WithEqual(func(a, b map[string]bool) bool { return reflect.DeepEqual(a, b) })
	note := ggui.State("")
	busy := ggui.State("") // the key whose approval is under way
	var (
		mu     sync.Mutex
		closed bool
		wg     sync.WaitGroup
	)
	admit := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		wg.Add(1)
		return true
	}
	seq := 0
	load := func(auto bool) {
		dir, dirErr := config.Dir()
		if !admit() {
			return
		}
		seq++
		n := seq
		signal.Async(func() (heldSecrets, error) {
			defer wg.Done()
			if dirErr != nil {
				return heldSecrets{}, dirErr
			}
			return loadHeldSecrets(dir)
		}, func(h heldSecrets, err error) {
			if n != seq {
				return // a later read is under way
			}
			if err != nil {
				h = heldSecrets{Err: err.Error()}
				signal.Set(staleKeys, nil)
				signal.Set(held, h)
				return
			}
			if !auto {
				signal.Set(staleKeys, nil)
				signal.Set(held, h)
				return
			}
			prev := signal.Peek(held).List
			prevByKey := make(map[string]config.HeldSecretConsumer, len(prev))
			for _, c := range prev {
				prevByKey[c.Key] = c
			}
			stale := map[string]bool{}
			merged := make([]config.HeldSecretConsumer, 0, len(h.List))
			for _, c := range h.List {
				if old, ok := prevByKey[c.Key]; ok && old.Digest() != c.Digest() {
					merged = append(merged, old)
					stale[c.Key] = true
					continue
				}
				merged = append(merged, c)
			}
			if len(stale) == 0 {
				stale = nil
			}
			signal.Set(staleKeys, stale)
			signal.Set(held, heldSecrets{List: merged})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		mu.Lock()
		closed = false
		mu.Unlock()
		load(false)
		stop := m.every(heldSecretsRefresh, func() { load(true) })
		return func() {
			if stop != nil {
				stop()
			}
			mu.Lock()
			closed = true
			mu.Unlock()
			wg.Wait()
		}
	})
	approve := func(h config.HeldSecretConsumer) {
		if signal.Peek(busy) != "" {
			return
		}
		if signal.Peek(staleKeys)[h.Key] {
			load(false)
			return
		}
		dir, dirErr := config.Dir()
		if !admit() {
			return
		}
		signal.Set(busy, h.Key)
		signal.Set(note, "")
		label := secretConsumerLabel(h.Key)
		signal.Async(func() (struct{}, error) {
			defer wg.Done()
			if dirErr != nil {
				return struct{}{}, dirErr
			}
			return struct{}{}, approveHeldSecret(dir, h)
		}, func(_ struct{}, err error) {
			signal.Set(busy, "")
			switch {
			case errors.Is(err, secretref.ErrChanged):
				// Its row, as it was shown, goes until read again, so
				// that it cannot be approved again unread.
				shown := signal.Peek(held)
				shown.List = slices.DeleteFunc(slices.Clone(shown.List), func(c config.HeldSecretConsumer) bool { return c.Key == h.Key })
				signal.Set(held, shown)
				signal.Set(note, Tf("%s changed since it was shown. Review it again.", label))
			case err != nil:
				signal.Set(note, Tf("Could not approve %s: %v", label, err))
			default:
				signal.Set(note, Tf("%s may read its secret references.", label))
			}
			load(false)
		})
	}

	return ggui.Reactive(func() ggui.Widget {
		h := signal.Get(held)
		msg := signal.Get(note)
		stale := signal.Get(staleKeys)
		if len(h.List) == 0 && h.Err == "" && msg == "" {
			return widget.EmptyBox()
		}
		var body []ggui.Widget
		if msg != "" {
			body = append(body, widget.Text(msg).Size(12.5).Color(skin.AccentBright))
		}
		if h.Err != "" {
			body = append(body, muted(widget.Text(Tf("Could not read the commands waiting for approval: %s", h.Err)).Size(12.5)))
		}
		if len(h.List) > 0 {
			waiting := signal.Get(busy)
			rows := make([]ggui.Widget, 0, len(h.List))
			for _, c := range h.List {
				rows = append(rows, heldSecretRow(c, waiting, stale[c.Key], approve, func() { load(false) }))
			}
			body = append(body,
				muted(widget.Text(T("A peer's sync changed what these commands run. They read none of their secret references on this node until you approve them as they are now. Only the variables are shown, never the secrets.")).Size(12.5)),
				card(rows...))
		}
		return widget.Box(section(T("Waiting for approval"), body...)).Pad(0, 0, pageGap, 0)
	})
}

// heldSecretRow is one command that waits: what it is, what it runs and
// the variables it reads, with its Approve (or Reload when changed on disk).
func heldSecretRow(c config.HeldSecretConsumer, busy string, stale bool, approve func(config.HeldSecretConsumer), reload func()) ggui.Widget {
	label := secretConsumerLabel(c.Key)
	text := []ggui.Widget{
		widget.Text(label).Size(13.5).Weight(ggui.WeightMedium),
		widget.Text(Tf("Runs %s", protocol.PrintableLine(c.CommandLine()))).Size(12).Color(skin.Muted).Selectable(),
		widget.Text(Tf("Reads %s", protocol.PrintableLine(strings.Join(c.Vars(), ", ")))).Size(11.5).Color(skin.ExtraMuted).Selectable(),
	}
	if stale {
		text = append(text, widget.Text(T("Changed on disk — review again before approving.")).Size(11.5).Color(skin.AccentBright))
	}
	var button ggui.Widget
	switch {
	case stale:
		button = ui.Button(T("Review again"), signal.Action(reload)).Outline().Name(Tf("Review %s again", label)).Disabled(busy != "")
	case busy == c.Key:
		button = ui.Button(T("Approving…"), func(ggui.UI) {}).Name(Tf("Approve %s", label)).Disabled(true)
	default:
		button = ui.Button(T("Approve"), func(ggui.UI) { approve(c) }).Name(Tf("Approve %s", label)).Disabled(busy != "")
	}
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(text...).Gap(3).Stretch()),
		button,
	).Gap(16)).Pad(14, 16)
}
