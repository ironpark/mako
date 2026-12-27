package gui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// daemonApp is the window with a daemon of its own, for what goes through
// one.
func daemonApp(t *testing.T) (*model, *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	// An agent no driver knows, for a session that is not the shell.
	cfg.Agents = map[string]agentspec.Agent{"sleeper": {Command: []string{"sh", "-c", "sleep 600"}}}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(context.Background())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	t.Cleanup(func() {
		cancel()
		m.shutdown()
		p.Close()
	})
	probeUntil(t, p, "the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	return m, p
}

// A folder goes up and comes back whole: a file larger than a piece, an
// empty one and a dotfile, beside a name already taken, which it does not
// replace.
func TestAFolderGoesUpAndComesBack(t *testing.T) {
	m, _ := daemonApp(t)
	src, dst, back := t.TempDir(), t.TempDir(), t.TempDir()
	big := bytes.Repeat([]byte{0, 1, 2, 3, 0xff}, (stageChunk*2+1000)/5)
	files := map[string][]byte{"big.bin": big, "empty": nil, ".env": []byte("A=1\n"), "sub/deeper/note.md": []byte("# hi\n")}
	for name, data := range files {
		p := filepath.Join(src, "proj", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dst, "proj"), 0o755); err != nil { // taken
		t.Fatal(err)
	}
	// A link inside to a folder above is not followed round.
	if err := os.Symlink("../..", filepath.Join(src, "proj", "sub", "up")); err != nil && runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tr := &transfer{}
	if err := upload(ctx, c, "", dst, []string{filepath.Join(src, "proj")}, tr); err != nil {
		t.Fatal(err)
	}
	if want := int64(len(big) + 4 + 5); tr.done.Load() != want {
		t.Fatalf("%d bytes went up, not %d", tr.done.Load(), want)
	}
	if _, err := os.Lstat(filepath.Join(dst, "proj 2", "sub", "up")); err == nil {
		t.Fatal("a link to a folder above went up")
	}
	got, err := download(ctx, c, "", filepath.Join(dst, "proj 2"), true, back, &transfer{})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		data, err := os.ReadFile(filepath.Join(got, name))
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("%s came back as %d bytes, %v", name, len(data), err)
		}
	}
}

// A tunnel listens here and carries what reaches it to the port on the
// node, as long as it is open.
func TestATunnelCarriesConnections(t *testing.T) {
	m, p := daemonApp(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "served "+r.URL.Path) })}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	port := ln.Addr().(*net.TCPAddr).Port

	var tun tunnelInfo
	m.forward("", port, func(t tunnelInfo) { tun = t })
	probeUntil(t, p, "the tunnel", func() bool { return tun.Local != 0 })
	if tun.Local == port {
		t.Fatal("the tunnel took a port that was taken")
	}
	if got := signal.Peek(m.Tunnels.List); len(got) != 1 || got[0] != tun {
		t.Fatalf("tunnels listed: %v", got)
	}
	resp, err := http.Get("http://localhost:" + strconv.Itoa(tun.Local) + "/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "served /x" {
		t.Fatalf("through the tunnel: %q", body)
	}
	m.stopTunnel(tun)
	if conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(tun.Local)); err == nil {
		conn.Close()
		t.Fatal("a stopped tunnel still listens")
	}
	ln.Close()
	if _, err := m.listen("", port); err == nil {
		t.Fatal("a tunnel opened to a port nothing answers on")
	}
}

func TestLoopbackHosts(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "app.localhost": true, "127.0.0.1": true, "127.1.2.3": true, "::1": true, "0.0.0.0": true,
		"example.com": false, "192.168.0.2": false, "localhost.example.com": false,
	} {
		if loopbackHost(host) != want {
			t.Errorf("loopbackHost(%q) = %v", host, !want)
		}
	}
}

func TestFreeName(t *testing.T) {
	taken := map[string]bool{"a.txt": true, "a 2.txt": true, ".env": true, "dir": true}
	for name, want := range map[string]string{"a.txt": "a 3.txt", ".env": ".env 2", "dir": "dir 2", "b": "b"} {
		if got := freeName(name, func(n string) bool { return taken[n] }); got != want {
			t.Errorf("freeName(%q) = %q, want %q", name, got, want)
		}
	}
}

// The New session dialog's picker browses a node's folders, folders only,
// and puts the one chosen in the form; the folders sessions ran in are
// offered.
func TestThePickerChoosesAFolderOnTheNode(t *testing.T) {
	m, p := daemonApp(t)
	dir := t.TempDir()
	for _, sub := range []string{"app", "lib"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	self := signal.Peek(m.sessions.Conn).Self.GetId()
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Projects = append(pr.Projects, keptProject{Node: self, Path: dir})
		return pr
	})
	l := m.openNew(self, dir)
	m.pickFolder(l)
	listed := func() []string {
		var names []string
		for _, it := range m.children(dirItem(self, signal.Peek(m.Pick.Path))) {
			if it.Dir {
				names = append(names, it.Name)
			}
		}
		return names
	}
	probeUntil(t, p, "the picker", func() bool { return signal.Peek(m.Pick.On) && len(listed()) == 2 })
	if got := listed(); got[0] != "app" || got[1] != "lib" {
		t.Fatalf("folders = %v", got)
	}
	m.Pick.goTo(filepath.Join(dir, "app"))
	m.Pick.goBack(false)
	if signal.Peek(m.Pick.Path) != dir || len(signal.Peek(m.Pick.History).Ahead) != 1 {
		t.Fatalf("back at %q", signal.Peek(m.Pick.Path))
	}
	signal.Set(m.Pick.Sel, dirKey(self, filepath.Join(dir, "lib")))
	m.closePicker(signal.Untrack(m.Pick.picked))
	p.Frame()
	if f := signal.Peek(l.Form); f.Project != filepath.Join(dir, "lib") || signal.Peek(m.Pick.On) || !m.launching() {
		t.Fatalf("form = %+v", f)
	}
	if got := m.recentFolders(self, 6); len(got) == 0 || got[0] != dir {
		t.Fatalf("recent = %v", got)
	}
}

// A folder copied a piece at a time through the daemons, as one goes
// between nodes, comes whole: a file larger than a piece, an empty one,
// and a folder in it.
func TestAFolderIsCopiedAcross(t *testing.T) {
	m, _ := daemonApp(t)
	src, dst := t.TempDir(), t.TempDir()
	big := bytes.Repeat([]byte{9, 8, 7}, (stageChunk+500)/3)
	files := map[string][]byte{"big.bin": big, "empty": nil, "sub/note.md": []byte("# hi\n")}
	for name, data := range files {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dst, "copy")
	if left, err := placeAcross(ctx, c, "", pathDrag{Path: src, Dir: true}, "", to); err != nil || len(left) > 0 {
		t.Fatal(left, err)
	}
	for name, want := range files {
		data, err := os.ReadFile(filepath.Join(to, name))
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("%s was copied as %d bytes, %v", name, len(data), err)
		}
	}
}

// A link is not followed from one node to another: one to a folder it is in
// would never end, and one out of what is copied would bring what was not
// asked for. What is cut stays where it was while any of it was left out.
func TestLinksAreNotFollowedAcross(t *testing.T) {
	m, _ := daemonApp(t)
	src, outside, dst := filepath.Join(t.TempDir(), "app"), t.TempDir(), t.TempDir()
	write := func(p string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("text"), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(src, "sub", "run.sh"), 0o755)
	write(filepath.Join(outside, "secret"), 0o600)
	for name, target := range map[string]string{"sub/self": "..", "sub/out": outside, "file": filepath.Join(outside, "secret"), "broken": "nowhere"} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Skip(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}

	left, err := placeAcross(ctx, c, "", pathDrag{Path: src, Dir: true, Cut: true}, "", filepath.Join(dst, "app"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(left)
	if want := []string{"app/broken", "app/file", "app/sub/out", "app/sub/self"}; !slices.Equal(left, want) {
		t.Errorf("left out %q, want %q", left, want)
	}
	var got []string
	err = filepath.WalkDir(filepath.Join(dst, "app"), func(p string, _ fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(dst, p)
		got = append(got, filepath.ToSlash(rel))
		return err
	})
	if want := []string{"app", "app/sub", "app/sub/run.sh"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("copied %q, %v, want %q", got, err, want)
	}
	if info, err := os.Stat(filepath.Join(dst, "app", "sub", "run.sh")); err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("a program was copied as %v, %v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(src, "sub", "self")); err != nil {
		t.Errorf("a cut took away what it did not copy: %v", err)
	}

	// The link itself, copied or cut, is left where it is too.
	link := filepath.Join(src, "sub", "out")
	left, err = placeAcross(ctx, c, "", pathDrag{Path: link, Dir: true, Cut: true}, "", filepath.Join(dst, "out"))
	if err != nil || !slices.Equal(left, []string{"out"}) {
		t.Errorf("a link was copied: left out %q, %v", left, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "out")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a link was followed: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("a cut took away a link it did not copy: %v", err)
	}

	// Copied whole, what is cut goes.
	whole := filepath.Join(src, "sub", "run.sh")
	if left, err := placeAcross(ctx, c, "", pathDrag{Path: whole, Cut: true}, "", filepath.Join(dst, "run.sh")); err != nil || len(left) > 0 {
		t.Fatal(left, err)
	}
	if _, err := os.Lstat(whole); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("what was moved is still there: %v", err)
	}
}

func TestTransferWindowProgressUploadAndDownload(t *testing.T) {
	m, _ := daemonApp(t)
	src, dst, back := t.TempDir(), t.TempDir(), t.TempDir()
	payload := bytes.Repeat([]byte("mako-progress-test"), (stageChunk*2)/18+1)
	srcFile := filepath.Join(src, "big.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	type prog struct {
		state ggui.ProgressState
		value float64
	}
	var (
		mu      sync.Mutex
		updates []prog
	)
	m.setProgressHook = func(state ggui.ProgressState, value float64) {
		mu.Lock()
		updates = append(updates, prog{state, value})
		mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Upload must report ProgressNormal updates and clear to ProgressNone.
	up := &transfer{tracker: m.transfers}
	if err := upload(ctx, c, "", dst, []string{srcFile}, up); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	sawNormal := false
	for _, u := range updates {
		if u.state == ggui.ProgressNormal && u.value > 0 {
			sawNormal = true
		}
	}
	lastUp := updates[len(updates)-1]
	updates = nil
	mu.Unlock()
	if !sawNormal {
		t.Fatal("upload did not report determinate ProgressNormal updates")
	}
	if lastUp.state != ggui.ProgressNone || lastUp.value != 0 {
		t.Fatalf("upload did not clear progress: last=%+v", lastUp)
	}

	// Download must report ProgressNormal updates and clear to ProgressNone.
	down := &transfer{tracker: m.transfers}
	down.total.Store(int64(len(payload)))
	if _, err := download(ctx, c, "", filepath.Join(dst, "big.bin"), false, back, down); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	sawNormal = false
	for _, u := range updates {
		if u.state == ggui.ProgressNormal && u.value > 0 {
			sawNormal = true
		}
	}
	lastDown := updates[len(updates)-1]
	mu.Unlock()
	if !sawNormal {
		t.Fatal("download did not report determinate ProgressNormal updates")
	}
	if lastDown.state != ggui.ProgressNone || lastDown.value != 0 {
		t.Fatalf("download did not clear progress: last=%+v", lastDown)
	}

	// Failed/cancelled transfer must also clear to ProgressNone.
	cancelCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	failed := &transfer{tracker: m.transfers}
	_ = upload(cancelCtx, c, "", dst, []string{srcFile}, failed)
	mu.Lock()
	lastFail := updates[len(updates)-1]
	mu.Unlock()
	if lastFail.state != ggui.ProgressNone || lastFail.value != 0 {
		t.Fatalf("cancelled upload did not clear progress: last=%+v", lastFail)
	}
}

// readPieces must fail rather than return a silently truncated file if the
// remote side returns an empty piece while reporting Truncated=true.
func TestReadPiecesRejectsEmptyTruncatedPiece(t *testing.T) {
	calls := 0
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeReadFile {
			return false
		}
		calls++
		if calls == 1 {
			return s.Send(protocol.TypeFile, env.GetId(), &protocol.File{
				Path: "/tmp/big.bin", Size: 8000, Data: []byte("abcd"), Truncated: true,
			}) == nil
		}
		return s.Send(protocol.TypeFile, env.GetId(), &protocol.File{
			Path: "/tmp/big.bin", Size: 8000, Data: nil, Truncated: true,
		}) == nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	err = readPieces(ctx, c, "", "/tmp/big.bin", func(_ int64, piece *protocol.File) error {
		got = append(got, piece.GetData()...)
		return nil
	})
	if err != io.ErrUnexpectedEOF {
		t.Fatalf("readPieces err = %v, want %v (got %q)", err, io.ErrUnexpectedEOF, got)
	}
}
