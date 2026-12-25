package gui

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/mesh/webproxy"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	defaultSnapshotMaxElements = 150
	maxSnapshotMaxElements     = 500
	agentWebViewWaitTimeout    = 3 * time.Second
)

// handleBrowserAction executes a daemon-authorized agent browser MCP request.
// It MUST run off the UI goroutine so EvalJS and Snapshot never deadlock the
// ggui frame loop; all GUI state reads/mutations are marshaled via runOnUI.
func (m *model) handleBrowserAction(ctx context.Context, rawJSON string) (string, error) {
	var req protocol.BrowserActionRequest
	if err := json.Unmarshal([]byte(rawJSON), &req); err != nil {
		return "", fmt.Errorf("invalid browser action payload: %w", err)
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		return "", errors.New("browser action requires a session_id")
	}

	var (
		resp protocol.BrowserActionResponse
		err  error
	)
	switch strings.ToLower(strings.TrimSpace(req.Op)) {
	case "tabs":
		resp, err = m.agentBrowserTabs(ctx, req)
	case "navigate":
		resp, err = m.agentBrowserNavigate(ctx, req)
	case "snapshot":
		resp, err = m.agentBrowserSnapshot(ctx, req)
	case "click":
		resp, err = m.agentBrowserClick(ctx, req)
	case "type":
		resp, err = m.agentBrowserType(ctx, req)
	case "press_key":
		resp, err = m.agentBrowserPressKey(ctx, req)
	case "evaluate":
		resp, err = m.agentBrowserEvaluate(ctx, req)
	case "screenshot":
		resp, err = m.agentBrowserScreenshot(ctx, req)
	case "console_messages":
		resp, err = m.agentBrowserConsoleMessages(ctx, req)
	default:
		return "", fmt.Errorf("unsupported browser action op %q", req.Op)
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (m *model) runOnUI(ctx context.Context, fn func() error) error {
	if m.post == nil {
		return fn()
	}
	done := make(chan error, 1)
	m.post(func() {
		done <- fn()
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func normalizeWebTabID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, webTabPrefix) {
		return s
	}
	return webTabPrefix + s
}

// findAgentWebTabLocked returns the live agent-owned browser tab matching
// (sessionID, tabID), or the most-recently-active tab owned by sessionID when
// tabID is empty. UI goroutine only.
func (m *model) findAgentWebTabLocked(sessionID, tabID string) (*webTab, error) {
	if tabID != "" {
		norm := normalizeWebTabID(tabID)
		wt := m.layout.webTab(norm)
		if wt == nil || wt.Info.Kind != webTabAgentVerify || wt.Info.OwnerSession != sessionID {
			return nil, fmt.Errorf("browser tab %q not found for this session", tabID)
		}
		return wt, nil
	}
	var best *webTab
	for _, wt := range m.layout.webTabs {
		if wt == nil || wt.Info.Kind != webTabAgentVerify || wt.Info.OwnerSession != sessionID {
			continue
		}
		if wt.Ctrl != nil && wt.Ctrl.Closed() {
			continue
		}
		if best == nil || wt.LastActive.After(best.LastActive) || (wt.LastActive.Equal(best.LastActive) && wt.ID > best.ID) {
			best = wt
		}
	}
	if best == nil {
		return nil, errors.New("no browser tab is open for this session; call browser_navigate or browser_tabs(action=\"open\") first")
	}
	return best, nil
}

func (m *model) listAgentWebTabsLocked(sessionID string) []protocol.BrowserTabSummary {
	active := m.layout.peekActiveTab()
	var list []*webTab
	for _, wt := range m.layout.webTabs {
		if wt == nil || wt.Info.Kind != webTabAgentVerify || wt.Info.OwnerSession != sessionID {
			continue
		}
		if wt.Ctrl != nil && wt.Ctrl.Closed() {
			continue
		}
		list = append(list, wt)
	}
	slices.SortFunc(list, func(a, b *webTab) int {
		if a.LastActive.After(b.LastActive) {
			return -1
		}
		if a.LastActive.Before(b.LastActive) {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	out := make([]protocol.BrowserTabSummary, 0, len(list))
	for _, wt := range list {
		out = append(out, summarizeWebTabLocked(wt, wt.ID == active))
	}
	return out
}

func summarizeWebTabLocked(wt *webTab, active bool) protocol.BrowserTabSummary {
	u := wt.Info.RawURL
	title := wt.Info.Title
	var loading bool
	if wt.Ctrl != nil {
		if cur := signal.Peek(wt.Ctrl.URL()); cur != "" {
			u = cur
		}
		if t := signal.Peek(wt.Ctrl.Title()); t != "" {
			title = t
		}
		loading = signal.Peek(wt.Ctrl.Loading())
	}
	return protocol.BrowserTabSummary{
		TabID:      wt.ID,
		URL:        u,
		Title:      title,
		OriginNode: wt.Info.OriginNode,
		Loading:    loading,
		Active:     active,
	}
}

func validateAgentBrowserURL(raw string) (string, int, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", 0, false, errors.New("url is required")
	}
	normalized, err := webproxy.NormalizeAddressInput(trimmed)
	if err != nil {
		return "", 0, false, err
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return "", 0, false, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", 0, false, fmt.Errorf("unsupported URL scheme %q (only http and https are allowed)", u.Scheme)
	}
	isLoopback := openforward.IsLoopbackHost(u.Hostname()) || webproxy.IsLiteralLoopback(u.Hostname())
	port := 0
	if isLoopback {
		port = webPort(u)
	}
	return u.String(), port, isLoopback, nil
}

func (m *model) openAgentVerifyTabLocked(sessionID, originNode, rawURL string, allowExternal bool) (*webTab, error) {
	var (
		cleanURL     string
		allowedPorts []int
	)
	if strings.TrimSpace(rawURL) != "" {
		u, port, isLoopback, err := validateAgentBrowserURL(rawURL)
		if err != nil {
			return nil, err
		}
		cleanURL = u
		if isLoopback && port > 0 {
			allowedPorts = []int{port}
		}
		if isLoopback && !m.onThisMachine(originNode) {
			if err := m.canReachRemoteNode(originNode); err != nil {
				return nil, fmt.Errorf("cannot reach node %s: %w", originNode, err)
			}
		}
	}

	var root fileRoot
	if s, ok := m.session(sessionID); ok {
		root = fileRoot{Node: s.GetNodeId(), Path: m.sessionRoot(s)}
		if originNode == "" {
			originNode = s.GetNodeId()
		}
	}

	id := m.openWebTab(webTabOptions{
		URL:           cleanURL,
		Kind:          webTabAgentVerify,
		OriginNode:    originNode,
		Root:          root,
		OwnerSession:  sessionID,
		AllowedPorts:  allowedPorts,
		AllowExternal: allowExternal,
		InlineOnly:    true,
		NoPersist:     true,
	})
	if id == "" {
		return nil, errors.New("failed to open agent browser tab")
	}
	wt := m.layout.webTab(id)
	if wt == nil {
		return nil, errors.New("agent browser tab closed immediately")
	}
	m.showSessionBrowser(sessionID, id)
	return wt, nil
}

func (m *model) agentBrowserTabs(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	action := strings.ToLower(strings.TrimSpace(cmp.Or(req.Action, "list")))
	var out protocol.BrowserActionResponse
	err := m.runOnUI(ctx, func() error {
		switch action {
		case "list":
			out.Tabs = m.listAgentWebTabsLocked(req.SessionID)
			return nil
		case "open":
			wt, err := m.openAgentVerifyTabLocked(req.SessionID, req.OriginNode, req.URL, true)
			if err != nil {
				return err
			}
			sum := summarizeWebTabLocked(wt, true)
			out.TabID, out.URL, out.Title, out.Loading = sum.TabID, sum.URL, sum.Title, sum.Loading
			out.Tabs = m.listAgentWebTabsLocked(req.SessionID)
			return nil
		case "select":
			wt, err := m.findAgentWebTabLocked(req.SessionID, req.TabID)
			if err != nil {
				return err
			}
			m.touchWebTab(wt.ID)
			if slices.Contains(m.allTabs(), wt.ID) {
				m.showTab(wt.ID)
			} else {
				m.showSessionBrowser(req.SessionID, wt.ID)
			}
			sum := summarizeWebTabLocked(wt, true)
			out.TabID, out.URL, out.Title, out.Loading = sum.TabID, sum.URL, sum.Title, sum.Loading
			out.Tabs = m.listAgentWebTabsLocked(req.SessionID)
			return nil
		case "close":
			wt, err := m.findAgentWebTabLocked(req.SessionID, req.TabID)
			if err != nil {
				return err
			}
			closedID := wt.ID
			m.closeWebTab(closedID)
			out.TabID = closedID
			out.Tabs = m.listAgentWebTabsLocked(req.SessionID)
			return nil
		default:
			return fmt.Errorf("unsupported tabs action %q (use list, open, select, or close)", action)
		}
	})
	return out, err
}

func (m *model) agentBrowserNavigate(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	action := strings.ToLower(strings.TrimSpace(cmp.Or(req.Action, "goto")))
	var (
		out  protocol.BrowserActionResponse
		ctrl *ggui.WebViewController
	)
	err := m.runOnUI(ctx, func() error {
		switch action {
		case "goto":
			cleanURL, port, isLoopback, err := validateAgentBrowserURL(req.URL)
			if err != nil {
				return err
			}
			wt, findErr := m.findAgentWebTabLocked(req.SessionID, req.TabID)
			if findErr != nil {
				if req.TabID != "" {
					return findErr
				}
				wt, err = m.openAgentVerifyTabLocked(req.SessionID, req.OriginNode, cleanURL, true)
				if err != nil {
					return err
				}
			} else {
				if isLoopback && port > 0 && wt.Proxy != nil {
					wt.Proxy.AllowPort(port)
				}
				if isLoopback && !m.onThisMachine(wt.Info.OriginNode) {
					if err := m.canReachRemoteNode(wt.Info.OriginNode); err != nil {
						return fmt.Errorf("cannot reach node %s: %w", wt.Info.OriginNode, err)
					}
				}
				m.navigateWebTab(wt, cleanURL)
				if slices.Contains(m.allTabs(), wt.ID) {
					m.showTab(wt.ID)
				} else {
					m.showSessionBrowser(req.SessionID, wt.ID)
				}
			}
			ctrl = wt.Ctrl
			sum := summarizeWebTabLocked(wt, true)
			out.TabID, out.URL, out.Title, out.Loading = sum.TabID, sum.URL, sum.Title, sum.Loading
			return nil

		case "back", "forward", "reload":
			wt, err := m.findAgentWebTabLocked(req.SessionID, req.TabID)
			if err != nil {
				return err
			}
			m.touchWebTab(wt.ID)
			switch action {
			case "back":
				wt.Ctrl.Back()
			case "forward":
				wt.Ctrl.Forward()
			case "reload":
				wt.Ctrl.Reload()
			}
			ctrl = wt.Ctrl
			sum := summarizeWebTabLocked(wt, true)
			out.TabID, out.URL, out.Title, out.Loading = sum.TabID, sum.URL, sum.Title, sum.Loading
			return nil

		default:
			return fmt.Errorf("unsupported navigate action %q (use goto, back, forward, or reload)", action)
		}
	})
	if err != nil {
		return out, err
	}

	// Best-effort brief settle so page metadata & console hook are ready for follow-up tools.
	if ctrl != nil && m.waitWebViewSettled(ctx, ctrl, 1500*time.Millisecond) {
		_, _ = ctrl.EvalJS(ctx, agentConsoleHookJS)
		_ = m.runOnUI(ctx, func() error {
			if wt := m.layout.webTab(out.TabID); wt != nil {
				sum := summarizeWebTabLocked(wt, true)
				out.URL, out.Title, out.Loading = sum.URL, sum.Title, sum.Loading
			}
			return nil
		})
	}
	return out, nil
}

func (m *model) resolveAgentCtrl(ctx context.Context, sessionID, tabID string) (string, *ggui.WebViewController, error) {
	var (
		resolvedID string
		ctrl       *ggui.WebViewController
	)
	err := m.runOnUI(ctx, func() error {
		wt, err := m.findAgentWebTabLocked(sessionID, tabID)
		if err != nil {
			return err
		}
		m.touchWebTab(wt.ID)
		resolvedID = wt.ID
		ctrl = wt.Ctrl
		return nil
	})
	return resolvedID, ctrl, err
}

func (m *model) waitWebViewReady(ctx context.Context, ctrl *ggui.WebViewController, maxWait time.Duration) error {
	if ctrl == nil {
		return ggui.ErrWebViewUnavailable
	}
	deadline := time.Now().Add(maxWait)
	for {
		if ctrl.Closed() {
			return ggui.ErrWebViewClosed
		}
		var avail bool
		var lastErr string
		err := m.runOnUI(ctx, func() error {
			avail = signal.Peek(ctrl.Available())
			lastErr = signal.Peek(ctrl.LastError())
			return nil
		})
		if err != nil {
			return err
		}
		if avail {
			return nil
		}
		if lastErr != "" {
			return errors.New(lastErr)
		}
		if time.Now().After(deadline) {
			return ggui.ErrWebViewUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m *model) waitWebViewSettled(ctx context.Context, ctrl *ggui.WebViewController, maxWait time.Duration) bool {
	if ctrl == nil {
		return false
	}
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if ctrl.Closed() {
			return false
		}
		var avail, loading bool
		if err := m.runOnUI(ctx, func() error {
			avail = signal.Peek(ctrl.Available())
			loading = signal.Peek(ctrl.Loading())
			return nil
		}); err != nil {
			return false
		}
		if avail && !loading {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return false
}

func (m *model) agentBrowserSnapshot(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	maxElems := req.MaxElements
	if maxElems <= 0 {
		maxElems = defaultSnapshotMaxElements
	}
	if maxElems > maxSnapshotMaxElements {
		maxElems = maxSnapshotMaxElements
	}
	script := fmt.Sprintf(agentSnapshotJSFormat, maxElems)
	raw, err := ctrl.EvalJS(ctx, script)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	var parsed struct {
		URL      string `json:"url"`
		Title    string `json:"title"`
		Snapshot string `json:"snapshot"`
	}
	// EvalJS returns a JSON-encoded completion value; unwrap string or object.
	var asStr string
	if json.Unmarshal([]byte(raw), &asStr) == nil {
		_ = json.Unmarshal([]byte(asStr), &parsed)
	} else {
		_ = json.Unmarshal([]byte(raw), &parsed)
	}
	return protocol.BrowserActionResponse{
		TabID:    tabID,
		URL:      parsed.URL,
		Title:    parsed.Title,
		Snapshot: cmp.Or(parsed.Snapshot, raw),
	}, nil
}

func (m *model) agentBrowserClick(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	if strings.TrimSpace(req.Ref) == "" && strings.TrimSpace(req.Selector) == "" {
		return protocol.BrowserActionResponse{}, errors.New("click requires ref or selector")
	}
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	refJSON, _ := json.Marshal(strings.TrimSpace(req.Ref))
	selJSON, _ := json.Marshal(strings.TrimSpace(req.Selector))
	raw, err := ctrl.EvalJS(ctx, fmt.Sprintf(agentClickJSFormat, refJSON, selJSON))
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	return parseActionEvalResp(tabID, raw)
}

func (m *model) agentBrowserType(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	if strings.TrimSpace(req.Ref) == "" && strings.TrimSpace(req.Selector) == "" {
		return protocol.BrowserActionResponse{}, errors.New("type requires ref or selector")
	}
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	refJSON, _ := json.Marshal(strings.TrimSpace(req.Ref))
	selJSON, _ := json.Marshal(strings.TrimSpace(req.Selector))
	txtJSON, _ := json.Marshal(req.Text)
	raw, err := ctrl.EvalJS(ctx, fmt.Sprintf(agentTypeJSFormat, refJSON, selJSON, txtJSON, req.Clear, req.Submit))
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	return parseActionEvalResp(tabID, raw)
}

func (m *model) agentBrowserPressKey(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	key := strings.TrimSpace(req.Key)
	if key == "" {
		return protocol.BrowserActionResponse{}, errors.New("press_key requires key")
	}
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	refJSON, _ := json.Marshal(strings.TrimSpace(req.Ref))
	keyJSON, _ := json.Marshal(key)
	raw, err := ctrl.EvalJS(ctx, fmt.Sprintf(agentPressKeyJSFormat, refJSON, keyJSON))
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	return parseActionEvalResp(tabID, raw)
}

func (m *model) agentBrowserEvaluate(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	script := strings.TrimSpace(req.Script)
	if script == "" {
		return protocol.BrowserActionResponse{}, errors.New("evaluate requires script")
	}
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	raw, err := ctrl.EvalJS(ctx, script)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	var curURL, curTitle string
	_ = m.runOnUI(ctx, func() error {
		curURL = signal.Peek(ctrl.URL())
		curTitle = signal.Peek(ctrl.Title())
		return nil
	})
	return protocol.BrowserActionResponse{
		TabID:  tabID,
		URL:    curURL,
		Title:  curTitle,
		Result: raw,
	}, nil
}

func (m *model) agentBrowserScreenshot(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	img, err := ctrl.Snapshot(ctx)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if img == nil {
		return protocol.BrowserActionResponse{}, errors.New("screenshot returned empty image")
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return protocol.BrowserActionResponse{}, fmt.Errorf("encode screenshot png: %w", err)
	}
	var curURL, curTitle string
	_ = m.runOnUI(ctx, func() error {
		curURL = signal.Peek(ctrl.URL())
		curTitle = signal.Peek(ctrl.Title())
		return nil
	})
	return protocol.BrowserActionResponse{
		TabID:       tabID,
		URL:         curURL,
		Title:       curTitle,
		ImageBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		Width:       img.Bounds().Dx(),
		Height:      img.Bounds().Dy(),
	}, nil
}

func (m *model) agentBrowserConsoleMessages(ctx context.Context, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	tabID, ctrl, err := m.resolveAgentCtrl(ctx, req.SessionID, req.TabID)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	if err := m.waitWebViewReady(ctx, ctrl, agentWebViewWaitTimeout); err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	levelJSON, _ := json.Marshal(strings.ToLower(strings.TrimSpace(req.Level)))
	raw, err := ctrl.EvalJS(ctx, fmt.Sprintf(agentReadConsoleJSFormat, levelJSON, req.Clear))
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	var parsed struct {
		URL      string                         `json:"url"`
		Title    string                         `json:"title"`
		Messages []protocol.BrowserConsoleEntry `json:"messages"`
	}
	var asStr string
	if json.Unmarshal([]byte(raw), &asStr) == nil {
		_ = json.Unmarshal([]byte(asStr), &parsed)
	} else {
		_ = json.Unmarshal([]byte(raw), &parsed)
	}
	return protocol.BrowserActionResponse{
		TabID:    tabID,
		URL:      parsed.URL,
		Title:    parsed.Title,
		Messages: parsed.Messages,
	}, nil
}

func parseActionEvalResp(tabID, raw string) (protocol.BrowserActionResponse, error) {
	var parsed struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		URL    string `json:"url"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	var asStr string
	if json.Unmarshal([]byte(raw), &asStr) == nil {
		_ = json.Unmarshal([]byte(asStr), &parsed)
	} else {
		_ = json.Unmarshal([]byte(raw), &parsed)
	}
	if parsed.Error != "" {
		return protocol.BrowserActionResponse{}, errors.New(parsed.Error)
	}
	return protocol.BrowserActionResponse{
		TabID:  tabID,
		URL:    parsed.URL,
		Title:  parsed.Title,
		Result: cmp.Or(parsed.Detail, raw),
	}, nil
}

// Agent UI embedded browser hosting (show_ui kind:"browser") -----------------

func agentBlockSessionID(block string) string {
	rest, ok := strings.CutPrefix(block, "agent:")
	if !ok {
		return ""
	}
	sid, _, _ := strings.Cut(rest, "/")
	return sid
}

// renderBlockBrowser hosts a live sandboxed WebView inside an Agent UI or
// plugin block node ({kind: "browser", url, tabId, height, variant}).
func (m *model) renderBlockBrowser(block, nodeID, rawURL, tabID, variant string, height float64) ggui.Widget {
	if m == nil || m.web == nil {
		return widget.EmptyBox()
	}
	if height <= 0 {
		height = 420
	}
	minimal := variant == "minimal"
	sessionID := agentBlockSessionID(block)

	// 1. If tabID is provided inside an agent block, bind directly to the
	// session-owned live agent browser tab (strict ownership check: never
	// expose user tabs or another session's tabs).
	if tabID != "" && sessionID != "" {
		if wt, err := m.findAgentWebTabLocked(sessionID, tabID); err == nil && wt != nil {
			return m.embeddedWebTab(block, wt, minimal, height)
		}
	}

	// 2. Otherwise lazily allocate/reuse a block-scoped isolated webTab.
	key := block + "\x00" + nodeID
	wt := m.ensureBlockBrowserTab(key, block, sessionID, rawURL)
	if wt == nil {
		return widget.Box(widget.Center(muted(widget.Text(T("Browser unavailable")).Size(12.5)))).
			Height(height).Radius(8).Fill(skin.Surface1).Border(1, skin.Border)
	}
	return widget.Box(browserSurfaceViewWithMode(m, wt, true, minimal)).
		Height(height).Radius(8).Border(1, skin.Border)
}

// blockShowingWebTab is the agent's block in sight that shows the browser tab
// id, or "". The tab is one native view, which cannot be drawn in two places:
// that block has it, rather than the browser beside the session. Reactive.
func (m *model) blockShowingWebTab(id string) string {
	for _, block := range signal.Get(m.web.embeds)[id] {
		if m.blockShown(block) {
			return block
		}
	}
	return ""
}

// embeddedWebTab draws an agent's browser tab in its block, unless the tab
// stands in the workspace.
func (m *model) embeddedWebTab(block string, wt *webTab, minimal bool, height float64) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		hold := func(change func([]string) []string) {
			signal.Update(m.web.embeds, func(v map[string][]string) map[string][]string {
				v = maps.Clone(v)
				if v[wt.ID] = change(slices.Clone(v[wt.ID])); len(v[wt.ID]) == 0 {
					delete(v, wt.ID)
				}
				return v
			})
		}
		build.Effect(func(ggui.Read) ggui.Cleanup {
			hold(func(blocks []string) []string { return append(blocks, block) })
			return func() {
				hold(func(blocks []string) []string {
					if i := slices.Index(blocks, block); i >= 0 {
						return slices.Delete(blocks, i, i+1)
					}
					return blocks
				})
			}
		})
		inTab := ggui.Derived(func(read ggui.Read) bool { return slices.Contains(read.Get(m.layout.Tabs), wt.ID) })
		here := ggui.Derived(func(ggui.Read) bool { return m.blockShowingWebTab(wt.ID) == block })
		return ggui.View(inTab, func(inTab bool) ggui.Widget {
			if inTab {
				return webViewElsewhere(height, func() { m.closeTab(wt.ID) })
			}
			return widget.Box(ggui.If(here, func() ggui.Widget {
				return browserSurfaceViewWithMode(m, wt, true, minimal)
			})).Height(height).Radius(8).Border(1, skin.Border)
		})
	})
}

// webViewElsewhere stands in a block for its web view while the main area
// has it, with a button that takes it back.
func webViewElsewhere(height float64, take func()) ggui.Widget {
	return widget.Box(widget.Center(widget.Column(
		muted(widget.Text(T("Open in the main area.")).Size(12.5)),
		ui.Button(T("Show here"), func(ggui.UI) { take() }).Outline(),
	).Gap(10).Align(widget.AlignCenter))).Height(height)
}

func (m *model) ensureBlockBrowserTab(key, block, sessionID, rawURL string) *webTab {
	if m.web.blockTabs == nil {
		m.web.blockTabs = map[string]*webTab{}
	}
	var originNode string
	var root fileRoot
	if sessionID != "" {
		if s, ok := m.session(sessionID); ok {
			originNode = s.GetNodeId()
			root = fileRoot{Node: originNode, Path: m.sessionRoot(s)}
		}
	}

	var (
		targetURL    string
		allowedPorts []int
	)
	if strings.TrimSpace(rawURL) != "" {
		if clean, port, isLoopback, err := validateAgentBrowserURL(rawURL); err == nil {
			targetURL = m.rewriteForNode(clean, originNode, webTabAgentVerify)
			if isLoopback && port > 0 {
				allowedPorts = []int{port}
			}
		}
	}

	if existing, ok := m.web.blockTabs[key]; ok && existing != nil && existing.Ctrl != nil && !existing.Ctrl.Closed() {
		if targetURL != "" && targetURL != existing.Info.RawURL {
			for _, p := range allowedPorts {
				if existing.Proxy != nil {
					existing.Proxy.AllowPort(p)
				}
			}
			existing.Info.RawURL = targetURL
			signal.Set(existing.AddrText, targetURL)
			existing.Ctrl.LoadURL(targetURL)
		}
		return existing
	}

	srv, ownedProxy, err := m.ensureWebProxy(originNode, webTabAgentVerify, allowedPorts, true)
	if err != nil {
		return nil
	}
	wt := &webTab{
		ID: "block:" + key,
		Info: webTabInfo{
			ID:           "block:" + key,
			Kind:         webTabAgentVerify,
			OriginNode:   originNode,
			RawURL:       targetURL,
			Root:         root,
			OwnerSession: sessionID,
		},
		Proxy:      srv,
		OwnedProxy: ownedProxy,
		AddrText:   ggui.State(targetURL),
		Editing:    ggui.State(false),
		CertPrompt: ggui.State((*certChallenge)(nil)),
		LastActive: m.web.clock(),
		closedCh:   make(chan struct{}),
	}
	wt.Ctrl = ggui.NewWebViewController(m.makeWebViewConfig(wt, webTabAgentVerify, originNode, srv))
	m.web.blockTabs[key] = wt
	m.watchPageFocus(wt)
	return wt
}

// cleanupClosedAgentBlockBrowsers tears down embedded browser controllers for
// any agent:* show_ui blocks no longer present in active.
func (m *model) cleanupClosedAgentBlockBrowsers(active []*protocol.AgentBlock) {
	if m == nil || m.web == nil || len(m.web.blockTabs) == 0 {
		return
	}
	live := make(map[string]bool, len(active))
	for _, b := range active {
		live[b.GetName()] = true
	}
	for key, wt := range m.web.blockTabs {
		block, _, _ := strings.Cut(key, "\x00")
		if strings.HasPrefix(block, "agent:") && !live[block] {
			wt.close()
			delete(m.web.blockTabs, key)
		}
	}
}

// In-page JavaScript helpers for Playwright/DevTools-style agent control -----

const agentConsoleHookJS = `(() => {
  if (window.__makoConsoleHooked) return true;
  window.__makoConsoleHooked = true;
  window.__makoConsole = [];
  const push = (level, args) => {
    try {
      const text = Array.from(args).map(a => {
        if (typeof a === 'string') return a;
        if (a instanceof Error) return a.stack || a.message || String(a);
        try { return JSON.stringify(a); } catch { return String(a); }
      }).join(' ');
      window.__makoConsole.push({ level, text: text.slice(0, 2000), timestamp: Date.now() });
      if (window.__makoConsole.length > 200) window.__makoConsole.shift();
    } catch {}
  };
  for (const lvl of ['log', 'info', 'warn', 'error', 'debug']) {
    const orig = console[lvl];
    if (typeof orig === 'function') {
      console[lvl] = function(...args) { push(lvl, args); return orig.apply(this, args); };
    }
  }
  window.addEventListener('error', (e) => push('error', [e.message || 'Script error', e.filename ? '(' + e.filename + ':' + e.lineno + ')' : '']));
  window.addEventListener('unhandledrejection', (e) => push('error', ['Unhandled rejection:', e.reason]));
  return true;
})()`

const agentSnapshotJSFormat = `(() => {
  ` + agentConsoleHookJS + `;
  const maxElems = %d;
  const refs = Object.create(null);
  window.__makoRefs = refs;
  let seq = 0;
  let lines = [];
  const skipTags = new Set(['SCRIPT','STYLE','NOSCRIPT','TEMPLATE','META','LINK','HEAD']);
  const interactiveTags = new Set(['A','BUTTON','INPUT','TEXTAREA','SELECT','SUMMARY','OPTION']);
  const interactiveRoles = new Set(['button','link','textbox','searchbox','checkbox','radio','switch','combobox','listbox','option','menuitem','tab','slider','spinbutton']);
  const isVisible = (el) => {
    if (!el || el.nodeType !== 1) return false;
    if (el.hidden || el.getAttribute('aria-hidden') === 'true') return false;
    const cs = window.getComputedStyle(el);
    if (!cs || cs.display === 'none' || cs.visibility === 'hidden') return false;
    return true;
  };
  const roleOf = (el) => {
    const r = (el.getAttribute('role') || '').trim().toLowerCase();
    if (r) return r;
    const t = el.tagName;
    if (t === 'A' && el.hasAttribute('href')) return 'link';
    if (t === 'BUTTON') return 'button';
    if (t === 'INPUT') {
      const tp = (el.type || 'text').toLowerCase();
      if (tp === 'checkbox') return 'checkbox';
      if (tp === 'radio') return 'radio';
      if (tp === 'submit' || tp === 'button' || tp === 'reset') return 'button';
      if (tp === 'range') return 'slider';
      return 'textbox';
    }
    if (t === 'TEXTAREA') return 'textbox';
    if (t === 'SELECT') return 'combobox';
    if (/^H[1-6]$/.test(t)) return 'heading';
    if (t === 'NAV') return 'navigation';
    if (t === 'MAIN') return 'main';
    if (t === 'FORM') return 'form';
    if (t === 'DIALOG') return 'dialog';
    if (t === 'IMG') return 'img';
    if (t === 'TABLE') return 'table';
    if (t === 'UL' || t === 'OL') return 'list';
    if (t === 'LI') return 'listitem';
    return '';
  };
  const labelOf = (el) => {
    const aria = el.getAttribute('aria-label');
    if (aria) return aria.trim();
    const lb = el.getAttribute('aria-labelledby');
    if (lb) {
      const txt = lb.split(/\s+/).map(id => document.getElementById(id)?.innerText || '').join(' ').trim();
      if (txt) return txt;
    }
    if (el.id) {
      const lbl = document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
      if (lbl && lbl.innerText) return lbl.innerText.trim();
    }
    if (el.tagName === 'IMG') return (el.getAttribute('alt') || '').trim();
    const ph = el.getAttribute('placeholder') || el.getAttribute('title');
    if (ph) return ph.trim();
    if (el.tagName === 'INPUT' && (el.type === 'submit' || el.type === 'button')) return (el.value || '').trim();
    const direct = (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim();
    return direct.slice(0, 120);
  };
  const isInteractive = (el, role) => {
    if (interactiveTags.has(el.tagName) || interactiveRoles.has(role)) return true;
    if (el.isContentEditable) return true;
    if (el.hasAttribute('onclick') || el.getAttribute('tabindex') === '0') return true;
    return false;
  };
  const walk = (node, depth) => {
    if (lines.length >= maxElems || !node) return;
    if (node.nodeType === 1) {
      if (skipTags.has(node.tagName) || !isVisible(node)) return;
      const role = roleOf(node);
      const inter = isInteractive(node, role);
      let emitted = false;
      if (inter || role === 'heading' || role === 'dialog' || role === 'alert' || role === 'img') {
        const parts = [];
        const r = role || node.tagName.toLowerCase();
        parts.push(r);
        const name = labelOf(node);
        if (name) parts.push(JSON.stringify(name));
        if (node.tagName === 'INPUT' || node.tagName === 'TEXTAREA' || node.tagName === 'SELECT') {
          if (node.type === 'checkbox' || node.type === 'radio') {
            if (node.checked) parts.push('[checked]');
          } else if (node.type !== 'password' && node.value) {
            parts.push('value=' + JSON.stringify(String(node.value).slice(0, 80)));
          }
        }
        if (node.disabled) parts.push('[disabled]');
        if (inter) {
          seq++;
          const ref = 'e' + seq;
          refs[ref] = node;
          try { node.setAttribute('data-mako-ref', ref); } catch {}
          parts.push('[ref=' + ref + ']');
        }
        lines.push('  '.repeat(Math.min(depth, 6)) + '- ' + parts.join(' '));
        emitted = true;
      } else if (node.children.length === 0) {
        const txt = (node.textContent || '').replace(/\s+/g, ' ').trim();
        if (txt && txt.length >= 2) {
          lines.push('  '.repeat(Math.min(depth, 6)) + '- text ' + JSON.stringify(txt.slice(0, 140)));
        }
        return;
      }
      const nextDepth = emitted ? depth + 1 : depth;
      for (const child of node.children) walk(child, nextDepth);
    }
  };
  lines.push('- page ' + JSON.stringify(document.title || '') + ' url=' + JSON.stringify(location.href));
  if (document.body) walk(document.body, 1);
  if (lines.length >= maxElems) lines.push('  ... (truncated at ' + maxElems + ' elements)');
  return JSON.stringify({ url: location.href, title: document.title || '', snapshot: lines.join('\n') });
})()`

const agentClickJSFormat = `(() => {
  const ref = %s;
  const sel = %s;
  let el = null;
  if (ref && window.__makoRefs && window.__makoRefs[ref]) el = window.__makoRefs[ref];
  if (!el && ref) el = document.querySelector('[data-mako-ref="' + ref.replace(/"/g, '') + '"]');
  if (!el && sel) el = document.querySelector(sel);
  if (!el || !el.isConnected) return JSON.stringify({ ok: false, error: 'element not found: ' + (ref || sel) });
  el.scrollIntoView({ block: 'center', inline: 'center' });
  if (typeof el.focus === 'function') el.focus();
  const rect = el.getBoundingClientRect();
  const cx = rect.left + rect.width / 2, cy = rect.top + rect.height / 2;
  for (const type of ['pointerdown', 'mousedown', 'pointerup', 'mouseup']) {
    el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: cx, clientY: cy, view: window }));
  }
  el.click();
  return JSON.stringify({ ok: true, url: location.href, title: document.title || '', detail: 'clicked ' + (ref || sel) + ' (' + el.tagName.toLowerCase() + ')' });
})()`

const agentTypeJSFormat = `(() => {
  const ref = %s;
  const sel = %s;
  const text = %s;
  const clearFirst = %t;
  const submitAfter = %t;
  let el = null;
  if (ref && window.__makoRefs && window.__makoRefs[ref]) el = window.__makoRefs[ref];
  if (!el && ref) el = document.querySelector('[data-mako-ref="' + ref.replace(/"/g, '') + '"]');
  if (!el && sel) el = document.querySelector(sel);
  if (!el || !el.isConnected) return JSON.stringify({ ok: false, error: 'element not found: ' + (ref || sel) });
  el.scrollIntoView({ block: 'center', inline: 'center' });
  if (typeof el.focus === 'function') el.focus();
  const nextVal = (el.isContentEditable ? (clearFirst ? text : (el.textContent || '') + text) : (clearFirst ? text : (el.value || '') + text));
  if (el.isContentEditable) {
    el.textContent = nextVal;
  } else if (el.tagName === 'INPUT') {
    const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
    if (desc && desc.set) desc.set.call(el, nextVal); else el.value = nextVal;
  } else if (el.tagName === 'TEXTAREA') {
    const desc = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value');
    if (desc && desc.set) desc.set.call(el, nextVal); else el.value = nextVal;
  } else {
    el.value = nextVal;
  }
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
  if (submitAfter) {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', bubbles: true, cancelable: true }));
    el.dispatchEvent(new KeyboardEvent('keyup', { key: 'Enter', code: 'Enter', bubbles: true }));
    if (el.form) {
      if (typeof el.form.requestSubmit === 'function') el.form.requestSubmit();
      else el.form.submit();
    }
  }
  return JSON.stringify({ ok: true, url: location.href, title: document.title || '', detail: 'typed into ' + (ref || sel) });
})()`

const agentPressKeyJSFormat = `(() => {
  const ref = %s;
  const key = %s;
  let el = null;
  if (ref && window.__makoRefs && window.__makoRefs[ref]) el = window.__makoRefs[ref];
  if (!el && ref) el = document.querySelector('[data-mako-ref="' + ref.replace(/"/g, '') + '"]');
  if (!el) el = document.activeElement || document.body;
  if (!el) return JSON.stringify({ ok: false, error: 'no active element' });
  if (ref && typeof el.focus === 'function') el.focus();
  el.dispatchEvent(new KeyboardEvent('keydown', { key, code: key, bubbles: true, cancelable: true }));
  el.dispatchEvent(new KeyboardEvent('keypress', { key, code: key, bubbles: true, cancelable: true }));
  el.dispatchEvent(new KeyboardEvent('keyup', { key, code: key, bubbles: true }));
  if (key === 'Enter' && el.form) {
    if (typeof el.form.requestSubmit === 'function') el.form.requestSubmit();
    else el.form.submit();
  }
  return JSON.stringify({ ok: true, url: location.href, title: document.title || '', detail: 'pressed ' + key });
})()`

const agentReadConsoleJSFormat = `(() => {
  ` + agentConsoleHookJS + `;
  const lvl = %s;
  const doClear = %t;
  const all = Array.isArray(window.__makoConsole) ? window.__makoConsole.slice() : [];
  const filtered = (!lvl || lvl === 'all') ? all : all.filter(m => m.level === lvl);
  if (doClear) window.__makoConsole = [];
  return JSON.stringify({ url: location.href, title: document.title || '', messages: filtered });
})()`
