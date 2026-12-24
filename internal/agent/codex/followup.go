package codex

import (
	"maps"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/agent"
)

var _ agent.FollowUpKeys = (*Agent)(nil)

// QueueOnEnter swaps Codex's submit and queue keys for this launch.
func (*Agent) QueueOnEnter(l *agent.Launch) error {
	env := map[string]string{}
	for _, k := range []string{"HOME", "USERPROFILE", place.RootEnv} {
		env[k] = os.Getenv(k)
	}
	maps.Copy(env, l.Env)
	km := loadCodexKeymapFiles(agent.KeymapContext{Env: env, Project: l.Dir})
	if km.composerBound() {
		return nil
	}
	l.Command = slices.Insert(slices.Clone(l.Command), 1,
		"-c", `tui.keymap.composer.submit="tab"`, "-c", `tui.keymap.composer.queue="enter"`)
	l.SetEnv(agent.QueueOnEnterEnv, "1")
	return nil
}

// composerBound reports whether the user bound the submit or queue key.
func (km *codexKeymap) composerBound() bool {
	for _, acts := range km.custom {
		if acts[codexActSteer] || acts[codexActQueue] {
			return true
		}
	}
	return false
}
