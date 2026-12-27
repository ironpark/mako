package gui

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/webproxy"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// firstPoll has m know this machine's node, "local", and the node "far".
func firstPoll(m *model) {
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "far", Name: "far", TrustsUs: true, Revision: protocol.Revision}})
}

func savedBrowserTabs(t *testing.T) []persistedBrowserTab {
	t.Helper()
	path, err := configFile(browserTabsFile)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st persistedBrowserState
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	return st.Tabs
}

func tabURLs(tabs []persistedBrowserTab) []string {
	var urls []string
	for _, pt := range tabs {
		urls = append(urls, pt.OriginNode+" "+pt.URL)
	}
	return urls
}

// The pages of dev servers, here and on another node, are back in a window
// started again, which knows neither node before its first poll, and are
// still in the file after it, also of a window that never had one.
func TestBrowserTabsOfDevServersOutlastTheWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := startedWindow(t)
	firstPoll(m)
	p.Frame()
	for _, o := range []webTabOptions{
		{URL: "http://localhost:3000/", OriginNode: "local"},
		{URL: "http://localhost:4000/", OriginNode: "far"},
		{URL: "https://example.com/", OriginNode: "far"},
	} {
		if m.openWebTab(o) == "" {
			t.Fatalf("%s did not open", o.URL)
		}
	}
	m.saveBrowserTabsSync()
	want := []string{" http://localhost:3000/", "far http://" + webproxy.SyntheticHost("far") + ":4000/", "far https://example.com/"}
	if got := tabURLs(savedBrowserTabs(t)); !slices.Equal(got, want) {
		t.Fatalf("saved %q, want %q", got, want)
	}

	offline, _ := startedWindow(t)
	offline.saveBrowserTabsSync()
	if got := tabURLs(savedBrowserTabs(t)); !slices.Equal(got, want) {
		t.Fatalf("after a window with no daemon: %q, want %q", got, want)
	}

	again, p := startedWindow(t)
	far := again.web.proxies[webProxyKey{Node: "far", Policy: webproxy.PolicyDevBrowser}]
	if len(again.layout.webTabs) != 3 || far == nil {
		t.Fatalf("%d tabs are back, the far node's proxy %v", len(again.layout.webTabs), far)
	}
	waiting := func() (urls []string) {
		for _, wt := range again.layout.webTabs {
			if wt.unreached {
				urls = append(urls, wt.Info.RawURL)
			}
		}
		return urls
	}
	if got := waiting(); !slices.Equal(got, []string{"http://" + webproxy.SyntheticHost("far") + ":4000/"}) {
		t.Fatalf("waiting for their node: %q", got)
	}
	firstPoll(again)
	p.Frame()
	if got := waiting(); len(got) != 0 {
		t.Fatalf("waiting for a node reached: %q", got)
	}
	again.saveBrowserTabsSync()
	if got := tabURLs(savedBrowserTabs(t)); !slices.Equal(got, want) {
		t.Fatalf("after the window started again: %q, want %q", got, want)
	}
}

// A second launch, which hands over to the window running and ends before it
// is set up, leaves the tabs that one saved.
func TestAWindowNotSetUpLeavesTheBrowserTabs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, _ := startedWindow(t)
	m.openWebTab(webTabOptions{URL: "https://example.com/"})
	m.saveBrowserTabsSync()
	newModel(config.Default(), "").shutdown()
	if got := tabURLs(savedBrowserTabs(t)); !slices.Equal(got, []string{" https://example.com/"}) {
		t.Fatalf("after a second launch: %q", got)
	}
}
