package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/client"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/sshremote"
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
