package codex

import (
	"maps"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/agent"
)

var _ agent.FollowUpKeys = (*Agent)(nil)

// WithFollowUp has Enter queue by swapping Codex's submit and queue
// keys for this launch; it steers as it is.
func (*Agent) WithFollowUp(l *agent.Launch, mode agent.SubmitMode) error {
	if mode != agent.SubmitQueue {
		return nil
	}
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
	l.SetEnv(agent.OnEnterEnv, agent.QueueOnEnter)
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
