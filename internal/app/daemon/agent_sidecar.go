package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

const sidecarTokenFile = "sidecar.token"

type sidecarPush = agentcli.SidecarPush
type sidecarAck = agentcli.SidecarAck

type agySidecarClient struct {
	conn   net.Conn
	enc    *json.Encoder
	dec    *json.Decoder
	mu     chan struct{} // 1-buffered lock for write/delivery serialization
	closed chan struct{} // closed once reader loop finishes
	ackMu  sync.Mutex
	acks   map[uint64]chan sidecarAck
}

func (c *agySidecarClient) deliver(ctx context.Context, push sidecarPush) error {
	_, err := c.deliverStatus(ctx, push)
	return err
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
			if ack.Error != "" {
				return DeliveryUnsentError, errors.New(ack.Error)
			}
			return DeliveryUnsentError, errors.New("sidecar delivery failed")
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
	client := &agySidecarClient{
		conn:   conn,
		enc:    json.NewEncoder(conn),
		dec:    json.NewDecoder(bufio.NewReader(conn)),
		mu:     make(chan struct{}, 1),
		closed: make(chan struct{}),
		acks:   map[uint64]chan sidecarAck{},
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
	st, err := client.deliverStatus(ctx, push)
	if st == DeliveryAccepted {
		return DeliveryAccepted, nil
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

func (d *Daemon) deliverViaAgySidecar(ctx context.Context, push sidecarPush) bool {
	st, _ := d.deliverViaAgySidecarStatus(ctx, push)
	return st == DeliveryAccepted
}
