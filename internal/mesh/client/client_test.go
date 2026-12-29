package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// silentDaemon listens at a socket of its own, greets each connection and
// then answers nothing, until the test ends.
func silentDaemon(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock") // short, as a Unix socket's path must be
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}})
				_, _ = io.Copy(io.Discard, conn) // until the client hangs up
			}(conn)
		}
	}()
	return path
}

// A request keeps to its context after the daemon greets, by its deadline
// or by its being cancelled, and the client takes the next one as before.
func TestARequestKeepsToItsContext(t *testing.T) {
	path := silentDaemon(t)
	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Nodes(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a request past its deadline: %v", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := c.Nodes(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request cancelled: %v", err)
	}
	if c.Node().GetId() != "d" {
		t.Fatalf("the client lost its daemon: %v", c.Node())
	}
}

func TestWaitSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-wait")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	hangupSeen := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}}); err != nil {
					return
				}
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				if env.Type() != protocol.TypeWaitSession {
					return
				}
				req, err := protocol.Body[*protocol.WaitSession](env)
				if err != nil {
					_ = protocol.WriteError(s, env.GetId(), err)
					return
				}
				switch req.GetSessionId() {
				case "exited-now":
					_ = s.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
						SessionId: "exited-now",
						ExitCode:  0,
					})
				case "live-wait":
					time.Sleep(60 * time.Millisecond)
					_ = s.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
						SessionId: "live-wait",
						ExitCode:  42,
					})
				case "stopped-sess":
					_ = protocol.WriteError(s, env.GetId(), &protocol.CodedError{
						Code:    "stopped",
						Message: `session "stopped-sess" is stopped and has no exit status`,
						Args:    []string{"stopped-sess"},
					})
				case "hang-forever":
					_, _ = io.Copy(io.Discard, conn)
					select {
					case hangupSeen <- struct{}{}:
					default:
					}
				}
			}(conn)
		}
	}()

	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	t.Run("immediate exited", func(t *testing.T) {
		ex, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "exited-now"})
		if err != nil {
			t.Fatalf("WaitSession: %v", err)
		}
		if ex.GetSessionId() != "exited-now" || ex.GetExitCode() != 0 {
			t.Fatalf("got %+v, want exited-now code 0", ex)
		}
	})

	t.Run("live wait", func(t *testing.T) {
		ex, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "live-wait"})
		if err != nil {
			t.Fatalf("WaitSession: %v", err)
		}
		if ex.GetSessionId() != "live-wait" || ex.GetExitCode() != 42 {
			t.Fatalf("got %+v, want live-wait code 42", ex)
		}
	})

	t.Run("stopped error preserves CodedError", func(t *testing.T) {
		_, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "stopped-sess"})
		if err == nil {
			t.Fatal("expected error for stopped session")
		}
		var ce *protocol.CodedError
		if !errors.As(err, &ce) {
			t.Fatalf("expected *protocol.CodedError, got %T: %v", err, err)
		}
		if ce.Code != "stopped" || len(ce.Args) != 1 || ce.Args[0] != "stopped-sess" || !strings.Contains(ce.Error(), "stopped") {
			t.Fatalf("unexpected CodedError: %+v", ce)
		}
	})

	t.Run("context cancellation hangs up stream", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(80*time.Millisecond, cancel)
		_, err := c.WaitSession(ctx, &protocol.WaitSession{SessionId: "hang-forever"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		select {
		case <-hangupSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not observe client hangup after context cancel")
		}
	})
}

func TestMetaPromptRPCsAndStreaming(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-mp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	hangupSeen := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}}); err != nil {
					return
				}
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListMetaPrompts:
					_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{
						Items: []*protocol.MetaPromptInfo{{Name: "review", Scope: "project"}},
					})
				case protocol.TypeSaveMetaPrompt:
					req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
					_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
						Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope()},
					})
				case protocol.TypeDeleteMetaPrompt:
					req, _ := protocol.Body[*protocol.DeleteMetaPrompt](env)
					_ = s.Send(protocol.TypeMetaPromptDeleted, env.GetId(), &protocol.MetaPromptDeleted{
						Name: req.GetName(), Scope: req.GetScope(),
					})
				case protocol.TypeListInstructions:
					_ = s.Send(protocol.TypeInstructions, env.GetId(), &protocol.Instructions{
						Items: []*protocol.InstructionInfo{{File: "chat-tex.md", Name: "TeX math in Chat", Builtin: true, Enabled: true}},
					})
				case protocol.TypeSaveInstruction:
					req, _ := protocol.Body[*protocol.SaveInstruction](env)
					_ = s.Send(protocol.TypeInstructionSaved, env.GetId(), &protocol.InstructionSaved{
						Item: &protocol.InstructionInfo{File: req.GetFile(), Enabled: true},
					})
				case protocol.TypeDeleteInstruction:
					req, _ := protocol.Body[*protocol.DeleteInstruction](env)
					_ = s.Send(protocol.TypeInstructionDeleted, env.GetId(), &protocol.InstructionDeleted{
						File: req.GetFile(), RestoredBuiltin: req.GetFile() == "chat-tex.md",
					})
				case protocol.TypePreviewInstructions:
					req, _ := protocol.Body[*protocol.PreviewInstructions](env)
					_ = s.Send(protocol.TypeInstructionPreview, env.GetId(), &protocol.InstructionPreview{
						Text: "hello " + req.GetAgent(), Delivery: "system", EstimatedTokens: 4,
					})
				case protocol.TypeRunMetaPrompt:
					req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
					switch req.GetName() {
					case "stream-ok":
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{Done: false, Message: "step 1"})
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{Done: false, Message: "step 2"})
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
							Done:   true,
							Output: "final output",
							Mode:   "prompt",
							Trace:  []*protocol.MetaPromptTrace{{Method: "mako.git.status", Summary: "ok", DurationMs: 5}},
						})
					case "stream-err":
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{Done: false, Message: "working"})
						_ = protocol.WriteError(s, env.GetId(), errors.New("boom"))
					case "stream-hang":
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{Done: false, Message: "started"})
						_, _ = io.Copy(io.Discard, conn)
						select {
						case hangupSeen <- struct{}{}:
						default:
						}
					}
				}
			}(conn)
		}
	}()

	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	list, err := c.ListMetaPrompts(context.Background(), &protocol.ListMetaPrompts{IncludeContent: true})
	if err != nil || len(list.GetItems()) != 1 || list.GetItems()[0].GetName() != "review" {
		t.Fatalf("ListMetaPrompts = %+v, %v", list, err)
	}
	saved, err := c.SaveMetaPrompt(context.Background(), &protocol.SaveMetaPrompt{Name: "review", Scope: "user", Content: []byte("hi")})
	if err != nil || saved.GetItem().GetName() != "review" || saved.GetItem().GetScope() != "user" {
		t.Fatalf("SaveMetaPrompt = %+v, %v", saved, err)
	}
	deleted, err := c.DeleteMetaPrompt(context.Background(), &protocol.DeleteMetaPrompt{Name: "review", Scope: "user"})
	if err != nil || deleted.GetName() != "review" || deleted.GetScope() != "user" {
		t.Fatalf("DeleteMetaPrompt = %+v, %v", deleted, err)
	}

	instList, err := c.ListInstructions(context.Background(), &protocol.ListInstructions{IncludeContent: true})
	if err != nil || len(instList.GetItems()) != 1 || instList.GetItems()[0].GetFile() != "chat-tex.md" {
		t.Fatalf("ListInstructions = %+v, %v", instList, err)
	}
	instSaved, err := c.SaveInstruction(context.Background(), &protocol.SaveInstruction{File: "korean.md", Content: []byte("Be concise.")})
	if err != nil || instSaved.GetItem().GetFile() != "korean.md" {
		t.Fatalf("SaveInstruction = %+v, %v", instSaved, err)
	}
	instDeleted, err := c.DeleteInstruction(context.Background(), &protocol.DeleteInstruction{File: "chat-tex.md"})
	if err != nil || instDeleted.GetFile() != "chat-tex.md" || !instDeleted.GetRestoredBuiltin() {
		t.Fatalf("DeleteInstruction = %+v, %v", instDeleted, err)
	}
	instPrev, err := c.PreviewInstructions(context.Background(), &protocol.PreviewInstructions{Agent: "claude"})
	if err != nil || instPrev.GetText() != "hello claude" || instPrev.GetDelivery() != "system" {
		t.Fatalf("PreviewInstructions = %+v, %v", instPrev, err)
	}

	var progress []string
	finalEv, err := c.RunMetaPrompt(context.Background(), &protocol.RunMetaPrompt{Name: "stream-ok"}, func(ev *protocol.MetaPromptEvent) {
		progress = append(progress, ev.GetMessage())
	})
	if err != nil {
		t.Fatalf("RunMetaPrompt(stream-ok): %v", err)
	}
	if !finalEv.GetDone() || finalEv.GetOutput() != "final output" || len(finalEv.GetTrace()) != 1 {
		t.Fatalf("unexpected final event: %+v", finalEv)
	}
	if len(progress) != 2 || progress[0] != "step 1" || progress[1] != "step 2" {
		t.Fatalf("progress = %v, want [step 1 step 2]", progress)
	}

	if _, err := c.RunMetaPrompt(context.Background(), &protocol.RunMetaPrompt{Name: "stream-err"}, nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("RunMetaPrompt(stream-err) = %v, want boom", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	gotFirst := make(chan struct{}, 1)
	doneCh := make(chan error, 1)
	go func() {
		_, runErr := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{Name: "stream-hang"}, func(ev *protocol.MetaPromptEvent) {
			select {
			case gotFirst <- struct{}{}:
			default:
			}
		})
		doneCh <- runErr
	}()
	select {
	case <-gotFirst:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first progress frame")
	}
	cancel()
	select {
	case runErr := <-doneCh:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunMetaPrompt did not return promptly on cancel")
	}
	select {
	case <-hangupSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe hangup after RunMetaPrompt cancel")
	}
}

// tunnelDaemon listens at a socket of its own and greets each connection,
// as daemon "d": it answers a Tunnel and then echoes the tunnel's bytes,
// and leaves any other request unanswered, as a busy daemon does. stop
// takes the daemon away, as when it exits, leaving the connections it
// holds open.
func tunnelDaemon(t *testing.T) (path string, stop func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path = filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}})
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				if env.Type() == protocol.TypeTunnel {
					_ = s.Send(protocol.TypeTunneled, env.GetId(), &protocol.Tunneled{})
				}
				_, _ = io.Copy(conn, conn)
			}(conn)
		}
	}()
	return path, func() { ln.Close() }
}

// echoes reports whether rw sends back what is written to it, in time.
func echoes(rw io.ReadWriter) bool {
	done := make(chan bool, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := rw.Write([]byte("ping"))
		if err == nil {
			_, err = io.ReadFull(rw, buf)
		}
		done <- err == nil && string(buf) == "ping"
	}()
	select {
	case ok := <-done:
		return ok
	case <-time.After(2 * time.Second):
		return false
	}
}

// A request that fails, past its deadline on a busy daemon, leaves the
// streams the client holds open, and is not taken for the daemon's being
// out of reach; one to a daemon gone is. Only Close hangs those streams up.
func TestClientStreamsOutliveAFailedRequest(t *testing.T) {
	path, stop := tunnelDaemon(t)
	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tun, err := c.Tunnel(context.Background(), &protocol.Tunnel{Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = c.Nodes(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || Unreachable(err) {
		t.Fatalf("a request to a busy daemon: %v", err)
	}
	if !echoes(tun) {
		t.Fatal("a request timing out cut the tunnel")
	}

	stop()
	if _, err := c.Nodes(context.Background()); !Unreachable(err) {
		t.Fatalf("a request to a daemon gone: %v", err)
	}
	if !echoes(tun) {
		t.Fatal("the client hung up of itself")
	}

	c.Close()
	if echoes(tun) {
		t.Fatal("the tunnel outlived the client's Close")
	}
	if _, err := c.Nodes(context.Background()); !errors.Is(err, net.ErrClosed) || Unreachable(err) {
		t.Fatalf("a request on a closed client: %v", err)
	}
}

// A daemon too busy to greet in time is not taken for one out of reach,
// however the deadline's timer and the connection's own race.
func TestClientTakesAGreetingPastItsDeadlineForBusy(t *testing.T) {
	path, _ := tunnelDaemon(t)
	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	dir, err := os.MkdirTemp("", "mako")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	busy := filepath.Join(dir, "b.sock")
	ln, err := transport.Listen(busy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close() // held, and never greeted
		}
	}()
	c.path = busy
	for i := range 200 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		_, err := c.Nodes(ctx)
		cancel()
		if err == nil || Unreachable(err) {
			t.Fatalf("try %d: a daemon that did not greet in time: %v", i, err)
		}
	}
}
