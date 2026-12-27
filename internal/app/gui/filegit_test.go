package gui

import (
	"testing"

	"github.com/ironpark/ggui/inspect"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestFileGitMarks(t *testing.T) {
	g := diffGroup{Root: fileRoot{Node: "remote", Path: `C:\repo\src`}}
	ch := &protocol.GitChanges{Root: `C:\repo`, Files: []*protocol.GitFile{
		{Path: "src/pkg/new.go", Status: protocol.GitAdded},
		{Path: "src/pkg/lost.go", Status: protocol.GitDeleted},
		{Path: "src/next/file", From: "src/old/file", Status: protocol.GitRenamed},
		{Path: "src/merge/code.go", Status: protocol.GitConflicted},
		{Path: "src/merge/test.go", Status: protocol.GitModified},
		{Path: "src2/outside", Status: protocol.GitModified},
	}}
	got := (&model{}).fileGitMarks([]diffGroup{g}, map[diffGroup]*protocol.GitChanges{g: ch})
	for path, want := range map[string]string{
		`src`: protocol.GitConflicted, `src\pkg`: protocol.GitModified, `src\pkg\new.go`: protocol.GitAdded,
		`src\old`: protocol.GitRenamed, `src\next\file`: protocol.GitRenamed, `src\merge`: protocol.GitConflicted, `src2\outside`: "",
	} {
		if status := got[dirKey("remote", `C:\repo\`+path)]; status != want {
			t.Errorf("%s: got %q, want %q", path, status, want)
		}
	}
}

func TestFilesTabFollowsGitChanges(t *testing.T) {
	m, p := daemonApp(t)
	root, git := gitProject(t)
	signal.Set(m.chrome.DetailTab, filesTab)
	m.launch("shell", "", root)
	var painted map[string]bool
	p.OnInspect(func(f *inspect.Frame) {
		f.DescribeAll()
		painted = map[string]bool{}
		for _, n := range f.Nodes {
			if n.Name == "Text" {
				painted[n.Label] = true
			}
		}
	})
	probeUntil(t, p, "file status badges", func() bool { return painted["main.go"] && painted["M"] && painted["A"] })
	// The daemon is asked, as the settings page asks it: a listing of its own
	// may be on the way and would undo one written here.
	m.actOnPlugin(&protocol.PluginAction{PluginId: sourceControlPlugin, Op: protocol.PluginDisable})
	probeUntil(t, p, "no badges with Git disabled", func() bool { return painted["main.go"] && !painted["M"] && !painted["A"] })
	m.actOnPlugin(&protocol.PluginAction{PluginId: sourceControlPlugin, Op: protocol.PluginEnable})
	probeUntil(t, p, "badges after re-enabling Git", func() bool { return painted["main.go"] && painted["M"] && painted["A"] })
	git("add", "-A")
	git("commit", "-qm", "Save changes")
	probeUntil(t, p, "clean file rows after commit", func() bool { return painted["main.go"] && !painted["M"] && !painted["A"] })
}
