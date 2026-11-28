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

	sess, err := cli.Open(ctx, &protocol.OpenSession{
		NodeId: nodeID,
		Agent:  "shell",
		Cols:   80,
		Rows:   24,
	})
	if err != nil {
		t.Fatalf("Open direct SSH session with remote-only relative DefaultDir: %v", err)
	}
	if sess.GetProject() != "/remote/only/home/projects" {
		t.Fatalf("session project = %q, want /remote/only/home/projects", sess.GetProject())
	}
	_ = cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sess.GetId()})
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
