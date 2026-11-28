package gui

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/sshremote"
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
	m.Conn.Set(connState{OK: true, Self: self})
	m.Nodes.Set([]*protocol.Node{self})
	m.Spaces.Set(spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work"},
			{ID: "sp-lab", Name: "Lab"},
		},
	})
	m.Sessions.Set([]*protocol.SessionInfo{
		{Id: "s-work", NodeId: "local-mac", Agent: "claude", Project: "/work/app", State: protocol.StateRunning},
	})
	m.Prefs.Update(func(p prefs) prefs { p.ShownSpace = "sp-work"; return p })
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
	spaceProbe.Frame()
	spaceProbe.Frame()

	addFolderItem, ok := spaceProbe.Semantics().Find(ggui.RoleMenuItem, T("Add folder…"))
	if !ok {
		t.Fatalf("space window missing Add folder… menu item:\n%s", spaceProbe.Semantics().String())
	}
	spaceProbe.Click(addFolderItem.Rect.Origin.Add(ggui.Pt(addFolderItem.Rect.Size.W/2, addFolderItem.Rect.Size.H/2)))
	spaceProbe.Frame()
	mainProbe.Frame()

	if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("Add folder state = (open=%v, owner=%q), want (true, sp-lab)",
			ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddOwner))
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

	if !ggui.Peek(m.SSH.Open) || ggui.Peek(m.SSH.Owner) != "sp-lab" {
		t.Fatalf("SSH dialog state = (open=%v, owner=%q), want (true, sp-lab)",
			ggui.Peek(m.SSH.Open), ggui.Peek(m.SSH.Owner))
	}
	if _, ok := spaceProbe.Semantics().Find(ggui.RoleButton, T("Add host")); !ok {
		t.Fatalf("space window did not display SSH host dialog:\n%s", spaceProbe.Semantics().String())
	}
	if _, ok := mainProbe.Semantics().Find(ggui.RoleButton, T("Add host")); ok {
		t.Fatalf("main window must not display space window's SSH host dialog:\n%s", mainProbe.Semantics().String())
	}

	// Save the SSH host; Add folder dialog returns inside the space window.
	m.SSH.Name.Set("GPU Box")
	m.SSH.Host.Set("gpu.local")
	m.SSH.DefaultDir.Set("/srv/ml")
	m.submitSSHHost()
	spaceProbe.Frame()
	mainProbe.Frame()

	if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("after saving SSH host: addOpen=%v addOwner=%q, want (true, sp-lab)",
			ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddOwner))
	}
	wantNode := ggui.Peek(m.SSHHosts)[0].NodeID()

	// Bring the SSH host online so Browse… opens the remote folder picker in the space window.
	m.Nodes.Set([]*protocol.Node{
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
	probeUntil(t, spaceProbe, "remote folder picker in space window", func() bool {
		return ggui.Peek(m.Pick.On)
	})
	spaceProbe.Frame()
	mainProbe.Frame()

	if ggui.Peek(m.Pick.Owner) != "sp-lab" {
		t.Fatalf("Pick.Owner = %q, want sp-lab", ggui.Peek(m.Pick.Owner))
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
	if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatalf("after closing picker: addOpen=%v addOwner=%q, want (true, sp-lab)",
			ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddOwner))
	}

	// Submit Add folder: places project in sp-lab, scopes sw.scope, and leaves main window untouched.
	m.submitAddFolder()
	spaceProbe.Frame()
	mainProbe.Frame()

	wantSection := dirKey(wantNode, "/srv/ml")
	if got := ggui.Peek(sw.scope); got != (scopeKey{Section: wantSection}) {
		t.Fatalf("space window scope = %+v, want Section=%q", got, wantSection)
	}
	if got := ggui.Peek(m.Scope); got.Space != "sp-work" || got.scopeKey != workScope {
		t.Fatalf("main window scope mutated to %+v, want (sp-work, %+v)", got, workScope)
	}
	if got := ggui.Peek(m.Selected); got != "s-work" {
		t.Fatalf("main window selected tab mutated to %q, want s-work", got)
	}

	// Adding a folder already owned by a defined project also updates sw.scope without touching main window.
	m.Spaces.Update(func(l spaceList) spaceList {
		l.Projects = append(l.Projects, project{
			ID: "proj-gpu", Name: "GPU Proj",
			Roots: []projectRoot{{Locations: []fileRoot{{Node: wantNode, Path: "/srv/ml"}}}},
		})
		return l
	})
	m.keepProjectFolder(wantNode, "/srv/ml", "sp-lab")
	if got := ggui.Peek(sw.scope); got != (scopeKey{Section: "proj-gpu"}) {
		t.Fatalf("space window scope for existing project def = %+v, want proj-gpu", got)
	}
	if got := ggui.Peek(m.Scope); got.Space != "sp-work" || got.scopeKey != workScope {
		t.Fatalf("main window scope mutated on existing project def to %+v", got)
	}

	// Closing the space window while Add folder is open closes the dialog cleanly.
	m.openAddProjectFolder("sp-lab")
	if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddOwner) != "sp-lab" {
		t.Fatal("expected Add folder open in sp-lab")
	}
	m.closeSpaceWindow("sp-lab")
	if ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddOwner) != "" {
		t.Fatalf("closing space window left dialog state open=%v owner=%q",
			ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddOwner))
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
		m.Conn.Set(connState{OK: true, Self: self})
		m.Nodes.Set([]*protocol.Node{self, remote})
		m.SSHHosts.Set([]config.SSHHost{{ID: "gpu1", Name: "GPU Box", Host: "gpu.local"}})
		m.Spaces.Set(spaceList{Spaces: []space{{ID: "sp-1", Name: "Work"}, {ID: "sp-2", Name: "Lab"}}})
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
		m.Proj.AddNode.Set("ssh:gpu1")
		m.Proj.AddPath.Set("~/work")
		m.Proj.AddErr.Set("stale error")
		p.Frame()

		m.submitAddFolder()
		if got := ggui.Peek(m.Proj.AddErr); got != "" {
			t.Fatalf("submitAddFolder did not clear stale AddErr: %q", got)
		}
		if !ggui.Peek(m.Proj.AddBusy) {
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
		if ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddBusy) {
			t.Fatalf("after cancel: open=%v busy=%v, want false, false",
				ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddBusy))
		}

		close(release)
		probeUntil(t, p, "cancelled resolveHome callback delivery", func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		})

		if got := ggui.Peek(m.Prefs).Projects; len(got) != 0 {
			t.Fatalf("cancelled resolveHome still added folder: %+v", got)
		}
		if got := ggui.Peek(m.Proj.AddErr); got != "" {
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
		m.Proj.AddNode.Set("ssh:gpu1")
		m.Proj.AddPath.Set("stale")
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
		probeUntil(t, p, "stale resolveHome callback delivery", func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		})

		if got := ggui.Peek(m.Prefs).Projects; len(got) != 0 {
			t.Fatalf("stale resolveHome mutated Prefs.Projects: %+v", got)
		}
		if got := ggui.Peek(m.Spaces).Projects; len(got) != 0 {
			t.Fatalf("stale resolveHome attached folder to reopened project: %+v", got)
		}
		if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddStandalone) {
			t.Fatalf("reopened dialog state corrupted: open=%v standalone=%v",
				ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddStandalone))
		}
	})

	t.Run("relative path resolves and clears busy on success", func(t *testing.T) {
		fd := startFakeListDirDaemon(t, func(req *protocol.ListDir) (*protocol.Dir, *protocol.CodedError) {
			return &protocol.Dir{Path: "/home/ubuntu/sub/dir/"}, nil
		})
		m, p := newTestModel(t, protocol.Revision, fd)

		m.openAddProjectFolder("sp-2")
		m.Proj.AddNode.Set("ssh:gpu1")
		m.Proj.AddPath.Set("sub/dir/")
		m.submitAddFolder()

		probeUntil(t, p, "resolved folder added", func() bool {
			return !ggui.Peek(m.Proj.AddOpen)
		})
		if req := fd.lastRequest(); req == nil || req.GetPath() != "~/sub/dir" {
			t.Fatalf("ListDir request = %+v, want path ~/sub/dir", req)
		}
		if ggui.Peek(m.Proj.AddBusy) {
			t.Fatal("AddBusy remained true after resolveHome succeeded")
		}
		projects := ggui.Peek(m.Prefs).Projects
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
		m.Proj.AddNode.Set("ssh:gpu1")
		m.Proj.AddPath.Set("~/work")
		m.submitAddFolder()

		if ggui.Peek(m.Proj.AddBusy) {
			t.Fatal("AddBusy should remain false when canTransfer fails")
		}
		if !ggui.Peek(m.Proj.AddOpen) {
			t.Fatal("Add folder dialog should remain open when canTransfer fails")
		}
		if got := ggui.Peek(m.Proj.AddErr); got != nodeErr(errOlder) {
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
	m.Conn.Set(connState{OK: true, Self: self})
	m.Nodes.Set([]*protocol.Node{self, winNode})
	m.SSHHosts.Set([]config.SSHHost{{ID: "win1", Name: "WinBox", Host: "win.local"}})

	for _, driveRoot := range []string{`C:\`, "C:/"} {
		m.openAddProjectFolder("")
		m.Proj.AddNode.Set("ssh:win1")
		m.Proj.AddPath.Set(driveRoot)
		m.submitAddFolder()
		if ggui.Peek(m.Proj.AddOpen) {
			t.Fatalf("submitAddFolder(%q) stayed open with err=%q", driveRoot, ggui.Peek(m.Proj.AddErr))
		}
	}
	got := ggui.Peek(m.Prefs).Projects
	if len(got) != 2 || got[0].Path != `C:\` || got[1].Path != "C:/" {
		t.Fatalf("Prefs.Projects = %+v, want C:\\ and C:/", got)
	}

	// Drive-relative "C:" (without trailing separator) is still rejected on local node.
	m.openAddProjectFolder("")
	m.Proj.AddNode.Set("local-mac")
	m.Proj.AddPath.Set("C:")
	m.submitAddFolder()
	if !ggui.Peek(m.Proj.AddOpen) || ggui.Peek(m.Proj.AddErr) == "" {
		t.Fatalf("expected drive-relative C: to be rejected, open=%v err=%q",
			ggui.Peek(m.Proj.AddOpen), ggui.Peek(m.Proj.AddErr))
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
	m.Conn.Set(connState{OK: true, Self: self})
	m.Nodes.Set([]*protocol.Node{self})
	m.SSHHosts.Set([]config.SSHHost{
		{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", DefaultDir: "/srv/ml", Disabled: true},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget { return addFolderDialog(m) }, ggui.Sz(800, 600))
	defer p.Close()

	m.openAddProjectFolder("")
	m.Proj.AddNode.Set("ssh:gpu1")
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
		p.Frame()
		p.Frame()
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
	m.Nodes.Set([]*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh", Link: protocol.LinkLinking},
	})
	assertSelectAndBrowse("connecting", "GPU Box (SSH · connecting…)", true)

	// 3. Connected -> label drops status suffix, Browse… becomes enabled.
	m.Nodes.Set([]*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh", TrustsUs: true, Link: protocol.LinkUp},
	})
	assertSelectAndBrowse("connected", "GPU Box (SSH)", false)

	// 4. Edit SSH host rename (even before m.Nodes polls the new name) -> dropdown updates immediately.
	m.SSHHosts.Set([]config.SSHHost{
		{ID: "gpu1", Name: "H100 Cluster", Host: "gpu.local", DefaultDir: "/srv/ml"},
	})
	assertSelectAndBrowse("renamed", "H100 Cluster (SSH)", false)

	// 5. Offline -> label shows offline, Browse… disabled again.
	m.Nodes.Set([]*protocol.Node{
		self,
		{Id: "ssh:gpu1", Name: "H100 Cluster", Source: "ssh", Link: protocol.LinkDown},
	})
	assertSelectAndBrowse("offline", "H100 Cluster (SSH · offline)", true)

	// 6. Delete SSH host -> falls back to self and removes deleted host from options.
	m.SSHHosts.Set(nil)
	m.Nodes.Set([]*protocol.Node{self})
	p.Frame()
	p.Frame()

	if got := ggui.Peek(m.Proj.AddNode); got != "local-mac" {
		t.Fatalf("after deleting SSH host: AddNode = %q, want local-mac", got)
	}
	sel, ok := p.Semantics().Find(ggui.RoleSelect, T("Node"))
	if !ok || sel.Value != "Mac" {
		t.Fatalf("after deleting SSH host: Node Select = (ok=%v, value=%q), want Mac", ok, sel.Value)
	}
	p.Click(sel.Rect.Origin.Add(ggui.Pt(sel.Rect.Size.W/2, sel.Rect.Size.H/2)))
	p.Frame()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleOption, "H100 Cluster (SSH · offline)"); ok {
		t.Fatalf("deleted SSH host remained selectable in dropdown:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleOption, "ssh:gpu1"); ok {
		t.Fatalf("deleted SSH host ID remained selectable in dropdown:\n%s", p.Semantics().String())
	}
}
