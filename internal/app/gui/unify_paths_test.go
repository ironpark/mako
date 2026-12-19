package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSpaceWindowPluginOpenFileAndDiffIntentsRouteLocally(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "n1"}})
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work", Color: "blue", Owners: []string{"github.com/acme"}},
			{ID: "sp-oss", Name: "OSS", Color: "teal", Owners: []string{"github.com/oss"}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-work", Name: "Work", NodeId: "n1", Agent: "claude", Project: "/work/a", Owner: "github.com/acme", State: protocol.StateRunning},
		{Id: "s-oss", Name: "OSS", NodeId: "n1", Agent: "codex", Project: "/work/b", Owner: "github.com/oss", State: protocol.StateRunning},
	})
	m.selectSession("s-work")

	sw := m.openSpaceWindow("sp-oss")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	signal.Set(sw.sidebarPage, sidebarPageInbox)

	// File intent in Space window must open the doc tab in sw without touching main window.
	m.dispatchPluginOpenIn(sw, &protocol.PluginOpen{
		Kind:   "file",
		Node:   "local",
		Folder: "/work/b",
		Path:   "README.md",
	})
	if got := m.layout.peekActiveTab(); got != "s-work" {
		t.Fatalf("main window active tab mutated to %q, want s-work", got)
	}
	wantDoc := docTabID("n1", "/work/b/README.md")
	if got := m.spaceWindowActiveTab(sw); got != wantDoc {
		t.Fatalf("space window active tab = %q, want %q", got, wantDoc)
	}
	if got := signal.Peek(sw.sidebarPage); got != "" {
		t.Fatalf("space window sidebarPage = %q, want cleared after file open", got)
	}

	// Diff intent in Space window must also route to sw without touching main window.
	signal.Set(sw.sidebarPage, sidebarPageInbox)
	m.dispatchPluginOpenIn(sw, &protocol.PluginOpen{
		Kind:   "diff",
		Node:   "local",
		Folder: "/work/b",
		Repo:   "/work/b",
		Path:   "main.go",
		Status: protocol.GitModified,
	})
	if got := m.layout.peekActiveTab(); got != "s-work" {
		t.Fatalf("main window active tab mutated to %q after diff open, want s-work", got)
	}
	wantDiff := diffTabID("n1", "/work/b", (diffTab{}).against(), "main.go")
	if got := m.spaceWindowActiveTab(sw); got != wantDiff {
		t.Fatalf("space window active tab = %q, want %q", got, wantDiff)
	}
	if got := signal.Peek(sw.sidebarPage); got != "" {
		t.Fatalf("space window sidebarPage = %q, want cleared after diff open", got)
	}
}

func TestAllSidebarPagesIncludesBuiltinInboxAndPluginPages(t *testing.T) {
	i18n.Set("en")
	pages := allSidebarPages([]*protocol.PluginInfo{
		{
			Id:    "demo",
			State: protocol.PluginRunning,
			Blocks: []*protocol.PluginBlock{
				{Name: "plugin:demo/board", Title: "Board", Slots: []string{"sidebar"}},
			},
		},
	})
	inbox, ok := findSidebarPage(pages, sidebarPageInbox)
	if !ok || !inbox.Builtin || inbox.RenderView == nil || inbox.RenderHeader == nil {
		t.Fatalf("missing or incomplete built-in inbox sidebar page: %+v", inbox)
	}
	board, ok := findSidebarPage(pages, "plugin:demo/board")
	if !ok || board.Builtin || board.PluginID != "demo" {
		t.Fatalf("missing plugin sidebar page: %+v", board)
	}
}
