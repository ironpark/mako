package daemon

import (
	"context"
	"encoding/json"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// bridgeRuntime snapshots the daemon-wide values a bridge runtime reads.
func (d *Daemon) bridgeRuntime() bridgehost.RuntimeConfig {
	run, runErr := d.runDir()
	cfgDir, cfgErr := d.configDir()
	stage, stageErr := d.stageRoot()
	return bridgehost.RuntimeConfig{
		Lifetime:            d.ctx,
		Log:                 d.log,
		RunDir:              run,
		RunDirErr:           runErr,
		ConfigDir:           cfgDir,
		ConfigDirErr:        cfgErr,
		StageRoot:           stage,
		StageRootErr:        stageErr,
		CoreBinary:          d.coreBinary,
		CoreBuildHash:       d.coreBuildHash,
		IsolateHome:         d.isolateHome(),
		Confinement:         d.workspaceSandbox(),
		MaxDetachedLogBytes: d.maxDetachedLogBytes(),
	}
}

// bridgeHooks are the daemon-global side effects bridges trigger.
func (d *Daemon) bridgeHooks() bridgehost.Hooks {
	h := daemonBridgeHooks{d}
	return bridgehost.Hooks{Live: h, Approvals: h, Secrets: h, Conversations: h, Turns: h}
}

// daemonBridgeHooks implements every bridgehost hook on the daemon.
type daemonBridgeHooks struct{ d *Daemon }

func (h daemonBridgeHooks) TakeLive(p bridgehost.LivePost) bool { return h.d.live.take(p) }
func (h daemonBridgeHooks) NotifyLiveChanged(sessionID string)  { h.d.live.notifyChanged(sessionID) }
func (h daemonBridgeHooks) ClearLive(sessionID string)          { h.d.live.clear(sessionID) }
func (h daemonBridgeHooks) SetSuggestion(sessionID, text string) {
	h.d.live.setSuggestion(sessionID, text)
}
func (h daemonBridgeHooks) ClearSuggestion(sessionID string)      { h.d.live.clearSuggestion(sessionID) }
func (h daemonBridgeHooks) AbortApprovals(sessionID string)       { h.d.approvals.abortSession(sessionID) }
func (h daemonBridgeHooks) CancelApprovals(sessionID string)      { h.d.approvals.cancelSession(sessionID) }
func (h daemonBridgeHooks) AbortSecretAsks(sessionID string)      { h.d.secretAsks.abortSession(sessionID) }
func (h daemonBridgeHooks) EndSessionSecrets(sessionID string)    { h.d.endSessionSecrets(sessionID) }
func (h daemonBridgeHooks) RefreshActivity(s *session.Session)    { h.d.refreshActivity(s) }
func (h daemonBridgeHooks) TurnDone(s *session.Session)           { h.d.turnDoneHooks(s) }
func (h daemonBridgeHooks) RefreshDynamicCaps(s *session.Session) { h.d.refreshSessionDynamicCaps(s) }
func (h daemonBridgeHooks) EndTurn(sessionID string, seq int64)   { h.d.turns.end(sessionID, seq) }
func (h daemonBridgeHooks) BindExecTokens(sessionID string, ref sessionstore.ExecRef) {
	h.d.bindSessionTokensToExec(sessionID, ref)
}
func (h daemonBridgeHooks) CheckpointTurn(ctx context.Context, s *session.Session, seq int64, ev agent.Event) {
	h.d.checkpointTurn(ctx, s, seq, ev)
}
func (h daemonBridgeHooks) SetAutoTitle(run *sessionstore.Run, sessionID, title string) {
	h.d.setSessionAutoTitleForRun(run, sessionID, title)
}
func (h daemonBridgeHooks) BindConversation(s *session.Session, id, path string) error {
	return h.d.bindConversation(s, id, path)
}
func (h daemonBridgeHooks) AskApproval(
	ctx context.Context,
	s *session.Session,
	tool, kind, detail string,
	input json.RawMessage,
	options []*protocol.ApprovalOption,
) bridgehost.ApprovalAnswer {
	return h.d.approvals.askACP(ctx, s, tool, kind, detail, input, options)
}

func truncateUTF8(s string, maxBytes int) string     { return bridgehost.TruncateUTF8(s, maxBytes) }
func truncateUTF8Tail(s string, maxBytes int) string { return bridgehost.TruncateUTF8Tail(s, maxBytes) }
