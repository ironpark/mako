package gui

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent's hooks say when it works, waits on the user, and finishes. A
// session that finishes or asks while not in view is unread: its dot turns
// blue, or amber while it waits, until it is looked at; the Dock counts the
// unread, and the desktop is told unless the settings say not to.
//
// The daemon that runs a session numbers what asks for the user
// (SessionInfo.attention_seq) and keeps what the user has looked at
// (seen_seq), which a window showing the session says with SeeSession: so
// every window and the phone show it unread the same, and none misses a
// turn ended between two of its polls. A session of an older daemon, which
// numbers nothing, is followed as before, by comparing one poll's statuses
// with the next.

// dotOf is what a session's dot shows.
func (m *model) dotOf(s *protocol.SessionInfo) dotState {
	switch {
	case s.GetState() == protocol.StateStopped && m.sessions.isUnread(s.GetId()):
		return dotDone // put to sleep before it was looked at
	case s.GetState() == protocol.StateExited || s.GetState() == protocol.StateStopped:
		return dotRest
	case failed(s):
		return dotError
	case s.GetApproval() != nil || s.GetStatus() == protocol.AgentWaiting:
		return dotWaiting
	case busy(s):
		return dotWorking
	case m.sessions.isUnread(s.GetId()):
		return dotDone
	}
	return dotRest
}

// failed reports whether s's agent stopped on an error rather than finished.
func failed(s *protocol.SessionInfo) bool {
	return s.GetAuthError() != nil || s.GetStatus() == protocol.AgentError
}

// busy reports whether s's agent is at work, by its status or by what its
// terminal reports, as the daemon read it: not as this window's own terminal
// did, which a window without it would not show.
func busy(s *protocol.SessionInfo) bool {
	return protocol.AtWork(s.GetStatus()) || ((s.GetStatus() == "" || s.GetStatus() == protocol.AgentIdle) && s.GetBusy())
}

// dotFor follows a session's dot as the polls and the terminal change it.
func (m *model) dotFor(id string) func() dotState {
	return func() dotState {
		s, ok := m.session(id)
		if !ok {
			return dotRest
		}
		return m.dotOf(s)
	}
}

// inView reports whether the user can see a session now: the tab a pane
// shows, in a focused window (main, Space window, or detached pane), not
// covered by a sidebar page such as Needs You.
func (m *model) inView(id string) bool {
	detached := signal.Peek(m.layout.DetachedPanes)
	if (m.window == nil || signal.Peek(m.window.Focused())) && m.chrome.peekSidebarPage() == "" && m.settings.onWorkspace() {
		if vis := visibleLayoutNode(m.layout.peekTree(), detached, m.ws.layoutKey); vis != nil {
			for _, g := range vis.groups() {
				if g.Active == id {
					return true
				}
			}
		}
	}
	for _, sw := range m.layout.spaceWindows {
		if sw == nil || (sw.win != nil && !signal.Peek(sw.win.Focused())) {
			continue
		}
		if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
			continue
		}
		key := sw.peekLayoutKey()
		if vis := visibleLayoutNode(m.peekLayoutForKey(key), detached, key); vis != nil {
			for _, g := range vis.groups() {
				if g.Active == id {
					return true
				}
			}
		}
	}
	for ref, pw := range m.layout.paneWindows {
		if pw == nil || (pw.win != nil && !signal.Peek(pw.win.Focused())) {
			continue
		}
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && g.Active == id {
			return true
		}
	}
	return false
}

// noteStatus marks what the next poll's sessions did out of view: run
// before they replace the last, which it compares them with.
func (m *model) noteStatus(next []*protocol.SessionInfo) {
	prev := m.sessions.peekList()
	unread := m.sessions.peekUnread()
	changed := false
	// set marks id unread or not, on a copy of the marks taken once.
	set := func(id string, on bool) {
		if unread[id] == on {
			return
		}
		if !changed {
			unread = maps.Clone(unread)
			changed = true
		}
		if on {
			unread[id] = true
		} else {
			delete(unread, id)
		}
	}
	for _, s := range next {
		old, known := sessionIn(prev, s.GetId())
		if known && m.noteProgram(old, s) {
			set(s.GetId(), true)
		}
		if numbered(s) {
			m.noteAttention(old, known, s, func(on bool) { set(s.GetId(), on) })
			continue
		}
		if !known || !attends(s) || (old.GetStatus() == s.GetStatus() && proto.Equal(old.GetStatusAt(), s.GetStatusAt()) && old.GetApproval().GetId() == s.GetApproval().GetId() && protocol.Same(old.GetAuthError(), s.GetAuthError())) {
			continue
		}
		if m.inView(s.GetId()) {
			continue
		}
		set(s.GetId(), true)
		m.announce(s)
	}
	// A session gone takes its mark with it.
	for id := range unread {
		if _, ok := sessionIn(next, id); !ok {
			set(id, false)
		}
	}
	m.sessions.pruneToastedNotices(next)
	m.pruneInboxDrafts(next)
	if changed {
		m.sessions.setUnread(unread)
	}
}

// numbered reports whether the daemon running s numbers its status, which
// says then what is unread.
func numbered(s *protocol.SessionInfo) bool { return s.GetStateSeq() > 0 }

// noteAttention marks s, of a daemon that numbers its status, unread as
// that daemon says, and tells the desktop of an attention new since the
// last poll; one in view the user is seeing, which the daemon is told.
func (m *model) noteAttention(old *protocol.SessionInfo, known bool, s *protocol.SessionInfo, mark func(bool)) {
	unseen := s.GetAttentionSeq() > s.GetSeenSeq()
	switch {
	case unseen && m.inView(s.GetId()):
		m.see(s)
		mark(false)
		return
	case unseen:
		mark(true)
	case !known || s.GetSeenSeq() > old.GetSeenSeq():
		mark(false) // seen, here or in another window
	}
	if !known {
		if unseen {
			m.toastSessionNotice(s)
		}
		return
	}
	if !unseen {
		return
	}
	// The numbers start again with the session's program.
	before := old.GetAttentionSeq()
	if !old.GetStartedAt().AsTime().Equal(s.GetStartedAt().AsTime()) {
		before = 0
	}
	if s.GetAttentionSeq() > before {
		m.toastSessionNotice(s)
		m.announce(s)
	}
}

type toastedNotice struct {
	startedAt time.Time
	seq       uint64
}

// toastSessionNotice surfaces a daemon-generated session notice (such as a
// background plugin dispatch while no window was open) as a toast once per
// session start and notice sequence number.
func (m *model) toastSessionNotice(s *protocol.SessionInfo) {
	if m.toaster == nil || s == nil {
		return
	}
	n := s.GetNotice()
	if n == nil || n.GetSeq() == 0 {
		return
	}
	body := strings.TrimSpace(n.GetBody())
	title := strings.TrimSpace(n.GetTitle())
	if title == "" && body == "" {
		return
	}
	if !m.sessions.shouldToastNotice(s.GetId(), s.GetStartedAt().AsTime(), n.GetSeq()) {
		return
	}
	if title == "" {
		title = sessionTitle(s, m.sessions.titleOf(s.GetId()))
	}
	m.toaster.Push(ui.Toast(title, body))
}

// see tells the daemon running s that the user has looked at its
// attention, once for each.
func (m *model) see(s *protocol.SessionInfo) {
	seq := s.GetAttentionSeq()
	if m.post == nil || seq <= s.GetSeenSeq() {
		return
	}
	id := s.GetId()
	if !m.sessions.beginSeeing(id, seq) {
		return
	}
	req := &protocol.SeeSession{NodeId: m.remoteID(s.GetNodeId()), SessionId: id, Seq: seq}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.SeeSession(ctx, req)
	}, func(_ *protocol.SessionInfo, err error) {
		if err != nil {
			m.sessions.cancelSeeing(id, seq) // asked again when next seen
		}
	})
}

// attends reports whether a session's state asks for the user.
func attends(s *protocol.SessionInfo) bool {
	return s.GetAuthError() != nil || s.GetApproval() != nil || s.GetStatus() == protocol.AgentWaiting || s.GetStatus() == protocol.AgentDone || s.GetStatus() == protocol.AgentError
}

// seen clears the marks of the sessions in view.
func (m *model) seen() {
	unread := m.sessions.peekUnread()
	var drop []string
	for id := range unread {
		if m.inView(id) {
			drop = append(drop, id)
		}
	}
	if len(drop) == 0 {
		return
	}
	unread = maps.Clone(unread)
	for _, id := range drop {
		delete(unread, id)
		if s, ok := m.session(id); ok && numbered(s) {
			m.see(s)
		}
	}
	m.sessions.setUnread(unread)
}

// announce tells the desktop what a session out of view did.
func (m *model) announce(s *protocol.SessionInfo) {
	if (s.GetAuthError() != nil || s.GetApproval() != nil || s.GetStatus() == protocol.AgentWaiting || s.GetStatus() == protocol.AgentError) && m.window != nil && !signal.Peek(m.window.Focused()) {
		m.window.RequestAttention()
	}
	if !signal.Peek(m.Prefs).Notify {
		return
	}
	title := sessionTitle(s, m.sessions.titleOf(s.GetId()))
	var body string
	switch {
	case s.GetAuthError() != nil:
		body = cmp.Or(s.GetAuthError().GetSummary(), T("Provider authentication failed"))
	case s.GetApproval().GetKind() == protocol.ToolSecret:
		body = Tf("Asks for a secret: %s", readSecretRequest(s.GetApproval()).Name)
	case s.GetApproval().GetKind() == protocol.ToolProjectMessage:
		body = Tf("Asks to message project %s", s.GetApproval().GetDetail())
	case s.GetApproval().GetKind() == protocol.ToolProjectStart:
		body = Tf("Asks to start an agent in project %s", s.GetApproval().GetDetail())
	case s.GetApproval() != nil:
		body = Tf("Asks to run %s", strings.TrimSpace(s.GetApproval().GetTool()+" "+s.GetApproval().GetDetail()))
	case usesProgramStatus(s):
		body = programStatusSummary(s.GetProgramStatus())
	case s.GetStatus() == protocol.AgentError:
		body = T("Command failed")
	case s.GetStatus() == protocol.AgentWaiting:
		body = T("Waiting for your answer")
	default:
		if n := s.GetNotice(); n != nil && strings.TrimSpace(n.GetBody()) != "" {
			body = strings.TrimSpace(n.GetBody())
		} else {
			body = T("Finished its turn")
		}
	}
	m.notifySession(s, title, body)
}

// notifySession tells the desktop text about session s, after the name of its
// project if it is in one.
func (m *model) notifySession(s *protocol.SessionInfo, title, text string) {
	body := strings.TrimSpace(text)
	if name, ok := m.sessionProject(s); ok {
		if body != "" {
			name += " · " + body
		}
		body = name
	}
	m.notify(title, body, sessionTarget(s.GetId()))
}

// usesProgramStatus reports whether s is a non-agent (plain shell / general
// terminal) session whose OSC 7501 ProgramStatus matches its active attention
// state.
func usesProgramStatus(s *protocol.SessionInfo) bool {
	if s == nil || s.GetProgramStatus() == nil {
		return false
	}
	if s.GetCaps()&(protocol.CapHooks|protocol.CapChat) != 0 {
		return false
	}
	if agentName := s.GetAgent(); agentName != "" && !isShellTarget(agentName) {
		if _, ok := registry.As[agent.Screen](agentName); ok {
			return false
		}
	}
	switch s.GetStatus() {
	case protocol.AgentWaiting:
		return s.GetProgramStatus().GetState() == "blocked"
	case protocol.AgentError:
		return s.GetProgramStatus().GetState() == "error"
	case protocol.AgentDone:
		return s.GetProgramStatus().GetState() == "done"
	default:
		return false
	}
}

// programStatusSummary formats a concise user-facing summary of an OSC 7501
// ProgramStatus for desktop notifications and Needs You inbox cards.
func programStatusSummary(ps *protocol.ProgramStatus) string {
	if ps == nil {
		return ""
	}
	label := cmp.Or(strings.TrimSpace(ps.GetTitle()), strings.TrimSpace(ps.GetApp()))
	msg := strings.TrimSpace(ps.GetMessage())
	if msg != "" {
		if label != "" && !strings.EqualFold(label, msg) {
			return label + ": " + msg
		}
		return msg
	}
	var fallback string
	switch ps.GetState() {
	case "blocked":
		switch ps.GetKind() {
		case "permission":
			fallback = T("Waiting for permission")
		case "auth":
			fallback = T("Waiting for authentication")
		case "question":
			fallback = T("Waiting for your answer")
		default:
			fallback = T("Waiting for your input")
		}
	case "error":
		fallback = T("Command failed")
	case "done":
		fallback = T("Command finished")
	case "working":
		if ps.GetProgress() >= 0 {
			fallback = Tf("Working (%d%%)", ps.GetProgress())
		} else {
			fallback = T("Working")
		}
	default:
		fallback = T("Idle")
	}
	if label != "" {
		return label + ": " + fallback
	}
	return fallback
}

// noteProgram passes on what a session's program asked of the terminal
// since the last poll, out of view: a bell asks for the user's attention,
// as Ghostty's does, and a notification it posted goes to the desktop. An
// agent whose hooks mako follows is announced by mako, and its own
// notifications would say the same again. It reports whether the session
// has something new to read.
func (m *model) noteProgram(old, s *protocol.SessionInfo) bool {
	rang := s.GetBells() > old.GetBells()
	posted := s.GetNotice().GetSeq() > old.GetNotice().GetSeq() && s.GetCaps()&protocol.CapHooks == 0
	if (!rang && !posted) || m.inView(s.GetId()) {
		return false
	}
	if m.window != nil && !signal.Peek(m.window.Focused()) {
		m.window.RequestAttention()
	}
	if !posted {
		return false
	}
	if signal.Peek(m.Prefs).Notify {
		n := s.GetNotice()
		title := cmp.Or(n.GetTitle(), sessionTitle(s, m.sessions.titleOf(s.GetId())))
		m.notifySession(s, title, n.GetBody())
	}
	return true
}

// sessionTarget and settingsTarget name what a notification is about, for
// reveal to show when it is clicked.
func sessionTarget(id string) string       { return "session:" + id }
func settingsTarget(section string) string { return "settings:" + section }

// reveal brings the window forward onto what a notification the user
// clicked was about: a session, or a section of the settings.
func (m *model) reveal(target string) {
	m.showWindow()
	if section, ok := strings.CutPrefix(target, "settings:"); ok {
		m.openSettings(section)
	} else if run, ok := strings.CutPrefix(target, "forge:"); ok {
		m.revealForge(run)
	} else if id, ok := strings.CutPrefix(target, "session:"); ok {
		signal.Set(m.settings.Page, "workspace")
		m.selectSession(id)
	}
}

// followAttention keeps the Dock's count and the marks in step with what is
// in view: it runs under the window's owner.
func followAttention(m *model) {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.layout.activeTab()
		m.layout.tree()
		read.Get(m.settings.Page)
		m.chrome.sidebarPage()
		read.Get(m.layout.SpaceWindows)
		read.Get(m.layout.DetachedPanes)
		if m.window != nil {
			read.Get(m.window.Focused())
		}
		signal.UntrackDo(func() { m.seen() })
		return nil
	})
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		n := 0
		for _, s := range m.sessions.list() {
			if m.sessions.isUnread(s.GetId()) || s.GetApproval() != nil || s.GetAuthError() != nil || (s.GetState() == protocol.StateRunning && s.GetStatus() == protocol.AgentError && (!numbered(s) || s.GetAttentionSeq() > s.GetSeenSeq())) {
				n++
			}
		}
		label := ""
		if n > 0 {
			label = strconv.Itoa(n)
		}
		m.setBadge(label)
		m.setTrayTitle(label)
		return nil
	})
}

// setBadge puts label on the app's dock or taskbar icon, "" for none.
func (m *model) setBadge(label string) {
	if m.setBadgeHook != nil {
		m.setBadgeHook(label)
		return
	}
	if m.app != nil {
		m.app.SetBadge(label)
	}
}

// asksNow reports whether a session waits on the user for an answer now:
// an approval, a question, a dialog in its terminal.
func asksNow(s *protocol.SessionInfo) bool {
	if s.GetState() != protocol.StateRunning {
		return false
	}
	return s.GetAuthError() != nil || s.GetApproval() != nil || s.GetDialog() != nil || s.GetStatus() == protocol.AgentWaiting ||
		(s.GetStatus() == protocol.AgentError && (!numbered(s) || s.GetAttentionSeq() > s.GetSeenSeq()))
}

// waitingCount is how many sessions wait on the user.
func (m *model) waitingCount() int {
	n := 0
	for _, s := range m.sessions.list() {
		if asksNow(s) {
			n++
		}
	}
	return n
}

// nextWaiting shows the next session that waits on the user, after the one
// selected, round to the first: answered one after another, each brings the
// next.
func (m *model) nextWaiting() {
	sessions := m.sessions.peekList()
	sel := m.layout.peekActiveTab()
	at := slices.IndexFunc(sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == sel })
	for i := 1; i <= len(sessions); i++ {
		if s := sessions[(at+i+len(sessions))%len(sessions)]; asksNow(s) && s.GetId() != sel {
			m.selectSession(s.GetId())
			return
		}
	}
}

// waitingPill counts the sessions that wait on the user, in the sidebar's
// heading, and goes to the next of them; nothing while none waits.
func waitingPill(m *model) ggui.Widget {
	return ggui.View(signal.Derived(m.waitingCount), func(n int) ggui.Widget {
		if n == 0 {
			return widget.EmptyBox()
		}
		tip := Tf("%d waiting for you — go to the next (%s)", n, chordLabel("cmd+shift+a"))
		face := widget.Row(dot(skin.DotWaiting), widget.Text(strconv.Itoa(n)).Size(12).Weight(ggui.WeightMedium).Color(skin.DotWaiting)).Gap(5).Align(widget.AlignCenter)
		return arrive(ui.Tooltip(ui.ButtonWith(face, signal.Action(m.nextWaiting)).Ghost().Pad(3, 7).Radius(9).Name(T("Next waiting session")), tip))
	})
}

// answerSelected answers the approval the selected session waits on, from
// the keyboard: a call allowed or denied. A plan, questions and a dialog
// want reading, and are answered where they show; a secret is given only
// by typing it in its card, and the keyboard only declines it.
func (m *model) answerSelected(decision string) {
	id := m.layout.peekActiveTab()
	s, ok := m.session(id)
	a := s.GetApproval()
	if !ok || a == nil || len(a.GetQuestions()) > 0 || a.GetOmpForm() != nil || a.GetKind() == protocol.ToolExitPlan {
		return
	}
	if a.GetKind() == protocol.ToolSecret {
		if decision == protocol.DecisionDeny {
			m.declineSecret(id, a)
		}
		return
	}
	if a.GetKind() == protocol.ToolMetaPrompt && decision == protocol.DecisionAllow {
		// Allowed, the daemon writes the validated meta prompt atomically.
		if r := readMetaPromptRequest(a); r.validate() == nil {
			m.saveMetaPromptApproval(id, a)
		}
		return
	}
	if a.GetKind() == protocol.ToolProjectStart && decision == protocol.DecisionAllow {
		if _, ok := readProjectStart(a); !ok {
			return
		}
	}
	outside := reachesOutside(a) && decision == protocol.DecisionAllow
	if outside && !signal.Untrack(func() bool { return m.chatOn(id) }) {
		m.reviewOutside(id) // the bar over a terminal does not say what goes
		return
	}
	if outside && a.GetKind() == protocol.ToolProjectStart {
		m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: decision, Option: linkAllowOnce})
		m.clearInboxDeny(id, approvalDraft(a))
		return
	}
	m.decide(id, a, decision)()
}
