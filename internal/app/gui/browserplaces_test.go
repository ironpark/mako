package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A node's file browser lists down its side the folders of the projects
// on that node, as they come, and none of another node's.
func TestBrowserListsTheNodesProjects(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(func()) {} // no daemon to hear from
	b := newBrowser(m, "mac", "/w")
	p := ggui.ProbeBuilder(func() ggui.Widget { return browserPlaces(b) }, ggui.Sz(200, 600))
	defer p.Close()
	p.Frame()
	if _, ok := p.Find("server"); ok {
		t.Fatal("a project listed before there is one")
	}
	signal.Set(m.Spaces, spaceList{Projects: []project{product()}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "else0000", NodeId: "mac", Project: "/w/else", State: protocol.StateRunning},
		{Id: "away0000", NodeId: "pc", Project: "/x/away", State: protocol.StateRunning},
	})
	p.Frame()
	page := p.Semantics().String()
	for _, want := range []string{"Product / server", "Product / web", "else"} {
		if !strings.Contains(page, want) {
			t.Fatalf("no %q down the side:\n%s", want, page)
		}
	}
	if strings.Contains(page, "away") {
		t.Fatalf("another node's project down the side:\n%s", page)
	}
}

// The file browser's window shows the folder's files, and keeps them while
// files dragged from the desktop are held over the list.
func TestBrowserWindowShowsTheFolder(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(func()) {} // no daemon to hear from
	b := newBrowser(m, "mac", "/w")
	signal.Set(m.files.Dirs, map[string]dirListing{
		dirKey("mac", "/w"): {Entries: []*protocol.DirEntry{{Name: "src", Dir: true}, {Name: "notes.txt", Size: 5}}},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return browserWindow(b) }, ggui.Sz(860, 560))
	defer p.Close()
	for _, over := range []bool{false, true, false} {
		signal.Set(b.DropOver, over)
		p.Frame()
		page := p.Semantics().String()
		for _, want := range []string{"src", "notes.txt"} {
			if !strings.Contains(page, want) {
				t.Fatalf("no %q in the list, files held over it %v:\n%s", want, over, page)
			}
		}
	}
}

func TestBrowserSortsFoldersFirst(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []fileItem{
		{Name: "b.txt", Size: 5, Mod: at.Add(2 * time.Hour)},
		{Name: "Zed", Dir: true, Mod: at},
		{Name: "a.txt", Size: 50, Mod: at.Add(time.Hour)},
		{Name: "alpha", Dir: true, Mod: at.Add(3 * time.Hour)},
	}
	names := func(items []fileItem) []string {
		var out []string
		for _, it := range items {
			out = append(out, it.Name)
		}
		return out
	}
	for _, c := range []struct {
		s    browserSort
		want []string
	}{
		{browserSort{}, []string{"alpha", "Zed", "a.txt", "b.txt"}},
		{browserSort{Desc: true}, []string{"Zed", "alpha", "b.txt", "a.txt"}},
		{browserSort{By: sortSize, Desc: true}, []string{"Zed", "alpha", "a.txt", "b.txt"}},
		{browserSort{By: sortMod}, []string{"Zed", "alpha", "a.txt", "b.txt"}},
	} {
		if got := names(c.s.sorted(items)); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %q, want %q", c.s, got, c.want)
		}
	}
	if got := names(matching(items, " A ")); !slices.Equal(got, []string{"a.txt", "alpha"}) {
		t.Errorf("matching a: %q", got)
	}
}
