package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/sshdirect"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// sshManager tracks configured SSH remote hosts, maintains their SSH
// connections (either tunneled to a remote makod or direct agentless SSH),
// exposes them as first-class mesh nodes, and handles direct-SSH operations.
type sshManager struct {
	d *Daemon

	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	runDir  string
	started bool
	entries map[string]*sshEntry // keyed by nodeID ("ssh:<id>")
	order   []string
	wg      sync.WaitGroup
}

type cachedSSHHead struct {
	head     sshdirect.RemoteGitHead
	at       time.Time
	fetching bool
}

type sshEntry struct {
	mu             sync.Mutex
	host           config.SSHHost
	nodeID         string
	controlPath    string
	tunnelSock     string
	activeMode     string // sshremote.FeatureSSHDaemon or sshremote.FeatureSSHDirect
	link           string // protocol.LinkUp, LinkLinking, LinkDown
	linkErr        string
	relinkAt       time.Time
	fails          int
	lastSeen       time.Time
	probe          sshremote.ProbeResult
	tunnel         *sshremote.DaemonTunnel
	remoteNode     *protocol.Node
	remoteSessions []*protocol.SessionInfo
	// outdated says why the makod tunneled to is out of date, and
	// installed is the version of the binary installed on the host; both
	// empty while it is not, or not known to be.
	outdated  string
	installed string
	// legacyHome is the MAKO_HOME of a makod an older build started on the
	// host for SSH alone and that still runs there; cleared once it stops.
	// legacyWarned remembers the path already logged so reconnects do not
	// repeat the warning until it stops or changes.
	legacyHome     string
	legacyWarned   string
	startingDirect int
	heads          map[string]cachedSSHHead

	reconnectCh chan struct{}
	cancel      context.CancelFunc
}

func newSSHManager(d *Daemon) *sshManager {
	return &sshManager{
		d:       d,
		entries: map[string]*sshEntry{},
	}
}

func (m *sshManager) start(ctx context.Context, runDir string, hosts []config.SSHHost) {
	m.mu.Lock()
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.runDir = runDir
	m.started = true
	m.mu.Unlock()
	m.sync(hosts)
}

func (m *sshManager) close() {
	m.mu.Lock()
	cancel := m.cancel
	entries := make([]*sshEntry, 0, len(m.entries))
	for _, e := range m.entries {
		entries = append(entries, e)
	}
	clear(m.entries)
	m.order = nil
	m.started = false
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, e := range entries {
		e.stop()
	}
	m.wg.Wait()
}

// sync reconciles running SSH host workers against the configured host list.
func (m *sshManager) sync(hosts []config.SSHHost) {
	hosts = config.NormalizeSSHHosts(hosts)
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	want := make(map[string]config.SSHHost, len(hosts))
	order := make([]string, 0, len(hosts))
	for _, h := range hosts {
		id := h.NodeID()
		want[id] = h
		order = append(order, id)
	}

	var toStop []*sshEntry
	changed := false

	// Phase 1: Detach removed or modified entries and stop them BEFORE starting
	// replacements, since replaced entries share the same controlPath/tunnelSock.
	for id, e := range m.entries {
		next, ok := want[id]
		if !ok {
			toStop = append(toStop, e)
			delete(m.entries, id)
			changed = true
			continue
		}
		e.mu.Lock()
		same := e.host.Equal(next)
		e.mu.Unlock()
		if !same {
			toStop = append(toStop, e)
			delete(m.entries, id)
			changed = true
		}
	}
	m.mu.Unlock()

	for _, e := range toStop {
		e.stop()
	}

	// Phase 2: Start new or replaced entries now that old sockets are cleaned up.
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	for _, id := range order {
		if _, ok := m.entries[id]; ok {
			continue
		}
		h := want[id]
		ectx, ecancel := context.WithCancel(m.ctx)
		e := &sshEntry{
			host:        h.Clone(),
			nodeID:      id,
			controlPath: sshremote.ControlPath(m.runDir, h.ID),
			tunnelSock:  sshremote.TunnelSocketPath(m.runDir, h.ID),
			link:        protocol.LinkDown,
			reconnectCh: make(chan struct{}, 1),
			cancel:      ecancel,
		}
		if !h.Disabled {
			e.link = protocol.LinkLinking
		}
		m.entries[id] = e
		changed = true
		m.wg.Add(1)
		go func(entry *sshEntry, ctx context.Context) {
			defer m.wg.Done()
			m.runEntry(ctx, entry)
		}(e, ectx)
	}
	if !slices.Equal(m.order, order) {
		m.order = order
		changed = true
	}
	m.mu.Unlock()

	if changed {
		m.d.changes.fire(true, true)
	}
}

func (e *sshEntry) stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Lock()
	tun := e.tunnel
	e.tunnel = nil
	host := e.host
	ctrl := e.controlPath
	e.mu.Unlock()
	if tun != nil {
		_ = tun.Close()
	}
	sshremote.CloseControlMaster(host, ctrl)
}

func (e *sshEntry) triggerReconnect() {
	select {
	case e.reconnectCh <- struct{}{}:
	default:
	}
}

// reconnect immediately retries connecting to nodeID.
func (m *sshManager) reconnect(ctx context.Context, nodeID string) error {
	if isFromPeer(ctx) {
		return errPeerSSHHostDenied
	}
	m.mu.Lock()
	e, ok := m.entries[nodeID]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown SSH host %q", nodeID)
	}
	e.mu.Lock()
	if e.host.Disabled {
		e.mu.Unlock()
		return fmt.Errorf("%s is disabled; enable it in Settings ▸ Nodes", e.host.DisplayName())
	}
	e.fails = 0
	e.relinkAt = time.Time{}
	e.mu.Unlock()
	e.triggerReconnect()
	m.d.changes.fire(true, false)
	return nil
}

// runEntry is the lifecycle loop for one configured SSH host.
func (m *sshManager) runEntry(ctx context.Context, e *sshEntry) {
	defer func() {
		e.mu.Lock()
		tun := e.tunnel
		e.tunnel = nil
		e.mu.Unlock()
		if tun != nil {
			_ = tun.Close()
		}
	}()
	e.mu.Lock()
	disabled := e.host.Disabled
	e.mu.Unlock()
	if disabled {
		<-ctx.Done()
		return
	}

	for {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		e.link = protocol.LinkLinking
		e.relinkAt = time.Time{}
		host := e.host.Clone()
		ctrl := e.controlPath
		sock := e.tunnelSock
		e.mu.Unlock()
		m.d.changes.fire(true, false)

		err := m.connectOnce(ctx, e, host, ctrl, sock)
		if ctx.Err() != nil {
			return
		}

		e.mu.Lock()
		e.fails++
		wait := relinkWait(e.fails)
		e.link = protocol.LinkDown
		e.activeMode = ""
		e.linkErr = err.Error()
		e.relinkAt = time.Now().Add(wait)
		e.remoteSessions = nil
		e.outdated, e.installed = "", ""
		e.legacyHome = ""
		tun := e.tunnel
		e.tunnel = nil
		e.mu.Unlock()
		if tun != nil {
			_ = tun.Close()
		}
		m.d.changes.fire(true, true)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-e.reconnectCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (m *sshManager) connectOnce(ctx context.Context, e *sshEntry, host config.SSHHost, ctrl, sock string) error {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	probe, err := sshremote.Probe(probeCtx, host, ctrl)
	cancel()
	if err != nil {
		return err
	}

	mode := host.EffectiveMode()
	tryDaemon := mode == config.SSHModeDaemon || (mode == config.SSHModeAuto && probe.MakodPath != "")

	if tryDaemon {
		tun, tunErr := m.startTunnel(ctx, host, probe, ctrl, sock)
		if tunErr == nil {
			return m.useTunnel(ctx, e, probe, tun)
		}
		if mode == config.SSHModeDaemon {
			return tunErr
		}
		// The host's sessions, those of its makod, are out of reach until
		// the tunnel is up: say so where the user can see it.
		m.d.log.Warn("ssh: remote makod unavailable, using direct ssh until it can be reached",
			"host", host.DisplayName(), "makod", probe.MakodPath, "err", tunErr)
	}

	// Direct SSH mode (no remote makod required).
	e.mu.Lock()
	e.probe = probe
	e.activeMode = sshremote.FeatureSSHDirect
	e.link = protocol.LinkUp
	e.linkErr = ""
	e.fails = 0
	e.lastSeen = time.Now()
	e.mu.Unlock()
	m.d.changes.fire(true, false)

	// Periodic lightweight keepalive probe to detect dropped hosts.
	tick := time.NewTicker(45 * time.Second)
	defer tick.Stop()
	// A host whose makod could not be used, in auto mode, is tried again:
	// left in direct mode, its makod's sessions stay hidden, and every
	// request for them is answered here, as of no such session.
	var (
		rt    *time.Ticker
		retry <-chan time.Time
	)
	syncRetry := func() {
		want := mode == config.SSHModeDaemon || (mode == config.SSHModeAuto && probe.MakodPath != "")
		if want && rt == nil {
			rt = time.NewTicker(sshDaemonRetryInterval)
			retry = rt.C
		} else if !want && rt != nil {
			rt.Stop()
			rt = nil
			retry = nil
		}
	}
	syncRetry()
	defer func() {
		if rt != nil {
			rt.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.reconnectCh:
			return errors.New("reconnecting")
		case <-retry:
			// Direct sessions run here, over ssh, as sessions of this host's
			// node: they would be lost to a switch to its makod.
			if m.d.hasLiveSessionsOn(e.nodeID) || e.hasStartingDirect() {
				continue
			}
			tun, err := m.startTunnel(ctx, host, probe, ctrl, sock)
			if err != nil {
				m.d.log.Debug("ssh: remote makod still unavailable", "host", host.DisplayName(), "err", err)
				continue
			}
			switched, err := m.useTunnelFromDirect(ctx, e, probe, tun)
			if !switched {
				continue
			}
			return err
		case <-tick.C:
			checkCtx, checkCancel := context.WithTimeout(ctx, 15*time.Second)
			p, err := sshremote.Probe(checkCtx, host, ctrl)
			checkCancel()
			if err != nil {
				return err
			}
			probe = p
			syncRetry()
			e.mu.Lock()
			e.probe = p
			e.lastSeen = time.Now()
			e.mu.Unlock()
		}
	}
}

// sshDaemonRetryInterval is how often a host in auto mode that fell back to
// direct SSH is tried with its makod again. A var so tests can shorten it.
var sshDaemonRetryInterval = time.Minute

// startTunnel opens the tunnel to host's makod.
func (m *sshManager) startTunnel(ctx context.Context, host config.SSHHost, probe sshremote.ProbeResult, ctrl, sock string) (*sshremote.DaemonTunnel, error) {
	tunCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	return sshremote.StartDaemonTunnel(tunCtx, host, probe.MakodPath, ctrl, sock, m.d.hello())
}

// useTunnel links e through tun, to its host's makod, until the tunnel ends.
func (m *sshManager) useTunnel(ctx context.Context, e *sshEntry, probe sshremote.ProbeResult, tun *sshremote.DaemonTunnel) error {
	e.mu.Lock()
	if ctx.Err() != nil {
		e.mu.Unlock()
		_ = tun.Close()
		return ctx.Err()
	}
	e.probe = probe
	e.tunnel = tun
	e.remoteNode = tun.RemoteNode
	e.activeMode = sshremote.FeatureSSHDaemon
	e.link = protocol.LinkUp
	e.linkErr = ""
	e.fails = 0
	e.lastSeen = time.Now()
	e.outdated, e.installed = "", ""
	warn := e.setLegacyHomeLocked(tun.LegacyHome)
	host, ctrl := e.host.Clone(), e.controlPath
	e.mu.Unlock()
	m.d.changes.fire(true, true)
	m.spawnCheckOutdated(ctx, e, host, ctrl, probe.MakodPath, tun)
	m.spawnWatchLegacy(ctx, e, host, ctrl, tun, warn)
	return m.monitorDaemonTunnel(ctx, e, tun)
}

// useTunnelFromDirect switches e from direct-SSH fallback back to daemon mode
// only if no live or in-flight direct session exists at commit time.
func (m *sshManager) useTunnelFromDirect(ctx context.Context, e *sshEntry, probe sshremote.ProbeResult, tun *sshremote.DaemonTunnel) (bool, error) {
	live := m.d.hasLiveSessionsOn(e.nodeID)
	e.mu.Lock()
	if ctx.Err() != nil {
		e.mu.Unlock()
		_ = tun.Close()
		return true, ctx.Err()
	}
	if live || e.startingDirect > 0 {
		e.mu.Unlock()
		_ = tun.Close()
		return false, nil
	}
	e.probe = probe
	e.tunnel = tun
	e.remoteNode = tun.RemoteNode
	e.activeMode = sshremote.FeatureSSHDaemon
	e.link = protocol.LinkUp
	e.linkErr = ""
	e.fails = 0
	e.lastSeen = time.Now()
	e.outdated, e.installed = "", ""
	warn := e.setLegacyHomeLocked(tun.LegacyHome)
	host, ctrl := e.host.Clone(), e.controlPath
	e.mu.Unlock()

	m.d.log.Info("ssh: remote makod reachable again; leaving direct ssh", "host", host.DisplayName())
	m.d.changes.fire(true, true)
	m.spawnCheckOutdated(ctx, e, host, ctrl, probe.MakodPath, tun)
	m.spawnWatchLegacy(ctx, e, host, ctrl, tun, warn)
	return true, m.monitorDaemonTunnel(ctx, e, tun)
}

func (e *sshEntry) setLegacyHomeLocked(home string) bool {
	warn := home != "" && home != e.legacyWarned
	e.legacyHome, e.legacyWarned = home, home
	return warn
}

func (e *sshEntry) hasStartingDirect() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startingDirect > 0
}

// sshLegacyDaemonPollInterval is how often a host with a legacy SSH-only makod
// running beside the current one is checked to see whether it has stopped.
// A var so tests can shorten it.
var sshLegacyDaemonPollInterval = 30 * time.Second

// spawnWatchLegacy logs a legacy SSH-only makod once and polls the host until
// it stops (or the tunnel ends), clearing the node feature when it is gone.
func (m *sshManager) spawnWatchLegacy(ctx context.Context, e *sshEntry, host config.SSHHost, ctrl string, tun *sshremote.DaemonTunnel, warn bool) {
	if tun.LegacyHome == "" {
		return
	}
	home := tun.LegacyHome
	if warn {
		m.d.log.Warn("ssh: a makod an older mako started for SSH still runs on the host; it can keep the mesh port from the makod in use and show as a node of its own that lets no one in; stop it on the host (its sessions stop with it)",
			"host", host.DisplayName(), "home", home, "stop", sshremote.LegacyDaemonStopCommand(home))
	}
	interval := sshLegacyDaemonPollInterval
	m.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tun.Done():
				return
			case <-ticker.C:
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				held, err := sshremote.LegacyDaemonRuns(cctx, host, ctrl, home)
				cancel()
				if ctx.Err() != nil {
					return
				}
				if err != nil || held {
					continue
				}
				e.mu.Lock()
				cleared := e.tunnel == tun && e.legacyHome == home
				if cleared {
					e.legacyHome, e.legacyWarned = "", ""
				}
				e.mu.Unlock()
				if cleared {
					m.d.log.Info("ssh: the makod an older mako started for SSH no longer runs on the host",
						"host", host.DisplayName(), "home", home)
					m.d.changes.fire(true, false)
				}
				return
			}
		}
	})
}

// spawnCheckOutdated checks whether the makod tun reaches is out of date once
// its installed version is read.
func (m *sshManager) spawnCheckOutdated(ctx context.Context, e *sshEntry, host config.SSHHost, ctrl, makodPath string, tun *sshremote.DaemonTunnel) {
	m.wg.Go(func() {
		m.checkOutdated(ctx, e, host, ctrl, makodPath, tun)
	})
}

// checkOutdated finds whether the makod tun reaches is older than the one
// installed on its host, or than this build's protocol, and says so: in
// the log and on the host's node. A tunnel reuses the makod running there,
// which keeps its sessions; it is never restarted for the user, who may
// restart it to load the installed binary.
func (m *sshManager) checkOutdated(ctx context.Context, e *sshEntry, host config.SSHHost, ctrl, makodPath string, tun *sshremote.DaemonTunnel) {
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	installed, err := sshremote.InstalledMakodVersion(vctx, host, ctrl, makodPath)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.d.log.Debug("ssh: reading the installed makod's version", "host", host.DisplayName(), "err", err)
	}
	e.mu.Lock()
	if e.tunnel != tun || ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	runningVer := e.remoteNode.GetVersion()
	why := sshremote.StaleDaemon(e.remoteNode, installed)
	e.outdated, e.installed = why, installed
	e.mu.Unlock()
	if why == "" {
		return
	}
	if installed != "" && installed != runningVer {
		m.d.log.Warn("ssh: remote makod is out of date; restart it on the host to use the installed binary (its sessions stop with it)",
			"host", host.DisplayName(), "reason", why, "makod", makodPath)
	} else {
		m.d.log.Warn("ssh: remote makod is out of date; upgrade and restart it on the host (its sessions stop with it)",
			"host", host.DisplayName(), "reason", why, "makod", makodPath)
	}
	if ctx.Err() == nil {
		m.d.changes.fire(true, false)
	}
}

const (
	sshTunnelPollInterval     = 10 * time.Second
	sshTunnelFastRetry        = 2 * time.Second
	sshTunnelWatchReopenDelay = time.Second
	maxTunnelRefreshFails     = 3
)

// monitorDaemonTunnel watches a tunneled remote makod for session and node
// changes until the tunnel exits or ctx is canceled.
func (m *sshManager) monitorDaemonTunnel(ctx context.Context, e *sshEntry, tun *sshremote.DaemonTunnel) error {
	refresh := func() error {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		s, err := m.dialTunnelHailed(rctx, tun)
		if err != nil {
			return err
		}
		defer s.Close()
		node, err := s.Welcomed()
		if err != nil {
			return err
		}
		reply, err := transport.Ask[*protocol.Sessions](rctx, s, protocol.TypeListSess, &protocol.ListSessions{
			Approvals: m.d.approvals.watchedHere(),
			Secrets:   m.d.approvals.watchedSecretsHere(),
		})
		if err != nil {
			return err
		}
		e.mu.Lock()
		if node != nil {
			e.remoteNode = node
		}
		e.remoteSessions = ownSessions(reply.GetSessions(), e.remoteNode.GetId(), e.nodeID)
		e.lastSeen = time.Now()
		e.mu.Unlock()
		m.d.changes.fire(true, true)
		return nil
	}

	if err := refresh(); err != nil {
		return err
	}

	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	startWatch := func() <-chan error {
		ch := make(chan error, 1)
		go func() {
			s, err := m.dialTunnelHailed(watchCtx, tun)
			if err != nil {
				ch <- err
				return
			}
			defer s.Hangup()
			stop := context.AfterFunc(watchCtx, func() { _ = s.Hangup() })
			defer stop()
			if err := s.Send(protocol.TypeWatch, "", &protocol.Watch{Approvals: m.d.approvals.watchedHere(), Secrets: m.d.approvals.watchedSecretsHere()}); err != nil {
				ch <- err
				return
			}
			for {
				env, err := s.Recv()
				if err != nil {
					ch <- err
					return
				}
				if _, err := transport.Reply[*protocol.Changed](env); err != nil {
					ch <- err
					return
				}
				_ = refresh()
			}
		}()
		return ch
	}

	watchErr := startWatch()
	var watchRetry <-chan time.Time
	var fastRetry <-chan time.Time
	pollFails := 0

	tunnelClosedErr := func() error {
		if err := tun.Err(); err != nil {
			return fmt.Errorf("SSH tunnel closed: %w", err)
		}
		return errors.New("SSH tunnel closed")
	}

	poll := time.NewTicker(sshTunnelPollInterval)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.reconnectCh:
			return errors.New("reconnecting")
		case <-tun.Done():
			return tunnelClosedErr()
		case err := <-watchErr:
			watchErr = nil
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-tun.Done():
				return tunnelClosedErr()
			default:
			}
			// If watch dropped while the tunnel and remote makod are still responsive,
			// reopen the watch stream without tearing down tun (which would sever any
			// active Attach terminal streams).
			if rerr := refresh(); rerr == nil {
				pollFails = 0
				fastRetry = nil
				m.d.log.Debug("ssh watch stream ended; reopening", "host", e.host.DisplayName(), "err", err)
				watchRetry = time.After(sshTunnelWatchReopenDelay)
				continue
			}
			pollFails++
			if pollFails >= maxTunnelRefreshFails {
				return fmt.Errorf("SSH daemon lost: %w", err)
			}
			m.d.log.Debug("ssh watch dropped and refresh failed; retrying", "host", e.host.DisplayName(), "attempt", pollFails, "err", err)
			fastRetry = time.After(sshTunnelFastRetry)
		case <-watchRetry:
			watchRetry = nil
			if watchErr == nil {
				watchErr = startWatch()
			}
		case <-fastRetry:
			fastRetry = nil
			if err := refresh(); err != nil {
				select {
				case <-tun.Done():
					return tunnelClosedErr()
				default:
				}
				pollFails++
				if pollFails >= maxTunnelRefreshFails {
					return fmt.Errorf("SSH daemon lost: %w", err)
				}
				fastRetry = time.After(sshTunnelFastRetry)
				continue
			}
			pollFails = 0
			if watchErr == nil && watchRetry == nil {
				watchErr = startWatch()
			}
		case <-poll.C:
			if err := refresh(); err != nil {
				select {
				case <-tun.Done():
					return tunnelClosedErr()
				default:
				}
				pollFails++
				if pollFails >= maxTunnelRefreshFails {
					return err
				}
				m.d.log.Debug("ssh daemon poll failed; retrying", "host", e.host.DisplayName(), "attempt", pollFails, "err", err)
				if fastRetry == nil {
					fastRetry = time.After(sshTunnelFastRetry)
				}
				continue
			}
			pollFails = 0
			fastRetry = nil
			if watchErr == nil && watchRetry == nil {
				watchErr = startWatch()
			}
		}
	}
}

func (m *sshManager) dialTunnelHailed(ctx context.Context, tun *sshremote.DaemonTunnel) (*transport.Stream, error) {
	s, err := tun.Dial(ctx)
	if err != nil {
		return nil, err
	}
	stopHail := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	hailErr := s.Hail(m.d.hello())
	if !stopHail() {
		_ = s.Hangup()
		return nil, ctx.Err()
	}
	if hailErr != nil {
		_ = s.Close()
		return nil, hailErr
	}
	return s, nil
}

// nodes returns protocol.Node records for all configured SSH hosts.
func (m *sshManager) nodes() []*protocol.Node {
	m.mu.Lock()
	order := slices.Clone(m.order)
	entries := make([]*sshEntry, 0, len(order))
	for _, id := range order {
		if e, ok := m.entries[id]; ok {
			entries = append(entries, e)
		}
	}
	m.mu.Unlock()

	out := make([]*protocol.Node, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.protocolNode())
	}
	return out
}

func (m *sshManager) node(nodeID string) (*protocol.Node, bool) {
	m.mu.Lock()
	e, ok := m.entries[nodeID]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	return e.protocolNode(), true
}

func (e *sshEntry) protocolNode() *protocol.Node {
	e.mu.Lock()
	defer e.mu.Unlock()

	up := e.link == protocol.LinkUp
	n := &protocol.Node{
		Id:        e.nodeID,
		Name:      e.host.DisplayName(),
		Addr:      e.host.DisplayAddr(),
		Os:        e.probe.OS,
		Arch:      e.probe.Arch,
		Version:   "ssh",
		Source:    "ssh",
		Revision:  protocol.Revision,
		TrustsUs:  up,
		Link:      e.link,
		LinkError: e.linkErr,
		Features:  []string{sshremote.FeatureSSH},
	}
	if !e.lastSeen.IsZero() {
		n.LastSeen = timestamppb.New(e.lastSeen)
	}
	if !e.relinkAt.IsZero() {
		n.RelinkAt = protocol.Time(e.relinkAt)
	}
	if up {
		n.Hops = 1
	}
	if e.activeMode != "" {
		n.Features = append(n.Features, e.activeMode)
	}
	if e.activeMode == sshremote.FeatureSSHDaemon && e.legacyHome != "" {
		n.Features = append(n.Features, sshremote.FeatureSSHLegacyDaemon+"="+e.legacyHome)
	}
	if e.activeMode == sshremote.FeatureSSHDaemon && e.remoteNode != nil {
		rn := e.remoteNode
		if rn.GetOs() != "" {
			n.Os = rn.GetOs()
		}
		if rn.GetArch() != "" {
			n.Arch = rn.GetArch()
		}
		if rn.GetVersion() != "" {
			n.Version = rn.GetVersion()
		}
		if rn.GetRevision() > 0 {
			n.Revision = rn.GetRevision()
		}
		n.Agents = rn.GetAgents()
		n.Projects = rn.GetProjects()
		if e.outdated != "" {
			if e.installed != "" && e.installed != rn.GetVersion() {
				n.Features = append(n.Features, sshremote.FeatureSSHDaemonOutdated+"="+e.installed)
			} else {
				n.Features = append(n.Features, sshremote.FeatureSSHDaemonOutdated)
			}
		}
	} else if up {
		n.Agents = sshdirect.AgentInfos(e.probe.Agents)
	}
	return n
}

func (m *sshManager) entry(nodeID string) (*sshEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[nodeID]
	return e, ok
}

// isDaemonTunnel reports whether nodeID is an SSH host connected via a tunneled
// remote makod daemon.
func (m *sshManager) isDaemonTunnel(nodeID string) bool {
	e, ok := m.entry(nodeID)
	if !ok {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeMode == sshremote.FeatureSSHDaemon && e.tunnel != nil
}

// remoteNodeID returns the internal NodeID reported by a tunneled remote makod,
// or "" if unknown.
func (m *sshManager) remoteNodeID(nodeID string) string {
	e, ok := m.entry(nodeID)
	if !ok {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.remoteNode.GetId()
}

// isDirect reports whether nodeID is an SSH host currently operating in direct
// (agentless) SSH mode.
func (m *sshManager) isDirect(nodeID string) bool {
	if !config.IsSSHNodeID(nodeID) {
		return false
	}
	e, ok := m.entry(nodeID)
	if !ok {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeMode != sshremote.FeatureSSHDaemon
}

// dialDaemon opens a hailed mako protocol stream to a daemon-mode SSH host.
func (m *sshManager) dialDaemon(ctx context.Context, nodeID string) (*transport.Stream, error) {
	if isFromPeer(ctx) {
		return nil, errPeerSSHHostDenied
	}
	e, ok := m.entry(nodeID)
	if !ok {
		return nil, fmt.Errorf("unknown SSH host %q", nodeID)
	}
	e.mu.Lock()
	tun := e.tunnel
	name := e.host.DisplayName()
	linkErr := e.linkErr
	e.mu.Unlock()
	if tun == nil {
		if linkErr != "" {
			return nil, fmt.Errorf("%s is not connected: %s", name, linkErr)
		}
		return nil, fmt.Errorf("%s is not connected", name)
	}
	return m.dialTunnelHailed(ctx, tun)
}

// ownSessions is the sessions of the remote node remote among those its
// daemon listed, each marked as on nodeID, its SSH host. Asked as a
// front-end asks, the daemon lists the whole mesh it reaches, which can
// hold this node's own sessions: those stay with the nodes they are on.
func ownSessions(listed []*protocol.SessionInfo, remote, nodeID string) []*protocol.SessionInfo {
	out := make([]*protocol.SessionInfo, 0, len(listed))
	for _, si := range listed {
		if on := si.GetNodeId(); on != "" && on != remote {
			continue
		}
		cp := proto.CloneOf(si)
		cp.NodeId = nodeID
		if cp.GetParentNodeId() == remote {
			cp.ParentNodeId = nodeID
		}
		out = append(out, cp)
	}
	return out
}

// appendUnlisted appends to sessions those of more it does not list yet. A
// host reached over SSH can be a mesh peer as well, its sessions then
// listed already, by the mesh.
func appendUnlisted(sessions, more []*protocol.SessionInfo) []*protocol.SessionInfo {
	listed := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		listed[s.GetId()] = true
	}
	for _, s := range more {
		if !listed[s.GetId()] {
			listed[s.GetId()] = true
			sessions = append(sessions, s)
		}
	}
	return sessions
}

// daemonSessions returns all sessions reported by connected daemon-mode SSH hosts.
func (m *sshManager) daemonSessions() []*protocol.SessionInfo {
	m.mu.Lock()
	entries := make([]*sshEntry, 0, len(m.entries))
	for _, e := range m.entries {
		entries = append(entries, e)
	}
	m.mu.Unlock()

	var out []*protocol.SessionInfo
	for _, e := range entries {
		e.mu.Lock()
		if e.link == protocol.LinkUp && e.activeMode == sshremote.FeatureSSHDaemon {
			for _, s := range e.remoteSessions {
				out = append(out, proto.CloneOf(s))
			}
		}
		e.mu.Unlock()
	}
	return out
}

var errSSHDirectModeEnded = errors.New("SSH host switched from direct mode to daemon mode")

// beginDirectSession reserves an in-flight direct-SSH session start on nodeID
// so auto-recovery will not switch nodeID to daemon mode before the session is
// registered in d.sessions.
func (m *sshManager) beginDirectSession(ctx context.Context, nodeID string) (config.SSHHost, string, string, string, func(), error) {
	if isFromPeer(ctx) {
		return config.SSHHost{}, "", "", "", nil, errPeerSSHHostDenied
	}
	e, ok := m.entry(nodeID)
	if !ok {
		return config.SSHHost{}, "", "", "", nil, fmt.Errorf("unknown SSH host %q", nodeID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.link != protocol.LinkUp {
		if e.linkErr != "" {
			return config.SSHHost{}, "", "", "", nil, fmt.Errorf("%s is offline: %s", e.host.DisplayName(), e.linkErr)
		}
		return config.SSHHost{}, "", "", "", nil, fmt.Errorf("%s is not connected", e.host.DisplayName())
	}
	if e.activeMode == sshremote.FeatureSSHDaemon {
		return config.SSHHost{}, "", "", "", nil, errSSHDirectModeEnded
	}
	e.startingDirect++
	var once sync.Once
	release := func() {
		once.Do(func() {
			e.mu.Lock()
			e.startingDirect--
			e.mu.Unlock()
		})
	}
	return e.host.Clone(), e.controlPath, e.probe.Home, e.probe.Shell, release, nil
}

// directConnInfo returns the host config, control socket path, and remote home
// directory for a connected direct-mode SSH host.
func (m *sshManager) directConnInfo(ctx context.Context, nodeID string) (config.SSHHost, string, string, string, error) {
	if isFromPeer(ctx) {
		return config.SSHHost{}, "", "", "", errPeerSSHHostDenied
	}
	e, ok := m.entry(nodeID)
	if !ok {
		return config.SSHHost{}, "", "", "", fmt.Errorf("unknown SSH host %q", nodeID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.link != protocol.LinkUp {
		if e.linkErr != "" {
			return config.SSHHost{}, "", "", "", fmt.Errorf("%s is offline: %s", e.host.DisplayName(), e.linkErr)
		}
		return config.SSHHost{}, "", "", "", fmt.Errorf("%s is not connected", e.host.DisplayName())
	}
	return e.host.Clone(), e.controlPath, e.probe.Home, e.probe.Shell, nil
}

// gitHead returns cached git metadata for a remote directory on a direct SSH
// host, refreshing asynchronously in the background when stale so ListSessions
// never blocks.
func (m *sshManager) gitHead(nodeID, dir string) projectHead {
	if dir == "" {
		return projectHead{}
	}
	e, ok := m.entry(nodeID)
	if !ok {
		return projectHead{}
	}
	e.mu.Lock()
	if e.link != protocol.LinkUp {
		e.mu.Unlock()
		return projectHead{}
	}
	if e.heads == nil {
		e.heads = map[string]cachedSSHHead{}
	}
	c := e.heads[dir]
	stale := c.at.IsZero() || time.Since(c.at) > 15*time.Second
	if stale && !c.fetching {
		c.fetching = true
		e.heads[dir] = c
		host, ctrl, home := e.host.Clone(), e.controlPath, e.probe.Home
		e.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(m.d.ctx, 8*time.Second)
			defer cancel()
			h := sshdirect.GitHead(ctx, host, ctrl, home, dir)
			e.mu.Lock()
			e.heads[dir] = cachedSSHHead{head: h, at: time.Now()}
			e.mu.Unlock()
			m.d.changes.fire(false, true)
		}()
	} else {
		e.mu.Unlock()
	}
	return projectHead{
		branch: c.head.Branch,
		repo:   c.head.Repo,
		owner:  c.head.Owner,
		remote: c.head.Remote,
		stamp:  c.head.Stamp,
		at:     c.at,
	}
}

// clearRoutedNodeID clones req and clears its node_id field so a tunneled
// remote makod handles the request locally rather than trying to route "ssh:...".
func clearRoutedNodeID[Req routed](req Req) Req {
	cp := proto.Clone(req).(Req)
	msg := cp.ProtoReflect()
	if fd := msg.Descriptor().Fields().ByName("node_id"); fd != nil && fd.Kind() == protoreflect.StringKind {
		msg.Clear(fd)
	}
	return cp
}

// prepareDaemonRequest clones req for a tunneled remote makod, clearing its
// node_id and resolving ~ or relative remote paths against the host's probed
// home directory (and applying host.DefaultDir when OpenSession.Project is empty).
func (m *sshManager) prepareDaemonRequest(nodeID string, req routed) routed {
	cp := clearRoutedNodeID(req)
	e, ok := m.entry(nodeID)
	if !ok {
		return cp
	}
	e.mu.Lock()
	host := e.host
	remoteHome := e.probe.Home
	e.mu.Unlock()

	expand := func(p string) string {
		if strings.TrimSpace(p) == "" || remoteHome == "" {
			return p
		}
		return sshremote.ExpandRemotePath(p, remoteHome)
	}
	expandWorktree := func(w *protocol.Worktree) {
		if w == nil || remoteHome == "" {
			return
		}
		w.Repo = expand(w.GetRepo())
		w.Path = expand(w.GetPath())
	}

	switch r := any(cp).(type) {
	case *protocol.OpenSession:
		if strings.TrimSpace(r.GetProject()) == "" && host.DefaultDir != "" {
			r.Project = host.DefaultDir
		}
		r.Project = expand(r.GetProject())
		expandWorktree(r.GetWorktree())
	case *protocol.ListDir:
		if remoteHome != "" {
			r.Path = sshremote.ExpandRemotePath(r.GetPath(), remoteHome)
		}
	case *protocol.ReadFile:
		r.Path = expand(r.GetPath())
	case *protocol.WatchFiles:
		for i, p := range r.Paths {
			r.Paths[i] = expand(p)
		}
		for i, t := range r.Trees {
			r.Trees[i] = expand(t)
		}
	case *protocol.StageFile:
		r.Path = expand(r.GetPath())
	case *protocol.Search:
		r.Root = expand(r.GetRoot())
	case *protocol.GitStatus:
		r.Path = expand(r.GetPath())
	case *protocol.GitDiff:
		r.Root = expand(r.GetRoot())
	case *protocol.GitLog:
		r.Root = expand(r.GetRoot())
	case *protocol.GitShow:
		r.Root = expand(r.GetRoot())
	case *protocol.GitRun:
		r.Root = expand(r.GetRoot())
		expandWorktree(r.GetWorktree())
	case *protocol.GitScopedChanges:
		r.Path = expand(r.GetPath())
	case *protocol.GitDiffSearch:
		r.Root = expand(r.GetRoot())
	case *protocol.ForgeList:
		r.Root = expand(r.GetRoot())
	case *protocol.ForgeView:
		r.Root = expand(r.GetRoot())
	case *protocol.ForgeRun:
		r.Root = expand(r.GetRoot())
	case *protocol.RepoTrust:
		r.Path = expand(r.GetPath())
	case *protocol.ReadProjectAgents:
		r.Path = expand(r.GetPath())
	case *protocol.RunAgentPrompt:
		r.Project = expand(r.GetProject())
	case *protocol.RelaySpawnAgent:
		r.Folder = expand(r.GetFolder())
	case *protocol.RoutineAction:
		if spec := r.GetSpec(); spec != nil {
			spec.Project = expand(spec.GetProject())
		}
	case *protocol.ListMetaPrompts:
		r.ProjectDir = expand(r.GetProjectDir())
	case *protocol.SaveMetaPrompt:
		r.ProjectDir = expand(r.GetProjectDir())
	case *protocol.DeleteMetaPrompt:
		r.ProjectDir = expand(r.GetProjectDir())
	case *protocol.RunMetaPrompt:
		r.ProjectDir = expand(r.GetProjectDir())
		if r.Builtins != nil {
			if p := r.Builtins["project"]; p != "" {
				r.Builtins["project"] = expand(p)
			}
		}
	}
	return cp
}

// openDirectSSHSession starts a new session on a direct-SSH host, managed as a
// local PTY running `ssh -tt ...`.
func (d *Daemon) openDirectSSHSession(ctx context.Context, req *protocol.OpenSession) (*session.Session, error) {
	parent, name, prompt := req.GetParentSessionId(), req.GetName(), req.GetPrompt()
	req = proto.CloneOf(req)
	req.ParentSessionId, req.Name, req.Prompt = "", "", ""
	s, err := d.startDirectSSHSession(ctx, newSessionID(), req, parent)
	if err != nil {
		return nil, err
	}
	if name != "" {
		if _, err := d.renameSession(s.ID(), name); err != nil {
			return nil, fmt.Errorf("session %s started but could not be named: %w", s.ID(), err)
		}
	}
	if prompt != "" {
		go d.deliverInitialPrompt(s, prompt)
	}
	return s, nil
}

func (d *Daemon) startDirectSSHSession(ctx context.Context, id string, req *protocol.OpenSession, parent string) (*session.Session, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	return d.startDirectSSHSessionWithLease(ctx, lease, req, parent)
}

func (d *Daemon) startDirectSSHSessionWithLease(ctx context.Context, lease *sessionstore.Lease, req *protocol.OpenSession, parent string) (*session.Session, error) {
	id := lease.SessionID()
	if req.GetOmpAcp() {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "OMP ACP requires a remote makod daemon and cannot run over direct SSH",
		}
	}
	localAgents := d.agents()
	if saved, ok := d.savedRecord(id); ok {
		localAgents = recordLaunchAgents(saved, req, localAgents)
	}
	if req.GetAgent() == "omp" {
		localAgents = ompLaunchAgents(localAgents, agentspec.ProtocolPTY)
	}
	// The workspace sandbox is this computer's: what runs on an SSH host
	// runs outside it.
	if parent != "" {
		if pmode, known := d.storeSessions().Sandbox(parent); !known || pmode != "" {
			return nil, errSandboxRemote
		}
	}
	if mode, err := d.configuredSandbox(req.GetAgent(), req.GetProfile()); err != nil || mode != "" {
		return nil, cmp.Or(err, fmt.Errorf("agent %q runs in the workspace sandbox, which cannot run sessions on SSH hosts", agentspec.Target(req.GetAgent(), req.GetProfile())))
	}
	req = proto.CloneOf(req)
	nodeID := req.GetNodeId()
	if d.ssh == nil {
		return nil, errors.New("SSH hosts are not active")
	}
	if live, ok := d.sessions.get(id); ok {
		return live, nil
	}
	host, ctrl, remoteHome, remoteShell, releaseDirect, err := d.ssh.beginDirectSession(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	defer releaseDirect()
	project := strings.TrimSpace(req.GetProject())
	if project == "" {
		project = strings.TrimSpace(host.DefaultDir)
	}
	project = sshremote.ExpandRemotePath(project, remoteHome)
	if project == "" {
		project = remoteHome
	}
	req.Project = project

	// Refuse direct-SSH sessions with secret references before creating a
	// remote git worktree so a refused launch does not leak one.
	if err := sshdirect.RefuseSecretRefs(sshdirect.SessionLaunch{
		Agent:       req.GetAgent(),
		Profile:     req.GetProfile(),
		Env:         req.GetEnv(),
		LocalAgents: localAgents,
	}); err != nil {
		return nil, err
	}

	if req.GetWorktree() != nil && req.GetWorktree().GetPath() == "" {
		wtCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := sshdirect.EnsureWorktree(wtCtx, host, ctrl, req)
		cancel()
		if err != nil {
			return nil, err
		}
	}

	argv, shown, err := sshdirect.BuildSessionCommand(sshdirect.SessionLaunch{
		Host:        host,
		ControlPath: ctrl,
		RemoteHome:  remoteHome,
		RemoteShell: remoteShell,
		Agent:       req.GetAgent(),
		Profile:     req.GetProfile(),
		Project:     req.GetProject(),
		Args:        req.GetArgs(),
		Env:         req.GetEnv(),
		Model:       req.GetModel(),
		Effort:      req.GetEffort(),
		Yolo:        req.Yolo,
		LocalAgents: localAgents,
	})
	if err != nil {
		return nil, err
	}

	launchDef := sessionstore.Definition{
		NodeID:   nodeID,
		Agent:    req.GetAgent(),
		Profile:  req.GetProfile(),
		Request:  proto.CloneOf(req),
		ParentID: parent,
	}
	launchPlace := sessionstore.Place{
		Project:  req.GetProject(),
		Worktree: proto.CloneOf(req.GetWorktree()),
	}
	var run *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, launchDef, launchPlace, sessionstore.ExecState{})
		return berr
	}); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed && run != nil {
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.AbortRun(lease, run)
			})
		}
	}()

	spec := session.Spec{
		ID:                   id,
		NodeID:               nodeID,
		Agent:                req.GetAgent(),
		Profile:              req.GetProfile(),
		Project:              req.GetProject(),
		Command:              argv,
		Shown:                shown,
		Cols:                 uint16(req.GetCols()),
		Rows:                 uint16(req.GetRows()),
		Worktree:             req.GetWorktree(),
		Remote:               true,
		OnChange:             d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent,
	}
	d.bindProcessHooks(&spec, run)
	s, err := session.Start(spec)
	if err != nil {
		return nil, err
	}
	if prev, existed := d.savedRecord(id); existed {
		if prev.Meta.Name != "" {
			s.SetName(prev.Meta.Name)
		}
		if prev.Meta.AutoTitle != "" {
			s.SetAutoTitle(prev.Meta.AutoTitle)
		}
		if prev.Meta.Title != "" {
			s.SetTitle(prev.Meta.Title)
		}
	}
	info := s.Info()
	info.NodeId = nodeID
	now := time.Now().UTC()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
			Def:   launchDef,
			Place: launchPlace,
			Provider: sessionstore.ProviderState{
				Cols: info.GetCols(),
				Rows: info.GetRows(),
			},
			StartedAt: &now,
			Session:   s,
		})
		return cerr
	}); err != nil {
		d.log.Warn("save ssh session failed", "id", id, "err", err)
		_ = s.Close()
		return nil, err
	}
	committed = true
	if latest, ok := d.savedRecord(id); ok {
		if latest.Meta.Name != "" && latest.Meta.Name != s.Info().GetName() {
			s.SetName(latest.Meta.Name)
		}
	}
	d.sessions.add(s)
	done := d.registerSessionCleanup(s)
	d.pluginSessionStarted(s)
	go func() {
		defer d.finishSessionCleanup(s, done)
		<-s.Done()
		// D3: Synchronously EndRun BEFORE plugin lifecycle listeners observe exit.
		if registered, _ := d.sessions.get(id); registered == s {
			now := time.Now().UTC()
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.EndRun(id, run, nil, sessionstore.EndRunOpts{
					ExitCode: s.Info().ExitCode,
					EndedAt:  &now,
				})
			})
		}
		if !s.Detached() && !s.TransportLost() {
			d.pluginSessionExited(s)
		}
	}()
	return s, nil
}

// handleDirectSSHTunnel serves a Tunnel request targeting a direct SSH node via
// `ssh -W 127.0.0.1:<port>`.
func (d *Daemon) handleDirectSSHTunnel(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, req *protocol.Tunnel) error {
	host, ctrl, _, _, err := d.ssh.directConnInfo(ctx, req.GetNodeId())
	if err != nil {
		return err
	}
	conn, err := sshremote.OpenPortTunnel(ctx, host, ctrl, int(req.GetPort()))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := stream.Send(protocol.TypeTunneled, env.GetId(), &protocol.Tunneled{
		Addr: net.JoinHostPort("127.0.0.1", fmt.Sprint(req.GetPort())),
	}); err != nil {
		return err
	}
	if err := transport.Splice(ctx, stream, conn); err != nil && !isClosed(err) {
		d.log.Debug("ssh port tunnel ended", "host", host.DisplayName(), "port", req.GetPort(), "err", err)
	}
	return nil
}

// handleDirectSSHWatchFiles replies to WatchFiles for a direct SSH node by
// reporting its work trees as unwatched so the GUI gently polls them.
func (d *Daemon) handleDirectSSHWatchFiles(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, req *protocol.WatchFiles) (err error) {
	if err := stream.Send(protocol.TypeFilesChanged, env.GetId(), &protocol.FilesChanged{
		Unwatched: req.GetTrees(),
	}); err != nil {
		return err
	}
	h := watchStreamFrames(stream, func(nextEnv *protocol.Envelope) bool {
		if r, err := protocol.Body[*protocol.WatchFiles](nextEnv); err == nil {
			_ = stream.Send(protocol.TypeFilesChanged, env.GetId(), &protocol.FilesChanged{
				Unwatched: r.GetTrees(),
			})
		}
		return true
	})
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()
	select {
	case <-ctx.Done():
		return nil
	case <-h.done:
		return nil
	}
}

// hasLiveSessionsOn reports whether an active (non-exited) session running in
// this daemon is on nodeID, as a direct-SSH host's live sessions are.
func (d *Daemon) hasLiveSessionsOn(nodeID string) bool {
	if d.sessions == nil {
		return false
	}
	for _, info := range d.sessions.list() {
		if info.GetNodeId() == nodeID && info.GetState() != protocol.StateExited {
			return true
		}
	}
	return false
}

func sshHostFromProto(spec *protocol.SSHHostSpec) config.SSHHost {
	if spec == nil {
		return config.SSHHost{}
	}
	return config.SSHHost{
		ID:           spec.GetId(),
		Name:         spec.GetName(),
		Host:         spec.GetHost(),
		Port:         int(spec.GetPort()),
		User:         spec.GetUser(),
		IdentityFile: spec.GetIdentityFile(),
		ProxyJump:    spec.GetProxyJump(),
		DefaultDir:   spec.GetDefaultDir(),
		Mode:         spec.GetMode(),
		RemoteBinary: spec.GetRemoteBinary(),
	}
}

func (d *Daemon) handleTestSSHHost(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errors.New("SSH host test is local-only")
	}
	req, err := protocol.Body[*protocol.TestSSHHost](env)
	if err != nil {
		return err
	}
	res, err := sshremote.TestConnection(ctx, sshHostFromProto(req.GetHost()))
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeSSHHostTestResult, env.GetId(), &protocol.SSHHostTestResult{
		Os:        res.OS,
		Arch:      res.Arch,
		Hostname:  res.Hostname,
		Home:      res.Home,
		Shell:     res.Shell,
		MakodPath: res.MakodPath,
		Agents:    res.Agents,
		LatencyMs: res.Latency.Milliseconds(),
	})
}

func (d *Daemon) handleInstallSSHHost(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errors.New("SSH host install is local-only")
	}
	req, err := protocol.Body[*protocol.InstallSSHHost](env)
	if err != nil {
		return err
	}
	res, err := sshremote.InstallMakod(ctx, sshHostFromProto(req.GetHost()), sshremote.InstallOptions{
		DestPath: req.GetRemoteDest(),
		OnProgress: func(step string) {
			_ = stream.Send(protocol.TypeSSHHostInstallEvent, env.GetId(), &protocol.SSHHostInstallEvent{Step: step})
		},
	})
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeSSHHostInstallEvent, env.GetId(), &protocol.SSHHostInstallEvent{
		Done:       true,
		RemotePath: res.RemotePath,
		Version:    res.Version,
		Method:     res.Method,
	})
}
