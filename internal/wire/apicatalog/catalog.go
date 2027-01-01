// Package apicatalog introspects Mako's protobuf Envelope and RPC dispatch
// table via protoreflect to power self-documenting CLI discovery, schema
// description, example generation, and dynamic RPC invocation.
package apicatalog

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Mode describes the interaction pattern of a daemon RPC method.
type Mode string

const (
	ModeUnary  Mode = "unary"
	ModeStream Mode = "stream"
)

// ResponseSpec describes a protobuf message type returned by a daemon RPC.
type ResponseSpec struct {
	Type        protocol.Type `json:"type"`
	MessageName string        `json:"message_name"`
	FullName    string        `json:"full_name"`
	Tag         int           `json:"tag"`
}

// Method describes one daemon RPC method carried inside protocol.Envelope.
type Method struct {
	// Name is the canonical snake_case Envelope oneof field name (e.g. "list_dir").
	Name string `json:"name"`
	// Type is the protocol.Type matching Name.
	Type protocol.Type `json:"-"`
	// MessageName is the PascalCase protobuf request message name (e.g. "ListDir").
	MessageName string `json:"message_name"`
	// RequestFullName is the fully qualified protobuf request message name.
	RequestFullName string `json:"request_full_name"`
	// RequestTag is the Envelope field number of the request.
	RequestTag int `json:"request_tag"`
	// ResponseMessage is the primary PascalCase response message name (empty if none).
	ResponseMessage string `json:"response_message,omitempty"`
	// Responses lists all response or streamed event message types in order.
	Responses []ResponseSpec `json:"responses,omitempty"`
	// Mode is "unary" or "stream".
	Mode Mode `json:"mode"`
	// MinRevision is the minimum makod protocol.Revision supporting this method.
	MinRevision int64 `json:"min_revision"`
	// RoutedMinRevision is the minimum makod protocol.Revision required when
	// routing this method across nodes via node_id / to_node (when higher than
	// MinRevision, e.g. GetWorkspace.node_id in revision 22).
	RoutedMinRevision int64 `json:"routed_min_revision,omitempty"`
	// Category groups related RPC methods (mesh, sessions, files, git, etc.).
	Category string `json:"category"`
	// Summary is a concise human-readable description of the method.
	Summary string `json:"summary"`
	// Routed reports whether the request message carries a node_id (or to_node)
	// routing field for cross-node mesh forwarding.
	Routed bool `json:"routed"`
	// LocalOnly reports whether the method is restricted to the local daemon socket.
	LocalOnly bool `json:"local_only,omitempty"`
	// RawStream reports whether the stream upgrades to raw bytes after the first
	// protobuf response frame (e.g. port/device tunnels).
	RawStream bool `json:"raw_stream,omitempty"`
	// NoReply reports whether a fire-and-forget frame emits no reply on success.
	NoReply bool `json:"no_reply,omitempty"`

	reqField     protoreflect.FieldDescriptor
	routingField protoreflect.FieldDescriptor
	respFields   []protoreflect.FieldDescriptor
	streamDone   func(proto.Message) bool
}

// SupportedBy reports whether a connected daemon at revision supports m locally.
func (m *Method) SupportedBy(revision int64) bool {
	return revision >= m.MinRevision
}

// RequiredRevision returns the minimum protocol revision required to invoke m
// locally (routed == false) or routed across nodes via node_id/to_node (routed == true).
func (m *Method) RequiredRevision(routed bool) int64 {
	if routed && m.RoutedMinRevision > m.MinRevision {
		return m.RoutedMinRevision
	}
	return m.MinRevision
}

// SupportedForCall reports whether revision supports m for a local or routed call.
func (m *Method) SupportedForCall(revision int64, routed bool) bool {
	return revision >= m.RequiredRevision(routed)
}

// RoutingTarget returns the trimmed target node identifier carried on req's
// routing field (to_node or node_id), or "" when m is not routed or unset.
func (m *Method) RoutingTarget(req proto.Message) string {
	if m == nil || !m.Routed || m.routingField == nil || req == nil {
		return ""
	}
	return strings.TrimSpace(req.ProtoReflect().Get(m.routingField).String())
}

// RequestDescriptor returns the protoreflect.MessageDescriptor for m's request.
func (m *Method) RequestDescriptor() protoreflect.MessageDescriptor {
	return m.reqField.Message()
}

// ResponseDescriptors returns the protoreflect.MessageDescriptors for m's responses.
func (m *Method) ResponseDescriptors() []protoreflect.MessageDescriptor {
	out := make([]protoreflect.MessageDescriptor, len(m.respFields))
	for i, fd := range m.respFields {
		out[i] = fd.Message()
	}
	return out
}

// NewRequest allocates a fresh concrete request proto.Message for m.
func NewRequest(m *Method) proto.Message {
	env := &protocol.Envelope{}
	return env.ProtoReflect().NewField(m.reqField).Message().Interface()
}

type methodDef struct {
	req          protocol.Type
	resps        []protocol.Type
	mode         Mode
	minRev       int64
	routedMinRev int64
	category     string
	summary      string
	localOnly    bool
	nonRouted    bool
	rawStream    bool
	noReply      bool
	doneFn       func(proto.Message) bool
}

var rawDefs = []methodDef{
	// Mesh & workspace
	{req: protocol.TypeListNodes, resps: []protocol.Type{protocol.TypeNodes}, mode: ModeUnary, minRev: 1, category: "mesh", summary: "List daemons known to the mesh"},
	{req: protocol.TypeWatch, resps: []protocol.Type{protocol.TypeChanged}, mode: ModeStream, minRev: 1, category: "mesh", summary: "Stream change notifications for nodes, sessions, workspace, and plugins"},
	{req: protocol.TypeAccess, resps: []protocol.Type{protocol.TypeAccessInfo}, mode: ModeUnary, minRev: 1, category: "mesh", localOnly: true, nonRouted: true, summary: "Inspect or modify mesh peer access keys, requests, and pairing"},
	{req: protocol.TypeGetWorkspace, resps: []protocol.Type{protocol.TypeWorkspace}, mode: ModeUnary, minRev: 1, routedMinRev: protocol.RevisionWorkspaceOf, category: "workspace", summary: "Read the synced workspace state (spaces, projects, and layouts)"},
	{req: protocol.TypeWorkspace, resps: []protocol.Type{protocol.TypeWorkspace}, mode: ModeUnary, minRev: 1, routedMinRev: protocol.RevisionPeerWorkspace, category: "workspace", summary: "Merge and persist a workspace state update"},
	{req: protocol.TypeLayoutDecision, resps: []protocol.Type{protocol.TypeWorkspace}, mode: ModeUnary, minRev: protocol.RevisionWindowLayouts, category: "workspace", localOnly: true, nonRouted: true, summary: "Approve, deny, or undo a staged window layout change"},
	{req: protocol.TypeSetProjects, resps: []protocol.Type{protocol.TypeProjects}, mode: ModeUnary, minRev: protocol.RevisionProjects, category: "workspace", summary: "Update multi-folder project definitions on a node"},
	{req: protocol.TypeShutdownDaemon, resps: []protocol.Type{protocol.TypeShutdownDaemonResult}, mode: ModeUnary, minRev: protocol.RevisionSessionCore, category: "daemon", localOnly: true, summary: "Gracefully shut down the local daemon (optionally closing live sessions)"},

	// Sessions & terminal IO
	{req: protocol.TypeListSess, resps: []protocol.Type{protocol.TypeSessions}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "List active and saved agent sessions across the mesh"},
	{req: protocol.TypeOpenSession, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "Start a new agent or shell session"},
	{req: protocol.TypeCloseSess, resps: []protocol.Type{protocol.TypeExited}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "Terminate and remove a session"},
	{req: protocol.TypeRenameSess, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "Set or clear a session's display name"},
	{req: protocol.TypeAnswerApproval, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "Answer a pending tool, secret, layout, or meta-prompt approval"},
	{req: protocol.TypeSend, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionSend, category: "sessions", summary: "Send text or named key presses to a running session"},
	{req: protocol.TypeListCommands, resps: []protocol.Type{protocol.TypeCommands}, mode: ModeUnary, minRev: protocol.RevisionCommands, category: "sessions", summary: "List slash commands available for an agent or session"},
	{req: protocol.TypeAnswerQuestion, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionQuestions, category: "sessions", summary: "Answer a structured agent question prompt"},
	{req: protocol.TypeAnswerDialog, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionDialogs, category: "sessions", summary: "Select an option in an interactive terminal dialog"},
	{req: protocol.TypeConfigureAgent, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionControls, category: "sessions", summary: "Update live agent runtime controls (model, effort, mode, fast mode)"},
	{req: protocol.TypeSleepSession, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionSleep, category: "sessions", summary: "Put an idle running agent session to sleep"},
	{req: protocol.TypeResumeSession, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionResumeSession, category: "sessions", summary: "Restart an exited or stopped session in place"},
	{req: protocol.TypeSeeSession, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionSeen, category: "sessions", summary: "Mark a session's latest attention sequence as seen"},
	{req: protocol.TypeCaptureSession, resps: []protocol.Type{protocol.TypeCapturedScreen}, mode: ModeUnary, minRev: protocol.RevisionTerminalIO, category: "sessions", summary: "Capture a session's terminal screen and scrollback"},
	{req: protocol.TypeWaitSession, resps: []protocol.Type{protocol.TypeExited}, mode: ModeUnary, minRev: protocol.RevisionTerminalIO, category: "sessions", summary: "Wait for a session to exit and return its exit status"},
	{
		req: protocol.TypeAttach, resps: []protocol.Type{protocol.TypeSnapshot, protocol.TypeOutput, protocol.TypeExited},
		mode: ModeStream, minRev: 1, category: "sessions", summary: "Attach to a session's live terminal output stream",
		doneFn: func(msg proto.Message) bool { _, ok := msg.(*protocol.Exited); return ok },
	},
	{req: protocol.TypeResize, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: 1, category: "sessions", summary: "Resize a local session's PTY dimensions"},
	{req: protocol.TypeInput, resps: nil, mode: ModeUnary, minRev: 1, category: "sessions", noReply: true, summary: "Write raw input bytes to a local session's PTY"},

	// Session host, branching, handoff, worktrees, goals, processes
	{req: protocol.TypeSubscribeSession, resps: []protocol.Type{protocol.TypeHostSubscribed, protocol.TypeHostEvent}, mode: ModeStream, minRev: protocol.RevisionSessionHost, category: "sessions", summary: "Subscribe to a session host's shared draft, queue, and event stream"},
	{req: protocol.TypeSessionAction, resps: []protocol.Type{protocol.TypeSessionActionResult}, mode: ModeUnary, minRev: protocol.RevisionSessionHost, category: "sessions", summary: "Perform a session host action (draft, send, queue, steer, interrupt)"},
	{req: protocol.TypeRewindSession, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionAccountUsageAndRewind, category: "sessions", summary: "Rewind or fork a session's conversation"},
	{req: protocol.TypeGoalAction, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionGoalStatus, category: "sessions", summary: "Set, edit, pause, resume, or clear a session's goal"},
	{req: protocol.TypeAskSideQuestion, resps: []protocol.Type{protocol.TypeSideQuestionAnswer}, mode: ModeUnary, minRev: protocol.RevisionSideQuestion, category: "sessions", summary: "Ask a side question (/btw) without interrupting an active turn"},
	{req: protocol.TypeSetSessionParent, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionSessionParent, category: "sessions", summary: "Put a session's agent in another's team, or take it out of the one it is in"},
	{req: protocol.TypeSwitchSessionAgent, resps: []protocol.Type{protocol.TypeSwitchSessionAgentResult}, mode: ModeUnary, minRev: protocol.RevisionAgentHandoff, category: "sessions", summary: "Switch a session to another agent mid-session with context handoff"},
	{req: protocol.TypeBranchSessionFromTurn, resps: []protocol.Type{protocol.TypeBranchSessionResult}, mode: ModeUnary, minRev: protocol.RevisionBranchSession, category: "sessions", summary: "Create a non-destructive branched session from a prior user turn"},
	{req: protocol.TypeOMPAction, resps: []protocol.Type{protocol.TypeOMPActionResult}, mode: ModeUnary, minRev: protocol.RevisionOMPRPCControls, category: "sessions", summary: "Execute a native OMP RPC desktop control action on a session"},
	{req: protocol.TypePromoteToWorktree, resps: []protocol.Type{protocol.TypePromoteToWorktreeResult}, mode: ModeUnary, minRev: protocol.RevisionWorktreeLifecycle, category: "worktree", summary: "Promote an in-place session into a dedicated git worktree"},
	{req: protocol.TypeListWorktreeLeftovers, resps: []protocol.Type{protocol.TypeWorktreeLeftovers}, mode: ModeUnary, minRev: protocol.RevisionWorktreeLeftovers, category: "worktree", summary: "List unresolved leftovers from interrupted worktree promotions"},
	{req: protocol.TypeResolveWorktreeLeftover, resps: []protocol.Type{protocol.TypeResolveWorktreeLeftoverResult}, mode: ModeUnary, minRev: protocol.RevisionWorktreeLeftovers, category: "worktree", summary: "Adopt, keep, or retire an interrupted worktree promotion leftover"},
	{req: protocol.TypeListSessionProcesses, resps: []protocol.Type{protocol.TypeSessionProcesses}, mode: ModeUnary, minRev: protocol.RevisionSessionProcesses, category: "sessions", summary: "List processes running inside a session with CPU and memory usage"},
	{req: protocol.TypeKillSessionProcess, resps: []protocol.Type{protocol.TypeKillSessionProcessResult}, mode: ModeUnary, minRev: protocol.RevisionSessionProcesses, category: "sessions", summary: "Terminate a process tree running inside a session"},
	{req: protocol.TypeListCoreProcesses, resps: []protocol.Type{protocol.TypeCoreProcesses}, mode: ModeUnary, minRev: 82, category: "daemon", summary: "List mako-core session helper processes on a node"},
	{req: protocol.TypeKillCoreProcess, resps: []protocol.Type{protocol.TypeKillCoreProcessResult}, mode: ModeUnary, minRev: 82, category: "daemon", summary: "Terminate a mako-core helper process on a node"},
	{req: protocol.TypeRunDoctor, resps: []protocol.Type{protocol.TypeDoctorReport}, mode: ModeUnary, minRev: protocol.RevisionDoctor, category: "daemon", localOnly: true, summary: "Run node health checks and list secret-redacted crash dump summaries"},
	{req: protocol.TypeExportDiagnosticBundle, resps: []protocol.Type{protocol.TypeDiagnosticBundleResult}, mode: ModeUnary, minRev: protocol.RevisionDoctor, category: "daemon", localOnly: true, summary: "Export a secret-redacted diagnostic .zip bundle for the local node"},

	// Chat & project agents
	{req: protocol.TypeReadChat, resps: []protocol.Type{protocol.TypeChat}, mode: ModeUnary, minRev: 1, category: "chat", summary: "Read a session's parsed conversation transcript"},
	{req: protocol.TypeWatchChat, resps: []protocol.Type{protocol.TypeChatLive}, mode: ModeStream, minRev: protocol.RevisionLiveChat, category: "chat", summary: "Stream live conversation updates and token deltas for a session"},
	{req: protocol.TypeReadProjectAgents, resps: []protocol.Type{protocol.TypeProjectAgents}, mode: ModeUnary, minRev: protocol.RevisionProjectAgents, category: "agents", summary: "Read agent sessions and inter-agent message activity for a project"},
	{req: protocol.TypeWatchMessages, resps: []protocol.Type{protocol.TypeSessionMessages}, mode: ModeStream, minRev: protocol.RevisionSessionMessages, category: "agents", summary: "Stream inter-agent and user inbox messages for a session"},
	{req: protocol.TypeSendAgentMessage, resps: []protocol.Type{protocol.TypeAgentMessage}, mode: ModeUnary, minRev: protocol.RevisionSessionMessages, category: "agents", summary: "Deliver a message into a session agent's inbox"},
	{req: protocol.TypeRelayAgentMessage, resps: []protocol.Type{protocol.TypeAgentMessage}, mode: ModeUnary, minRev: protocol.RevisionProjectAgents, category: "agents", summary: "Relay an inter-agent message across mesh nodes"},
	{req: protocol.TypeRelaySpawnAgent, resps: []protocol.Type{protocol.TypeSessionInfo}, mode: ModeUnary, minRev: protocol.RevisionRemoteAgentSpawn, category: "agents", summary: "Spawn a child project agent on a peer node"},
	{req: protocol.TypeRelayPlanStart, resps: []protocol.Type{protocol.TypePlannedStart}, mode: ModeUnary, minRev: protocol.RevisionRemoteProjectStarts, category: "agents", summary: "Say what an agent of another project on a peer node would be started as"},
	{req: protocol.TypeRelayStopAgent, resps: []protocol.Type{protocol.TypeExited}, mode: ModeUnary, minRev: protocol.RevisionRemoteAgentSpawn, category: "agents", summary: "Stop a child project agent on a peer node"},

	// Files & tunnels
	{req: protocol.TypeListDir, resps: []protocol.Type{protocol.TypeDir}, mode: ModeUnary, minRev: 1, category: "files", summary: "List entries in a directory on a node"},
	{req: protocol.TypeReadFile, resps: []protocol.Type{protocol.TypeFile}, mode: ModeUnary, minRev: 1, category: "files", summary: "Read a file's contents and metadata on a node"},
	{req: protocol.TypeWriteFile, resps: []protocol.Type{protocol.TypeFile}, mode: ModeUnary, minRev: 1, category: "files", summary: "Write or overwrite a file on a node"},
	{req: protocol.TypeFileOp, resps: []protocol.Type{protocol.TypeFile}, mode: ModeUnary, minRev: 1, category: "files", summary: "Create, mkdir, rename, copy, or delete files and directories"},
	{req: protocol.TypeSearch, resps: []protocol.Type{protocol.TypeSearchResult}, mode: ModeUnary, minRev: 1, category: "files", summary: "List project files or search text across a directory"},
	{req: protocol.TypeStageFile, resps: []protocol.Type{protocol.TypeStaged}, mode: ModeUnary, minRev: 1, category: "files", summary: "Stage an uploaded attachment or pasted file on a node"},
	{req: protocol.TypeWatchFiles, resps: []protocol.Type{protocol.TypeFilesChanged}, mode: ModeStream, minRev: protocol.RevisionWatchFiles, category: "files", summary: "Stream file system change events under watched directories"},
	{req: protocol.TypeTunnel, resps: []protocol.Type{protocol.TypeTunneled}, mode: ModeUnary, minRev: protocol.RevisionTransfers, category: "files", rawStream: true, summary: "Open a TCP port tunnel to a node (upgrades stream to raw bytes)"},
	{req: protocol.TypeOpenTarget, resps: []protocol.Type{protocol.TypeOpenTargetResult}, mode: ModeUnary, minRev: protocol.RevisionOpenAndAtomicCopy, category: "files", summary: "Request a watching desktop or CLI client to open a URL or file"},
	{req: protocol.TypeWatchOpenTargets, resps: []protocol.Type{protocol.TypeOpenTargetEvent}, mode: ModeStream, minRev: protocol.RevisionOpenAndAtomicCopy, category: "files", summary: "Stream remote URL and file open events for local launching"},

	// Port/socket forwarding & dynamic SSH-agent forwarding
	{req: protocol.TypeForwardDial, resps: []protocol.Type{protocol.TypeForwardConnected}, mode: ModeUnary, minRev: protocol.RevisionForward, category: "forward", rawStream: true, summary: "Open a forwarded loopback TCP or Unix socket stream to a node"},
	{req: protocol.TypeRemoteForwardListen, resps: []protocol.Type{protocol.TypeRemoteForwardEvent}, mode: ModeStream, minRev: protocol.RevisionForward, category: "forward", summary: "Listen on a remote node's loopback port or Unix socket and stream incoming accepts"},
	{req: protocol.TypeRemoteForwardAccept, resps: []protocol.Type{protocol.TypeForwardConnected}, mode: ModeUnary, minRev: protocol.RevisionForward, category: "forward", rawStream: true, summary: "Accept an incoming reverse-forwarded connection on a raw byte stream"},
	{req: protocol.TypeDetectSessionPorts, resps: []protocol.Type{protocol.TypeDetectedSessionPorts}, mode: ModeUnary, minRev: protocol.RevisionForward, category: "forward", summary: "Detect listening loopback TCP ports owned by a session's process tree"},
	{req: protocol.TypeForwardSSHAgent, resps: []protocol.Type{protocol.TypeForwardConnected}, mode: ModeUnary, minRev: protocol.RevisionForward, category: "forward", rawStream: true, summary: "Attach a live dynamic SSH-agent forwarding stream to a session"},

	// Custom actions & cross-device prompts
	{req: protocol.TypeListCustomActions, resps: []protocol.Type{protocol.TypeCustomActions}, mode: ModeUnary, minRev: protocol.RevisionCustomActions, category: "actions", summary: "List or check lightweight QuickJS custom actions from actions.js"},
	{req: protocol.TypeRunCustomAction, resps: []protocol.Type{protocol.TypeCustomActionResult}, mode: ModeUnary, minRev: protocol.RevisionCustomActions, category: "actions", summary: "Execute a registered QuickJS custom action on a node"},
	{req: protocol.TypeWatchActionPrompts, resps: []protocol.Type{protocol.TypeActionPromptEvent}, mode: ModeStream, minRev: protocol.RevisionCustomActions, category: "actions", summary: "Stream interactive custom-action input/pick prompts across devices"},
	{req: protocol.TypeAnswerActionPrompt, resps: []protocol.Type{protocol.TypeAnswerActionPromptResult}, mode: ModeUnary, minRev: protocol.RevisionCustomActions, category: "actions", summary: "Submit or cancel an answer to an open custom-action prompt"},

	// Git & Forge
	{req: protocol.TypeGitStatus, resps: []protocol.Type{protocol.TypeGitChanges}, mode: ModeUnary, minRev: 1, category: "git", summary: "Inspect git working tree status, branches, stashes, and worktrees"},
	{req: protocol.TypeGitSnapshot, resps: []protocol.Type{protocol.TypeGitSnapshotResult}, mode: ModeUnary, minRev: protocol.RevisionGitSnapshot, category: "git", summary: "Fetch git status, optional history, and optional scoped changes or branch commits in a single snapshot"},
	{req: protocol.TypeGitDiff, resps: []protocol.Type{protocol.TypeDiff}, mode: ModeUnary, minRev: 1, category: "git", summary: "Read a unified git diff for a path, commit, or turn checkpoint"},
	{req: protocol.TypeGitLog, resps: []protocol.Type{protocol.TypeGitHistory}, mode: ModeUnary, minRev: 1, category: "git", summary: "List git commit history for a repository"},
	{req: protocol.TypeGitShow, resps: []protocol.Type{protocol.TypeGitCommitInfo}, mode: ModeUnary, minRev: 1, category: "git", summary: "Inspect a single git commit or stash entry"},
	{req: protocol.TypeGitRun, resps: []protocol.Type{protocol.TypeGitResult}, mode: ModeUnary, minRev: 1, category: "git", summary: "Run a git operation (commit, push, pull, checkout, stash, rebase, etc.)"},
	{req: protocol.TypeGitScopedChanges, resps: []protocol.Type{protocol.TypeGitScopedChangesResult}, mode: ModeUnary, minRev: protocol.RevisionDiffScopes, category: "git", summary: "List changed files for uncommitted, latest_turn, commit, or branch scope"},
	{req: protocol.TypeGitDiffSearch, resps: []protocol.Type{protocol.TypeGitDiffSearchResult}, mode: ModeUnary, minRev: protocol.RevisionDiffScopes, category: "git", summary: "Search across changed diff hunks in a repository scope"},
	{req: protocol.TypeRepoTrust, resps: []protocol.Type{protocol.TypeRepoTrustInfo}, mode: ModeUnary, minRev: protocol.RevisionRepoTrust, category: "git", summary: "Inspect, trust, list, or revoke trusted repository command files"},
	{req: protocol.TypeForgeList, resps: []protocol.Type{protocol.TypeForgeItems}, mode: ModeUnary, minRev: 1, category: "forge", summary: "List pull requests, issues, workflow runs, or releases from a forge"},
	{req: protocol.TypeForgeBranchStatus, resps: []protocol.Type{protocol.TypeForgeBranchStatusResult}, mode: ModeUnary, minRev: protocol.RevisionGitSnapshot, category: "forge", summary: "Fetch branch pull requests, latest CI runs, and repository URL in a single forge RPC"},
	{req: protocol.TypeForgeView, resps: []protocol.Type{protocol.TypeForgeDetail}, mode: ModeUnary, minRev: 1, category: "forge", summary: "Read full details of a pull request, issue, or workflow run"},
	{req: protocol.TypeForgeRun, resps: []protocol.Type{protocol.TypeGitResult}, mode: ModeUnary, minRev: 1, category: "forge", summary: "Execute a forge action (create/merge PR, comment, review, rerun CI, etc.)"},

	// Devices
	{req: protocol.TypeListDevices, resps: []protocol.Type{protocol.TypeDevices}, mode: ModeUnary, minRev: protocol.RevisionDevices, category: "devices", summary: "List attached hardware/ADB devices across the mesh"},
	{req: protocol.TypeBorrow, resps: []protocol.Type{protocol.TypeLease}, mode: ModeUnary, minRev: protocol.RevisionDevices, category: "devices", summary: "Borrow a remote device onto a node"},
	{req: protocol.TypeGiveBack, resps: []protocol.Type{protocol.TypeLease}, mode: ModeUnary, minRev: protocol.RevisionDevices, category: "devices", summary: "Return a borrowed device lease"},
	{req: protocol.TypeListLeases, resps: []protocol.Type{protocol.TypeLeases}, mode: ModeUnary, minRev: protocol.RevisionDevices, category: "devices", summary: "List active borrowed device leases on a node"},
	{req: protocol.TypeClaim, resps: []protocol.Type{protocol.TypeClaimed}, mode: ModeStream, minRev: protocol.RevisionDevices, category: "devices", summary: "Claim an attached device for a remote borrower"},
	{req: protocol.TypeDeviceConn, resps: []protocol.Type{protocol.TypeTunneled}, mode: ModeUnary, minRev: protocol.RevisionDevices, category: "devices", rawStream: true, summary: "Open a raw connection to a claimed device"},
	{req: protocol.TypeDeviceListen, resps: []protocol.Type{protocol.TypeTunneled}, mode: ModeStream, minRev: protocol.RevisionDeviceListen, category: "devices", summary: "Listen on loopback for reverse connections from a claimed device"},
	{req: protocol.TypeDeviceAccept, resps: []protocol.Type{protocol.TypeTunneled}, mode: ModeUnary, minRev: protocol.RevisionDeviceListen, category: "devices", rawStream: true, summary: "Accept a reverse loopback connection from a claimed device"},

	// Agent models, providers, usage, policies, routines, SSH, meta prompts
	{req: protocol.TypeListAgentModels, resps: []protocol.Type{protocol.TypeAgentModels}, mode: ModeUnary, minRev: protocol.RevisionAgentHomeAndModels, category: "agents", summary: "Discover available models for an agent"},
	{req: protocol.TypeListExternalACPSessions, resps: []protocol.Type{protocol.TypeExternalACPSessions}, mode: ModeUnary, minRev: protocol.RevisionACPSessionDiscovery, category: "agents", summary: "Discover external ACP sessions persisted by a configured ACP agent via session/list"},
	{req: protocol.TypeImportExternalACPSession, resps: []protocol.Type{protocol.TypeImportedExternalACPSession}, mode: ModeUnary, minRev: protocol.RevisionACPSessionDiscovery, category: "agents", summary: "Import a discovered external ACP session into Mako's saved session store"},
	{req: protocol.TypeInspectAgentHome, resps: []protocol.Type{protocol.TypeAgentHomeInfo}, mode: ModeUnary, minRev: protocol.RevisionAgentHomeAndModels, category: "agents", localOnly: true, summary: "Inspect global vs Mako-isolated agent home state"},
	{req: protocol.TypeMigrateAgentHome, resps: []protocol.Type{protocol.TypeAgentHomeMigrated}, mode: ModeUnary, minRev: protocol.RevisionAgentHomeAndModels, category: "agents", localOnly: true, summary: "Copy global agent credentials/settings into Mako's isolated home"},
	{req: protocol.TypeRunAgentPrompt, resps: []protocol.Type{protocol.TypeAgentPromptResult}, mode: ModeUnary, minRev: protocol.RevisionTemplatesAndDecisions, category: "agents", summary: "Run a one-shot non-interactive agent prompt"},
	{req: protocol.TypeListProviders, resps: []protocol.Type{protocol.TypeProviders}, mode: ModeUnary, minRev: protocol.RevisionTemplatesAndDecisions, category: "providers", localOnly: true, summary: "List configured decision/LLM API providers and key status"},
	{req: protocol.TypeProviderAction, resps: []protocol.Type{protocol.TypeProviders}, mode: ModeUnary, minRev: protocol.RevisionTemplatesAndDecisions, category: "providers", localOnly: true, summary: "Set, remove, or configure a provider API key"},
	{req: protocol.TypeRunDecision, resps: []protocol.Type{protocol.TypeDecisionResult}, mode: ModeUnary, minRev: protocol.RevisionTemplatesAndDecisions, category: "providers", localOnly: true, summary: "Evaluate a structured decision model request"},
	{req: protocol.TypeGetTextModel, resps: []protocol.Type{protocol.TypeTextModelStatus}, mode: ModeUnary, minRev: protocol.RevisionTextModel, category: "providers", localOnly: true, summary: "Read node-local lightweight text model configuration"},
	{req: protocol.TypeSetTextModel, resps: []protocol.Type{protocol.TypeTextModelStatus}, mode: ModeUnary, minRev: protocol.RevisionTextModel, category: "providers", localOnly: true, summary: "Update node-local lightweight text model configuration"},
	{req: protocol.TypeTestTextModel, resps: []protocol.Type{protocol.TypeTextModelTestResult}, mode: ModeUnary, minRev: protocol.RevisionTextModel, category: "providers", localOnly: true, summary: "Test connectivity and generation with the configured text model"},
	{req: protocol.TypeReadAccountUsage, resps: []protocol.Type{protocol.TypeAccountUsage}, mode: ModeUnary, minRev: protocol.RevisionAccountUsageAndRewind, category: "usage", summary: "Read account usage quotas across configured agent providers"},
	{req: protocol.TypeReadUsageAnalytics, resps: []protocol.Type{protocol.TypeUsageAnalytics}, mode: ModeUnary, minRev: 81, category: "usage", summary: "Read time-bucketed token and cost analytics by provider and model"},
	{req: protocol.TypeListRoutines, resps: []protocol.Type{protocol.TypeRoutines}, mode: ModeUnary, minRev: protocol.RevisionRoutines, category: "routines", summary: "List scheduled and Forge-triggered routines and recent runs"},
	{req: protocol.TypeRoutineAction, resps: []protocol.Type{protocol.TypeRoutines}, mode: ModeUnary, minRev: protocol.RevisionRoutines, category: "routines", summary: "Add, remove, enable, disable, or run a routine"},
	{req: protocol.TypeListPolicies, resps: []protocol.Type{protocol.TypePolicies}, mode: ModeUnary, minRev: protocol.RevisionPolicies, category: "policies", localOnly: true, summary: "List cross-agent permission policies and recent audit entries"},
	{req: protocol.TypeSetPolicies, resps: []protocol.Type{protocol.TypePolicies}, mode: ModeUnary, minRev: protocol.RevisionPolicies, category: "policies", localOnly: true, summary: "Replace or update cross-agent permission policies"},
	{req: protocol.TypeListMCPExtensionConfigs, resps: []protocol.Type{protocol.TypeMCPExtensionConfigs}, mode: ModeUnary, minRev: protocol.RevisionDaemonTools, category: "extensions", localOnly: true, summary: "Inspect daemon-side MCP extension server configurations"},
	{req: protocol.TypeTestSSHHost, resps: []protocol.Type{protocol.TypeSSHHostTestResult}, mode: ModeUnary, minRev: protocol.RevisionDaemonTools, category: "ssh", localOnly: true, summary: "Test SSH connectivity, platform, and installed agents on a remote host"},
	{
		req: protocol.TypeInstallSSHHost, resps: []protocol.Type{protocol.TypeSSHHostInstallEvent},
		mode: ModeStream, minRev: protocol.RevisionDaemonTools, category: "ssh", localOnly: true,
		summary: "Install or update makod on a remote SSH host, streaming progress",
		doneFn: func(msg proto.Message) bool {
			ev, ok := msg.(*protocol.SSHHostInstallEvent)
			return ok && ev.GetDone()
		},
	},
	{req: protocol.TypeListMetaPrompts, resps: []protocol.Type{protocol.TypeMetaPrompts}, mode: ModeUnary, minRev: protocol.RevisionMetaPrompts, category: "meta", summary: "List resolved Meta Prompts v2 across project, user, and builtin scopes"},
	{req: protocol.TypeSaveMetaPrompt, resps: []protocol.Type{protocol.TypeMetaPromptSaved}, mode: ModeUnary, minRev: protocol.RevisionMetaPrompts, category: "meta", summary: "Validate and save a Meta Prompt v2 file"},
	{req: protocol.TypeDeleteMetaPrompt, resps: []protocol.Type{protocol.TypeMetaPromptDeleted}, mode: ModeUnary, minRev: protocol.RevisionMetaPrompts, category: "meta", summary: "Delete a user or project Meta Prompt v2"},
	{
		req: protocol.TypeRunMetaPrompt, resps: []protocol.Type{protocol.TypeMetaPromptEvent},
		mode: ModeStream, minRev: protocol.RevisionMetaPrompts, category: "meta",
		summary: "Execute a Meta Prompt v2 prompt or QuickJS workflow, streaming events",
		doneFn: func(msg proto.Message) bool {
			ev, ok := msg.(*protocol.MetaPromptEvent)
			return ok && ev.GetDone()
		},
	},
	{req: protocol.TypeListInstructions, resps: []protocol.Type{protocol.TypeInstructions}, mode: ModeUnary, minRev: protocol.RevisionInstructions, category: "agents", summary: "List built-in and user agent instruction files and per-agent delivery mechanisms"},
	{req: protocol.TypeSaveInstruction, resps: []protocol.Type{protocol.TypeInstructionSaved}, mode: ModeUnary, minRev: protocol.RevisionInstructions, category: "agents", summary: "Validate, toggle, rename, or atomically save a user agent instruction file"},
	{req: protocol.TypeDeleteInstruction, resps: []protocol.Type{protocol.TypeInstructionDeleted}, mode: ModeUnary, minRev: protocol.RevisionInstructions, category: "agents", summary: "Delete a user agent instruction file or restore a built-in default"},
	{req: protocol.TypePreviewInstructions, resps: []protocol.Type{protocol.TypeInstructionPreview}, mode: ModeUnary, minRev: protocol.RevisionInstructions, category: "agents", summary: "Render and assemble effective agent instructions for a target agent and profile"},

	// Plugins, blocks, panels, CRDT sync
	{req: protocol.TypeJSCacheRequest, resps: []protocol.Type{protocol.TypeJSCacheResult}, mode: ModeUnary, minRev: protocol.RevisionJSCache, category: "plugins", localOnly: true, summary: "Inspect or clear the local compiled JS cache"},
	{req: protocol.TypeListPlugins, resps: []protocol.Type{protocol.TypePlugins}, mode: ModeUnary, minRev: protocol.RevisionPlugins, category: "plugins", localOnly: true, summary: "List installed plugins and their runtime status on the local node"},
	{req: protocol.TypeInspectPlugin, resps: []protocol.Type{protocol.TypePluginInspection}, mode: ModeUnary, minRev: protocol.RevisionPluginInspection, category: "plugins", localOnly: true, summary: "Inspect a plugin's permissions, subscriptions, watchers, jobs, and logs"},
	{req: protocol.TypePluginAction, resps: []protocol.Type{protocol.TypePluginDone}, mode: ModeUnary, minRev: protocol.RevisionPlugins, category: "plugins", localOnly: true, summary: "Enable, disable, reload, grant permissions, or run a command on a plugin"},
	{req: protocol.TypeWatchBlock, resps: []protocol.Type{protocol.TypeBlockUpdate}, mode: ModeStream, minRev: protocol.RevisionPlugins, routedMinRev: protocol.RevisionPeerBlocks, category: "plugins", summary: "Subscribe to live UI tree updates from a plugin or agent block"},
	{req: protocol.TypeBlockEvent, resps: []protocol.Type{protocol.TypePluginDone}, mode: ModeUnary, minRev: protocol.RevisionPlugins, routedMinRev: protocol.RevisionPeerBlocks, category: "plugins", summary: "Deliver a UI interaction event (tap, change, submit, drop) to a block"},
	{req: protocol.TypeListAgentBlocks, resps: []protocol.Type{protocol.TypeAgentBlocks}, mode: ModeUnary, minRev: protocol.RevisionAgentUI, routedMinRev: protocol.RevisionPeerBlocks, category: "plugins", summary: "List ephemeral UI blocks currently shown by agent sessions"},
	{req: protocol.TypeListPanels, resps: []protocol.Type{protocol.TypePanels}, mode: ModeUnary, minRev: protocol.RevisionPanels, category: "plugins", summary: "List layout blocks and agent UI panels available on a node"},
	{req: protocol.TypeListRegistries, resps: []protocol.Type{protocol.TypeRegistries}, mode: ModeUnary, minRev: protocol.RevisionPluginStore, category: "plugins", localOnly: true, summary: "List configured plugin store registries"},
	{req: protocol.TypeRegistryAction, resps: []protocol.Type{protocol.TypeRegistries}, mode: ModeUnary, minRev: protocol.RevisionPluginStore, category: "plugins", localOnly: true, summary: "Add, remove, or refresh a plugin store registry"},
	{req: protocol.TypeSearchPlugins, resps: []protocol.Type{protocol.TypePluginListings}, mode: ModeUnary, minRev: protocol.RevisionPluginStore, category: "plugins", localOnly: true, summary: "Search available plugins across configured store registries"},
	{req: protocol.TypeInstallPlugin, resps: []protocol.Type{protocol.TypePluginInstalled}, mode: ModeUnary, minRev: protocol.RevisionPluginStore, category: "plugins", localOnly: true, summary: "Install, update, or remove a signed store plugin"},
	{req: protocol.TypeSyncPluginDB, resps: []protocol.Type{protocol.TypePluginSyncBundle}, mode: ModeUnary, minRev: protocol.RevisionPluginDB, category: "sync", summary: "Exchange CRDT-replicated plugin SQLite rows between peers"},
	{req: protocol.TypeSyncPluginConfig, resps: []protocol.Type{protocol.TypePluginConfigSyncState}, mode: ModeUnary, minRev: protocol.RevisionConfigSync, category: "sync", summary: "Exchange CRDT-replicated plugin configuration state between peers"},
	{req: protocol.TypeSyncAgentConfig, resps: []protocol.Type{protocol.TypeAgentSyncState}, mode: ModeUnary, minRev: protocol.RevisionConfigSync, category: "sync", summary: "Exchange CRDT-replicated agent configuration state between peers"},

	// Connected UI clients & opt-in remote actions
	{req: protocol.TypeWatchClientActions, resps: []protocol.Type{protocol.TypeClientActionRegistered, protocol.TypeClientActionRequest}, mode: ModeStream, minRev: protocol.RevisionClientActions, category: "clients", localOnly: true, summary: "Register a UI client and stream incoming opt-in remote client action requests"},
	{req: protocol.TypeListConnectedClients, resps: []protocol.Type{protocol.TypeConnectedClients}, mode: ModeUnary, minRev: protocol.RevisionClientActions, category: "clients", summary: "List UI clients currently connected to a daemon"},
	{req: protocol.TypeTriggerClientAction, resps: []protocol.Type{protocol.TypeTriggerClientActionResult}, mode: ModeUnary, minRev: protocol.RevisionClientActions, category: "clients", summary: "Trigger an app-level UI action on an opt-in connected client"},
}

var (
	catalogOnce []*Method
	byKey       map[string]*Method
	bodyFields  map[protocol.Type]protoreflect.FieldDescriptor
)

func init() {
	body := (&protocol.Envelope{}).ProtoReflect().Descriptor().Oneofs().ByName("body")
	bodyFields = make(map[protocol.Type]protoreflect.FieldDescriptor, body.Fields().Len())
	for i := range body.Fields().Len() {
		fd := body.Fields().Get(i)
		bodyFields[protocol.Type(fd.Name())] = fd
	}

	catalogOnce = make([]*Method, 0, len(rawDefs))
	byKey = make(map[string]*Method, len(rawDefs)*4)
	for _, def := range rawDefs {
		reqFD, ok := bodyFields[def.req]
		if !ok {
			panic(fmt.Sprintf("apicatalog: unknown request body field %q", def.req))
		}
		reqMD := reqFD.Message()
		var routingFD protoreflect.FieldDescriptor
		if !def.nonRouted {
			routingFD = findRoutingField(reqMD)
		}
		routedMinRev := int64(0)
		if routingFD != nil && def.routedMinRev > def.minRev {
			routedMinRev = def.routedMinRev
		}
		m := &Method{
			Name:              string(reqFD.Name()),
			Type:              def.req,
			MessageName:       string(reqMD.Name()),
			RequestFullName:   string(reqMD.FullName()),
			RequestTag:        int(reqFD.Number()),
			Mode:              def.mode,
			MinRevision:       def.minRev,
			RoutedMinRevision: routedMinRev,
			Category:          def.category,
			Summary:           def.summary,
			Routed:            routingFD != nil,
			LocalOnly:         def.localOnly,
			RawStream:         def.rawStream,
			NoReply:           def.noReply,
			reqField:          reqFD,
			routingField:      routingFD,
			streamDone:        def.doneFn,
		}
		for _, rt := range def.resps {
			rfd, ok := bodyFields[rt]
			if !ok {
				panic(fmt.Sprintf("apicatalog: unknown response body field %q for %q", rt, def.req))
			}
			rmd := rfd.Message()
			spec := ResponseSpec{
				Type:        rt,
				MessageName: string(rmd.Name()),
				FullName:    string(rmd.FullName()),
				Tag:         int(rfd.Number()),
			}
			m.Responses = append(m.Responses, spec)
			m.respFields = append(m.respFields, rfd)
		}
		if len(m.Responses) > 0 {
			m.ResponseMessage = m.Responses[0].MessageName
		}
		catalogOnce = append(catalogOnce, m)
		registerLookupKeys(m)
	}
	slices.SortFunc(catalogOnce, func(a, b *Method) int {
		return cmp.Compare(a.Name, b.Name)
	})
}

// findRoutingField returns the string field carrying a cross-node routing
// address on md, preferring to_node over node_id (Workspace carries a legacy
// tie-breaker node_id alongside its revision-25 routing field to_node).
func findRoutingField(md protoreflect.MessageDescriptor) protoreflect.FieldDescriptor {
	if fd := md.Fields().ByName("to_node"); fd != nil && fd.Kind() == protoreflect.StringKind && !fd.IsList() {
		return fd
	}
	if fd := md.Fields().ByName("node_id"); fd != nil && fd.Kind() == protoreflect.StringKind && !fd.IsList() {
		return fd
	}
	return nil
}

func registerLookupKeys(m *Method) {
	for _, k := range []string{
		normalizeMethodKey(m.Name),
		normalizeMethodKey(m.MessageName),
		normalizeMethodKey(m.RequestFullName),
	} {
		if k == "" {
			continue
		}
		// Prefer exact field name if two methods share a request message name;
		// currently every RPC request message in Envelope is unique!
		if existing, exists := byKey[k]; exists && existing != m {
			if k == normalizeMethodKey(m.Name) {
				byKey[k] = m
			}
			continue
		}
		byKey[k] = m
	}
}

func normalizeMethodKey(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(strings.ToLower(s), "mako.v2.")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Methods returns all daemon RPC methods sorted alphabetically by canonical Name.
func Methods() []*Method {
	return slices.Clone(catalogOnce)
}

// Filter returns methods matching substr (case-insensitive) against Name,
// MessageName, ResponseMessage, Category, or Summary. Empty substr returns all.
func Filter(substr string) []*Method {
	q := strings.ToLower(strings.TrimSpace(substr))
	if q == "" {
		return Methods()
	}
	qNorm := normalizeMethodKey(q)
	var out []*Method
	for _, m := range catalogOnce {
		if strings.Contains(strings.ToLower(m.Name), q) ||
			strings.Contains(strings.ToLower(m.MessageName), q) ||
			strings.Contains(strings.ToLower(m.ResponseMessage), q) ||
			strings.Contains(strings.ToLower(m.Category), q) ||
			strings.Contains(strings.ToLower(m.Summary), q) ||
			(qNorm != "" && strings.Contains(normalizeMethodKey(m.Name), qNorm)) {
			out = append(out, m)
		}
	}
	return out
}

// Lookup finds a method by snake_case field name ("list_dir"), kebab-case
// ("list-dir"), PascalCase/camelCase message name ("ListDir"), or full protobuf
// name ("mako.v2.ListDir").
func Lookup(name string) (*Method, bool) {
	// Check exact snake_case first before normalized match.
	trimmed := strings.TrimSpace(name)
	for _, m := range catalogOnce {
		if strings.EqualFold(m.Name, trimmed) || strings.EqualFold(strings.ReplaceAll(m.Name, "_", "-"), trimmed) {
			return m, true
		}
	}
	m, ok := byKey[normalizeMethodKey(trimmed)]
	return m, ok
}

// Resolve is Lookup returning a descriptive error with suggestions when name is
// not a known daemon RPC method.
func Resolve(name string) (*Method, error) {
	if m, ok := Lookup(name); ok {
		return m, nil
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, fmt.Errorf("missing API method name (run `mako api list` to inspect methods)")
	}
	matches := Filter(trimmed)
	if len(matches) > 0 {
		names := make([]string, 0, min(len(matches), 5))
		for _, cand := range matches[:min(len(matches), 5)] {
			names = append(names, cand.Name)
		}
		return nil, fmt.Errorf("unknown API method %q (did you mean: %s?)", trimmed, strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("unknown API method %q (run `mako api list` to inspect available methods)", trimmed)
}

// EnvelopeFieldDescriptor looks up an Envelope oneof field descriptor by protocol.Type.
func EnvelopeFieldDescriptor(t protocol.Type) (protoreflect.FieldDescriptor, bool) {
	fd, ok := bodyFields[t]
	return fd, ok
}
