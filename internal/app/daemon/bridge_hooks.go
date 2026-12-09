package daemon

import (
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

// bridgeRuntime snapshots the daemon-wide values a bridge runtime reads.
func (d *Daemon) bridgeRuntime() bridgehost.RuntimeConfig {
	run, err := d.runDir()
	return bridgehost.RuntimeConfig{
		Lifetime:    d.ctx,
		Log:         d.log,
		RunDir:      run,
		RunDirErr:   err,
		Confinement: d.workspaceSandbox(),
	}
}

// bridgeHooks are the daemon-global side effects bridges trigger.
func (d *Daemon) bridgeHooks() bridgehost.Hooks {
	h := daemonBridgeHooks{d}
	return bridgehost.Hooks{Live: h, Approvals: h, Secrets: h, Conversations: h, Turns: h}
}

// daemonBridgeHooks implements every bridgehost hook on the daemon.
type daemonBridgeHooks struct{ d *Daemon }

func (h daemonBridgeHooks) TakeLive(p bridgehost.LivePost) bool   { return h.d.live.take(p) }
func (h daemonBridgeHooks) NotifyLiveChanged(sessionID string)    { h.d.live.notifyChanged(sessionID) }
func (h daemonBridgeHooks) ClearLive(sessionID string)            { h.d.live.clear(sessionID) }
func (h daemonBridgeHooks) AbortApprovals(sessionID string)       { h.d.approvals.abortSession(sessionID) }
func (h daemonBridgeHooks) AbortSecretAsks(sessionID string)      { h.d.secretAsks.abortSession(sessionID) }
func (h daemonBridgeHooks) EndSessionSecrets(sessionID string)    { h.d.endSessionSecrets(sessionID) }
func (h daemonBridgeHooks) RefreshActivity(s *session.Session)    { h.d.refreshActivity(s) }
func (h daemonBridgeHooks) TurnDone(s *session.Session)           { h.d.turnDoneHooks(s) }
func (h daemonBridgeHooks) RefreshDynamicCaps(s *session.Session) { h.d.refreshSessionDynamicCaps(s) }
func (h daemonBridgeHooks) BindConversation(s *session.Session, id, path string) error {
	return h.d.bindConversation(s, id, path)
}
