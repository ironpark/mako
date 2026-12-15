package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type testMeshNode struct {
	home   string
	sock   string
	nodeID string
	name   string
	client *client.Client
}

func startLinkedMeshNode(t *testing.T, name string, peers []string) *testMeshNode {
	t.Helper()
	home := t.TempDir()
	prevHome, hadPrev := os.LookupEnv("MAKO_HOME")
	t.Setenv("MAKO_HOME", home)

	cfg := config.Default()
	cfg.Name = name
	cfg.P2P.Disabled = false
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.Peers = peers
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save(%s): %v", name, err)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load(%s): %v", name, err)
	}
	sock, err := config.SocketPath(home)
	if err != nil {
		t.Fatalf("SocketPath(%s): %v", name, err)
	}

	d := daemon.New(loaded, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.SetLANOnly(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	select {
	case <-d.Ready():
	case err := <-done:
		cancel()
		t.Fatalf("daemon %s failed to start: %v", name, err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("daemon %s timed out waiting for Ready", name)
	}

	if hadPrev {
		t.Setenv("MAKO_HOME", prevHome)
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	c, err := client.Dial(dialCtx, sock)
	dialCancel()
	if err != nil {
		cancel()
		t.Fatalf("client.Dial(%s): %v", name, err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return &testMeshNode{
		home:   home,
		sock:   sock,
		nodeID: c.Node().GetId(),
		name:   name,
		client: c,
	}
}

func linkMeshTrust(t *testing.T, ctx context.Context, host, guest *testMeshNode) {
	t.Helper()
	guestInfo, err := guest.client.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatalf("Access(%s): %v", guest.name, err)
	}
	if _, err := host.client.Access(ctx, &protocol.Access{
		Op:  "add",
		Key: guestInfo.GetKey().GetLine(),
	}); err != nil {
		t.Fatalf("Access add on %s for %s: %v", host.name, guest.name, err)
	}
}

func waitMeshReachable(t *testing.T, ctx context.Context, from *testMeshNode, targetID string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		nodes, err := from.client.Nodes(ctx)
		if err == nil {
			for _, n := range nodes {
				if n.GetId() == targetID && n.GetTrustsUs() && n.GetRevision() > 0 {
					return
				}
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("node %s did not gain route to %s before timeout", from.name, targetID)
}

func TestParseCpEndpoint(t *testing.T) {
	cases := []struct {
		raw        string
		wantRemote bool
		wantNode   string
		wantPath   string
		wantSlash  bool
		wantErr    bool
	}{
		{raw: `./local.txt`, wantRemote: false, wantPath: `./local.txt`},
		{raw: `/tmp/dir/file.bin`, wantRemote: false, wantPath: `/tmp/dir/file.bin`},
		{raw: `/tmp/dir/`, wantRemote: false, wantPath: `/tmp/dir/`, wantSlash: true},
		{raw: `~/docs/notes:v1.md`, wantRemote: false, wantPath: `~/docs/notes:v1.md`},
		{raw: `./with:colon.txt`, wantRemote: false, wantPath: `./with:colon.txt`},
		{raw: `C:\Users\alice\build.zip`, wantRemote: false, wantPath: `C:\Users\alice\build.zip`},
		{raw: `C:/Users/alice/out/`, wantRemote: false, wantPath: `C:/Users/alice/out/`, wantSlash: true},
		{raw: `D:relative\file.txt`, wantRemote: false, wantPath: `D:relative\file.txt`},
		{raw: `\\fileserver\share\doc.pdf`, wantRemote: false, wantPath: `\\fileserver\share\doc.pdf`},
		{raw: `server:/var/log/app.log`, wantRemote: true, wantNode: "server", wantPath: "/var/log/app.log"},
		{raw: `server:~/releases/`, wantRemote: true, wantNode: "server", wantPath: "~/releases/", wantSlash: true},
		{raw: `server:artifacts/out.bin`, wantRemote: true, wantNode: "server", wantPath: "artifacts/out.bin"},
		{raw: `server:`, wantRemote: true, wantNode: "server", wantPath: "~", wantSlash: true},
		{raw: `ssh:prod:/var/log/app.log`, wantRemote: true, wantNode: "ssh:prod", wantPath: "/var/log/app.log"},
		{raw: `ssh:prod:~/releases/`, wantRemote: true, wantNode: "ssh:prod", wantPath: "~/releases/", wantSlash: true},
		{raw: `ssh:prod:C:\logs\app.log`, wantRemote: true, wantNode: "ssh:prod", wantPath: `C:\logs\app.log`},
		{raw: `ssh:prod:`, wantRemote: true, wantNode: "ssh:prod", wantPath: "~", wantSlash: true},
		{raw: `ssh::/var/log/app.log`, wantErr: true},
		{raw: `:missing-node`, wantErr: true},
		{raw: `   `, wantErr: true},
	}
	for _, tc := range cases {
		ep, err := parseCpEndpoint(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseCpEndpoint(%q) err = %v, wantErr = %v", tc.raw, err, tc.wantErr)
			continue
		}
		if tc.wantErr {
			continue
		}
		if ep.Remote != tc.wantRemote || ep.NodeRef != tc.wantNode || ep.Path != tc.wantPath || ep.TrailingSlash != tc.wantSlash {
			t.Errorf("parseCpEndpoint(%q) = %+v, want remote=%v node=%q path=%q slash=%v",
				tc.raw, ep, tc.wantRemote, tc.wantNode, tc.wantPath, tc.wantSlash)
		}
	}
}

func TestCpAllDirectionsPermissionsAndRecursiveAcrossMesh(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", fakeHome)
	}

	serverA := startLinkedMeshNode(t, "box-a", nil)
	serverB := startLinkedMeshNode(t, "box-b", serverA.client.Node().DialAddrs())
	laptop := startLinkedMeshNode(t, "laptop", append(serverA.client.Node().DialAddrs(), serverB.client.Node().DialAddrs()...))
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, serverA, laptop)
	linkMeshTrust(t, ctx, serverB, laptop)
	waitMeshReachable(t, ctx, laptop, serverA.nodeID)
	waitMeshReachable(t, ctx, laptop, serverB.nodeID)

	work := t.TempDir()
	opts := cpOptions{chunkSize: 384, cwd: work}

	payload := bytes.Repeat([]byte("mako-cp-chunk-data-0123456789\n"), 64) // 1920 bytes
	localSrc := filepath.Join(work, "artifact.bin")
	if err := os.WriteFile(localSrc, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	secretSrc := filepath.Join(work, "secret.key")
	if err := os.WriteFile(secretSrc, []byte("private-ssh-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	pastMod := time.Date(2024, 5, 10, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(secretSrc, pastMod, pastMod)

	emptySrc := filepath.Join(work, "empty.txt")
	if err := os.WriteFile(emptySrc, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. local -> local (including file literally named "help", empty file, and <local-node>:/path self-copy guard).
	helpFile := filepath.Join(work, "help")
	if err := os.WriteFile(helpFile, []byte("literal-help-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	localCopyDir := filepath.Join(work, "local-out")
	if err := os.Mkdir(localCopyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if err := runCp(ctx, laptop.client, opts, []string{"help", emptySrc, localCopyDir}, &out, &errBuf); err != nil {
		t.Fatalf("cp literal 'help' + empty file: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(localCopyDir, "help")); err != nil || string(got) != "literal-help-file" {
		t.Fatalf("literal 'help' file copy mismatch: err=%v got=%q", err, got)
	}
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, localSrc}, &out, &errBuf); err == nil {
		t.Fatal("expected error copying file onto itself")
	}
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, "laptop:" + localSrc}, &out, &errBuf); err == nil {
		t.Fatal("expected error copying local file onto <local-node>:<same-path>")
	}

	// 2. local -> remote preserves 0600 secret permissions and 0755 executable bits!
	remoteHomeSub := filepath.Join(fakeHome, "remote-home-uploads")
	if err := os.MkdirAll(remoteHomeSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, "box-a:~/remote-home-uploads/uploaded.bin"}, &out, &errBuf); err != nil {
		t.Fatalf("cp local->remote (~/): %v", err)
	}
	if err := runCp(ctx, laptop.client, opts, []string{"-p", secretSrc, "box-a:~/remote-home-uploads/secret.key"}, &out, &errBuf); err != nil {
		t.Fatalf("cp -p secret.key local->remote: %v", err)
	}
	if runtime.GOOS != "windows" {
		stExec, err := os.Stat(filepath.Join(remoteHomeSub, "uploaded.bin"))
		if err != nil || stExec.Mode().Perm() != 0o755 {
			t.Fatalf("remote uploaded.bin perm = %v (err=%v), want 0755", stExec.Mode().Perm(), err)
		}
		stSecret, err := os.Stat(filepath.Join(remoteHomeSub, "secret.key"))
		if err != nil || stSecret.Mode().Perm() != 0o600 {
			t.Fatalf("remote secret.key perm = %04o (err=%v), want 0600", stSecret.Mode().Perm(), err)
		}
	}

	// 3. remote -> local with -p preserves 0600 mode and ModTime.
	_ = os.Chtimes(filepath.Join(remoteHomeSub, "secret.key"), pastMod, pastMod)
	pulledSecret := filepath.Join(work, "pulled-secret.key")
	if err := runCp(ctx, laptop.client, opts, []string{"-p", "box-a:~/remote-home-uploads/secret.key", pulledSecret}, &out, &errBuf); err != nil {
		t.Fatalf("cp -p remote->local: %v", err)
	}
	if runtime.GOOS != "windows" {
		stPulled, err := os.Stat(pulledSecret)
		if err != nil || stPulled.Mode().Perm() != 0o600 {
			t.Fatalf("pulled secret.key perm = %04o (err=%v), want 0600", stPulled.Mode().Perm(), err)
		}
		if !stPulled.ModTime().UTC().Truncate(time.Second).Equal(pastMod) {
			t.Fatalf("pulled secret.key mtime = %v, want %v", stPulled.ModTime().UTC(), pastMod)
		}
	}

	// 4. remoteA -> remoteB (--json output) preserves 0600 mode across two remote nodes.
	dirOnB := t.TempDir()
	dstOnB := filepath.Join(dirOnB, "relayed.bin")
	secretOnB := filepath.Join(dirOnB, "relayed.key")
	out.Reset()
	if err := runCp(ctx, laptop.client, opts, []string{"--json", "box-a:~/remote-home-uploads/uploaded.bin", "box-b:" + dstOnB}, &out, &errBuf); err != nil {
		t.Fatalf("cp remoteA->remoteB: %v", err)
	}
	var rep cpReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode cp --json: %v (raw=%s)", err, out.String())
	}
	if rep.TotalFiles != 1 || rep.TotalBytes != int64(len(payload)) {
		t.Fatalf("unexpected JSON report: %+v", rep)
	}
	if err := runCp(ctx, laptop.client, opts, []string{"box-a:~/remote-home-uploads/secret.key", "box-b:" + secretOnB}, &out, &errBuf); err != nil {
		t.Fatalf("cp secret remoteA->remoteB: %v", err)
	}
	if runtime.GOOS != "windows" {
		stRelayedKey, err := os.Stat(secretOnB)
		if err != nil || stRelayedKey.Mode().Perm() != 0o600 {
			t.Fatalf("remoteA->remoteB secret perm = %04o (err=%v), want 0600", stRelayedKey.Mode().Perm(), err)
		}
	}

	// 5. Recursive directory copy across linked daemons + dangling symlink skip warning.
	treeSrc := filepath.Join(work, "bundle")
	if err := os.MkdirAll(filepath.Join(treeSrc, "nested", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(treeSrc, "root.txt"), []byte("root-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(treeSrc, "nested", "deep", "blob.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Symlink(treeSrc, filepath.Join(treeSrc, "nested", "cycle-link"))
		_ = os.Symlink("/nonexistent/dangling-target", filepath.Join(treeSrc, "nested", "broken-link"))
	}

	if err := runCp(ctx, laptop.client, opts, []string{"-r", treeSrc, "laptop:" + filepath.Join(treeSrc, "sub")}, &out, &errBuf); err == nil {
		t.Fatal("expected error copying directory into <local-node>:<descendant>")
	}

	remoteTreeA := filepath.Join(t.TempDir(), "tree-on-a")
	if err := runCp(ctx, laptop.client, opts, []string{"-r", treeSrc, "box-a:" + remoteTreeA}, &out, &errBuf); err != nil {
		t.Fatalf("cp -r local->box-a: %v", err)
	}
	if runtime.GOOS != "windows" {
		// Create a dangling symlink inside remoteTreeA on box-a to verify remote copyDirTree
		// skips and warns instead of aborting the whole recursive copy.
		_ = os.Symlink("/nonexistent/remote-dangling", filepath.Join(remoteTreeA, "dangling-on-a"))
	}
	remoteTreeBParent := t.TempDir()
	errBuf.Reset()
	if err := runCp(ctx, laptop.client, opts, []string{"-R", "box-a:" + remoteTreeA, "box-b:" + remoteTreeBParent}, &out, &errBuf); err != nil {
		t.Fatalf("cp -R box-a->box-b: %v", err)
	}
	roundTripTree := filepath.Join(work, "roundtrip-bundle")
	if err := runCp(ctx, laptop.client, opts, []string{"-r", "box-b:" + filepath.Join(remoteTreeBParent, "tree-on-a"), roundTripTree}, &out, &errBuf); err != nil {
		t.Fatalf("cp -r box-b->local: %v", err)
	}
	gotRoot, err := os.ReadFile(filepath.Join(roundTripTree, "root.txt"))
	if err != nil || string(gotRoot) != "root-file" {
		t.Fatalf("recursive roundtrip root.txt = %q, err = %v", gotRoot, err)
	}
}

func assertNoCpTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mako-cp-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temporary file %q found in %s", e.Name(), dir)
		}
	}
}

func TestCpAtomicRollbackOnMidTransferError(t *testing.T) {
	server := startLinkedMeshNode(t, "remote-box", nil)
	laptop := startLinkedMeshNode(t, "local-box", server.client.Node().DialAddrs())
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, server, laptop)
	waitMeshReachable(t, ctx, laptop, server.nodeID)

	srcDir := t.TempDir()
	largeSrc := filepath.Join(srcDir, "new-version.bin")
	newBytes := bytes.Repeat([]byte("NEW-DATA-BLOCK-"), 128) // 1920 bytes
	if err := os.WriteFile(largeSrc, newBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	localDstDir := t.TempDir()
	localDst := filepath.Join(localDstDir, "target.bin")
	origLocal := []byte("original-local-contents-must-survive")
	if err := os.WriteFile(localDst, origLocal, 0o644); err != nil {
		t.Fatal(err)
	}

	failOpts := cpOptions{
		chunkSize: 256,
		cwd:       srcDir,
		afterChunk: func(_ string, offset int64) error {
			if offset >= 512 {
				return errors.New("injected mid-transfer interruption")
			}
			return nil
		},
	}

	var out, errBuf bytes.Buffer
	err := runCp(ctx, laptop.client, failOpts, []string{largeSrc, localDst}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "injected mid-transfer interruption") {
		t.Fatalf("expected injected mid-transfer error on local dst, got %v", err)
	}
	gotLocal, err := os.ReadFile(localDst)
	if err != nil || !bytes.Equal(gotLocal, origLocal) {
		t.Fatalf("local destination corrupted on mid-transfer failure: got %q, err=%v", gotLocal, err)
	}
	assertNoCpTempFiles(t, localDstDir)

	freshLocalDst := filepath.Join(localDstDir, "never-created.bin")
	remoteSeedDir := t.TempDir()
	remoteSeed := filepath.Join(remoteSeedDir, "seed.bin")
	if err := os.WriteFile(remoteSeed, newBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	err = runCp(ctx, laptop.client, failOpts, []string{"remote-box:" + remoteSeed, freshLocalDst}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "injected mid-transfer interruption") {
		t.Fatalf("expected injected mid-transfer error on remote->local, got %v", err)
	}
	if _, statErr := os.Lstat(freshLocalDst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected %s not to exist after failed transfer, got err=%v", freshLocalDst, statErr)
	}
	assertNoCpTempFiles(t, localDstDir)

	remoteDstDir := t.TempDir()
	remoteDst := filepath.Join(remoteDstDir, "remote-target.bin")
	origRemote := []byte("original-remote-contents-must-survive")
	if err := os.WriteFile(remoteDst, origRemote, 0o644); err != nil {
		t.Fatal(err)
	}

	err = runCp(ctx, laptop.client, failOpts, []string{largeSrc, "remote-box:" + remoteDst}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "injected mid-transfer interruption") {
		t.Fatalf("expected injected mid-transfer error on remote dst, got %v", err)
	}
	gotRemote, err := os.ReadFile(remoteDst)
	if err != nil || !bytes.Equal(gotRemote, origRemote) {
		t.Fatalf("remote destination corrupted on mid-transfer failure: got %q, err=%v", gotRemote, err)
	}
	assertNoCpTempFiles(t, remoteDstDir)
}

func TestPlainEntryNameAndMaliciousRemoteDirEntriesRejected(t *testing.T) {
	for name, want := range map[string]bool{
		"a.txt": true, ".env": true, "..hidden": true, "a b": true,
		"": false, ".": false, "..": false,
		"../x": false, "../../.ssh/authorized_keys": false, "a/b": false, "/abs": false,
		`..\x`: false, `a\b`: false, "a\x00b": false,
		"C:evil.exe": false, "file.txt:Zone.Identifier": false,
	} {
		if got := plainEntryName(name); got != want {
			t.Errorf("plainEntryName(%q) = %v, want %v", name, got, want)
		}
	}

	// Verify copyDirTree refuses malicious remote DirEntry names before writing anything outside dstDir.
	outer := t.TempDir()
	victim := filepath.Join(outer, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep-safe"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(outer, "dest")
	eng := &cpEngine{chunkSize: 1024}

	for _, badName := range []string{
		"../victim.txt",
		`..\victim.txt`,
		"../../.ssh/authorized_keys",
		"C:victim.txt",
		".",
		"..",
		"bad\x00name",
	} {
		maliciousListing := &protocol.Dir{
			Path: "/remote/dir",
			Entries: []*protocol.DirEntry{
				{Name: badName, Size: 4},
			},
		}
		var stats cpItemResult
		err := eng.copyDirTree(
			t.Context(),
			cpEndpoint{Remote: true, NodeID: "evil-peer", ResolvedPath: "/remote/dir"},
			"/remote/dir",
			maliciousListing,
			0o755,
			cpEndpoint{Remote: false, ResolvedPath: dstDir},
			dstDir,
			&stats,
		)
		if err == nil {
			t.Fatalf("expected copyDirTree to reject malicious remote entry %q", badName)
		}
	}
	gotVictim, err := os.ReadFile(victim)
	if err != nil || string(gotVictim) != "keep-safe" {
		t.Fatalf("victim file outside dstDir was modified: err=%v got=%q", err, gotVictim)
	}
}

func TestCpOfflineHelpAndRevision85Gate(t *testing.T) {
	if !cpIsOfflineArgs([]string{"-h"}) || !cpIsOfflineArgs([]string{"--help"}) {
		t.Fatal("expected -h and --help to be recognized as offline cp args")
	}
	if cpIsOfflineArgs([]string{"help", "dst"}) || cpIsOfflineArgs([]string{"--", "--help", "dst"}) {
		t.Fatal("positional 'help' or '-- --help' must not trigger cp help")
	}

	local := &protocol.Node{Id: "local", Revision: protocol.Revision}
	oldNodes := []*protocol.Node{
		local,
		{Id: "rev84-node", Name: "old-srv", Revision: protocol.RevisionSessionProcesses}, // 84
	}
	if err := ensureStrictNodeRevision(local, oldNodes, "rev84-node", protocol.RevisionOpenAndAtomicCopy, "cp"); err == nil {
		t.Fatal("expected Rev 84 remote destination to be rejected upfront by Revision 85 gate")
	}
}

func FuzzParseCpEndpoint(f *testing.F) {
	for _, seed := range []string{
		"./local.txt",
		"/abs/path/file.bin",
		"~/notes:1.md",
		`C:\Users\alice\out.zip`,
		`\\server\share\file`,
		"prod:/var/log/app.log",
		"ssh:prod:/var/log/app.log",
		"ssh:prod:~/dir/",
		":bad",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		ep, err := parseCpEndpoint(raw)
		if err != nil {
			return
		}
		if ep.Remote {
			if ep.NodeRef == "" || strings.ContainsAny(ep.NodeRef, "/\\\x00") {
				t.Fatalf("parseCpEndpoint(%q) produced invalid remote NodeRef %q", raw, ep.NodeRef)
			}
		}
	})
}

func FuzzJoinRemotePath(f *testing.F) {
	f.Add("/home/user", "sub/file.txt")
	f.Add(`C:\Users\alice`, `docs\report.pdf`)
	f.Add(`\\srv\share`, "a/b")
	f.Fuzz(func(t *testing.T, base, rel string) {
		_ = joinRemotePath(base, rel)
		_, _ = splitRemoteParentBase(base)
	})
}
