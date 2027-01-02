package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// A web address on another node's loopback, which a session there prints
// for the server it started, opens in this machine's browser through a
// tunnel: the window listens on the same port here when it is free, else
// on another, and carries each connection made to it to that port on the
// node, through the daemons. A tunnel stays until it is stopped from the
// sidebar's menu of them, or the window closes.

// tunnelInfo is a port of a node forwarded to one here.
type tunnelInfo struct {
	Node  string
	Port  int // on the node
	Local int // on this machine's loopback
}

// tunnelKey is the port of a node a tunnel reaches.
type tunnelKey struct {
	Node string
	Port int
}

// tunnel is a listener here that carries what reaches it to a node's port.
type tunnel struct {
	ln    net.Listener
	local int
}

// tunnelState is the tunnels open, and the dialog that opens one by hand.
type tunnelState struct {
	List *ggui.StateValue[[]tunnelInfo] // what is open, for the window; set as it changes

	mu   sync.Mutex
	open map[tunnelKey]tunnel

	AskOpen *ggui.StateValue[bool]
	Port    *ggui.StateValue[string]
	Err     *ggui.StateValue[string]
	askNode string
	portal  portalState
}

func newTunnelState() *tunnelState {
	return &tunnelState{
		List:    ggui.State[[]tunnelInfo](nil),
		portal:  newPortalState(),
		open:    map[tunnelKey]tunnel{},
		AskOpen: ggui.State(false),
		Port:    ggui.State(""),
		Err:     ggui.State(""),
	}
}

// tunnelTimeout bounds reaching a node's port, for each connection.
const tunnelTimeout = 10 * time.Second

// loopbackHost reports whether host names the machine it is on: localhost,
// a name under it, a loopback address, or the any-address a server
// listening on every interface prints.
func loopbackHost(host string) bool {
	return openforward.IsLoopbackHost(host)
}

// webPort is the port a web address names, or its scheme's.
func webPort(u *url.URL) int {
	return openforward.WebPort(u)
}

func (m *model) openExternal(raw string) {
	if m != nil && m.openExternalURL != nil {
		_ = m.openExternalURL(raw)
		return
	}
	openURLAsync(raw)
}

// openWeb opens a web address a session or file on node printed, honoring the
// OpenLinksIn preference ("loopback-only", "in-app", or "external") and
// enforcing fail-closed behavior for remote loopback addresses (never falling
// back to opening a remote node's localhost URL in the local external browser).
func (m *model) openWeb(node, raw string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		if scheme == "mailto" && openforward.IsSafeRemoteURL(trimmed) {
			m.openSafeExternal(trimmed)
			return
		}
		if isAllowedExternalSchemeURL(trimmed) {
			m.confirmExternalScheme(trimmed)
		}
		return
	}

	isLoopback := loopbackHost(u.Hostname())
	port := 0
	if isLoopback {
		port = webPort(u)
	}
	remote := !m.onThisMachine(node)

	// Fail closed: if a remote node's loopback address is unreachable, report
	// the error and NEVER fall back to opening it locally in an external browser.
	if isLoopback && remote {
		if err := m.canReachRemoteNode(node); err != nil {
			where := nodeName(m.sessions.peekNodes(), node)
			if m.toaster != nil {
				m.toaster.Push(ui.Toast(Tf("Could not reach port %d on %s", port, cmp.Or(where, node)), nodeErr(err)).Destructive())
			}
			return
		}
	}

	mode := signal.Peek(m.Prefs).OpenLinksIn
	if mode == "" {
		mode = openLinksLoopbackOnly
	}
	if mode == openLinksInApp || (mode == openLinksLoopbackOnly && isLoopback) {
		m.openWebTab(webTabOptions{
			URL:        trimmed,
			Kind:       webTabNormal,
			OriginNode: node,
		})
		return
	}

	m.openWebExternal(node, trimmed)
}

// openWebExternal opens a web address in the OS external browser, forwarding
// remote loopback ports through a daemon tunnel and failing closed when the
// remote node is unreachable.
func (m *model) openWebExternal(node, raw string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		if scheme == "mailto" && openforward.IsSafeRemoteURL(trimmed) {
			m.openSafeExternal(trimmed)
			return
		}
		if isAllowedExternalSchemeURL(trimmed) {
			m.confirmExternalScheme(trimmed)
		}
		return
	}

	isLoopback := loopbackHost(u.Hostname())
	port := 0
	if isLoopback {
		port = webPort(u)
	}
	if port == 0 || m.onThisMachine(node) {
		m.openSafeExternal(trimmed)
		return
	}
	if err := m.canReachRemoteNode(node); err != nil {
		where := nodeName(m.sessions.peekNodes(), node)
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(Tf("Could not reach port %d on %s", port, cmp.Or(where, node)), nodeErr(err)).Destructive())
		}
		return
	}
	m.forward(node, port, func(t tunnelInfo) {
		host := u.Hostname()
		if host != "localhost" && host != "127.0.0.1" {
			host = "localhost" // the tunnel listens on IPv4's loopback, which this reaches
		}
		ext := *u
		ext.Host = net.JoinHostPort(host, strconv.Itoa(t.Local))
		m.openSafeExternal(ext.String())
	})
}

// forward forwards port of node to one here, unless it is already, and
// hands done the tunnel on the UI goroutine. A port nothing answers on on
// the node is not forwarded; a toast says so.
func (m *model) forward(node string, port int, done func(tunnelInfo)) {
	ts := m.Tunnels
	ts.mu.Lock()
	open, ok := ts.open[tunnelKey{node, port}]
	ts.mu.Unlock()
	if ok {
		done(tunnelInfo{node, port, open.local})
		return
	}
	where := nodeName(m.sessions.peekNodes(), node)
	if err := m.canTransfer(node); err != nil {
		m.toaster.Push(ui.Toast(Tf("Could not reach port %d on %s", port, where), nodeErr(err)).Destructive())
		return
	}
	go func() {
		t, err := m.listen(node, port)
		m.post(func() {
			if err != nil {
				m.toaster.Push(ui.Toast(Tf("Could not reach port %d on %s", port, where), err.Error()).Destructive())
				return
			}
			signal.Set(ts.List, m.tunnelList())
			body := Tf("localhost:%d here reaches it.", t.Local)
			if t.Local != port {
				body = Tf("Port %d is taken here; localhost:%d reaches it.", port, t.Local)
			}
			m.toaster.Push(ui.Toast(Tf("Port %d of %s is forwarded", port, where), body))
			done(t)
		})
	}()
}

// listen opens a tunnel to port of node, once a connection there says
// something answers on it.
func (m *model) listen(node string, port int) (tunnelInfo, error) {
	probe, err := m.dialTunnel(node, port)
	if err != nil {
		return tunnelInfo{}, errors.New(nodeErr(err))
	}
	probe.Close()
	ts := m.Tunnels
	ts.mu.Lock()
	defer ts.mu.Unlock()
	key := tunnelKey{node, port}
	if open, ok := ts.open[key]; ok { // opened meanwhile
		return tunnelInfo{node, port, open.local}, nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil { // taken here: any port will do
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return tunnelInfo{}, err
		}
	}
	t := tunnelInfo{Node: node, Port: port, Local: ln.Addr().(*net.TCPAddr).Port}
	ts.open[key] = tunnel{ln, t.Local}
	go m.serveTunnel(ln, t)
	return t, nil
}

// dialTunnel connects to port on node, through the daemon.
func (m *model) dialTunnel(node string, port int) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tunnelTimeout)
	defer cancel()
	return m.dialTunnelContext(ctx, node, port)
}

// dialTunnelContext connects to port on node through the daemon using ctx.
func (m *model) dialTunnelContext(ctx context.Context, node string, port int) (io.ReadWriteCloser, error) {
	c, err := m.link.client(ctx)
	if err != nil {
		return nil, err
	}
	return c.Tunnel(ctx, &protocol.Tunnel{NodeId: node, Port: int32(port)})
}

// dialLocalLoopback connects directly to a TCP port on this machine's loopback.
func (m *model) dialLocalLoopback(ctx context.Context, port int) (io.ReadWriteCloser, error) {
	d := net.Dialer{Timeout: tunnelTimeout}
	var first error
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			return conn, nil
		}
		if first == nil {
			first = err
		}
	}
	return nil, fmt.Errorf("nothing answers on port %d: %w", port, first)
}

// serveTunnel carries each connection made to ln to port of node, until
// ln is closed.
func (m *model) serveTunnel(ln net.Listener, t tunnelInfo) {
	accept.Loop(context.Background(), ln, slog.Default(), func(conn net.Conn) {
		go func() {
			far, err := m.dialTunnel(t.Node, t.Port)
			if err != nil {
				conn.Close()
				return
			}
			_ = transport.Splice(context.Background(), conn, far)
		}()
	})
}

// tunnelList is the tunnels open, by node and port.
func (m *model) tunnelList() []tunnelInfo {
	ts := m.Tunnels
	ts.mu.Lock()
	defer ts.mu.Unlock()
	list := make([]tunnelInfo, 0, len(ts.open))
	for k, t := range ts.open {
		list = append(list, tunnelInfo{k.Node, k.Port, t.local})
	}
	slices.SortFunc(list, func(a, b tunnelInfo) int {
		return cmp.Or(strings.Compare(a.Node, b.Node), cmp.Compare(a.Port, b.Port))
	})
	return list
}

// stopTunnel stops listening for t; the connections it carries run on
// until they end.
func (m *model) stopTunnel(t tunnelInfo) {
	ts := m.Tunnels
	if p := signal.Peek(ts.portal.active); p != nil && p.target == t {
		ts.portal.stopForward = true
		p.cancel()
		return
	}
	ts.mu.Lock()
	key := tunnelKey{t.Node, t.Port}
	if open, ok := ts.open[key]; ok {
		open.ln.Close()
		delete(ts.open, key)
	}
	ts.mu.Unlock()
	signal.Set(ts.List, m.tunnelList())
}

// closeTunnels stops every tunnel, as the window closes.
func (m *model) closeTunnels() {
	ts := m.Tunnels
	if p := signal.Peek(ts.portal.active); p != nil {
		p.cancel()
		<-p.done
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for k, t := range ts.open {
		t.ln.Close()
		delete(ts.open, k)
	}
}

// askTunnel asks which port of node to forward.
func (m *model) askTunnel(node string) {
	ts := m.Tunnels
	ts.askNode = node
	signal.Set(ts.Port, "")
	signal.Set(ts.Err, "")
	signal.Set(ts.AskOpen, true)
}

// submitTunnel forwards the port asked for, and opens it in the browser.
func (m *model) submitTunnel() {
	ts := m.Tunnels
	port, err := strconv.Atoi(strings.TrimSpace(signal.Peek(ts.Port)))
	if err != nil || port <= 0 || port > 65535 {
		signal.Set(ts.Err, T("Enter a port, from 1 to 65535."))
		return
	}
	signal.Set(ts.AskOpen, false)
	m.forward(ts.askNode, port, func(t tunnelInfo) { openLocal(t.Local) })
}

// tunnelsMenu is the sidebar's menu of the ports forwarded, there while
// any is.
func tunnelsMenu(m *model) ggui.Widget {
	return ggui.View(m.Tunnels.portal.active, func(p *portalPreview) ggui.Widget {
		return ggui.View(m.Tunnels.List, func(list []tunnelInfo) ggui.Widget {
			if len(list) == 0 {
				return widget.EmptyBox()
			}
			nodes := m.sessions.peekNodes()
			var items []ui.MenuEntry
			for i, t := range list {
				if i > 0 {
					items = append(items, ui.MenuSeparator())
				}
				name := fmt.Sprintf("%s:%d", nodeName(nodes, t.Node), t.Port)
				items = append(items,
					ui.MenuItem(Tf("Open %s (localhost:%d)", name, t.Local), func(ggui.UI) { openLocal(t.Local) }),
					ui.MenuItem(Tf("Copy localhost:%d", t.Local), func(ggui.UI) { ggui.CurrentClipboard().Write(fmt.Sprintf("localhost:%d", t.Local)) }),
				)
				items = append(items, portalItems(m, t, p)...)
				items = append(items,
					ui.MenuItem(Tf("Stop forwarding %s", name), func(ggui.UI) { m.stopTunnel(t) }),
				)
			}
			return iconMenu(ui.MenuWith(icon("arrow-right-left"), items...).Name(Tf("%d ports forwarded", len(list))), 6)
		})
	})
}

// tunnelDialog asks for a port to forward.
func tunnelDialog(m *model) ggui.Widget {
	ts := m.Tunnels
	return nameDialog(nameAsk{Open: ts.AskOpen, Text: ts.Port, Err: ts.Err,
		Title: T("Forward a port"), Field: T("Port"), Label: T("Port"), Action: T("Forward"), Placeholder: "3000",
		Note:   T("A server on the node's own loopback opens here, in the browser."),
		Submit: m.submitTunnel})
}

// openLocal opens a port of this machine's loopback in the browser.
func openLocal(port int) { openURLAsync(fmt.Sprintf("http://localhost:%d", port)) }
