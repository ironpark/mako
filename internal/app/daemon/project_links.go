package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
	"github.com/ironpark/mako/pkg/fsutil"
)

// An agent writes to those of its own project, and to its lead and its team.
// To write to one of another project it needs the user: its message is held,
// and a card on its session asks. The user allows the session to write to that
// project, or every agent of the two projects to write to each other, which
// the workspace keeps (WorkspaceState.agent_links) and every node of the user's
// goes by. Either lets the other project's agents answer. A message to another
// node says it was allowed, and that node keeps the permission too
// (takeRelayedLink). It lets no agent read, watch or stop one of another
// project: reachable and readable have no part in it.
//
// To start an agent in another project is asked for in the same way, and allowed
// apart from messages: once, for the session, or for every agent of its project,
// and one way only. What it starts is of its team, as any it starts.

// messageHeld is the state of a message that waits for the user to allow it.
const messageHeld = "pending_approval"

// linkAllowAlways is the option of a card that allows the two projects for good.
const linkAllowAlways = "always"

// linkAllowOnce and linkAllowSession are the options of a start's card that
// allow the one, or the session more of them. Allowed by none it is refused: a
// front-end that does not know the card, and shows the user nothing of what it
// says, allows that way. For messages the session is the least there is, and
// what plain allowing means.
const (
	linkAllowOnce    = "once"
	linkAllowSession = "session"
)

// maxHeldStarts is how many starts of a session wait on the user at a time.
const maxHeldStarts = 8

// maxHeldMessages is how many messages one card holds.
const maxHeldMessages = 16

// maxHeldBytes is how much the messages of one card are together. The card, which
// every front-end is sent, shows them whole.
const maxHeldBytes = 64 << 10

var (
	errLinkAsksFull  = fmt.Errorf("the user has yet to answer whether you may write to that project, and no more than %d messages of %d KiB together wait on it; nothing was sent", maxHeldMessages, maxHeldBytes>>10)
	errStartAsksFull = fmt.Errorf("the user has yet to answer %d other starts you asked for, or their tasks are more than %d KiB together; nothing was started", maxHeldStarts, maxHeldBytes>>10)
	errLinkAskGone   = errors.New("that request was answered, or changed since it was shown")
)

// linkGrant lets the agent of a session, while it is in Project, write to
// those of Other, and them to it; or, with Start, start agents in Other.
type linkGrant struct {
	Start   bool   `json:"start,omitempty"`
	Session string `json:"session"`
	Project string `json:"project"`
	Other   string `json:"other"`
	// Removed is when the pair was last taken back, as the workspace had it
	// when the user allowed this. A later one, from any node, ends the grant
	// too. The two are compared and no time of the grant's own, as the clocks
	// of two nodes do not tell which of them the user was on first.
	Removed crdt.HLC `json:"removed,omitzero"`
	// Node is the session's when that is another, which told of the grant with
	// a message (takeRelayedLink).
	Node string `json:"node,omitempty"`
}

// maxRelayedGrants is how many grants of other nodes' sessions are kept, those
// last used: nothing tells when such a session is deleted.
const maxRelayedGrants = 256

// key is the entry of the workspace that allows what g does for good.
func (g linkGrant) key() string { return pairKey(g.Start, g.Project, g.Other) }

func pairKey(start bool, project, other string) string {
	if start {
		return workspace.StartLink(project, other)
	}
	return workspace.MessageLink(project, other)
}

// linkAsk is a request of a session to write to a project, or
// to start an agent there. Its card is shown
// while the session runs, and the request stands until the user answers it or
// the session is deleted. Allowed, it stays until all it holds is done, for the
// next daemon to go on with.
type linkAsk struct {
	ID        string        `json:"id"`
	Session   string        `json:"session"`
	Project   string        `json:"project"`
	Other     string        `json:"other"`
	OtherName string        `json:"other_name"`
	Since     time.Time     `json:"since"`
	Messages  []heldMessage `json:"messages,omitempty"`
	Start     *heldStart    `json:"start,omitempty"`

	Allowed bool `json:"allowed,omitempty"`
	// Removed is linkGrant.Removed for what is held, as the user allowed it.
	Removed crdt.HLC `json:"removed,omitzero"`
	Sent    int      `json:"sent,omitempty"`   // how many of Messages went, and are gone from it
	Failed  []string `json:"failed,omitempty"` // those that could not, and why
}

// of reports whether a asks the user what b does, both to write.
func (a linkAsk) of(b linkAsk) bool {
	return !a.Allowed && a.Start == nil && a.Session == b.Session && a.Project == b.Project && a.Other == b.Other
}

func (a linkAsk) key() string { return pairKey(a.Start != nil, a.Project, a.Other) }

// heldStart is the start a card asks for: as the agent asked, and as the user
// was told of it.
type heldStart struct {
	Args   spawnAgentArgs `json:"args"`
	Launch spawnLaunch    `json:"launch"`
	// Begun says that it was being started: a daemon that ends amid it leaves
	// the next not knowing whether it was, and a second is worse than none.
	Begun bool `json:"begun,omitempty"`
}

type heldMessage struct {
	To   string `json:"to"`
	Name string `json:"name,omitempty"`
	Node string `json:"node,omitempty"` // the recipient's, when it is another
	Text string `json:"text"`
}

// agentLinks holds what the user allowed single sessions, and what they are
// asked, on disk: a daemon started again asks again.
type agentLinks struct {
	// asking is held while a request and the card of it on its session change,
	// so that the two say the same. It is locked before mu.
	asking sync.Mutex

	mu   sync.Mutex
	path string
	data linksFile
	// settled are the pairs settleLinks last went by.
	settled map[string]*protocol.ElementMeta

	// work does what was held and is allowed, none once closing is set, and
	// passing are the requests it is at; rerun queues one follow-up pass if a
	// wake-up arrives while a pass is finishing (e.g., errStartAsleep unwind).
	work    sync.WaitGroup
	closing bool
	passing map[string]bool
	rerun   map[string]bool
}

// pass runs fn on the allowed request id as it is now, beside what called it:
// unless the daemon is closing. If id is already running, a single rerun is
// queued so a concurrent wake-up is never dropped.
func (l *agentLinks) pass(id string, fn func(linkAsk)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.IndexFunc(l.data.Asks, func(a linkAsk) bool { return a.ID == id && a.Allowed })
	if l.closing || i < 0 {
		return
	}
	if l.passing[id] {
		if l.rerun == nil {
			l.rerun = map[string]bool{}
		}
		l.rerun[id] = true
		return
	}
	if l.passing == nil {
		l.passing = map[string]bool{}
	}
	l.passing[id] = true
	ask := l.data.Asks[i]
	l.work.Go(func() {
		for {
			fn(ask)
			l.mu.Lock()
			again := l.rerun[id]
			delete(l.rerun, id)
			if !again || l.closing {
				delete(l.passing, id)
				l.mu.Unlock()
				return
			}
			j := slices.IndexFunc(l.data.Asks, func(a linkAsk) bool { return a.ID == id && a.Allowed })
			if j < 0 {
				delete(l.passing, id)
				l.mu.Unlock()
				return
			}
			ask = l.data.Asks[j]
			l.mu.Unlock()
		}
	})
}

// closeAndWait starts no more, and waits for what runs.
func (l *agentLinks) closeAndWait() {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	l.work.Wait()
}

type linksFile struct {
	Grants []linkGrant `json:"grants,omitempty"`
	Asks   []linkAsk   `json:"asks,omitempty"`
}

func (l *agentLinks) load(dir string) (aside string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.path = filepath.Join(dir, "agent-links.json")
	return loadKept(l.path, func(data []byte) error {
		var kept linksFile
		if err := json.Unmarshal(data, &kept); err != nil {
			return err
		}
		kept.Asks = slices.DeleteFunc(kept.Asks, func(a linkAsk) bool {
			return a.ID == "" || a.Session == "" || len(a.Messages) == 0 && a.Start == nil && !a.Allowed
		})
		// Revision-116 local starts could carry an explicit local Args.Node with
		// empty Launch.Node; normalize them as local so awaitStart does not wait
		// for a mesh route to this node after upgrade.
		for i := range kept.Asks {
			if s := kept.Asks[i].Start; s != nil && s.Launch.Node == "" && s.Args.Node != "" {
				cp := *s
				cp.Args.Node = ""
				kept.Asks[i].Start = &cp
			}
		}
		l.data = kept
		return nil
	})
}

// change replaces what is held with what fn makes of it, once it is on disk.
// fn is given slices of its own.
func (l *agentLinks) change(fn func(*linksFile) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := linksFile{Grants: slices.Clone(l.data.Grants), Asks: slices.Clone(l.data.Asks)}
	if err := fn(&next); err != nil {
		return err
	}
	if l.path != "" {
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if len(next.Grants)+len(next.Asks) == 0 {
			if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if err := fsutil.Write(l.path, data); err != nil {
			return err
		}
	}
	l.data = next
	return nil
}

func (l *agentLinks) get() linksFile {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data
}

// sessionOf is the session the card id asks of, and whether there is one.
func (l *agentLinks) sessionOf(id string) (string, bool) {
	ask, ok := l.ask(id)
	return ask.Session, ok
}

// ask is the request the card id shows.
func (l *agentLinks) ask(id string) (linkAsk, bool) {
	for _, ask := range l.get().Asks {
		if ask.ID == id && !ask.Allowed {
			return ask, true
		}
	}
	return linkAsk{}, false
}

func (l *agentLinks) owns(id string) bool {
	_, ok := l.sessionOf(id)
	return ok
}

// update replaces the request id by what fn makes of it, and drops it when fn
// reports false. It reports whether there was one.
func (l *agentLinks) update(id string, fn func(*linkAsk) bool) (found bool, err error) {
	err = l.change(func(f *linksFile) error {
		i := slices.IndexFunc(f.Asks, func(a linkAsk) bool { return a.ID == id })
		if found = i >= 0; !found {
			return nil
		}
		if !fn(&f.Asks[i]) {
			f.Asks = slices.Delete(f.Asks, i, i+1)
		}
		return nil
	})
	return found, err
}

// forget drops what is held of session id, deleted.
func (l *agentLinks) forget(id string) {
	l.asking.Lock()
	defer l.asking.Unlock()
	held := l.get()
	if !slices.ContainsFunc(held.Grants, func(g linkGrant) bool { return g.Session == id }) &&
		!slices.ContainsFunc(held.Asks, func(a linkAsk) bool { return a.Session == id }) {
		return
	}
	// One that could not be written down is of a session that is no more.
	_ = l.change(func(f *linksFile) error {
		f.Grants = slices.DeleteFunc(f.Grants, func(g linkGrant) bool { return g.Session == id })
		f.Asks = slices.DeleteFunc(f.Asks, func(a linkAsk) bool { return a.Session == id })
		return nil
	})
}

// folderKeyPrefix starts the key of a folder no project holds, before its node
// and path.
const folderKeyPrefix = "folder:"

// linkKey names the project of scope as a permission does, the same on every
// node: a folder no project holds is this node's. What is such a name already,
// as another node's project is known by, stays.
func (d *Daemon) linkKey(scope string) string {
	if shared(scope) || strings.HasPrefix(scope, folderKeyPrefix) {
		return scope
	}
	return folderKeyPrefix + d.config().NodeID + ":" + scope
}

// linkKeyOf is the linkKey of the project of info, a session of this node or,
// as its daemon says, of another.
func (d *Daemon) linkKeyOf(info *protocol.SessionInfo) string {
	if d.elsewhere(info) {
		return info.GetAgentProject().GetKey()
	}
	return d.linkKey(d.projectScope(info))
}

// elsewhere reports whether the session of info is another node's.
func (d *Daemon) elsewhere(info *protocol.SessionInfo) bool {
	return info.GetNodeId() != "" && info.GetNodeId() != d.config().NodeID
}

// mayMessage reports whether the agent of session from, in scope, may write to
// the one of info: it reaches it, or the user allowed it.
func (d *Daemon) mayMessage(scope, from string, info *protocol.SessionInfo) bool {
	if d.elsewhere(info) {
		if d.remoteAgent(scope, info.GetId()) != nil || d.isLeadOf(from, info.GetId()) || d.isLeadOf(info.GetId(), from) {
			return true
		}
	} else if d.reachable(scope, from, info) {
		return true
	}
	if d.holdsSession(from) && d.sandboxed(from) {
		return false // one of another node, its own daemon kept from asking
	}
	return isAgent(info) && d.linked(from, d.linkKey(scope), info.GetId(), d.linkKeyOf(info))
}

// linked reports whether the user allows the agents of sessions from and to,
// in those projects, to write to each other.
func (d *Daemon) linked(from, fromProject, to, toProject string) bool {
	return linkedBy(d.workspace.get(false).GetState(), d.links.get().Grants, from, fromProject, to, toProject)
}

// linkedBy is linked by the workspace st and grants.
func linkedBy(st *protocol.WorkspaceState, grants []linkGrant, from, fromProject, to, toProject string) bool {
	return workspace.MayMessage(st, fromProject, toProject) || slices.ContainsFunc(grants, func(g linkGrant) bool {
		return !g.Start && (g.Session == from && g.Project == fromProject && g.Other == toProject ||
			g.Session == to && g.Project == toProject && g.Other == fromProject) && grantHolds(st, g)
	})
}

// passage is what is known of a message on its way beside the permissions kept
// here. The zero one is that of a message just written, which goes by those.
type passage struct {
	project string     // the one the user let it into, by its linkKey
	grant   *linkGrant // what another node says the user allowed, kept once the message is
	hold    string     // agentMessage.Hold
}

var (
	errUnshared       = errors.New("this node does not share its workspace, by which it would hear of a permission taken back, and takes nothing from other projects of other nodes")
	errRecipientMoved = errors.New("it moved to another project since the user was asked")
	errUnheard        = errors.New("its node cannot be reached, or no longer tells other nodes of it")
)

// into says why the message does not go into project, nil when it does.
func (p passage) into(project string) error {
	if p.project != "" && project != p.project {
		return errRecipientMoved
	}
	return nil
}

// unheard is what the sender is told of a recipient no node tells of. That
// there is or was one it learns only of what it was let write to.
func (p passage) unheard() error {
	if p.project != "" {
		return errUnheard
	}
	return errNotInProject
}

// admits says why a message of the agent of session from, in scope, does not go
// to the one of info, a session of this node: nil when it does.
func (d *Daemon) admits(by passage, scope, from string, info *protocol.SessionInfo) error {
	if err := by.into(d.linkKeyOf(info)); err != nil {
		return err
	}
	if d.mayMessage(scope, from, info) || by.grant != nil && isAgent(info) && grantHolds(d.workspace.get(false).GetState(), *by.grant) {
		return nil
	}
	return errNotInProject
}

// takeRelayedLink takes the word of the sender's node that the user lets the
// sender of req write to the recipient's project, unless the pair was taken
// back since as far as that node knew. It returns the permission to keep once
// the message is here, so that the recipient's project can answer, and nil when
// one kept lets it already. The node is believed as it is about messages within
// a project.
func (d *Daemon) takeRelayedLink(req *protocol.RelayAgentMessage) (*linkGrant, error) {
	if !d.syncsWorkspace() {
		return nil, errUnshared
	}
	sender := d.meshAgent(req.GetFromSessionId())
	if sender == nil || sender.GetAgentProject().GetKey() != req.GetScope() {
		return nil, errors.New("the sender is not an agent of the project it says")
	}
	info, ok := d.storeSessions().Info(req.GetToSessionId(), nil)
	if !ok || req.GetToProject() == req.GetScope() || !d.takesOthersMessages(info) {
		return nil, errNotInProject
	}
	if d.linkKeyOf(info) != req.GetToProject() {
		return nil, errRecipientMoved
	}
	if d.isLeadOf(sender.GetId(), info.GetId()) || d.isLeadOf(info.GetId(), sender.GetId()) {
		return nil, nil // of one team
	}
	key, seen := workspace.MessageLink(req.GetScope(), req.GetToProject()), crdtwire.ToHLC(req.GetSeenRemoval())
	removed := removedAt(d.workspace.get(false).GetState(), key)
	if removed.After(seen, key) {
		return nil, errors.New("the user no longer allows messages between the two projects")
	}
	if seen != removed {
		// The user allowed this after a removal this node has yet to hear of.
		// Taken in now, it ends what came before it and not this, and one made
		// here from now on is later. One stamped too far ahead is left out.
		d.mergeWorkspace(sender.GetNodeId(), &protocol.Workspace{State: &protocol.WorkspaceState{
			AgentLinks: map[string]*protocol.ElementMeta{key: {RemovedAt: req.GetSeenRemoval()}},
		}})
	}
	grant := linkGrant{
		Session: sender.GetId(), Node: sender.GetNodeId(), Project: req.GetScope(), Other: req.GetToProject(),
		Removed: removedAt(d.workspace.get(false).GetState(), key),
	}
	// What lets it already may be less, as what the user allowed the recipient
	// alone, and is not widened.
	if !slices.ContainsFunc(d.links.get().Grants, grant.same) && d.linked(sender.GetId(), req.GetScope(), info.GetId(), req.GetToProject()) {
		return nil, nil
	}
	return &grant, nil
}

// same reports whether g and b are of one session and the same projects.
func (g linkGrant) same(b linkGrant) bool {
	return g.Session == b.Session && g.Start == b.Start && g.Project == b.Project && g.Other == b.Other
}

// keepRelayed keeps g, of another node's session, as the one last used.
func (l *agentLinks) keepRelayed(g linkGrant) error {
	if held := l.get().Grants; len(held) > 0 && held[len(held)-1] == g {
		return nil
	}
	return l.change(func(f *linksFile) error {
		f.grantRelayed(g)
		return nil
	})
}

// grant adds g, in place of an earlier one of the same session and projects.
func (f *linksFile) grant(g linkGrant) {
	f.Grants = append(slices.DeleteFunc(f.Grants, g.same), g)
}

// grantRelayed is grant for a session of another node, keeping the
// maxRelayedGrants of those last used.
func (f *linksFile) grantRelayed(g linkGrant) {
	f.grant(g)
	extra := -maxRelayedGrants
	for _, g := range f.Grants {
		if g.Node != "" {
			extra++
		}
	}
	f.Grants = slices.DeleteFunc(f.Grants, func(g linkGrant) bool {
		if g.Node == "" || extra <= 0 {
			return false
		}
		extra--
		return true
	})
}

// grantHolds reports whether the pair of g was not taken back since.
func grantHolds(st *protocol.WorkspaceState, g linkGrant) bool {
	key := g.key()
	return !removedAt(st, key).After(g.Removed, key)
}

// removedAt is when the entry key of agent_links was last taken back, zero for
// never.
func removedAt(st *protocol.WorkspaceState, key string) crdt.HLC {
	return crdtwire.ToHLC(st.GetAgentLinks()[key].GetRemovedAt())
}

// mayStart reports whether the user allows the agent of session from, in
// fromProject, to start agents in toProject.
func (d *Daemon) mayStart(from, fromProject, toProject string) bool {
	st := d.workspace.get(false).GetState()
	return workspace.HasLink(st, workspace.StartLink(fromProject, toProject)) ||
		slices.ContainsFunc(d.links.get().Grants, func(g linkGrant) bool {
			return g.Start && g.Session == from && g.Project == fromProject && g.Other == toProject && grantHolds(st, g)
		})
}

// onlyUnlinks leaves of a front-end's edit only the pairs it takes back: what
// adds one is the user's answer to a card.
func onlyUnlinks(delta *protocol.WorkspaceState) {
	for key, e := range delta.GetAgentLinks() {
		if e.GetRemovedAt() == nil || !workspace.IsLink(key) {
			delete(delta.AgentLinks, key)
			continue
		}
		delta.AgentLinks[key] = &protocol.ElementMeta{RemovedAt: e.GetRemovedAt()}
	}
}

// askToMessage holds text, from peer's agent to the one of info in another
// project, and asks the user. A session asks once of a project: what it sends
// there meanwhile joins the card.
func (d *Daemon) askToMessage(peer *agentPeer, info *protocol.SessionInfo, text string) (agentMessage, error) {
	if d.sandboxed(peer.id) {
		return agentMessage{}, errSandboxReach // not even to one in a sandbox as tight
	}
	if !d.takesOthersMessages(info) {
		return agentMessage{}, errNotInProject
	}
	s := peer.session
	held := heldMessage{To: info.GetId(), Name: d.nameToOthers(info), Text: text}
	if d.elsewhere(info) {
		held.Node = d.nodeName(info.GetNodeId())
	}
	ask := linkAsk{
		ID: approvalID(), Session: peer.id, Since: time.Now().UTC(),
		Project: d.linkKey(d.projectScope(s.Info())), Other: d.linkKeyOf(info), OtherName: d.projectNameOf(info),
		Messages: []heldMessage{held},
	}
	d.links.asking.Lock()
	defer d.links.asking.Unlock()
	replaced := ""
	err := d.links.change(func(f *linksFile) error {
		i := slices.IndexFunc(f.Asks, ask.of)
		if i < 0 {
			f.Asks = append(f.Asks, ask)
			return nil
		}
		was := f.Asks[i]
		replaced, ask.Since, ask.Messages = was.ID, was.Since, append(slices.Clone(was.Messages), ask.Messages...)
		size := 0
		for _, msg := range ask.Messages {
			size += len(msg.Text)
		}
		if len(ask.Messages) > maxHeldMessages || size > maxHeldBytes {
			return errLinkAsksFull
		}
		f.Asks[i] = ask
		return nil
	})
	if err != nil {
		return agentMessage{}, err
	}
	card := d.linkCard(s.Info(), ask)
	if replaced == "" || !s.ReplaceDetachedApproval(replaced, card) {
		if _, err := s.HoldDetachedApproval(card); err != nil {
			_, dropped := d.links.update(ask.ID, func(*linkAsk) bool { return false })
			return agentMessage{}, errors.Join(fmt.Errorf("nothing was sent: %w", err), dropped)
		}
	}
	return agentMessage{From: peer.id, To: info.GetId(), Text: text, Created: time.Now().UTC(), State: messageHeld, ApprovalID: ask.ID}, nil
}

// askToStart holds the start plan is of, in another project, which the user
// knows as project, and asks them. It reports whether it did: not when they
// allowed it meanwhile.
func (d *Daemon) askToStart(peer *agentPeer, own string, plan spawnPlan, project string) (held agentSummary, asked bool, err error) {
	info := peer.session.Info()
	if d.linkKey(d.projectScope(info)) != own {
		return agentSummary{}, false, errors.New("you moved to another project since")
	}
	ask := linkAsk{
		ID: approvalID(), Session: peer.id, Since: time.Now().UTC(),
		Project: own, Other: d.linkKey(plan.scope), OtherName: project,
		Start: &heldStart{Args: plan.in, Launch: plan.launch},
	}
	d.links.asking.Lock()
	defer d.links.asking.Unlock()
	if d.mayStart(ask.Session, ask.Project, ask.Other) {
		return agentSummary{}, false, nil // another card was answered, and this one would stay
	}
	err = d.links.change(func(f *linksFile) error {
		waiting, size := 0, len(plan.in.Prompt)
		for _, a := range f.Asks {
			if a.Start != nil && !a.Allowed && a.Session == ask.Session {
				waiting++
				size += len(a.Start.Args.Prompt)
			}
		}
		if waiting >= maxHeldStarts || size > maxHeldBytes {
			return errStartAsksFull
		}
		f.Asks = append(f.Asks, ask)
		return nil
	})
	if err != nil {
		return agentSummary{}, false, err
	}
	if _, err := peer.session.HoldDetachedApproval(d.linkCard(info, ask)); err != nil {
		_, dropped := d.links.update(ask.ID, func(*linkAsk) bool { return false })
		return agentSummary{}, false, errors.Join(fmt.Errorf("nothing was started: %w", err), dropped)
	}
	return agentSummary{
		Agent: plan.in.Agent, Profile: plan.in.Profile, Name: plan.in.Name, ParentID: peer.id, State: messageHeld, ApprovalID: ask.ID,
		Hint: "Nothing is started yet: the user is asked whether you may start an agent in project " + ask.OtherName + ". Continue other work or end your turn; Mako tells you what became of it. Do not ask for it again meanwhile.",
	}, true, nil
}

// takesOthersMessages reports whether the agent of info takes messages, and
// agents of other projects may know of it.
func (d *Daemon) takesOthersMessages(info *protocol.SessionInfo) bool {
	if d.elsewhere(info) {
		return isAgent(info) && info.GetAgentMessaging() && info.GetAgentProject().GetKey() != ""
	}
	return isAgent(info) && !d.isLocalSSHSession(info.GetId()) && d.canReceiveAgentMessage(info)
}

// projectNameOf is what the user knows the project of info by, a session of
// this node or another.
func (d *Daemon) projectNameOf(info *protocol.SessionInfo) string {
	if d.elsewhere(info) {
		return protocol.SanitizeTitleLine(info.GetAgentProject().GetName())
	}
	return d.projectName(info)
}

// nameToOthers is the name of info's session as agents of other projects are
// told it: the one the user gave, "" for none.
func (d *Daemon) nameToOthers(info *protocol.SessionInfo) string {
	if !d.elsewhere(info) {
		return d.givenName(info.GetId())
	}
	if info.GetAgentProject().GetNamed() {
		return protocol.SanitizeTitleLine(info.GetName())
	}
	return ""
}

// givenName is the name the user gave session id, "" for none.
func (d *Daemon) givenName(id string) string {
	if rec, ok := d.storeSessions().Get(id); ok && rec.Meta.UserNamed {
		return protocol.SanitizeTitleLine(rec.Meta.Name)
	}
	return ""
}

// linkCardInput is what the card of a linkAsk says.
type linkCardInput struct {
	Project  string        `json:"project"`
	From     string        `json:"from_project"`
	Messages []heldMessage `json:"messages"`
}

// startCardInput is what the card of a linkAsk for a start says.
type startCardInput struct {
	Project string `json:"project"`
	From    string `json:"from_project"`
	spawnLaunch
	Name string `json:"name,omitempty"`
	Task string `json:"task"`
}

func (d *Daemon) linkCard(sender *protocol.SessionInfo, ask linkAsk) *protocol.Approval {
	if ask.Start != nil {
		// With the node in the project's name, a front-end from before there
		// was one says it too.
		project := ask.OtherName
		if node := ask.Start.Launch.Node; node != "" {
			project += " (" + node + ")"
		}
		in := startCardInput{
			Project: project, From: d.projectName(sender), spawnLaunch: ask.Start.Launch,
			Name: ask.Start.Args.Name, Task: ask.Start.Args.Prompt,
		}
		in.Command = "" // a digest, of no use to anyone
		input, _ := json.Marshal(in)
		return &protocol.Approval{
			Id: ask.ID, Tool: "spawn_agent", Kind: protocol.ToolProjectStart, Detail: project, Input: string(input),
			// No options: a front-end that does not know the card would offer
			// them, and show nothing of what they allow.
			Since: timestamppb.New(ask.Since),
		}
	}
	input, _ := json.Marshal(linkCardInput{Project: ask.OtherName, From: d.projectName(sender), Messages: ask.Messages})
	return &protocol.Approval{
		Id: ask.ID, Tool: "send_message", Kind: protocol.ToolProjectMessage, Detail: ask.OtherName, Input: string(input),
		Since: timestamppb.New(ask.Since), Options: []*protocol.ApprovalOption{{Id: linkAllowAlways}},
	}
}

// showLinkAsks shows s, as it starts, the cards of what it asked before. What
// was allowed since is done once it has started (passAllowed), or by
// resumeLinks for one that this daemon takes over.
func (d *Daemon) showLinkAsks(s *session.Session) {
	d.links.asking.Lock()
	defer d.links.asking.Unlock()
	for _, ask := range d.links.get().Asks {
		if ask.Session != s.ID() || ask.Allowed {
			continue
		}
		card := d.linkCard(s.Info(), ask)
		if s.ReplaceDetachedApproval(ask.ID, card) {
			continue
		}
		if _, err := s.HoldDetachedApproval(card); err != nil {
			d.log.Warn("agent links: the user is not asked", "session", s.ID(), "err", err)
		}
	}
}

// resumeLinks goes on with what the daemon before this one left: it does what
// the user had allowed, goes by the pairs taken back since, and drops what is of
// a session no longer kept.
func (d *Daemon) resumeLinks() {
	for _, ask := range d.links.get().Asks {
		switch {
		case !d.storeSessions().HasRecord(ask.Session):
			d.links.forget(ask.Session)
		case ask.Allowed:
			d.passHeld(ask)
		}
	}
	d.passAllowed()
	d.settleLinks()
}

// answerLinkAsk settles the card r answers, of s. The user allows what it asks for,
// the session more of it, or by linkAllowAlways the two projects, or declines,
// with their reason.
func (d *Daemon) answerLinkAsk(s *session.Session, r *protocol.AnswerApproval) error {
	allow := r.GetDecision() == protocol.DecisionAllow
	if !allow && r.GetDecision() != protocol.DecisionDeny {
		return errors.New("what an agent does in another project is allowed or declined in Mako")
	}
	option := ""
	if allow {
		option = r.GetOption()
	}
	ask, err := d.settleLinkAsk(s, r.GetApprovalId(), allow, option)
	if err != nil {
		return err
	}
	if !allow {
		text := "The user declined your messages to project " + ask.OtherName + "; they were not delivered. Do not send them another way."
		if ask.Start != nil {
			text = "The user declined your start of an agent in project " + ask.OtherName + "; none was started. Do not start one another way."
		}
		if reason := strings.TrimSpace(r.GetMessage()); reason != "" {
			text += "\nThe user says: " + reason
		}
		d.noteLinkAsk(ask, "", text)
		return nil
	}
	d.passHeld(ask)
	switch option {
	case linkAllowAlways:
		d.workspaceChanged()
	case linkAllowSession: // and the other starts it waits for there
		d.passAllowed()
	}
	return nil
}

// settleLinkAsk keeps the user's answer to the card id of s, and takes the card
// away.
func (d *Daemon) settleLinkAsk(s *session.Session, id string, allow bool, option string) (linkAsk, error) {
	d.links.asking.Lock()
	defer d.links.asking.Unlock()
	ask, ok := d.links.ask(id)
	if !ok || ask.Session != s.ID() {
		return linkAsk{}, errLinkAskGone
	}
	if allow && option == "" && ask.Start != nil {
		return linkAsk{}, errors.New("this Mako is too old to show what would be started; update it, or answer in another")
	}
	if allow && !ask.offers(option) {
		return linkAsk{}, fmt.Errorf("no such option %q", option)
	}
	if allow {
		info, ok := d.storeSessions().Info(ask.Session, nil)
		if !ok || d.linkKeyOf(info) != ask.Project {
			return linkAsk{}, errors.New("the session moved to another project since; ask again")
		}
		if ask.Start != nil && d.sandboxed(ask.Session) {
			return linkAsk{}, errSandboxProject
		}
	}
	ask, err := d.keepLinkAnswer(ask, allow, option)
	if err != nil {
		return linkAsk{}, err
	}
	s.ClearDetachedApproval(id)
	return ask, nil
}

// keepLinkAnswer keeps the user's answer to ask, and what it allows. links.asking
// is held.
func (d *Daemon) keepLinkAnswer(ask linkAsk, allow bool, option string) (linkAsk, error) {
	if allow && option == linkAllowAlways {
		// The pair first: kept without the answer it is what the user wants
		// still, and does what is held (allowHeld), while the other way round
		// one would be done that was refused.
		if _, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
			ask.key(): {AddedAt: &protocol.HLC{Logical: 1}},
		}}); err != nil {
			return linkAsk{}, err // and asked still
		}
	}
	ask.Allowed, ask.Removed = allow, removedAt(d.workspace.get(false).GetState(), ask.key())
	// The answer and what it allows the session are kept together: of a card
	// that stays, nothing is allowed.
	if err := d.links.change(func(f *linksFile) error {
		i := slices.IndexFunc(f.Asks, func(a linkAsk) bool { return a.ID == ask.ID })
		if i < 0 {
			return errLinkAskGone // its session was deleted
		}
		if !allow {
			f.Asks = slices.Delete(f.Asks, i, i+1)
			return nil
		}
		f.Asks[i] = ask
		if option == linkAllowSession || option == "" {
			f.grant(linkGrant{Start: ask.Start != nil, Session: ask.Session, Project: ask.Project, Other: ask.Other, Removed: ask.Removed})
		}
		return nil
	}); err != nil {
		return linkAsk{}, err
	}
	return ask, nil
}

// offers reports whether the card of a may be allowed by option, "" for none.
func (a linkAsk) offers(option string) bool {
	if a.Start != nil {
		return option == linkAllowOnce || option == linkAllowSession || option == linkAllowAlways
	}
	return option == "" || option == linkAllowAlways
}

// passHeld does what ask held, now allowed, and tells the agent what became
// of it. Waking a recipient or starting an agent takes a while, and the user's answer does
// not wait for it. What a daemon that ends does not get to stays for the next.
func (d *Daemon) passHeld(ask linkAsk) {
	ctx := cmp.Or[context.Context](d.ctx, context.Background())
	d.links.pass(ask.ID, func(ask linkAsk) {
		if ask.Start != nil {
			d.passStart(ctx, ask)
			return
		}
		// One wait for all of them: a node away is away for each.
		heard, cancel := context.WithTimeout(ctx, meshAgentWait)
		defer cancel()
		for _, msg := range ask.Messages {
			err := d.passMessage(ctx, heard, ask, msg)
			if ctx.Err() != nil {
				return
			}
			// The message is on disk before the request lets go of it.
			if err == nil {
				err = d.projectAgents.messages.flush()
			}
			found, kept := d.links.update(ask.ID, func(a *linkAsk) bool {
				a.Messages = a.Messages[1:]
				if err != nil {
					a.Failed = append(slices.Clone(a.Failed), fmt.Sprintf("to %s: %v", msg.To, err))
				} else {
					a.Sent++
				}
				ask.Sent, ask.Failed = a.Sent, a.Failed
				return true
			})
			if kept != nil {
				d.log.Warn("agent links not saved", "err", kept)
			}
			if !found {
				return // its session was deleted
			}
		}
		text := "The user allowed your messages to project " + ask.OtherName + ", and they were sent."
		if n := len(ask.Failed); n > 0 {
			text = fmt.Sprintf("The user allowed your messages to project %s, but %d of %d were not sent:\n%s", ask.OtherName, n, n+ask.Sent, strings.Join(ask.Failed, "\n"))
		}
		d.noteLinkAsk(ask, "", text)
		if _, err := d.links.update(ask.ID, func(*linkAsk) bool { return false }); err != nil {
			d.log.Warn("agent links not saved", "err", err)
		}
	})
}

// passMessage sends msg, the next of ask, if both its ends are in the projects
// the user was asked about. It waits for the recipient's node until heard is done.
func (d *Daemon) passMessage(ctx, heard context.Context, ask linkAsk, msg heldMessage) error {
	info, ok := d.storeSessions().Info(ask.Session, nil)
	if !ok || d.linkKey(d.projectScope(info)) != ask.Project {
		return errors.New("you moved to another project since")
	}
	if err := d.sandboxReach(ask.Session, msg.To, true); err != nil {
		return err
	}
	if msg.Node != "" {
		await(heard, func() bool { return d.meshAgent(msg.To) != nil })
	}
	_, err := d.deliverAgentMessage(ctx, d.projectScope(info), ask.Session, msg.To, msg.Text, passage{
		project: ask.Other, hold: fmt.Sprintf("%s/%d", ask.ID, ask.Sent+len(ask.Failed)),
	})
	return err
}

// meshAgentWait is how long the messages of a card the user allowed wait for the
// nodes of their recipients, which a daemon just started has yet to hear from.
const meshAgentWait = time.Minute

// await returns once ready reports true, or ctx is done.
func await(ctx context.Context, ready func() bool) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// passStart is passHeld for a start. It is tried once.
func (d *Daemon) passStart(ctx context.Context, ask linkAsk) {
	if ctx.Err() != nil {
		return
	}
	about, text := "", "The user allowed you to start an agent in project "+ask.OtherName+", but Mako ended as it was starting. See with list_agents whether it was, and ask again if not."
	if !ask.Start.Begun {
		// Waited for first: what the daemon ends amid is tried by the next.
		err := d.awaitStart(ctx, ask)
		if ctx.Err() != nil && ask.Start.Args.Node != "" || errors.Is(err, errStartAsleep) {
			return // for the next daemon, or for when the agent runs (passAllowed)
		}
		var started agentSummary
		if err == nil {
			first := false
			_, err = d.links.update(ask.ID, func(a *linkAsk) bool {
				if first = !a.Start.Begun; first {
					begun := *a.Start
					begun.Begun = true
					a.Start = &begun
				}
				return true
			})
			if !first && err == nil {
				return // its session was deleted, or it is being started
			}
			if err == nil {
				started, err = d.startHeld(ctx, ask)
			}
			if err != nil && ctx.Err() != nil {
				return // the next daemon tells of it: it may have started
			}
		}
		switch {
		case errors.Is(err, errStartUnheard):
			text = fmt.Sprintf("The user allowed you to start an agent in project %s, but %v. See with list_agents whether it was started, and ask again if not.", ask.OtherName, err)
		case err != nil:
			text = fmt.Sprintf("The user allowed you to start an agent in project %s, but it was not started: %v", ask.OtherName, err)
		default:
			about, text = started.ID, fmt.Sprintf("The user allowed you to start this agent in project %s. It is session %s, and works on its task. %s", ask.OtherName, started.ID, started.Hint)
		}
	}
	d.noteLinkAsk(ask, about, text)
	if _, err := d.links.update(ask.ID, func(*linkAsk) bool { return false }); err != nil {
		d.log.Warn("agent links not saved", "err", err)
	}
}

// mayStill says why the start of ask is not to be made any more, nil when it is.
func (d *Daemon) mayStill(ask linkAsk) error {
	info, ok := d.storeSessions().Info(ask.Session, nil)
	if !ok || d.linkKeyOf(info) != ask.Project {
		return errors.New("you moved to another project since")
	}
	if d.sandboxed(ask.Session) {
		return errSandboxProject
	}
	if ask.Start != nil && ask.Start.Args.Node != "" && !d.syncsWorkspace() {
		return errUnshared
	}
	if key := ask.key(); removedAt(d.workspace.get(false).GetState(), key).After(ask.Removed, key) {
		return errStartTakenBack
	}
	return nil
}

// startHeld starts the agent of ask, if it is what the user was told of still.
func (d *Daemon) startHeld(ctx context.Context, ask linkAsk) (agentSummary, error) {
	if err := d.mayStill(ask); err != nil {
		return agentSummary{}, err
	}
	if ask.Start.Args.Node != "" {
		return d.startElsewhere(ctx, ask.Session, ask.Project, ask.Removed, spawnPlan{in: ask.Start.Args, scope: ask.Other, launch: ask.Start.Launch})
	}
	info, _ := d.storeSessions().Info(ask.Session, nil)
	plan, err := d.planSpawn(info, ask.Start.Args)
	if err != nil {
		return agentSummary{}, err
	}
	if err := d.planLaunch(ctx, &plan); err != nil {
		return agentSummary{}, err
	}
	if d.linkKey(plan.scope) != ask.Other || plan.launch != ask.Start.Launch {
		return agentSummary{}, errStartChanged
	}
	plan.still = func() error { return d.mayStill(ask) }
	return d.startSpawn(ctx, ask.Session, plan)
}

// noteLinkAsk leaves the session that asked Mako's note of what became of it,
// about session about or, with none, itself: a note names the one it is about,
// and what one of another project is called may tell of its work.
func (d *Daemon) noteLinkAsk(ask linkAsk, about, text string) {
	info, ok := d.storeSessions().Info(ask.Session, nil)
	if !ok {
		return
	}
	if _, err := d.projectAgents.messages.note(cmp.Or(about, ask.Session), ask.Session, text, d.projectScope(info)); err != nil {
		d.log.Warn("agent note: not sent", "to", ask.Session, "err", err)
		return
	}
	// On disk before the request is let go of, which tells of it no more.
	if err := d.projectAgents.messages.flush(); err != nil {
		d.log.Warn("agent note: not saved", "to", ask.Session, "err", err)
	}
}

// settleLinks goes by the permissions as they are now, after the workspace
// changed, here or on another node: what is held for a pair allowed since is
// sent, and what waits in an inbox by one taken back is withdrawn.
func (d *Daemon) settleLinks() {
	st := d.workspace.get(false).GetState()
	d.links.mu.Lock()
	same := maps.EqualFunc(d.links.settled, st.GetAgentLinks(), func(a, b *protocol.ElementMeta) bool { return proto.Equal(a, b) })
	d.links.settled = st.GetAgentLinks()
	d.links.mu.Unlock()
	if same {
		return
	}
	d.passAllowed()
	if slices.ContainsFunc(d.links.get().Grants, func(g linkGrant) bool { return !grantHolds(st, g) }) {
		if err := d.links.change(func(f *linksFile) error {
			f.Grants = slices.DeleteFunc(f.Grants, func(g linkGrant) bool { return !grantHolds(st, g) })
			return nil
		}); err != nil {
			d.log.Warn("agent links not saved", "err", err)
		}
	}
	if err := d.projectAgents.messages.takeBack(); err != nil {
		d.log.Warn("agent messages not withdrawn", "err", err)
	}
}

// passAllowed does what was asked for and is allowed since, and the starts on
// other nodes that waited for the agent that asked to run.
func (d *Daemon) passAllowed() {
	for _, ask := range d.links.get().Asks {
		if ask.Allowed && ask.Start != nil && ask.Start.Args.Node != "" && !ask.Start.Begun && d.runs(ask.Session) {
			d.passHeld(ask)
		}
	}
	for _, ask := range d.allowHeld() {
		d.passHeld(ask)
	}
}

// allowHeld settles the cards for what the user allowed since, and returns what
// they held. A start waits for the session that asked to run: the agent of one
// that was stopped may not want it any more.
func (d *Daemon) allowHeld() (held []linkAsk) {
	d.links.asking.Lock()
	defer d.links.asking.Unlock()
	st := d.workspace.get(false).GetState()
	type pendingClear struct {
		s  *session.Session
		id string
	}
	ready := map[string]linkAsk{}
	var clears []pendingClear
	for _, ask := range d.links.get().Asks {
		s, live := d.sessions.get(ask.Session)
		allowed := workspace.HasLink(st, ask.key())
		if ask.Start != nil {
			allowed = d.runs(ask.Session) && d.mayStart(ask.Session, ask.Project, ask.Other)
		}
		if ask.Allowed || !allowed {
			continue
		}
		ask.Allowed, ask.Removed = true, removedAt(st, ask.key())
		ready[ask.ID] = ask
		if live {
			clears = append(clears, pendingClear{s: s, id: ask.ID})
		}
	}
	if len(ready) == 0 {
		return nil
	}
	if err := d.links.change(func(f *linksFile) error {
		for i := range f.Asks {
			if next, ok := ready[f.Asks[i].ID]; ok {
				f.Asks[i] = next
				held = append(held, next)
			}
		}
		return nil
	}); err != nil {
		d.log.Warn("agent links not saved", "err", err)
		return nil
	}
	for _, c := range clears {
		c.s.ClearDetachedApproval(c.id)
	}
	return held
}

// messageLinkHolds reports whether what a message went by was not taken back
// since.
func (d *Daemon) messageLinkHolds(l messageLink) bool {
	return !removedAt(d.workspace.get(false).GetState(), l.Key).After(l.Removed, l.Key)
}

// otherProjects are the projects but peer's own, in self, with their agents
// that take messages, on this node and others. A sandboxed agent, which writes
// to none of them, is told of none.
func (d *Daemon) otherProjects(peer *agentPeer, self string) []otherProject {
	if d.sandboxed(peer.id) {
		return nil
	}
	own := d.linkKey(self)
	// Once for all of them: each look goes over every node's sessions.
	st, grants := d.workspace.get(false).GetState(), d.links.get().Grants
	byKey, allowed := map[string]*otherProject{}, map[string]bool{}
	starting := map[string]bool{} // the nodes that start agents for other projects
	for _, n := range d.nodes() {
		starting[n.GetId()] = n.GetRevision() >= protocol.RevisionRemoteProjectStarts
	}
	type remoteSessionKey struct{ node, id string }
	team := map[remoteSessionKey]bool{} // of other nodes: those peer's agent started, and the one that started it
	for _, info := range d.remoteChildren(peer.id) {
		team[remoteSessionKey{info.GetNodeId(), info.GetId()}] = true
	}
	if rec, ok := d.savedRecord(peer.id); ok && rec.Def.ParentNodeID != "" {
		team[remoteSessionKey{rec.Def.ParentNodeID, rec.Def.ParentID}] = true
	}
	for _, info := range slices.Concat(d.listSessions(), d.meshAgents()) {
		key := d.linkKeyOf(info)
		if key == own || !d.takesOthersMessages(info) {
			continue
		}
		p := byKey[key]
		if p == nil {
			p = &otherProject{Name: d.projectNameOf(info), Allowed: true}
			byKey[key], allowed[key] = p, d.mayStart(peer.id, own, key)
			// This node's agents come first, so one look for a folder here will do.
			p.Starts = allowed[key] && (!d.elsewhere(info) || len(d.projectFoldersForScope(key)) > 0)
		}
		p.Starts = p.Starts || allowed[key] && starting[info.GetNodeId()]
		p.Allowed = p.Allowed && (linkedBy(st, grants, peer.id, own, info.GetId(), key) || !d.elsewhere(info) && d.reachable(self, peer.id, info) || d.leadsHere(peer.id, info.GetId()) || d.leadsHere(info.GetId(), peer.id) || d.elsewhere(info) && team[remoteSessionKey{info.GetNodeId(), info.GetId()}])
		agent := otherAgent{ID: info.GetId(), Agent: info.GetAgent(), Name: d.nameToOthers(info), Messaging: true}
		if d.elsewhere(info) {
			agent.Node = d.nodeName(info.GetNodeId())
		}
		p.Agents = append(p.Agents, agent)
	}
	out := make([]otherProject, 0, len(byKey))
	for _, p := range byKey {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b otherProject) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Agents[0].ID, b.Agents[0].ID))
	})
	return out
}
