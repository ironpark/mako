package gui

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestWorkspaceDocNowExcludesDirectSSHAndPreservesLocalTabs(t *testing.T) {
	m, _ := windowOn(t, newFakeDaemon("node-a", true))
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "local-1", NodeId: "node-a", Agent: "shell", Project: "/work/app"},
		{Id: "ssh-1", NodeId: "ssh:bastion", Agent: "shell", Project: "/srv/secret", Caps: protocol.CapDirectSSH},
	})
	m.layout.tabNodes["local-1"] = "node-a"
	m.layout.tabNodes["ssh-1"] = "ssh:bastion"

	m.editLayout(func(root *layoutNode) int {
		g := root.groups()[0]
		g.Tabs = []string{"local-1", "ssh-1"}
		g.Active = "ssh-1"
		return g.ID
	})
	signal.Set(m.Spaces, spaceList{
		Projects: []project{{
			ID:   "p1",
			Name: "App",
			Roots: []projectRoot{{
				ID: "r1",
				Locations: []fileRoot{
					{Node: "node-a", Path: "/work/app"},
					{Node: "ssh:bastion", Path: "/srv/secret"},
				},
			}},
		}},
		Names: map[string]string{
			"ssh-1":                      "Secret SSH Tab",
			"ssh:bastion\x00/srv/secret": "Secret SSH Dir",
			"free:local":                 "Public Section",
		},
		Pinned: []string{"local-1", "ssh-1"},
	})

	raw := m.docNow()
	for _, forbidden := range []string{"ssh-1", "ssh:bastion", "/srv/secret", "Secret SSH Tab", "Secret SSH Dir"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("docNow() leaked direct-SSH field %q: %s", forbidden, raw)
		}
	}
	var doc workspaceDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(doc.Pinned, []string{"local-1"}) {
		t.Fatalf("doc.Pinned = %v, want [local-1]", doc.Pinned)
	}
	if doc.Names["free:local"] != "Public Section" {
		t.Fatalf("doc.Names = %v, want free:local preserved", doc.Names)
	}
	if len(doc.Projects) != 1 || len(doc.Projects[0].Roots) != 1 || len(doc.Projects[0].Roots[0].Locations) != 1 || doc.Projects[0].Roots[0].Locations[0].Node != "node-a" {
		t.Fatalf("doc.Projects locations = %+v, want only node-a", doc.Projects)
	}

	// Applying the clean daemon workspace doc via showDoc must NOT close the
	// user's currently open local SSH tab or drop local SSH metadata.
	m.showDoc(doc)
	tabs := m.layout.peekTabs()
	if !slices.Contains(tabs, "ssh-1") || !slices.Contains(tabs, "local-1") {
		t.Fatalf("showDoc dropped open direct-SSH tab: tabs=%v", tabs)
	}
}
