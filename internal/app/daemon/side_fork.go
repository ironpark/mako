package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A side question an agent's mod answers is answered off the terminal: the
// mod, polling the live socket for one, forks the session's own conversation
// for a reply that calls no tool and leaves the conversation as it was
// (Claude Code's $.model.fork, what its /btw does), and posts the reply
// back. Nothing is pasted into the prompt and no overlay is read off the
// screen, so it is asked whatever the terminal shows.

var (
	// sideForkPollGrace is how long after a mod's poll ended it is still
	// taken to be polling: its next follows at once.
	sideForkPollGrace = 3 * time.Second
	// sideForkPickup is how long a question waits for a mod to take it
	// before it is asked another way.
	sideForkPickup = 3 * time.Second
)

const (
	sideForkDefaultWait = 20 * time.Second
	sideForkMaxWait     = 25 * time.Second
	// sideForkAnswerLimit bounds one posted answer.
	sideForkAnswerLimit = 1 << 20
)

// errSideForkUnavailable says no mod took the question.
var errSideForkUnavailable = errors.New("no mod is answering side questions for this session")

// sideForks holds the side questions waiting on the sessions' mods.
type sideForks struct {
	mu      sync.Mutex
	nextID  uint64
	polling map[string]int       // the polls waiting, by session
	polled  map[string]time.Time // when a session's last poll ended
	asks    map[string][]*sideForkAsk
	changed map[string]chan struct{} // closed when a session's asks change
}

type sideForkAsk struct {
	id     uint64
	prompt string
	taken  bool
	done   chan sideForkReply // buffered: an answer never waits on the asker
}

// sideForkReply is a mod's answer: the reply's text, or why there is none.
type sideForkReply struct {
	Text   string
	Reason string
}

func (f *sideForks) init() {
	if f.polling == nil {
		f.polling = map[string]int{}
		f.polled = map[string]time.Time{}
		f.asks = map[string][]*sideForkAsk{}
		f.changed = map[string]chan struct{}{}
	}
}

// signalLocked wakes the polls waiting on session's asks.
func (f *sideForks) signalLocked(session string) {
	if ch := f.changed[session]; ch != nil {
		close(ch)
		delete(f.changed, session)
	}
}

func (f *sideForks) changedLocked(session string) chan struct{} {
	ch := f.changed[session]
	if ch == nil {
		ch = make(chan struct{})
		f.changed[session] = ch
	}
	return ch
}

// listening reports whether session's mod is polling for side questions.
func (f *sideForks) listening(session string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.polling[session] > 0 {
		return true
	}
	at, ok := f.polled[session]
	return ok && time.Since(at) < sideForkPollGrace
}

// ask has session's mod answer prompt. errSideForkUnavailable says none
// took it, and a sideForkRefusal that the mod had no reply.
func (f *sideForks) ask(ctx context.Context, session, prompt string) (string, error) {
	f.mu.Lock()
	f.init()
	f.nextID++
	a := &sideForkAsk{id: f.nextID, prompt: prompt, done: make(chan sideForkReply, 1)}
	f.asks[session] = append(f.asks[session], a)
	f.signalLocked(session)
	f.mu.Unlock()

	drop := func() (taken bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.removeLocked(session, a.id)
		return a.taken
	}
	pickup := time.NewTimer(sideForkPickup)
	defer pickup.Stop()
	for {
		select {
		case r := <-a.done:
			if text := strings.TrimSpace(r.Text); text != "" {
				return text, nil
			}
			return "", sideForkRefusal(cmp.Or(strings.TrimSpace(r.Reason), "empty-reply"))
		case <-pickup.C:
			f.mu.Lock()
			taken := a.taken
			if !taken {
				f.removeLocked(session, a.id)
			}
			f.mu.Unlock()
			if !taken {
				return "", errSideForkUnavailable
			}
		case <-ctx.Done():
			drop()
			return "", ctx.Err()
		}
	}
}

// sideForkRefusal is why a mod's fork had no reply, as the mod names it:
// "nothing-to-fork" before the conversation's first turn has ended.
type sideForkRefusal string

func (r sideForkRefusal) Error() string { return "the agent's fork gave no answer: " + string(r) }

func (f *sideForks) removeLocked(session string, id uint64) *sideForkAsk {
	asks := f.asks[session]
	for i, a := range asks {
		if a.id == id {
			if len(asks) == 1 {
				delete(f.asks, session)
			} else {
				f.asks[session] = append(asks[:i:i], asks[i+1:]...)
			}
			return a
		}
	}
	return nil
}

// next waits up to wait for a side question for session's mod and takes
// it, nil when none came.
func (f *sideForks) next(ctx context.Context, session string, wait time.Duration) *sideForkAsk {
	f.mu.Lock()
	f.init()
	f.polling[session]++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		if f.polling[session]--; f.polling[session] <= 0 {
			delete(f.polling, session)
		}
		f.polled[session] = time.Now()
		f.mu.Unlock()
	}()

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		// A poll nobody waits on any more takes no question: its answer
		// would reach no one.
		if ctx.Err() != nil {
			return nil
		}
		f.mu.Lock()
		for _, a := range f.asks[session] {
			if !a.taken {
				a.taken = true
				f.mu.Unlock()
				return a
			}
		}
		changed := f.changedLocked(session)
		f.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// answer gives the reply to the question of session's that id names,
// reporting whether one still waits on it.
func (f *sideForks) answer(session string, id uint64, r sideForkReply) bool {
	f.mu.Lock()
	a := f.removeLocked(session, id)
	f.mu.Unlock()
	if a == nil || !a.taken {
		return false
	}
	a.done <- r
	return true
}

// forget drops what is kept of a session that ended.
func (f *sideForks) forget(session string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.polled, session)
}

type liveSidePollReq struct {
	Session     string `json:"session"`
	Token       string `json:"token"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

type liveSidePollResp struct {
	ID     uint64 `json:"id,omitempty"`
	Prompt string `json:"prompt,omitempty"`
}

type liveSideAnswerReq struct {
	Session string `json:"session"`
	Token   string `json:"token"`
	ID      uint64 `json:"id"`
	Text    string `json:"text,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// serveLiveSidePoll is a mod's long poll for the next side question to
// answer: its id and the prompt to fork the conversation with, or neither
// when none came in time.
func (d *Daemon) serveLiveSidePoll(w http.ResponseWriter, r *http.Request) {
	var req liveSidePollReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a side question poll request", http.StatusBadRequest)
		return
	}
	if _, ok := d.sessions.get(req.Session); !ok {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	wait := sideForkDefaultWait
	if req.WaitSeconds > 0 {
		wait = min(time.Duration(req.WaitSeconds)*time.Second, sideForkMaxWait)
	} else if req.WaitSeconds < 0 {
		wait = 0
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()

	var resp liveSidePollResp
	if a := d.sideForks.next(ctx, req.Session, wait); a != nil {
		resp = liveSidePollResp{ID: a.id, Prompt: a.prompt}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// serveLiveSideAnswer takes a mod's answer to a side question it polled.
func (d *Daemon) serveLiveSideAnswer(w http.ResponseWriter, r *http.Request) {
	var req liveSideAnswerReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, sideForkAnswerLimit)).Decode(&req) != nil {
		http.Error(w, "a side question answer", http.StatusBadRequest)
		return
	}
	if _, ok := d.sessions.get(req.Session); !ok {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	if !d.sideForks.answer(req.Session, req.ID, sideForkReply{Text: req.Text, Reason: req.Reason}) {
		// Asked another way since, or given up on.
		http.Error(w, "no such side question", http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sideForkPrompt is the one user message a fork of the conversation
// answers question with. It tells the model the question is none of the
// work in hand: a fork taken while a turn runs ends on that turn's last
// step, and a model left to itself carries the work on, with tool calls a
// fork cannot make, and so says nothing.
func sideForkPrompt(history []*protocol.SideChatTurn, question string) string {
	var b strings.Builder
	b.WriteString("<side-question>\n")
	b.WriteString("The user asks this on the side, while the work above goes on. It is no part of that work: do not carry the work on, and call no tool. No tool runs here, and a reply that calls one is lost. Answer the question itself, once, in plain text, from what this conversation already holds; where it does not hold the answer, say so in a line. Answer straight away, without thinking it over at length. The answer is shown to the user beside the conversation and is not added to it.\n")
	if len(history) > 0 {
		b.WriteString("\nAsked and answered on the side before this, oldest first:\n")
		for _, turn := range history {
			if q := strings.TrimSpace(turn.GetQuestion()); q != "" {
				fmt.Fprintf(&b, "\nQuestion: %s\n", q)
			}
			if a := strings.TrimSpace(turn.GetAnswer()); a != "" {
				fmt.Fprintf(&b, "Answer: %s\n", a)
			}
		}
	}
	fmt.Fprintf(&b, "\nQuestion: %s\n", strings.TrimSpace(question))
	b.WriteString("</side-question>")
	return b.String()
}

// askSideQuestionFork asks session's mod, when one polls for side
// questions; ok false says it was not answered this way and is to be asked
// another.
func (d *Daemon) askSideQuestionFork(ctx context.Context, session string, history []*protocol.SideChatTurn, question string) (answer string, ok bool, err error) {
	if !d.sideForks.listening(session) {
		return "", false, nil
	}
	ans, err := d.sideForks.ask(ctx, session, sideForkPrompt(history, question))
	if err == nil {
		return ans, true, nil
	}
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	d.log.Debug("side question: the mod's fork did not answer", "session", session, "err", err)
	return "", false, nil
}
