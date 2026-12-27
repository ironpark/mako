package gui

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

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

// A page's requests and navigations are answered on goroutines of the proxy
// and the web engine, which do not read what the UI goroutine writes: with
// -tags ggui_debug, ggui panics at the read.
func TestWebPagesAreServedOffTheUIGoroutine(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := startedWindow(t)
	firstPoll(m)
	// Not trusting this node, it is refused before anything is dialed.
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "far", Name: "far", Revision: protocol.Revision}})
	p.Frame()
	srv, _, err := m.ensureWebProxy("far", webTabNormal, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetDisconnected(false) // as while the poll that says so is on its way
	navigate := m.makeWebViewConfig(&webTab{ID: newWebTabID()}, webTabNormal, "far", srv).CheckNavigate
	asked := make(chan error, 1)
	go func() {
		if navigate(ggui.NavigationRequest{URL: "http://localhost:3000/", IsMainFrame: true}) {
			asked <- errors.New("a page of another node may open this machine's localhost")
			return
		}
		asked <- requestThrough(t.Context(), srv, "http://"+webproxy.SyntheticHost("far")+":3000/")
	}()
	if err := <-asked; err != nil {
		t.Fatal(err)
	}
}

// requestThrough asks srv for rawURL, whatever the answer.
func requestThrough(ctx context.Context, srv *webproxy.Server, rawURL string) error {
	at, err := url.Parse(srv.URL())
	if err != nil {
		return err
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", at.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	user, pass := srv.Credentials()
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\nConnection: close\r\n\r\n",
		rawURL, u.Host, base64.StdEncoding.EncodeToString([]byte(user+":"+pass)))
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// The pages of a space deleted stop, whether it was shown or not, and are not
// written down; an undo has them back. Those of a space another node deleted
// stop too, and stay in the file.
func TestPagesOfASpaceDeletedStop(t *testing.T) {
	for _, shown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shown=%v", shown), func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			m, p := startedWindow(t)
			firstPoll(m)
			m.updateSpaces(func([]space) []space { return []space{{ID: "one", Name: "one"}, {ID: "two", Name: "two"}} })
			p.Frame()
			m.setSpace(2)
			p.Frame()
			id := m.openWebTab(webTabOptions{URL: "http://localhost:3000/", OriginNode: "local"})
			popup := ggui.NewWebViewController(ggui.WebViewConfig{})
			popup.SetHasOpener(true)
			m.adoptWebPopup(m.layout.webTab(id), popup, "https://login.example.com/")
			if !shown {
				m.setSpace(1)
			}
			p.Frame()
			page := m.layout.webTab(id).Ctrl
			if page.Suspended() || popup.Closed() {
				t.Fatal("the pages stopped before the space was deleted")
			}

			undo := m.deleteSpace(1)
			p.Frame()
			if !page.Suspended() || page.Closed() || !popup.Closed() {
				t.Fatalf("page suspended %v, closed %v; popup closed %v", page.Suspended(), page.Closed(), popup.Closed())
			}
			m.saveBrowserTabsSync()
			if got := savedBrowserTabs(t); len(got) != 0 {
				t.Fatalf("saved of the space deleted: %q", tabURLs(got))
			}

			undo()
			p.Frame()
			m.saveBrowserTabsSync()
			if got := savedBrowserTabs(t); len(got) != 1 || !strings.HasPrefix(got[0].LayoutKey, "two|") || m.findLayoutOfTab(id) == "" {
				t.Fatalf("after the undo: saved %+v, the tab in %q", got, m.findLayoutOfTab(id))
			}

			m.updateSpaces(func(spaces []space) []space { return spaces[:1] }) // as a sync takes it
			p.Frame()
			m.saveBrowserTabsSync()
			if got := savedBrowserTabs(t); !page.Suspended() || len(got) != 1 {
				t.Fatalf("deleted on another node: suspended %v, saved %q", page.Suspended(), tabURLs(got))
			}
			again, _ := startedWindow(t)
			for id := range again.layout.webTabs {
				if key := again.findLayoutOfTab(id); key != again.ws.layoutKey {
					t.Fatalf("a page of a space gone is back in %q, with %q shown", key, again.ws.layoutKey)
				}
			}
			if len(again.layout.webTabs) != 1 {
				t.Fatalf("%d pages are back", len(again.layout.webTabs))
			}
		})
	}
}
