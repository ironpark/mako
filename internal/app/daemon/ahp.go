package daemon

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/app/ahp/listenaddr"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/transport"
)

// AHPRunner serves the daemon's sessions over Agent Host Protocol until ctx
// ends. Registered by desktop/daemon binaries (makod, mako-gui) so mobile
// builds do not pull in AHP server dependencies.
type AHPRunner func(ctx context.Context, cfg AHPRunConfig)

// AHPRunConfig holds the daemon dependencies an AHPRunner needs.
type AHPRunConfig struct {
	Dir           string
	Run           string
	Config        config.AHP
	NodeID        string
	Log           *slog.Logger
	DialConn      func(ctx context.Context) (net.Conn, error)
	OnListen      func(addr string)
	OnClientDelta func(delta int)
}

type externalFrontEndKey struct{}

type externalFrontEndInfo struct {
	localOnly bool
}

func withExternalFrontEnd(ctx context.Context, localOnly bool) context.Context {
	return context.WithValue(ctx, externalFrontEndKey{}, externalFrontEndInfo{localOnly: localOnly})
}

func isExternalFrontEnd(ctx context.Context) bool {
	_, ok := ctx.Value(externalFrontEndKey{}).(externalFrontEndInfo)
	return ok
}

func isLocalOnlyAHP(ctx context.Context) bool {
	info, ok := ctx.Value(externalFrontEndKey{}).(externalFrontEndInfo)
	return ok && info.localOnly
}

// SetAHP registers the runner that serves the Agent Host Protocol endpoint
// when config.AHP.Listen is set.
func (d *Daemon) SetAHP(run AHPRunner) {
	d.mu.Lock()
	d.ahpRunner = run
	d.mu.Unlock()
}

func (d *Daemon) setAHPAddr(addr string) {
	d.mu.Lock()
	d.ahpAddr = addr
	d.mu.Unlock()
}

// stopAHP marks the AHP endpoint as stopped: it no longer listens, or it
// never started.
func (d *Daemon) stopAHP() {
	d.mu.Lock()
	d.ahpAddr = ""
	d.ahpStopped = true
	d.mu.Unlock()
}

// AHPAddr returns the TCP address the AHP endpoint is listening on, or ""
// when AHP is not listening.
func (d *Daemon) AHPAddr() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ahpAddr
}

// ahpDenyPorts returns the loopback TCP ports of the AHP endpoint that
// workspace sandboxes must not reach.
func (d *Daemon) ahpDenyPorts() []int {
	var ports []int
	add := func(addr string) {
		if addr == "" {
			return
		}
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return
		}
		if slices.Contains(ports, port) {
			return
		}
		ports = append(ports, port)
	}
	add(d.AHPAddr())
	add(d.config().AHP.Listen)
	return ports
}

// ahpDenyAnyHostPorts returns the TCP port of the AHP endpoint that
// workspace sandboxes must not reach on any host: that of an endpoint that
// listens on an IP address that is not loopback (ahp.allow_remote). While
// the endpoint listens, the port is that of the address it bound and
// checked. Before, it is that of ahp.listen, which ahp.allow_remote makes
// a fixed port. Once the endpoint stopped or failed to start, there is none.
func (d *Daemon) ahpDenyAnyHostPorts() []int {
	d.mu.Lock()
	addr, stopped := d.ahpAddr, d.ahpStopped
	d.mu.Unlock()
	if stopped {
		return nil
	}
	if addr == "" {
		cfg := d.config().AHP
		if !cfg.AllowRemote {
			return nil
		}
		addr = cfg.Listen
	}
	if port := listenaddr.RemotePort(addr); port != 0 {
		return []int{port}
	}
	return nil
}

// DialAHPConn opens an in-process connection to d marked as an external
// (AHP) front-end: it cannot answer local-window-only approvals (layouts,
// templates, interactive questions), and when localOnly is true it can reach
// only this node's sessions.
func (d *Daemon) DialAHPConn(ctx context.Context, localOnly bool) (net.Conn, error) {
	base := d.ctx
	if base == nil {
		base = context.Background()
	}
	if base.Err() != nil {
		return nil, net.ErrClosed
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	clientConn, serverConn := net.Pipe()
	go d.serveRequests(withExternalFrontEnd(base, localOnly), transport.NewStream(serverConn), false, "ahp stream")
	return clientConn, nil
}

func ahpScopeLocalOnly(scope string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "local":
		return true, true
	case "mesh":
		return false, true
	default:
		return true, false
	}
}

// serveAHP serves the sessions this daemon reaches to Agent Host Protocol
// clients (docs/ahp.md) until ctx ends.
func (d *Daemon) serveAHP(ctx context.Context, dir, run string, cfg config.AHP) {
	defer d.stopAHP()
	d.mu.Lock()
	runner := d.ahpRunner
	d.mu.Unlock()
	if runner == nil {
		return
	}
	localOnly, ok := ahpScopeLocalOnly(cfg.Scope)
	if !ok {
		d.log.Warn("ahp: unknown scope; refusing to start", "scope", cfg.Scope)
		return
	}
	nodeScope := ""
	if localOnly {
		nodeScope = d.config().NodeID
	}
	runner(ctx, AHPRunConfig{
		Dir:           dir,
		Run:           run,
		Config:        cfg,
		NodeID:        nodeScope,
		Log:           d.log,
		DialConn:      func(cctx context.Context) (net.Conn, error) { return d.DialAHPConn(cctx, localOnly) },
		OnListen:      d.setAHPAddr,
		OnClientDelta: func(delta int) { d.ahpClients.Add(int32(delta)) },
	})
}
