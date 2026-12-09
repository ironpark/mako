package daemon

import (
	"bytes"
	"encoding/json"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's saved entry is written by many writers, each of its own
// fields. A step that writes some (a start, a promotion, a run's journaled
// ID) and is undone writes back only those, as they were before it, onto
// the entry as it is then: never the whole entry it read, which would undo
// every other writer's since.

// startFields are the fields of a session's saved entry its start owns, a
// closed set, and of it the only ones a start writes (publishStartLocked,
// and its commit) and gives back, should it fail, as they were: what it
// launches (its request, agent, sandbox, owners and pins), its run (its
// StartID and Intent, its run and transport IDs, its agent's PID), its
// conversation, a switch's segments and handoff, and its commit state.
// Every other field is another writer's, which a start leaves as it finds
// it, and undoes nothing of: the user's (names), its program's (title), a
// promotion's (project, worktree, its record), its turns' (checkpoint).
//
// Of these, a start's conversation (its ID, the transcript's path), its
// request and its segments are also written, of a session at rest, by an
// agent home's migration (the transcript's path) and a worktree's
// promotion, which refuse, or wait for, a start under way
// (homeMigrateStore.RunningCount, promoteSessionToWorktree): a start's
// conversation is what it resumes, from where it reads it, in the folder
// its request says.
type startFields struct {
	request              *protocol.OpenSession
	sandbox              string
	parentID, parentNode string
	pluginID             string
	pluginInstallID      uint64
	pinnedRepo           *string
	pinnedRemote         *string
	exemptADBPorts       []int
	forceFresh           bool
	externalRemote       bool
	segments             []transcriptSegment
	pendingHandoff       string

	startID, intent, runID, codexRunID string
	agentPID                           int
	acpSessionID                       string
	acp                                *corewire.ACPMeta
	acpInit                            json.RawMessage
	ompTranscriptExpected              bool

	conversationID, transcriptPath string

	// Of Info, what a start lists the session as while it is under way,
	// and what of the run it lists once it commits.
	nodeID, agent, profile, agentProtocol, state string
	headless                                     bool
	caps                                         uint32
	exitCode                                     *int64

	committed commitState
}

// commitState is what a start has of its own only once it commits: the
// run's start, and whether, and how, a boot is to start the session again.
// A start saves the session's as it finds it, and its undo gives back what
// it found, whatever was saved of its uncommitted run meanwhile (a hint, a
// shutdown's capture); its commit saves its own.
type commitState struct {
	startedAt            *timestamppb.Timestamp
	wasRunning, restored bool
	hint                 *resume.Hint
	workDir              string
}

// startFieldsOf are e's startFields, apart from it.
func startFieldsOf(e savedSession) startFields {
	e = e.clone()
	return startFields{
		request: e.Request, sandbox: e.Sandbox,
		parentID: e.ParentID, parentNode: e.ParentNodeID,
		pluginID: e.PluginID, pluginInstallID: e.PluginInstallID,
		pinnedRepo: e.PinnedRepo, pinnedRemote: e.PinnedRemote,
		exemptADBPorts: e.ExemptADBPorts,
		forceFresh:     e.ForceFresh, externalRemote: e.ExternalRemote,
		segments: e.Segments, pendingHandoff: e.PendingHandoff,

		startID: e.StartID, intent: e.Intent, runID: e.RunID, codexRunID: e.CodexRunID,
		agentPID: e.AgentPID, acpSessionID: e.ACPSessionID, acp: e.ACP, acpInit: e.ACPInit,
		ompTranscriptExpected: e.OMPTranscriptExpected,

		conversationID: e.Info.GetConversationId(), transcriptPath: e.TranscriptPath,

		nodeID: e.Info.GetNodeId(), agent: e.Info.GetAgent(), profile: e.Info.GetProfile(),
		agentProtocol: e.Info.GetAgentProtocol(), state: e.Info.GetState(), headless: e.Info.GetHeadless(),
		caps: e.Info.GetCaps(), exitCode: e.Info.ExitCode,

		committed: commitState{
			startedAt:  e.Info.GetStartedAt(),
			wasRunning: e.WasRunning, restored: e.Restored, hint: e.ResumeHint, workDir: e.WorkDir,
		},
	}
}

// ofRun is f with the run of the live session listed as info, as its
// start commits it: its conversation, what it lists the session as, and
// when it started.
func (f startFields) ofRun(info *protocol.SessionInfo) startFields {
	f.conversationID = info.GetConversationId()
	f.nodeID, f.agent, f.profile = info.GetNodeId(), info.GetAgent(), info.GetProfile()
	f.agentProtocol, f.state, f.headless = info.GetAgentProtocol(), info.GetState(), info.GetHeadless()
	f.caps, f.exitCode = info.GetCaps(), info.ExitCode
	f.committed.startedAt = info.GetStartedAt()
	return f
}

// onto is e with f's fields, and all its others as they are.
func (f startFields) onto(e savedSession) savedSession {
	e.Request, e.Sandbox = proto.CloneOf(f.request), f.sandbox
	e.ParentID, e.ParentNodeID = f.parentID, f.parentNode
	e.PluginID, e.PluginInstallID = f.pluginID, f.pluginInstallID
	e.PinnedRepo, e.PinnedRemote = cloneStringPtr(f.pinnedRepo), cloneStringPtr(f.pinnedRemote)
	e.ExemptADBPorts = slices.Clone(f.exemptADBPorts)
	e.ForceFresh, e.ExternalRemote = f.forceFresh, f.externalRemote
	e.Segments, e.PendingHandoff = slices.Clone(f.segments), f.pendingHandoff

	e.StartID, e.Intent, e.RunID, e.CodexRunID = f.startID, f.intent, f.runID, f.codexRunID
	e.AgentPID, e.ACPSessionID = f.agentPID, f.acpSessionID
	e.ACP, e.ACPInit = nil, bytes.Clone(f.acpInit)
	if f.acp != nil {
		acp := *f.acp
		e.ACP = &acp
	}
	e.OMPTranscriptExpected = f.ompTranscriptExpected

	e.TranscriptPath = f.transcriptPath
	info := proto.CloneOf(e.Info)
	if info == nil {
		info = &protocol.SessionInfo{}
	}
	info.ConversationId = f.conversationID
	info.NodeId, info.Agent, info.Profile = f.nodeID, f.agent, f.profile
	info.AgentProtocol, info.State, info.Headless, info.Caps = f.agentProtocol, f.state, f.headless, f.caps
	info.ExitCode, info.StartedAt = cloneInt64Ptr(f.exitCode), proto.CloneOf(f.committed.startedAt)
	e.Info = info

	e.WasRunning, e.Restored = f.committed.wasRunning, f.committed.restored
	e.ResumeHint, e.WorkDir = f.committed.hint.Clone(), f.committed.workDir
	return e
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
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
