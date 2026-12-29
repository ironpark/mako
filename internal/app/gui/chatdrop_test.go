package gui

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// isolateTemp gives the test a temporary folder of its own, by the names
// every platform reads: pasted images are kept there, and old ones deleted.
func isolateTemp(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
}

// addStudio lists another node, studio, with this machine's agents.
func addStudio(m *model) {
	signal.Update(m.sessions.Nodes, func(ns []*protocol.Node) []*protocol.Node {
		return append(slices.Clone(ns), &protocol.Node{Id: "studio", Name: "studio", Revision: protocol.Revision, Agents: ns[0].GetAgents()})
	})
}

// A screenshot dropped anywhere on a chat goes with its message: over the
// conversation as over the message box, and over a subagent's, which gives
// way to the session's so the file is seen. None reaches the window, which
// would show it in the details panel instead.
func TestAFileDroppedOnAChatIsAttached(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	shot := filepath.Join(t.TempDir(), "Screenshot 2026-12-23 at 8.58.56 PM.png")
	if err := os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, compact := range []bool{false, true} {
		for _, over := range []string{"conversation", "message box", "subagent"} {
			t.Run(pick(compact, "compact ", "")+over, func(t *testing.T) {
				m := newModel(config.Default(), "")
				signal.Update(m.Prefs, func(p prefs) prefs { p.CompactChat = compact; return p })
				signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Source: "self"}})
				signal.Set(m.sessions.Attached, []string{"s"})
				signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "n", Agent: "claude", Project: "/tmp"}})
				signal.Set(m.layout.Selected, "s")
				state := m.chatState("s")
				state.loading = true
				signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
					Messages: []*protocol.ChatMessage{{Role: "assistant", Text: "Send me a screenshot."}}}})
				p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
				defer p.Close()
				m.post = p.Post
				fell := false
				p.OnDrop(func(ggui.DropEvent) { fell = true })
				p.Frame()

				at := ggui.Pt(450, 250)
				switch over {
				case "message box":
					field, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
					if !ok {
						t.Fatalf("no message box:\n%s", p.Semantics().String())
					}
					at = field.Rect.Center()
				case "subagent":
					signal.Set(state.agent, "a")
					p.Frame()
				}
				field, typing := p.Semantics().Find(ggui.RoleTextField, T("Message"))
				if typing {
					p.Click(field.Rect.Center())
					p.Text("look")
				}
				for _, held := range []bool{true, false} {
					if p.DragEnd(); held {
						p.DragOver(at)
					}
					p.Frame()
					if signal.Peek(state.dropOver) != held {
						t.Fatalf("framed %v with files held over it %v", !held, held)
					}
				}
				if typing {
					p.Text(" here")
					if got := m.composerDraft("s"); got != "look here" {
						t.Fatalf("draft %q after files were held over the chat", got)
					}
				}
				p.DropPaths(at, shot)
				if got := signal.Peek(state.attached); fell || !slices.Equal(got, []string{shot}) {
					t.Fatalf("attached %q, fell through to the window: %v", got, fell)
				}
				if got := signal.Peek(state.agent); got != "" {
					t.Fatalf("still showing subagent %q, over the attached file", got)
				}
			})
		}
	}
}

// Files dropped anywhere on a new session's tab, and an image pasted in its
// box, show there and go with the first prompt, by the paths the session's
// node has them at.
func TestANewSessionStartsWithTheFilesDropped(t *testing.T) {
	for _, node := range []string{"local", "studio"} {
		t.Run(node, func(t *testing.T) {
			m, opened := launchTestModel(t)
			isolateTemp(t) // after the daemon's socket, whose path must be short
			addStudio(m)
			dir := t.TempDir()
			shot, extra := filepath.Join(dir, "shot one.png"), filepath.Join(dir, "extra.txt")
			for _, p := range []string{shot, extra} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l := m.openNew(node, dir)
			id := m.layout.peekActiveTab()
			p := ggui.ProbeBuilder(func() ggui.Widget { return launchView(m, id) }, ggui.Sz(900, 700))
			defer p.Close()
			m.post = p.Post
			fell := false
			p.OnDrop(func(ggui.DropEvent) { fell = true })
			var clip *platform.MemoryClipboard
			p.OnFrame(func() { clip, _ = ggui.CurrentClipboard().(*platform.MemoryClipboard) })
			p.Frame()

			field, ok := p.Semantics().Find(ggui.RoleTextField, T("First prompt"))
			if !ok || clip == nil {
				t.Fatalf("no prompt or clipboard:\n%s", p.Semantics().String())
			}
			p.DropPaths(ggui.Pt(450, 200), shot) // over the greeting
			p.DropPaths(field.Rect.Center(), extra)
			p.Frame()
			if got := signal.Peek(l.Form).Attached; fell || !slices.Equal(got, []string{shot, extra}) {
				t.Fatalf("attached %q, fell through to the window: %v", got, fell)
			}
			// The thumbnail changes size once its file is read, which moves the
			// button beside it.
			probeUntil(t, p, "the screenshot read", func() bool {
				img, ok := m.sessions.chatImages.get(chatImageKey(m.sessions.selfID(), shot))
				return ok && !signal.Peek(img).Loading
			})
			p.Tap(Tf("Remove %s", "extra.txt"))
			p.Frame()
			if got := signal.Peek(l.Form).Attached; !slices.Equal(got, []string{shot}) {
				t.Fatalf("attached %q after extra.txt was removed", got)
			}

			field, _ = p.Semantics().Find(ggui.RoleTextField, T("First prompt"))
			p.Click(field.Rect.Center())
			clip.WriteImage([]byte("\x89PNG\r\n\x1a\nimage"))
			p.Type(ggui.Mods{Meta: runtime.GOOS == "darwin", Ctrl: runtime.GOOS != "darwin"}, ggui.KeyV)
			probeUntil(t, p, "the pasted image attached", func() bool { return len(signal.Peek(l.Form).Attached) == 2 })
			files := signal.Peek(l.Form).Attached
			if files[0] != shot || filepath.Dir(files[1]) != clipboardDir() {
				t.Fatalf("attached %q, want the screenshot and the pasted image", files)
			}

			p.Text("look")
			p.Type(ggui.Mods{}, ggui.KeyEnter)
			var req *protocol.OpenSession
			probeUntil(t, p, "the session opened", func() bool {
				select {
				case req = <-opened:
				default:
				}
				return req != nil
			})
			if node != "local" {
				for i, f := range files {
					files[i] = "/staged/" + node + "/" + filepath.Base(f)
				}
			}
			if want := "look " + shellQuote(files[0]) + " " + shellQuote(files[1]); req.GetPrompt() != want {
				t.Fatalf("prompt %q, want %q", req.GetPrompt(), want)
			}
		})
	}
}

// A full-screen screenshot of a 4K display is larger than makod sends: one
// on this machine still shows as its picture, not as a file name.
func TestALargeImageDroppedShowsItsPicture(t *testing.T) {
	m, _ := launchTestModel(t)
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 384, 216))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shot, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m.openNew("local", dir)
	id := m.layout.peekActiveTab()
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchView(m, id) }, ggui.Sz(900, 700))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	p.DropPaths(ggui.Pt(450, 200), shot)
	for _, node := range []string{"local", "studio"} {
		var got *decodedImage
		fetchImage(m, node, shot, ggui.Sz(2*thumbW, 2*thumbH), func(d decodedImage, err error) {
			if err != nil {
				t.Error(err)
			}
			got = &d
		})
		probeUntil(t, p, "the image read", func() bool { return got != nil })
		if shown := got.Img != nil; shown != (node == "local") || got.File.GetTruncated() == shown {
			t.Fatalf("on %s: picture %v, truncated %v", node, shown, got.File.GetTruncated())
		}
	}
	probeUntil(t, p, "the thumbnail", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleImage, "shot.png")
		return ok
	})
}

// The chat makes room for the images attached once: it does not move again
// as each is read and shows.
func TestTheChatMovesOnceForTheImagesAttached(t *testing.T) {
	m, _ := launchTestModel(t)
	dir := t.TempDir()
	var shots []string
	for name, size := range map[string]image.Point{"wide.png": {1600, 900}, "tall.png": {900, 1400}} {
		var data bytes.Buffer
		if err := png.Encode(&data, image.NewRGBA(image.Rectangle{Max: size})); err != nil {
			t.Fatal(err)
		}
		shot := filepath.Join(dir, name)
		if err := os.WriteFile(shot, data.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		shots = append(shots, shot)
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	messages := []*protocol.ChatMessage{{Role: "assistant", Text: strings.Repeat("A line.\n\n", 60) + "The end."}}
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: messages}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	m.post = p.Post
	end := func() float64 {
		n, ok := p.FindText("The end.")
		if !ok {
			t.Fatal("the end of the conversation is not in view")
		}
		return n.Rect.Origin.Y
	}
	for range 10 {
		p.Frame()
	}
	at := []float64{end()}
	p.DropPaths(ggui.Pt(450, 250), shots...)
	probeUntil(t, p, "both thumbnails", func() bool {
		if y := end(); y != at[len(at)-1] {
			at = append(at, y)
		}
		return !slices.ContainsFunc(shots, func(shot string) bool {
			_, ok := p.Semantics().Find(ggui.RoleImage, filepath.Base(shot))
			return !ok
		})
	})
	p.Frame()
	if y := end(); y != at[len(at)-1] {
		at = append(at, y)
	}
	if len(at) != 2 {
		t.Fatalf("the end of the conversation was at %v, want it moved once", at)
	}
}

func TestThumbSizesPartialAndDeduplicated(t *testing.T) {
	m, _ := launchTestModel(t)
	origWait := thumbSizesWait
	origProbe := probeLocalImageSize
	t.Cleanup(func() {
		thumbSizesWait = origWait
		probeLocalImageSize = origProbe
	})
	thumbSizesWait = 25 * time.Millisecond

	releaseSlow := make(chan struct{})
	defer close(releaseSlow)
	var slowCalls atomic.Int32
	probeLocalImageSize = func(path string) (ggui.Size, error) {
		if strings.HasSuffix(path, "slow.png") {
			slowCalls.Add(1)
			<-releaseSlow
			return ggui.Sz(800, 600), nil
		}
		return ggui.Sz(1600, 900), nil
	}

	fast, slow := "/tmp/fast.png", "/tmp/slow.png"
	sizes := m.thumbSizes("local", []string{fast, slow})
	if sizes[fast] != ggui.Sz(1600, 900) {
		t.Fatalf("fast sibling size lost on slow timeout: got %+v", sizes)
	}
	if _, ok := sizes[slow]; ok {
		t.Fatalf("slow sibling should be omitted on timeout: got %+v", sizes)
	}

	// Second call while slow is still in flight must reuse fast's cached size,
	// avoid spawning another slow probe, and return immediately without stalling.
	start := time.Now()
	sizes2 := m.thumbSizes("local", []string{fast, slow})
	if elapsed := time.Since(start); elapsed > 15*time.Millisecond {
		t.Fatalf("second thumbSizes call stalled for %v on already in-flight slow probe", elapsed)
	}
	if sizes2[fast] != ggui.Sz(1600, 900) {
		t.Fatalf("cached fast size lost on rebuild: got %+v", sizes2)
	}
	if got := slowCalls.Load(); got != 1 {
		t.Fatalf("slow probe spawned %d times, want 1", got)
	}

	// Remote nodes and SVGs must not invoke local probes.
	if got := m.thumbSizes("remote-node", []string{fast}); got != nil {
		t.Fatalf("remote node probed locally: %+v", got)
	}
	if got := m.thumbSizes("local", []string{"/tmp/vector.svg"}); got != nil {
		t.Fatalf("SVG probed locally: %+v", got)
	}
}

func TestLocalImageSizeBounds(t *testing.T) {
	dir := t.TempDir()
	if _, err := localImageSize(dir); err == nil {
		t.Fatal("expected error for directory")
	}

	// Valid small PNG succeeds.
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rectangle{Max: image.Point{X: 320, Y: 200}})); err != nil {
		t.Fatal(err)
	}
	okPath := filepath.Join(dir, "ok.png")
	if err := os.WriteFile(okPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if sz, err := localImageSize(okPath); err != nil || sz != ggui.Sz(320, 200) {
		t.Fatalf("localImageSize(ok) = %v, %v; want 320x200", sz, err)
	}

	// Minimal PNG header declaring 8192x8192 pixels (> svgdraw.ImagePixels) is rejected.
	hugeHeader := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x20, 0x00, // width = 8192
		0x00, 0x00, 0x20, 0x00, // height = 8192
		0x08, 0x06, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	hugePath := filepath.Join(dir, "huge.png")
	if err := os.WriteFile(hugePath, hugeHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := localImageSize(hugePath); err == nil {
		t.Fatal("expected error for image header exceeding svgdraw.ImagePixels")
	}

	// Minimal JPEG SOF0 header with width=100, height=0 is rejected.
	zeroHeightJPEG := []byte{
		0xff, 0xd8, // SOI
		0xff, 0xc0, // SOF0
		0x00, 0x0b, // length = 11
		0x08,       // precision
		0x00, 0x00, // height = 0
		0x00, 0x64, // width = 100
		0x01, // components
		0x01, 0x11, 0x00,
	}
	zeroPath := filepath.Join(dir, "zero.jpg")
	if err := os.WriteFile(zeroPath, zeroHeightJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := localImageSize(zeroPath); err == nil {
		t.Fatal("expected error for 0-height JPEG header")
	}
}

// probed is m's UI goroutine, for tests of what comes back to it.
func probed(t *testing.T, m *model) *ggui.Probe {
	t.Helper()
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Column() }, ggui.Sz(100, 100))
	t.Cleanup(p.Close)
	m.post = p.Post
	p.Frame()
	return p
}

// nextOpen waits for the next session asked of launchTestModel's daemon.
func nextOpen(t *testing.T, p *ggui.Probe, opened <-chan *protocol.OpenSession) *protocol.OpenSession {
	t.Helper()
	var req *protocol.OpenSession
	probeUntil(t, p, "a session asked for", func() bool {
		select {
		case req = <-opened:
		default:
		}
		return req != nil
	})
	return req
}

// A session on another node that does not start leaves its form with the
// files of this machine, not the node's copies, even in a tab opened again
// for one closed meanwhile: starting it again sends those files again.
func TestARetriedSessionSendsItsOwnFilesAgain(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(pick(race, "race", "session"), func(t *testing.T) {
			m, opened := launchTestModel(t)
			addStudio(m)
			p := probed(t, m)
			shot := filepath.Join(t.TempDir(), "shot.png")
			if err := os.WriteFile(shot, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			f := newSession{NodeID: "studio", Project: "/work/" + refusedProject, Agent: "claude", Prompt: "look", Attached: []string{shot}, Worktree: race}
			asked := 1
			if race {
				f.RaceTargets, asked = []string{"codex"}, 2
			}
			id, l := m.newLaunch(f)
			for try := range 2 {
				m.submitLaunch(id)
				for range asked {
					if got, want := nextOpen(t, p, opened).GetPrompt(), "look "+shellQuote("/staged/studio/shot.png"); got != want {
						t.Fatalf("try %d: prompt %q, want %q", try, got, want)
					}
				}
				// The answer waits for a frame, so the tab closes before it.
				m.closeLaunch(id)
				id = ""
				probeUntil(t, p, "the tab opened again", func() bool {
					for _, tab := range m.layout.peekTabs() {
						if again := m.sessions.peekLaunch(tab); again != nil && signal.Peek(again.Err) != "" {
							id, l = tab, again
						}
					}
					return id != ""
				})
				if got := signal.Peek(l.Form).Attached; !slices.Equal(got, []string{shot}) || signal.Peek(l.Starting) {
					t.Fatalf("try %d: attached %q, starting %v", try, got, signal.Peek(l.Starting))
				}
			}
		})
	}
}

// A race is known by what was typed: its winner's commit takes that, and
// must not name the files of this machine.
func TestARacesPromptLeavesOutItsFiles(t *testing.T) {
	m, opened := launchTestModel(t)
	p := probed(t, m)
	id, _ := m.newLaunch(newSession{NodeID: "local", Project: "/work/repo", Agent: "claude", RaceTargets: []string{"codex"}, Worktree: true,
		Prompt: " Fix it ", Attached: []string{"/private/shot.png"}})
	m.submitLaunch(id)
	if got := signal.Peek(m.Races.Groups)[0].Prompt; got != "Fix it" {
		t.Fatalf("race prompt %q", got)
	}
	for range 2 {
		if got := nextOpen(t, p, opened).GetPrompt(); got != "Fix it /private/shot.png" {
			t.Fatalf("contestant's prompt %q", got)
		}
	}
	if got := raceTitle(raceGroup{Project: "/work/repo"}); got != "repo" {
		t.Fatalf("a race of files alone is called %q", got)
	}
}

// A session asked to start before an image pasted is written waits for it,
// takes nothing else meanwhile, and does not start when it cannot be
// written.
func TestANewSessionWaitsForAPastedImage(t *testing.T) {
	m, opened := launchTestModel(t)
	isolateTemp(t)
	p := probed(t, m)
	id, l := m.newLaunch(newSession{NodeID: "local", Project: "/work/repo", Agent: "claude", Prompt: "look"})

	// Where images are kept is a file: none can be written.
	if err := os.WriteFile(clipboardDir(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.pasteOnLaunch(id, l, []byte("png"))
	m.submitLaunch(id)
	if !signal.Peek(l.Starting) {
		t.Fatal("not starting while an image is written")
	}
	probeUntil(t, p, "the image given up", func() bool { return !signal.Peek(l.Starting) })
	if len(opened) != 0 || len(signal.Peek(l.Form).Attached) != 0 {
		t.Fatal("started without the image pasted")
	}

	if err := os.Remove(clipboardDir()); err != nil {
		t.Fatal(err)
	}
	m.pasteOnLaunch(id, l, []byte("png 1"))
	m.pasteOnLaunch(id, l, []byte("png 2"))
	m.submitLaunch(id)
	l.attach([]string{"/late.png"})
	m.dropOnLaunch(id, l, []string{"/late.png"})
	m.pasteOnLaunch(id, l, []byte("late"))
	req := nextOpen(t, p, opened)
	files := signal.Peek(l.Form).Attached
	if len(files) != 2 || filepath.Dir(files[0]) != clipboardDir() {
		t.Fatalf("attached %q, want the two images pasted", files)
	}
	if want := "look " + shellQuote(files[0]) + " " + shellQuote(files[1]); req.GetPrompt() != want {
		t.Fatalf("prompt %q, want %q", req.GetPrompt(), want)
	}
	if l.attachments(m).detach(m, files[0]); len(signal.Peek(l.Form).Attached) != 2 && signal.Peek(l.Starting) {
		t.Fatal("a file was taken off a session already starting")
	}
}

// An image written after its tab is closed goes nowhere, and starts nothing.
func TestAnImagePastedInAClosedTabIsDropped(t *testing.T) {
	m, opened := launchTestModel(t)
	isolateTemp(t)
	p := probed(t, m)
	id, l := m.newLaunch(newSession{NodeID: "local", Project: "/work/repo", Agent: "claude"})
	m.pasteOnLaunch(id, l, []byte("png"))
	m.submitLaunch(id)
	m.closeLaunch(id)
	probeUntil(t, p, "the image written", func() bool { return l.pasting == 0 })
	if len(opened) != 0 || len(signal.Peek(l.Form).Attached) != 0 || m.sessions.peekLaunch(id) != nil {
		t.Fatal("the closed tab's session went on")
	}
}

// A folder dropped on a new session's tab is where it works on this
// machine, and is refused for another node; files beside it are attached.
func TestAFolderDroppedOnANewSessionIsItsProject(t *testing.T) {
	m, _ := launchTestModel(t)
	addStudio(m)
	dir := t.TempDir()
	file := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"local", "studio"} {
		id, l := m.newLaunch(newSession{NodeID: node, Project: "/work", Agent: "claude"})
		m.dropOnLaunch(id, l, []string{dir, file})
		f, here := signal.Peek(l.Form), node == "local"
		if !slices.Equal(f.Attached, []string{file}) || f.Project != pick(here, dir, "/work") || (signal.Peek(l.Err) == "") != here {
			t.Fatalf("on %s: attached %q, project %q, error %q", node, f.Attached, f.Project, signal.Peek(l.Err))
		}
	}
}

// A row of the Files tab dropped on a chat is attached by its own path on
// the session's node, by its copy's from this machine, and not at all from
// a third node.
func TestAFilesTabRowDroppedOnAChatKeepsToItsNode(t *testing.T) {
	m, _ := launchTestModel(t)
	addStudio(m)
	p := probed(t, m)
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "studio", Agent: "claude", Project: "/work"}})
	file := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := m.chatState("s")

	signal.Set(state.agent, "a")
	m.attachDragged("s", pathDrag{Node: "third", Path: "/third.txt"})
	if len(signal.Peek(state.attached)) != 0 || signal.Peek(state.agent) != "a" {
		t.Fatal("a third node's file was taken")
	}
	m.attachDragged("s", pathDrag{Node: "studio", Path: "/work/b.txt"})
	if got := signal.Peek(state.attached); !slices.Equal(got, []string{"/work/b.txt"}) || signal.Peek(state.agent) != "" {
		t.Fatalf("attached %q over subagent %q", got, signal.Peek(state.agent))
	}

	// A subagent opened while the file is sent stays open.
	m.attachDragged("s", pathDrag{Node: "local", Path: file})
	signal.Set(state.agent, "a")
	probeUntil(t, p, "the copy attached", func() bool { return len(signal.Peek(state.attached)) == 2 })
	if got := signal.Peek(state.attached)[1]; got != "/staged/studio/a.txt" || signal.Peek(state.agent) != "a" {
		t.Fatalf("attached %q, subagent %q", got, signal.Peek(state.agent))
	}

	// A chat closed while a file is sent is not opened again by it.
	attach := m.attacher("s")
	m.sessions.deleteChat("s")
	attach([]string{file})
	if m.sessions.isCurrentChat("s", state) || !m.sessions.isCurrentChat("s", nil) {
		t.Fatal("a closed chat came back for its file")
	}
}

// An image over the daemon's cap is read up to the window's own, whatever
// size it was said to have, and an animation shows as a still.
func TestALargeLocalImageIsReadWithinBounds(t *testing.T) {
	m, _ := launchTestModel(t)
	p := probed(t, m)
	dir := t.TempDir()

	var data bytes.Buffer
	frame := func() *image.Paletted {
		return image.NewPaletted(image.Rect(0, 0, 32, 32), color.Palette{color.Black, color.White})
	}
	if err := gif.EncodeAll(&data, &gif.GIF{Image: []*image.Paletted{frame(), frame(), frame()}, Delay: []int{10, 10, 10}}); err != nil {
		t.Fatal(err)
	}
	moving, huge := filepath.Join(dir, "moving.gif"), filepath.Join(dir, "huge.png")
	if err := os.WriteFile(moving, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(huge, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(huge, maxLocalImage+1); err != nil {
		t.Fatal(err)
	}
	fetched := func(path string) (decodedImage, error) {
		var got *decodedImage
		var failed error
		fetchImage(m, "local", path, ggui.Size{}, func(d decodedImage, err error) { got, failed = &d, err })
		probeUntil(t, p, "the image read", func() bool { return got != nil })
		return *got, failed
	}
	if d, err := fetched(moving); err != nil || d.Img == nil || d.Anim != nil || d.File.GetTruncated() {
		t.Fatalf("animation: still %v, animated %v, truncated %v: %v", d.Img != nil, d.Anim != nil, d.File.GetTruncated(), err)
	}
	// The daemon gave no size for it.
	if d, err := fetched(huge); err != nil || d.Img != nil || !d.File.GetTruncated() {
		t.Fatalf("over the cap: picture %v, truncated %v: %v", d.Img != nil, d.File.GetTruncated(), err)
	}
	if _, err := readLocalImage(dir); err == nil {
		t.Fatal("a folder was read as an image")
	}
}
