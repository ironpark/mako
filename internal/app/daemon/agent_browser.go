package daemon

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	toolBrowserTabs            = "browser_tabs"
	toolBrowserNavigate        = "browser_navigate"
	toolBrowserSnapshot        = "browser_snapshot"
	toolBrowserClick           = "browser_click"
	toolBrowserType            = "browser_type"
	toolBrowserPressKey        = "browser_press_key"
	toolBrowserEvaluate        = "browser_evaluate"
	toolBrowserScreenshot      = "browser_screenshot"
	toolBrowserConsoleMessages = "browser_console_messages"

	defaultBrowserActionTimeout = 30 * time.Second
)

var agentBrowserMCPToolNames = []string{
	toolBrowserTabs,
	toolBrowserNavigate,
	toolBrowserSnapshot,
	toolBrowserClick,
	toolBrowserType,
	toolBrowserPressKey,
	toolBrowserEvaluate,
	toolBrowserScreenshot,
	toolBrowserConsoleMessages,
}

type browserTabsArgs struct {
	Action string `json:"action,omitempty" jsonschema:"Tab operation: list (default), open, select, or close."`
	TabID  string `json:"tab_id,omitempty" jsonschema:"Target tab ID (for select or close)."`
	URL    string `json:"url,omitempty" jsonschema:"Optional initial http(s) URL when action=open."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserNavigateArgs struct {
	URL    string `json:"url,omitempty" jsonschema:"Destination http(s) URL (required when action=goto). Loopback URLs like http://localhost:3000 automatically reach servers running on your node."`
	Action string `json:"action,omitempty" jsonschema:"Navigation action: goto (default), back, forward, or reload."`
	TabID  string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID from browser_tabs/browser_navigate. When omitted, reuses your active browser tab or opens a new one."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserSnapshotArgs struct {
	TabID       string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID. Defaults to your most recently active browser tab."`
	MaxElements int    `json:"max_elements,omitempty" jsonschema:"Maximum elements to include (default 150, max 500)."`
	Client      string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node        string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserClickArgs struct {
	Ref      string `json:"ref,omitempty" jsonschema:"Element reference from browser_snapshot (e.g. e14). Prefer ref over selector."`
	Selector string `json:"selector,omitempty" jsonschema:"Optional CSS selector fallback when ref is not given."`
	TabID    string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Client   string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node     string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserTypeArgs struct {
	Ref      string `json:"ref,omitempty" jsonschema:"Element reference from browser_snapshot (e.g. e5). Prefer ref over selector."`
	Selector string `json:"selector,omitempty" jsonschema:"Optional CSS selector fallback when ref is not given."`
	Text     string `json:"text" jsonschema:"Text to enter into the element."`
	Clear    bool   `json:"clear,omitempty" jsonschema:"When true, clear existing text before typing."`
	Submit   bool   `json:"submit,omitempty" jsonschema:"When true, press Enter / submit the enclosing form after typing."`
	TabID    string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Client   string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node     string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserPressKeyArgs struct {
	Key    string `json:"key" jsonschema:"Keyboard key name (e.g. Enter, Escape, Tab, ArrowDown, Space)."`
	Ref    string `json:"ref,omitempty" jsonschema:"Optional element ref to focus before pressing the key."`
	TabID  string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserEvaluateArgs struct {
	Script string `json:"script" jsonschema:"JavaScript expression or IIFE to evaluate in the page's main frame; completion value is returned as JSON."`
	TabID  string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserScreenshotArgs struct {
	TabID  string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserConsoleArgs struct {
	TabID  string `json:"tab_id,omitempty" jsonschema:"Optional target tab ID."`
	Level  string `json:"level,omitempty" jsonschema:"Optional level filter: all (default), error, warn, info, log, or debug."`
	Clear  bool   `json:"clear,omitempty" jsonschema:"When true, clear captured messages after reading."`
	Client string `json:"client,omitempty" jsonschema:"Optional desktop client_id or client_name from list_clients."`
	Node   string `json:"node,omitempty" jsonschema:"Optional node ID or name hosting the target desktop client."`
}

type browserTabResult struct {
	TabID   string                       `json:"tab_id,omitempty"`
	URL     string                       `json:"url,omitempty"`
	Title   string                       `json:"title,omitempty"`
	Loading bool                         `json:"loading,omitempty"`
	Tabs    []protocol.BrowserTabSummary `json:"tabs,omitempty"`
}

type browserSnapshotResult struct {
	TabID    string `json:"tab_id"`
	URL      string `json:"url"`
	Title    string `json:"title,omitempty"`
	Snapshot string `json:"snapshot"`
}

type browserEvalResult struct {
	TabID  string `json:"tab_id"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
	Result string `json:"result"`
}

type browserConsoleResult struct {
	TabID    string                         `json:"tab_id"`
	URL      string                         `json:"url,omitempty"`
	Title    string                         `json:"title,omitempty"`
	Messages []protocol.BrowserConsoleEntry `json:"messages"`
}

func (d *Daemon) dispatchBrowserAction(
	ctx context.Context,
	peer *agentPeer,
	clientSel, nodeRef string,
	req protocol.BrowserActionRequest,
) (protocol.BrowserActionResponse, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	targetNode, err := d.resolveMCPTargetNode(s.ID(), nodeRef)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}

	// Always stamp verified session & origin node on the daemon side so an
	// agent can never spoof another session or node identity.
	req.SessionID = s.ID()
	req.OriginNode = d.config().NodeID

	payload, err := json.Marshal(req)
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}

	var res *protocol.TriggerClientActionResult
	if targetNode == "" {
		res, err = d.sendBrowserActionLocal(ctx, clientSel, string(payload))
	} else {
		wireReq := &protocol.TriggerClientAction{
			NodeId: targetNode,
			Client: clientSel,
			Action: protocol.ClientActionBrowser,
			Args:   []string{string(payload)},
		}
		res, err = forward[*protocol.TriggerClientActionResult](ctx, d, protocol.TypeTriggerClientAction, wireReq)
	}
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	var out protocol.BrowserActionResponse
	if msg := strings.TrimSpace(res.GetMessage()); msg != "" {
		if uerr := json.Unmarshal([]byte(msg), &out); uerr != nil {
			out.Result = msg
		}
	}
	return out, nil
}

// sendBrowserActionLocal sends an isolated agent browser_action to a connected
// local desktop client over the WatchClientActions stream without requiring
// app-wide remote_control_enabled (security is enforced via session-owned
// ephemeral webTabAgentVerify isolation).
func (d *Daemon) sendBrowserActionLocal(ctx context.Context, clientSel, payload string) (*protocol.TriggerClientActionResult, error) {
	target, snap, err := d.clientActions.match(clientSel)
	if err != nil {
		return nil, err
	}

	reqID := d.clientActions.nextRequestID()
	replyCh := make(chan *protocol.ClientActionReply, 1)

	target.pendingMu.Lock()
	select {
	case <-target.done:
		target.pendingMu.Unlock()
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected", snap.GetClientId()),
		}
	default:
		target.pending[reqID] = replyCh
	}
	target.pendingMu.Unlock()

	defer func() {
		target.pendingMu.Lock()
		delete(target.pending, reqID)
		target.pendingMu.Unlock()
	}()

	waitCtx, cancel := context.WithTimeout(ctx, defaultBrowserActionTimeout)
	defer cancel()
	deadline, _ := waitCtx.Deadline()

	wireReq := &protocol.ClientActionRequest{
		RequestId: reqID,
		ClientId:  snap.GetClientId(),
		Action:    protocol.ClientActionBrowser,
		Args:      []string{payload},
		ExpiresAt: timestamppb.New(deadline),
	}

	select {
	case target.reqCh <- queuedClientAction{ctx: waitCtx, deadline: deadline, req: wireReq}:
	case <-target.done:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected before browser action could be delivered", snap.GetClientId()),
		}
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out queueing browser action for client %q: %w", snap.GetClientId(), waitCtx.Err())
	}

	select {
	case rep := <-replyCh:
		updated := d.clientActions.snapshotOf(target)
		if !rep.GetOk() {
			code := strings.TrimSpace(rep.GetErrorCode())
			msg := cmp.Or(strings.TrimSpace(rep.GetMessage()), "browser action failed")
			if code != "" {
				return nil, &protocol.CodedError{Code: code, Message: msg}
			}
			return nil, errors.New(msg)
		}
		return &protocol.TriggerClientActionResult{
			Ok:      true,
			Action:  protocol.ClientActionBrowser,
			Message: rep.GetMessage(),
			Client:  updated,
		}, nil
	case <-target.done:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected while executing browser action", snap.GetClientId()),
		}
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out waiting for client %q browser action reply: %w", snap.GetClientId(), waitCtx.Err())
	}
}

type browserScreenshotMeta struct {
	TabID  string `json:"tab_id"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

func (d *Daemon) mcpBrowserTabs(ctx context.Context, peer *agentPeer, in browserTabsArgs) (browserTabResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:     "tabs",
		Action: cmp.Or(strings.TrimSpace(in.Action), "list"),
		TabID:  in.TabID,
		URL:    in.URL,
	})
	if err != nil {
		return browserTabResult{}, err
	}
	return browserTabResult{
		TabID:   res.TabID,
		URL:     res.URL,
		Title:   res.Title,
		Loading: res.Loading,
		Tabs:    res.Tabs,
	}, nil
}

func (d *Daemon) mcpBrowserNavigate(ctx context.Context, peer *agentPeer, in browserNavigateArgs) (browserTabResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:     "navigate",
		Action: cmp.Or(strings.TrimSpace(in.Action), "goto"),
		URL:    in.URL,
		TabID:  in.TabID,
	})
	if err != nil {
		return browserTabResult{}, err
	}
	return browserTabResult{
		TabID:   res.TabID,
		URL:     res.URL,
		Title:   res.Title,
		Loading: res.Loading,
	}, nil
}

func (d *Daemon) mcpBrowserSnapshot(ctx context.Context, peer *agentPeer, in browserSnapshotArgs) (browserSnapshotResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:          "snapshot",
		TabID:       in.TabID,
		MaxElements: in.MaxElements,
	})
	if err != nil {
		return browserSnapshotResult{}, err
	}
	return browserSnapshotResult{
		TabID:    res.TabID,
		URL:      res.URL,
		Title:    res.Title,
		Snapshot: res.Snapshot,
	}, nil
}

func (d *Daemon) mcpBrowserClick(ctx context.Context, peer *agentPeer, in browserClickArgs) (browserEvalResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:       "click",
		Ref:      in.Ref,
		Selector: in.Selector,
		TabID:    in.TabID,
	})
	if err != nil {
		return browserEvalResult{}, err
	}
	return browserEvalResult{TabID: res.TabID, URL: res.URL, Title: res.Title, Result: res.Result}, nil
}

func (d *Daemon) mcpBrowserType(ctx context.Context, peer *agentPeer, in browserTypeArgs) (browserEvalResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:       "type",
		Ref:      in.Ref,
		Selector: in.Selector,
		Text:     in.Text,
		Clear:    in.Clear,
		Submit:   in.Submit,
		TabID:    in.TabID,
	})
	if err != nil {
		return browserEvalResult{}, err
	}
	return browserEvalResult{TabID: res.TabID, URL: res.URL, Title: res.Title, Result: res.Result}, nil
}

func (d *Daemon) mcpBrowserPressKey(ctx context.Context, peer *agentPeer, in browserPressKeyArgs) (browserEvalResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:    "press_key",
		Key:   in.Key,
		Ref:   in.Ref,
		TabID: in.TabID,
	})
	if err != nil {
		return browserEvalResult{}, err
	}
	return browserEvalResult{TabID: res.TabID, URL: res.URL, Title: res.Title, Result: res.Result}, nil
}

func (d *Daemon) mcpBrowserEvaluate(ctx context.Context, peer *agentPeer, in browserEvaluateArgs) (browserEvalResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:     "evaluate",
		Script: in.Script,
		TabID:  in.TabID,
	})
	if err != nil {
		return browserEvalResult{}, err
	}
	return browserEvalResult{TabID: res.TabID, URL: res.URL, Title: res.Title, Result: res.Result}, nil
}

func (d *Daemon) mcpBrowserScreenshot(ctx context.Context, peer *agentPeer, in browserScreenshotArgs) (browserScreenshotMeta, []byte, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:    "screenshot",
		TabID: in.TabID,
	})
	if err != nil {
		return browserScreenshotMeta{}, nil, err
	}
	pngBytes, err := base64.StdEncoding.DecodeString(res.ImageBase64)
	if err != nil || len(pngBytes) == 0 {
		return browserScreenshotMeta{}, nil, fmt.Errorf("invalid screenshot payload from client: %w", err)
	}
	return browserScreenshotMeta{
		TabID:  res.TabID,
		URL:    res.URL,
		Title:  res.Title,
		Width:  res.Width,
		Height: res.Height,
	}, pngBytes, nil
}

func (d *Daemon) mcpBrowserConsoleMessages(ctx context.Context, peer *agentPeer, in browserConsoleArgs) (browserConsoleResult, error) {
	res, err := d.dispatchBrowserAction(ctx, peer, in.Client, in.Node, protocol.BrowserActionRequest{
		Op:    "console_messages",
		TabID: in.TabID,
		Level: in.Level,
		Clear: in.Clear,
	})
	if err != nil {
		return browserConsoleResult{}, err
	}
	msgs := res.Messages
	if msgs == nil {
		msgs = []protocol.BrowserConsoleEntry{}
	}
	return browserConsoleResult{
		TabID:    res.TabID,
		URL:      res.URL,
		Title:    res.Title,
		Messages: msgs,
	}, nil
}
