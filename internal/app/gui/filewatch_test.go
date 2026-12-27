package gui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParentPath(t *testing.T) {
	for p, want := range map[string]string{
		"/w/api/main.go": "/w/api", "/w/api/": "/w", "/main.go": "/", `C:\w\api.go`: `C:\w`, "x": "",
	} {
		if got := parentPath(p); got != want {
			t.Errorf("parentPath(%q) = %q, want %q", p, got, want)
		}
	}
}

// A change a node tells of reads again the folders listed it changed in,
// and no others.
func TestAChangeRereadsItsFolder(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(func()) {} // no daemon to answer
	signal.Set(m.files.Dirs, map[string]dirListing{
		dirKey("n", "/w"): {}, dirKey("n", "/w/src"): {}, dirKey("n", "/w/docs"): {}, dirKey("other", "/w/src"): {},
	})
	m.filesChanged("n", &protocol.FilesChanged{Paths: []string{"/w/src/new.go"}})
	loading := map[string]bool{}
	for key, l := range signal.Peek(m.files.Dirs) {
		loading[key] = l.Loading
	}
	if !loading[dirKey("n", "/w/src")] || loading[dirKey("n", "/w")] || loading[dirKey("n", "/w/docs")] || loading[dirKey("other", "/w/src")] {
		t.Fatalf("read again: %v", loading)
	}
}

// A folder listed shows a file an agent makes in it, as its node tells,
// without a refresh.
func TestAListedFolderFollowsItsNode(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project := t.TempDir()
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(t.Context())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(800, 600))
	p.Setup(func() { setup(m); m.start(ctx, p.Post) })
	t.Cleanup(func() { cancel(); m.shutdown(); p.Close() })
	probeUntil(t, p, "daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	node := signal.Peek(m.sessions.Conn).Self.GetId()
	m.loadDir(node, project, false)
	key := dirKey(node, project)
	probeUntil(t, p, "the folder listed and followed", func() bool {
		l, ok := signal.Peek(m.files.Dirs)[key]
		return ok && !l.Loading && m.fileWatched(node)
	})
	if err := os.WriteFile(filepath.Join(project, "made.txt"), []byte("by an agent"), 0o644); err != nil {
		t.Fatal(err)
	}
	probeUntil(t, p, "the new file listed", func() bool {
		return slices.ContainsFunc(signal.Peek(m.files.Dirs)[key].Entries, func(e *protocol.DirEntry) bool { return e.GetName() == "made.txt" })
	})
}

// A work tree its node cannot follow is polled again; asking the node
// anew tries it again.
func TestAnUnwatchedTreeIsPolled(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	w := &nodeWatch{cancel: func() {}, more: make(chan *protocol.WatchFiles, 1)}
	w.want.Store(&protocol.WatchFiles{Trees: []string{"/w"}})
	w.live.Store(true)
	m.files.watches["n"] = w
	root := fileRoot{Node: "n", Path: "/w"}
	if !m.treeWatched(root) {
		t.Fatal("a tree followed is polled")
	}
	m.filesChanged("n", &protocol.FilesChanged{Unwatched: []string{"/w"}})
	if m.treeWatched(root) {
		t.Fatal("a tree its node cannot follow is not polled")
	}
	m.watchFiles(map[string]*protocol.WatchFiles{"n": {Trees: []string{"/w", "/v"}}})
	if !m.treeWatched(root) {
		t.Fatal("asked anew, the tree is not tried again")
	}
}

// A folder that changes while it is read is read once more after, however
// often it changed, so that what shows is what is there.
func TestAFolderChangedAsItIsReadIsReadAgain(t *testing.T) {
	names := make(chan string) // of the one file each read finds
	m, run := answeredModel(t, func(a asked) {
		if req := a.GetListDir(); req != nil {
			name := <-names
			a.reply(protocol.TypeDir, &protocol.Dir{Path: req.GetPath(), Entries: []*protocol.DirEntry{{Name: name}}})
		}
	})
	key := dirKey("local", "/p")
	signal.Set(m.files.Dirs, map[string]dirListing{key: {}})
	listing := func() dirListing { return signal.Peek(m.files.Dirs)[key] }
	shows := func(name string) func() bool {
		return func() bool { l := listing(); return len(l.Entries) == 1 && l.Entries[0].GetName() == name }
	}
	changed := func() { m.filesChanged("local", &protocol.FilesChanged{Paths: []string{"/p"}}) }

	changed()
	names <- "before" // read before the changes that follow
	changed()
	changed()
	run("the read out", shows("before"))
	if !listing().Loading {
		t.Fatal("the folder is not read again after it changed")
	}
	names <- "after"
	run("the read after", shows("after"))
	if listing().Loading {
		t.Fatal("two changes while it was read have it read twice after")
	}
}
