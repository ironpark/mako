package daemon

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestShutdownDaemonLocal(t *testing.T) {
	for _, mode := range []string{"detach", "kill"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config.Default()
			cfg.P2P.Disabled = true
			cfg.Discovery = config.Discovery{}
			d := New(cfg, nil)
			d.dir = t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan struct{})
			var runErr error
			go func() {
				runErr = d.Run(ctx)
				close(done)
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-d.Ready():
			case <-done:
				t.Fatalf("daemon startup: %v", runErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			intentAtClose := make(chan string, 1)
			s, err := session.StartHeadless(session.Spec{ID: "attached", OnClose: func() error {
				e, _ := d.savedEntry("attached")
				intentAtClose <- e.Intent
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			d.sessionMu.Lock()
			d.saved[s.ID()] = savedSession{Info: s.Info(), Intent: "live"}
			d.sessions.add(s)
			d.saved["unattached"] = savedSession{Info: &protocol.SessionInfo{Id: "unattached"}, Intent: "live"}
			d.saved["saved-running"] = savedSession{Info: &protocol.SessionInfo{Id: "saved-running", State: protocol.StateRunning}}
			d.saved["stopped"] = savedSession{Info: &protocol.SessionInfo{Id: "stopped", State: protocol.StateStopped}}
			d.sessionMu.Unlock()
			codexClosed := make(chan struct{})
			d.codexMu.Lock()
			d.codexBridges = map[string]*codexBridge{s.ID(): {cancel: func() {}, cleanupFiles: func() { close(codexClosed) }}}
			d.codexMu.Unlock()
			acpClosed := make(chan struct{})
			d.setACPBridge("bridge-only", &acpBridge{d: d, sessionID: "bridge-only", cancel: func() { close(acpClosed) }})

			stream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			kill := mode == "kill"
			reply, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, stream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{KillSessions: kill})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
				if runErr != nil || ctx.Err() != nil {
					t.Fatalf("Run = %v, caller context = %v", runErr, ctx.Err())
				}
			case <-ctx.Done():
				t.Fatal("daemon did not shut down after replying")
			}
			var want uint32
			if kill {
				want = 4
				for _, ch := range []chan struct{}{codexClosed, acpClosed} {
					select {
					case <-ch:
					default:
						t.Fatal("bridge still open after destructive shutdown")
					}
				}
				select {
				case intent := <-intentAtClose:
					if intent != "closing" {
						t.Fatalf("intent at Close = %q", intent)
					}
				default:
					t.Fatal("missing Close")
				}
			} else {
				select {
				case <-codexClosed:
					t.Fatal("detach removed the Codex bridge's transport files")
				default:
				}
			}
			if reply.GetClosedSessions() != want || s.Detached() != !kill {
				t.Fatalf("closed = %d, detached = %t", reply.GetClosedSessions(), s.Detached())
			}
			for _, id := range []string{"attached", "unattached", "saved-running"} {
				if _, ok := d.savedEntry(id); ok != !kill {
					t.Fatalf("saved %s after %s = %t", id, mode, ok)
				}
			}
			if _, ok := d.savedEntry("stopped"); !ok {
				t.Fatal("shutdown removed a stopped session")
			}
		})
	}
}

func TestShutdownDaemonRejectsNonlocalStreams(t *testing.T) {
	for _, origin := range []string{"peer", "ahp"} {
		t.Run(origin, func(t *testing.T) {
			d := New(nil, nil)
			d.ctx, d.cancel = context.WithCancel(t.Context())
			defer d.cancel()
			ctx := d.ctx
			if origin == "ahp" {
				ctx = withExternalFrontEnd(ctx, true)
			}
			client, server := net.Pipe()
			defer client.Close()
			if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			go func() {
				stream := transport.NewStream(server)
				defer stream.Close()
				_ = d.serveStream(ctx, stream, origin == "peer")
			}()
			stream := transport.NewStream(client)
			if _, err := transport.Greet(stream, &protocol.Hello{}); err != nil {
				t.Fatal(err)
			}
			if err := stream.Send(protocol.TypeShutdownDaemon, "shutdown", &protocol.ShutdownDaemon{KillSessions: true}); err != nil {
				t.Fatal(err)
			}
			reply, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if reply.GetId() != "shutdown" || reply.GetError().GetMessage() != "shutdown_daemon is only allowed on the local daemon socket" {
				t.Fatalf("shutdown reply = %v", reply)
			}
			if d.ctx.Err() != nil {
				t.Fatal("nonlocal request canceled daemon")
			}
		})
	}
}
