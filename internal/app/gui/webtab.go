package gui

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/mesh/webproxy"
	"github.com/ironpark/mako/internal/sys/browserext"
	"github.com/ironpark/mako/internal/sys/browserprofile"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Logical browser tabs (web\x00<id>) and local browser state.
//
// Ownership contract (browser-plan.md §3.4 & §5.1):
//   - Every logical webTab owns its *ggui.WebViewController.
//   - Closing or hiding a secondary Space window or detached pane window docks
//     the pane without deleting the logical tab, so Ctrl.Close() is NEVER
//     called on window close/hide — ggui's webHost detaches and hides the
//     native view until reparented back into the main window.
//   - Only permanent tab closure (closeWebTab) or app shutdown calls Ctrl.Close().
//   - The pages of a space that is gone are suspended, and come back with it
//     (suspendGonePages).
//   - Browser tabs are NEVER written to WorkspaceState.Layouts CRDT. Normal user
//     tabs are persisted locally in $MAKO_HOME/browser-tabs.json with userinfo
//     and sensitive query/fragment parameters stripped; agent-verify and
//     artifact tabs are never persisted or restored.

type webTabKind string

const (
	webTabNormal      webTabKind = "normal"
	webTabAgentVerify webTabKind = "agent-verify"
	webTabArtifact    webTabKind = "artifact"
)

const (
	webTabMaxActive   = 6
	webTabIdleDiscard = 15 * time.Minute
	browserTabsFile   = "browser-tabs.json"
)

// webTabInfo is the immutable, comparable metadata published in m.layout.WebTabs
// for tab bars, headers, project grouping, and palette rows.
type webTabInfo struct {
	ID           string
	Kind         webTabKind
	OriginNode   string
	RawURL       string
	Title        string
	ProjectKey   string
	Root         fileRoot
	OwnerSession string
	LayoutKey    string
	HasOpener    bool
}

// Name returns the display title for the browser tab.
func (w webTabInfo) Name() string {
	if t := strings.TrimSpace(w.Title); t != "" {
		return t
	}
	if u, err := url.Parse(strings.TrimSpace(w.RawURL)); err == nil && u.Host != "" {
		return u.Host
	}
	return T("Browser")
}

// certChallenge represents a pending self-signed/untrusted TLS certificate
// decision waiting on explicit user action for a browser tab.
type certChallenge struct {
	Host    string
	Err     string
	respond func(allow bool)
}

// webTab owns the live controller, address-bar draft, and proxy association
// of a single logical browser tab. UI goroutine only, except certMu/closedCh.
type webTab struct {
	ID         string
	Info       webTabInfo
	Ctrl       *ggui.WebViewController
	Proxy      *webproxy.Server
	OwnedProxy bool // true when Proxy is dedicated to this tab and closed with it
	AddrText   *ggui.StateValue[string]
	Editing    *ggui.StateValue[bool]
	CertPrompt *ggui.StateValue[*certChallenge]
	LastActive time.Time
	Children   []string
	keys       ggui.KeyHandler // the page's own, as last painted

	certMu    sync.Mutex
	allowCert map[string]bool // hosts explicitly accepted once on this tab
	closedCh  chan struct{}
	closeOnce sync.Once
	unwatch   ggui.Cleanup // ends watchPageFocus

	// unreached is set for a page restored while its node could not be
	// reached, which it loads from once it can.
	unreached bool
}

func (wt *webTab) close() {
	if wt == nil {
		return
	}
	wt.closeOnce.Do(func() {
		if wt.closedCh != nil {
			close(wt.closedCh)
		}
		if wt.Ctrl != nil {
			wt.Ctrl.Close()
		}
		if wt.unwatch != nil {
			wt.unwatch()
		}
		if wt.OwnedProxy && wt.Proxy != nil {
			_ = wt.Proxy.Close()
		}
	})
}

func (wt *webTab) isCertAllowed(host string) bool {
	if wt == nil {
		return false
	}
	wt.certMu.Lock()
	defer wt.certMu.Unlock()
	return wt.allowCert[webproxy.CanonicalHost(host)]
}

func (wt *webTab) allowCertHost(host string) {
	if wt == nil {
		return
	}
	wt.certMu.Lock()
	if wt.allowCert == nil {
		wt.allowCert = map[string]bool{}
	}
	wt.allowCert[webproxy.CanonicalHost(host)] = true
	wt.certMu.Unlock()
}

type webProxyKey struct {
	Node   string
	Policy webproxy.Policy
}

// webManager owns shared per-(node, policy) in-process proxy servers, local
// browser-tabs.json persistence, and project-scoped mako.browser panel views.
type webManager struct {
	mu      sync.Mutex
	proxies map[webProxyKey]*webproxy.Server

	// panelTabs maps project scope key -> logical webTab for the mako.browser
	// layout block (UI goroutine only; never written to WindowLayouts CRDT).
	panelTabs map[string]*webTab

	// blockTabs maps (block + "\x00" + nodeID) -> logical webTab for embedded
	// browser nodes inside show_ui / plugin blocks (UI goroutine only).
	blockTabs map[string]*webTab

	// embeds are the agents' blocks that hold each agent browser tab, by the
	// tab's ID (see blockShowingWebTab).
	embeds *ggui.StateValue[map[string][]string]

	// scope is the app's, for what lasts longer than the view of a page.
	scope ggui.Scope

	// mesh is what the window last knew of the nodes, for the goroutines of
	// the proxies: the window's own signals are the UI goroutine's.
	mesh atomic.Pointer[meshView]

	// path is browser-tabs.json, "" until its tabs were restored, as writing
	// before would lose them. unopened are those of it that did not open,
	// written back as they were, and deleted the spaces deleted here, whose
	// tabs are not written.
	path     string
	unopened []persistedBrowserTab
	deleted  map[string]bool

	writer *fileWriter
	now    func() time.Time // optional clock override for tests

	// In-memory cache of synced external browser cookies (never persisted to disk).
	profileMu       sync.Mutex
	syncedKey       string
	syncedAt        time.Time
	syncedCookies   []ggui.WebViewCookie
	syncGen         uint64
	syncInFlight    bool
	profileReader   func(guiprefs.BrowserProfileConfig) ([]browserprofile.Cookie, browserprofile.Profile, error)
	profileDiscover func() []browserprofile.Profile

	// WebExtension sync state and optional test hooks.
	extMu        sync.Mutex
	extSyncGen   uint64
	extHooksOnce sync.Once
	extSyncer    func(context.Context, string, []ggui.WebViewExtensionSpec) ([]ggui.WebViewExtensionInfo, error)
	extDiscover  func() []browserext.DiscoveredExtension
}

func newWebManager() *webManager {
	return &webManager{
		proxies:   make(map[webProxyKey]*webproxy.Server),
		panelTabs: make(map[string]*webTab),
		blockTabs: make(map[string]*webTab),
		embeds:    ggui.State(map[string][]string{}),
		deleted:   make(map[string]bool),
		writer:    &fileWriter{what: "browser tabs"},
	}
}

func (wm *webManager) clock() time.Time {
	if wm != nil && wm.now != nil {
		return wm.now()
	}
	return time.Now()
}

// panelHasKeys reports whether a page shown outside the panes has the
// keyboard, which it holds natively.
func (wm *webManager) panelHasKeys() bool {
	if wm == nil {
		return false
	}
	for _, tabs := range []map[string]*webTab{wm.panelTabs, wm.blockTabs} {
		for _, wt := range tabs {
			if wt.Ctrl != nil && !wt.Ctrl.Closed() && signal.Peek(wt.Ctrl.Focused()) {
				return true
			}
		}
	}
	return false
}

// watchPageFocus has the shortcuts follow the keyboard into the page of wt,
// shown outside the panes, and out of it; see takesUndoClose. The page
// outlives the view showing it, and loses the keyboard only after that has
// gone, so the watch is the app's and not the view's.
func (m *model) watchPageFocus(wt *webTab) {
	if m.web.scope.IsZero() {
		return
	}
	m.web.scope.Run(func() {
		had := false
		stop := signal.Watch(wt.Ctrl.Focused(), func(has bool) {
			if has != had {
				had = has
				m.syncShortcuts()
			}
		})
		wt.unwatch = func() {
			stop()
			if had { // closed with the keyboard in it
				m.syncShortcuts()
			}
		}
	})
}

func (wm *webManager) closeSpacePanelTabs(spaceID string) {
	if wm == nil || spaceID == "" {
		return
	}
	prefix := "space:" + spaceID + ":"
	for k, wt := range wm.panelTabs {
		if strings.HasPrefix(k, prefix) {
			wt.close()
			delete(wm.panelTabs, k)
		}
	}
}

func (wm *webManager) closeAll() {
	if wm == nil {
		return
	}
	for k, wt := range wm.panelTabs {
		wt.close()
		delete(wm.panelTabs, k)
	}
	for k, wt := range wm.blockTabs {
		wt.close()
		delete(wm.blockTabs, k)
	}
	wm.mu.Lock()
	servers := make([]*webproxy.Server, 0, len(wm.proxies))
	for k, srv := range wm.proxies {
		servers = append(servers, srv)
		delete(wm.proxies, k)
	}
	wm.mu.Unlock()
	for _, srv := range servers {
		_ = srv.Close()
	}
	if wm.writer != nil {
		wm.writer.wait()
	}
}

// newWebTabID allocates a fresh web\x00<id> tab identifier.
func newWebTabID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return webTabPrefix + hex.EncodeToString(b)
}

// webTabOptions configures opening a new logical browser tab.
type webTabOptions struct {
	URL           string
	Kind          webTabKind
	OriginNode    string
	ProjectKey    string
	Root          fileRoot
	OwnerSession  string
	AllowedPorts  []int
	AllowExternal bool              // allow external http(s) egress for agent-verify tabs (loopback/other-node still blocked)
	TargetWindow  *spaceWindowState // nil = main window
	LayoutKey     string            // optional override; defaults to active layout
	Background    bool              // restore without stealing focus
	InlineOnly    bool              // keep docked inside the owning agent's Chat UI instead of adding a workspace tab
	NoPersist     bool              // skip saving browser-tabs.json (e.g. during restore)
	Restored      bool              // open it though its node is not reached yet, as none is while the window starts
}

func (m *model) browserDataDir() string {
	dir, err := config.Dir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "browser-profiles")
}

// meshView is the daemon's connection and the nodes as the window had them at
// one moment, never changed after.
type meshView struct {
	conn  connState
	nodes []*protocol.Node
}

func (m *model) meshNow() *meshView {
	return &meshView{conn: m.sessions.peekConn(), nodes: m.sessions.peekNodes()}
}

func (v *meshView) onThisMachine(nodeID string) bool {
	return nodeID == "" || nodeID == v.conn.Self.GetId()
}

// canReachRemoteNode reports whether remote nodeID is currently connected and
// authorized to accept loopback tunnels from this GUI window.
func (m *model) canReachRemoteNode(nodeID string) error {
	if m == nil {
		return nil
	}
	return m.meshNow().reach(nodeID)
}

// reach is canReachRemoteNode as of v, for any goroutine.
func (v *meshView) reach(nodeID string) error {
	if v.onThisMachine(nodeID) {
		return nil
	}
	if !v.conn.OK {
		return fmt.Errorf("daemon is not connected")
	}
	n, ok := nodeIn(v.nodes, nodeID)
	if !ok {
		return fmt.Errorf("node %s is offline", nodeID)
	}
	if !config.IsSSHNodeID(nodeID) && n.GetSource() != "self" {
		if !n.GetTrustsUs() {
			return fmt.Errorf("node %s is not reachable", cmp.Or(n.GetName(), nodeID))
		}
		if n.GetRevision() < protocol.RevisionTransfers {
			return errOlder
		}
	}
	return nil
}

// ensureWebProxy returns the shared per-(node, policy) proxy server for normal
// dev browser tabs, or creates a dedicated per-tab proxy for restricted profiles.
func (m *model) ensureWebProxy(nodeID string, kind webTabKind, allowedPorts []int, allowExternal bool) (srv *webproxy.Server, owned bool, err error) {
	local := m.onThisMachine(nodeID)
	policy := webproxy.PolicyDevBrowser
	switch kind {
	case webTabAgentVerify:
		policy = webproxy.PolicyAgentVerify
	case webTabArtifact:
		policy = webproxy.PolicyArtifact
	}

	var portSet map[int]bool
	if len(allowedPorts) > 0 {
		portSet = make(map[int]bool, len(allowedPorts))
		for _, p := range allowedPorts {
			if p > 0 && p <= 65535 {
				portSet[p] = true
			}
		}
	}

	m.web.mesh.Store(m.meshNow())
	dialNode := func(ctx context.Context, targetNode string, port int) (io.ReadWriteCloser, error) {
		mesh := m.web.mesh.Load()
		if mesh.onThisMachine(targetNode) {
			return m.dialLocalLoopback(ctx, port)
		}
		if err := mesh.reach(targetNode); err != nil {
			return nil, err
		}
		return m.dialTunnelContext(ctx, targetNode, port)
	}

	// Normal dev browser tabs on the same node share one persistent StoreID and
	// one profile-lifetime authenticated proxy listener.
	if kind == webTabNormal && len(portSet) == 0 {
		key := webProxyKey{Node: nodeID, Policy: policy}
		m.web.mu.Lock()
		if existing, ok := m.web.proxies[key]; ok {
			m.web.mu.Unlock()
			return existing, false, nil
		}
		m.web.mu.Unlock()

		created, err := webproxy.New(webproxy.Config{
			NodeID:              nodeID,
			Policy:              policy,
			LocalNode:           local,
			BlockDirectLoopback: !local,
			DialNode:            dialNode,
		})
		if err != nil {
			return nil, false, err
		}
		m.web.mu.Lock()
		if existing, ok := m.web.proxies[key]; ok {
			m.web.mu.Unlock()
			_ = created.Close()
			return existing, false, nil
		}
		m.web.proxies[key] = created
		m.web.mu.Unlock()
		return created, false, nil
	}

	// Restricted profiles (agent-verify / artifact) always get a dedicated
	// proxy server with unique credentials, closed when the tab closes.
	created, err := webproxy.New(webproxy.Config{
		NodeID:              nodeID,
		Policy:              policy,
		LocalNode:           local,
		BlockDirectLoopback: true,
		AllowedPorts:        portSet,
		AllowExternal:       allowExternal && kind == webTabAgentVerify,
		DialNode:            dialNode,
	})
	if err != nil {
		return nil, false, err
	}
	return created, true, nil
}

// syncWebProxies gives the proxies the nodes as they are now, and updates
// disconnected state on every remote node proxy so losing a peer immediately
// tears down active tunnels and fails closed. A page restored before its node
// was reached loads again once it is.
func (m *model) syncWebProxies() {
	if m == nil || m.web == nil {
		return
	}
	mesh := m.meshNow()
	m.web.mesh.Store(mesh)
	m.web.mu.Lock()
	entries := make([]struct {
		key webProxyKey
		srv *webproxy.Server
	}, 0, len(m.web.proxies))
	for k, s := range m.web.proxies {
		entries = append(entries, struct {
			key webProxyKey
			srv *webproxy.Server
		}{k, s})
	}
	m.web.mu.Unlock()

	for _, e := range entries {
		e.srv.SetDisconnected(mesh.reach(e.key.Node) != nil)
	}
	for _, wt := range m.layout.webTabs {
		if wt.unreached && mesh.reach(wt.Info.OriginNode) == nil {
			wt.unreached = false
			// Not Reload, which does nothing where no page came of the first.
			wt.Ctrl.LoadURL(cmp.Or(signal.Peek(wt.Ctrl.URL()), wt.Info.RawURL))
		}
	}
}

// rewriteForNode maps loopback URLs on remote nodes (or restricted profiles)
// to the bound node's synthetic authority n-<slug>.localhost:<port>.
func (m *model) rewriteForNode(rawURL, nodeID string, kind webTabKind) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if !m.onThisMachine(nodeID) || kind != webTabNormal {
		if mapped, _, err := webproxy.MapToSynthetic(trimmed, nodeID); err == nil {
			return mapped
		}
	}
	return trimmed
}

// allowedExternalSchemes are non-web URI schemes a normal browser tab may offer
// to open in an external OS application after explicit user confirmation.
var allowedExternalSchemes = map[string]bool{
	"mailto":  true,
	"vscode":  true,
	"cursor":  true,
	"zed":     true,
	"slack":   true,
	"zoommtg": true,
}

func isAllowedExternalSchemeURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		return false
	}
	return allowedExternalSchemes[strings.ToLower(u.Scheme)]
}

func (m *model) confirmExternalScheme(rawURL string) {
	if m == nil || !isAllowedExternalSchemeURL(rawURL) {
		return
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return
	}
	scheme := strings.ToLower(u.Scheme)
	m.askConfirm(confirmation{
		Title:  Tf("Open %s link in external app?", scheme),
		Body:   rawURL,
		Action: T("Open externally"),
		Run:    func() { m.openSafeExternal(rawURL) },
		Owner:  m.focusedWindow(),
	})
}

func (m *model) makeWebViewConfig(wt *webTab, kind webTabKind, nodeID string, srv *webproxy.Server) ggui.WebViewConfig {
	local := m.onThisMachine(nodeID)
	slug := webproxy.NodeSlug(nodeID)
	storeID := "mako-dev-" + slug
	ephemeral := false
	restricted := false
	blockLoopback := !local
	disableWebRTC := false
	var dataDir string

	switch kind {
	case webTabNormal:
		if base := m.browserDataDir(); base != "" {
			dataDir = filepath.Join(base, slug)
		}
	case webTabAgentVerify:
		storeID = "mako-verify-" + slug + "-" + strings.TrimPrefix(wt.ID, webTabPrefix)
		ephemeral = true
		restricted = true
		blockLoopback = true
		disableWebRTC = true
	case webTabArtifact:
		storeID = "mako-artifact-" + strings.TrimPrefix(wt.ID, webTabPrefix)
		ephemeral = true
		restricted = true
		blockLoopback = true
		disableWebRTC = true
	}

	var proxyURL, proxyUser, proxyPass string
	if srv != nil {
		proxyURL = srv.URL()
		proxyUser, proxyPass = srv.Credentials()
	}

	return ggui.WebViewConfig{
		StoreID:             storeID,
		Ephemeral:           ephemeral,
		DataDir:             dataDir,
		InitialURL:          wt.Info.RawURL,
		InitialCookies:      m.initialCookiesForTab(kind),
		ExtensionProfile:    m.extensionProfileForTab(kind),
		DevTools:            true,
		AllowFileURLs:       false,
		ProxyURL:            proxyURL,
		ProxyUser:           proxyUser,
		ProxyPass:           proxyPass,
		Restricted:          restricted,
		BlockDirectLoopback: blockLoopback,
		DisableWebRTC:       disableWebRTC,
		CheckNavigate: func(req ggui.NavigationRequest) bool {
			return m.checkWebNavigate(kind, nodeID, local, req)
		},
		CheckCertError: func(host string, certErr error) bool {
			return m.checkWebCertError(wt, host, certErr)
		},
		OnPopup: func(child *ggui.WebViewController, popupURL string) {
			m.adoptWebPopup(wt, child, popupURL)
		},
	}
}

// checkWebNavigate says whether a page of nodeID, local for this machine, may
// go where req asks. The web engine may ask off the UI goroutine.
func (m *model) checkWebNavigate(kind webTabKind, nodeID string, local bool, req ggui.NavigationRequest) bool {
	raw := strings.TrimSpace(req.URL)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if req.IsExternalScheme || (scheme != "http" && scheme != "https" && scheme != "about" && scheme != "blob" && scheme != "data") {
		if scheme == "file" {
			return false
		}
		// Never allow restricted tabs to trigger OS external handlers.
		if kind == webTabNormal && req.IsMainFrame && isAllowedExternalSchemeURL(raw) && m.post != nil {
			m.post(func() { m.confirmExternalScheme(raw) })
		}
		return false
	}
	if scheme == "about" {
		return strings.EqualFold(raw, "about:blank")
	}
	if scheme == "http" || scheme == "https" {
		host := u.Hostname()
		// Defense in depth: block literal loopback on remote nodes and restricted profiles.
		if (!local || kind != webTabNormal) && webproxy.IsLiteralLoopback(host) {
			return false
		}
		// Never allow navigating to another node's synthetic host.
		if webproxy.IsSyntheticHost(host) && !webproxy.MatchesSyntheticHost(host, nodeID) {
			return false
		}
	}
	return true
}

// checkWebCertError runs off the UI thread when TLS validation fails for host.
// It asks the user on the UI thread for an explicit one-time exception (fail-closed
// on timeout, tab close, or cancel).
func (m *model) checkWebCertError(wt *webTab, host string, certErr error) bool {
	if wt == nil || m == nil || m.post == nil {
		return false
	}
	canon := webproxy.CanonicalHost(host)
	if canon == "" {
		return false
	}
	if wt.isCertAllowed(canon) {
		return true
	}
	errMsg := ""
	if certErr != nil {
		errMsg = certErr.Error()
	}
	respCh := make(chan bool, 1)
	var once sync.Once
	respond := func(allow bool) {
		once.Do(func() {
			if allow {
				wt.allowCertHost(canon)
			}
			signal.Set(wt.CertPrompt, nil)
			respCh <- allow
		})
	}
	m.post(func() {
		select {
		case <-wt.closedCh:
			respond(false)
			return
		default:
		}
		signal.Set(wt.CertPrompt, &certChallenge{
			Host:    canon,
			Err:     errMsg,
			respond: respond,
		})
	})

	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case allow := <-respCh:
		return allow
	case <-wt.closedCh:
		return false
	case <-timer.C:
		m.post(func() {
			if cur := signal.Peek(wt.CertPrompt); cur != nil && cur.Host == canon {
				signal.Set(wt.CertPrompt, nil)
			}
		})
		return false
	}
}

func (m *model) adoptWebPopup(parent *webTab, childCtrl *ggui.WebViewController, popupURL string) {
	if m == nil || parent == nil || childCtrl == nil {
		if childCtrl != nil {
			childCtrl.Close()
		}
		return
	}
	id := newWebTabID()
	info := webTabInfo{
		ID:           id,
		Kind:         parent.Info.Kind,
		OriginNode:   parent.Info.OriginNode,
		RawURL:       popupURL,
		ProjectKey:   parent.Info.ProjectKey,
		Root:         parent.Info.Root,
		OwnerSession: parent.Info.OwnerSession,
		LayoutKey:    parent.Info.LayoutKey,
		HasOpener:    true,
	}
	child := &webTab{
		ID:         id,
		Info:       info,
		Ctrl:       childCtrl,
		Proxy:      parent.Proxy,
		OwnedProxy: false,
		AddrText:   ggui.State(popupURL),
		Editing:    ggui.State(false),
		CertPrompt: ggui.State((*certChallenge)(nil)),
		LastActive: m.web.clock(),
		closedCh:   make(chan struct{}),
	}
	parent.Children = append(parent.Children, id)
	m.registerWebTab(child)
	m.showTab(id)
	m.syncWebTabMetadata(parent)
}

// openWebTab creates and opens a new logical browser tab in the workspace.
func (m *model) openWebTab(opts webTabOptions) string {
	if m == nil {
		return ""
	}
	if opts.Kind == "" {
		opts.Kind = webTabNormal
	}
	if opts.Root.Path == "" {
		opts.Root = signal.Untrack(m.filesRoot)
	}
	if opts.ProjectKey == "" {
		if sc := signal.Peek(m.chrome.Scope); sc.Section != "" {
			opts.ProjectKey = sc.Section
		}
	}
	if opts.Kind == webTabNormal {
		// This machine by no name: a window started again restores the tab,
		// on the same store of cookies, before it knows its node's.
		opts.OriginNode = m.sessions.remoteID(opts.OriginNode)
	}
	targetURL := m.rewriteForNode(opts.URL, opts.OriginNode, opts.Kind)

	// Fail closed for remote loopback when the remote node cannot be reached.
	// A tab restored is kept all the same: its proxy fails closed for it.
	unreached := false
	if targetURL != "" && !m.onThisMachine(opts.OriginNode) {
		if u, err := url.Parse(targetURL); err == nil && webproxy.MatchesSyntheticHost(u.Hostname(), opts.OriginNode) {
			err := m.canReachRemoteNode(opts.OriginNode)
			unreached = err != nil
			if unreached && !opts.Restored {
				where := nodeName(m.sessions.peekNodes(), opts.OriginNode)
				if m.toaster != nil {
					m.toaster.Push(ui.Toast(Tf("Could not reach %s", cmp.Or(where, opts.OriginNode)), nodeErr(err)).Destructive())
				}
				return ""
			}
		}
	}

	srv, ownedProxy, err := m.ensureWebProxy(opts.OriginNode, opts.Kind, opts.AllowedPorts, opts.AllowExternal)
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not start browser proxy"), err.Error()).Destructive())
		}
		return ""
	}

	layoutKey := opts.LayoutKey
	if layoutKey == "" {
		if opts.TargetWindow != nil {
			layoutKey = opts.TargetWindow.peekLayoutKey()
		} else {
			layoutKey = m.ws.layoutKey
		}
	}

	id := newWebTabID()
	info := webTabInfo{
		ID:           id,
		Kind:         opts.Kind,
		OriginNode:   opts.OriginNode,
		RawURL:       targetURL,
		ProjectKey:   opts.ProjectKey,
		Root:         opts.Root,
		OwnerSession: opts.OwnerSession,
		LayoutKey:    layoutKey,
	}
	wt := &webTab{
		ID:         id,
		Info:       info,
		Proxy:      srv,
		OwnedProxy: ownedProxy,
		AddrText:   ggui.State(targetURL),
		Editing:    ggui.State(false),
		CertPrompt: ggui.State((*certChallenge)(nil)),
		LastActive: m.web.clock(),
		closedCh:   make(chan struct{}),
		unreached:  unreached,
	}
	wt.Ctrl = ggui.NewWebViewController(m.makeWebViewConfig(wt, opts.Kind, opts.OriginNode, srv))
	m.registerWebTab(wt)

	if opts.InlineOnly {
		// Docked inside the owning agent's Chat UI rather than opening a
		// separate workspace tab.
	} else if opts.TargetWindow != nil {
		if opts.TargetWindow.sidebarPage != nil && signal.Peek(opts.TargetWindow.sidebarPage) != "" {
			signal.Set(opts.TargetWindow.sidebarPage, "")
		}
		focus := m.activateTabInKey(layoutKey, signal.Peek(opts.TargetWindow.focusGroup), id)
		if opts.TargetWindow.focusGroup != nil {
			signal.Set(opts.TargetWindow.focusGroup, focus)
		}
	} else if layoutKey != m.ws.layoutKey {
		m.insertTabInStoredLayout(layoutKey, id, !opts.Background)
	} else if opts.Background {
		m.editLayout(func(root *layoutNode) int {
			g := root.group(m.layout.peekFocusGroup())
			if g == nil {
				g = root.groups()[0]
			}
			if !slices.Contains(g.Tabs, id) {
				g.Tabs = append(g.Tabs, id)
			}
			if g.Active == "" {
				g.Active = id
			}
			return g.ID
		})
	} else {
		m.showTab(id)
	}

	m.enforceWebTabDiscard(m.web.clock())
	if !opts.NoPersist && opts.Kind == webTabNormal {
		m.saveBrowserTabs()
	}
	return id
}

func (m *model) insertTabInStoredLayout(key, id string, activate bool) {
	root := m.ws.layouts[key]
	if root == nil {
		root = newLayout()
		m.ws.layouts[key] = root
	}
	g := root.groups()[0]
	if !slices.Contains(g.Tabs, id) {
		g.Tabs = append(g.Tabs, id)
	}
	if activate || g.Active == "" {
		g.Active = id
	}
}

func (m *model) registerWebTab(wt *webTab) {
	if m.layout.webTabs == nil {
		m.layout.webTabs = map[string]*webTab{}
	}
	m.layout.webTabs[wt.ID] = wt
	signal.Update(m.layout.WebTabs, func(v map[string]webTabInfo) map[string]webTabInfo {
		v = maps.Clone(v)
		v[wt.ID] = wt.Info
		return v
	})
}

func (m *model) syncWebTabMetadata(wt *webTab) {
	if m == nil || wt == nil || m.layout.webTabs[wt.ID] != wt {
		return
	}
	if wt.Ctrl != nil {
		if u := signal.Peek(wt.Ctrl.URL()); u != "" {
			wt.Info.RawURL = u
		}
		if t := signal.Peek(wt.Ctrl.Title()); t != "" {
			wt.Info.Title = t
		}
		wt.Info.HasOpener = wt.Ctrl.HasOpener()
	}
	signal.Update(m.layout.WebTabs, func(v map[string]webTabInfo) map[string]webTabInfo {
		if cur, ok := v[wt.ID]; ok && cur == wt.Info {
			return v
		}
		v = maps.Clone(v)
		v[wt.ID] = wt.Info
		return v
	})
}

// navigateWebTab submits user-entered text or a URL to wt.
func (m *model) navigateWebTab(wt *webTab, rawInput string) {
	if m == nil || wt == nil || wt.Ctrl == nil {
		return
	}
	normalized, err := webproxy.NormalizeAddressInput(rawInput)
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Invalid address"), err.Error()).Destructive())
		}
		return
	}
	target := m.rewriteForNode(normalized, wt.Info.OriginNode, wt.Info.Kind)
	wt.LastActive = m.web.clock()
	wt.Info.RawURL = target
	signal.Set(wt.AddrText, target)
	signal.Set(wt.Editing, false)
	m.syncWebTabMetadata(wt)
	wt.Ctrl.LoadURL(target)
	if wt.Info.Kind == webTabNormal {
		m.saveBrowserTabs()
	}
}

// closeWebTab permanently closes a logical browser tab in the active workspace.
func (m *model) closeWebTab(id string) {
	m.closeWebTabIn(nil, m.ws.layoutKey, id)
}

// closeWebTabIn removes browser tab id from key (or sw) and permanently closes
// its WebViewController once no workspace layout references it.
func (m *model) closeWebTabIn(sw *spaceWindowState, key, id string) {
	if sw != nil {
		m.closeTabInKey(sw.peekLayoutKey(), id)
	} else if key != "" && key != m.ws.layoutKey {
		m.closeTabInKey(key, id)
	} else {
		m.closeTab(id)
	}
	if slices.Contains(m.allTabs(), id) {
		return
	}
	wt := m.layout.webTabs[id]
	delete(m.layout.webTabs, id)
	signal.Update(m.layout.WebTabs, func(v map[string]webTabInfo) map[string]webTabInfo {
		if _, has := v[id]; !has {
			return v
		}
		v = maps.Clone(v)
		delete(v, id)
		return v
	})
	if wt != nil {
		kind := wt.Info.Kind
		ownerSess := wt.Info.OwnerSession
		wt.close()
		if ownerSess != "" {
			m.syncSessionBrowserAfterClose(ownerSess, id)
		}
		if kind == webTabNormal {
			m.saveBrowserTabs()
		}
	}
}

// suspendGonePages stops the pages in the layouts of spaces that are gone,
// deleted here or on another node: nothing shows them, and their scripts,
// connections and sound would go on. A space that comes back, as an undo
// brings it, has them again, loaded anew.
func (m *model) suspendGonePages() {
	set := m.spacesNow()
	type page struct {
		key string
		wt  *webTab
	}
	var gone []page
	collect := func(key string, root *layoutNode) {
		if !set.lacks(key) {
			return
		}
		for _, g := range root.groups() {
			for _, id := range g.Tabs {
				if wt := m.layout.webTab(id); wt != nil {
					gone = append(gone, page{key, wt})
				}
			}
		}
	}
	collect(m.ws.layoutKey, m.layout.peekTree())
	for key, root := range m.ws.layouts {
		collect(key, root)
	}
	for _, p := range gone {
		// A page and the popup it opened hold on to each other, and cannot
		// be suspended: they close.
		if !p.wt.Ctrl.Suspend() {
			m.closeWebTabIn(nil, p.key, p.wt.ID)
		}
	}
}

// keepPagesOf has browser-tabs.json hold the pages of space, or, as it is
// deleted here, not.
func (m *model) keepPagesOf(space string, keep bool) {
	if keep {
		delete(m.web.deleted, space)
	} else {
		m.web.deleted[space] = true
	}
	for _, wt := range m.layout.webTabs {
		if keySpace(m.webTabLayout(wt)) == space {
			m.saveBrowserTabs()
			return
		}
	}
}

// webTabLayout is the key of the layout wt is in.
func (m *model) webTabLayout(wt *webTab) string {
	return cmp.Or(m.findLayoutOfTab(wt.ID), wt.Info.LayoutKey)
}

// closeAllWebTabs tears down every live logical browser tab on app shutdown.
func (m *model) closeAllWebTabs() {
	if m == nil {
		return
	}
	// Persist normal user tabs BEFORE closing controllers.
	m.saveBrowserTabsSync()
	for id, wt := range m.layout.webTabs {
		wt.close()
		delete(m.layout.webTabs, id)
	}
	if m.web != nil {
		m.web.closeAll()
	}
}

// touchWebTab marks id as recently active and applies the Tab Discard policy.
func (m *model) touchWebTab(id string) {
	if wt := m.layout.webTab(id); wt != nil {
		wt.LastActive = m.web.clock()
		m.enforceWebTabDiscard(wt.LastActive)
	}
}

// visibleWebTabs returns the set of browser tab IDs currently active in any
// visible pane of the main window, detached pane windows, or Space windows.
func (m *model) visibleWebTabs() map[string]bool {
	vis := map[string]bool{}
	collect := func(root *layoutNode) {
		if root == nil {
			return
		}
		for _, g := range root.groups() {
			if isWebTab(g.Active) {
				vis[g.Active] = true
			} else if isSessionTab(g.Active) {
				if cs := m.sessions.chats[g.Active]; cs != nil && cs.browser != nil && signal.Peek(cs.browser.open) {
					if bid := signal.Peek(cs.browser.activeTab); bid != "" {
						vis[bid] = true
					}
				}
			}
		}
	}
	collect(m.layout.peekTree())
	for _, sw := range m.layout.spaceWindows {
		collect(m.peekLayoutForKey(sw.peekLayoutKey()))
	}
	for ref := range signal.Peek(m.layout.DetachedPanes) {
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && isWebTab(g.Active) {
			vis[g.Active] = true
		}
	}
	return vis
}

// enforceWebTabDiscard suspends inactive browser tabs that have been idle for
// webTabIdleDiscard or exceed the webTabMaxActive limit, while always sparing
// visible tabs and tabs with active window.opener / open child popups.
func (m *model) enforceWebTabDiscard(now time.Time) {
	if m == nil || len(m.layout.webTabs) == 0 {
		return
	}
	vis := m.visibleWebTabs()
	var activeCount int
	var candidates []*webTab

	for _, wt := range m.layout.webTabs {
		if wt == nil || wt.Ctrl == nil || wt.Ctrl.Closed() || wt.Ctrl.Suspended() {
			continue
		}
		activeCount++
		if vis[wt.ID] || wt.Ctrl.HasOpener() || wt.Info.HasOpener {
			continue
		}
		if !wt.LastActive.IsZero() && now.Sub(wt.LastActive) >= webTabIdleDiscard {
			if wt.Ctrl.Suspend() {
				activeCount--
				continue
			}
		}
		candidates = append(candidates, wt)
	}

	if activeCount <= webTabMaxActive || len(candidates) == 0 {
		return
	}
	slices.SortFunc(candidates, func(a, b *webTab) int {
		if a.LastActive.Before(b.LastActive) {
			return -1
		}
		if a.LastActive.After(b.LastActive) {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, wt := range candidates {
		if activeCount <= webTabMaxActive {
			break
		}
		if wt.Ctrl.Suspend() {
			activeCount--
		}
	}
}

// Local browser-tabs.json persistence ----------------------------------------

type persistedBrowserTab struct {
	URL        string   `json:"url"`
	Title      string   `json:"title,omitempty"`
	OriginNode string   `json:"origin_node,omitempty"`
	ProjectKey string   `json:"project_key,omitempty"`
	Root       fileRoot `json:"root,omitempty"`
	LayoutKey  string   `json:"layout_key,omitempty"`
}

type persistedBrowserState struct {
	Version int                   `json:"version"`
	Tabs    []persistedBrowserTab `json:"tabs"`
}

func (m *model) buildPersistedBrowserState() persistedBrowserState {
	tabs := slices.Clone(m.web.unopened)
	set := m.spacesNow()
	for _, wt := range m.layout.webTabs {
		if wt == nil || wt.Info.Kind != webTabNormal {
			continue // never persist agent-verify or artifact tabs
		}
		key := m.webTabLayout(wt)
		if m.web.deleted[keySpace(key)] && set.lacks(key) {
			continue
		}
		rawURL := wt.Info.RawURL
		if wt.Ctrl != nil {
			if cur := signal.Peek(wt.Ctrl.URL()); cur != "" {
				rawURL = cur
			}
		}
		clean, ok := webproxy.SanitizeURLForPersistence(rawURL)
		if !ok {
			continue
		}
		title := wt.Info.Title
		if wt.Ctrl != nil {
			if t := signal.Peek(wt.Ctrl.Title()); t != "" {
				title = t
			}
		}
		tabs = append(tabs, persistedBrowserTab{
			URL:        clean,
			Title:      title,
			OriginNode: wt.Info.OriginNode,
			ProjectKey: wt.Info.ProjectKey,
			Root:       wt.Info.Root,
			LayoutKey:  key,
		})
	}
	slices.SortFunc(tabs, func(a, b persistedBrowserTab) int {
		return cmp.Or(strings.Compare(a.LayoutKey, b.LayoutKey), strings.Compare(a.URL, b.URL))
	})
	return persistedBrowserState{Version: 1, Tabs: tabs}
}

func (m *model) saveBrowserTabs() {
	if m == nil || m.web == nil || m.web.path == "" {
		return
	}
	body, err := json.MarshalIndent(m.buildPersistedBrowserState(), "", "  ")
	if err != nil {
		return
	}
	m.web.writer.write(m.web.path, body)
}

func (m *model) saveBrowserTabsSync() {
	if m == nil || m.web == nil {
		return
	}
	m.saveBrowserTabs()
	m.web.writer.wait()
}

// restoreBrowserTabs restores saved normal user browser tabs from local
// $MAKO_HOME/browser-tabs.json (never touching WorkspaceState CRDT). None is
// lost for what the window does not know yet: the pages of nodes not reached
// load once they are, and one whose space is gone goes to the layout shown.
func (m *model) restoreBrowserTabs() {
	if m == nil {
		return
	}
	path, err := configFile(browserTabsFile)
	if err != nil {
		return
	}
	var st persistedBrowserState
	_, _ = m.web.writer.load(path, &st) // what reads of it is restored; see tellUnread
	m.web.path = path
	set := m.spacesNow()
	for _, pt := range st.Tabs {
		clean, ok := webproxy.SanitizeURLForPersistence(pt.URL)
		if !ok {
			continue
		}
		if pt.LayoutKey != "" && set.lacks(pt.LayoutKey) {
			pt.LayoutKey = m.ws.layoutKey
		}
		id := m.openWebTab(webTabOptions{
			URL:        clean,
			Kind:       webTabNormal,
			OriginNode: pt.OriginNode,
			ProjectKey: pt.ProjectKey,
			Root:       pt.Root,
			LayoutKey:  pt.LayoutKey,
			Background: true,
			NoPersist:  true,
			Restored:   true,
		})
		if id == "" {
			m.web.unopened = append(m.web.unopened, pt)
			continue
		}
		if wt := m.layout.webTab(id); wt != nil && pt.Title != "" {
			wt.Info.Title = pt.Title
			m.syncWebTabMetadata(wt)
		}
	}
}

// openWebTabExternally opens the tab's current URL in the OS browser when
// permitted: NEVER allowed for restricted (agent-verify/artifact) tabs, and
// for remote synthetic loopback URLs tunnels via m.forward (fail-closed if
// unreachable, never leaking remote localhost to the local machine).
func (m *model) openWebTabExternally(wt *webTab) {
	if m == nil || wt == nil {
		return
	}
	if wt.Info.Kind != webTabNormal {
		return // restricted tabs must never escape to external browser
	}
	raw := wt.Info.RawURL
	if wt.Ctrl != nil {
		if cur := signal.Peek(wt.Ctrl.URL()); cur != "" {
			raw = cur
		}
	}
	if raw == "" {
		return
	}
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	host := u.Hostname()
	if !m.onThisMachine(wt.Info.OriginNode) && (webproxy.MatchesSyntheticHost(host, wt.Info.OriginNode) || openforward.IsLoopbackHost(host)) {
		port := webPort(u)
		if port == 0 {
			return
		}
		// Remote node loopback: forward explicitly and fail closed on error.
		m.forward(wt.Info.OriginNode, port, func(t tunnelInfo) {
			ext := *u
			ext.Host = fmt.Sprintf("localhost:%d", t.Local)
			m.openSafeExternal(ext.String())
		})
		return
	}
	if openforward.IsSafeRemoteURL(raw) {
		m.openSafeExternal(raw)
	}
}
