package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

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
// goes by. Either lets the other project's agents answer. It lets no agent
// read, watch or stop one of another project: reachable and readable have no
// part in it.

// messageHeld is the state of a message that waits for the user to allow it.
const messageHeld = "pending_approval"

// linkAllowAlways is the option of a card that allows the two projects for good.
const linkAllowAlways = "always"

// maxHeldMessages is how many messages one card holds.
const maxHeldMessages = 16

// maxHeldPreview is how much of each message a card shows.
const maxHeldPreview = 900

var (
	errLinkNoCard   = errors.New("the user cannot be asked now whether you may write to another project; nothing was sent")
	errLinkAsksFull = fmt.Errorf("the user has yet to answer whether you may write to that project, and %d messages wait on it; nothing was sent", maxHeldMessages)
	errLinkAskGone  = errors.New("that request was answered, or changed since it was shown")
)

// linkGrant lets the agent of a session, while it is in Project, write to
// those of Other, and them to it.
type linkGrant struct {
	Session string `json:"session"`
	Project string `json:"project"`
	Other   string `json:"other"`
	// At is when, by the workspace's clock: taking the pair back later, on
	// any node, ends the grant too.
	At crdt.HLC `json:"at"`
}

// linkAsk is a card that asks whether a session may write to a project.
type linkAsk struct {
	ID        string        `json:"id"`
	Session   string        `json:"session"`
	Project   string        `json:"project"`
	Other     string        `json:"other"`
	OtherName string        `json:"other_name"`
	Since     time.Time     `json:"since"`
	Messages  []heldMessage `json:"messages"`
}

type heldMessage struct {
	To   string `json:"to"`
	Name string `json:"name,omitempty"`
	Text string `json:"text"`
}

// agentLinks holds what the user allowed single sessions, and what they are
// asked, on disk: a daemon started again asks again.
type agentLinks struct {
	// passing is held to read from looking a permission up until the message
	// it lets through is in the inbox, and to write while those no longer
	// permitted are withdrawn, so that none slips in behind.
	passing sync.RWMutex

	mu   sync.Mutex
	path string
	data linksFile

	// work are the held messages being sent on, none once closing is set.
	work    sync.WaitGroup
	closing bool
}

// start runs fn beside what called it, unless the daemon is closing.
func (l *agentLinks) start(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closing {
		l.work.Go(fn)
	}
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
	for _, ask := range l.get().Asks {
		if ask.ID == id {
			return ask.Session, true
		}
	}
	return "", false
}

func (l *agentLinks) owns(id string) bool {
	_, ok := l.sessionOf(id)
	return ok
}

// take removes the ask match finds and returns it: whoever takes it settles
// it, once.
func (l *agentLinks) take(match func(linkAsk) bool) (ask linkAsk, ok bool, err error) {
	if !slices.ContainsFunc(l.get().Asks, match) {
		return linkAsk{}, false, nil
	}
	err = l.change(func(f *linksFile) error {
		i := slices.IndexFunc(f.Asks, match)
		if i < 0 {
			return nil
		}
		ask, ok = f.Asks[i], true
		f.Asks = slices.Delete(f.Asks, i, i+1)
		return nil
	})
	return ask, ok && err == nil, err
}

// forget drops what is held of session id, deleted.
func (l *agentLinks) forget(id string) {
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

// linkKey names the project of scope as a permission does, the same on every
// node: a folder no project holds is this node's.
func (d *Daemon) linkKey(scope string) string {
	if shared(scope) {
		return scope
	}
	return "folder:" + d.config().NodeID + ":" + scope
}

// mayMessage reports whether the agent of session from, in scope, may write to
// the one of info: it reaches it, or the user allowed it.
func (d *Daemon) mayMessage(scope, from string, info *protocol.SessionInfo) bool {
	if d.reachable(scope, from, info) {
		return true
	}
	return isAgent(info) && d.linked(from, d.linkKey(scope), info.GetId(), d.linkKey(d.projectScope(info)))
}

// linked reports whether the user allows the agents of sessions from and to,
// in those projects, to write to each other.
func (d *Daemon) linked(from, fromProject, to, toProject string) bool {
	st := d.workspace.get(false).GetState()
	if workspace.MayMessage(st, fromProject, toProject) {
		return true
	}
	return slices.ContainsFunc(d.links.get().Grants, func(g linkGrant) bool {
		return (g.Session == from && g.Project == fromProject && g.Other == toProject ||
			g.Session == to && g.Project == toProject && g.Other == fromProject) && grantHolds(st, g)
	})
}

// grantHolds reports whether the pair of g was not taken back since.
func grantHolds(st *protocol.WorkspaceState, g linkGrant) bool {
	key := workspace.MessageLink(g.Project, g.Other)
	return g.At.After(crdtwire.ToHLC(st.GetAgentLinks()[key].GetRemovedAt()), key)
}

// onlyUnlinks leaves of a front-end's edit only the pairs it takes back: what
// adds one is the user's answer to a card.
func onlyUnlinks(delta *protocol.WorkspaceState) {
	for key, e := range delta.GetAgentLinks() {
		if e.GetRemovedAt() == nil {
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
	if !d.canReceiveAgentMessage(info) || d.isLocalSSHSession(info.GetId()) {
		return agentMessage{}, errNotInProject
	}
	s := peer.session
	ask := linkAsk{
		ID: approvalID(), Session: peer.id, Since: time.Now().UTC(),
		Project: d.linkKey(d.projectScope(s.Info())), Other: d.linkKey(d.projectScope(info)), OtherName: d.projectName(info),
		Messages: []heldMessage{{To: info.GetId(), Name: d.givenName(info.GetId()), Text: text}},
	}
	replaced := ""
	err := d.links.change(func(f *linksFile) error {
		replaced = ""
		i := slices.IndexFunc(f.Asks, func(a linkAsk) bool {
			return a.Session == ask.Session && a.Project == ask.Project && a.Other == ask.Other
		})
		if i < 0 {
			f.Asks = append(f.Asks, ask)
			return nil
		}
		was := f.Asks[i]
		if len(was.Messages) >= maxHeldMessages {
			return errLinkAsksFull
		}
		replaced = was.ID
		ask.Since, ask.Messages = was.Since, append(slices.Clone(was.Messages), ask.Messages...)
		f.Asks[i] = ask
		return nil
	})
	if err != nil {
		return agentMessage{}, err
	}
	if replaced == "" || !s.ReplaceDetachedApproval(replaced, d.linkCard(s.Info(), ask)) {
		if !d.showLinkAsk(ask) {
			_, _, _ = d.links.take(func(a linkAsk) bool { return a.ID == ask.ID })
			return agentMessage{}, errLinkNoCard
		}
	}
	return agentMessage{From: peer.id, To: info.GetId(), Text: text, Created: time.Now().UTC(), State: messageHeld, ApprovalID: ask.ID}, nil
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

func (d *Daemon) linkCard(sender *protocol.SessionInfo, ask linkAsk) *protocol.Approval {
	in := linkCardInput{Project: ask.OtherName, From: d.projectName(sender), Messages: slices.Clone(ask.Messages)}
	for i, msg := range in.Messages {
		if text := strings.ToValidUTF8(msg.Text[:min(len(msg.Text), maxHeldPreview)], ""); len(text) < len(msg.Text) {
			in.Messages[i].Text = text + "…"
		}
	}
	input, _ := json.Marshal(in)
	return &protocol.Approval{
		Id: ask.ID, Tool: "send_message", Kind: protocol.ToolProjectMessage, Detail: ask.OtherName, Input: string(input),
		Since: timestamppb.New(ask.Since), Options: []*protocol.ApprovalOption{{Id: linkAllowAlways}},
	}
}

// showLinkAsk shows ask on its session until it is settled, and reports
// whether it could. Its session's end settles it.
func (d *Daemon) showLinkAsk(ask linkAsk) bool {
	s, ok := d.sessions.get(ask.Session)
	if !ok {
		return false
	}
	done, ok := s.HoldDetachedApproval(d.linkCard(s.Info(), ask))
	if !ok {
		return false
	}
	go func() {
		select {
		case <-done:
		case <-d.daemonDone():
			return // asked again by the next daemon
		}
		if d.ctx != nil && d.ctx.Err() != nil || s.Info().GetState() != protocol.StateExited {
			return
		}
		// By its session and projects: its ID changed with each message.
		ask, ok, err := d.links.take(func(a linkAsk) bool {
			return a.Session == ask.Session && a.Project == ask.Project && a.Other == ask.Other
		})
		if err != nil {
			d.log.Warn("agent links not saved", "err", err)
		}
		if ok {
			d.noteLinkAsk(ask, "The session ended before the user answered whether it may write to project "+ask.OtherName+"; what it sent there was not delivered.")
		}
	}()
	return true
}

// restoreLinkAsks asks again what the daemon before this one was asking.
func (d *Daemon) restoreLinkAsks() {
	for _, ask := range d.links.get().Asks {
		if d.showLinkAsk(ask) {
			continue
		}
		if ask, ok, _ := d.links.take(func(a linkAsk) bool { return a.ID == ask.ID }); ok {
			d.noteLinkAsk(ask, "The session ended before the user answered whether it may write to project "+ask.OtherName+"; what it sent there was not delivered.")
		}
	}
}

// answerLinkAsk settles the card r answers. The user allows the session,
// or by linkAllowAlways the two projects, or declines, with their reason.
func (d *Daemon) answerLinkAsk(s sessionClearer, r *protocol.AnswerApproval) error {
	allow := r.GetDecision() == protocol.DecisionAllow
	if !allow && r.GetDecision() != protocol.DecisionDeny {
		return errors.New("a message to another project is allowed or declined in Mako")
	}
	if option := r.GetOption(); allow && option != "" && option != linkAllowAlways {
		return fmt.Errorf("no such option %q", option)
	}
	ask, ok, err := d.links.take(func(a linkAsk) bool { return a.ID == r.GetApprovalId() })
	if err != nil {
		return err
	}
	if !ok {
		return errLinkAskGone
	}
	if allow {
		if err := d.allowLink(ask, r.GetOption() == linkAllowAlways); err != nil {
			// Not allowed after all, so asked still.
			return errors.Join(err, d.links.change(func(f *linksFile) error {
				f.Asks = append(f.Asks, ask)
				return nil
			}))
		}
	}
	s.ClearDetachedApproval(ask.ID)
	if !allow {
		text := "The user declined your messages to project " + ask.OtherName + "; they were not delivered. Do not send them another way."
		if reason := strings.TrimSpace(r.GetMessage()); reason != "" {
			text += "\nThe user says: " + reason
		}
		d.noteLinkAsk(ask, text)
		return nil
	}
	d.passHeld(ask)
	if r.GetOption() == linkAllowAlways {
		d.workspaceChanged()
	}
	return nil
}

// sessionClearer is the session whose card is answered.
type sessionClearer interface{ ClearDetachedApproval(id string) }

// allowLink keeps what the user allowed: the session of ask alone, or always.
func (d *Daemon) allowLink(ask linkAsk, always bool) error {
	if always {
		key := workspace.MessageLink(ask.Project, ask.Other)
		_, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
			key: {AddedAt: &protocol.HLC{Logical: 1}},
		}})
		return err
	}
	grant := linkGrant{Session: ask.Session, Project: ask.Project, Other: ask.Other, At: d.workspace.now()}
	return d.links.change(func(f *linksFile) error {
		f.Grants = slices.DeleteFunc(f.Grants, func(g linkGrant) bool {
			return g.Session == grant.Session && g.Project == grant.Project && g.Other == grant.Other
		})
		f.Grants = append(f.Grants, grant)
		return nil
	})
}

// passHeld sends on what ask held, now allowed, and tells the sender what
// became of it. Waking a recipient takes a while, and the user's answer does
// not wait for it.
func (d *Daemon) passHeld(ask linkAsk) {
	ctx := cmp.Or[context.Context](d.ctx, context.Background())
	d.links.start(func() {
		var failed []string
		scope := ""
		if info, ok := d.storeSessions().Info(ask.Session, nil); ok {
			scope = d.projectScope(info)
		}
		for _, msg := range ask.Messages {
			err := error(nil)
			if d.linkKey(scope) != ask.Project {
				err = errors.New("you moved to another project since")
			} else if err = d.sandboxReach(ask.Session, msg.To, true); err == nil {
				_, err = d.sendLocalAgentMessage(ctx, scope, ask.Session, msg.To, msg.Text)
			}
			if err != nil {
				failed = append(failed, fmt.Sprintf("to %s: %v", msg.To, err))
			}
		}
		text := "The user allowed your messages to project " + ask.OtherName + ", and they were sent."
		if len(failed) > 0 {
			text = fmt.Sprintf("The user allowed your messages to project %s, but %d of %d were not sent:\n%s", ask.OtherName, len(failed), len(ask.Messages), strings.Join(failed, "\n"))
		}
		d.noteLinkAsk(ask, text)
	})
}

// noteLinkAsk leaves the session that asked Mako's note of what became of it.
func (d *Daemon) noteLinkAsk(ask linkAsk, text string) {
	info, ok := d.storeSessions().Info(ask.Session, nil)
	if !ok {
		return
	}
	if _, err := d.projectAgents.messages.note(ask.Messages[0].To, ask.Session, text, d.projectScope(info)); err != nil {
		d.log.Warn("agent note: not sent", "to", ask.Session, "err", err)
	}
}

// settleLinks goes by the permissions as they are now, after the workspace
// changed, here or on another node: what is held for a pair allowed since is
// sent, and what waits in an inbox by one taken back is withdrawn.
func (d *Daemon) settleLinks() {
	st := d.workspace.get(false).GetState()
	held := d.links.get()
	for _, ask := range held.Asks {
		if !workspace.MayMessage(st, ask.Project, ask.Other) {
			continue
		}
		if ask, ok, _ := d.links.take(func(a linkAsk) bool { return a.ID == ask.ID }); ok {
			if s, live := d.sessions.get(ask.Session); live {
				s.ClearDetachedApproval(ask.ID)
			}
			d.passHeld(ask)
		}
	}
	d.links.passing.Lock()
	defer d.links.passing.Unlock()
	if slices.ContainsFunc(held.Grants, func(g linkGrant) bool { return !grantHolds(st, g) }) {
		if err := d.links.change(func(f *linksFile) error {
			f.Grants = slices.DeleteFunc(f.Grants, func(g linkGrant) bool { return !grantHolds(st, g) })
			return nil
		}); err != nil {
			d.log.Warn("agent links not saved", "err", err)
		}
	}
	_, err := d.projectAgents.messages.takeBack(func(r agentMessageRecord) bool {
		return r.Linked && !d.linked(r.Message.From, d.linkKey(r.Project), r.Message.To, d.linkKey(r.ToProject))
	})
	if err != nil {
		d.log.Warn("agent messages not withdrawn", "err", err)
	}
}

// otherProjects are this node's projects but peer's own, in self, with their
// agents that take messages. A sandboxed agent, which writes to none of them,
// is told of none.
func (d *Daemon) otherProjects(peer *agentPeer, self string) []otherProject {
	if d.sandboxed(peer.id) {
		return nil
	}
	byScope := map[string]*otherProject{}
	for _, info := range d.listSessions() {
		scope := d.projectScope(info)
		if scope == self || !isAgent(info) || d.isLocalSSHSession(info.GetId()) || !d.canReceiveAgentMessage(info) {
			continue
		}
		p := byScope[scope]
		if p == nil {
			p = &otherProject{Name: d.projectName(info), Allowed: true}
			byScope[scope] = p
		}
		p.Allowed = p.Allowed && d.mayMessage(self, peer.id, info)
		p.Agents = append(p.Agents, otherAgent{ID: info.GetId(), Agent: info.GetAgent(), Name: d.givenName(info.GetId()), Messaging: true})
	}
	out := make([]otherProject, 0, len(byScope))
	for _, p := range byScope {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b otherProject) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Agents[0].ID, b.Agents[0].ID))
	})
	return out
}
