package ahp

import (
	"runtime"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/protocol"
)

func TestFilePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix paths")
	}
	for uri, want := range map[string]string{
		"file:///Users/me/my%20project": "/Users/me/my project",
		"file://localhost/srv/app/":     "/srv/app",
		"file:///tmp/a/../b":            "/tmp/b",
	} {
		if got, err := filePath(uri); err != nil || got != want {
			t.Errorf("filePath(%q) = %q, %v; want %q", uri, got, err, want)
		}
	}
	for _, uri := range []string{
		"vscode-remote://ssh-remote+box/home/me",
		"file://other-host/home/me",
		"file:relative/dir",
		"/no/scheme",
		"%zz",
	} {
		if got, err := filePath(uri); err == nil {
			t.Errorf("filePath(%q) = %q, want an error", uri, got)
		}
	}
}

func TestLaunchable(t *testing.T) {
	nodes := []*protocol.Node{
		{Id: "self-id", Source: "self", Agents: []*protocol.AgentInfo{{Name: "claude"}, {Name: "shell"}, {Name: "codex"}, {Name: ""}}},
		{Id: "peer-id", Source: "mesh", Agents: []*protocol.AgentInfo{{Name: "agy"}}},
	}
	if got := launchable(nodes, ""); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Errorf("unscoped = %v, want the node's own agents but the shell", got)
	}
	if got := launchable(nodes, "peer-id"); !slices.Equal(got, []string{"agy"}) {
		t.Errorf("scoped = %v, want the scoped node's agents", got)
	}
	if got := launchable(nodes, "gone"); len(got) != 0 {
		t.Errorf("unknown node = %v, want none", got)
	}
}
