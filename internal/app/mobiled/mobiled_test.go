package mobiled_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/app/mobiled"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func startFullDaemon(t *testing.T, name string) (*daemon.Daemon, *config.Config, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako-desk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runDir, err := config.RunDir(dir); err == nil {
			_ = os.RemoveAll(runDir)
		}
		_ = os.RemoveAll(dir)
	})
	cfg := config.Default()
	cfg.Name = name
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	t.Setenv("MAKO_HOME", dir)
	d := daemon.New(cfg, slog.New(slog.DiscardHandler))
	d.SetLANOnly(true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("desktop daemon exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("desktop daemon did not become ready")
	}
	return d, cfg, dir
}

func startMobileDaemon(t *testing.T, name string) (*mobiled.Daemon, *config.Config, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako-mobd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runDir, err := config.RunDir(dir); err == nil {
			_ = os.RemoveAll(runDir)
		}
		_ = os.RemoveAll(dir)
	})
	cfg := config.Default()
	cfg.Name = name
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	t.Setenv("MAKO_HOME", dir)
	d := mobiled.New(cfg, slog.New(slog.DiscardHandler))
	d.SetLANOnly(true)
	d.SetMobile(false) // allow loopback peer dialing in in-process LANOnly test
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("mobile daemon exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("mobile daemon did not become ready")
	}
	return d, cfg, dir
}

func TestMobiledPeersAndRelaysToFullDaemon(t *testing.T) {
	desk, deskCfg, _ := startFullDaemon(t, "desktop")
	mob, mobCfg, _ := startMobileDaemon(t, "phone")

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	deskClient, err := client.Dial(ctx, desk.Socket())
	if err != nil {
		t.Fatalf("dial desktop: %v", err)
	}
	defer deskClient.Close()

	mobClient, err := client.Dial(ctx, mob.Socket())
	if err != nil {
		t.Fatalf("dial mobile: %v", err)
	}
	defer mobClient.Close()

	// 1. Pair phone with desktop via Access pair + join.
	pairInfo, err := deskClient.Access(ctx, &protocol.Access{Op: "pair"})
	if err != nil {
		t.Fatalf("desktop pair: %v", err)
	}
	link := pairInfo.GetPairing().GetLink()
	if link == "" {
		t.Fatal("empty pairing link")
	}
	joined, err := mobClient.Access(ctx, &protocol.Access{Op: "join", Key: link})
	if err != nil {
		t.Fatalf("mobile join: %v", err)
	}
	if joined.GetJoined() != "desktop" {
		t.Fatalf("joined = %q, want desktop", joined.GetJoined())
	}

	// Wait until mobile sees desktop linked and trusting us.
	deadline := time.Now().Add(10 * time.Second)
	for {
		nodes, err := mobClient.Nodes(ctx)
		if err != nil {
			t.Fatalf("mobile Nodes: %v", err)
		}
		found := false
		for _, n := range nodes {
			if n.GetId() == deskCfg.NodeID && n.GetTrustsUs() && n.GetLink() == protocol.LinkUp {
				found = true
				break
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for mobile -> desktop link; nodes=%+v", nodes)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 2. Watch stream delivers initial Changed event.
	watchCtx, watchCancel := context.WithCancel(ctx)
	watchGot := make(chan *protocol.Changed, 4)
	go func() {
		_ = mobClient.WatchAs(watchCtx, &protocol.Watch{Approvals: true, Secrets: true}, func(c *protocol.Changed) {
			select {
			case watchGot <- c:
			default:
			}
		})
	}()
	select {
	case c := <-watchGot:
		if !c.GetNodes() || !c.GetSessions() {
			t.Fatalf("initial watch event missing flags: %+v", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial Watch Changed")
	}
	watchCancel()

	// 3. Generic unary relay: ReadFile on desktop through mobile daemon.
	workDir := t.TempDir()
	helloPath := filepath.Join(workDir, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("hello from desktop"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := mobClient.ReadFile(ctx, &protocol.ReadFile{NodeId: deskCfg.NodeID, Path: helloPath})
	if err != nil {
		t.Fatalf("relayed ReadFile: %v", err)
	}
	if got := string(f.GetData()); got != "hello from desktop" {
		t.Fatalf("relayed ReadFile = %q, want %q", got, "hello from desktop")
	}

	// 4. Local mobile ReadFile returns CodeUnsupported.
	if _, err := mobClient.ReadFile(ctx, &protocol.ReadFile{NodeId: mobCfg.NodeID, Path: helloPath}); err == nil {
		t.Fatal("expected unsupported error for local mobile ReadFile")
	} else {
		var ce *protocol.CodedError
		if !errors.As(err, &ce) || ce.Code != protocol.CodeUnsupported {
			t.Fatalf("expected CodeUnsupported, got %T: %v", err, err)
		}
	}

	// 5. Remote workspace edit & read through mobile daemon.
	delta := &protocol.WorkspaceState{
		Spaces: map[string]*protocol.SpaceEntry{
			"sp1": {Id: "sp1", Name: &protocol.StringReg{Value: "Mobile Space"}},
		},
	}
	if _, err := mobClient.SetWorkspace(ctx, &protocol.Workspace{ToNode: deskCfg.NodeID, State: delta}); err != nil {
		t.Fatalf("SetWorkspace on desktop: %v", err)
	}
	gotWS, err := mobClient.WorkspaceOf(ctx, deskCfg.NodeID)
	if err != nil {
		t.Fatalf("WorkspaceOf desktop: %v", err)
	}
	if gotWS.GetState().GetSpaces()["sp1"].GetName().GetValue() != "Mobile Space" {
		t.Fatalf("remote workspace missing sp1: %+v", gotWS.GetState())
	}

	// 6. Local mobile workspace edit & read.
	localDelta := &protocol.WorkspaceState{
		Spaces: map[string]*protocol.SpaceEntry{
			"local1": {Id: "local1", Name: &protocol.StringReg{Value: "Phone Local"}},
		},
	}
	if _, err := mobClient.SetWorkspace(ctx, &protocol.Workspace{State: localDelta}); err != nil {
		t.Fatalf("SetWorkspace local: %v", err)
	}
	localWS, err := mobClient.Workspace(ctx)
	if err != nil {
		t.Fatalf("Workspace local: %v", err)
	}
	if localWS.GetState().GetSpaces()["local1"].GetName().GetValue() != "Phone Local" {
		t.Fatalf("local workspace missing local1: %+v", localWS.GetState())
	}

	// 7. Streaming relay: TCP tunnel through mobile daemon to desktop loopback.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		conn, err := echoLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()
	port := echoLn.Addr().(*net.TCPAddr).Port
	tun, err := mobClient.Tunnel(ctx, &protocol.Tunnel{NodeId: deskCfg.NodeID, Port: int32(port)})
	if err != nil {
		t.Fatalf("relayed Tunnel: %v", err)
	}
	defer tun.Close()
	if _, err := tun.Write([]byte("ping")); err != nil {
		t.Fatalf("tunnel write: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(tun, buf); err != nil {
		t.Fatalf("tunnel read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("tunnel echo = %q, want ping", string(buf))
	}

	// 8. ListSessions succeeds (returns desktop's sessions slice, empty here).
	if _, err := mobClient.Sessions(ctx); err != nil {
		t.Fatalf("mobile Sessions: %v", err)
	}

	// 9. Relaying WatchChat for a nonexistent remote session surfaces remote error cleanly.
	if err := mobClient.WatchChat(ctx, &protocol.WatchChat{NodeId: deskCfg.NodeID, SessionId: "no-such-session"}, func(*protocol.ChatLive) {}); err == nil || !strings.Contains(err.Error(), "no-such-session") {
		t.Fatalf("expected remote unknown session error from WatchChat relay, got: %v", err)
	}
}
