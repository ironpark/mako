package gui

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type guiClientActions struct {
	clientID   string
	clientName string
	hostname   string
	pid        int64

	mu       sync.Mutex
	latest   *protocol.ConnectedClientInfo
	notifyCh chan struct{}
	wakeCh   chan struct{}
}

func newGUIClientActions(initial *protocol.ConnectedClientInfo) *guiClientActions {
	host, _ := os.Hostname()
	id := newRandomClientID()
	g := &guiClientActions{
		clientID:   id,
		clientName: "mako-gui",
		hostname:   host,
		pid:        int64(os.Getpid()),
		notifyCh:   make(chan struct{}, 1),
		wakeCh:     make(chan struct{}, 1),
	}
	if initial != nil {
		cp := proto.CloneOf(initial)
		cp.ClientId = id
		cp.ClientName = g.clientName
		cp.Kind = protocol.ClientKindDesktop
		cp.Hostname = g.hostname
		cp.Pid = g.pid
		cp.Version = config.Version
		cp.SupportedActions = protocol.SupportedClientActions()
		g.latest = cp
	}
	return g
}

func newRandomClientID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "gui-" + hex.EncodeToString(b[:])
}

func (g *guiClientActions) wake() {
	if g == nil {
		return
	}
	select {
	case g.wakeCh <- struct{}{}:
	default:
	}
}

func (g *guiClientActions) setSnapshot(next *protocol.ConnectedClientInfo) {
	if g == nil || next == nil {
		return
	}
	cp := proto.CloneOf(next)
	cp.ClientId = g.clientID
	cp.ClientName = g.clientName
	cp.Kind = protocol.ClientKindDesktop
	cp.Hostname = g.hostname
	cp.Pid = g.pid
	cp.Version = config.Version
	cp.SupportedActions = protocol.SupportedClientActions()

	g.mu.Lock()
	changed := !proto.Equal(g.latest, cp)
	if changed {
		g.latest = cp
	}
	g.mu.Unlock()
	if changed {
		select {
		case g.notifyCh <- struct{}{}:
		default:
		}
	}
}

func (g *guiClientActions) snapshot() *protocol.ConnectedClientInfo {
	if g == nil {
		return &protocol.ConnectedClientInfo{Kind: protocol.ClientKindDesktop}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.latest == nil {
		return &protocol.ConnectedClientInfo{
			ClientId:         g.clientID,
			ClientName:       g.clientName,
			Kind:             protocol.ClientKindDesktop,
			Hostname:         g.hostname,
			Pid:              g.pid,
			Version:          config.Version,
			SupportedActions: protocol.SupportedClientActions(),
		}
	}
	return proto.CloneOf(g.latest)
}

func (m *model) isRemoteControlEnabled() bool {
	return m.remoteControl != nil && signal.Peek(m.remoteControl)
}

func (m *model) setRemoteControl(on bool) {
	if m.remoteControl == nil {
		return
	}
	signal.Set(m.remoteControl, on)
	m.syncClientActionsState()
}

// buildClientInfoSnapshot reads UI-goroutine state to produce a ConnectedClientInfo.
// Must be called on the UI goroutine (or before background workers start).
func (m *model) buildClientInfoSnapshot() *protocol.ConnectedClientInfo {
	activeTab := m.layout.peekActiveTab()
	activeSession := ""
	if isSessionTab(activeTab) {
		if _, isDoc := signal.Peek(m.layout.Docs)[activeTab]; !isDoc {
			activeSession = activeTab
		}
	}
	set := m.spacesNow()
	activeSpace := "all"
	if sp, ok := set.spaceOf(set.Space); ok {
		activeSpace = cmp.Or(sp.Name, sp.ID)
	}
	focused := m.window != nil && !m.chrome.isWindowHidden() && signal.Peek(m.window.Focused())
	return &protocol.ConnectedClientInfo{
		RemoteControlEnabled: m.isRemoteControlEnabled(),
		ActiveSpace:          activeSpace,
		ActiveSessionId:      activeSession,
		Zoomed:               m.isPaneZoomed(),
		Focused:              focused,
	}
}

// syncClientActionsState refreshes the thread-safe client snapshot from current UI signals.
// Must be called on the UI goroutine.
func (m *model) syncClientActionsState() {
	if m.clientActions == nil {
		return
	}
	m.clientActions.setSnapshot(m.buildClientInfoSnapshot())
}

// Pane zoom controls layered on layoutNode.Zoomed (UI goroutine only) --------

func (m *model) isPaneZoomed() bool {
	if m.layout == nil {
		return false
	}
	tree := m.layout.peekTree()
	return tree != nil && tree.isPaneZoomed(tree.Zoomed) && !m.isPaneDetached(paneRef{Key: m.ws.layoutKey, GroupID: tree.Zoomed})
}

func (m *model) zoomPane() bool {
	if m.layout == nil {
		return false
	}
	key := m.ws.layoutKey
	tree := m.layout.peekTree()
	if tree == nil || len(tree.groups()) <= 1 {
		return false
	}
	visible := 0
	for _, g := range tree.groups() {
		if !m.isPaneDetached(paneRef{Key: key, GroupID: g.ID}) {
			visible++
		}
	}
	if visible <= 1 {
		return false
	}
	target := 0
	focusID := m.layout.peekFocusGroup()
	if tree.group(focusID) != nil && !m.isPaneDetached(paneRef{Key: key, GroupID: focusID}) {
		target = focusID
	} else {
		for _, g := range tree.groups() {
			if !m.isPaneDetached(paneRef{Key: key, GroupID: g.ID}) {
				target = g.ID
				break
			}
		}
	}
	if target == 0 {
		return false
	}
	m.editLayout(func(root *layoutNode) int {
		if len(root.groups()) > 1 {
			root.Zoomed = target
			if root.Focused != 0 && root.Focused != root.Zoomed {
				root.Focused = root.Zoomed
			}
		}
		return target
	})
	m.workspaceChanged()
	m.syncClientActionsState()
	return m.isPaneZoomed()
}

func (m *model) unzoomPane() {
	if m.layout == nil {
		return
	}
	tree := m.layout.peekTree()
	if tree == nil || tree.Zoomed == 0 {
		m.syncClientActionsState()
		return
	}
	focus := m.layout.peekFocusGroup()
	m.editLayout(func(root *layoutNode) int {
		root.Zoomed = 0
		return focus
	})
	m.workspaceChanged()
	m.syncClientActionsState()
}

// Background daemon stream & UI-goroutine action dispatcher ------------------

func (m *model) watchClientActions(ctx context.Context) {
	if m.clientActions == nil {
		return
	}
	for ctx.Err() == nil {
		wait := time.Second
		if m.link.isLinked() {
			if c, err := m.link.client(ctx); err == nil {
				wctx, cancel := context.WithCancel(ctx)
				m.link.endClientActionsWatch.Store(&cancel)
				updates := make(chan *protocol.ConnectedClientInfo, 4)
				go func() {
					defer close(updates)
					for {
						select {
						case <-m.clientActions.notifyCh:
							snap := m.clientActions.snapshot()
							select {
							case updates <- snap:
							case <-wctx.Done():
								return
							}
						case <-wctx.Done():
							return
						}
					}
				}()

				err = c.WatchClientActions(wctx, m.clientActions.snapshot(), updates, m.dispatchRemoteClientAction)
				m.link.endClientActionsWatch.Store(nil)
				rewatched := wctx.Err() != nil && ctx.Err() == nil
				cancel()
				switch {
				case protocol.HasCode(err, protocol.CodeUnsupported):
					wait = time.Minute
				case rewatched:
					wait = 0
				default:
					m.link.lost(c, err)
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-m.clientActions.wakeCh:
		case <-time.After(wait):
		}
	}
}

func clientActionExpired(ctx context.Context, req *protocol.ClientActionRequest) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if exp := protocol.TimeOf(req.GetExpiresAt()); !exp.IsZero() && !time.Now().Before(exp) {
		return true
	}
	return false
}

func (m *model) dispatchRemoteClientAction(ctx context.Context, req *protocol.ClientActionRequest) *protocol.ClientActionReply {
	if clientActionExpired(ctx, req) {
		return &protocol.ClientActionReply{
			RequestId: req.GetRequestId(),
			Ok:        false,
			Message:   "client action expired before execution",
			Client:    m.clientActions.snapshot(),
		}
	}

	// Internal agent browser MCP operations run off the UI goroutine so
	// EvalJS and Snapshot never deadlock ggui's frame loop.
	if req.GetAction() == protocol.ClientActionBrowser {
		payload := ""
		if args := req.GetArgs(); len(args) > 0 {
			payload = args[0]
		}
		msg, err := m.handleBrowserAction(ctx, payload)
		if err != nil {
			code := ""
			if ce, ok := errors.AsType[*protocol.CodedError](err); ok {
				code = ce.Code
			}
			return &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        false,
				ErrorCode: code,
				Message:   err.Error(),
				Client:    m.clientActions.snapshot(),
			}
		}
		return &protocol.ClientActionReply{
			RequestId: req.GetRequestId(),
			Ok:        true,
			Message:   msg,
			Client:    m.clientActions.snapshot(),
		}
	}

	type outcome struct {
		msg  string
		snap *protocol.ConnectedClientInfo
		err  error
	}
	resCh := make(chan outcome, 1)
	run := func() {
		if clientActionExpired(ctx, req) {
			resCh <- outcome{
				snap: m.clientActions.snapshot(),
				err:  errors.New("client action expired before UI execution"),
			}
			return
		}
		msg, err := m.executeClientAction(req.GetAction(), req.GetArgs())
		m.syncClientActionsState()
		resCh <- outcome{
			msg:  msg,
			snap: m.clientActions.snapshot(),
			err:  err,
		}
	}
	if m.post != nil {
		m.post(run)
	} else {
		run()
	}

	select {
	case out := <-resCh:
		if out.err != nil {
			code := ""
			if ce, ok := errors.AsType[*protocol.CodedError](out.err); ok {
				code = ce.Code
			}
			return &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        false,
				ErrorCode: code,
				Message:   out.err.Error(),
				Client:    out.snap,
			}
		}
		return &protocol.ClientActionReply{
			RequestId: req.GetRequestId(),
			Ok:        true,
			Message:   out.msg,
			Client:    out.snap,
		}
	case <-ctx.Done():
		return &protocol.ClientActionReply{
			RequestId: req.GetRequestId(),
			Ok:        false,
			Message:   ctx.Err().Error(),
			Client:    m.clientActions.snapshot(),
		}
	}
}

// executeClientAction runs a validated remote client action on the UI goroutine.
func (m *model) executeClientAction(action string, args []string) (string, error) {
	if !m.isRemoteControlEnabled() {
		return "", &protocol.CodedError{
			Code:    protocol.CodeRemoteControlDisabled,
			Message: "remote control is disabled on this client (enable Allow remote control in Settings ▸ General)",
		}
	}
	canon, err := protocol.ValidateClientAction(action, args)
	if err != nil {
		return "", err
	}

	switch canon {
	case protocol.ClientActionFocusSession:
		target, err := m.matchSessionForAction(args[0])
		if err != nil {
			return "", err
		}
		m.showWindow()
		signal.Set(m.settings.Page, "workspace")
		m.selectSession(target.GetId())
		return fmt.Sprintf("focused session %s", target.GetId()), nil

	case protocol.ClientActionZoomPane:
		if !m.zoomPane() {
			return "", errors.New("no visible pane to zoom")
		}
		return "zoomed current pane", nil

	case protocol.ClientActionUnzoomPane:
		m.unzoomPane()
		return "unzoomed pane", nil

	case protocol.ClientActionToggleZoom:
		if m.isPaneZoomed() {
			m.unzoomPane()
			return "unzoomed pane", nil
		}
		if !m.zoomPane() {
			return "", errors.New("no visible pane to zoom")
		}
		return "zoomed current pane", nil

	case protocol.ClientActionSwitchSpace:
		label, err := m.switchSpaceByQuery(args[0])
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("switched to space %s", label), nil

	case protocol.ClientActionOpenSettings:
		sec := ""
		if len(args) > 0 {
			sec = strings.TrimSpace(args[0])
		}
		if sec != "" {
			canonSec := canonicalSettingsSection(strings.ToLower(sec))
			if !isKnownSettingsSection(canonSec) {
				return "", &protocol.CodedError{
					Code:    protocol.CodeInvalidClientAction,
					Message: fmt.Sprintf("unknown settings section %q", sec),
				}
			}
			sec = canonSec
		}
		m.showWindow()
		m.openSettings(sec)
		if sec == "" {
			return "opened Settings", nil
		}
		return fmt.Sprintf("opened Settings (%s)", sec), nil

	case protocol.ClientActionOpenPalette:
		m.showWindow()
		m.openPalette()
		if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
			q := strings.TrimSpace(args[0])
			signal.Set(m.pickers.PaletteQuery, q)
			if m.pickers.palette != nil {
				m.pickers.palette.refresh()
			}
		}
		return "opened command palette", nil

	case protocol.ClientActionFocusWindow:
		m.showWindow()
		return "focused window", nil

	default:
		return "", &protocol.CodedError{
			Code:    protocol.CodeInvalidClientAction,
			Message: fmt.Sprintf("unsupported client action %q", action),
		}
	}
}

func isKnownSettingsSection(id string) bool {
	if id == "plugins" {
		return true
	}
	for _, g := range settingsNav {
		for _, s := range g.sections {
			if s.id == id {
				return true
			}
		}
	}
	return false
}

func (m *model) matchSessionForAction(query string) (*protocol.SessionInfo, error) {
	q := strings.TrimSpace(query)
	list := m.sessions.peekList()
	for _, s := range list {
		if s.GetId() == q {
			return s, nil
		}
	}
	var matches []*protocol.SessionInfo
	for _, s := range list {
		if strings.EqualFold(s.GetName(), q) && s.GetName() != "" {
			matches = append(matches, s)
			continue
		}
		if len(q) >= 4 && strings.HasPrefix(strings.ToLower(s.GetId()), strings.ToLower(q)) {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("unknown session %q", q)
	default:
		ids := make([]string, len(matches))
		for i, s := range matches {
			ids[i] = s.GetId()
		}
		slices.Sort(ids)
		return nil, fmt.Errorf("session %q is ambiguous (%s)", q, strings.Join(ids, ", "))
	}
}

func (m *model) switchSpaceByQuery(query string) (string, error) {
	q := strings.TrimSpace(query)
	set := m.spacesNow()
	if strings.EqualFold(q, "all") || strings.EqualFold(q, "all sessions") || q == "0" {
		if !set.hasSpace(allSpace) {
			return "", errors.New("the All sessions space is hidden")
		}
		m.setSpace(allSpace)
		return "all", nil
	}
	for i, sp := range set.Spaces {
		if sp.ID == q || strings.EqualFold(sp.Name, q) {
			m.setSpace(i + 1)
			return cmp.Or(sp.Name, sp.ID), nil
		}
	}
	if n, err := strconv.Atoi(q); err == nil && n >= 1 && n <= len(set.Spaces) {
		m.setSpace(n)
		sp := set.Spaces[n-1]
		return cmp.Or(sp.Name, sp.ID), nil
	}
	return "", fmt.Errorf("unknown space %q", q)
}
