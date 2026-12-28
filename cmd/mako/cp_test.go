package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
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
	t.Parallel()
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
	t.Parallel()
	for name, want := range map[string]bool{
		"a.txt": true, ".env": true, "..hidden": true, "a b": true,
		"": false, ".": false, "..": false,
		"../x": false, "../../.ssh/authorized_keys": false, "a/b": false, "/abs": false,
		`..\x`: true, `a\b`: true, "a\x00b": false, "10:15:00.log": true,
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
		"../../.ssh/authorized_keys",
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
	// On Windows these would leave the folder too: they are left out.
	eng.localOS, eng.stderr = "windows", io.Discard
	outside := []*protocol.DirEntry{{Name: `..\victim.txt`}, {Name: "C:victim.txt"}, {Name: "victim.txt:stream"}}
	err := eng.copyDirTree(t.Context(), cpEndpoint{Remote: true, NodeID: "evil-peer", ResolvedPath: "/remote/dir"}, "/remote/dir",
		&protocol.Dir{Path: "/remote/dir", Entries: outside}, 0o755, cpEndpoint{ResolvedPath: dstDir}, dstDir, new(cpItemResult))
	if err != nil || eng.left != len(outside) {
		t.Fatalf("%d of %d names left out: %v", eng.left, len(outside), err)
	}
	gotVictim, err := os.ReadFile(victim)
	if err != nil || string(gotVictim) != "keep-safe" {
		t.Fatalf("victim file outside dstDir was modified: err=%v got=%q", err, gotVictim)
	}
}

func TestCpOfflineHelpAndRevisionGate(t *testing.T) {
	t.Parallel()
	if !cpIsOfflineArgs([]string{"-h"}) || !cpIsOfflineArgs([]string{"--help"}) {
		t.Fatal("expected -h and --help to be recognized as offline cp args")
	}
	if cpIsOfflineArgs([]string{"help", "dst"}) || cpIsOfflineArgs([]string{"--", "--help", "dst"}) {
		t.Fatal("positional 'help' or '-- --help' must not trigger cp help")
	}
	if protocol.Revision < protocol.RevisionOpenAndAtomicCopy || protocol.RevisionOpenAndAtomicCopy != 90 {
		t.Fatalf("protocol.Revision = %d, RevisionOpenAndAtomicCopy = %d, want 90", protocol.Revision, protocol.RevisionOpenAndAtomicCopy)
	}

	local := &protocol.Node{Id: "local", Revision: protocol.Revision}
	oldNodes := []*protocol.Node{
		local,
		{Id: "rev89-node", Name: "old-srv", Revision: protocol.RevisionForward}, // 89
	}
	if err := ensureStrictNodeRevision(local, oldNodes, "rev89-node", protocol.RevisionOpenAndAtomicCopy, "cp"); err == nil {
		t.Fatal("expected Rev 89 remote destination to be rejected upfront by Revision 90 gate")
	}
}

func TestCpMultiChunkReadOnlyAndPreserveMtimeOnRemoteDestinations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permission bit test")
	}
	serverA := startLinkedMeshNode(t, "ro-box-a", nil)
	serverB := startLinkedMeshNode(t, "ro-box-b", serverA.client.Node().DialAddrs())
	laptop := startLinkedMeshNode(t, "ro-laptop", append(serverA.client.Node().DialAddrs(), serverB.client.Node().DialAddrs()...))
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, serverA, laptop)
	linkMeshTrust(t, ctx, serverB, laptop)
	waitMeshReachable(t, ctx, laptop, serverA.nodeID)
	waitMeshReachable(t, ctx, laptop, serverB.nodeID)

	work := t.TempDir()
	// Small chunk size (256 B) forces >6 chunks for a 1760-byte read-only file.
	opts := cpOptions{chunkSize: 256, cwd: work}
	roPayload := bytes.Repeat([]byte("git-pack-readonly-block-0123456789abcdef\n"), 43) // 1763 bytes

	ro0444 := filepath.Join(work, "pack.idx")
	if err := os.WriteFile(ro0444, roPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	mtime0444 := time.Date(2023, 11, 15, 8, 30, 45, 0, time.UTC)
	if err := os.Chtimes(ro0444, mtime0444, mtime0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro0444, 0o444); err != nil {
		t.Fatal(err)
	}

	ro0555 := filepath.Join(work, "readonly-tool")
	if err := os.WriteFile(ro0555, roPayload, 0o700); err != nil {
		t.Fatal(err)
	}
	mtime0555 := time.Date(2022, 3, 4, 19, 22, 10, 0, time.UTC)
	if err := os.Chtimes(ro0555, mtime0555, mtime0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro0555, 0o555); err != nil {
		t.Fatal(err)
	}

	remoteDirA := t.TempDir()
	remote0444A := filepath.Join(remoteDirA, "pack.idx")
	remote0555A := filepath.Join(remoteDirA, "readonly-tool")
	var out, errBuf bytes.Buffer

	// 1. Multi-chunk upload of 0444 without -p succeeds across all chunks, preserves 0444, and uses fresh mtime.
	if err := runCp(ctx, laptop.client, opts, []string{ro0444, "ro-box-a:" + remote0444A}, &out, &errBuf); err != nil {
		t.Fatalf("multi-chunk cp 0444 local->remote: %v", err)
	}
	stA1, err := os.Stat(remote0444A)
	if err != nil {
		t.Fatal(err)
	}
	if stA1.Mode().Perm() != 0o444 {
		t.Fatalf("remote 0444 perm = %04o, want 0444", stA1.Mode().Perm())
	}
	if stA1.ModTime().UTC().Year() == 2023 {
		t.Fatalf("without -p, remote mtime should not be backdated to 2023: %v", stA1.ModTime().UTC())
	}
	if got, err := os.ReadFile(remote0444A); err != nil || !bytes.Equal(got, roPayload) {
		t.Fatalf("remote 0444 bytes mismatch (len=%d, err=%v)", len(got), err)
	}
	assertNoCpTempFiles(t, remoteDirA)

	// 2. Overwriting that existing 0444 remote file WITH `cp -p` preserves BOTH 0444 mode AND historical mtime!
	if err := runCp(ctx, laptop.client, opts, []string{"-p", ro0444, "ro-box-a:" + remote0444A}, &out, &errBuf); err != nil {
		t.Fatalf("multi-chunk cp -p 0444 overwrite local->remote: %v", err)
	}
	stA2, err := os.Stat(remote0444A)
	if err != nil {
		t.Fatal(err)
	}
	if stA2.Mode().Perm() != 0o444 {
		t.Fatalf("remote 0444 perm after -p = %04o, want 0444", stA2.Mode().Perm())
	}
	if !stA2.ModTime().UTC().Truncate(time.Second).Equal(mtime0444) {
		t.Fatalf("remote 0444 mtime with -p = %v, want %v", stA2.ModTime().UTC(), mtime0444)
	}

	// 3. Multi-chunk upload of 0555 with `cp -p` preserves 0555 and mtime, and remoteA -> remoteB `cp -p` preserves both too.
	if err := runCp(ctx, laptop.client, opts, []string{"-p", ro0555, "ro-box-a:" + remote0555A}, &out, &errBuf); err != nil {
		t.Fatalf("multi-chunk cp -p 0555 local->remote: %v", err)
	}
	remoteDirB := t.TempDir()
	remote0444B := filepath.Join(remoteDirB, "pack.idx")
	remote0555B := filepath.Join(remoteDirB, "readonly-tool")
	if err := runCp(ctx, laptop.client, opts, []string{"-p", "ro-box-a:" + remote0444A, "ro-box-b:" + remote0444B}, &out, &errBuf); err != nil {
		t.Fatalf("multi-chunk cp -p 0444 remoteA->remoteB: %v", err)
	}
	if err := runCp(ctx, laptop.client, opts, []string{"-p", "ro-box-a:" + remote0555A, "ro-box-b:" + remote0555B}, &out, &errBuf); err != nil {
		t.Fatalf("multi-chunk cp -p 0555 remoteA->remoteB: %v", err)
	}
	for _, tc := range []struct {
		p     string
		perm  fs.FileMode
		mtime time.Time
	}{
		{remote0555A, 0o555, mtime0555},
		{remote0444B, 0o444, mtime0444},
		{remote0555B, 0o555, mtime0555},
	} {
		st, err := os.Stat(tc.p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != tc.perm {
			t.Fatalf("%s perm = %04o, want %04o", tc.p, st.Mode().Perm(), tc.perm)
		}
		if !st.ModTime().UTC().Truncate(time.Second).Equal(tc.mtime) {
			t.Fatalf("%s mtime = %v, want %v", tc.p, st.ModTime().UTC(), tc.mtime)
		}
		if got, err := os.ReadFile(tc.p); err != nil || !bytes.Equal(got, roPayload) {
			t.Fatalf("%s content mismatch (err=%v)", tc.p, err)
		}
	}
	assertNoCpTempFiles(t, remoteDirB)
}

// A folder copied to a node costs a write and a rename for each file, however
// many there are: the folder it goes to is listed once, not for each of them.
func TestCpListsTheTargetFolderOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	node := startLinkedMeshNode(t, "solo", nil)
	t.Setenv("MAKO_HOME", node.home)

	// Each request is a connection of its own.
	var requests atomic.Int64
	c, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) {
		requests.Add(1)
		return new(net.Dialer).DialContext(ctx, "unix", node.sock)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src, dst := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dst")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	files := 0
	cost := func(upTo int) int64 {
		t.Helper()
		for ; files < upTo; files++ {
			if err := os.WriteFile(filepath.Join(src, fmt.Sprint(files)), []byte(fmt.Sprint(files)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		before := requests.Load()
		var out, errBuf bytes.Buffer
		if err := runCp(t.Context(), c, cpOptions{}, []string{"-r", src, node.nodeID + ":" + dst}, &out, &errBuf); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadDir(dst); err != nil || len(got) != files {
			t.Fatalf("%d of %d files copied: %v", len(got), files, err)
		}
		return requests.Load() - before
	}

	made := cost(5)
	if err := os.RemoveAll(dst); err != nil {
		t.Fatal(err)
	}
	if more := cost(15) - made; more != 2*10 {
		t.Errorf("10 more files took %d more requests", more)
	}
}

// oddNames are files of names Windows cannot have, among ones it can, by
// their paths from the folder this makes.
func oddNames(t *testing.T) (src string, files []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such names")
	}
	src = filepath.Join(t.TempDir(), "src")
	files = []string{"a.txt", `b\c.txt`, "d:e/f.txt", "log-10:15:00.txt", "nul.txt", "z.txt"}
	for _, name := range files {
		path := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src, files
}

// filesIn are the files below dir, by their paths from it, each of which has to
// hold its own as oddNames made it.
func filesIn(t *testing.T, dir string) (files []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if body, err := os.ReadFile(path); err != nil || string(body) != name {
			t.Errorf("%q holds %q, %v", name, body, err)
		}
		files = append(files, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A folder is copied whole, whatever the names in it that the other side can
// have too, to a node and back and here.
func TestCpKeepsNamesTheDestinationCanHold(t *testing.T) {
	src, files := oddNames(t)
	t.Setenv("HOME", t.TempDir())
	node := startLinkedMeshNode(t, "solo", nil)
	t.Setenv("MAKO_HOME", node.home)
	work := t.TempDir()
	at := func(name string) string { return filepath.Join(work, name) }
	for _, step := range [][2]string{
		{src, at("here")},
		{src, node.nodeID + ":" + at("there")},
		{node.nodeID + ":" + at("there"), at("back")},
	} {
		var out, errBuf bytes.Buffer
		if err := runCp(t.Context(), node.client, cpOptions{}, []string{"-r", step[0], step[1]}, &out, &errBuf); err != nil {
			t.Fatalf("%v: %v", step, err)
		}
		if errBuf.Len() > 0 {
			t.Errorf("%v said %q", step, &errBuf)
		}
	}
	for _, dir := range []string{"here", "there", "back"} {
		if got := filesIn(t, at(dir)); !slices.Equal(got, files) {
			t.Errorf("%s has %q, want %q", dir, got, files)
		}
	}
}

// A name the destination cannot have costs that file alone, and the copy ends
// in an error.
func TestCpLeavesOutNamesTheDestinationCannotHold(t *testing.T) {
	t.Parallel()
	src, _ := oddNames(t)
	dst := filepath.Join(t.TempDir(), "dst")
	var out, errBuf bytes.Buffer
	err := runCp(t.Context(), nil, cpOptions{localOS: "windows"}, []string{"-r", src, dst}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "4 not copied") {
		t.Errorf("ended with %v", err)
	}
	if got, want := filesIn(t, dst), []string{"a.txt", "z.txt"}; !slices.Equal(got, want) {
		t.Errorf("copied %q, want %q", got, want)
	}
	for _, name := range []string{`b\c.txt`, "d:e", "log-10:15:00.txt", "nul.txt"} {
		if !strings.Contains(errBuf.String(), fmt.Sprintf("%q", filepath.Join(src, name))) {
			t.Errorf("nothing said of %q in %q", name, &errBuf)
		}
	}
}

func TestCpWindowsSourceModeSanitizedOnUnixDestinations(t *testing.T) {
	for _, tc := range []struct {
		win  bool
		in   fs.FileMode
		want fs.FileMode
	}{
		{true, 0o666, 0o644},
		{true, 0o444, 0o444},
		{true, 0o777, 0o755},
		{true, 0o555, 0o555},
		{true, 0, 0},
		{false, 0o600, 0o600},
		{false, 0o755, 0o755},
		{false, 0o664, 0o664},
		{false, 0o444, 0o444},
	} {
		if got := sanitizePermForSource(tc.win, tc.in); got != tc.want {
			t.Fatalf("sanitizePermForSource(win=%v, %04o) = %04o, want %04o", tc.win, tc.in, got, tc.want)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}

	winPeer := startLinkedMeshNode(t, "win-peer", nil)
	unixPeer := startLinkedMeshNode(t, "unix-peer", winPeer.client.Node().DialAddrs())
	laptop := startLinkedMeshNode(t, "unix-laptop", append(winPeer.client.Node().DialAddrs(), unixPeer.client.Node().DialAddrs()...))
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, winPeer, laptop)
	linkMeshTrust(t, ctx, unixPeer, laptop)
	waitMeshReachable(t, ctx, laptop, winPeer.nodeID)
	waitMeshReachable(t, ctx, laptop, unixPeer.nodeID)

	srcDir := t.TempDir()
	win0666 := filepath.Join(srcDir, "win-regular.txt")
	if err := os.WriteFile(win0666, []byte("from-windows"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(win0666, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(srcDir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(srcDir, 0o755) })

	// 1. Remote Windows source node (Os="windows") -> local Unix and -> remote Unix lands as 0644 (never 0666).
	engFromWinRemote := &cpEngine{
		c:           laptop.client,
		localNodeID: laptop.nodeID,
		localOS:     "linux",
		chunkSize:   512,
		preserve:    true,
		remoteHome:  map[string]string{},
		nodeOS: map[string]string{
			winPeer.nodeID:  "windows",
			unixPeer.nodeID: "linux",
			laptop.nodeID:   "linux",
		},
	}
	winSrcEP := cpEndpoint{Remote: true, NodeID: winPeer.nodeID, Path: win0666, ResolvedPath: win0666}
	localDst := filepath.Join(t.TempDir(), "pulled-from-win.txt")
	if _, err := engFromWinRemote.copySingleFile(ctx, winSrcEP, win0666, 0o666, time.Time{}, cpEndpoint{ResolvedPath: localDst}, localDst, endpointStat{}); err != nil {
		t.Fatalf("copySingleFile(win remote -> local unix): %v", err)
	}
	if st, err := os.Stat(localDst); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("win remote -> local unix perm = %04o (err=%v), want 0644", st.Mode().Perm(), err)
	}

	remoteUnixDst := filepath.Join(t.TempDir(), "relayed-from-win.txt")
	if _, err := engFromWinRemote.copySingleFile(ctx, winSrcEP, win0666, 0o666, time.Time{}, cpEndpoint{Remote: true, NodeID: unixPeer.nodeID, ResolvedPath: remoteUnixDst}, remoteUnixDst, endpointStat{}); err != nil {
		t.Fatalf("copySingleFile(win remote -> remote unix): %v", err)
	}
	if st, err := os.Stat(remoteUnixDst); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("win remote -> remote unix perm = %04o (err=%v), want 0644", st.Mode().Perm(), err)
	}

	// 2. Local Windows client (localOS="windows") -> remote Unix and recursive directory copy masks 0666->0644 and 0777->0755.
	engWinClient := &cpEngine{
		c:           laptop.client,
		localNodeID: laptop.nodeID,
		localOS:     "windows",
		chunkSize:   512,
		preserve:    true,
		remoteHome:  map[string]string{},
		nodeOS:      map[string]string{unixPeer.nodeID: "linux"},
	}
	localWinSrc := cpEndpoint{Remote: false, Path: win0666, ResolvedPath: win0666}
	pushedFromWin := filepath.Join(t.TempDir(), "pushed-from-win.txt")
	if _, err := engWinClient.copySingleFile(ctx, localWinSrc, win0666, 0o666, time.Time{}, cpEndpoint{Remote: true, NodeID: unixPeer.nodeID, ResolvedPath: pushedFromWin}, pushedFromWin, endpointStat{}); err != nil {
		t.Fatalf("copySingleFile(win client -> remote unix): %v", err)
	}
	if st, err := os.Stat(pushedFromWin); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("win client -> remote unix perm = %04o (err=%v), want 0644", st.Mode().Perm(), err)
	}

	copiedWinDir := filepath.Join(t.TempDir(), "copied-win-dir")
	var dirStats cpItemResult
	if err := engWinClient.copyDirTree(ctx, cpEndpoint{ResolvedPath: srcDir}, srcDir, nil, 0o777, cpEndpoint{ResolvedPath: copiedWinDir}, copiedWinDir, &dirStats); err != nil {
		t.Fatalf("copyDirTree(win client -> local unix): %v", err)
	}
	if st, err := os.Stat(copiedWinDir); err != nil || st.Mode().Perm()&0o022 != 0 {
		t.Fatalf("copied Windows directory should not be group/world-writable: perm=%04o err=%v", st.Mode().Perm(), err)
	}
	if st, err := os.Stat(filepath.Join(copiedWinDir, "win-regular.txt")); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("copied file inside Windows dir perm = %04o (err=%v), want 0644", st.Mode().Perm(), err)
	}

	// 3. Explicit Unix modes (0600, 0755, 0664 with -p) are preserved verbatim.
	unix664 := filepath.Join(t.TempDir(), "group-shared.txt")
	if err := os.WriteFile(unix664, []byte("group-shared"), 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unix664, 0o664); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	remoteUnix664 := filepath.Join(t.TempDir(), "remote-group-shared.txt")
	if err := runCp(ctx, laptop.client, cpOptions{cwd: t.TempDir()}, []string{"-p", unix664, "unix-peer:" + remoteUnix664}, &out, &errBuf); err != nil {
		t.Fatalf("cp -p Unix 0664 -> remote Unix: %v", err)
	}
	if st, err := os.Stat(remoteUnix664); err != nil || st.Mode().Perm() != 0o664 {
		t.Fatalf("Unix 0664 -> remote Unix perm = %04o (err=%v), want 0664", st.Mode().Perm(), err)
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
	f.Add("/", `a\b:c`)
	f.Add("/", "file.txt")
	f.Fuzz(func(t *testing.T, base, rel string) {
		_ = joinRemotePath(base, rel)
		_, _ = splitRemoteParentBase(base)
		// What an entry of a folder is joined to it as is taken apart again.
		eng := &cpEngine{}
		for _, dir := range []string{"/", "/srv/x", `C:\srv`, `\\srv\share`} {
			if !plainEntryName(rel) || !eng.canHold(cpEndpoint{Remote: true}, dir, rel) {
				continue
			}
			if parent, name := splitRemoteParentBase(joinRemotePath(dir, rel)); parent != dir || name != rel {
				t.Fatalf("%q in %q is %q in %q", rel, dir, name, parent)
			}
		}
	})
}
