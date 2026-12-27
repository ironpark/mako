package gui

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeListDirDaemon struct {
	sock string

	mu       sync.Mutex
	requests []*protocol.ListDir
	handler  func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError)
}

func startFakeListDirDaemon(t *testing.T, handler func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError)) *fakeListDirDaemon {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	dir, err := os.MkdirTemp("", "mk-addfolder")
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

	fd := &fakeListDirDaemon{sock: sock, handler: handler}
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
						if reply, err := protocol.Encode(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision},
						}); err == nil {
							_ = protocol.WriteFrame(c, reply, false)
						}
					case protocol.TypeListDir:
						req := proto.CloneOf(env.GetListDir())
						fd.mu.Lock()
						fd.requests = append(fd.requests, req)
						h := fd.handler
						fd.mu.Unlock()
						dirResp, errResp := h(req)
						var (
							reply *protocol.Envelope
							rerr  error
						)
						if errResp != nil {
							reply, rerr = protocol.Encode(protocol.TypeError, env.GetId(), &protocol.Error{
								Code:    errResp.Code,
								Message: errResp.Message,
							})
						} else {
							reply, rerr = protocol.Encode(protocol.TypeDir, env.GetId(), dirResp)
						}
						if rerr == nil {
							_ = protocol.WriteFrame(c, reply, false)
						}
					}
				}
			}(conn)
		}
	}()
	return fd
}

func (fd *fakeListDirDaemon) requestCount() int {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return len(fd.requests)
}

func (fd *fakeListDirDaemon) lastRequest() *protocol.ListDir {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if len(fd.requests) == 0 {
		return nil
	}
	return fd.requests[len(fd.requests)-1]
}

// TestSpaceWindowAddFolderDialogsAndScope verifies that opening Add folder,
// Add SSH host, and remote Folder picker from a detached Space window mounts
// those dialogs inside the Space window (never in the main window), updates
// the Space window's scope on completion, and leaves the main window's active
// scope and selection untouched.
func TestSpaceWindowAddFolderDialogsAndScope(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
		path := req.GetPath()
		if path == "~" {
			path = "/home/ubuntu"
		}
		return &protocol.Dir{Path: path}, nil
	})

	m := newModel(cfg, "")
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work"},
			{ID: "sp-lab", Name: "Lab"},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-work", NodeId: "local-mac", Agent: "claude", Project: "/work/app", State: protocol.StateRunning},
	})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp-work"; return p })
	m.ws.layoutKey = layoutKey("sp-work", "")
	m.showTab("s-work")
	workScope := scopeKey{Section: dirKey("local-mac", "/work/app")}
	m.setScope(workScope)

	sw := m.openSpaceWindow("sp-lab")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1000, 640))
	defer mainProbe.Close()
	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowView(m, sw) }, ggui.Sz(1000, 640))
	defer spaceProbe.Close()
	m.post = spaceProbe.Post
	mainProbe.Frame()
	spaceProbe.Frame()

	// Click + -> Add folder… inside the secondary space window.
	plusBtn, ok := spaceProbe.Semantics().Find(ggui.RoleMenu, T("Add a project"))
	if !ok {
		t.Fatalf("space window missing Add a project menu button:\n%s", spaceProbe.Semantics().String())
	}
	spaceProbe.Click(plusBtn.Rect.Origin.Add(ggui.Pt(plusBtn.Rect.Size.W/2, plusBtn.Rect.Size.H/2)))
	spaceProbe.Settle(time.Second)

	addFolderItem, ok := spaceProbe.Semantics().Find(ggui.RoleMenuItem, T("Add folder…"))
	if !ok {
		t.Fatalf("space window missing Add folder… menu item:\n%s", spaceProbe.Semantics().String())
	}
	spaceProbe.Click(addFolderItem.Rect.Origin.Add(ggui.Pt(addFolderItem.Rect.Size.W/2, addFolderItem.Rect.Size.H/2)))
	spaceProbe.Frame()
	mainProbe.Frame()

	if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("Add folder state = (open=%v, owner=%q), want (true, sp-lab)",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddOwner))
	}
	if _, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Add SSH host…")); !ok {
		t.Fatalf("space window did not display Add folder dialog:\n%s", spaceProbe.Semantics().String())
	}
	if _, ok := mainProbe.Semantics().Find(ggui.RoleButton, T("Add SSH host…")); ok {
		t.Fatalf("main window must not display space window's Add folder dialog:\n%s", mainProbe.Semantics().String())
	}

	// Open Add SSH host… from the space window's Add folder dialog.
	addSSHBtn, _ := spaceProbe.Semantics().Find(ggui.RoleButton, T("Add SSH host…"))
	spaceProbe.Click(addSSHBtn.Rect.Origin.Add(ggui.Pt(addSSHBtn.Rect.Size.W/2, addSSHBtn.Rect.Size.H/2)))
	spaceProbe.Frame()
	mainProbe.Frame()

	if !signal.Peek(m.settings.SSH.Open) || signal.Peek(m.settings.SSH.Owner) != "sp-lab" {
		t.Fatalf("SSH dialog state = (open=%v, owner=%q), want (true, sp-lab)",
			signal.Peek(m.settings.SSH.Open), signal.Peek(m.settings.SSH.Owner))
	}
	if _, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Add host")); !ok {
		t.Fatalf("space window did not display SSH host dialog:\n%s", spaceProbe.Semantics().String())
	}
	if _, ok := mainProbe.Semantics().Find(ggui.RoleButton, T("Add host")); ok {
		t.Fatalf("main window must not display space window's SSH host dialog:\n%s", mainProbe.Semantics().String())
	}

	// Save the SSH host; Add folder dialog returns inside the space window.
	signal.Set(m.settings.SSH.Name, "GPU Box")
	signal.Set(m.settings.SSH.Host, "gpu.local")
	signal.Set(m.settings.SSH.DefaultDir, "/srv/ml")
	m.submitSSHHost()
	m.persist.sync()
	spaceProbe.Frame()
	mainProbe.Frame()

	if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("after saving SSH host: addOpen=%v addOwner=%q, want (true, sp-lab)",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddOwner))
	}
	wantNode := signal.Peek(m.settings.SSHHosts)[0].NodeID()

	// Bring the SSH host online so Browse… opens the remote folder picker in the space window.
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		self,
		{
			Id: wantNode, Name: "GPU Box", Source: "ssh",
			TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.Revision,
			Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
		},
	})
	spaceProbe.Frame()
	browseBtn, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Browse…"))
	if !ok || browseBtn.Disabled {
		t.Fatalf("expected enabled Browse… in space window, ok=%v disabled=%v", ok, browseBtn.Disabled)
	}
	spaceProbe.Click(browseBtn.Rect.Origin.Add(ggui.Pt(browseBtn.Rect.Size.W/2, browseBtn.Rect.Size.H/2)))
	if !spaceProbe.WaitFor(func() bool { return signal.Peek(m.Pick.On) }, 5*time.Second) {
		t.Fatal("timed out waiting for remote folder picker in space window")
	}
	spaceProbe.Frame()
	mainProbe.Frame()

	if signal.Peek(m.Pick.Owner) != "sp-lab" {
		t.Fatalf("Pick.Owner = %q, want sp-lab", signal.Peek(m.Pick.Owner))
	}
	if _, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Choose")); !ok {
		t.Fatalf("space window did not display folder picker dialog:\n%s", spaceProbe.Semantics().String())
	}
	if _, ok := mainProbe.Semantics().Find(ggui.RoleButton, T("Choose")); ok {
		t.Fatalf("main window must not display space window's folder picker dialog:\n%s", mainProbe.Semantics().String())
	}

	// Cancel folder picker -> returns to Add folder inside the space window.
	m.closePicker("")
	spaceProbe.Frame()
	if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("after closing picker: addOpen=%v addOwner=%q, want (true, sp-lab)",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddOwner))
	}

	// Submit Add folder: places project in sp-lab, scopes sw.scope, and leaves main window untouched.
	m.submitAddFolder()
	spaceProbe.Frame()
	mainProbe.Frame()

	wantSection := dirKey(wantNode, "/srv/ml")
	if got := signal.Peek(sw.scope); got != (scopeKey{Section: wantSection}) {
		t.Fatalf("space window scope = %+v, want Section=%q", got, wantSection)
	}
	if got := signal.Peek(m.chrome.Scope); got.Space != "sp-work" || got.scopeKey != workScope {
		t.Fatalf("main window scope mutated to %+v, want (sp-work, %+v)", got, workScope)
	}
	if got := m.layout.peekActiveTab(); got != "s-work" {
		t.Fatalf("main window selected tab mutated to %q, want s-work", got)
	}

	// Adding a folder already owned by a defined project also updates sw.scope without touching main window.
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Projects = append(l.Projects, project{
			ID: "proj-gpu", Name: "GPU Proj",
			Roots: []projectRoot{{Locations: []fileRoot{{Node: wantNode, Path: "/srv/ml"}}}},
		})
		return l
	})
	m.keepProjectFolder(wantNode, "/srv/ml", "sp-lab")
	if got := signal.Peek(sw.scope); got != (scopeKey{Section: "proj-gpu"}) {
		t.Fatalf("space window scope for existing project def = %+v, want proj-gpu", got)
	}
	if got := signal.Peek(m.chrome.Scope); got.Space != "sp-work" || got.scopeKey != workScope {
		t.Fatalf("main window scope mutated on existing project def to %+v", got)
	}

	// Closing the space window while Add folder is open closes the dialog cleanly.
	m.openAddProjectFolder("sp-lab")
	if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatal("expected Add folder open in sp-lab")
	}
	m.closeSpaceWindow("sp-lab")
	if signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "" {
		t.Fatalf("closing space window left dialog state open=%v owner=%q",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddOwner))
	}
}

// TestSubmitAddFolderAsyncResolveHomeRaceAndCanTransfer verifies generation
// guarding, busy/disable state, error clearing, captured submit state across
// cancel/reopen races, and canTransfer gating on older remote daemons.
func TestSubmitAddFolderAsyncResolveHomeRaceAndCanTransfer(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	newTestModel := func(t *testing.T, remoteRev int64, fd *fakeListDirDaemon) (*model, *ggui.Probe) {
		t.Helper()
		m := newModel(config.Default(), "")
		if fd != nil {
			m.link.setDaemon(fd.sock)
			m.link.setLinked(true)
			t.Cleanup(func() { m.link.hangUp() })
		}
		self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision}
		remote := &protocol.Node{
			Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh",
			TrustsUs: true, Link: protocol.LinkUp, Revision: remoteRev,
			Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
		}
		signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
		signal.Set(m.sessions.Nodes, []*protocol.Node{self, remote})
		signal.Set(m.settings.SSHHosts, []config.SSHHost{{ID: "gpu1", Name: "GPU Box", Host: "gpu.local"}})
		signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-1", Name: "Work"}, {ID: "sp-2", Name: "Lab"}}})
		p := ggui.ProbeBuilder(func() ggui.Widget { return addFolderDialog(m) }, ggui.Sz(800, 600))
		t.Cleanup(p.Close)
		m.post = p.Post
		p.Frame()
		return m, p
	}

	t.Run("cancel while resolveHome in flight discards completion", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		done := make(chan struct{}, 1)
		fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
			started <- struct{}{}
			<-release
			return &protocol.Dir{Path: "/home/ubuntu/work"}, nil
		})
		m, p := newTestModel(t, protocol.Revision, fd)
		origPost := p.Post
		m.post = func(fn func()) {
			origPost(func() {
				fn()
				select {
				case done <- struct{}{}:
				default:
				}
			})
		}

		m.openAddProjectFolder("sp-2")
		signal.Set(m.Proj.AddNode, "ssh:gpu1")
		signal.Set(m.Proj.AddPath, "~/work")
		signal.Set(m.Proj.AddErr, "stale error")
		p.Frame()

		m.submitAddFolder()
		if got := signal.Peek(m.Proj.AddErr); got != "" {
			t.Fatalf("submitAddFolder did not clear stale AddErr: %q", got)
		}
		if !signal.Peek(m.Proj.AddBusy) {
			t.Fatal("expected AddBusy=true while resolveHome is in flight")
		}
		p.Frame()
		if btn, ok := p.Semantics().Find(ggui.RoleButton, T("Add folder")); !ok || !btn.Disabled {
			t.Fatalf("submit button should be disabled while busy, ok=%v disabled=%v", ok, btn.Disabled)
		}
		if btn, ok := p.Semantics().Find(ggui.RoleButton, T("Cancel")); !ok || btn.Disabled {
			t.Fatalf("Cancel button should stay enabled while busy, ok=%v disabled=%v", ok, btn.Disabled)
		}

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListDir request")
		}

		// Cancel while resolveHome is in flight.
		m.cancelAddFolder()
		if signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddBusy) {
			t.Fatalf("after cancel: open=%v busy=%v, want false, false",
				signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddBusy))
		}

		close(release)
		if !p.WaitFor(func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, 5*time.Second) {
			t.Fatal("timed out waiting for cancelled resolveHome callback delivery")
		}

		if got := signal.Peek(m.Prefs).Projects; len(got) != 0 {
			t.Fatalf("cancelled resolveHome still added folder: %+v", got)
		}
		if got := signal.Peek(m.Proj.AddErr); got != "" {
			t.Fatalf("cancelled resolveHome set AddErr=%q", got)
		}
	})

	t.Run("reopen in other mode while resolveHome in flight discards stale result", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		done := make(chan struct{}, 1)
		fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
			started <- struct{}{}
			<-release
			return &protocol.Dir{Path: "/home/ubuntu/stale"}, nil
		})
		m, p := newTestModel(t, protocol.Revision, fd)
		origPost := p.Post
		m.post = func(fn func()) {
			origPost(func() {
				fn()
				select {
				case done <- struct{}{}:
				default:
				}
			})
		}

		// Submit standalone folder on ssh:gpu1 in sp-2.
		m.openAddProjectFolder("sp-2")
		signal.Set(m.Proj.AddNode, "ssh:gpu1")
		signal.Set(m.Proj.AddPath, "stale")
		m.submitAddFolder()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListDir request")
		}

		// Before RPC completes, reopen in project-folder mode for another project.
		existing := sessionGroup{
			Key: "local-mac\x00/work/other", NodeID: "local-mac", Project: "/work/other",
			Roots: []fileRoot{{Node: "local-mac", Path: "/work/other"}},
		}
		m.askAddFolder(existing)

		close(release)
		if !p.WaitFor(func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, 5*time.Second) {
			t.Fatal("timed out waiting for stale resolveHome callback delivery")
		}

		if got := signal.Peek(m.Prefs).Projects; len(got) != 0 {
			t.Fatalf("stale resolveHome mutated Prefs.Projects: %+v", got)
		}
		if got := signal.Peek(m.Spaces).Projects; len(got) != 0 {
			t.Fatalf("stale resolveHome attached folder to reopened project: %+v", got)
		}
		if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddStandalone) {
			t.Fatalf("reopened dialog state corrupted: open=%v standalone=%v",
				signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddStandalone))
		}
	})

	t.Run("relative path resolves and clears busy on success", func(t *testing.T) {
		fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
			return &protocol.Dir{Path: "/home/ubuntu/sub/dir/"}, nil
		})
		m, p := newTestModel(t, protocol.Revision, fd)

		m.openAddProjectFolder("sp-2")
		signal.Set(m.Proj.AddNode, "ssh:gpu1")
		signal.Set(m.Proj.AddPath, "sub/dir/")
		m.submitAddFolder()

		if !p.WaitFor(func() bool { return !signal.Peek(m.Proj.AddOpen) }, 5*time.Second) {
			t.Fatal("timed out waiting for resolved folder added")
		}
		if req := fd.lastRequest(); req == nil || req.GetPath() != "~/sub/dir" {
			t.Fatalf("ListDir request = %+v, want path ~/sub/dir", req)
		}
		if signal.Peek(m.Proj.AddBusy) {
			t.Fatal("AddBusy remained true after resolveHome succeeded")
		}
		projects := signal.Peek(m.Prefs).Projects
		if len(projects) != 1 || projects[0].Node != "ssh:gpu1" || projects[0].Path != "/home/ubuntu/sub/dir" {
			t.Fatalf("Prefs.Projects = %+v, want [{ssh:gpu1 /home/ubuntu/sub/dir}]", projects)
		}
	})

	t.Run("canTransfer rejects older remote daemon before resolveHome", func(t *testing.T) {
		fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
			return &protocol.Dir{Path: "/should/not/run"}, nil
		})
		m, _ := newTestModel(t, protocol.RevisionTransfers-1, fd)

		m.openAddProjectFolder("sp-2")
		signal.Set(m.Proj.AddNode, "ssh:gpu1")
		signal.Set(m.Proj.AddPath, "~/work")
		m.submitAddFolder()

		if signal.Peek(m.Proj.AddBusy) {
			t.Fatal("AddBusy should remain false when canTransfer fails")
		}
		if !signal.Peek(m.Proj.AddOpen) {
			t.Fatal("Add folder dialog should remain open when canTransfer fails")
		}
		if got := signal.Peek(m.Proj.AddErr); got != nodeErr(errOlder) {
			t.Fatalf("AddErr = %q, want %q", got, nodeErr(errOlder))
		}
		if fd.requestCount() != 0 {
			t.Fatalf("expected 0 ListDir calls for older daemon, got %d", fd.requestCount())
		}
	})
}

// TestTrimFolderPathAndWindowsDriveRoots verifies POSIX root and Windows drive
// roots (C:\, C:/) survive trailing-slash trimming and submit cleanly without
// being mangled into drive-relative "C:".
func TestTrimFolderPathAndWindowsDriveRoots(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"/", "/"},
		{"///", "/"},
		{`\`, ""},
		{`\\\`, ""},
		{`/\`, ""},
		{"/srv/ml/", "/srv/ml"},
		{`C:\`, `C:\`},
		{"C:/", "C:/"},
		{`C:\\\`, `C:\`},
		{"C:///", "C:/"},
		{`d:\`, `d:\`},
		{`C:\work\`, `C:\work`},
		{"C:/work/", "C:/work"},
		{"C:", "C:"},
		{"  ~/projects/  ", "~/projects"},
	}
	for _, tc := range cases {
		if got := trimFolderPath(tc.in); got != tc.want {
			t.Errorf("trimFolderPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	m := newModel(config.Default(), "")
	m.post = func(func()) { t.Fatal("Windows drive root should not trigger remote resolveHome") }
	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self"}
	winNode := &protocol.Node{Id: "ssh:win1", Name: "WinBox", Source: "ssh", TrustsUs: true, Link: protocol.LinkUp}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, winNode})
	signal.Set(m.settings.SSHHosts, []config.SSHHost{{ID: "win1", Name: "WinBox", Host: "win.local"}})

	for _, driveRoot := range []string{`C:\`, "C:/"} {
		m.openAddProjectFolder("")
		signal.Set(m.Proj.AddNode, "ssh:win1")
		signal.Set(m.Proj.AddPath, driveRoot)
		m.submitAddFolder()
		if signal.Peek(m.Proj.AddOpen) {
			t.Fatalf("submitAddFolder(%q) stayed open with err=%q", driveRoot, signal.Peek(m.Proj.AddErr))
		}
	}
	got := signal.Peek(m.Prefs).Projects
	if len(got) != 2 || got[0].Path != `C:\` || got[1].Path != "C:/" {
		t.Fatalf("Prefs.Projects = %+v, want C:\\ and C:/", got)
	}

	// Drive-relative "C:" and bare "\" are rejected on local node.
	for _, bad := range []string{"C:", `\`} {
		m.openAddProjectFolder("")
		signal.Set(m.Proj.AddNode, "local-mac")
		signal.Set(m.Proj.AddPath, bad)
		m.submitAddFolder()
		if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddErr) == "" {
			t.Fatalf("expected %q to be rejected, open=%v err=%q",
				bad, signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddErr))
		}
	}
}

// TestAddFolderNodeSelectRefreshesLabelsAndFallsBackOnDelete verifies that
// status transitions (disconnected -> connecting -> connected -> offline),
// SSH host renames, and host deletion immediately refresh the Node Select
// trigger & popup labels, fall back to self on delete, and disable Browse…
// while disconnected/connecting/offline.
func TestAddFolderNodeSelectRefreshesLabelsAndFallsBackOnDelete(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	m := newModel(cfg, "")
	m.post = func(func()) {}
	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self"}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.settings.SSHHosts, []config.SSHHost{
		{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", DefaultDir: "/srv/ml", Disabled: true},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget { return addFolderDialog(m) }, ggui.Sz(800, 600))
	defer p.Close()

	m.openAddProjectFolder("")
	signal.Set(m.Proj.AddNode, "ssh:gpu1")
	p.Frame()

	assertSelectAndBrowse := func(step, wantLabel string, wantBrowseDisabled bool) {
		t.Helper()
		p.Frame()
		sel, ok := p.Semantics().Find(ggui.RoleSelect, T("Node"))
		if !ok {
			t.Fatalf("%s: missing Node Select:\n%s", step, p.Semantics().String())
		}
		if sel.Value != wantLabel {
			t.Fatalf("%s: Node Select value = %q, want %q", step, sel.Value, wantLabel)
		}
		browse, ok := p.Semantics().Find(ggui.RoleButton, T("Browse…"))
		if !ok {
			t.Fatalf("%s: missing Browse… button:\n%s", step, p.Semantics().String())
		}
		if browse.Disabled != wantBrowseDisabled {
			t.Fatalf("%s: Browse… disabled = %v, want %v", step, browse.Disabled, wantBrowseDisabled)
		}
		// Open the Select popup and verify the dropdown option itself refreshed.
		p.Click(sel.Rect.Origin.Add(ggui.Pt(sel.Rect.Size.W/2, sel.Rect.Size.H/2)))
		p.Settle(time.Second)
		if _, ok := p.Semantics().Find(ggui.RoleOption, wantLabel); !ok {
			t.Fatalf("%s: dropdown popup missing refreshed option %q:\n%s", step, wantLabel, p.Semantics().String())
		}
		p.Type(ggui.Mods{}, ggui.KeyEscape)
		p.Frame()
	}

	// 1. Disconnected SSH host: label shows disconnected, Browse… is disabled.
	assertSelectAndBrowse("disconnected", "GPU Box (SSH · disconnected)", true)

	// 2. Inline Connect -> host re-enabled and linking: label refreshes, Browse… still disabled.
	m.setSSHHostDisabled("gpu1", false)
	m.persist.sync()
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh", Link: protocol.LinkLinking},
	})
	assertSelectAndBrowse("connecting", "GPU Box (SSH · connecting…)", true)

	// 3. Connected -> label drops status suffix, Browse… becomes enabled.
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh", TrustsUs: true, Link: protocol.LinkUp},
	})
	assertSelectAndBrowse("connected", "GPU Box (SSH)", false)

	// 4. Edit SSH host rename (even before m.Nodes polls the new name) -> dropdown updates immediately.
	signal.Set(m.settings.SSHHosts, []config.SSHHost{
		{ID: "gpu1", Name: "H100 Cluster", Host: "gpu.local", DefaultDir: "/srv/ml"},
	})
	assertSelectAndBrowse("renamed", "H100 Cluster (SSH)", false)

	// 5. Offline -> label shows offline, Browse… disabled again.
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "H100 Cluster", Source: "ssh", Link: protocol.LinkDown},
	})
	assertSelectAndBrowse("offline", "H100 Cluster (SSH · offline)", true)

	// 6. Delete SSH host -> falls back to self and removes deleted host from options.
	signal.Set(m.settings.SSHHosts, nil)
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	p.Settle(time.Second)

	if got := signal.Peek(m.Proj.AddNode); got != "local-mac" {
		t.Fatalf("after deleting SSH host: AddNode = %q, want local-mac", got)
	}
	sel, ok := p.Semantics().Find(ggui.RoleSelect, T("Node"))
	if !ok || sel.Value != "Mac" {
		t.Fatalf("after deleting SSH host: Node Select = (ok=%v, value=%q), want Mac", ok, sel.Value)
	}
	p.Click(sel.Rect.Origin.Add(ggui.Pt(sel.Rect.Size.W/2, sel.Rect.Size.H/2)))
	p.Settle(time.Second)
	if _, ok := p.Semantics().Find(ggui.RoleOption, "H100 Cluster (SSH · offline)"); ok {
		t.Fatalf("deleted SSH host remained selectable in dropdown:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleOption, "ssh:gpu1"); ok {
		t.Fatalf("deleted SSH host ID remained selectable in dropdown:\n%s", p.Semantics().String())
	}
}

// TestPickFolderCrossWindowPreemption verifies that:
//  1. A failing canTransfer check in Window B leaves Window A's active folder
//     picker (Owner, On, and done/restore callbacks) completely untouched.
//  2. Starting a new remote folder pick in Window B hides Window A's picker
//     immediately before switching Owner (preventing stale picker flashes),
//     and keeps it hidden if resolveHome fails.
func TestPickFolderCrossWindowPreemption(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	var (
		mu      sync.Mutex
		blockCh chan struct{}
		failReq bool
	)
	fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
		mu.Lock()
		ch := blockCh
		shouldFail := failReq
		mu.Unlock()
		if ch != nil {
			<-ch
		}
		if shouldFail {
			return nil, &protocol.CodedError{Code: "unavailable", Message: "remote list failed"}
		}
		path := req.GetPath()
		if path == "~" {
			path = "/home/ubuntu"
		}
		return &protocol.Dir{Path: path}, nil
	})

	m := newModel(config.Default(), "")
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision}
	nodeA := &protocol.Node{
		Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh",
		TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.Revision,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
	}
	nodeOld := &protocol.Node{
		Id: "ssh:old", Name: "Old Box", Source: "ssh",
		TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.RevisionTransfers - 1,
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, nodeA, nodeOld})

	p := ggui.ProbeBuilder(func() ggui.Widget { return folderPickerDialogFor(m, "sp-lab") }, ggui.Sz(800, 600))
	defer p.Close()
	m.post = p.Post

	// Window A opens the remote folder picker.
	var (
		restoredA int
		pickedA   string
	)
	m.pickFolderOver("sp-lab", nil, func() { restoredA++ }, "ssh:gpu1", "", func(why string) {
		t.Errorf("unexpected window A fail: %s", why)
	}, func(dir string) {
		pickedA = dir
	})
	if !p.WaitFor(func() bool {
		return signal.Peek(m.Pick.On) && signal.Peek(m.Pick.Owner) == "sp-lab"
	}, 5*time.Second) {
		t.Fatal("timed out waiting for window A picker opens")
	}

	// 1. Window B attempts to open for an older daemon: canTransfer fails
	// without disturbing Window A's open picker or its done callback.
	var (
		failedB string
		hidB    bool
	)
	m.pickFolderOver("", func() { hidB = true }, func() {
		t.Error("window B restore should not run on immediate canTransfer failure")
	}, "ssh:old", "", func(why string) {
		failedB = why
	}, func(string) {
		t.Error("window B done should not run on canTransfer failure")
	})
	if failedB == "" {
		t.Fatal("expected canTransfer error for window B")
	}
	if hidB {
		t.Fatal("window B hide must not run when canTransfer fails")
	}
	if !signal.Peek(m.Pick.On) || signal.Peek(m.Pick.Owner) != "sp-lab" {
		t.Fatalf("window A picker disturbed: On=%v Owner=%q, want (true, sp-lab)",
			signal.Peek(m.Pick.On), signal.Peek(m.Pick.Owner))
	}

	// Closing Window A's picker still fires Window A's done and restore callbacks.
	m.closePicker("/srv/ml")
	if pickedA != "/srv/ml" || restoredA != 1 {
		t.Fatalf("after closing window A picker: pickedA=%q restoredA=%d, want (/srv/ml, 1)", pickedA, restoredA)
	}

	// Re-open Window A's picker for part 2.
	m.pickFolderOver("sp-lab", nil, func() { restoredA++ }, "ssh:gpu1", "", func(why string) {
		t.Errorf("unexpected window A fail on reopen: %s", why)
	}, func(string) {})
	if !p.WaitFor(func() bool {
		return signal.Peek(m.Pick.On) && signal.Peek(m.Pick.Owner) == "sp-lab"
	}, 5*time.Second) {
		t.Fatal("timed out waiting for window A picker reopens")
	}

	// 2. Window B preempts with a reachable node whose resolveHome blocks and
	// then fails: Pick.On must become false immediately before Owner changes
	// so Window B never flashes Window A's picker, and stay false on abort.
	ch := make(chan struct{})
	mu.Lock()
	blockCh = ch
	failReq = true
	mu.Unlock()

	var (
		failedB2  string
		restoredB int
	)
	m.pickFolderOver("", nil, func() { restoredB++ }, "ssh:gpu1", "", func(why string) {
		failedB2 = why
	}, func(string) {
		t.Error("window B done should not run on resolveHome error")
	})

	if signal.Peek(m.Pick.On) {
		t.Fatal("Pick.On must be cleared before switching Owner for a new pick")
	}
	if signal.Peek(m.Pick.Owner) != "" {
		t.Fatalf("Pick.Owner = %q, want main window \"\"", signal.Peek(m.Pick.Owner))
	}
	close(ch)

	if !p.WaitFor(func() bool { return failedB2 != "" }, 5*time.Second) {
		t.Fatal("timed out waiting for window B resolveHome failure")
	}
	if signal.Peek(m.Pick.On) {
		t.Fatal("Pick.On must stay false after resolveHome abort")
	}
	if restoredB != 1 {
		t.Fatalf("restoredB = %d, want 1", restoredB)
	}
	if restoredA != 1 {
		t.Fatalf("window A restore should not have fired again on preemption: got %d, want 1", restoredA)
	}
}

// TestAddFolderCrossWindowNestedModalIsolation verifies that if Space window A
// opens Add folder and then a nested modal (Add SSH host, Edit SSH host, or
// remote Browse…), and main window B subsequently opens (or cancels) Add folder,
// saving or closing Space window A's nested modal never mutates or reopens
// main window B's Add folder dialog.
func TestAddFolderCrossWindowNestedModalIsolation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
		path := req.GetPath()
		if path == "~" {
			path = "/home/ubuntu"
		}
		return &protocol.Dir{Path: path}, nil
	})

	m := newModel(cfg, "")
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision}
	gpuNode := &protocol.Node{
		Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh",
		TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.Revision,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, gpuNode})
	signal.Set(m.settings.SSHHosts, []config.SSHHost{
		{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", DefaultDir: "/srv/ml"},
	})
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-lab", Name: "Lab"}}})
	sw := m.openSpaceWindow("sp-lab")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1000, 640))
	defer mainProbe.Close()
	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowView(m, sw) }, ggui.Sz(1000, 640))
	defer spaceProbe.Close()
	m.post = spaceProbe.Post
	mainProbe.Frame()
	spaceProbe.Frame()

	// Case 1: Space window opens Add folder -> Add SSH host…; main window opens
	// Add folder before Space window saves the SSH host.
	m.openAddProjectFolder("sp-lab")
	spaceProbe.Frame()
	addSSHBtn, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Add SSH host…"))
	if !ok {
		t.Fatalf("missing Add SSH host… in space window:\n%s", spaceProbe.Semantics().String())
	}
	spaceProbe.Click(addSSHBtn.Rect.Origin.Add(ggui.Pt(addSSHBtn.Rect.Size.W/2, addSSHBtn.Rect.Size.H/2)))
	spaceProbe.Frame()
	if !signal.Peek(m.settings.SSH.Open) || signal.Peek(m.settings.SSH.Owner) != "sp-lab" {
		t.Fatalf("expected Add SSH host in sp-lab, open=%v owner=%q", signal.Peek(m.settings.SSH.Open), signal.Peek(m.settings.SSH.Owner))
	}

	// Main window preempts Add folder.
	m.openAddProjectFolder("")
	signal.Set(m.Proj.AddNode, "local-mac")
	signal.Set(m.Proj.AddPath, "/local/work")
	mainProbe.Frame()

	// Space window saves a new SSH host; main window's Add folder must stay untouched.
	signal.Set(m.settings.SSH.Name, "New Box")
	signal.Set(m.settings.SSH.Host, "new.local")
	signal.Set(m.settings.SSH.DefaultDir, "/srv/new")
	m.submitSSHHost()
	m.persist.sync()
	spaceProbe.Frame()
	mainProbe.Frame()

	if len(signal.Peek(m.settings.SSHHosts)) != 2 {
		t.Fatalf("expected new SSH host to be saved, got %d hosts", len(signal.Peek(m.settings.SSHHosts)))
	}
	if !signal.Peek(m.Proj.AddOpen) || signal.Peek(m.Proj.AddOwner) != "" ||
		signal.Peek(m.Proj.AddNode) != "local-mac" || signal.Peek(m.Proj.AddPath) != "/local/work" {
		t.Fatalf("main window Add folder mutated by stale space SSH save: open=%v owner=%q node=%q path=%q",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddOwner), signal.Peek(m.Proj.AddNode), signal.Peek(m.Proj.AddPath))
	}

	// Case 2: Space window opens Add folder -> Edit SSH host; main window opens
	// and then cancels Add folder; closing Space window's Edit SSH host must NOT
	// pop Add folder back open in the main window.
	m.openAddProjectFolder("sp-lab")
	signal.Set(m.Proj.AddNode, "ssh:gpu1")
	spaceProbe.Frame()
	editSSHBtn, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Edit SSH host"))
	if !ok {
		t.Fatalf("missing Edit SSH host in space window:\n%s", spaceProbe.Semantics().String())
	}
	spaceProbe.Click(editSSHBtn.Rect.Origin.Add(ggui.Pt(editSSHBtn.Rect.Size.W/2, editSSHBtn.Rect.Size.H/2)))
	spaceProbe.Frame()

	m.openAddProjectFolder("")
	m.cancelAddFolder()
	mainProbe.Frame()
	spaceProbe.Frame()

	signal.Set(m.settings.SSH.Open, false)
	spaceProbe.Frame()
	mainProbe.Frame()
	if signal.Peek(m.Proj.AddOpen) {
		t.Fatal("closing stale space Edit SSH host reopened main window's cancelled Add folder dialog")
	}

	// Case 3: Space window opens Add folder -> Browse…; main window opens and
	// cancels Add folder; choosing a folder in Space window's picker must neither
	// mutate AddPath nor reopen Add folder.
	m.openAddProjectFolder("sp-lab")
	signal.Set(m.Proj.AddNode, "ssh:gpu1")
	spaceProbe.Frame()
	browseBtn, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Browse…"))
	if !ok || browseBtn.Disabled {
		t.Fatalf("expected enabled Browse… in space window, ok=%v disabled=%v", ok, browseBtn.Disabled)
	}
	spaceProbe.Click(browseBtn.Rect.Origin.Add(ggui.Pt(browseBtn.Rect.Size.W/2, browseBtn.Rect.Size.H/2)))
	if !spaceProbe.WaitFor(func() bool {
		return signal.Peek(m.Pick.On) && signal.Peek(m.Pick.Owner) == "sp-lab"
	}, 5*time.Second) {
		t.Fatal("timed out waiting for space window remote picker opens")
	}

	m.openAddProjectFolder("")
	signal.Set(m.Proj.AddPath, "/local/keep")
	m.cancelAddFolder()
	mainProbe.Frame()

	m.closePicker("/srv/from-space")
	spaceProbe.Frame()
	mainProbe.Frame()

	if signal.Peek(m.Proj.AddOpen) {
		t.Fatal("closing stale space folder picker reopened main window's cancelled Add folder dialog")
	}
	if signal.Peek(m.Proj.AddPath) != "/local/keep" {
		t.Fatalf("AddPath = %q, want /local/keep (stale space picker must not overwrite)", signal.Peek(m.Proj.AddPath))
	}
}

// TestAddFolderNodeListIsNotCovered verifies that every node of the open Node
// list can be clicked at any interface scale: no scroll arrow stands over a
// list that fits.
func TestAddFolderNodeListIsNotCovered(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	all := []*protocol.Node{
		{Id: "local-mac", Name: "Mac", Source: "self", Revision: protocol.Revision},
		{Id: "studio", Name: "Studio", TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.Revision},
		{Id: "box", Name: "Box", TrustsUs: true, Link: protocol.LinkUp, Revision: protocol.Revision},
	}
	for count := 1; count <= len(all); count++ {
		for percent := minUIScale; percent <= maxUIScale; percent += 5 {
			t.Run(fmt.Sprintf("%d nodes at %d%%", count, percent), func(t *testing.T) {
				nodes, last := all[:count], all[count-1].GetId()
				m := newModel(config.Default(), "")
				scale := prefs{UIScale: percent}.uiScaleFactor()
				signal.Set(m.appearance, windowAppearance{theme: skin.ThemeScaled(skin.Light, scale), scale: scale})
				signal.Set(m.sessions.Conn, connState{OK: true, Self: all[0]})
				signal.Set(m.sessions.Nodes, nodes)
				p := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(addFolderDialog(m)) }, ggui.Sz(1000, 900))
				defer p.Close()
				m.post = p.Post
				m.openAddProjectFolder("")
				p.Settle(time.Second)

				field, ok := p.FindRole(ggui.RoleSelect, T("Node"))
				if !ok {
					t.Fatalf("no Node field:\n%s", p.Semantics())
				}
				p.Click(field.Rect.Center())
				p.Settle(time.Second)
				options := p.FindAll(ggui.RoleOption)
				if len(options) != count {
					t.Fatalf("%d options, want %d:\n%s", len(options), count, p.Semantics())
				}
				p.Click(options[count-1].Rect.Center())
				p.Settle(time.Second)
				if left := p.FindAll(ggui.RoleOption); len(left) != 0 {
					t.Fatal("the last node is covered: clicking it left the list open")
				}
				if got := signal.Peek(m.Proj.AddNode); got != last {
					t.Fatalf("AddNode = %q, want %q", got, last)
				}
			})
		}
	}
}

// TestFolderPickerListVirtualizesLargeDirectory verifies that pickerList uses
// ui.Tree's virtualized viewport instead of laying out every directory entry
// eagerly inside an unbounded Scroll.
func TestFolderPickerListVirtualizesLargeDirectory(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	cfg := config.Default()
	m := newModel(cfg, "")
	t.Cleanup(m.shutdown)

	const total = 400
	entries := make([]*protocol.DirEntry, total)
	for i := range total {
		entries[i] = &protocol.DirEntry{Name: fmt.Sprintf("dir-%04d", i), Dir: true}
	}
	const nodeID = "n1"
	const dirPath = "/srv/many"
	signal.Update(m.files.Dirs, func(d map[string]dirListing) map[string]dirListing {
		out := make(map[string]dirListing, len(d)+1)
		for k, v := range d {
			out[k] = v
		}
		out[dirKey(nodeID, dirPath)] = dirListing{Entries: entries}
		return out
	})
	m.Pick.Node = nodeID
	m.Pick.Home = dirPath
	m.Pick.reset(dirPath)
	signal.Set(m.Pick.On, true)

	p := ggui.ProbeBuilder(func() ggui.Widget { return folderPickerDialog(m) }, ggui.Sz(840, 600))
	defer p.Close()
	p.Frame()

	// Visible top entry must be mounted and selectable, while deep offscreen
	// entries must not be materialized into the widget/semantics tree.
	firstRow, ok := p.Semantics().Find(ggui.RoleTreeItem, "dir-0000")
	if !ok {
		t.Fatalf("expected dir-0000 to be visible in picker tree:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleTreeItem, "dir-0399"); ok {
		t.Fatal("dir-0399 should be virtualized offscreen, not eagerly laid out")
	}

	p.Click(firstRow.Rect.Origin.Add(ggui.Pt(firstRow.Rect.Size.W/2, firstRow.Rect.Size.H/2)))
	p.Frame()
	if got, want := signal.Peek(m.Pick.Sel), dirKey(nodeID, dirPath+"/dir-0000"); got != want {
		t.Fatalf("Pick.Sel = %q, want %q", got, want)
	}
}
