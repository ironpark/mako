package mobiled_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/app/mobiled"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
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

// pairPhone pairs the phone's daemon with the desktop's by a pairing link,
// and waits until the phone sees the desktop linked and trusting it.
func pairPhone(ctx context.Context, t *testing.T, deskClient, mobClient *client.Client, deskNode string) {
	t.Helper()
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
			if n.GetId() == deskNode && n.GetTrustsUs() && n.GetLink() == protocol.LinkUp {
				found = true
				break
			}
		}
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for mobile -> desktop link; nodes=%+v", nodes)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A phone asks everything of other nodes. What a node itself answers, an
// error too, is passed on as it said it; a request that cannot reach the
// node says which node, while its asker still waits, and not that a
// deadline of the asker's own passed.
func TestMobiledSaysWhichNodeARequestDidNotReach(t *testing.T) {
	desk, deskCfg, _ := startFullDaemon(t, "desktop")
	mob, _, _ := startMobileDaemon(t, "phone")
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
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
	pairPhone(ctx, t, deskClient, mobClient, deskCfg.NodeID)

	_, err = mobClient.ReadFile(ctx, &protocol.ReadFile{NodeId: deskCfg.NodeID, Path: filepath.Join(t.TempDir(), "none.txt")})
	if err == nil || protocol.HasCode(err, protocol.CodeNodeUnreachable) || !strings.HasPrefix(err.Error(), protocol.RemotePrefix) ||
		strings.HasPrefix(err.Error(), protocol.RemotePrefix+protocol.RemotePrefix) {
		t.Fatalf("the desktop's own error, through the phone: %v, want it as the desktop said it, marked once", err)
	}

	if _, err := deskClient.ShutdownDaemon(ctx, true); err != nil {
		t.Fatalf("stop the desktop: %v", err)
	}
	const bound = 3 * time.Second
	// The desktop answers until it has stopped. The first requests after
	// that may still find its link up, and fail by the stream; once the
	// link is known gone, by the link. One that failed to reach it is not
	// followed by one that did.
	gone := false
	for stage := ""; stage != protocol.ReachLink; time.Sleep(100 * time.Millisecond) {
		asked, stop := context.WithTimeout(ctx, bound)
		_, err := mobClient.ReadFile(asked, &protocol.ReadFile{NodeId: deskCfg.NodeID, Path: "/none.txt"})
		late := asked.Err() != nil
		stop()
		if ctx.Err() != nil {
			t.Fatalf("the desktop never came to be without a link: last %v", err)
		}
		node, at, _, ok := protocol.NodeUnreachableOf(err)
		if !ok && !gone && err != nil && strings.HasPrefix(err.Error(), protocol.RemotePrefix) {
			continue // its own answer still
		}
		if !ok || node != "desktop" {
			t.Fatalf("a request to a desktop that is gone: %v, want desktop unreachable", err)
		}
		if late {
			t.Fatalf("the phone said so past the asker's own %v: %v", bound, err)
		}
		gone, stage = true, at
	}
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
	pairPhone(ctx, t, deskClient, mobClient, deskCfg.NodeID)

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

	t.Run("project files through phone", func(t *testing.T) {
		binaryPath := filepath.Join(workDir, "binary.bin")
		if err := os.WriteFile(binaryPath, []byte{1, 0, 2}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "notes.txt"), []byte("first line\n찾을 단어\nlast line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir, err := mobClient.ListDir(ctx, &protocol.ListDir{NodeId: deskCfg.NodeID, Path: workDir})
		if err != nil || len(dir.GetEntries()) != 3 {
			t.Fatalf("ListDir = %v, %v", dir, err)
		}
		binaryFile, err := mobClient.ReadFile(ctx, &protocol.ReadFile{NodeId: deskCfg.NodeID, Path: binaryPath})
		if err != nil || !binaryFile.GetBinary() {
			t.Fatalf("binary ReadFile = %v, %v", binaryFile, err)
		}
		piece, err := mobClient.ReadFile(ctx, &protocol.ReadFile{
			NodeId: deskCfg.NodeID, Path: binaryPath, Raw: true, Offset: 1, Max: 1,
		})
		if err != nil || !piece.GetTruncated() || piece.GetSize() != 3 || !slices.Equal(piece.GetData(), []byte{0}) {
			t.Fatalf("binary preview chunk = %v, %v", piece, err)
		}
		names, err := mobClient.Search(ctx, &protocol.Search{NodeId: deskCfg.NodeID, Root: workDir, Files: true})
		if err != nil || !slices.Contains(names.GetFiles(), "notes.txt") {
			t.Fatalf("file search = %v, %v", names, err)
		}
		result, err := mobClient.Search(ctx, &protocol.Search{NodeId: deskCfg.NodeID, Root: workDir, Query: "찾을 단어"})
		if err != nil || len(result.GetMatches()) != 1 || result.Matches[0].Path != "notes.txt" || result.Matches[0].Line != 2 {
			t.Fatalf("content search = %v, %v", result, err)
		}
	})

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
	checkEcho := func(msg string) {
		t.Helper()
		if _, err := tun.Write([]byte(msg)); err != nil {
			t.Fatalf("tunnel write: %v", err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(tun, buf); err != nil {
			t.Fatalf("tunnel read: %v", err)
		}
		if string(buf) != msg {
			t.Fatalf("tunnel echo = %q, want %q", buf, msg)
		}
	}
	checkEcho("ping")
	// Losing and regaining Internet validation must preserve the original
	// LAN stream, even when the configured set of WAN networks is empty.
	for _, kind := range []p2p.NetworkChangeKind{p2p.NetworkChangeTopology, p2p.NetworkChangeUp} {
		if err := mob.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: kind, Networks: []string{"@wan"}, ResetConnections: true}); err != nil {
			t.Fatal(err)
		}
		checkEcho("same stream")
	}

	// 8. ListSessions succeeds (returns desktop's sessions slice, empty here).
	if _, err := mobClient.Sessions(ctx); err != nil {
		t.Fatalf("mobile Sessions: %v", err)
	}

	// 9. Relaying WatchChat for a nonexistent remote session surfaces remote error cleanly.
	if err := mobClient.WatchChat(ctx, &protocol.WatchChat{NodeId: deskCfg.NodeID, SessionId: "no-such-session"}, func(*protocol.ChatLive) {}); err == nil || !strings.Contains(err.Error(), "no-such-session") {
		t.Fatalf("expected remote unknown session error from WatchChat relay, got: %v", err)
	}

	// 10. Relayed SubscribeSession unpacks zstd-packed frames (>1 KiB compressible)
	// before delivering them to an unpacked local front-end socket (such as Android).
	opened, err := mobClient.Open(ctx, &protocol.OpenSession{
		NodeId:  deskCfg.NodeID,
		Project: workDir,
		Agent:   "shell",
	})
	if err != nil {
		t.Fatalf("relayed StartSession: %v", err)
	}
	largeDraft := strings.Repeat("compressible draft text for mobile relay unpacking test. ", 64)
	if _, err := mobClient.SessionAction(ctx, &protocol.SessionAction{
		NodeId:    deskCfg.NodeID,
		SessionId: opened.GetId(),
		ClientId:  "phone-test",
		ClientSeq: 1,
		Action:    &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: largeDraft}},
	}); err != nil {
		t.Fatalf("relayed SessionAction(SetDraft): %v", err)
	}

	rawConn, err := net.DialTimeout("unix", mob.Socket(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial mobiled unix socket: %v", err)
	}
	defer rawConn.Close()
	_ = rawConn.SetDeadline(time.Now().Add(10 * time.Second))
	localStream := transport.NewStream(rawConn)
	if _, err := transport.Greet(localStream, &protocol.Hello{Name: "android-sim", Version: config.Version}); err != nil {
		t.Fatalf("greet mobiled: %v", err)
	}
	if err := localStream.Send(protocol.TypeSubscribeSession, "sub1", &protocol.SubscribeSession{
		NodeId:    deskCfg.NodeID,
		SessionId: opened.GetId(),
		ClientId:  "android-sim",
	}); err != nil {
		t.Fatalf("send SubscribeSession: %v", err)
	}
	// Read raw length header directly like Android Stream.kt (no packedBit tolerance).
	var hdr [4]byte
	if _, err := io.ReadFull(rawConn, hdr[:]); err != nil {
		t.Fatalf("read HostSubscribed header: %v", err)
	}
	rawLen := binary.BigEndian.Uint32(hdr[:])
	if rawLen&(1<<31) != 0 || rawLen&(1<<30) != 0 {
		t.Fatalf("expected unpacked plain frame on local socket, got header 0x%08x", rawLen)
	}
	payload := make([]byte, rawLen)
	if _, err := io.ReadFull(rawConn, payload); err != nil {
		t.Fatalf("read HostSubscribed payload: %v", err)
	}
	var env protocol.Envelope
	if err := proto.Unmarshal(payload, &env); err != nil {
		t.Fatalf("unmarshal plain HostSubscribed envelope: %v", err)
	}
	sub := env.GetHostSubscribed()
	if sub == nil || sub.GetState().GetDraft().GetText() != largeDraft {
		t.Fatalf("unexpected HostSubscribed draft len=%d, want %d", len(sub.GetState().GetDraft().GetText()), len(largeDraft))
	}

	// 11. Live Rename updates Self().Name without dropping the peer link.
	mob.Rename("phone-live")
	if got := mob.Self().GetName(); got != "phone-live" {
		t.Fatalf("Self().Name after live Rename = %q, want %q", got, "phone-live")
	}
	if _, err := mobClient.ReadFile(ctx, &protocol.ReadFile{NodeId: deskCfg.NodeID, Path: helloPath}); err != nil {
		t.Fatalf("relayed ReadFile after live Rename failed: %v", err)
	}

	// 12. Forward RPCs (ForwardDial, RemoteForwardListen, RemoteForwardAccept,
	// DetectSessionPorts, ForwardSSHAgent) relay end-to-end through mobiled.
	t.Run("forward RPCs through phone", func(t *testing.T) {
		if _, s, err := mobClient.ForwardDial(ctx, &protocol.ForwardDial{NodeId: mobCfg.NodeID, Port: 80}); !protocol.HasCode(err, protocol.CodeUnsupported) {
			if s != nil {
				_ = s.Close()
			}
			t.Fatalf("expected CodeUnsupported for local mobile ForwardDial, got %v", err)
		}

		fwdEchoLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer fwdEchoLn.Close()
		go func() {
			for {
				c, aerr := fwdEchoLn.Accept()
				if aerr != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(nc, nc)
				}(c)
			}
		}()
		fwdPort := fwdEchoLn.Addr().(*net.TCPAddr).Port

		_, dialStream, err := mobClient.ForwardDial(ctx, &protocol.ForwardDial{
			NodeId: deskCfg.NodeID,
			Port:   int32(fwdPort),
		})
		if err != nil {
			t.Fatalf("relayed ForwardDial: %v", err)
		}
		if _, err := dialStream.Write([]byte("mob-fwd")); err != nil {
			_ = dialStream.Close()
			t.Fatalf("ForwardDial write: %v", err)
		}
		gotBuf := make([]byte, 7)
		if _, err := io.ReadFull(dialStream, gotBuf); err != nil || string(gotBuf) != "mob-fwd" {
			_ = dialStream.Close()
			t.Fatalf("ForwardDial echo = %q (%v), want mob-fwd", gotBuf, err)
		}
		_ = dialStream.Close()

		rf, err := mobClient.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
			NodeId:   deskCfg.NodeID,
			BindHost: "127.0.0.1",
			BindPort: 0,
		})
		if err != nil {
			t.Fatalf("relayed OpenRemoteForwardListen: %v", err)
		}
		defer rf.Close()

		accErrCh := make(chan error, 1)
		go func() {
			ev, rerr := rf.Recv()
			if rerr != nil {
				accErrCh <- rerr
				return
			}
			_, accStream, aerr := mobClient.RemoteForwardAccept(ctx, &protocol.RemoteForwardAccept{
				NodeId:     deskCfg.NodeID,
				ListenerId: ev.GetListenerId(),
				AcceptId:   ev.GetAcceptId(),
			})
			if aerr != nil {
				accErrCh <- aerr
				return
			}
			defer accStream.Close()
			in := make([]byte, 4)
			if _, rerr := io.ReadFull(accStream, in); rerr != nil {
				accErrCh <- rerr
				return
			}
			_, werr := accStream.Write(append([]byte("ok:"), in...))
			accErrCh <- werr
		}()

		deskConn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(rf.Ready().GetBoundPort()))), 3*time.Second)
		if err != nil {
			t.Fatalf("dial remote bound port: %v", err)
		}
		_, _ = deskConn.Write([]byte("cell"))
		deskOut, err := io.ReadAll(deskConn)
		_ = deskConn.Close()
		if err != nil || string(deskOut) != "ok:cell" {
			t.Fatalf("remote forward reply = %q (%v), want ok:cell", deskOut, err)
		}
		if aerr := <-accErrCh; aerr != nil {
			t.Fatalf("RemoteForwardAccept relay: %v", aerr)
		}

		if _, err := mobClient.DetectSessionPorts(ctx, &protocol.DetectSessionPorts{
			NodeId:    deskCfg.NodeID,
			SessionId: opened.GetId(),
		}); err != nil {
			t.Fatalf("relayed DetectSessionPorts: %v", err)
		}

		if runtime.GOOS != "windows" {
			saConn, saStream, err := mobClient.ForwardSSHAgent(ctx, &protocol.ForwardSSHAgent{
				NodeId:    deskCfg.NodeID,
				SessionId: opened.GetId(),
			})
			if err != nil {
				t.Fatalf("relayed ForwardSSHAgent: %v", err)
			}
			if saConn.GetUnixPath() == "" {
				_ = saStream.Close()
				t.Fatal("expected non-empty ForwardConnected.UnixPath for ForwardSSHAgent")
			}
			_ = saStream.Close()
		}
	})
}
