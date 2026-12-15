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
	// Save and restore MAKO_HOME so multiple daemons can coexist in one test.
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
				if n.GetId() == targetID && n.GetTrustsUs() {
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

func TestCpAllDirectionsHomeExpansionAndRecursiveAcrossMesh(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", fakeHome)
	}

	serverA := startLinkedMeshNode(t, "box-a", nil)
	serverB := startLinkedMeshNode(t, "box-b", serverA.client.Node().DialAddrs())
	laptop := startLinkedMeshNode(t, "laptop", append(serverA.client.Node().DialAddrs(), serverB.client.Node().DialAddrs()...))
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, serverA, laptop)
	linkMeshTrust(t, ctx, serverB, laptop)
	waitMeshReachable(t, ctx, laptop, serverA.nodeID)
	waitMeshReachable(t, ctx, laptop, serverB.nodeID)

	work := t.TempDir()
	opts := cpOptions{chunkSize: 384, cwd: work} // force multi-chunk reads and writes

	// Build a multi-chunk payload + an empty file.
	payload := bytes.Repeat([]byte("mako-cp-chunk-data-0123456789\n"), 64) // 1920 bytes (5 chunks)
	localSrc := filepath.Join(work, "artifact.bin")
	if err := os.WriteFile(localSrc, payload, 0o750); err != nil {
		t.Fatal(err)
	}
	emptySrc := filepath.Join(work, "empty.txt")
	if err := os.WriteFile(emptySrc, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. local -> local (including empty file, multi-source into dir, and self-copy guard).
	localCopyDir := filepath.Join(work, "local-out")
	if err := os.Mkdir(localCopyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, emptySrc, localCopyDir}, &out, &errBuf); err != nil {
		t.Fatalf("cp local->local multi-source: %v", err)
	}
	gotLocal, err := os.ReadFile(filepath.Join(localCopyDir, "artifact.bin"))
	if err != nil || !bytes.Equal(gotLocal, payload) {
		t.Fatalf("local->local content mismatch (err=%v, len=%d)", err, len(gotLocal))
	}
	gotEmpty, err := os.ReadFile(filepath.Join(localCopyDir, "empty.txt"))
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("local->local empty file mismatch (err=%v, len=%d)", err, len(gotEmpty))
	}
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, localSrc}, &out, &errBuf); err == nil {
		t.Fatal("expected error copying file onto itself")
	}

	// 2. local -> remote using ~/ home expansion on box-a.
	remoteHomeSub := filepath.Join(fakeHome, "remote-home-uploads")
	if err := os.MkdirAll(remoteHomeSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runCp(ctx, laptop.client, opts, []string{localSrc, "box-a:~/remote-home-uploads/uploaded.bin"}, &out, &errBuf); err != nil {
		t.Fatalf("cp local->remote (~/): %v", err)
	}
	gotOnA, err := os.ReadFile(filepath.Join(remoteHomeSub, "uploaded.bin"))
	if err != nil || !bytes.Equal(gotOnA, payload) {
		t.Fatalf("local->remote file mismatch (err=%v, len=%d)", err, len(gotOnA))
	}

	// 3. remote -> local.
	pulledPath := filepath.Join(work, "pulled.bin")
	if err := runCp(ctx, laptop.client, opts, []string{"box-a:~/remote-home-uploads/uploaded.bin", pulledPath}, &out, &errBuf); err != nil {
		t.Fatalf("cp remote->local: %v", err)
	}
	gotPulled, err := os.ReadFile(pulledPath)
	if err != nil || !bytes.Equal(gotPulled, payload) {
		t.Fatalf("remote->local file mismatch (err=%v, len=%d)", err, len(gotPulled))
	}

	// 4. remoteA -> remoteB (--json output).
	dirOnB := t.TempDir()
	dstOnB := filepath.Join(dirOnB, "relayed.bin")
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
	gotOnB, err := os.ReadFile(dstOnB)
	if err != nil || !bytes.Equal(gotOnB, payload) {
		t.Fatalf("remoteA->remoteB file mismatch (err=%v, len=%d)", err, len(gotOnB))
	}

	// 5. Recursive directory copy across linked daemons: local -> box-a -> box-b -> local.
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
		// Symlink pointing back to parent directory must not cause infinite recursion.
		_ = os.Symlink(treeSrc, filepath.Join(treeSrc, "nested", "cycle-link"))
	}

	// Without -r, copying a directory must fail cleanly.
	if err := runCp(ctx, laptop.client, opts, []string{treeSrc, "box-a:" + filepath.Join(t.TempDir(), "no-r")}, &out, &errBuf); err == nil {
		t.Fatal("expected error copying directory without -r")
	}

	remoteTreeA := filepath.Join(t.TempDir(), "tree-on-a")
	if err := runCp(ctx, laptop.client, opts, []string{"-r", treeSrc, "box-a:" + remoteTreeA}, &out, &errBuf); err != nil {
		t.Fatalf("cp -r local->box-a: %v", err)
	}
	remoteTreeBParent := t.TempDir() // existing dir on box-b -> copies into remoteTreeBParent/tree-on-a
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
	gotDeep, err := os.ReadFile(filepath.Join(roundTripTree, "nested", "deep", "blob.bin"))
	if err != nil || !bytes.Equal(gotDeep, payload) {
		t.Fatalf("recursive roundtrip nested/deep/blob.bin mismatch (err=%v, len=%d)", err, len(gotDeep))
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

	// 1. Mid-transfer error writing to a LOCAL destination that already exists.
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
	err := runCp(ctx, laptop.client, failOpts, []string{"box-src", largeSrc}, &out, &errBuf)
	_ = err
	err = runCp(ctx, laptop.client, failOpts, []string{largeSrc, localDst}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "injected mid-transfer interruption") {
		t.Fatalf("expected injected mid-transfer error on local dst, got %v", err)
	}
	gotLocal, err := os.ReadFile(localDst)
	if err != nil {
		t.Fatalf("read local dst after failed cp: %v", err)
	}
	if !bytes.Equal(gotLocal, origLocal) {
		t.Fatalf("local destination corrupted on mid-transfer failure: got %q, want %q", gotLocal, origLocal)
	}
	assertNoCpTempFiles(t, localDstDir)

	// 2. Mid-transfer error writing from remote -> local when destination did not exist before.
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

	// 3. Mid-transfer error writing to a REMOTE destination that already exists.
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
	if err != nil {
		t.Fatalf("read remote dst after failed cp: %v", err)
	}
	if !bytes.Equal(gotRemote, origRemote) {
		t.Fatalf("remote destination corrupted on mid-transfer failure: got %q, want %q", gotRemote, origRemote)
	}
	assertNoCpTempFiles(t, remoteDstDir)
}

func TestPlainEntryName(t *testing.T) {
	for name, want := range map[string]bool{
		"a.txt": true, ".env": true, "..hidden": true, "a b": true,
		"": false, ".": false, "..": false,
		"../x": false, "a/b": false, "/abs": false,
		`..\x`: false, `a\b`: false, "a\x00b": false,
	} {
		if got := plainEntryName(name); got != want {
			t.Errorf("plainEntryName(%q) = %v, want %v", name, got, want)
		}
	}
}
