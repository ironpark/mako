package daemon

import (
	"cmp"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's saved entry is written by many writers, each of its own
// fields. A step that writes some (a start, a promotion, a run's journaled
// ID) and is undone writes back only its own, as they were before it,
// onto the entry as it is then: never another writer's, which it would
// undo.

// A start owns every field of its session's saved entry but those another
// writer writes while it runs (independentFields): it publishes the entry
// it starts, commits the entry of its live session's run, and, should it
// fail, gives back the entry it found, each with those others' fields as
// they are then. The one set of others' fields serves all three, so what
// a start saves and what it undoes cannot drift apart.
//
// Of the fields a start owns, its conversation (its ID, the transcript's
// path), its request and its segments are also written, of a session at
// rest, by an agent home's migration (the transcript's path) and a
// worktree's promotion, which refuse, or wait for, a start under way
// (homeMigrateStore.RunningCount, promoteSessionToWorktree); a shutdown's
// capture of the session's restore state saves only a run committed
// (applyShutdownCapture).

// independentFields are the fields of a session's saved entry that writers
// other than its start write, whenever they do, a start under way or not:
// the user's (its name), its program's and the titling's (its title and
// auto-title), a worktree's promotion's (its project and worktree, and the
// promotion's record, journaled as it begins), its turns' (checkpoint).
type independentFields struct {
	name, autoTitle, title string
	project                string
	worktree               *protocol.Worktree
	promotion              *pendingPromotion
	checkpoint             *savedTurnCheckpoint
}

func independentOf(e savedSession) independentFields {
	e = e.clone()
	return independentFields{
		name: e.Info.GetName(), autoTitle: e.Info.GetAutoTitle(), title: e.Info.GetTitle(),
		project: e.Info.GetProject(), worktree: e.Info.GetWorktree(),
		promotion: e.PendingPromotion, checkpoint: e.TurnCheckpoint,
	}
}

// onto is e with o's fields, and all its others as they are.
func (o independentFields) onto(e savedSession) savedSession {
	info := proto.CloneOf(e.Info)
	if info == nil {
		info = &protocol.SessionInfo{}
	}
	info.Name, info.AutoTitle, info.Title = o.name, o.autoTitle, o.title
	info.Project, info.Worktree = o.project, proto.CloneOf(o.worktree)
	e.Info = info
	e.PendingPromotion, e.TurnCheckpoint = nil, nil
	if o.promotion != nil {
		p := *o.promotion
		e.PendingPromotion = &p
	}
	if o.checkpoint != nil {
		c := *o.checkpoint
		e.TurnCheckpoint = &c
	}
	return e
}

// restoreState is whether, and how, a boot is to start a session again. A
// start has none of its own before it commits: it publishes the session's
// as it finds it.
type restoreState struct {
	wasRunning, restored bool
	hint                 *resume.Hint
	workDir              string
}

func restoreStateOf(e savedSession) restoreState {
	return restoreState{e.WasRunning, e.Restored, e.ResumeHint.Clone(), e.WorkDir}
}

func (r restoreState) onto(e savedSession) savedSession {
	e.WasRunning, e.Restored, e.ResumeHint, e.WorkDir = r.wasRunning, r.restored, r.hint.Clone(), r.workDir
	return e
}

// agentNames are the names a start's agent gave its session as it started
// (an ACP agent's session_info_update, an OMP RPC agent's session name),
// which the start alone kept (setAgentAutoTitle), and commits over those
// saved; "" for none.
type agentNames struct{ autoTitle, title string }

// commitStartLocked commits the start of session id that published it as
// start (StartID): it saves live, the entry of its run as its live session
// has it, whole, but for the fields other writers own, as they are now
// (independentFields), and the run it published; of the names, those its
// agent gave the session as it started (agent) win. It reports false,
// saving nothing, if the entry is no longer the start's. The caller holds
// sessionMu.
func (d *Daemon) commitStartLocked(id, start string, live savedSession, agent agentNames) (savedSession, bool) {
	cur, ok := d.saved[id]
	if !ok || cur.StartID != start {
		return savedSession{}, false
	}
	others := independentOf(cur)
	others.autoTitle = cmp.Or(agent.autoTitle, others.autoTitle)
	others.title = cmp.Or(agent.title, others.title)
	next := others.onto(live.clone())
	next.StartID, next.Run = "", cur.Run
	d.journalSessionLocked(id, next)
	return next, true
}

// runIDs are a session's run fields a step journals ahead of what they
// name (a core's process, its restart, its close), and the only ones it
// writes: should the write fail, the step gives back only them
// (unjournalRunLocked).
type runIDs struct{ intent, runID, codexRunID string }

func runIDsOf(e savedSession) runIDs { return runIDs{e.Intent, e.RunID, e.CodexRunID} }

// unjournalRunLocked undoes a step's journaled write of session id's run
// fields, whose write failed: it puts prior back onto the entry as it is
// now, every other field as its writers left it, if the entry still
// carries the step (wrote). The caller holds sessionMu.
func (d *Daemon) unjournalRunLocked(id string, wrote func(savedSession) bool, prior runIDs) {
	cur, ok := d.saved[id]
	if !ok || !wrote(cur) {
		return
	}
	cur.Intent, cur.RunID, cur.CodexRunID = prior.intent, prior.runID, prior.codexRunID
	d.saved[id] = cur
	d.journalSessionsLocked()
}

// promotionFields are the fields of a session's saved entry a worktree's
// promotion moves (the folder it runs in, its launch and conversation
// there, the handoff to it, the promotion's record), and, should the
// session's restart there fail, gives back as they were onto the entry as
// it is then. What of the session's last run a promotion clears (its
// command, status, approval, dialog), or stops it as, it does not give
// back: that run has ended.
type promotionFields struct {
	project               string
	worktree              *protocol.Worktree
	headless              bool
	agentProtocol         string
	conversationID        string
	transcriptPath        string
	request               *protocol.OpenSession
	segments              []transcriptSegment
	exemptADBPorts        []int
	acpSessionID          string
	ompTranscriptExpected bool
	forceFresh            bool
	pendingHandoff        string
	pending               *pendingPromotion
}

func promotionFieldsOf(e savedSession) promotionFields {
	e = e.clone()
	return promotionFields{
		project: e.Info.GetProject(), worktree: e.Info.GetWorktree(),
		headless: e.Info.GetHeadless(), agentProtocol: e.Info.GetAgentProtocol(),
		conversationID: e.Info.GetConversationId(), transcriptPath: e.TranscriptPath,
		request: e.Request, segments: e.Segments, exemptADBPorts: e.ExemptADBPorts,
		acpSessionID: e.ACPSessionID, ompTranscriptExpected: e.OMPTranscriptExpected,
		forceFresh: e.ForceFresh, pendingHandoff: e.PendingHandoff, pending: e.PendingPromotion,
	}
}

func (f promotionFields) onto(e savedSession) savedSession {
	info := proto.CloneOf(e.Info)
	if info == nil {
		info = &protocol.SessionInfo{}
	}
	info.Project, info.Worktree = f.project, proto.CloneOf(f.worktree)
	info.Headless, info.AgentProtocol, info.ConversationId = f.headless, f.agentProtocol, f.conversationID
	e.Info = info
	e.TranscriptPath, e.Request = f.transcriptPath, proto.CloneOf(f.request)
	e.Segments, e.ExemptADBPorts = slices.Clone(f.segments), slices.Clone(f.exemptADBPorts)
	e.ACPSessionID, e.OMPTranscriptExpected = f.acpSessionID, f.ompTranscriptExpected
	e.ForceFresh, e.PendingHandoff = f.forceFresh, f.pendingHandoff
	e.PendingPromotion = nil
	if f.pending != nil {
		p := *f.pending
		e.PendingPromotion = &p
	}
	return e
}
