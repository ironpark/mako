package gui

import (
	"bytes"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var followUpLabels = map[string]string{config.FollowUpSteer: "Steer", config.FollowUpQueue: "Queue"}

func followUpOf(cfg *config.Config) string {
	mode, _ := config.ParseFollowUp(cfg.FollowUp)
	if mode == "" {
		return config.FollowUpSteer
	}
	return mode
}

// setFollowUp saves what sending a message does while an agent works.
func (m *model) setFollowUp(mode string) {
	base := m.cfg.FollowUp
	signal.Set(m.settings.FollowUp, mode)
	m.editConfig("follow_up", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		doc.Config.FollowUp = config.MergeFollowUp(base, mode, doc.Config.FollowUp, &rep)
		doc.MarkSection("follow_up")
		return rep, nil
	}, func(dst, saved *config.Config) { dst.FollowUp = saved.FollowUp }, nil)
}

// followUpMode is how the composer sends on Enter, or with other on ⌘Enter,
// which does the opposite of the setting. Steering on Enter is left to the
// agent, whose Enter does so.
func (m *model) followUpMode(other bool) protocol.SubmitMode {
	queues := signal.Peek(m.settings.FollowUp) == config.FollowUpQueue
	switch {
	case queues != other:
		return protocol.SubmitMode_SUBMIT_MODE_QUEUE
	case other:
		return protocol.SubmitMode_SUBMIT_MODE_STEER
	default:
		return protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED
	}
}

// otherSubmitKeys are what ⌘Enter types in session id's terminal: the agent's
// second submit key while it works, and Enter while it does not. nil is for a
// program that has no such key, and for an agent asking something, where the
// chord allows its approval.
func (m *model) otherSubmitKeys(id string) []byte {
	s, ok := m.session(id)
	if !ok || s.GetApproval() != nil || s.GetDialog() != nil {
		return nil
	}
	qs, ok := registry.As[agent.QueueSteer](s.GetAgent())
	if !ok {
		return nil
	}
	enter, err := agent.SubmitKeys(qs, agent.SubmitDefault, agent.KeymapContext{})
	if err != nil {
		return nil
	}
	if !protocol.AtWork(s.GetStatus()) {
		return enter
	}
	// The default keys: swapping what the two do leaves the keys the same,
	// one of them Enter, or both others.
	for _, mode := range []agent.SubmitMode{agent.SubmitQueue, agent.SubmitSteer} {
		if keys, err := agent.SubmitKeys(qs, mode, agent.KeymapContext{}); err == nil && !bytes.Equal(keys, enter) {
			return keys
		}
	}
	return nil
}
