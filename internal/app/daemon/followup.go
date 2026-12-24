package daemon

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/config"
)

// What sending a message does while an agent works: steer hands it to the
// running turn, queue holds it for the next. An agent whose terminal has a
// key for each has them swapped as it launches (agent.FollowUpKeys). Claude
// Code delivers even a queued prompt into the running turn, so mako's mod
// asks here at each prompt and holds it back itself.

// followUpModeTTL bounds how long a mode chosen in the composer waits for the
// prompt it was chosen for to reach the agent.
const followUpModeTTL = 5 * time.Second

type chosenFollowUp struct {
	mode agent.SubmitMode
	at   time.Time
}

// followUps are the modes chosen for prompts on their way to an agent's
// terminal, by session.
type followUps struct {
	mu     sync.Mutex
	chosen map[string]chosenFollowUp
}

func (f *followUps) choose(id string, mode agent.SubmitMode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.chosen == nil {
		f.chosen = map[string]chosenFollowUp{}
	}
	f.chosen[id] = chosenFollowUp{mode, time.Now()}
}

// take returns and forgets the mode chosen for session id's next prompt.
func (f *followUps) take(id string) agent.SubmitMode {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.chosen[id]
	delete(f.chosen, id)
	if !ok || time.Since(c.at) > followUpModeTTL {
		return agent.SubmitDefault
	}
	return c.mode
}

func (d *Daemon) queuesFollowUps() bool {
	return d.followed().followUp == config.FollowUpQueue
}

// withFollowUpKeys has Enter in l's agent do with a follow-up as the setting
// says.
func (d *Daemon) withFollowUpKeys(l *agent.Launch, agentName string) {
	keys, ok := agentreg.As[agent.FollowUpKeys](agentName)
	if !ok || len(l.Command) == 0 {
		return
	}
	mode := agent.SubmitSteer
	if d.queuesFollowUps() {
		mode = agent.SubmitQueue
	}
	if err := keys.WithFollowUp(l, mode); err != nil {
		d.log.Warn("follow-ups: Enter keeps the agent's default", "agent", agentName, "err", err)
	}
}

type liveFollowUpReq struct {
	Session string `json:"session"`
	Token   string `json:"token"`
	// Other is whether the prompt was sent with the agent's second submit
	// key, which does the opposite of the setting.
	Other bool `json:"other,omitempty"`
}

type liveFollowUpResp struct {
	Queue bool `json:"queue"`
}

func (d *Daemon) serveLiveFollowUp(w http.ResponseWriter, r *http.Request) {
	var req liveFollowUpReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a follow-up request", http.StatusBadRequest)
		return
	}
	if d.liveSession(w, req.Session) == nil {
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	var resp liveFollowUpResp
	switch d.followUps.take(req.Session) {
	case agent.SubmitQueue:
		resp.Queue = true
	case agent.SubmitSteer:
	default:
		resp.Queue = d.queuesFollowUps() != req.Other
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
