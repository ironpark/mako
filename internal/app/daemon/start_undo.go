package daemon

import (
	"bytes"
	"encoding/json"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// startFields are the fields of a session's saved entry its start owns, a
// closed set, and of it the only ones a start writes before it commits
// (publishStartLocked), and gives back, should it fail, as they were: what
// it launches (its request, agent, sandbox, owners and pins), its run (its
// StartID and Intent, its run and transport IDs, its agent's PID), its
// conversation, a switch's segments and handoff, and the session's restore
// state. Every other field is another writer's, which a start leaves as it
// finds it, and undoes nothing of: the user's (names), its program's
// (title), a promotion's (project, worktree, its record), its turns'
// (checkpoint).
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

	// Of Info, what a start lists the session as while it is under way.
	nodeID, agent, profile, agentProtocol, state string
	headless                                     bool
	caps                                         uint32

	restore restoreState
}

// restoreState is whether, and how, a boot is to start a session again. A
// start has none of its own before it commits: it saves the session's as
// it finds it, and its undo gives back what it found, whatever was saved
// of its uncommitted run meanwhile (a hint, a shutdown's capture).
type restoreState struct {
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
		agentProtocol: e.Info.GetAgentProtocol(), state: e.Info.GetState(), headless: e.Info.GetHeadless(), caps: e.Info.GetCaps(),

		restore: restoreState{wasRunning: e.WasRunning, restored: e.Restored, hint: e.ResumeHint, workDir: e.WorkDir},
	}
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
	e.Info = info

	e.WasRunning, e.Restored = f.restore.wasRunning, f.restore.restored
	e.ResumeHint, e.WorkDir = f.restore.hint.Clone(), f.restore.workDir
	return e
}
