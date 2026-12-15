package acpbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/acp-go/acp1"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

const acpListSessionsProbeTime = 20 * time.Second

// ListExternalSessions runs a short-lived, read-only ACP probe against a
// configured ACP agent (stdio subprocess or endpoint) and queries its persisted
// sessions via ACP session/list.
func (m *Manager) ListExternalSessions(
	ctx context.Context,
	agentName string,
	cwd string,
	configured map[string]agentspec.Agent,
) ([]acpproto.ExternalSession, string, error) {
	agentName = strings.TrimSpace(agentName)
	if agentName == "" {
		return nil, "", errors.New("acp session/list: agent name is required")
	}
	launch, err := agentspec.ResolveWith(agentName, "", nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil {
		return nil, "", err
	}
	if !launch.IsACP() {
		return nil, "", fmt.Errorf("agent %q is not configured as an ACP agent", agentName)
	}
	verPref, err := launch.ACP.EffectiveVersion()
	if err != nil {
		return nil, "", err
	}

	probeCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, acpListSessionsProbeTime)
		defer cancel()
	}

	if m.resolveLaunchSecretsFn != nil {
		if err := m.resolveLaunchSecretsFn(probeCtx, agentName, configured, &launch); err != nil {
			return nil, "", err
		}
	}

	var cleanCwd string
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		abs, aerr := filepath.Abs(trimmed)
		if aerr != nil {
			return nil, "", fmt.Errorf("invalid cwd %q: %w", trimmed, aerr)
		}
		cleanCwd = filepath.Clean(abs)
	}

	tempDir, err := os.MkdirTemp("", "mako-acp-list-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(tempDir)

	workDir := tempDir
	roots := []string{tempDir}
	if cleanCwd != "" {
		if fi, serr := os.Stat(cleanCwd); serr == nil && fi.IsDir() {
			workDir = cleanCwd
			roots = []string{cleanCwd, tempDir}
		}
	}

	var sandboxHome string
	if m.sandboxer != nil {
		sandboxHome, err = m.sandboxer.SandboxHome(agentName, &launch)
		if err != nil {
			return nil, "", err
		}
	}

	probeID := "acp-list-" + bridgehost.NewUUID()
	var box *sandbox.Spec
	if launch.Sandbox != "" {
		if m.sandboxer == nil {
			return nil, "", errors.New("acp session/list probe: sandboxer unavailable")
		}
		spec, removeTemp, serr := m.sandboxer.NewSandbox(probeID, agentName, launch.Sandbox, roots, sandboxHome, &launch.Launch)
		if serr != nil {
			return nil, "", serr
		}
		defer removeTemp()
		box = spec
	}

	parentCtx := m.runtime().LifetimeOr(context.Background())
	bridgeCtx, bridgeCancel := context.WithCancel(parentCtx)
	stopGuard := context.AfterFunc(probeCtx, bridgeCancel)
	defer func() {
		stopGuard()
		bridgeCancel()
	}()

	b := &Bridge{
		mgr:           m,
		sessionID:     probeID,
		agentName:     agentName,
		project:       workDir,
		roots:         roots,
		launch:        launch,
		box:           box,
		stderr:        newACPStderrTail(acpMaxStderrTailSize, nil),
		ctx:           bridgeCtx,
		cancel:        bridgeCancel,
		procExited:    make(chan struct{}),
		tools:         map[string]*acpToolState{},
		v2Terms:       map[string]*strings.Builder{},
		v2TermCodes:   map[string]*int32{},
		v1Queue:       make(chan acpQueuedPrompt, 1),
		terms:         map[acp1.TerminalID]*acpManagedTerminal{},
		releasedTerms: map[acp1.TerminalID]acpTerminalSnapshot{},
	}

	// Strictly read-only probe: never enable client fs/* or terminal/* callbacks.
	ra, protoVer, err := b.SpawnAndInitialize(bridgeCtx, verPref, false, false)
	if err != nil {
		b.killTrackedProcess()
		return nil, "", err
	}
	b.applyMu.Lock()
	b.agent = ra
	b.protoVersion = protoVer
	b.applyMu.Unlock()
	defer func() {
		_ = b.Close()
		_ = ra.Wait()
	}()

	if authMethod := strings.TrimSpace(acpAuthMethod(launch.ACP)); authMethod != "" {
		if err := b.authenticate(probeCtx, authMethod); err != nil {
			return nil, "", fmt.Errorf("acp authenticate %q: %w", authMethod, err)
		}
	}

	sessions, err := acpproto.ListSessions(probeCtx, ra, cleanCwd)
	if err != nil {
		return nil, protoVer, err
	}
	return sessions, protoVer, nil
}
