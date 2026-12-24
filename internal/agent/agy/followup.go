package agy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
)

// agy's queuedMessages setting says what Enter does with a prompt while it
// works, and prompt.submit_alternate (Alt+M) sends one the other way.
const (
	queuedMessagesKey   = "queuedMessages"
	queuedMessagesQueue = "queue" // agy's default: held until the turn ends
	queuedMessagesSteer = "send-immediately"
)

// WithFollowUp implements agent.FollowUpKeys. What the user set themselves,
// in --settings or in their settings.json, stays.
func (*Agent) WithFollowUp(l *agent.Launch, mode agent.SubmitMode) error {
	value, onEnter := queuedMessagesSteer, agent.SteerOnEnter
	if mode == agent.SubmitQueue {
		value, onEnter = queuedMessagesQueue, agent.QueueOnEnter
	}
	l.Command = mergeSettingsFlag(l.Command, l.Env, func(doc map[string]any) bool {
		if own, ok := doc[queuedMessagesKey]; ok {
			onEnter = agent.QueueOnEnter
			if own == queuedMessagesSteer {
				onEnter = agent.SteerOnEnter
			}
			l.SetEnv(agent.OnEnterEnv, onEnter)
			return false
		}
		if savedQueuedMessages(launchHome(l.Env)) != "" {
			return false // read again at each submit: it may change
		}
		doc[queuedMessagesKey] = value
		l.SetEnv(agent.OnEnterEnv, onEnter)
		return true
	})
	return nil
}

// launchHome is the home a launch with env runs in: the daemon's own unless
// env gives another.
func launchHome(env map[string]string) string {
	if home := agent.KeymapHome(env); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// savedQueuedMessages is the setting in the settings.json of the user's in
// home, "" for none.
func savedQueuedMessages(home string) string {
	if home == "" {
		return ""
	}
	body, err := homefs.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		QueuedMessages string `json:"queuedMessages"`
	}
	if json.Unmarshal(trimBOM(body), &doc) != nil {
		return ""
	}
	return doc.QueuedMessages
}

// queuesOnEnter reports whether Enter holds a prompt until the turn ends in
// the session of kc.
func queuesOnEnter(kc agent.KeymapContext) bool {
	if kc.Remote {
		return true
	}
	switch agent.KeymapEnv(kc.Env, agent.OnEnterEnv) {
	case agent.QueueOnEnter:
		return true
	case agent.SteerOnEnter:
		return false
	}
	return savedQueuedMessages(agent.KeymapHome(kc.Env)) != queuedMessagesSteer
}

// SubmitSteps implements agent.QueueSteer: Enter where it already does what
// mode asks, and otherwise the key that sends the one prompt the other way.
func (*Agent) SubmitSteps(mode agent.SubmitMode, kc agent.KeymapContext) ([][]byte, error) {
	switch mode {
	case agent.SubmitDefault:
	case agent.SubmitQueue, agent.SubmitSteer:
		if queuesOnEnter(kc) != (mode == agent.SubmitQueue) {
			steps, _, err := loadAgyKeymap(kc).encodeActionSteps(kc, agyActSubmitAlternate)
			if err != nil {
				return nil, fmt.Errorf("agy alternate submit: %w", err)
			}
			return steps, nil
		}
	default:
		return nil, fmt.Errorf("unsupported submit mode %d", mode)
	}
	return kc.EncodeSteps([]string{"Enter"})
}
