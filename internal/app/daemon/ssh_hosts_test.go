package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func installFakeSSH(t *testing.T, extraHandler string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh")
	script := `#!/bin/sh
` + extraHandler + `
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    shift # target
    break
  fi
  shift
done
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = old })
}

func waitForSSHNode(t *testing.T, cli *client.Client, nodeID, wantLink string) *protocol.Node {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		nodes, err := cli.Nodes(context.Background())
		if err == nil {
			for _, n := range nodes {
				if n.GetId() == nodeID && n.GetLink() == wantLink {
					return n
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	nodes, _ := cli.Nodes(context.Background())
	t.Fatalf("timed out waiting for SSH node %q link=%q; nodes=%+v", nodeID, wantLink, nodes)
	return nil
}

func TestDaemonDirectSSHHostLifecycleAndOps(t *testing.T) {
	installFakeSSH(t, "")
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "local-node"
	cfg.Name = "laptop"
	cfg.P2P.Disabled = true
	cfg.SSHHosts = []config.SSHHost{
		{
			ID:   "gpu1",
			Name: "GPU Box",
			Host: "gpu.local",
			User: "dev",
			Mode: config.SSHModeDirect,
		},
	}

	d := New(cfg, nil)
	d.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-d.Ready()

	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:gpu1"
	n := waitForSSHNode(t, cli, nodeID, protocol.LinkUp)
	if n.GetSource() != "ssh" || n.GetName() != "GPU Box" || !n.GetTrustsUs() || !slices.Contains(n.GetFeatures(), sshremote.FeatureSSHDirect) {
		t.Fatalf("unexpected SSH node: %+v", n)
	}

	// File ops routed to direct SSH node.
	work := t.TempDir()
	targetFile := filepath.Join(work, "note.txt")
	if _, err := cli.WriteFile(ctx, &protocol.WriteFile{
		NodeId: nodeID,
		Path:   targetFile,
		Data:   []byte("via direct ssh daemon"),
	}); err != nil {
		t.Fatalf("WriteFile via SSH node: %v", err)
	}
	rf, err := cli.ReadFile(ctx, &protocol.ReadFile{NodeId: nodeID, Path: targetFile})
	if err != nil || string(rf.GetData()) != "via direct ssh daemon" {
		t.Fatalf("ReadFile = (%q, %v)", string(rf.GetData()), err)
	}
	listing, err := cli.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: work})
	if err != nil || len(listing.GetEntries()) != 1 {
		t.Fatalf("ListDir = (%+v, %v)", listing, err)
	}

	// Session open, list, rename, close on direct SSH node.
	sess, err := cli.Open(ctx, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "shell",
		Project: work,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open direct SSH session: %v", err)
	}
	if sess.GetNodeId() != nodeID {
		t.Fatalf("session node_id = %q, want %q", sess.GetNodeId(), nodeID)
	}
	renamed, err := cli.Rename(ctx, &protocol.RenameSession{NodeId: nodeID, SessionId: sess.GetId(), Name: "remote-shell"})
	if err != nil || renamed.GetName() != "remote-shell" {
		t.Fatalf("Rename = (%+v, %v)", renamed, err)
	}
	if err := cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()}); err != nil {
		t.Fatalf("Kill direct SSH session: %v", err)
	}

	// Access relink works even with P2P disabled.
	if _, err := cli.Access(ctx, &protocol.Access{Op: "relink", NodeId: nodeID}); err != nil {
		t.Fatalf("Access relink on SSH host failed: %v", err)
	}

	// Live config sync removes the SSH host cleanly.
	d.ssh.sync(nil)
	nodes, err := cli.Nodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if node.GetId() == nodeID {
			t.Fatalf("SSH node %q still present after removal", nodeID)
		}
	}
}

func TestDaemonTunneledSSHRemoteMakod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket tunnel test")
	}
	// Start a second real makod acting as the "remote" daemon.
	remoteDir := t.TempDir()
	remoteCfg := config.Default()
	remoteCfg.NodeID = "remote-real-node"
	remoteCfg.Name = "remote-box"
	remoteCfg.P2P.Disabled = true
	remoteD := New(remoteCfg, nil)
	remoteD.dir = remoteDir

	ctx, cancel := context.WithCancel(context.Background())
	remoteDone := make(chan error, 1)
	go func() { remoteDone <- remoteD.Run(ctx) }()
	defer func() {
		cancel()
		<-remoteDone
	}()
	<-remoteD.Ready()

	// Fake ssh that:
	// - when invoked with `-N ... -L localSock:remoteSock`, creates a symlink
	//   from localSock -> remoteSock and sleeps until killed.
	// - when invoked with remote probe/ensure scripts, reports MAKOD=/bin/true
	//   and SOCK=<remoteD.Socket()>.
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh-tun")
	script := `#!/bin/sh
if [ "$1" = "-N" ]; then
  # Parse -L local:remote
  while [ $# -gt 0 ]; do
    if [ "$1" = "-L" ]; then
      shift
      _l="${1%%:*}"
      _r="${1#*:}"
      ln -sf "$_r" "$_l"
      trap 'rm -f "$_l"; exit 0' TERM INT
      while true; do sleep 1; done
    fi
    shift
  done
  exit 1
fi
case "$*" in
  *MAKOD=*)
    printf 'OS=Linux\nARCH=x86_64\nHOSTNAME=remote-box\nHOME=%s\nSHELL=/bin/sh\nMAKOD=/bin/true\nAGENTS=claude\n' "` + remoteDir + `"
    exit 0
    ;;
  *SOCK=*)
    printf 'SOCK=%s\n' "` + remoteD.Socket() + `"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = old })

	localDir := t.TempDir()
	localCfg := config.Default()
	localCfg.NodeID = "local-laptop"
	localCfg.Name = "laptop"
	localCfg.P2P.Disabled = true
	localCfg.SSHHosts = []config.SSHHost{
		{
			ID:   "tun1",
			Name: "Remote Makod",
			Host: "remote.example",
			Mode: config.SSHModeAuto,
		},
	}
	localD := New(localCfg, nil)
	localD.dir = localDir
	localDone := make(chan error, 1)
	go func() { localDone <- localD.Run(ctx) }()
	defer func() {
		cancel()
		<-localDone
	}()
	<-localD.Ready()

	cli, err := client.Dial(ctx, localD.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:tun1"
	n := waitForSSHNode(t, cli, nodeID, protocol.LinkUp)
	if !slices.Contains(n.GetFeatures(), sshremote.FeatureSSHDaemon) {
		t.Fatalf("expected ssh:daemon feature, got %v", n.GetFeatures())
	}

	// Verify RPC forwarding clears node_id so remoteD serves ListDir locally.
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "from-remote.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	listing, err := cli.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: work})
	if err != nil || len(listing.GetEntries()) != 1 || listing.GetEntries()[0].GetName() != "from-remote.txt" {
		t.Fatalf("forwarded ListDir via SSH daemon tunnel = (%+v, %v)", listing, err)
	}

	// Relative and ~/ paths resolve against the remote host's probed HOME
	// (remoteDir in this test) without failing with "the path must be absolute"
	// or "no such file or directory".
	relSub := filepath.Join(remoteDir, "projects", "demo")
	if err := os.MkdirAll(relSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relSub, "readme.md"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"projects/demo", "./projects/demo", "~/projects/demo"} {
		dirRes, err := cli.ListDir(ctx, &protocol.ListDir{NodeId: nodeID, Path: p})
		if err != nil || len(dirRes.GetEntries()) != 1 || dirRes.GetEntries()[0].GetName() != "readme.md" {
			t.Fatalf("ListDir(%q) via SSH daemon tunnel = (%+v, %v)", p, dirRes, err)
		}
	}
	sess, err := cli.Open(ctx, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "shell",
		Project: "projects/demo",
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open via SSH daemon tunnel with relative project: %v", err)
	}
	if sess.GetProject() != relSub {
		t.Fatalf("session project = %q, want %q", sess.GetProject(), relSub)
	}
	_ = cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()})

	// FileOp and WriteFile remain strictly absolute: relative, whitespace, and ~
	// paths must be rejected by the remote daemon instead of deleting remoteHome.
	for _, bad := range []string{".", "./", "   ", "~", "projects/demo"} {
		if _, err := cli.FileOp(ctx, &protocol.FileOp{NodeId: nodeID, Op: protocol.FileDelete, Path: bad}); err == nil {
			t.Errorf("tunneled FileDelete(%q) succeeded, want error", bad)
		}
		if _, err := cli.WriteFile(ctx, &protocol.WriteFile{NodeId: nodeID, Path: bad, Data: []byte("x")}); err == nil {
			t.Errorf("tunneled WriteFile(%q) succeeded, want error", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(relSub, "readme.md")); err != nil {
		t.Fatalf("remote files damaged after rejected FileDelete: %v", err)
	}

	// WatchFiles relayed through relayToPeer normalizes both initial and
	// subsequent update frames against remoteHome.
	relSub2 := filepath.Join(remoteDir, "projects", "second")
	if err := os.MkdirAll(relSub2, 0o755); err != nil {
		t.Fatal(err)
	}
	watchCtx, watchCancel := context.WithCancel(ctx)
	changedCh := make(chan *protocol.FilesChanged, 8)
	watchMore := make(chan *protocol.WatchFiles, 2)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- cli.WatchFiles(watchCtx, &protocol.WatchFiles{
			NodeId: nodeID,
			Paths:  []string{"projects/demo"},
		}, watchMore, func(ch *protocol.FilesChanged) {
			changedCh <- ch
		})
	}()
	// Wait for the initial empty FilesChanged ack.
	select {
	case <-changedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for relayed WatchFiles ack")
	}
	touched := filepath.Join(relSub, "touched.txt")
	if err := os.WriteFile(touched, []byte("change"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case ch := <-changedCh:
		if !slices.Contains(ch.GetPaths(), relSub) && !slices.Contains(ch.GetPaths(), touched) {
			t.Fatalf("relayed WatchFiles changed paths = %v, want %q or %q", ch.GetPaths(), relSub, touched)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for relayed WatchFiles notification on normalized relative path")
	}
	// Send a subsequent WatchFiles update with a new relative path on the same stream.
	watchMore <- &protocol.WatchFiles{
		NodeId: nodeID,
		Paths:  []string{"./projects/second"},
	}
	deadline := time.Now().Add(5 * time.Second)
	touched2 := filepath.Join(relSub2, "second.txt")
	matchedSecond := false
	for !matchedSecond && time.Now().Before(deadline) {
		if err := os.WriteFile(touched2, []byte(time.Now().String()), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case ch := <-changedCh:
			if slices.Contains(ch.GetPaths(), relSub2) || slices.Contains(ch.GetPaths(), touched2) {
				matchedSecond = true
			}
		case <-time.After(150 * time.Millisecond):
		}
	}
	if !matchedSecond {
		t.Fatalf("timed out waiting for relayed WatchFiles notification after relative update to %q", relSub2)
	}
	watchCancel()
	<-watchDone

	// OpenSession over the SSH daemon tunnel must stamp the returned SessionInfo
	// with "ssh:tun1" (not remoteD's internal "remote-real-node", which is
	// unreachable when P2P is disabled) so an immediate Attach succeeds.
	sess, err = cli.Open(ctx, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "shell",
		Project: work,
		Args:    []string{"-c", "printf 'ATTACH_OK\\n'; sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open via SSH daemon tunnel: %v", err)
	}
	if sess.GetNodeId() != nodeID {
		t.Fatalf("tunneled Open node_id = %q, want %q", sess.GetNodeId(), nodeID)
	}
	renamed, err := cli.Rename(ctx, &protocol.RenameSession{
		NodeId:    sess.GetNodeId(),
		SessionId: sess.GetId(),
		Name:      "tunneled-shell",
	})
	if err != nil || renamed.GetNodeId() != nodeID || renamed.GetName() != "tunneled-shell" {
		t.Fatalf("tunneled Rename = (%+v, %v)", renamed, err)
	}

	attCtx, attCancel := context.WithTimeout(ctx, 5*time.Second)
	defer attCancel()
	att, err := cli.AttachStream(attCtx, &protocol.Attach{
		NodeId:    sess.GetNodeId(),
		SessionId: sess.GetId(),
		Replay:    true,
	})
	if err != nil {
		t.Fatalf("AttachStream using returned SessionInfo.NodeId %q failed: %v", sess.GetNodeId(), err)
	}
	defer att.Close()

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() {
		var buf []byte
		for {
			ev, err := att.Recv()
			if err != nil {
				return
			}
			if ev.Kind == protocol.EventError {
				select {
				case errCh <- ev.Err:
				default:
				}
				return
			}
			buf = append(buf, ev.Data...)
			if got := string(buf); containsSubstring(got, "ATTACH_OK") {
				select {
				case outCh <- got:
				default:
				}
				return
			}
		}
	}()
	select {
	case <-outCh:
	case err := <-errCh:
		t.Fatalf("AttachStream returned protocol error: %v", err)
	case <-attCtx.Done():
		t.Fatal("timed out waiting for ATTACH_OK over tunneled AttachStream")
	}

	// Simulate a state change and send input while attached: the SSH host must
	// remain LinkUp and keep the active AttachStream alive.
	remoteD.changes.fire(true, true)
	if err := att.Input([]byte("printf 'STILL_CONNECTED\\n'\r")); err != nil {
		t.Fatalf("AttachStream Input after state change: %v", err)
	}
	_ = cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()})
}

func TestPrepareDaemonRequestCoverageAndSafety(t *testing.T) {
	m := newSSHManager(nil)
	nodeID := "ssh:dev"
	m.entries[nodeID] = &sshEntry{
		host:  config.SSHHost{ID: "dev", Host: "dev.local", DefaultDir: "work/default"},
		probe: sshremote.ProbeResult{Home: "/home/dev"},
	}

	// FileOp and WriteFile MUST NOT expand relative, whitespace, or ~ paths.
	for _, bad := range []string{".", "./", "   ", "~", "../..", "sub/file"} {
		fo := m.prepareDaemonRequest(nodeID, &protocol.FileOp{
			NodeId: nodeID,
			Op:     protocol.FileDelete,
			Path:   bad,
			To:     bad,
		}).(*protocol.FileOp)
		if fo.GetNodeId() != "" || fo.GetPath() != bad || fo.GetTo() != bad {
			t.Errorf("FileOp(%q) = %+v, want untouched path/to with cleared node_id", bad, fo)
		}
		wf := m.prepareDaemonRequest(nodeID, &protocol.WriteFile{
			NodeId: nodeID,
			Path:   bad,
		}).(*protocol.WriteFile)
		if wf.GetNodeId() != "" || wf.GetPath() != bad {
			t.Errorf("WriteFile(%q) = %+v, want untouched path with cleared node_id", bad, wf)
		}
	}

	// Whitespace-only paths on non-ListDir RPCs must not expand to remoteHome.
	if rf := m.prepareDaemonRequest(nodeID, &protocol.ReadFile{NodeId: nodeID, Path: "   "}).(*protocol.ReadFile); rf.GetPath() != "   " {
		t.Fatalf("ReadFile(whitespace) = %q, want unchanged", rf.GetPath())
	}

	// Full RPC coverage.
	if osReq := m.prepareDaemonRequest(nodeID, &protocol.OpenSession{
		NodeId:   nodeID,
		Worktree: &protocol.Worktree{Repo: "repos/app", Path: "~/wt/app"},
	}).(*protocol.OpenSession); osReq.GetProject() != "/home/dev/work/default" ||
		osReq.GetWorktree().GetRepo() != "/home/dev/repos/app" ||
		osReq.GetWorktree().GetPath() != "/home/dev/wt/app" {
		t.Fatalf("OpenSession = %+v", osReq)
	}
	if ld := m.prepareDaemonRequest(nodeID, &protocol.ListDir{NodeId: nodeID, Path: `~\sub`}).(*protocol.ListDir); ld.GetPath() != "/home/dev/sub" {
		t.Fatalf("ListDir = %q", ld.GetPath())
	}
	if wf := m.prepareDaemonRequest(nodeID, &protocol.WatchFiles{
		NodeId: nodeID,
		Paths:  []string{"projects/a", "~/b"},
		Trees:  []string{"./repo", ""},
	}).(*protocol.WatchFiles); !slices.Equal(wf.GetPaths(), []string{"/home/dev/projects/a", "/home/dev/b"}) ||
		!slices.Equal(wf.GetTrees(), []string{"/home/dev/repo", ""}) {
		t.Fatalf("WatchFiles = %+v", wf)
	}
	if sf := m.prepareDaemonRequest(nodeID, &protocol.StageFile{NodeId: nodeID, Path: ""}).(*protocol.StageFile); sf.GetPath() != "" {
		t.Fatalf("StageFile empty path = %q, want empty", sf.GetPath())
	}
	if sf := m.prepareDaemonRequest(nodeID, &protocol.StageFile{NodeId: nodeID, Path: "~/.cache/mako/drop/a.txt"}).(*protocol.StageFile); sf.GetPath() != "/home/dev/.cache/mako/drop/a.txt" {
		t.Fatalf("StageFile relative = %q", sf.GetPath())
	}
	if sr := m.prepareDaemonRequest(nodeID, &protocol.Search{NodeId: nodeID, Root: "proj"}).(*protocol.Search); sr.GetRoot() != "/home/dev/proj" {
		t.Fatalf("Search = %q", sr.GetRoot())
	}
	if gs := m.prepareDaemonRequest(nodeID, &protocol.GitStatus{NodeId: nodeID, Path: "proj"}).(*protocol.GitStatus); gs.GetPath() != "/home/dev/proj" {
		t.Fatalf("GitStatus = %q", gs.GetPath())
	}
	if gd := m.prepareDaemonRequest(nodeID, &protocol.GitDiff{NodeId: nodeID, Root: "proj"}).(*protocol.GitDiff); gd.GetRoot() != "/home/dev/proj" {
		t.Fatalf("GitDiff = %q", gd.GetRoot())
	}
	if gl := m.prepareDaemonRequest(nodeID, &protocol.GitLog{NodeId: nodeID, Root: "proj"}).(*protocol.GitLog); gl.GetRoot() != "/home/dev/proj" {
		t.Fatalf("GitLog = %q", gl.GetRoot())
	}
	if gsh := m.prepareDaemonRequest(nodeID, &protocol.GitShow{NodeId: nodeID, Root: "proj"}).(*protocol.GitShow); gsh.GetRoot() != "/home/dev/proj" {
		t.Fatalf("GitShow = %q", gsh.GetRoot())
	}
	if gr := m.prepareDaemonRequest(nodeID, &protocol.GitRun{
		NodeId:   nodeID,
		Root:     "proj",
		Worktree: &protocol.Worktree{Repo: "proj", Path: "../proj-wt"},
	}).(*protocol.GitRun); gr.GetRoot() != "/home/dev/proj" ||
		gr.GetWorktree().GetRepo() != "/home/dev/proj" ||
		gr.GetWorktree().GetPath() != "/home/proj-wt" {
		t.Fatalf("GitRun = %+v", gr)
	}
	if gsc := m.prepareDaemonRequest(nodeID, &protocol.GitScopedChanges{NodeId: nodeID, Path: "~/proj", DiffScope: protocol.DiffScopeBranch}).(*protocol.GitScopedChanges); gsc.GetPath() != "/home/dev/proj" || gsc.GetNodeId() != "" {
		t.Fatalf("GitScopedChanges = %+v", gsc)
	}
	if gds := m.prepareDaemonRequest(nodeID, &protocol.GitDiffSearch{NodeId: nodeID, Root: "proj", Query: "hi"}).(*protocol.GitDiffSearch); gds.GetRoot() != "/home/dev/proj" || gds.GetNodeId() != "" {
		t.Fatalf("GitDiffSearch = %+v", gds)
	}
	if fl := m.prepareDaemonRequest(nodeID, &protocol.ForgeList{NodeId: nodeID, Root: "proj"}).(*protocol.ForgeList); fl.GetRoot() != "/home/dev/proj" {
		t.Fatalf("ForgeList = %q", fl.GetRoot())
	}
	if fv := m.prepareDaemonRequest(nodeID, &protocol.ForgeView{NodeId: nodeID, Root: "~/proj"}).(*protocol.ForgeView); fv.GetRoot() != "/home/dev/proj" {
		t.Fatalf("ForgeView = %q", fv.GetRoot())
	}
	if fr := m.prepareDaemonRequest(nodeID, &protocol.ForgeRun{NodeId: nodeID, Root: "./proj"}).(*protocol.ForgeRun); fr.GetRoot() != "/home/dev/proj" {
		t.Fatalf("ForgeRun = %q", fr.GetRoot())
	}
	if rt := m.prepareDaemonRequest(nodeID, &protocol.RepoTrust{NodeId: nodeID, Op: protocol.RepoTrustShow, Path: "proj/.mako/hooks.toml"}).(*protocol.RepoTrust); rt.GetPath() != "/home/dev/proj/.mako/hooks.toml" {
		t.Fatalf("RepoTrust show = %q", rt.GetPath())
	}
	if rt := m.prepareDaemonRequest(nodeID, &protocol.RepoTrust{NodeId: nodeID, Op: protocol.RepoTrustList}).(*protocol.RepoTrust); rt.GetPath() != "" {
		t.Fatalf("RepoTrust list path = %q, want empty", rt.GetPath())
	}
	if rpa := m.prepareDaemonRequest(nodeID, &protocol.ReadProjectAgents{NodeId: nodeID, Path: "proj"}).(*protocol.ReadProjectAgents); rpa.GetPath() != "/home/dev/proj" {
		t.Fatalf("ReadProjectAgents = %q", rpa.GetPath())
	}
	if rap := m.prepareDaemonRequest(nodeID, &protocol.RunAgentPrompt{NodeId: nodeID, Project: "~/proj"}).(*protocol.RunAgentPrompt); rap.GetProject() != "/home/dev/proj" {
		t.Fatalf("RunAgentPrompt = %q", rap.GetProject())
	}
	if rsa := m.prepareDaemonRequest(nodeID, &protocol.RelaySpawnAgent{NodeId: nodeID, Folder: "proj"}).(*protocol.RelaySpawnAgent); rsa.GetFolder() != "/home/dev/proj" {
		t.Fatalf("RelaySpawnAgent = %q", rsa.GetFolder())
	}
	if ra := m.prepareDaemonRequest(nodeID, &protocol.RoutineAction{
		NodeId: nodeID,
		Op:     "add",
		Spec:   &protocol.Routine{Name: "nightly", Project: "./proj"},
	}).(*protocol.RoutineAction); ra.GetSpec().GetProject() != "/home/dev/proj" {
		t.Fatalf("RoutineAction add = %q", ra.GetSpec().GetProject())
	}
	if ra := m.prepareDaemonRequest(nodeID, &protocol.RoutineAction{NodeId: nodeID, Op: "remove", Routine: "r1"}).(*protocol.RoutineAction); ra.GetNodeId() != "" || ra.GetSpec() != nil {
		t.Fatalf("RoutineAction remove = %+v", ra)
	}
}

func TestDaemonDirectSSHRelativeAndRemoteOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	// Simulate a remote server whose HOME (/remote/only/home) does not exist on
	// the local machine, and whose DefaultDir is a relative path ("projects").
	// Direct SSH sessions must not fail local safeexec.CheckDir on the remote path.
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh-remote-only")
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    shift # target
    break
  fi
  shift
done
case "$*" in
  *HOSTNAME=*)
    printf 'OS=Linux\nARCH=x86_64\nHOSTNAME=gpu-box\nHOME=/remote/only/home\nSHELL=/bin/sh\nAGENTS=\n'
    exit 0
    ;;
esac
# Verify the remote shell command targets /remote/only/home/projects, then sleep.
case "$*" in
  *"/remote/only/home/projects"*)
    sleep 30
    exit 0
    ;;
esac
echo "unexpected remote command: $*" >&2
exit 1
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = old })

	cfg := config.Default()
	cfg.NodeID = "local-node"
	cfg.Name = "laptop"
	cfg.P2P.Disabled = true
	cfg.SSHHosts = []config.SSHHost{{
		ID:         "gpu2",
		Name:       "GPU Box",
		Host:       "gpu.local",
		DefaultDir: "./projects",
		Mode:       config.SSHModeDirect,
	}}

	d := New(cfg, nil)
	d.dir = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-d.Ready()

	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:gpu2"
	waitForSSHNode(t, cli, nodeID, protocol.LinkUp)

	for _, project := range []string{"", "   "} {
		sess, err := cli.Open(ctx, &protocol.OpenSession{
			NodeId:  nodeID,
			Agent:   "shell",
			Project: project,
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open direct SSH session (project=%q) with remote-only relative DefaultDir: %v", project, err)
		}
		if sess.GetProject() != "/remote/only/home/projects" {
			t.Fatalf("session project (input=%q) = %q, want /remote/only/home/projects", project, sess.GetProject())
		}
		_ = cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()})
	}
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestDaemonDirectoryLockBlocksSplitBrainEvenAfterSocketRemoved(t *testing.T) {
	dir := t.TempDir()
	cfg1 := config.Default()
	cfg1.NodeID = "singleton-node"
	cfg1.P2P.Disabled = true
	d1 := New(cfg1, nil)
	d1.dir = dir

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- d1.Run(ctx1) }()
	<-d1.Ready()

	// Remove daemon.sock while d1 is still running (reproducing the stale-socket
	// unlink race). A second daemon targeting the same MAKO_HOME must still
	// fail immediately with ErrInUse rather than stealing hooks.sock/peer.key.
	if err := os.Remove(d1.Socket()); err != nil {
		t.Fatalf("remove socket: %v", err)
	}

	d2 := New(cfg1, nil)
	d2.dir = dir
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	err := d2.Run(ctx2)
	if err == nil || !slices.Contains([]bool{isErrInUse(err)}, true) {
		t.Fatalf("second Daemon.Run on locked dir = %v, want transport.ErrInUse", err)
	}

	// Shut down d1; afterwards a fresh daemon can cleanly acquire the lock.
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("d1.Run exit: %v", err)
	}

	d3 := New(cfg1, nil)
	d3.dir = dir
	ctx3, cancel3 := context.WithCancel(context.Background())
	done3 := make(chan error, 1)
	go func() { done3 <- d3.Run(ctx3) }()
	<-d3.Ready()
	cancel3()
	if err := <-done3; err != nil {
		t.Fatalf("d3.Run exit: %v", err)
	}
}

func isErrInUse(err error) bool {
	for e := err; e != nil; {
		if e == transport.ErrInUse {
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	return false
}

func TestMonitorDaemonTunnelSurvivesDroppedWatchStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	sockDir, err := os.MkdirTemp("/tmp", "mako-tun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "tun.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	watchCount := make(chan int, 4)
	var watches atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s := transport.NewStream(conn)
				defer s.Close()
				helloEnv, err := s.Recv()
				if err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, helloEnv.GetId(), &protocol.Welcome{
					Node: &protocol.Node{Id: "remote-id", Name: "remote"},
				}); err != nil {
					return
				}
				env, err := s.Recv()
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListSess:
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{
						Sessions: []*protocol.SessionInfo{{Id: "s1", NodeId: "remote-id"}},
					})
				case protocol.TypeWatch:
					n := int(watches.Add(1))
					watchCount <- n
					if n == 1 {
						// Drop the first Watch stream immediately to simulate a transient reset.
						return
					}
					// Keep the second Watch stream open until the test finishes.
					_, _ = s.Recv()
				}
			}()
		}
	}()

	cfg := config.Default()
	cfg.NodeID = "local-id"
	cfg.P2P.Disabled = true
	d := New(cfg, nil)
	d.dir = t.TempDir()

	entry := &sshEntry{
		host:   config.SSHHost{ID: "h1", Name: "Remote", Host: "remote.example"},
		nodeID: "ssh:h1",
	}
	tun := &sshremote.DaemonTunnel{LocalSock: sock}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.ssh.monitorDaemonTunnel(ctx, entry, tun)
	}()

	// Wait for Watch #1 (which drops) and then Watch #2 (reopened without tearing down tun).
	for want := 1; want <= 2; want++ {
		select {
		case got := <-watchCount:
			if got != want {
				t.Fatalf("watch attempt = %d, want %d", got, want)
			}
		case err := <-errCh:
			t.Fatalf("monitorDaemonTunnel exited early on dropped Watch stream: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for Watch #%d", want)
		}
	}

	cancel()
	select {
	case <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("monitorDaemonTunnel did not exit on ctx cancel")
	}
}

// TestMonitorDaemonTunnelForwardsSecretsWatch: a window here that takes
// secrets counts on a tunnelled makod as one of its own, as one that
// shows approvals does: on its listing and its watch.
func TestMonitorDaemonTunnelForwardsSecretsWatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	sockDir, err := os.MkdirTemp("/tmp", "mako-tun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "tun.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type flags struct{ approvals, secrets bool }
	listed, watched := make(chan flags, 4), make(chan flags, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s := transport.NewStream(conn)
				defer s.Close()
				helloEnv, err := s.Recv()
				if err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, helloEnv.GetId(), &protocol.Welcome{Node: &protocol.Node{Id: "remote-id", Name: "remote"}}); err != nil {
					return
				}
				env, err := s.Recv()
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListSess:
					r, _ := protocol.Body[*protocol.ListSessions](env)
					listed <- flags{r.GetApprovals(), r.GetSecrets()}
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{})
				case protocol.TypeWatch:
					r, _ := protocol.Body[*protocol.Watch](env)
					watched <- flags{r.GetApprovals(), r.GetSecrets()}
					_, _ = s.Recv()
				}
			}()
		}
	}()

	cfg := config.Default()
	cfg.NodeID = "local-id"
	cfg.P2P.Disabled = true
	d := New(cfg, nil)
	d.dir = t.TempDir()
	defer d.approvals.hold()()
	defer d.approvals.holdSecrets()()

	entry := &sshEntry{host: config.SSHHost{ID: "h1", Name: "Remote", Host: "remote.example"}, nodeID: "ssh:h1"}
	ctx := t.Context()
	errCh := make(chan error, 1)
	go func() { errCh <- d.ssh.monitorDaemonTunnel(ctx, entry, &sshremote.DaemonTunnel{LocalSock: sock}) }()
	for name, ch := range map[string]chan flags{"listing": listed, "watch": watched} {
		select {
		case got := <-ch:
			if !got.approvals || !got.secrets {
				t.Fatalf("%s: %+v", name, got)
			}
		case err := <-errCh:
			t.Fatalf("monitorDaemonTunnel: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s", name)
		}
	}
}

// A remote makod asked for its sessions lists the whole mesh it reaches,
// this node's sessions among them. Only its own are its SSH host's, and
// one the mesh lists already is not listed twice.
func TestSSHHostListsOnlyItsOwnSessionsOnce(t *testing.T) {
	const self, studio, sshNode = "macbook", "studio", "ssh:5d9c"
	listed := []*protocol.SessionInfo{
		{Id: "on-studio", NodeId: studio},
		{Id: "child-on-studio", NodeId: studio, ParentSessionId: "on-studio", ParentNodeId: studio},
		{Id: "on-macbook", NodeId: self},
		{Id: "older-daemon", NodeId: ""},
	}
	own := ownSessions(listed, studio, sshNode)
	var got []string
	for _, s := range own {
		got = append(got, s.GetId()+"@"+s.GetNodeId())
	}
	if want := []string{"on-studio@" + sshNode, "child-on-studio@" + sshNode, "older-daemon@" + sshNode}; !slices.Equal(got, want) {
		t.Fatalf("ownSessions = %v, want %v", got, want)
	}
	if p := own[1].GetParentNodeId(); p != sshNode {
		t.Fatalf("a child's parent is on %q, want %q", p, sshNode)
	}
	if listed[0].GetNodeId() != studio {
		t.Fatal("ownSessions changed the listing it was given")
	}

	// The studio is a mesh peer too: its session came by the mesh already.
	mesh := []*protocol.SessionInfo{{Id: "on-macbook", NodeId: self}, {Id: "on-studio", NodeId: studio}}
	all := appendUnlisted(mesh, own)
	got = got[:0]
	for _, s := range all {
		got = append(got, s.GetId()+"@"+s.GetNodeId())
	}
	if want := []string{"on-macbook@" + self, "on-studio@" + studio, "child-on-studio@" + sshNode, "older-daemon@" + sshNode}; !slices.Equal(got, want) {
		t.Fatalf("appendUnlisted = %v, want %v", got, want)
	}
}

// The mako-git plugin reads and changes a repository on a host reached over
// plain SSH (direct mode), which has no daemon to forward its calls to: they
// run over the host's SSH connection, as the front-end's Git requests do.
func TestPluginGitHostServesDirectSSHHost(t *testing.T) {
	installFakeSSH(t, "")
	repo, runGit := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.NodeID = "local-node"
	cfg.Name = "laptop"
	cfg.P2P.Disabled = true
	cfg.SSHHosts = []config.SSHHost{{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", Mode: config.SSHModeDirect}}
	d := New(cfg, nil)
	d.dir = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-d.Ready()
	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	nodeID := "ssh:gpu1"
	waitForSSHNode(t, cli, nodeID, protocol.LinkUp)

	gh := d.pluginGitHost()
	target := plugin.GitTarget{Node: nodeID, Path: repo}
	if gh.Allowed(target) {
		t.Fatal("Allowed(target) = true before registering project or opening session, want false")
	}
	subDir := filepath.Join(repo, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Open a direct-SSH session scoped only to subDir (without workspace registration)
	// and verify Allowed recognizes subDir while still blocking repo-root-only mutations.
	sess, err := cli.Open(ctx, &protocol.OpenSession{NodeId: nodeID, Agent: "shell", Project: subDir})
	if err != nil {
		t.Fatalf("Open direct-SSH shell on subDir: %v", err)
	}
	defer cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()})

	subTarget := plugin.GitTarget{Node: nodeID, Path: subDir}
	if !gh.Allowed(subTarget) {
		t.Fatal("Allowed(subTarget) = false for active direct-SSH session folder, want true")
	}
	if _, err := gh.Run(ctx, subTarget, &protocol.GitRun{Op: protocol.GitOpCommit, Message: "escape"}, false); err == nil {
		t.Fatal("Run(commit all) from subfolder-only scope succeeded, want error")
	}
	if _, err := gh.Run(ctx, subTarget, &protocol.GitRun{Op: protocol.GitOpCommit, Message: "outside", Paths: []string{"new.txt"}}, false); err == nil {
		t.Fatal("Run(commit outside subfolder) succeeded, want error")
	}

	st, err := gh.Status(ctx, target, "")
	if err != nil {
		t.Fatalf("Status on a direct SSH host: %v", err)
	}
	if st.GetBranch() != "main" || len(st.GetFiles()) != 1 {
		t.Fatalf("Status = branch %q, files %v; want main and new.txt", st.GetBranch(), st.GetFiles())
	}
	hist, err := gh.Log(ctx, target, 5, "")
	if err != nil || len(hist.GetCommits()) != 1 {
		t.Fatalf("Log on a direct SSH host = (%v, %v)", hist.GetCommits(), err)
	}
	baseHead := runGit(repo, "rev-parse", "HEAD")
	info, err := gh.Show(ctx, target, baseHead)
	if err != nil || info.GetCommit().GetSubject() != "initial commit" {
		t.Fatalf("Show on a direct SSH host = (%+v, %v)", info, err)
	}
	if _, err := gh.Run(ctx, target, &protocol.GitRun{Op: protocol.GitOpCommit, Message: "add new", Paths: []string{"new.txt"}}, false); err != nil {
		t.Fatalf("Run(commit) on a direct SSH host: %v", err)
	}
	if subject := runGit(repo, "log", "-1", "--format=%s"); subject != "add new" {
		t.Fatalf("newest commit after Run = %q, want %q", subject, "add new")
	}
	// Base comparison on a clean tree must report committed changes since baseHead.
	baseSt, err := gh.Status(ctx, target, baseHead)
	if err != nil {
		t.Fatalf("Status(base=%s) on a direct SSH host: %v", baseHead, err)
	}
	if len(baseSt.GetFiles()) != 1 || baseSt.GetFiles()[0].GetPath() != "new.txt" {
		t.Fatalf("Status(base) files = %v, want [new.txt]", baseSt.GetFiles())
	}
}

// A host in auto mode whose makod cannot be reached at first falls back to
// direct SSH, and moves to its makod once it can be reached: left in direct
// mode, the makod's sessions would stay hidden and requests for them be
// answered as of no such session.
func TestSSHHostLeavesDirectModeWhenMakodComesBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket tunnel test")
	}
	oldRetry := sshDaemonRetryInterval
	sshDaemonRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { sshDaemonRetryInterval = oldRetry })

	remoteDir := t.TempDir()
	remoteCfg := config.Default()
	remoteCfg.NodeID = "remote-real-node"
	remoteCfg.Name = "remote-box"
	remoteCfg.P2P.Disabled = true
	remoteD := New(remoteCfg, nil)
	remoteD.dir = remoteDir
	ctx, cancel := context.WithCancel(context.Background())
	remoteDone := make(chan error, 1)
	go func() { remoteDone <- remoteD.Run(ctx) }()
	defer func() {
		cancel()
		<-remoteDone
	}()
	<-remoteD.Ready()

	// The makod answers once up exists.
	up := filepath.Join(t.TempDir(), "up")
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh-tun")
	script := `#!/bin/sh
if [ "$1" = "-N" ]; then
  while [ $# -gt 0 ]; do
    if [ "$1" = "-L" ]; then
      shift
      _l="${1%%:*}"
      _r="${1#*:}"
      ln -sf "$_r" "$_l"
      trap 'rm -f "$_l"; exit 0' TERM INT
      while true; do sleep 1; done
    fi
    shift
  done
  exit 1
fi
case "$*" in
  *MAKOD=*)
    printf 'OS=Linux\nARCH=x86_64\nHOSTNAME=remote-box\nHOME=%s\nSHELL=/bin/sh\nMAKOD=/bin/true\nAGENTS=claude\n' "` + remoteDir + `"
    exit 0
    ;;
  *SOCK=*)
    [ -f "` + up + `" ] || { echo "remote makod did not open its socket" >&2; exit 1; }
    printf 'SOCK=%s\n' "` + remoteD.Socket() + `"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = old })

	localCfg := config.Default()
	localCfg.NodeID = "local-laptop"
	localCfg.Name = "laptop"
	localCfg.P2P.Disabled = true
	localCfg.SSHHosts = []config.SSHHost{{ID: "tun1", Name: "Remote Makod", Host: "remote.example", Mode: config.SSHModeAuto}}
	localD := New(localCfg, nil)
	localD.dir = t.TempDir()
	localDone := make(chan error, 1)
	go func() { localDone <- localD.Run(ctx) }()
	defer func() {
		cancel()
		<-localDone
	}()
	<-localD.Ready()
	cli, err := client.Dial(ctx, localD.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:tun1"
	n := waitForSSHNode(t, cli, nodeID, protocol.LinkUp)
	if !slices.Contains(n.GetFeatures(), sshremote.FeatureSSHDirect) {
		t.Fatalf("features with the makod down = %v, want %s", n.GetFeatures(), sshremote.FeatureSSHDirect)
	}

	// Keep an exited direct-SSH session record in localD: exited sessions must
	// not block auto-recovery, and closing them after switching to daemon mode
	// must still route to localD rather than failing on remoteD.
	localD.sessionMu.Lock()
	if localD.saved == nil {
		localD.saved = map[string]savedSession{}
	}
	localD.saved["exited-direct-1"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "exited-direct-1", NodeId: nodeID, Agent: "shell", State: protocol.StateStopped},
		Request: &protocol.OpenSession{NodeId: nodeID, Agent: "shell"},
	}
	localD.sessionMu.Unlock()

	if err := os.WriteFile(up, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		nodes, err := cli.Nodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var feats []string
		for _, n := range nodes {
			if n.GetId() == nodeID {
				feats = n.GetFeatures()
			}
		}
		if slices.Contains(feats, sshremote.FeatureSSHDaemon) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SSH host stayed in direct mode after its makod came back: features %v", feats)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: "exited-direct-1"}); err != nil {
		t.Fatalf("Kill on preserved local direct-SSH session after daemon switch: %v", err)
	}
}

// A makod reached over SSH that runs another version than the binary
// installed on its host, as one does after an upgrade that left it
// running, is marked out of date on the host's node; and a makod an older
// build left running there for SSH alone is named on it.
func TestSSHHostMarksOutdatedRemoteMakod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket tunnel test")
	}
	oldPoll := sshLegacyDaemonPollInterval
	sshLegacyDaemonPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { sshLegacyDaemonPollInterval = oldPoll })

	remoteDir := t.TempDir()
	remoteCfg := config.Default()
	remoteCfg.NodeID = "remote-real-node"
	remoteCfg.Name = "remote-box"
	remoteCfg.P2P.Disabled = true
	remoteD := New(remoteCfg, nil)
	remoteD.dir = remoteDir
	ctx, cancel := context.WithCancel(context.Background())
	remoteDone := make(chan error, 1)
	go func() { remoteDone <- remoteD.Run(ctx) }()
	defer func() {
		cancel()
		<-remoteDone
	}()
	<-remoteD.Ready()

	legacyHome := filepath.Join(remoteDir, ".mako-ssh")
	legacyRunning := filepath.Join(t.TempDir(), "legacy-running")
	if err := os.WriteFile(legacyRunning, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh-tun")
	script := `#!/bin/sh
if [ "$1" = "-N" ]; then
  while [ $# -gt 0 ]; do
    if [ "$1" = "-L" ]; then
      shift
      _l="${1%%:*}"
      _r="${1#*:}"
      ln -sf "$_r" "$_l"
      trap 'rm -f "$_l"; exit 0' TERM INT
      while true; do sleep 1; done
    fi
    shift
  done
  exit 1
fi
case "$*" in
  *LEGACY_HELD=*)
    if [ -f "` + legacyRunning + `" ]; then
      echo "LEGACY_HELD=1"
    else
      echo "LEGACY_HELD=0"
    fi
    exit 0
    ;;
  *" -version"*)
    echo "makod v99.0.0-installed"
    exit 0
    ;;
  *MAKOD=*)
    printf 'OS=Linux\nARCH=x86_64\nHOSTNAME=remote-box\nHOME=%s\nSHELL=/bin/sh\nMAKOD=/bin/true\nAGENTS=claude\n' "` + remoteDir + `"
    exit 0
    ;;
  *SOCK=*)
    printf 'LEGACY=%s\nSOCK=%s\n' "` + legacyHome + `" "` + remoteD.Socket() + `"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = old })

	localCfg := config.Default()
	localCfg.NodeID = "local-laptop"
	localCfg.Name = "laptop"
	localCfg.P2P.Disabled = true
	localCfg.SSHHosts = []config.SSHHost{{ID: "tun1", Name: "Remote Makod", Host: "remote.example", Mode: config.SSHModeAuto}}
	localD := New(localCfg, nil)
	localD.dir = t.TempDir()
	localDone := make(chan error, 1)
	go func() { localDone <- localD.Run(ctx) }()
	defer func() {
		cancel()
		<-localDone
	}()
	<-localD.Ready()
	cli, err := client.Dial(ctx, localD.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:tun1"
	want := sshremote.FeatureSSHDaemonOutdated + "=v99.0.0-installed"
	wantLegacy := sshremote.FeatureSSHLegacyDaemon + "=" + legacyHome
	deadline := time.Now().Add(8 * time.Second)
	for {
		nodes, err := cli.Nodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var feats []string
		for _, n := range nodes {
			if n.GetId() == nodeID {
				feats = n.GetFeatures()
			}
		}
		if slices.Contains(feats, want) {
			if !slices.Contains(feats, wantLegacy) {
				t.Fatalf("features of an SSH host where an older build's makod still runs = %v, want %q", feats, wantLegacy)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("features of an SSH host whose makod runs another version than installed = %v, want %q", feats, want)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Once the legacy daemon stops on the host, the watcher clears its feature
	// while preserving the outdated-daemon marker.
	if err := os.Remove(legacyRunning); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		nodes, err := cli.Nodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var feats []string
		for _, n := range nodes {
			if n.GetId() == nodeID {
				feats = n.GetFeatures()
			}
		}
		if !slices.Contains(feats, wantLegacy) {
			if !slices.Contains(feats, want) {
				t.Fatalf("outdated feature lost after legacy daemon stopped: %v, want %q", feats, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("legacy daemon feature remained after legacy daemon stopped: %v", feats)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Property under attack: For any session owned locally by a direct-SSH host
// (running or saved/stopped), ReadChat (full and UsageOnly), WatchChat,
// ListCommands, and AnswerApproval must stay on the local daemon instead of
// forwarding through peerStream and failing with "not linked over IVNP".
// Scope and seam: daemon client RPCs (ReadChat, WatchChat, Commands, AnswerApproval).
// Independent oracle: direct-SSH sessions have no remote makod or IVNP peer;
// ReadChat reports Supported=false, WatchChat holds open until cancellation,
// Commands returns empty, and AnswerApproval reaches local approval handling.
// Distinct fault: handleReadChat, handleWatchChat, handleListCommands, and
// handleAnswerApproval only checking d.local(nodeID) and falling into peerStream.
func TestDirectSSHSessionChatAndCommandRPCsDoNotFallBackToIVNP(t *testing.T) {
	installFakeSSH(t, "")
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "local-node"
	cfg.Name = "laptop"
	cfg.P2P.Disabled = true
	cfg.SSHHosts = []config.SSHHost{{
		ID:   "mac1",
		Name: "mac",
		Host: "mac.local",
		User: "dev",
		Mode: config.SSHModeDirect,
	}}

	d := New(cfg, nil)
	d.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-d.Ready()

	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:mac1"
	waitForSSHNode(t, cli, nodeID, protocol.LinkUp)

	work := t.TempDir()
	// Use a deterministic long-running shell session on direct SSH so it stays
	// running reliably across every environment (no dependence on claude PATH).
	sess, err := cli.Open(ctx, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "shell",
		Project: work,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open direct SSH session: %v", err)
	}
	if sess.GetState() != protocol.StateRunning {
		t.Fatalf("direct SSH session state = %v, want running", sess.GetState())
	}
	if sess.GetCaps()&protocol.CapDirectSSH == 0 {
		t.Fatalf("direct SSH session Caps = %#x, want CapDirectSSH set", sess.GetCaps())
	}
	if sess.GetCaps()&protocol.CapChat != 0 {
		t.Fatalf("direct SSH session Caps = %#x, must not advertise CapChat", sess.GetCaps())
	}

	// Start a local session too, to verify explicit direct-SSH requests cannot
	// read or mutate sessions belonging to another node (node/session scoping).
	localSess, err := cli.Open(ctx, &protocol.OpenSession{
		Agent:   "shell",
		Project: work,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open local session: %v", err)
	}
	defer func() { _ = cli.Kill(ctx, &protocol.CloseSession{SessionId: localSess.GetId()}) }()

	// ReadChat (full) must return Supported=false without IVNP error.
	chat, err := cli.ReadChat(ctx, &protocol.ReadChat{NodeId: nodeID, SessionId: sess.GetId()})
	if err != nil {
		t.Fatalf("ReadChat on running direct-SSH session failed: %v", err)
	}
	if chat.GetSupported() {
		t.Fatalf("ReadChat on direct-SSH session reported Supported=true")
	}

	// ReadChat (UsageOnly) must succeed cleanly with no error.
	if _, err := cli.ReadChat(ctx, &protocol.ReadChat{NodeId: nodeID, SessionId: sess.GetId(), UsageOnly: true}); err != nil {
		t.Fatalf("ReadChat(UsageOnly) on running direct-SSH session failed: %v", err)
	}

	// WatchChat must stay open until client cancellation, not return early or hit IVNP.
	wctx, wcancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer wcancel()
	wstart := time.Now()
	werr := cli.WatchChat(wctx, &protocol.WatchChat{NodeId: nodeID, SessionId: sess.GetId()}, func(*protocol.ChatLive) {})
	if werr != nil && strings.Contains(werr.Error(), "IVNP") {
		t.Fatalf("WatchChat fell back to IVNP: %v", werr)
	}
	if wctx.Err() == nil {
		t.Fatalf("WatchChat exited early after %v (err=%v); expected wait until cancel", time.Since(wstart), werr)
	}

	// ListCommands must succeed cleanly with empty commands, not fail with IVNP error.
	cmds, err := cli.Commands(ctx, &protocol.ListCommands{NodeId: nodeID, SessionId: sess.GetId()})
	if err != nil {
		t.Fatalf("ListCommands on direct-SSH session failed: %v", err)
	}
	if len(cmds.GetCommands()) != 0 {
		t.Fatalf("ListCommands on direct-SSH session = %v, want empty", cmds.GetCommands())
	}

	// AnswerApproval must resolve the session locally and report the missing
	// approval (not "unknown session" and not an IVNP fallback error).
	_, aerr := cli.AnswerApproval(ctx, &protocol.AnswerApproval{
		NodeId:     nodeID,
		SessionId:  sess.GetId(),
		ApprovalId: "no-such-approval",
		Decision:   protocol.DecisionDeny,
	})
	if aerr == nil || strings.Contains(aerr.Error(), "IVNP") || strings.Contains(aerr.Error(), "unknown session") {
		t.Fatalf("AnswerApproval on direct-SSH session = %v, want local approval error", aerr)
	}

	// GoalAction and RewindSession on direct-SSH must return an unsupported error
	// rather than falling back to IVNP.
	if _, gerr := cli.GoalAction(ctx, &protocol.GoalAction{
		NodeId:    nodeID,
		SessionId: sess.GetId(),
		Action:    protocol.GoalActionClear,
	}); gerr == nil || strings.Contains(gerr.Error(), "IVNP") {
		t.Fatalf("GoalAction on direct-SSH = %v, want local unsupported error", gerr)
	}
	if _, rerr := cli.RewindSession(ctx, &protocol.RewindSession{
		NodeId:    nodeID,
		SessionId: sess.GetId(),
	}); rerr == nil || strings.Contains(rerr.Error(), "IVNP") {
		t.Fatalf("RewindSession on direct-SSH = %v, want local unsupported error", rerr)
	}

	// Mismatched explicit target (direct SSH nodeID + local session ID) must be
	// rejected as unknown session on every session-targeted RPC.
	if _, err := cli.ReadChat(ctx, &protocol.ReadChat{NodeId: nodeID, SessionId: localSess.GetId()}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("ReadChat mismatched node/session = %v, want unknown session", err)
	}
	if err := cli.WatchChat(ctx, &protocol.WatchChat{NodeId: nodeID, SessionId: localSess.GetId()}, func(*protocol.ChatLive) {}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("WatchChat mismatched node/session = %v, want unknown session", err)
	}
	if _, err := cli.Commands(ctx, &protocol.ListCommands{NodeId: nodeID, SessionId: localSess.GetId()}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("ListCommands mismatched node/session = %v, want unknown session", err)
	}
	if _, err := cli.AnswerApproval(ctx, &protocol.AnswerApproval{
		NodeId:     nodeID,
		SessionId:  localSess.GetId(),
		ApprovalId: "no-such-approval",
		Decision:   protocol.DecisionDeny,
	}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("AnswerApproval mismatched node/session = %v, want unknown session", err)
	}
	if err := cli.SubscribeSession(ctx, &protocol.SubscribeSession{
		NodeId:    nodeID,
		SessionId: localSess.GetId(),
		ClientId:  "test-client",
	}, func(*protocol.HostSubscribed, *protocol.HostEvent) error { return nil }); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("SubscribeSession mismatched node/session = %v, want unknown session", err)
	}

	// A saved/stopped direct-SSH session must still route locally via
	// ownsLocalSSHSession even after the SSH host switches out of direct mode.
	d.sessionMu.Lock()
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved["saved-direct-1"] = savedSession{
		Info: &protocol.SessionInfo{
			Id:     "saved-direct-1",
			NodeId: nodeID,
			Agent:  "claude",
			Caps:   protocol.CapDirectSSH,
			State:  protocol.StateStopped,
		},
		Request: &protocol.OpenSession{NodeId: nodeID, Agent: "claude"},
	}
	d.sessionMu.Unlock()

	if e, ok := d.ssh.entry(nodeID); ok {
		e.mu.Lock()
		e.activeMode = sshremote.FeatureSSHDaemon
		e.mu.Unlock()
	}

	savedChat, err := cli.ReadChat(ctx, &protocol.ReadChat{NodeId: nodeID, SessionId: "saved-direct-1"})
	if err != nil {
		t.Fatalf("ReadChat on saved direct-SSH session after mode switch failed: %v", err)
	}
	if savedChat.GetSupported() {
		t.Fatalf("ReadChat on saved direct-SSH session reported Supported=true")
	}

	if err := cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()}); err != nil {
		t.Fatalf("Kill direct SSH session: %v", err)
	}
}
