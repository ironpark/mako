package gui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
)

// docApp is a window on the app's own daemon, with a file open in a tab.
func docApp(t *testing.T, body string) (*model, *ggui.Probe, string, string) {
	t.Helper()
	return docAppNamed(t, "notes.txt", body)
}

// docAppNamed is docApp with a file of that name.
func docAppNamed(t *testing.T, name, body string) (*model, *ggui.Probe, string, string) {
	t.Helper()
	return docProbe(t, name, body, true)
}

func docProbe(t *testing.T, name, body string, watch bool) (*model, *ggui.Probe, string, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(context.Background())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		if watch {
			m.start(ctx, p.Post)
		} else {
			m.post = p.Post
			m.applyDaemonMode()
		}
	})
	t.Cleanup(func() {
		cancel()
		m.shutdown()
		p.Close()
	})
	if !watch {
		pollTestDaemon(t, p, m, ctx)
	}
	probeUntil(t, p, "the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	self := signal.Peek(m.sessions.Conn).Self.GetId()
	m.openFile(fileItem{Key: dirKey(self, path), Node: self, Path: path, Name: name})
	id := docTabID(self, path)
	probeUntil(t, p, "the file", func() bool { d, ok := m.doc(id); return ok && !d.Loading })
	return m, p, id, path
}

func TestSaveRefusesAFileChangedOnDisk(t *testing.T) {
	m, p, id, path := docApp(t, "one\n")
	// Changed by something else, a second later as file systems count.
	if err := os.WriteFile(path, []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	signal.Set(m.layout.docs[id].text, "mine\n")
	m.docEdited(id, "mine\n")
	m.saveDoc(id, false)
	probeUntil(t, p, "the save to fail", func() bool { d, _ := m.doc(id); return !d.Saving })
	if d, _ := m.doc(id); !d.Changed || !d.Dirty {
		t.Fatalf("after a stale save: %+v", d)
	}
	if got, _ := os.ReadFile(path); string(got) != "theirs\n" {
		t.Fatalf("the stale save wrote %q", got)
	}
	if _, ok := p.Find(T("Overwrite")); !ok {
		t.Fatal("no Overwrite in the banner")
	}
	p.Tap(T("Overwrite"))
	probeUntil(t, p, "the overwrite", func() bool { d, _ := m.doc(id); return !d.Saving && !d.Dirty })
	if got, _ := os.ReadFile(path); string(got) != "mine\n" {
		t.Fatalf("overwrote with %q", got)
	}
}

// A file read again for a change on disk keeps what was typed while it was
// being read, and the banner tells of the change; a reload asked for
// replaces it.
func TestARereadKeepsEditsMadeMeanwhile(t *testing.T) {
	m, p, id, path := docApp(t, "one\n")
	if err := os.WriteFile(path, []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.rereadDoc(id)
	signal.Set(m.layout.docs[id].text, "mine\n")
	m.docEdited(id, "mine\n")
	probeUntil(t, p, "the change told of", func() bool { d, _ := m.doc(id); return d.Stale })
	if got := signal.Peek(m.layout.docs[id].text); got != "mine\n" {
		t.Fatalf("the edit was replaced with %q", got)
	}
	if d, _ := m.doc(id); !d.Dirty {
		t.Fatalf("the edit is not marked: %+v", d)
	}
	m.readDoc(id)
	probeUntil(t, p, "the reload", func() bool { return signal.Peek(m.layout.docs[id].text) == "theirs\n" })
}

func TestClosingAnEditedFileAsksFirst(t *testing.T) {
	m, p, id, _ := docApp(t, "one\n")
	signal.Set(m.layout.docs[id].text, "two\n")
	m.docEdited(id, "two\n")
	p.Frame()
	m.askKill(id) // ⌘W
	p.Frame()
	if signal.Peek(m.overlays.Confirmation).Title == "" || len(m.layout.peekTabs()) != 1 {
		t.Fatalf("closed an edited file unasked: dialog %q, tabs %v", signal.Peek(m.overlays.Confirmation).Title, m.layout.peekTabs())
	}
	answerConfirm(m)
	p.Frame()
	if _, ok := m.doc(id); ok || len(m.layout.peekTabs()) != 0 || m.layout.docs[id] != nil {
		t.Fatalf("still open: tabs %v", m.layout.peekTabs())
	}

	// One saved closes at once.
	m2, p2, id2, _ := docApp(t, "x")
	m2.askKill(id2)
	p2.Frame()
	if signal.Peek(m2.overlays.Confirmation).Title != "" || len(m2.layout.peekTabs()) != 0 {
		t.Fatal("a saved file asked before closing")
	}
}

func TestStatusRowLeavesOutWhatDoesNotFit(t *testing.T) {
	item := func(w float64) ggui.Widget { return widget.EmptyBox().Size(w, 10) }
	r := &statusRow{gap: 10, split: 2, items: []ggui.Widget{item(50), item(50), item(50), item(50), item(80)}, drop: []int{3, 2, 1, 0, 4}}
	p := ggui.ProbeBuilder(func() ggui.Widget { return surface.Widget(r) }, ggui.Sz(280, 30))
	defer p.Close()
	p.Frame()
	// 280 and the gaps is wider than 280; the first to drop goes.
	if want := []bool{true, true, true, false, true}; !slices.Equal(r.shown, want) {
		t.Fatalf("shown %v, want %v", r.shown, want)
	}
}

// A file chosen in the Files tab previews in one tab, which the next file
// chosen takes, until it is chosen again or edited.
func TestPreviewTabTakesTheNextFile(t *testing.T) {
	m, p, kept, path := docApp(t, "one\n")
	self := signal.Peek(m.sessions.Conn).Self.GetId()
	dir := filepath.Dir(path)
	file := func(name string) fileItem {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return fileItem{Key: dirKey(self, f), Node: self, Path: f, Name: name}
	}
	a, b, c := file("a.txt"), file("b.txt"), file("c.txt")
	idA, idB, idC := docTabID(self, a.Path), docTabID(self, b.Path), docTabID(self, c.Path)

	m.previewFile(a)
	if d, _ := m.doc(idA); !d.Preview {
		t.Fatalf("a file chosen does not preview: %+v", d)
	}
	m.previewFile(b)
	if _, ok := m.doc(idA); ok || slices.Contains(m.layout.peekTabs(), idA) {
		t.Fatal("the next file did not take the preview's tab")
	}
	if got := m.layout.peekTabs(); !slices.Equal(got, []string{kept, idB}) {
		t.Fatalf("tabs = %q, want the kept file and the preview", got)
	}

	// Chosen again, it is kept, and the next file opens beside it.
	m.previewFile(b)
	if d, _ := m.doc(idB); d.Preview {
		t.Fatal("a preview chosen again is not kept")
	}
	m.previewFile(c)
	if got := m.layout.peekTabs(); !slices.Equal(got, []string{kept, idB, idC}) {
		t.Fatalf("tabs = %q, want the kept files and the new preview", got)
	}

	// Edited, a preview is kept too.
	probeUntil(t, p, "the preview", func() bool { d, _ := m.doc(idC); return !d.Loading })
	signal.Set(m.layout.docs[idC].text, "edited\n")
	m.docEdited(idC, "edited\n")
	if d, _ := m.doc(idC); d.Preview {
		t.Fatal("an edited preview is not kept")
	}
	m.previewFile(a)
	if got := m.layout.peekTabs(); !slices.Equal(got, []string{kept, idB, idC, idA}) {
		t.Fatalf("tabs = %q, want the edited file kept", got)
	}
}
