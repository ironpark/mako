package protocol

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/agentcli"
	"google.golang.org/protobuf/proto"
)

// DialAddrs are where the node is on IVNP: its canonical .b32.i2p address
// followed by any local host:port hints. None without IVNP.
func (n *Node) DialAddrs() []string {
	id := strings.TrimSpace(n.GetPeerId())
	if id == "" {
		return nil
	}
	out := make([]string, 0, 1+len(n.GetMultiaddrs()))
	out = append(out, id)
	for _, a := range n.GetMultiaddrs() {
		a = strings.TrimSpace(a)
		if a == "" || a == id {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Revision numbers what a daemon of this build understands. A front-end
// that finds its daemon on an older one can say the daemon is out of date
// rather than leave the newer parts blank.
const Revision = RevisionRemoteProjectStarts

// RevisionRemoteProjectStarts adds RelayPlanStart, and RelaySpawnAgent.from_project,
// seen_removal and launch: an agent starts one in another project on another
// node once the user allows it.
const RevisionRemoteProjectStarts = 117

// RevisionProjectStarts adds approvals of kind ToolProjectStart, and the pairs
// of WorkspaceState.agent_links whose agents start agents in another project.
const RevisionProjectStarts = 116

// RevisionAgentProjects adds SessionInfo.agent_project, and
// RelayAgentMessage.to_project and seen_removal: agents of different projects
// write to each other across nodes once the user allows it.
const RevisionAgentProjects = 115

// RevisionAgentLinks adds WorkspaceState.agent_links and approvals of kind
// ToolProjectMessage. An older daemon drops the links from an edit.
const RevisionAgentLinks = 114

// RevisionRouteSeq adds Node.route_seq and NodeState.routes_wanted: a route
// goes with a number that tells whether it is still so, and one to a node that
// went is not passed round. Through a node on an older revision it still is.
const RevisionRouteSeq = 113

// RevisionSessionsLeftOut adds Node.sessions_left_out: a peer's state may be
// without the sessions of nodes this one reaches another way, which are kept
// as they last were while a route changes. A node on an older revision is
// sent them all.
const RevisionSessionsLeftOut = 112

// RevisionInstructions adds AgentSyncState.instructions (field 6) and the
// ListInstructions, SaveInstruction, DeleteInstruction, and PreviewInstructions
// RPCs (Envelope 307-314).
const RevisionInstructions = 111

// RevisionSessionParent adds SetSessionParent, the user putting an agent in
// another's team, and SessionInfo.joined.
const RevisionSessionParent = 110

// RevisionAgentWork adds SessionInfo.agent_work, the pull requests of an
// agent's work and whether its session can be deleted.
const RevisionAgentWork = 109

// RevisionUnlogged adds SessionInfo.unlogged and turn, and Send.if_logged and
// turn, to stop an agent only on the turn meant, and once its log has what it
// was told.
const RevisionUnlogged = 108

// RevisionFirstMetaPrompt adds RunMetaPrompt.first_prompt and
// MetaPrompts.read_error, and has a daemon fill in the branch and repo
// built-ins a caller with no session leaves out.
const RevisionFirstMetaPrompt = 106

// RevisionArchive adds WorkspaceState.archived_projects and
// archived_sessions, which an older daemon drops from the edits given it.
const RevisionArchive = 104

// RevisionAnswersForNodes has a daemon set trusted in its state's peers for
// the nodes it answers for itself. An older one passes on what others set.
const RevisionAnswersForNodes = 103

// RevisionSSHExtraArgs adds SSHHostSpec.extra_args, which an older daemon
// tests and installs without.
const RevisionSSHExtraArgs = 102

// RevisionJobLeft adds JobProgress.left_ms and worked_ms, how much longer an
// agent's job is expected to take.
const RevisionJobLeft = 101

// RevisionPluginIcons adds PluginInfo.icons, the icons a plugin ships.
const RevisionPluginIcons = 100

// RevisionJobProgress adds SessionInfo.job_progress, how far an agent says
// it is through its job.
const RevisionJobProgress = 99

// RevisionMoveBusy answers a move refused for something at work with CodeBusy.
const RevisionMoveBusy = 98

// RevisionMoveSession adds SwitchSessionAgent.project, to move a session to
// another folder of its node.
const RevisionMoveSession = 97

// RevisionReopenSession adds CloseSession.reopenable and
// ResumeSession.reopen, to bring back a session the user closed.
const RevisionReopenSession = 96

// RevisionGitSnapshot adds bundled GitSnapshot / GitSnapshotResult and
// single-RPC ForgeBranchStatus / ForgeBranchStatusResult (Envelope 302-305).
const RevisionGitSnapshot = 95

// RevisionJSCache adds local compiled JS cache inspection and clearing.
const RevisionJSCache = 94

// RevisionACPSessionDiscovery adds external ACP session discovery and import
// RPCs (ListExternalACPSessions, ExternalACPSessions, ImportExternalACPSession,
// ImportedExternalACPSession, Envelope 266-269).
const RevisionACPSessionDiscovery = 93

// RevisionClientActions adds connected UI client registration, listing, and
// opt-in remote client actions (WatchClientActions, ClientActionRequest,
// ClientActionReply, ListConnectedClients, ConnectedClients,
// TriggerClientAction, TriggerClientActionResult, ClientActionRegistered,
// Envelope 292-299).
const RevisionClientActions = 92

// RevisionCustomActions adds single-file QuickJS custom actions
// ($MAKO_HOME/actions.js) and cross-device interactive Command Palette prompts
// (ListCustomActions, CustomActions, RunCustomAction, CustomActionResult,
// WatchActionPrompts, ActionPromptEvent, AnswerActionPrompt,
// AnswerActionPromptResult, Envelope 284-291).
const RevisionCustomActions = 91

// RevisionOpenAndAtomicCopy adds OpenTarget, OpenTargetResult,
// WatchOpenTargets and OpenTargetEvent (Envelope 250-253), FileOp.replace /
// mtime_unix_nano / mode for atomic file replacement with preserved metadata,
// and permission mode bits on DirEntry, File and WriteFile.
const RevisionOpenAndAtomicCopy = 90

// RevisionForward adds bidirectional TCP and Unix domain socket forwarding
// (ForwardDial, ForwardConnected, RemoteForwardListen, RemoteForwardEvent,
// RemoteForwardAccept), session listening-port discovery (DetectSessionPorts,
// SessionListeningPort, DetectedSessionPorts), and live dynamic SSH-agent
// forwarding (ForwardSSHAgent, Envelope 276-283).
const RevisionForward = 89

// RevisionQueueSteer adds unified mid-turn Queue vs Steer submission
// (CapQueueSteer, SubmitMode on Send and HostSendPrompt) and agent-agnostic
// TUI actions (AgentControls.tui_actions, Send.tui_action).
const RevisionQueueSteer = 88

// RevisionDoctor adds local node health diagnostics, secret-redacted crash
// dump summaries, and diagnostic .zip bundle export (RunDoctor, DoctorReport,
// ExportDiagnosticBundle, DiagnosticBundleResult, Envelope 260-263).
const RevisionDoctor = 87

// RevisionIdleShutdown adds ShutdownDaemon.if_idle (field 10) and
// ShutdownDaemonResult.busy / active_sessions / active_clients (fields 10-12)
// so `mako daemon stop --if-idle` refuses shutdown when sessions or client
// streams are active.
const RevisionIdleShutdown = 86

// RevisionAutoName adds OpenSession.auto_name for per-session opt-in automatic
// session naming and the built-in mako MCP server's rename_session tool.
const RevisionAutoName = 85

// RevisionSessionProcesses adds ListSessionProcesses, what a session's
// agent runs with what it spends, and KillSessionProcess, which ends one
// of those processes and what is under it.
const RevisionSessionProcesses = 84

// RevisionSessionMessages adds WatchMessages, which follows one session's
// messages, SendAgentMessage, which leaves the user's in its agent's
// inbox, AgentMessage.event, and the "relayed" copy a sender's node keeps
// of a message it passed to another node.
const RevisionSessionMessages = 83

// RevisionGitForgeHostOps adds git reset/resolve_conflict/force-with-lease/path-stash,
// stash ref support in Show, repository worktrees list in GitChanges, ForgeItem
// metadata (comments_count, assignees, label_colors), and Forge operations
// (issue_create, pr_draft, pr_edit).
const RevisionGitForgeHostOps = 82

// RevisionAgentSyncConflicts adds local-only agent config sync conflict
// diagnostics (Node.agent_sync_conflicts field 26 and AgentInfo.sync_conflict
// field 12).
const RevisionAgentSyncConflicts = 81

// RevisionWorktreeLeftovers adds non-destructive worktree promotion leftover
// listing and resolution (ListWorktreeLeftovers, WorktreeLeftovers,
// ResolveWorktreeLeftover, ResolveWorktreeLeftoverResult, Envelope 229-232).
const RevisionWorktreeLeftovers = 80

// RevisionMetaPrompts replaces legacy prompt templates with Meta Prompts v2
// (ListMetaPrompts, SaveMetaPrompt, DeleteMetaPrompt, streaming RunMetaPrompt,
// MigrateMetaPrompts, Envelope 219-228), renames allow_template to
// allow_meta_prompt on AgentInfo/AgentProfileInfo, and renames
// AgentSyncState.templates to meta_prompts.
const RevisionMetaPrompts = 79

// RevisionBranchSession adds verified-anchor non-destructive session branching
// from any prior user turn (BranchSessionFromTurn / BranchSessionResult,
// Envelope 217-218).
const RevisionBranchSession = 78

// RevisionProviderParity adds dynamic per-session rewind/tip-fork capability
// bits (CapRewind..CapForkTip), node-level AgentInfo launch capability bits
// (CapLaunchFastFlag..CapNoToolsOneShot), explicit RewindSession.fork_tip and
// expected_conversation_id, GoalStatus.can_pause/can_drop, and unified
// GoalAction pause/resume/drop with target_revision validation.
const RevisionProviderParity = 77

// RevisionHostObserver adds SubscribeSession.observer (field 9): a subscriber
// that follows a session's host without being one of its front-ends. A host
// of an older revision takes it for a front-end.
const RevisionHostObserver = 76

// RevisionOMPRPCControls adds native desktop session actions and form approvals.
const RevisionOMPRPCControls = 75

// RevisionOMPRPC adds OMP's native RPC backend and quick model roles.
const RevisionOMPRPC = 74

// RevisionOMPPrelaunchSkills lets ListCommands discover skills before an OMP session starts.
const RevisionOMPPrelaunchSkills = 73

// RevisionOMPACP adds a per-session OMP ACP launch choice and live model catalog.
const RevisionOMPACP = 72

// RevisionTerminalIO adds CaptureSession / CapturedScreen (Envelope 212-213),
// WaitSession (Envelope 214), and named key / raw PTY fields on Send for CLI
// terminal automation.
const RevisionTerminalIO = 71

// RevisionUiBlocksV2 extends plugin UI blocks with log, kv, combobox,
// data-driven virtualized table rows, explicit tooltip/description,
// auto_focus, shortcut, debounce_ms, and outbound drag_file.
const RevisionUiBlocksV2 = 70

// RevisionPluginInspection adds InspectPlugin and structured legacy API diagnostics.
const RevisionPluginInspection = 69

// RevisionProgramStatus adds Program Status Protocol (OSC 7501) support:
// SessionInfo.program_status (field 47), Snapshot.program_status (field 8),
// ProgramStatus message, and AgentError status.
const RevisionProgramStatus = 68

// RevisionSessionCore adds ShutdownDaemon / ShutdownDaemonResult (Envelope
// 208-209). Session cores keep live sessions running across daemon shutdown
// unless the local front-end requests that they be closed.
const RevisionSessionCore = 67

// RevisionDiffScopes adds per-turn diff scopes and cross-file diff search:
// GitScopedChanges / GitScopedChangesResult (Envelope 200-201), GitDiffSearch /
// GitDiffSearchResult (Envelope 202-203), GitDiff checkpoint/session fields,
// GitLog.base, and PluginOpen diff_scope/checkpoint/session_id fields.
const RevisionDiffScopes = 66

// RevisionTextModel adds node-local lightweight text-generation model
// configuration and testing (GetTextModel, TextModelStatus, SetTextModel,
// TestTextModel, TextModelTestResult, Envelope 193-197), SessionInfo.auto_title
// (field 45), Worktree.suggest (field 7), and GitService.DraftText.
const RevisionTextModel = 65

// RevisionWorktreeLifecycle adds mid-session worktree promotion
// (PromoteToWorktree / PromoteToWorktreeResult, Envelope 206-207),
// asynchronous worktree setup status (SessionInfo.worktree_setup, field 46),
// and tri-state Worktree.setup_async (field 8).
const RevisionWorktreeLifecycle = 64

// RevisionDaemonTools adds Node.p2p_error (IVNP startup failure reporting),
// ListMCPExtensionConfigs (Envelope 185-186), TestSSHHost / InstallSSHHost
// (Envelope 187-190), and the legacy template runner RPC (Envelope 191-192,
// superseded by Meta Prompts v2 in RevisionMetaPrompts).
const RevisionDaemonTools = 63

// RevisionSecretPrompt adds the secrets an agent asks the user for out of
// band (request_secret, mako-secret): Approval.kind "secret" with
// Approval.secret_pub, answered with AnswerApproval.secret sealed to it,
// and the secrets flag of ListSessions, Watch and SubscribeSession, and
// NodeState.watching_secrets, by which a front-end that takes them says
// so.
const RevisionSecretPrompt = 62

// RevisionResumeSession adds ResumeSession (Envelope 184) to restart an
// exited or stopped session in place, keeping its ID, saved launch inputs,
// and native conversation when available.
const RevisionResumeSession = 61

// RevisionAgentHandoff adds SwitchSessionAgent / SwitchSessionAgentResult
// (Envelope 182 and 183) for mid-session agent switching with budgeted
// transcript handoffs and MCP on-demand turn lookup, and multi-turn side-chat
// history on AskSideQuestion (field 4).
const RevisionAgentHandoff = 60

// RevisionSideQuestion adds AskSideQuestion and SideQuestionAnswer (Envelope
// 180 and 181) and CapSideQuestion for asking a quick side question (/btw)
// without interrupting an active turn or adding it to the session's history.
const RevisionSideQuestion = 59

// RevisionForgeReview adds what reviewing a pull request takes: a pull
// request's files' viewed state (GitFile.viewed) and the forge operations
// file_viewed and file_unviewed; stacked pull requests' pr_base, pr_merge
// and stack_merge (ForgeRun.method and numbers), and the git operation
// restack (GitRun.branches); and pr_diff, a pull request's change whole.
const RevisionForgeReview = 58

// RevisionSourceControl merges the forge's tab into the source control tab,
// the bundled mako-git plugin's block: PluginOpen kinds new_session and
// draft_message (with text, worktree and branch), a diff of a pull
// request's change (number), and a command run with an argument
// (PluginAction.value). With it the UI vocabulary takes a segmented row,
// section and dashed cards, a tabs node's labels, a dag's children (its
// selected row's detail) and UiRow.meta_badges.
const RevisionSourceControl = 57

// RevisionPolicies adds the cross-agent permission policies' requests:
// list_policies and set_policies, answered with policies (ListPolicies,
// SetPolicies and Policies, Envelope 175 to 177).
const RevisionPolicies = 56

// RevisionRepoTrust adds the user's trust in repositories' command files:
// RepoTrust and RepoTrustInfo (Envelope 178 and 179), whose trust of a
// file that changed since it was shown is refused with CodeChanged.
const RevisionRepoTrust = 55

// RevisionRoutines adds a node's routines, read and changed through its
// daemon (ListRoutines, Routines and RoutineAction, Envelope 167 to 169),
// ForgeList.order, and ForgeItem.fork and ForgeItem.association.
const RevisionRoutines = 53

// RevisionCodeCheckpoints adds turn code checkpoints and code-inclusive
// rewind (GitRun ops list_checkpoints and restore_checkpoint).
const RevisionCodeCheckpoints = 53

// RevisionSessionHost adds the session host: subscribe_session (Envelope
// 170, HostSubscribed 171, HostEvent 172) for a front-end to follow a
// session's state and events with replay after a reconnect, and
// session_action (173, SessionActionResult 174) for its shared draft,
// prompts sent once, the prompt queue and approvals.
const RevisionSessionHost = 54

// RevisionCodexFastMode adds session-scoped Codex Fast Mode state and control:
// SessionInfo.fast_mode (field 44), AgentControls.fast_mode (field 4),
// ConfigureAgent.fast_mode (field 6), and Usage.fast_mode (field 11).
const RevisionCodexFastMode = 52

// RevisionAuthError adds SessionInfo.auth_error (field 42) and AuthError for
// surfacing host provider OAuth expiration and authentication failures with
// actionable re-login guidance.
const RevisionAuthError = 51

// RevisionGoalStatus adds unified Claude + Codex goal status tracking on
// SessionInfo.goal (field 43) and goal control via GoalAction (Envelope 166).
const RevisionGoalStatus = 51

// Kinds of a SessionInfo.AuthError.
const (
	AuthErrorOAuthExpired = "oauth_expired"
	AuthErrorProviderAuth = "provider_auth"
)

// RevisionAccountUsageAndRewind adds session-independent account quota
// polling (ReadAccountUsage, AccountUsage), non-destructive conversation
// rewind/fork (RewindSession), and AgentInfo.sign_in_note.
const RevisionAccountUsageAndRewind = 50

// RevisionPluginSurfacesAndWasm adds sidebar page and workspace tab block
// slots (PluginBlock.icon, PluginOpen tab intents, WatchBlock/BlockUpdate/
// BlockEvent instance and params), expanded UIBlock components (UiNode fields
// 41-46, UiDiffLine), and WebAssembly (.wasm) plugin runtimes.
const RevisionPluginSurfacesAndWasm = 49

// RevisionRemoteAgentSpawn adds cross-node project agent spawning and stopping
// (RelaySpawnAgent, RelayStopAgent), SessionInfo.parent_node_id, Node.projects,
// and AgentInfo.spawnable.
const RevisionRemoteAgentSpawn = 48

// RevisionConfigSync adds P2P CRDT replication of plugin registries, store
// installs, non-secret settings, and disabled states (SyncPluginConfig), as well
// as agent definitions/profiles, MCP servers, skill overrides, and prompt
// templates (SyncAgentConfig), plus Changed.config notifications.
const RevisionConfigSync = 47

// RevisionPluginGitAndChrome adds standalone panel chrome (WatchBlock.standalone,
// BlockUpdate.chrome), bundled first-party plugins (PluginInfo.bundled), the
// folder scope kind, UIBlock vocabulary extensions (UiNode fields 34-39,
// UiBadge, UiRow), gesture window intents (PluginDone.copy_text, PluginDone.open,
// PluginOpen), GitChanges.worktree, and the Git and Forge plugin Host APIs.
const RevisionPluginGitAndChrome = 46

// RevisionPluginAssist adds the decision and agents:ask Host API groups,
// PluginAgentAsk.kind, and the pill/chip/progress/scroll/tree_item/card
// variant tokens.
const RevisionPluginAssist = 45

// RevisionPluginRichUIv2 adds rich layout primitives (wrap, grid, split,
// collapsible, breadcrumb, tree, tree_item), declarative graph canvases
// (graph, UiGraphNode, UiGraphEdge), donut/pie charts, interactive markdown
// links, node variant/columns/ratio/fill fields, and plugin i18n locale fields
// on WatchBlock, BlockEvent, and PluginAction.
const RevisionPluginRichUIv2 = 44

// RevisionPluginDB adds sandboxed per-scope SQLite databases (mako.db / ctx.db)
// and P2P CRDT-synced tables replicated between mutually trusted peers.
const RevisionPluginDB = 43

// RevisionPluginScope adds scope declarations and runtime isolation for plugin
// blocks, tools, settings, and storage ("global", "space", "project", "session").
const RevisionPluginScope = 42

// Plugin scope kinds declared in plugin.toml and reported on PluginBlock,
// PluginTool, and PluginSetting (revision 42).
const (
	ScopeGlobal  = agentcli.ScopeGlobal
	ScopeSpace   = agentcli.ScopeSpace
	ScopeProject = agentcli.ScopeProject
	ScopeSession = agentcli.ScopeSession
)

// RevisionPluginRichUI adds card/scroll/textarea/tabs/table UI kinds,
// drag_group/drop_accept, plugin MCP tools, plugin logs/storage diagnostics,
// and mako.toast notices.
const RevisionPluginRichUI = 41

// RevisionUiDragDrop adds drag and drop to plugin and agent UI blocks:
// UiNode.drag and UiNode.drop, and BlockEvent kind "drop".
const RevisionUiDragDrop = 40

// RevisionTemplatesAndDecisions adds OpenSession model/effort/yolo overrides,
// RunAgentPrompt one-shot prompts, and local provider keys / RunDecision.
const RevisionTemplatesAndDecisions = 39

// RevisionAgentHomeAndModels adds ListAgentModels, InspectAgentHome, and
// MigrateAgentHome for dynamic agent model catalogs and Mako home isolation.
const RevisionAgentHomeAndModels = 38

// RevisionWatchFiles adds watch_files, which follows a node's files and
// folders as they change, for a window to show them as they are without
// reading them again and again.
const RevisionWatchFiles = 37

// RevisionSeen adds what the daemon numbers of a session's status:
// SessionInfo.state_seq, attention_seq and seen_seq, and SeeSession, which
// says the user has looked at it, so that every front-end shows a session
// unread, and tells of it, the same.
const RevisionSeen = 36

// RevisionPanels adds ListPanels, which a node let in, a phone, asks for
// the names, titles and kinds of the blocks the node's layout documents
// place and its agents show, routed by node_id.
const RevisionPanels = 35

// RevisionCodedErrors adds Error.args and the codes of the plugin
// store's refusals (CodeRegistryUnreachable, ...), which a front-end says
// in its user's language.
const RevisionCodedErrors = 34

// RevisionUiChart adds the UI vocabulary's chart node: UiNode.chart,
// series and labels, a line, bar or sparkline of a few series of numbers.
const RevisionUiChart = 33

// RevisionPluginGroups adds what the Host API's groups opened then show
// a front-end: Plugins.secrets and secrets_note, where the node keeps its
// plugins' secrets (the system's keychain, or a file when it has none);
// PluginInfo.agent_ask and agents_allowed, and the PluginAction ops
// allow_agent, deny_agent and forget_agents, for the agents a plugin
// asks to start; LayoutStage.plugin_id, and LayoutDecision allow and
// deny with option, for a plugin's change of the window layout.
const RevisionPluginGroups = 32

// RevisionKnownPublisher adds PluginListing's and PluginInstalled's
// previous_fingerprint, and PluginInstalled's fingerprint, saying that a plugin's ID was installed before
// by another publisher key, and the error code CodeNoPlugin.
const RevisionKnownPublisher = 31

// RevisionPeerBlocks adds node_id to WatchBlock, BlockEvent and
// ListAgentBlocks, and serves them to a node let in: a phone watches and
// acts on the blocks of the computer it shows, which it could already
// start sessions on.
const RevisionPeerBlocks = 30

// RevisionPluginStore adds registries and installing signed plugin
// packages from them: ListRegistries, RegistryAction, SearchPlugins,
// InstallPlugin, PluginInfo's installed, source, key, update and
// blocked, and the plugin state blocked.
const RevisionPluginStore = 29

// RevisionTemplates originally added the legacy template save approval
// (superseded by Approval kind "meta_prompt" and daemon-managed writes in
// RevisionMetaPrompts).
const RevisionTemplates = 28

// RevisionAgentUI adds the blocks agents show in the window (show_ui):
// agent:<session>/<id> on watch_block and block_event, ListAgentBlocks,
// Changed.agent_blocks, BlockUpdate.session_id, agent and gone, and
// BlockEvent.values, the fields of a form.
const RevisionAgentUI = 27

// RevisionPlugins adds plugins, run by a node's daemon: ListPlugins,
// PluginAction, WatchBlock with the trees of their blocks, BlockEvent, and
// Changed.plugins.
const RevisionPlugins = 26

// RevisionPeerWorkspace adds edits of the workspace given by a node let in,
// Workspace.to_node routing one to another node, and Node.workspace_digest:
// a phone, which lets no one in, shows and edits the workspace of a
// computer that lets it in.
const RevisionPeerWorkspace = 25

// RevisionWindowLayouts adds the window layout documents' changes an agent
// asks for, held on the node until the user allows and keeps them:
// Workspace.stage, LayoutDecision, and approvals of kind layout.
const RevisionWindowLayouts = 24

// RevisionWorkspaceCRDT adds Workspace.state and digest: the workspace as
// a CRDT the daemon merges field by field, a front-end giving it deltas
// and the daemons their whole states, and the projects coming of it.
// Daemons share the workspace only with peers of this revision or later.
const RevisionWorkspaceCRDT = 23

// RevisionWorkspaceOf adds GetWorkspace.node_id: the workspace another
// node holds, read to copy its spaces.
const RevisionWorkspaceOf = 22

// RevisionSleep adds SleepSession: a resting agent's program stopped, to
// resume its conversation when it is next attached.
const RevisionSleep = 21

// RevisionApprovalOptions adds what an approval's call does and the ways
// it may be allowed besides once: Approval.kind and options, chosen by
// AnswerApproval.option; a plan put to the user, kind "exit_plan".
const RevisionApprovalOptions = 20

// RevisionDialogs adds the dialogs of options an agent's terminal shows
// where no hook holds them, SessionInfo.dialog, picked by AnswerDialog.
const RevisionDialogs = 20

// RevisionControls adds what of an agent may be set from a front-end,
// SessionInfo.controls, set by ConfigureAgent.
const RevisionControls = 20

// RevisionQuestions adds the questions a question tool asks, answered in
// the window: Approval.questions answered with AnswerApproval.answers,
// ChatMessage.questions, and AnswerQuestion.
const RevisionQuestions = 19

// RevisionLinks adds how a daemon's link to each node stands, Node's
// link, link_error and relink_at, and Access's "relink"; and FileOp's
// "copy".
const RevisionLinks = 18

// RevisionLiveChat adds WatchChat: a conversation followed as its log
// grows and its agent's reply streams.
const RevisionLiveChat = 17

// RevisionProjects adds SetProjects: projects of several folders, which
// the daemon's agents share as one project.
const RevisionProjects = 16

// RevisionProjectAgents adds the read-only project agent monitor.
const RevisionProjectAgents = 15

// RevisionTransfers is the first revision whose daemon moves files in
// pieces (ReadFile.raw, WriteFile.offset) and opens tunnels.
const RevisionTransfers = 7

// RevisionSend is the first revision whose daemon takes send, typing into
// a session without an attach, and holds approvals for a watch that asks.
const RevisionSend = 8

// RevisionRoutes is the first revision whose daemon says how it reaches
// each node (Node.hops, Node.via) and passes requests on to nodes that
// let in the nodes that let it in.
const RevisionRoutes = 9

// RevisionDevices is the first revision whose daemon lists the devices
// attached to it, lends them, and borrows others' (docs/devices.md).
const RevisionDevices = 10

// RevisionDeviceListen is the first revision whose daemon listens on its
// loopback for a device's borrower (device_listen), as adb reverse needs.
const RevisionDeviceListen = 11

// RevisionCommands is the first revision whose daemon lists the slash
// commands a session's agent takes (list_commands).
const RevisionCommands = 13

// RevisionAgentChat is the first revision whose daemon reads the
// conversation of a session's subagent (ReadChat.agent).
const RevisionAgentChat = 14

// AgentStatus is what an agent's own hooks last said it is doing,
// SessionInfo.Status.
type AgentStatus = string

const (
	AgentIdle    AgentStatus = "idle"    // at its prompt, nothing asked of it
	AgentWorking AgentStatus = "working" // on a turn the user gave it
	AgentWaiting AgentStatus = "waiting" // asking the user, an approval or a question
	AgentDone    AgentStatus = "done"    // finished its turn
	// AgentCompacting is at work compacting its conversation.
	AgentCompacting AgentStatus = "compacting"
	// AgentError is a program-reported failure (e.g. OSC 7501 state=error).
	AgentError AgentStatus = "error"
)

// AtWork reports whether an agent of status is at work: on a turn, or
// compacting.
func AtWork(status AgentStatus) bool { return status == AgentWorking || status == AgentCompacting }

// Decisions of an AnswerApproval.
const (
	DecisionAllow    = agentcli.DecisionAllow
	DecisionDeny     = agentcli.DecisionDeny
	DecisionTerminal = agentcli.DecisionTerminal // ask in the terminal, as without mako
)

// RGBA packs a colour as AgentInfo.Color holds it, 0xRRGGBBAA.
func RGBA(r, g, b, a uint8) uint32 {
	return uint32(r)<<24 | uint32(g)<<16 | uint32(b)<<8 | uint32(a)
}

// Channels unpacks AgentInfo.Color.
func (a *AgentInfo) Channels() (r, g, b, alpha uint8) {
	c := a.GetColor()
	return uint8(c >> 24), uint8(c >> 16), uint8(c >> 8), uint8(c)
}

// Caps are what mako follows of an agent, SessionInfo.Caps and AgentInfo.Caps:
// bits 0..7 are static driver/backend capabilities, bits 8..11 and 17 are
// dynamic per-session capabilities (owned exclusively by Session.SetDynamicCaps),
// and bits 12..16 are node-level AgentInfo launch/execution capabilities.
const (
	CapChat         uint32 = 1 << iota // its conversation reads from a log: chat, usage
	CapHooks                           // its hooks report: status, approvals
	CapSubAgents                       // the subagents its calls start are followed
	CapAnswerKeys                      // its questions are answered by AnswerQuestion
	CapSideQuestion                    // its terminal or bridge answers side questions (/btw) natively
	CapDirectSSH                       // direct-SSH PTY managed locally with no remote makod (no chat/hooks)
	CapACP                             // new sessions use ACP rather than an interactive terminal
	CapOMPRPC                          // new sessions use OMP native RPC

	// Dynamic per-session capabilities (revision 77, bits 8..11).
	CapRewind            // arbitrary user-turn conversation rewind (requires fullHistory by default)
	CapRewindByMessageID // partial-history rewind using ChatMessage.Id
	CapRewindFresh       // fresh restart from user turn index 0 (fullHistory && userTurnIndex == 0)
	CapForkTip           // clone the current conversation tip into a new session (RewindSession.fork_tip = true)

	// Node-level AgentInfo launch/execution capabilities (revision 77, bits 12..16).
	CapLaunchFastFlag   // supports FastFlag at launch
	CapCommitSignature  // supports CommitSignatureFlag at launch
	CapAgentsMDFallback // supports AgentsMDFallbackFlag at launch
	CapAutoMemory       // supports AutoMemoryFlag at launch
	CapNoToolsOneShot   // guarantees zero-tool one-shot execution (SupportsNoToolsOneShot)

	// Dynamic per-session goal capability (revision 78, bit 17).
	CapGoal // session backend supports setting/managing goals via GoalAction

	// Dynamic per-session mid-turn queue/steer capability (revision 88, bit 18).
	CapQueueSteer // session backend supports distinct Queue vs Steer submission while working
)

// Modes reported on SideQuestionAnswer.Mode.
const (
	SideQuestionModeNative    = "native"
	SideQuestionModeAppServer = "appserver"
	SideQuestionModeFallback  = "fallback"
	SideQuestionModeOMP       = "omp"
	// SideQuestionModeFork is the agent's mod forking its own conversation.
	SideQuestionModeFork = "fork"
)

// The kinds of tool, ChatMessage.Kind: what a tool does, whatever its agent
// calls it. A call of a known kind carries its arguments in one form for
// the kind, whatever its agent writes, as a JSON object of these fields,
// each optional:
//
//	shell      command, cwd, description
//	patch      patch: files changed, in Codex's patch format
//	edit       path, old, new
//	multiedit  path, edits: [{old, new}]
//	write      path, content
//	read       path, offset (its first line, from 1), limit
//	search     pattern, path, glob, type, mode
//	todo, plan explanation, items: [{text, status: pending, in_progress, completed}]
//	fetch      url, prompt
//	websearch  query, allowed_domains, blocked_domains
//	task       description, prompt, agent (the sort of agent)
//	spawn      agent, profile, name, node, prompt: an agent session mako
//	           starts for the caller (its spawn_agent tool)
//	message    to, text: a message mako delivers to another session (its
//	           send_message tool)
//	question   question, options: [string] (the first question's), and
//	           questions: [{question, header, options: [{label,
//	           description}], multiSelect}]
//
// and what it gave back as the tool's own output, without what the agent
// wraps it in: a read's text without line numbers, a command's output
// without a header and its exit code apart, in ChatMessage.ExitCode.
const (
	ToolShell      = "shell"
	ToolPatch      = "patch" // a patch in its own format, as Codex's apply_patch
	ToolEdit       = "edit"
	ToolMultiEdit  = "multiedit"
	ToolWrite      = "write"
	ToolRead       = "read"
	ToolSearch     = "search"
	ToolTodo       = "todo" // a todo list, as Claude's TodoWrite
	ToolPlan       = "plan" // a plan's steps, as Codex's update_plan
	ToolFetch      = "fetch"
	ToolWebSearch  = "websearch"
	ToolTask       = "task"        // starts a subagent
	ToolSpawn      = "spawn"       // starts an agent session through mako (spawn_agent)
	ToolMessage    = "message"     // sends another session a message through mako (send_message)
	ToolQuestion   = "question"    // asks the user
	ToolExitPlan   = "exit_plan"   // puts a plan to the user, as Claude's ExitPlanMode
	ToolLayout     = "layout"      // changes a window layout document; see LayoutStage
	ToolMetaPrompt = "meta_prompt" // saves a meta prompt on the daemon (save_meta_prompt)
	ToolSecret     = "secret"      // asks the user for a secret, sealed to Approval.secret_pub
	ToolCommand    = "command"     // what a slash command the user typed printed
	ToolSummary    = "summary"     // the summary a compaction leaves

	// ToolProjectMessage has an agent write to those of another project: the
	// approval has the messages Mako holds until the user allows it.
	ToolProjectMessage = "project_message"

	// ToolProjectStart has an agent start one in another project: the approval
	// has where and how, and nothing runs until the user allows it.
	ToolProjectStart = "project_start"
)

// How a BackgroundTask ended, as BackgroundTask.status says.
const (
	TaskCompleted = "completed"
	TaskFailed    = "failed"
	TaskKilled    = "killed"
	// TaskStopped is a task its agent's process did not outlive, of which
	// the log says no end.
	TaskStopped = "stopped"
)

// Normalized states, reasons, and actions for GoalStatus and GoalAction.
const (
	GoalActive      = "active"
	GoalInactive    = "inactive"
	GoalUnavailable = "unavailable"

	GoalReasonNone        = "none"
	GoalReasonCleared     = "cleared"
	GoalReasonCompleted   = "completed"
	GoalReasonMalformed   = "malformed"
	GoalReasonUnsupported = "unsupported"

	GoalActionSet    = "set"
	GoalActionEdit   = "edit"
	GoalActionClear  = "clear"
	GoalActionPause  = "pause"
	GoalActionResume = "resume"
	GoalActionDrop   = "drop"
)

// Active reports whether g describes an active goal with an objective.
func (g *GoalStatus) Active() bool {
	return g != nil && g.GetStatus() == GoalActive && strings.TrimSpace(g.GetText()) != ""
}

// SameGoal reports whether a and b represent the same goal state, ignoring
// ObservedAt so duplicate notifications or repeated log reads for the same
// revision do not cause redundant session updates.
func SameGoal(a, b *GoalStatus) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.GetSource() == b.GetSource() &&
		a.GetStatus() == b.GetStatus() &&
		a.GetReason() == b.GetReason() &&
		a.GetText() == b.GetText() &&
		a.GetProviderStatus() == b.GetProviderStatus() &&
		a.GetSourceSessionId() == b.GetSourceSessionId() &&
		a.GetSourceRevision() == b.GetSourceRevision() &&
		a.GetCanEdit() == b.GetCanEdit() &&
		a.GetCanClear() == b.GetCanClear() &&
		a.GetCanPause() == b.GetCanPause() &&
		a.GetCanDrop() == b.GetCanDrop()
}

// RunningTasks is how many of a session's background tasks run.
func (x *SessionInfo) RunningTasks() int {
	n := 0
	for _, t := range x.GetTasks() {
		if t.GetRunning() {
			n++
		}
	}
	return n
}

// The windows of the limits agents name, in minutes.
const (
	FiveHours = 5 * 60
	Week      = 7 * 24 * 60
)

// IsZero reports whether nothing is counted; nil counts nothing.
func (u *Usage) IsZero() bool { return proto.Size(u) == 0 }

// Merge takes what r says over what u says: the window and each limit r
// names.
func (u *Usage) Merge(r *Usage) {
	if r.GetWindow() != 0 {
		u.Window = r.GetWindow()
	}
	if u.Input == 0 && u.Output == 0 && (r.GetInput() != 0 || r.GetOutput() != 0) {
		u.Input = r.GetInput()
		u.Output = r.GetOutput()
	}
	if u.Context == 0 && r.GetContext() != 0 {
		u.Context = r.GetContext()
	}
	if u.Model == "" && r.GetModel() != "" {
		u.Model = r.GetModel()
	}
	if u.Effort == "" && r.GetEffort() != "" {
		u.Effort = r.GetEffort()
	}
	if u.OrchestratorPlanner == "" && r.GetOrchestratorPlanner() != "" {
		u.OrchestratorPlanner = r.GetOrchestratorPlanner()
	}
	if u.OrchestratorExecutor == "" && r.GetOrchestratorExecutor() != "" {
		u.OrchestratorExecutor = r.GetOrchestratorExecutor()
	}
	if u.PermissionMode == "" && r.GetPermissionMode() != "" {
		u.PermissionMode = r.GetPermissionMode()
	}
	if u.FastMode == nil && r != nil && r.FastMode != nil {
		u.FastMode = new(*r.FastMode)
	}
	if r.GetCostUsd() > 0 {
		u.CostUsd = r.GetCostUsd()
	}
	for _, l := range r.GetLimits() {
		u.SetLimit(l)
	}
}

// OverlayLive overlays a running session's live reported state r onto
// transcript usage u. Live control fields (model, effort, permission_mode,
// fast_mode), window, cost, and rate limits take precedence over the
// historical transcript values, while token counts from r only fill in when
// the transcript reported none.
func (u *Usage) OverlayLive(r *Usage) {
	if r == nil {
		return
	}
	if r.GetWindow() != 0 {
		u.Window = r.GetWindow()
	}
	if u.Input == 0 && u.Output == 0 && (r.GetInput() != 0 || r.GetOutput() != 0) {
		u.Input = r.GetInput()
		u.Output = r.GetOutput()
	}
	if u.Context == 0 && r.GetContext() != 0 {
		u.Context = r.GetContext()
	}
	if r.GetModel() != "" {
		u.Model = r.GetModel()
	}
	if r.GetEffort() != "" {
		u.Effort = r.GetEffort()
	}
	if r.GetOrchestratorPlanner() != "" {
		u.OrchestratorPlanner = r.GetOrchestratorPlanner()
	}
	if r.GetOrchestratorExecutor() != "" {
		u.OrchestratorExecutor = r.GetOrchestratorExecutor()
	}
	if r.GetPermissionMode() != "" {
		u.PermissionMode = r.GetPermissionMode()
	}
	if r.FastMode != nil {
		u.FastMode = new(*r.FastMode)
	}
	if r.GetCostUsd() > 0 {
		u.CostUsd = r.GetCostUsd()
	}
	for _, l := range r.GetLimits() {
		u.SetLimit(l)
	}
}

// Apply updates u with a newer live report r: every field r reports replaces
// what u previously held, while fields r leaves out stay as they were.
func (u *Usage) Apply(r *Usage) {
	if r == nil {
		return
	}
	if r.GetWindow() != 0 {
		u.Window = r.GetWindow()
	}
	if r.GetInput() != 0 || r.GetOutput() != 0 {
		u.Input = r.GetInput()
		u.Output = r.GetOutput()
	}
	if r.GetCachedInput() != 0 {
		u.CachedInput = r.GetCachedInput()
	}
	if r.GetContext() != 0 {
		u.Context = r.GetContext()
	}
	if r.GetModel() != "" {
		u.Model = r.GetModel()
	}
	if r.GetEffort() != "" {
		u.Effort = r.GetEffort()
	}
	if r.GetOrchestratorPlanner() != "" {
		u.OrchestratorPlanner = r.GetOrchestratorPlanner()
	}
	if r.GetOrchestratorExecutor() != "" {
		u.OrchestratorExecutor = r.GetOrchestratorExecutor()
	}
	if r.GetPermissionMode() != "" {
		u.PermissionMode = r.GetPermissionMode()
	}
	if r.FastMode != nil {
		u.FastMode = new(*r.FastMode)
	}
	if r.GetCostUsd() > 0 {
		u.CostUsd = r.GetCostUsd()
	}
	for _, l := range r.GetLimits() {
		u.SetLimit(l)
	}
}

// SetLimit records l in place of the limit of the same window, keeping
// the shortest window first. It changes u's list, not the limits in it.
func (u *Usage) SetLimit(l *RateLimit) {
	limits := slices.DeleteFunc(slices.Clone(u.Limits), func(o *RateLimit) bool { return o.GetMinutes() == l.GetMinutes() })
	i, _ := slices.BinarySearchFunc(limits, l.GetMinutes(), func(o *RateLimit, m int64) int { return cmp.Compare(o.GetMinutes(), m) })
	u.Limits = slices.Insert(limits, i, l)
}

// How a daemon and a node stand, as Standing says from the node's record
// in the daemon's list_nodes.
const (
	StandingSelf = "self" // the daemon itself
	StandingBoth = "both" // each lets the other in
	StandingUs   = "us"   // the node lets the daemon in
	StandingVia  = "via"  // the daemon reaches it through nodes that let it in
	StandingThem = "them" // the daemon lets the node in
	StandingNone = "none"
)

// How a daemon's IVNP link to a node stands, as Node's link says.
const (
	LinkUp      = "up"
	LinkLinking = "linking" // a first try, or one asked for, is under way
	LinkDown    = "down"    // waiting to try again, or retrying after failures
)

// Outdated reports whether n's daemon is known to be from an older build
// than this one. A daemon says its revision in its state, which goes only
// to a peer it lets in or that lets it in: a node that has sent none, as
// one linked that neither side lets in, or one only discovered, reads as
// not known rather than as old. Outdated is only for telling the user a
// peer is behind; feature-specific revision gates fail closed when a peer's
// revision is unknown.
func (n *Node) Outdated() bool {
	rev := n.GetRevision()
	return rev > 0 && rev < Revision
}

// Standing is how the daemon that listed n stands with it.
func (n *Node) Standing() string {
	switch {
	case n.GetSource() == "self":
		return StandingSelf
	case n.GetTrusted() && n.GetTrustsUs():
		return StandingBoth
	case n.GetTrustsUs():
		return StandingUs
	case n.GetVia() != "":
		return StandingVia
	case n.GetTrusted():
		return StandingThem
	}
	return StandingNone
}

// Platform names the system n runs on and its processor, as "macOS
// arm64" or "Linux x86-64", or "" for a node that did not say.
func (n *Node) Platform() string {
	os := map[string]string{
		"darwin": "macOS", "linux": "Linux", "windows": "Windows", "android": "Android",
		"ios": "iOS", "freebsd": "FreeBSD", "openbsd": "OpenBSD", "netbsd": "NetBSD",
	}[n.GetOs()]
	if os == "" {
		os = n.GetOs()
	}
	arch := map[string]string{"amd64": "x86-64", "386": "x86"}[n.GetArch()]
	if arch == "" {
		arch = n.GetArch()
	}
	return strings.TrimSpace(os + " " + arch)
}

// A LayoutStage's phases, a LayoutDecision's decisions, and the options a
// layout approval offers besides allowing it once: for the document the
// space uses, or for every document, from then on on this node.
const (
	LayoutApprove     = "approve"
	LayoutKeep        = "keep"
	LayoutRevert      = "revert"
	LayoutForget      = "forget"
	LayoutAllowSpace  = "space"
	LayoutAllowAlways = "always"
)

// LiveBlock.Kind values beyond the core reply stream ("text", "thinking",
// "tool"). Older front-ends ignore unknown kinds cleanly.
const (
	// LiveKindSuggestion carries an agent CLI's inline ghost text prompt
	// suggestion (e.g. Claude Code's post-turn prompt suggestion) in
	// LiveBlock.Text for the Chat composer to show as dimmed ghost text.
	LiveKindSuggestion = "suggestion"
)

// WorktreeSetupStatus.State values (revision 64).
const (
	WorktreeSetupQueued      = "queued"
	WorktreeSetupRunning     = "running"
	WorktreeSetupDone        = "done"
	WorktreeSetupFailed      = "failed"
	WorktreeSetupCanceled    = "canceled"
	WorktreeSetupInterrupted = "interrupted"
	WorktreeSetupSkipped     = "skipped"
)

// PromoteToWorktreeResult.Mode values (revision 64).
const (
	PromoteModeNative  = "native"
	PromoteModeHandoff = "handoff"
	PromoteModeFresh   = "fresh"
	PromoteModeStopped = "stopped"
)

// ResolveWorktreeLeftover.Action values (revision 80).
const (
	LeftoverActionResumeMove = "resume_move"
	LeftoverActionKeep       = "keep"
	LeftoverActionRetire     = "retire"
)

// TrimPromptSpace trims only ASCII horizontal/vertical prompt boundary
// whitespace (' ', '\t', '\n', '\r') so Go and Kotlin/JVM clients agree on
// every Unicode input (including U+0085 NEL, U+001C FS, U+00A0 NBSP).
func TrimPromptSpace(s string) string {
	return strings.Trim(s, " \t\n\r")
}

// PromptSHA256 returns the canonical lowercase hex SHA-256 hash of a user
// prompt normalized for BranchSessionFromTurn anchor verification across Go
// and Android clients.
func PromptSHA256(text string) string {
	norm := TrimPromptSpace(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}
