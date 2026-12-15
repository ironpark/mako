package gui

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeFileOpsDaemon serves hello, ListDir, and FileOp requests for file-action tests.
type fakeFileOpsDaemon struct {
	sock string

	mu      sync.Mutex
	fileOps []*protocol.FileOp
	lists   []*protocol.ListDir
}

func startFakeFileOpsDaemon(t *testing.T) *fakeFileOpsDaemon {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	dir, err := os.MkdirTemp("", "mk-fileops")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fd := &fakeFileOpsDaemon{sock: sock}
	reply := func(c net.Conn, typ protocol.Type, id string, msg proto.Message) {
		if env, err := protocol.Encode(typ, id, msg); err == nil {
			_ = protocol.WriteFrame(c, env, false)
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					env, err := protocol.ReadFrame(c)
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeHello:
						reply(c, protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision},
						})
					case protocol.TypeListDir:
						req := proto.CloneOf(env.GetListDir())
						fd.mu.Lock()
						fd.lists = append(fd.lists, req)
						fd.mu.Unlock()
						reply(c, protocol.TypeDir, env.GetId(), &protocol.Dir{Path: req.GetPath()})
					case protocol.TypeFileOp:
						req := proto.CloneOf(env.GetFileOp())
						fd.mu.Lock()
						fd.fileOps = append(fd.fileOps, req)
						fd.mu.Unlock()
						reply(c, protocol.TypeFile, env.GetId(), &protocol.File{Path: req.GetPath()})
					default:
						_ = protocol.WriteError(c, env.GetId(), errors.New("unexpected rpc"))
					}
				}
			}(conn)
		}
	}()
	return fd
}

func (fd *fakeFileOpsDaemon) gotFileOps() []*protocol.FileOp {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.fileOps)
}

func (fd *fakeFileOpsDaemon) gotLists() []*protocol.ListDir {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.lists)
}

func TestFileDeleteLocalMovesToTrashAndRemoteUsesDaemonRPC(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	fd := startFakeFileOpsDaemon(t)
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	var (
		trashMu    sync.Mutex
		trashed    []string
		trashError error
	)
	prev := setMoveToTrashHook(func(path string) error {
		trashMu.Lock()
		defer trashMu.Unlock()
		trashed = append(trashed, path)
		return trashError
	})
	t.Cleanup(func() { setMoveToTrashHook(prev) })

	p := ggui.ProbeBuilder(func() ggui.Widget { return fileDialogs(m) }, ggui.Sz(640, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// Local file: dialog asks "Move ... to Trash?" and calls MoveToTrash without daemon FileDelete RPC.
	localFile := fileItem{
		Key:  dirKey("local", "/work/proj/notes.txt"),
		Node: "local",
		Path: "/work/proj/notes.txt",
		Name: "notes.txt",
	}
	signal.Set(m.files.Preview, filePreview{fileItem: localFile})
	m.askFile(protocol.FileDelete, localFile)
	p.Frame()
	sem := p.Semantics()
	if !strings.Contains(sem.String(), "Move notes.txt to Trash?") || !strings.Contains(sem.String(), "moved to the Trash") {
		t.Fatalf("local delete dialog did not use Move to Trash wording:\n%s", sem)
	}
	if _, ok := sem.Find(ggui.RoleButton, "Move to Trash"); !ok {
		t.Fatalf("missing Move to Trash confirm button:\n%s", sem)
	}
	p.Tap("Move to Trash")
	frameUntil(t, p, func() bool {
		return signal.Peek(m.files.Preview).Key == "" && len(fd.gotLists()) >= 1
	})
	trashMu.Lock()
	gotTrashed := slices.Clone(trashed)
	trashMu.Unlock()
	if !slices.Equal(gotTrashed, []string{localFile.Path}) {
		t.Fatalf("trashed = %v, want [%q]", gotTrashed, localFile.Path)
	}
	if ops := fd.gotFileOps(); len(ops) != 0 {
		t.Fatalf("local MoveToTrash unexpectedly sent daemon FileOp: %v", ops)
	}

	// Local directory failure: reports error to Note and never falls back to daemon permanent deletion.
	trashMu.Lock()
	trashError = errors.New("trash unavailable on volume")
	trashMu.Unlock()
	localDir := fileItem{
		Key:  dirKey("local", "/work/proj/sub"),
		Node: "local",
		Path: "/work/proj/sub",
		Name: "sub",
		Dir:  true,
	}
	m.askFile(protocol.FileDelete, localDir)
	p.Frame()
	sem = p.Semantics()
	if !strings.Contains(sem.String(), "This folder and everything in it will be moved to the Trash.") {
		t.Fatalf("local dir dialog wording:\n%s", sem)
	}
	p.Tap("Move to Trash")
	frameUntil(t, p, func() bool { return signal.Peek(m.files.Note) != "" })
	if got := signal.Peek(m.files.Note); !strings.Contains(got, "trash unavailable on volume") {
		t.Fatalf("Note = %q, want trash error", got)
	}
	if ops := fd.gotFileOps(); len(ops) != 0 {
		t.Fatalf("failed MoveToTrash fell back to daemon FileOp: %v", ops)
	}

	// Remote file: dialog keeps "Delete" wording and sends daemon FileDelete RPC without touching local Trash.
	trashMu.Lock()
	trashError = nil
	beforeRemoteTrash := len(trashed)
	trashMu.Unlock()
	remoteFile := fileItem{
		Key:  dirKey("remote-1", "/srv/proj/remote.txt"),
		Node: "remote-1",
		Path: "/srv/proj/remote.txt",
		Name: "remote.txt",
	}
	m.askFile(protocol.FileDelete, remoteFile)
	p.Frame()
	sem = p.Semantics()
	if !strings.Contains(sem.String(), "Delete remote.txt?") || !strings.Contains(sem.String(), "cannot be undone") {
		t.Fatalf("remote delete dialog wording:\n%s", sem)
	}
	if _, ok := sem.Find(ggui.RoleButton, "Delete"); !ok {
		t.Fatalf("missing Delete confirm button for remote file:\n%s", sem)
	}
	p.Tap("Delete")
	frameUntil(t, p, func() bool { return len(fd.gotFileOps()) == 1 })
	op := fd.gotFileOps()[0]
	if op.GetOp() != protocol.FileDelete || op.GetNodeId() != "remote-1" || op.GetPath() != remoteFile.Path {
		t.Fatalf("remote FileOp = %+v", op)
	}
	trashMu.Lock()
	afterRemoteTrash := len(trashed)
	trashMu.Unlock()
	if afterRemoteTrash != beforeRemoteTrash {
		t.Fatalf("remote delete invoked local MoveToTrash (%d -> %d)", beforeRemoteTrash, afterRemoteTrash)
	}
}

func TestFilesTreeContextMenuDeleteLabelLocalVsRemote(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	project := t.TempDir()
	for _, tc := range []struct {
		name      string
		node      string
		wantLabel string
	}{
		{name: "local", node: "local", wantLabel: "Move to Trash…"},
		{name: "remote", node: "remote-1", wantLabel: "Delete…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(config.Default(), "")
			signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
			signal.Set(m.sessions.Nodes, []*protocol.Node{
				{Id: "local", Name: "local", Revision: protocol.Revision},
				{Id: "remote-1", Name: "remote-1", Revision: protocol.Revision},
			})
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
				Id: "s1", NodeId: tc.node, Agent: "claude", Project: project, State: protocol.StateRunning,
			}})
			signal.Set(m.layout.Selected, "s1")
			signal.Set(m.files.Dirs, map[string]dirListing{
				dirKey(tc.node, project): {
					Entries: []*protocol.DirEntry{{Name: "hello.txt"}},
				},
			})

			p := ggui.ProbeBuilder(func() ggui.Widget { return filesPanel(m) }, ggui.Sz(360, 480))
			defer p.Close()
			p.Frame()

			row, ok := p.FindRole(ggui.RoleTreeItem, "hello.txt")
			if !ok {
				t.Fatalf("tree item hello.txt not found:\n%s", p.Semantics())
			}
			p.ClickButton(row.Center(), ggui.MouseButtonRight)
			p.Frame()
			if _, ok := p.Find(tc.wantLabel); !ok {
				t.Fatalf("context menu missing %q:\n%s", tc.wantLabel, p.Semantics())
			}
		})
	}
}

func TestFilesTreeOutboundFileDrag(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	project := t.TempDir()
	readmePath := filepath.Join(project, "README.md")
	if err := os.WriteFile(readmePath, []byte("# hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(project, "src")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("local rows promote to outbound FileDrag past threshold", func(t *testing.T) {
		m := newModel(config.Default(), "")
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id: "s1", NodeId: "local", Agent: "claude", Project: project, State: protocol.StateRunning,
		}})
		signal.Set(m.layout.Selected, "s1")
		signal.Set(m.files.Dirs, map[string]dirListing{
			dirKey("local", project): {
				Entries: []*protocol.DirEntry{
					{Name: "src", Dir: true},
					{Name: "README.md"},
				},
			},
		})

		p := ggui.ProbeBuilder(func() ggui.Widget { return filesPanel(m) }, ggui.Sz(360, 480))
		defer p.Close()
		p.Frame()

		row, ok := p.FindRole(ggui.RoleTreeItem, "README.md")
		if !ok {
			t.Fatalf("README.md row not found:\n%s", p.Semantics())
		}

		// Below dragThreshold (4px): must not start outbound file drag.
		p.Press(row.Center())
		p.Move(row.Center().Add(ggui.Pt(2, 0)))
		if got := p.FileDrags(); len(got) != 0 {
			t.Fatalf("promoted below threshold: %+v", got)
		}

		// Cross threshold: promotes directly into StartFileDrag with the file's path.
		p.Move(row.Center().Add(ggui.Pt(20, 0)))
		drags := p.FileDrags()
		if len(drags) != 1 || !slices.Equal(drags[0].Paths, []string{readmePath}) {
			t.Fatalf("FileDrags after file drag = %+v, want [%q]", drags, readmePath)
		}
		// Move outside the window before completing so the simulated drop does not re-enter the list.
		p.Move(ggui.Pt(-10, -10))
		p.Frame()

		// Local directory rows also promote to outbound FileDrag.
		dirRow, ok := p.FindRole(ggui.RoleTreeItem, "src")
		if !ok {
			t.Fatalf("src row not found:\n%s", p.Semantics())
		}
		p.Press(dirRow.Center())
		p.Move(dirRow.Center().Add(ggui.Pt(20, 0)))
		drags = p.FileDrags()
		if len(drags) != 2 || !slices.Equal(drags[1].Paths, []string{subDir}) {
			t.Fatalf("FileDrags after dir drag = %+v, want 2nd=[%q]", drags, subDir)
		}
		p.Move(ggui.Pt(-10, -10))
		p.Frame()
	})

	t.Run("remote rows keep in-app drag and do not start local OS file drag", func(t *testing.T) {
		m := newModel(config.Default(), "")
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id: "s1", NodeId: "remote-1", Agent: "claude", Project: "/srv/remote-proj", State: protocol.StateRunning,
		}})
		signal.Set(m.layout.Selected, "s1")
		signal.Set(m.files.Dirs, map[string]dirListing{
			dirKey("remote-1", "/srv/remote-proj"): {
				Entries: []*protocol.DirEntry{{Name: "remote.txt"}},
			},
		})

		p := ggui.ProbeBuilder(func() ggui.Widget { return filesPanel(m) }, ggui.Sz(360, 480))
		defer p.Close()
		p.Frame()

		row, ok := p.FindRole(ggui.RoleTreeItem, "remote.txt")
		if !ok {
			t.Fatalf("remote.txt row not found:\n%s", p.Semantics())
		}
		p.Press(row.Center())
		p.Move(row.Center().Add(ggui.Pt(20, 0)))
		p.Release(row.Center().Add(ggui.Pt(20, 0)))
		p.Frame()
		if got := p.FileDrags(); len(got) != 0 {
			t.Fatalf("remote row started local OS file drag: %+v", got)
		}
	})
}

func TestFilterLocalDropPaths(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	other := filepath.Join(root, "other")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(sub, "a.txt")
	external := filepath.Join(other, "b.txt")
	for _, p := range []string{child, external} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := filterLocalDropPaths([]string{
		"",
		sub,      // self
		child,    // already direct child of sub
		root,     // ancestor of sub
		external, // sibling file: keep
	}, sub)
	if !slices.Equal(got, []string{external}) {
		t.Fatalf("filterLocalDropPaths = %v, want [%q]", got, external)
	}
}

func TestShowInFileManagerNonBlockingAndPostsErrors(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	gate := make(chan struct{})
	var (
		mu       sync.Mutex
		revealed []string
		opened   []string
	)
	prevReveal := setRevealHook(func(path string) error {
		<-gate
		mu.Lock()
		revealed = append(revealed, path)
		mu.Unlock()
		return errors.New("portal reveal denied")
	})
	prevOpen := setOpenURLHook(func(target string) error {
		mu.Lock()
		opened = append(opened, target)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() {
		setRevealHook(prevReveal)
		setOpenURLHook(prevOpen)
	})

	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return filesPanel(m)
	}, ggui.Sz(360, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// File reveal must return immediately even while portal IPC blocks on gate.
	m.showInFileManager(fileItem{Path: "/tmp/a.txt", Dir: false})
	p.Frame()
	if got := signal.Peek(m.files.Note); got != "" {
		t.Fatalf("Note before gate release = %q, want empty", got)
	}

	close(gate)
	if !p.WaitFor(func() bool { return signal.Peek(m.files.Note) == "portal reveal denied" }, 2*time.Second) {
		t.Fatalf("Note after failed reveal = %q, want %q", signal.Peek(m.files.Note), "portal reveal denied")
	}

	// Directory item routes through OpenURL asynchronously.
	m.showInFileManager(fileItem{Path: "/tmp/dir", Dir: true})
	if !p.WaitFor(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Equal(opened, []string{"/tmp/dir"})
	}, 2*time.Second) {
		t.Fatal("timed out waiting for async folder OpenURL")
	}
	mu.Lock()
	gotRevealed := slices.Clone(revealed)
	mu.Unlock()
	if !slices.Equal(gotRevealed, []string{"/tmp/a.txt"}) {
		t.Fatalf("revealed = %v, want [/tmp/a.txt]", gotRevealed)
	}
}
