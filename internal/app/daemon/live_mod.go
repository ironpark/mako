package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The link with an agent's mod: one long poll, always waiting while the mod
// runs, brings it what the daemon has for it, the messages of other agents
// and the daemon's own requests, and tells the daemon how the agent stands.
//
// Both are handed out by ID, each poll naming the last it took (a cursor),
// and kept until settled: a message until the mod acknowledges it, a request
// until the mod replies or the asker gives up. So what a poll cut short did
// not bring, the next does, and nothing comes twice to one load of the mod.
// A mod loaded again starts from no cursor and is handed what is unsettled
// anew: a request must be one it does no harm to do twice.
//
// What the mod says of the agent goes with every poll, and by itself (/state)
// as it changes. It is all of it each time, with when each part became so, so
// that a daemon started again learns it from the next poll and an older one
// that comes in late changes nothing.

const (
	// modLinkGrace is how long after a mod's poll ended it is still taken
	// to be there: its next follows at once.
	modLinkGrace = 3 * time.Second
	// modPickup is how long a request waits for a mod to take it before
	// it is carried out another way.
	modPickup = 3 * time.Second
	// modSetTimeout bounds how long a mod may take to set a control.
	modSetTimeout = 10 * time.Second
	// modCommandsTimeout is how long the composer's menu waits on the
	// mod's list before it makes do with the daemon's own.
	modCommandsTimeout = 1500 * time.Millisecond

	modPollDefaultWait = 20 * time.Second
	modPollMaxWait     = 25 * time.Second
	// modReplyLimit bounds one posted reply.
	modReplyLimit = 1 << 20
)

var (
	// errModUnavailable says no mod took the request: nothing was done.
	errModUnavailable = errors.New("no mod is connected for this session")
	// errModGone says the mod took the request and went without a word.
	errModGone = errors.New("the agent's mod went away before it answered")
)

// modRequest is what the daemon asks of a mod.
type modRequest struct {
	ID   uint64         `json:"id"`
	Kind modRequestKind `json:"kind"`
	// Prompt is what a fork answers.
	Prompt string `json:"prompt,omitempty"`
	// Setting and Value are what a set sets.
	Setting session.Setting `json:"setting,omitempty"`
	Value   string          `json:"value,omitempty"`
}

type modRequestKind string

const (
	modFork     modRequestKind = "fork"     // answer Prompt by a fork of the conversation
	modSet      modRequestKind = "set"      // set Setting to Value
	modCommands modRequestKind = "commands" // list the slash commands
)

// modReply is what a mod says of a request.
type modReply struct {
	Text   string `json:"text,omitempty"`   // a fork's reply, or what a setting stands at now
	Reason string `json:"reason,omitempty"` // why it was not done
	// Type says a set was left alone, to be typed instead.
	Type     bool         `json:"type,omitempty"`
	Commands []modCommand `json:"commands,omitempty"`
}

type modCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source,omitempty"` // builtin, plugin, user, mcp
	Plugin      string `json:"plugin,omitempty"`
}

// modState is how the agent stands as its mod tells it. The times are when
// each became so, in microseconds of the clock hooks are ordered by.
type modState struct {
	Mode   string  `json:"mode,omitempty"`
	ModeAt int64   `json:"mode_at,omitempty"`
	Turn   modTurn `json:"turn,omitempty"`
	TurnAt int64   `json:"turn_at,omitempty"`
}

// modTurn is how the main conversation's last turn stands.
type modTurn string

const (
	turnRunning modTurn = "running"
	turnAborted modTurn = "aborted" // cut short, which runs no Stop hook
	turnEnded   modTurn = "ended"
)

// modLinks are the links with the sessions' mods.
type modLinks struct {
	mu     sync.Mutex
	nextID uint64
	links  map[string]*modLink
}

type modLink struct {
	polls    int       // the polls waiting
	polled   time.Time // when the last ended
	requests []*pendingModRequest
	changed  chan struct{} // closed when there are more
	state    modState
	ended    int64 // when a turn last ended, as TurnAt is
}

type pendingModRequest struct {
	modRequest
	taken bool
	done  chan modReply // buffered: a reply never waits on the asker
}

func (l *modLinks) linkLocked(session string) *modLink {
	link := l.links[session]
	if link == nil {
		if l.links == nil {
			l.links = map[string]*modLink{}
		}
		link = &modLink{changed: make(chan struct{})}
		l.links[session] = link
	}
	return link
}

func (link *modLink) connected() bool {
	return link != nil && (link.polls > 0 || time.Since(link.polled) < modLinkGrace)
}

// connected reports whether session's mod is there to take a request.
func (l *modLinks) connected(session string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.links[session].connected()
}

// ask has session's mod carry out req. errModUnavailable says none took it.
func (l *modLinks) ask(ctx context.Context, session string, req modRequest) (modReply, error) {
	l.mu.Lock()
	// The mod's cursor outlives this daemon, so the IDs go on from where
	// any before it can have come to.
	l.nextID = max(l.nextID+1, uint64(time.Now().UnixMicro()))
	req.ID = l.nextID
	r := &pendingModRequest{modRequest: req, done: make(chan modReply, 1)}
	link := l.linkLocked(session)
	link.requests = append(link.requests, r)
	close(link.changed)
	link.changed = make(chan struct{})
	l.mu.Unlock()
	defer l.settle(session, req.ID)

	pickup := time.NewTimer(modPickup)
	defer pickup.Stop()
	look := time.NewTicker(modLinkGrace / 4)
	defer look.Stop()
	for {
		select {
		case reply := <-r.done:
			return reply, nil
		case <-pickup.C:
			l.mu.Lock()
			taken := r.taken
			if !taken {
				link.drop(req.ID) // before a poll can take it after all
			}
			l.mu.Unlock()
			if !taken {
				return modReply{}, errModUnavailable
			}
		case <-look.C:
			l.mu.Lock()
			gone := r.taken && !link.connected()
			l.mu.Unlock()
			if gone {
				return modReply{}, errModGone
			}
		case <-ctx.Done():
			return modReply{}, ctx.Err()
		}
	}
}

func (link *modLink) drop(id uint64) *pendingModRequest {
	i := slices.IndexFunc(link.requests, func(r *pendingModRequest) bool { return r.ID == id })
	if i < 0 {
		return nil
	}
	r := link.requests[i]
	link.requests = slices.Delete(link.requests, i, i+1)
	return r
}

// settle takes the request id of session's back, nil when it is not one
// anyone waits on.
func (l *modLinks) settle(session string, id uint64) *pendingModRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	if link := l.links[session]; link != nil {
		return link.drop(id)
	}
	return nil
}

// reply gives the asker of session's request id its reply, reporting
// whether one still waits on it.
func (l *modLinks) reply(session string, id uint64, reply modReply) bool {
	r := l.settle(session, id)
	if r == nil {
		return false
	}
	r.done <- reply
	return true
}

// take hands out session's requests after the ID after; more is closed when
// others come.
func (l *modLinks) take(session string, after uint64) (requests []modRequest, more <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	link := l.linkLocked(session)
	for _, r := range link.requests {
		if r.ID > after {
			r.taken = true
			requests = append(requests, r.modRequest)
		}
	}
	return requests, link.changed
}

// poll counts a poll of session's mod in until the func it returns; gone is
// called once no other has followed it.
func (l *modLinks) poll(session string, gone func()) (end func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	link := l.linkLocked(session)
	link.polls++
	return func() {
		l.mu.Lock()
		link.polls--
		link.polled = time.Now()
		l.mu.Unlock()
		time.AfterFunc(modLinkGrace, func() {
			l.mu.Lock()
			left := !link.connected()
			l.mu.Unlock()
			if left {
				gone()
			}
		})
	}
}

// note keeps what of st is newer than session's mod said before, and
// returns that alone.
func (l *modLinks) note(session string, st modState) (news modState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	link := l.linkLocked(session)
	was := &link.state
	if st.Mode != "" && st.ModeAt > was.ModeAt {
		was.Mode, was.ModeAt = st.Mode, st.ModeAt
		news.Mode, news.ModeAt = st.Mode, st.ModeAt
	}
	if st.Turn != "" && st.TurnAt > was.TurnAt {
		was.Turn, was.TurnAt = st.Turn, st.TurnAt
		news.Turn, news.TurnAt = st.Turn, st.TurnAt
		if st.Turn != turnRunning {
			link.ended = st.TurnAt
		}
	}
	return news
}

// tookOver reports whether, by the interruption a hook told of at seq, the
// turn of a prompt that waited had begun: at once as the turn cut short ended,
// which the mod tells of before the hook runs. The hook names no turn, and
// that prompt's own hook ran when it was sent, within the turn cut short.
func (l *modLinks) tookOver(session string, seq int64) bool {
	const atOnce, hookWithin = int64(250_000), int64(2_000_000) // microseconds
	l.mu.Lock()
	defer l.mu.Unlock()
	link := l.links[session]
	if !link.connected() || link.state.Turn != turnRunning || link.ended == 0 {
		return false
	}
	began, at := link.state.TurnAt, seq/int64(time.Microsecond)
	return began-link.ended <= atOnce && began <= at && at-link.ended <= hookWithin
}

// forget drops what is kept of a session that ended.
func (l *modLinks) forget(session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.links, session)
}

// liveAuth heads what a mod posts: the session it runs in, and the token
// that proves it.
type liveAuth struct {
	Session string `json:"session"`
	Token   string `json:"token"`
}

func (a liveAuth) auth() liveAuth { return a }

// liveRequest reads a mod's post of at most limit bytes into a T, and the
// session it proves to come from; ok false says it was refused, and w told.
// what names the post to whoever sent something else.
func liveRequest[T interface{ auth() liveAuth }](d *Daemon, w http.ResponseWriter, r *http.Request, limit int64, what string) (req T, s *session.Session, ok bool) {
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&req) != nil {
		http.Error(w, what, http.StatusBadRequest)
		return req, nil, false
	}
	a := req.auth()
	if s = d.liveSession(w, a.Session); s == nil {
		return req, nil, false
	}
	if !d.liveProven(a.Session, a.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return req, nil, false
	}
	return req, s, true
}

// liveRequestLimit bounds a post that carries no text of the agent's.
const liveRequestLimit = 16 << 10

func writeLiveJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type livePollReq struct {
	liveAuth
	modState
	AfterMessage uint64 `json:"after_message,omitempty"`
	AfterRequest uint64 `json:"after_request,omitempty"`
	WaitSeconds  int    `json:"wait_seconds,omitempty"`
}

type livePollResp struct {
	ChildStatus string           `json:"child_status,omitempty"`
	Message     *livePollMessage `json:"message,omitempty"`
	Requests    []modRequest     `json:"requests,omitempty"`
}

// livePollMessage is the messages waiting, as the one prompt that hands them
// to the agent.
type livePollMessage struct {
	LastID  uint64 `json:"last_id"`
	Prompt  string `json:"prompt"`
	Summary string `json:"summary"`
}

func (d *Daemon) serveLivePoll(w http.ResponseWriter, r *http.Request) {
	req, s, ok := liveRequest[livePollReq](d, w, r, liveRequestLimit, "a poll")
	if !ok {
		return
	}
	id := s.ID()
	// While the mod is there, messages are its to deliver, not typed.
	release := d.projectAgents.addCLIWaiter(id)
	end := d.mods.poll(id, s.ForgetMode)
	defer func() {
		d.projectAgents.markModActive(id, modLinkGrace)
		end()
		release()
	}()
	d.noteModState(s, req.modState)

	wait := modPollDefaultWait
	if req.WaitSeconds > 0 {
		wait = min(time.Duration(req.WaitSeconds)*time.Second, modPollMaxWait)
	} else if req.WaitSeconds < 0 {
		wait = 0
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for last := false; ; {
		// A poll nobody waits on any more takes nothing.
		if r.Context().Err() != nil || d.ctx.Err() != nil {
			return
		}
		inbox, mail := d.projectAgents.messages.pending(id)
		requests, asked := d.mods.take(id, req.AfterRequest)
		resp := livePollResp{Message: d.pollMessage(inbox, req.AfterMessage), Requests: requests}
		if resp.Message != nil || len(requests) > 0 || last {
			resp.ChildStatus = d.childStatusSummary(id)
			writeLiveJSON(w, resp)
			return
		}
		select {
		case <-mail:
		case <-asked:
		case <-deadline.C:
			last = true
		case <-r.Context().Done():
		case <-d.ctx.Done():
		}
	}
}

// pollMessage is the first batch of inbox after the message after, nil for
// none.
func (d *Daemon) pollMessage(inbox []agentMessage, after uint64) *livePollMessage {
	first := slices.IndexFunc(inbox, func(m agentMessage) bool { return m.ID > after })
	if first < 0 {
		return nil
	}
	batch := deliveryOf(inbox[first:])
	summary := fmt.Sprintf("%d Mako messages", len(batch))
	if len(batch) == 1 {
		var mesh []*protocol.SessionInfo
		switch {
		case batch[0].Event:
			summary = "Mako window event"
		case batch[0].Note:
			summary = "Mako note about " + d.agentLabel(batch[0].From, &mesh)
		default:
			summary = "Mako message from " + d.agentLabel(batch[0].From, &mesh)
		}
	}
	return &livePollMessage{LastID: batch[len(batch)-1].ID, Prompt: d.agentPrompt(batch), Summary: summary}
}

type liveReplyReq struct {
	liveAuth
	modReply
	ID uint64 `json:"id"`
}

// serveLiveReply takes a mod's reply to a request it was handed.
func (d *Daemon) serveLiveReply(w http.ResponseWriter, r *http.Request) {
	req, s, ok := liveRequest[liveReplyReq](d, w, r, modReplyLimit, "a reply")
	if !ok {
		return
	}
	if !d.mods.reply(s.ID(), req.ID, req.modReply) {
		// Done another way since, or given up on.
		http.Error(w, "no such request", http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type liveStateReq struct {
	liveAuth
	modState
}

// serveLiveState takes how the agent stands as it changes.
func (d *Daemon) serveLiveState(w http.ResponseWriter, r *http.Request) {
	req, s, ok := liveRequest[liveStateReq](d, w, r, liveRequestLimit, "the agent's state")
	if !ok {
		return
	}
	d.noteModState(s, req.modState)
	w.WriteHeader(http.StatusNoContent)
}

// noteModState follows what s's mod says of the agent. Its turns' ends are
// the Stop hook's to tell of, which knows a turn finished; the mod's word
// counts for a turn cut short, and for one that began with no prompt heard
// at its start, as a prompt queued during the turn before does.
func (d *Daemon) noteModState(s *session.Session, st modState) {
	news := d.mods.note(s.ID(), st)
	if st.Mode != "" {
		// Again with each poll: a mod back after it was gone tells of no
		// news, but the session forgot.
		s.ReportMode(st.Mode, st.ModeAt*int64(time.Microsecond))
	}
	if news.Mode != "" {
		d.live.notifyChanged(s.ID())
	}
	seq := news.TurnAt * int64(time.Microsecond)
	switch news.Turn {
	case turnRunning:
		s.ReportToolStatus(protocol.AgentWorking, seq)
	case turnAborted:
		d.turns.end(s.ID(), seq)
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

// modSetter sets the controls of s's agent through its mod, nil while none
// is connected.
func (d *Daemon) modSetter(ctx context.Context, s *session.Session) session.Setter {
	if !d.mods.connected(s.ID()) {
		return nil
	}
	return func(setting session.Setting, value string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, modSetTimeout)
		defer cancel()
		reply, err := d.mods.ask(ctx, s.ID(), modRequest{Kind: modSet, Setting: setting, Value: value})
		switch {
		case errors.Is(err, errModUnavailable), err == nil && reply.Type:
			return "", session.ErrTypeSetting
		case err != nil:
			// It may be set yet: typed as well, it would be set twice.
			return "", fmt.Errorf("the agent did not say whether it set %s to %s: %w", setting, value, err)
		case reply.Reason != "":
			return "", fmt.Errorf("%s was not set to %s: %s", setting, value, reply.Reason)
		}
		return strings.TrimSpace(reply.Text), nil
	}
}

// liveCommands are the slash commands s's agent takes now as its mod lists
// them, those of its plugins and MCP servers too, ok false when none says.
// What the mod does not tell of one, the arguments it takes and whether it
// is the user's or the project's, is as known has it.
func (d *Daemon) liveCommands(ctx context.Context, s *session.Session, known []agent.Command) (list []agent.Command, ok bool) {
	if !d.mods.connected(s.ID()) {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, modCommandsTimeout)
	defer cancel()
	reply, err := d.mods.ask(ctx, s.ID(), modRequest{Kind: modCommands})
	if err != nil || len(reply.Commands) == 0 {
		d.log.Debug("commands: the mod did not list them", "session", s.ID(), "err", err, "reason", reply.Reason)
		return nil, false
	}
	byName := make(map[string]agent.Command, len(known))
	for _, c := range known {
		byName[c.Name] = c
	}
	for _, c := range reply.Commands {
		if c.Name == "" || strings.HasPrefix(c.Name, "_") { // Claude Code's internal ones
			continue
		}
		was := byName[c.Name]
		cmd := agent.Command{Name: c.Name, Description: cmp.Or(c.Description, was.Description), Args: was.Args}
		switch c.Source {
		case "builtin":
		case "plugin":
			cmd.Source = cmp.Or(c.Plugin, was.Source, c.Source)
		default:
			cmd.Source = cmp.Or(was.Source, c.Source)
		}
		list = append(list, cmd)
	}
	return list, len(list) > 0
}
