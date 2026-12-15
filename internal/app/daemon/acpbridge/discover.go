package acpbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/acp-go/acp1"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

const (
	acpListSessionsProbeTime   = 20 * time.Second
	maxConcurrentACPListProbes = 4
)

type acpListSessionsFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	sessions []acpproto.ExternalSession
	protoVer string
	err      error
}

func cloneExternalSessions(in []acpproto.ExternalSession) []acpproto.ExternalSession {
	if len(in) == 0 {
		return nil
	}
	out := make([]acpproto.ExternalSession, len(in))
	for i, s := range in {
		s.AdditionalDirectories = slices.Clone(s.AdditionalDirectories)
		out[i] = s
	}
	return out
}

func (m *Manager) effectiveListProbeTimeout() time.Duration {
	if m != nil && m.listProbeTimeout > 0 {
		return m.listProbeTimeout
	}
	return acpListSessionsProbeTime
}

func (m *Manager) listProbeSemaphore() chan struct{} {
	m.discoverMu.Lock()
	defer m.discoverMu.Unlock()
	if m.discoverSem == nil {
		m.discoverSem = make(chan struct{}, maxConcurrentACPListProbes)
	}
	return m.discoverSem
}

func hashProbeEnv(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(env[k]))
		_, _ = h.Write([]byte{0})
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// ListExternalSessions runs a short-lived, read-only, coalesced ACP probe
// against a configured ACP agent (stdio subprocess or endpoint) and queries its
// persisted sessions via ACP session/list.
//
// Security invariant: ListExternalACPSessions is exposed to mesh peers, so the
// probe subprocess is ALWAYS confined strictly to a fresh temporary directory
// (workDir = tempDir, roots = []string{tempDir}). Caller-supplied cwd is passed
// solely as the JSON-RPC filter argument to session/list and never widens the
// subprocess working directory or sandbox workspace roots.
func (m *Manager) ListExternalSessions(
	ctx context.Context,
	agentName string,
	profile string,
	cwd string,
	configured map[string]agentspec.Agent,
) ([]acpproto.ExternalSession, string, error) {
	rawAgent := strings.TrimSpace(agentName)
	agentName, inlineProfile := agentspec.SplitTarget(rawAgent)
	agentName = strings.TrimSpace(agentName)
	inlineProfile = strings.TrimSpace(inlineProfile)
	profile = strings.TrimSpace(profile)
	if inlineProfile != "" && profile != "" && inlineProfile != profile {
		return nil, "", fmt.Errorf("acp session/list: conflicting profile %q in %q and %q", inlineProfile, rawAgent, profile)
	}
	if profile == "" {
		profile = inlineProfile
	}
	if agentName == "" {
		return nil, "", errors.New("acp session/list: agent name is required")
	}
	launch, err := agentspec.ResolveWith(agentName, profile, nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil {
		return nil, "", err
	}
	if !launch.IsACP() {
		return nil, "", fmt.Errorf("agent %q is not configured as an ACP agent", agentspec.Target(agentName, profile))
	}
	verPref, err := launch.ACP.EffectiveVersion()
	if err != nil {
		return nil, "", err
	}

	var cleanCwd string
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		abs, aerr := filepath.Abs(trimmed)
		if aerr != nil {
			return nil, "", fmt.Errorf("invalid cwd %q: %w", trimmed, aerr)
		}
		cleanCwd = filepath.Clean(abs)
	}

	// Enforce the probe timeout unconditionally even when incoming forwarded
	// peer contexts carry a longer (e.g. 2-minute forwardWithin) deadline.
	probeTimeout := m.effectiveListProbeTimeout()
	callerCtx, callerCancel := context.WithTimeout(ctx, probeTimeout)
	defer callerCancel()

	cacheKey := CatalogCacheKey(launch, m.runtime().IsolateHome)
	flightKey := agentName + "\x00" + profile + "\x00" + cleanCwd + "\x00" + cacheKey + "\x00" + hashProbeEnv(launch.Env)

	m.discoverMu.Lock()
	if m.discoverFlights == nil {
		m.discoverFlights = map[string]*acpListSessionsFlight{}
	}
	if existing, ok := m.discoverFlights[flightKey]; ok && !existing.finished {
		existing.waiters++
		m.discoverMu.Unlock()
		return m.awaitListSessionsFlight(callerCtx, flightKey, existing)
	}
	baseCtx := m.runtime().LifetimeOr(context.Background())
	sharedCtx, sharedCancel := context.WithTimeout(baseCtx, probeTimeout)
	flight := &acpListSessionsFlight{
		done:    make(chan struct{}),
		cancel:  sharedCancel,
		waiters: 1,
	}
	m.discoverFlights[flightKey] = flight
	m.discoverMu.Unlock()

	go func() {
		defer sharedCancel()
		sessions, protoVer, perr := m.probeExternalSessions(sharedCtx, agentName, profile, verPref, cleanCwd, launch, configured)
		m.discoverMu.Lock()
		flight.sessions = cloneExternalSessions(sessions)
		flight.protoVer = protoVer
		flight.err = perr
		flight.finished = true
		if m.discoverFlights[flightKey] == flight {
			delete(m.discoverFlights, flightKey)
		}
		m.discoverMu.Unlock()
		close(flight.done)
	}()

	return m.awaitListSessionsFlight(callerCtx, flightKey, flight)
}

func (m *Manager) awaitListSessionsFlight(
	callerCtx context.Context,
	flightKey string,
	flight *acpListSessionsFlight,
) ([]acpproto.ExternalSession, string, error) {
	select {
	case <-flight.done:
		return cloneExternalSessions(flight.sessions), flight.protoVer, flight.err
	case <-callerCtx.Done():
		m.discoverMu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters <= 0 && !flight.finished
		if shouldCancel && m.discoverFlights[flightKey] == flight {
			delete(m.discoverFlights, flightKey)
		}
		m.discoverMu.Unlock()
		if shouldCancel && flight.cancel != nil {
			flight.cancel()
		}
		return nil, "", callerCtx.Err()
	}
}

func (m *Manager) probeExternalSessions(
	probeCtx context.Context,
	agentName, profile, verPref, cleanCwd string,
	launch agentspec.Launch,
	configured map[string]agentspec.Agent,
) ([]acpproto.ExternalSession, string, error) {
	sem := m.listProbeSemaphore()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-probeCtx.Done():
		return nil, "", probeCtx.Err()
	}

	if m.resolveLaunchSecretsFn != nil {
		if err := m.resolveLaunchSecretsFn(probeCtx, agentName, profile, configured, &launch); err != nil {
			return nil, "", err
		}
	}

	tempDir, err := os.MkdirTemp("", "mako-acp-list-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(tempDir)

	// Strictly confine the probe to tempDir regardless of caller-supplied cwd.
	workDir := tempDir
	roots := []string{tempDir}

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
		profile:       profile,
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
