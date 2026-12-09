package daemon

import (
	"context"

	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// codexMgr returns the daemon's lazily initialized Codex bridge manager.
func (d *Daemon) codexMgr() *codexbridge.Manager {
	d.codexOnce.Do(func() {
		d.codex = codexbridge.NewManager(codexbridge.ManagerConfig{
			Store:   d.storeSessions(),
			Probes:  &d.probes,
			Hooks:   d.bridgeHooks(),
			Runtime: d.bridgeRuntime,
		})
	})
	return d.codex
}

func (d *Daemon) codexBridge(sessionID string) *codexbridge.Bridge {
	return d.codexMgr().Get(sessionID)
}

func (d *Daemon) attachCodexBridge(s *session.Session, b *codexbridge.Bridge) {
	d.codexMgr().Attach(s, b)
}

func (d *Daemon) closeAllCodexBridges() {
	d.codexMgr().CloseAll()
}

func (d *Daemon) detachAllCodexBridges() {
	d.codexMgr().DetachAll()
}

func (d *Daemon) supportsCodexAppServer(ctx context.Context, cl launchgate.CheckedLaunch, program string) bool {
	return d.codexMgr().SupportsAppServer(ctx, cl, program)
}

func (d *Daemon) prepareCodexAppServer(
	ctx context.Context,
	sessionID string,
	cl launchgate.CheckedLaunch,
	conversationID, transcriptPath *string,
) (launchgate.CheckedLaunch, *codexbridge.Bridge, func()) {
	return d.codexMgr().Prepare(ctx, sessionID, cl, conversationID, transcriptPath)
}

func (d *Daemon) prepareCodexAppServerWithCore(
	ctx context.Context,
	sessionID string,
	cl launchgate.CheckedLaunch,
	run *sessionstore.Run,
	conversationID, transcriptPath *string,
	coreOpts codexbridge.CoreOptions,
) (launchgate.CheckedLaunch, *codexbridge.Bridge, func()) {
	return d.codexMgr().PrepareWithCore(ctx, sessionID, cl, run, conversationID, transcriptPath, coreOpts)
}

func (d *Daemon) reattachCodexBridge(
	ctx context.Context,
	s *session.Session,
	info *protocol.SessionInfo,
	meta corewire.Metadata,
	coreClient *core.Client,
	cfg *codexbridge.ServerLaunchConfig,
) (*codexbridge.Bridge, error) {
	return d.codexMgr().Reattach(ctx, s, info, meta, coreClient, cfg)
}

func (d *Daemon) restartManagedCodexServer(
	ctx context.Context,
	cfg codexbridge.ServerLaunchConfig,
	prevThreadID string,
	overrides codexbridge.RestartOverrides,
) (*codexbridge.RestartOutcome, error) {
	return d.codexMgr().RestartManagedServer(ctx, cfg, prevThreadID, overrides)
}

func (d *Daemon) sandboxedTUI(box *sandbox.Spec, tuiCmd []string) ([]string, error) {
	return d.codexMgr().SandboxedTUI(box, tuiCmd)
}

func (d *Daemon) deliverViaCodexBridgeStatus(ctx context.Context, sessionID, text string) (DeliveryStatus, error) {
	return d.codexMgr().DeliverStatus(ctx, sessionID, text)
}

func (d *Daemon) deliverViaCodexBridge(ctx context.Context, sessionID, text string) bool {
	return d.codexMgr().Deliver(ctx, sessionID, text)
}

func (d *Daemon) abortCodexTurn(ctx context.Context, s *session.Session, b *codexbridge.Bridge, opts codexbridge.AbortOptions) codexbridge.AbortResult {
	return d.codexMgr().AbortTurn(ctx, s, b, opts)
}

func (d *Daemon) forceRestartCodexBridge(s *session.Session, b *codexbridge.Bridge) (bool, error) {
	return d.codexMgr().ForceRestart(s, b)
}
