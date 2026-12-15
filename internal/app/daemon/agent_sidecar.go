package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const sidecarTokenFile = agentcli.SidecarTokenFile

// sidecarArgs are what an agent's sidecar supervisor runs the helper with,
// and whether this daemon may name itself there at all. The manifest is one
// for the user's HOME, so it belongs to the daemon of the default
// configuration directory: one a test or a second instance runs under
// MAKO_HOME would leave it naming a daemon gone with that directory, and
// its agents take the direct way instead.
func (d *Daemon) sidecarArgs() ([]string, bool) {
	if d.hookBinary == "" || d.projectAgents.cliSocket == "" {
		return nil, false
	}
	dir, err := d.configDir()
	if err != nil {
		return nil, false
	}
	def, err := makoenv.DefaultDir()
	if err != nil || filepath.Clean(dir) != filepath.Clean(def) {
		return nil, false
	}
	return []string{agySidecarArg, dir}, true
}

// refreshSidecars points the sidecars installed before at this daemon's
// helper, as a release or a run directory moved may have left them naming
// what is no longer there, for their supervisor to start again and again.
func (d *Daemon) refreshSidecars() {
	args, ok := d.sidecarArgs()
	if !ok {
		return
	}
	for _, drv := range agentreg.All() {
		if s, ok := drv.(agent.SidecarInstaller); ok {
			if err := s.RefreshSidecar(nil, d.hookBinary, args); err != nil {
				d.log.Warn("sidecar: manifest not refreshed", "agent", drv.Info().Name, "err", err)
			}
		}
	}
}

type sidecarPush = agentcli.SidecarPush
type sidecarAck = agentcli.SidecarAck

type agySidecarClient struct {
	conn       net.Conn
	enc        *json.Encoder
	dec        *json.Decoder
	home       string
	appDataDir string
	mu         chan struct{} // 1-buffered lock for write/delivery serialization
	closed     chan struct{} // closed once reader loop finishes
	ackMu      sync.Mutex
	acks       map[uint64]chan sidecarAck
}

func (c *agySidecarClient) deliverStatus(ctx context.Context, push sidecarPush) (DeliveryStatus, error) {
	select {
	case c.mu <- struct{}{}:
		defer func() { <-c.mu }()
	case <-c.closed:
		return DeliveryUnsentError, errors.New("sidecar disconnected")
	case <-ctx.Done():
		return DeliveryUnsentError, ctx.Err()
	}

	select {
	case <-c.closed:
		return DeliveryUnsentError, errors.New("sidecar disconnected")
	default:
	}

	ackCh := make(chan sidecarAck, 1)
	c.ackMu.Lock()
	if c.acks == nil {
		c.acks = map[uint64]chan sidecarAck{}
	}
	c.acks[push.ID] = ackCh
	c.ackMu.Unlock()
	defer func() {
		c.ackMu.Lock()
		delete(c.acks, push.ID)
		c.ackMu.Unlock()
	}()

	deadline := time.Now().Add(12 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.conn.SetWriteDeadline(deadline)
	if err := c.enc.Encode(push); err != nil {
		_ = c.conn.Close()
		return DeliveryUnsentError, err
	}
	_ = c.conn.SetWriteDeadline(time.Time{})

	wait := time.Until(deadline)
	if wait <= 0 {
		wait = time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case ack := <-ackCh:
		if !ack.OK {
			msg := ack.Error
			if msg == "" {
				msg = "sidecar delivery failed"
			}
			if ack.Unsupported {
				return DeliveryUnsupported, nil
			}
			if ack.Uncertain {
				return DeliveryUncertain, fmt.Errorf("%w: %s", agent.ErrDeliveryUncertain, msg)
			}
			return DeliveryUnsentError, errors.New(msg)
		}
		return DeliveryAccepted, nil
	case <-c.closed:
		return DeliveryUncertain, errors.New("sidecar disconnected after request write")
	case <-ctx.Done():
		_ = c.conn.Close()
		return DeliveryUncertain, ctx.Err()
	case <-timer.C:
		_ = c.conn.Close()
		return DeliveryUncertain, errors.New("sidecar delivery timed out awaiting ack")
	}
}

func (d *Daemon) serveAgySidecar(ctx context.Context, conn net.Conn) {
	d.serveAgySidecarWithMeta(ctx, conn, "", "")
}

func (d *Daemon) serveAgySidecarWithMeta(ctx context.Context, conn net.Conn, home, appDataDir string) {
	client := &agySidecarClient{
		conn:       conn,
		enc:        json.NewEncoder(conn),
		dec:        json.NewDecoder(bufio.NewReader(conn)),
		home:       strings.TrimSpace(home),
		appDataDir: strings.TrimSpace(appDataDir),
		mu:         make(chan struct{}, 1),
		closed:     make(chan struct{}),
		acks:       map[uint64]chan sidecarAck{},
	}
	d.projectAgents.mu.Lock()
	if old := d.projectAgents.agySidecar; old != nil {
		_ = old.conn.Close()
	}
	d.projectAgents.agySidecar = client
	d.projectAgents.mu.Unlock()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() {
		close(client.closed)
		client.ackMu.Lock()
		clear(client.acks)
		client.ackMu.Unlock()
		d.projectAgents.mu.Lock()
		if d.projectAgents.agySidecar == client {
			d.projectAgents.agySidecar = nil
		}
		d.projectAgents.mu.Unlock()
	}()

	// Sole reader loop on conn: dispatches acks to deliver() and tears down
	// immediately on EOF or connection error without waiting for ctx.Done().
	for {
		var ack sidecarAck
		if err := client.dec.Decode(&ack); err != nil {
			return
		}
		client.ackMu.Lock()
		ch := client.acks[ack.ID]
		if ch != nil {
			delete(client.acks, ack.ID)
		}
		client.ackMu.Unlock()
		if ch != nil {
			select {
			case ch <- ack:
			default:
			}
		}
	}
}

func (d *Daemon) deliverViaAgySidecarStatus(ctx context.Context, push sidecarPush) (DeliveryStatus, error) {
	d.projectAgents.mu.Lock()
	client := d.projectAgents.agySidecar
	d.projectAgents.mu.Unlock()
	if client == nil {
		return DeliveryUnsupported, nil
	}
	if client.home != "" && push.Home != "" && filepath.Clean(client.home) != filepath.Clean(push.Home) {
		return DeliveryUnsupported, nil
	}
	if client.appDataDir != "" && push.AppDataDir != "" && filepath.Clean(client.appDataDir) != filepath.Clean(push.AppDataDir) {
		return DeliveryUnsupported, nil
	}
	st, err := client.deliverStatus(ctx, push)
	if st == DeliveryAccepted || st == DeliveryUnsupported {
		return st, nil
	}
	d.log.Warn("agy sidecar delivery failed", "session", push.SessionID, "uncertain", st == DeliveryUncertain, "err", err)
	d.projectAgents.mu.Lock()
	if d.projectAgents.agySidecar == client {
		d.projectAgents.agySidecar = nil
	}
	d.projectAgents.mu.Unlock()
	_ = client.conn.Close()
	return st, err
}
