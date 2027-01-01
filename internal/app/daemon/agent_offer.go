package daemon

import (
	"encoding/json"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
)

// An agent at work takes its messages as the reply to a hook, where its
// driver is an agent.TurnInbox. The hook printing them is no word that the
// agent has them: they are offered until its log records them, and meanwhile
// neither typed nor offered again. One offer is out at a time, so messages
// arrive in the order they were sent, and it is on disk before the hook has
// its reply, so a daemon started anew knows of it.
var (
	// offerBudget is how long a hook may have been served and still be
	// given messages: the agent stops listening to a slow one.
	offerBudget = time.Second
	// offerPoll is how often the log is read for what became of an offer.
	offerPoll = 200 * time.Millisecond
	// offerSettle is how long an agent must have been back at its prompt
	// for messages its log does not mention to count as not taken.
	offerSettle = 3 * time.Second
	// offerUnread is how long it must have been there for messages to count
	// as uncertain when its log cannot be read.
	offerUnread = 10 * time.Second
)

// offerHead is how much of an offer's text is kept to know it by.
const offerHead = 1 << 10

// messageOffer is the messages of an inbox a hook's reply held.
type messageOffer struct {
	Through uint64         `json:"through"` // the ID of the last of them
	Text    string         `json:"text"`    // how they begin, as the agent was given them
	Log     string         `json:"log"`     // the agent's log, and where it ended
	Offset  int64          `json:"offset"`
	Slot    agent.HookSlot `json:"slot"`
	At      time.Time      `json:"at"`
	// Seq and Background are of the turn's end the offer put off, for one
	// made there (Slot.Ending).
	Seq        int64 `json:"seq,omitempty"`
	Background bool  `json:"background,omitempty"`
}

// messageHead is the start of text a log is searched for it by.
func messageHead(text string) string {
	return strings.ToValidUTF8(text[:min(len(text), offerHead)], "")
}

// peerDelivery is how an agent's messages are on their way to it. Its lock is
// held by whoever hands them over, or finds out what became of them.
type peerDelivery struct {
	mu sync.Mutex
	// handed is when messages last went out, and typed those last typed,
	// until the log shows the agent has them: it may hold them until its
	// turn ends, and later ones must not overtake them in a hook's reply.
	handed time.Time
	typed  *typedMessages
	// held is until when none go out: the agent's turn was stopped for a
	// move, after which it is to take that up again first.
	held time.Time
	// refused is the last message an offer of went untaken. It is typed.
	refused uint64
	// offered reads the log for the offer of messages through scanned.
	offered agent.Tail
	scanned uint64
}

type typedMessages struct {
	text string
	log  string
	tail agent.Tail
}

// lockBy locks p unless that takes past deadline, as while messages are typed
// or a bridge delivers them.
func (p *peerDelivery) lockBy(deadline time.Time) bool {
	for !p.mu.TryLock() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// typedInto notes that text was typed into s.
func (p *peerDelivery) typedInto(s *session.Session, text string) {
	p.handed = time.Now()
	p.typed = nil
	if _, ok := agentreg.As[agent.TurnInbox](s.Agent()); !ok {
		return
	}
	log := s.TranscriptPath()
	size, _ := agent.LogSize(log)
	p.typed = &typedMessages{text: messageHead(text), log: log, tail: agent.TailAt(size)}
}

// typedArrived reports whether the agent has all that was typed for it.
func (p *peerDelivery) typedArrived(inbox agent.TurnInbox, s *session.Session) bool {
	t := p.typed
	if t == nil {
		return true
	}
	if log := s.TranscriptPath(); log != t.log {
		// Another conversation, or the first, whose log starts with it.
		t.log, t.tail = log, agent.Tail{}
	}
	if takenState(&t.tail, inbox, t.log, agent.HookSlot{}, t.text) != agent.Taken {
		return false
	}
	p.typed = nil
	return true
}

// takenState reads on in log for what became of text.
func takenState(tail *agent.Tail, inbox agent.TurnInbox, log string, slot agent.HookSlot, text string) agent.TakenState {
	state := agent.TakenUnknown
	tail.Read(log, func() {}, func(line []byte) {
		// The first word on it stands, but that the agent has it.
		if got := inbox.MessageTaken(line, slot, text); state == agent.TakenUnknown || got == agent.Taken {
			state = got
		}
	})
	return state
}

// offerMessages answers the hook of msg, which ev tells of, on conn with the
// messages s's agent has waiting, when it can take them in there. It reports
// whether they went out.
func (d *Daemon) offerMessages(conn net.Conn, s *session.Session, msg hookMessage, ev agent.Event, served time.Time) bool {
	inbox, ok := agentreg.As[agent.TurnInbox](s.Agent())
	if !ok || !msg.Inject || time.Since(served) > offerBudget {
		return false
	}
	slot, ok := inbox.TakesMessage(msg.Input)
	// The hooks of a subagent run with its parent's environment.
	if !ok || ev.SessionID == "" || ev.SessionID != s.Info().GetConversationId() {
		return false
	}
	peer := d.projectAgents.peer(s.ID())
	if peer == nil || peer.ctx.Err() != nil || d.projectAgents.hasCLIWaiter(peer.id) {
		return false
	}
	if caller, err := d.projectCaller(peer); err != nil || caller != s {
		return false
	}
	if !peer.delivery.lockBy(served.Add(offerBudget)) {
		return false
	}
	defer peer.delivery.mu.Unlock()
	if d.settleOfferLocked(peer, s) {
		return false
	}
	messages := &d.projectAgents.messages
	waiting, _ := messages.pending(peer.id)
	if len(waiting) == 0 || waiting[0].ID <= peer.delivery.refused || !peer.delivery.typedArrived(inbox, s) {
		return false
	}
	log := s.TranscriptPath()
	size, err := agent.LogSize(log)
	if err != nil {
		return false
	}
	batch := deliveryOf(waiting)
	if !messages.hand(peer.id, batch) {
		return false
	}
	defer messages.handed(peer.id)
	text := d.agentPrompt(batch)
	offer := messageOffer{
		Through: batch[len(batch)-1].ID, Text: messageHead(text), Log: log, Offset: size, Slot: slot,
		At: time.Now(), Seq: msg.Seq, Background: ev.Background,
	}
	if err := messages.offer(peer.id, offer); err != nil {
		d.log.Warn("agent messages: not offered", "session", peer.id, "err", err)
		return false
	}
	_ = conn.SetDeadline(time.Now().Add(offerBudget))
	if err := json.NewEncoder(conn).Encode(hookReply{Output: inbox.MessageReply(slot, text)}); err != nil {
		// The hook was gone, and printed none of it.
		if err := messages.withdraw(peer.id); err != nil {
			d.log.Warn("agent messages: offer not withdrawn", "session", peer.id, "err", err)
		}
		return false
	}
	peer.delivery.handed = time.Now()
	return true
}

// settleOffer finds out what became of the messages last offered to peer's
// agent, and reports whether that is still open.
func (d *Daemon) settleOffer(peer *agentPeer) bool {
	// Unlocked, not to wait for a delivery of another kind: a bridge's may
	// last the turn, in which the agent reads its messages.
	if _, open := d.projectAgents.messages.offered(peer.id); !open {
		return false
	}
	peer.delivery.mu.Lock()
	defer peer.delivery.mu.Unlock()
	s, err := d.projectCaller(peer)
	if err != nil {
		_, open := d.projectAgents.messages.offered(peer.id)
		return open
	}
	return d.settleOfferLocked(peer, s)
}

func (d *Daemon) settleOfferLocked(peer *agentPeer, s *session.Session) bool {
	messages := &d.projectAgents.messages
	offer, open := messages.offered(peer.id)
	if !open {
		return false
	}
	inbox, ok := agentreg.As[agent.TurnInbox](s.Agent())
	state := agent.NotTaken
	if ok {
		if peer.delivery.scanned != offer.Through {
			peer.delivery.scanned, peer.delivery.offered = offer.Through, agent.TailAt(offer.Offset)
		}
		state = takenState(&peer.delivery.offered, inbox, offer.Log, offer.Slot, offer.Text)
	}
	if state == agent.TakenUnknown {
		at, since := s.AtPrompt()
		if since.Before(offer.At) {
			since = offer.At
		}
		_, err := agent.LogSize(offer.Log)
		switch {
		case at && err == nil && time.Since(since) >= offerSettle:
			state = agent.NotTaken
		case at && err != nil && time.Since(since) >= offerUnread:
			// They may have arrived: they are not sent again.
			if err := messages.settleOffer(peer.id, "uncertain"); err != nil {
				d.log.Warn("agent messages: uncertain delivery not recorded", "session", peer.id, "err", err)
				return true
			}
			d.log.Warn("agent messages: delivery uncertain, the agent's log does not read", "session", peer.id, "through", offer.Through, "err", err)
			noticeUncertain(s, offer.Through, "the agent's log could not be read")
			d.endOfferedTurn(s, offer)
			return false
		default:
			return true
		}
	}
	if state == agent.Taken {
		if err := messages.settleOffer(peer.id, "delivered"); err != nil {
			d.log.Warn("agent messages: delivery not recorded", "session", peer.id, "err", err)
			return true
		}
		peer.delivery.handed = time.Now()
		return false
	}
	if err := messages.withdraw(peer.id); err != nil {
		d.log.Warn("agent messages: offer not withdrawn", "session", peer.id, "err", err)
		return true
	}
	d.log.Info("agent messages: the agent went on without the messages its hook replied with, which are typed instead", "session", peer.id, "through", offer.Through)
	peer.delivery.refused, peer.delivery.handed = offer.Through, time.Time{}
	d.endOfferedTurn(s, offer)
	return false
}

// endOfferedTurn ends the turn offer was to have go on, and did not.
func (d *Daemon) endOfferedTurn(s *session.Session, offer messageOffer) {
	if offer.Slot.Ending {
		d.turnEnded(s, offer.Seq, offer.Background)
	}
}

// offer records that id's hook is about to reply with the messages of offer,
// for good: a reply the daemon forgot would have them delivered twice.
func (m *agentMessages) offer(id string, offer messageOffer) error {
	err := m.mutate(func() (messageFile, bool, error) {
		next := m.copyLocked()
		if next.Offers == nil {
			next.Offers = map[string]messageOffer{}
		}
		next.Offers[id] = offer
		return next, true, nil
	})
	if err == nil {
		err = m.flush()
	}
	if err != nil {
		_ = m.withdraw(id)
	}
	return err
}

// offered is the offer to id that is still open.
func (m *agentMessages) offered(id string) (messageOffer, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	offer, ok := m.data.Offers[id]
	return offer, ok
}

// withdraw has the messages offered to id wait again.
func (m *agentMessages) withdraw(id string) error {
	return m.mutate(func() (messageFile, bool, error) {
		if _, ok := m.data.Offers[id]; !ok {
			return messageFile{}, false, nil
		}
		next := m.copyLocked()
		delete(next.Offers, id)
		return next, true, nil
	})
}

// settleOffer takes the messages offered to id out of its inbox, as state.
func (m *agentMessages) settleOffer(id, state string) error {
	err := m.mutate(func() (messageFile, bool, error) {
		offer, ok := m.data.Offers[id]
		if !ok {
			return messageFile{}, false, nil
		}
		next := m.copyLocked()
		delete(next.Offers, id)
		next.settle(id, offer.Through, state)
		return next, true, nil
	})
	if err != nil {
		return err
	}
	return m.flush()
}

// unoffered is id's inbox but for the messages a hook's reply holds, which
// its agent may have, and a channel closed when any inbox next changes.
func (m *agentMessages) unoffered(id string) ([]agentMessage, <-chan struct{}) {
	inbox, changed := m.pending(id)
	offer, _ := m.offered(id)
	return slices.DeleteFunc(inbox, func(msg agentMessage) bool { return msg.ID <= offer.Through }), changed
}
