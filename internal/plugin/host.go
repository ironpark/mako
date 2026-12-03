package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// host carries out a plugin's calls of the Host API. The dispatcher has
// checked the permission each takes before any method here runs; what is
// checked here is what a permission alone does not say, as the host of a
// URL, a key's size or a setting's name. Its methods run on the plugin's
// goroutine, inside the call into its JavaScript.
type host struct{ p *plugin }

var _ hostapi.Handler = (*host)(nil)

const maxLogLine = 4 << 10

func (h *host) LogWrite(_ context.Context, req *hostapi.WriteRequest) (*hostapi.WriteResponse, error) {
	if !h.p.logRate.take() {
		return &hostapi.WriteResponse{}, nil // the rest of the minute's lines are dropped
	}
	level := map[string]slog.Level{"debug": slog.LevelDebug, "": slog.LevelInfo, "info": slog.LevelInfo,
		"warn": slog.LevelWarn, "error": slog.LevelError}
	l, ok := level[req.GetLevel()]
	if !ok {
		return nil, fmt.Errorf("level %q is not debug, info, warn or error", req.GetLevel())
	}
	msg := req.GetMessage()
	if len(msg) > maxLogLine {
		msg = msg[:maxLogLine]
	}
	clean := strings.ToValidUTF8(msg, "?")
	h.p.recordLog(req.GetLevel(), clean)
	h.p.m.cfg.Log.Log(context.Background(), l, "plugin: "+clean, "plugin", h.p.id)
	return &hostapi.WriteResponse{}, nil
}

func (h *host) decl(key string) (SettingDecl, error) {
	v := h.p.current()
	if v != nil {
		for _, s := range v.man.Settings {
			if s.Key == key {
				return s, nil
			}
		}
	}
	return SettingDecl{}, fmt.Errorf("the manifest declares no setting %q", key)
}

func (h *host) SettingsGetSetting(_ context.Context, req *hostapi.GetSettingRequest) (*hostapi.GetSettingResponse, error) {
	d, err := h.decl(req.GetKey())
	if err != nil {
		return nil, err
	}
	set, err := h.p.settings.forHostScoped(d, req.GetScope())
	if err != nil {
		return nil, err
	}
	return &hostapi.GetSettingResponse{Setting: set}, nil
}

func (h *host) SettingsListSettings(_ context.Context, req *hostapi.ListSettingsRequest) (*hostapi.ListSettingsResponse, error) {
	scopeKey := req.GetScope()
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, err
	}
	out := &hostapi.ListSettingsResponse{}
	if v := h.p.current(); v != nil {
		for _, s := range v.man.Settings {
			set, err := h.p.settings.forHostScoped(s, scopeKey)
			if err != nil {
				return nil, err
			}
			out.Settings = append(out.Settings, set)
		}
	}
	return out, nil
}

func (h *host) StorageGetItem(_ context.Context, req *hostapi.GetItemRequest) (*hostapi.GetItemResponse, error) {
	v, ok, err := h.p.store.getScoped(req.GetScope(), req.GetKey())
	if err != nil {
		return nil, err
	}
	return &hostapi.GetItemResponse{Found: ok, Value: v}, nil
}

func (h *host) StorageSetItem(_ context.Context, req *hostapi.SetItemRequest) (*hostapi.SetItemResponse, error) {
	used, err := h.p.store.setScoped(req.GetScope(), req.GetKey(), req.GetValue())
	if err != nil {
		return nil, err
	}
	return &hostapi.SetItemResponse{Used: uint32(used), Quota: uint32(h.p.m.lim.Storage)}, nil
}

func (h *host) StorageDeleteItem(_ context.Context, req *hostapi.DeleteItemRequest) (*hostapi.DeleteItemResponse, error) {
	found, err := h.p.store.delScoped(req.GetScope(), req.GetKey())
	if err != nil {
		return nil, err
	}
	return &hostapi.DeleteItemResponse{Found: found}, nil
}

func (h *host) StorageListKeys(_ context.Context, req *hostapi.ListKeysRequest) (*hostapi.ListKeysResponse, error) {
	keys, err := h.p.store.keysScoped(req.GetScope(), req.GetPrefix())
	if err != nil {
		return nil, err
	}
	return &hostapi.ListKeysResponse{Keys: keys}, nil
}

func tsMillis(ts *timestamppb.Timestamp) float64 {
	if ts == nil || !ts.IsValid() {
		return 0
	}
	ms := ts.AsTime().UnixMilli()
	if ms <= 0 {
		return 0
	}
	return float64(ms)
}

// session is a session as a plugin sees it.
func session(s *protocol.SessionInfo) *hostapi.Session {
	startedAt := tsMillis(s.GetStartedAt())
	lastActivity := max(
		tsMillis(s.GetLastMessage()),
		tsMillis(s.GetLastOutput()),
		tsMillis(s.GetStatusAt()),
		startedAt,
	)
	return &hostapi.Session{
		Id:              s.GetId(),
		Name:            cmp.Or(s.GetName(), s.GetAutoTitle(), protocol.BareTitle(s.GetTitle())),
		Agent:           s.GetAgent(),
		Project:         s.GetProject(),
		State:           s.GetState(),
		Status:          s.GetStatus(),
		NodeId:          s.GetNodeId(),
		ParentSessionId: s.GetParentSessionId(),
		ParentNodeId:    s.GetParentNodeId(),
		Branch:          s.GetBranch(),
		Profile:         s.GetProfile(),
		ApprovalTool:    s.GetApproval().GetTool(),
		StartedAt:       startedAt,
		LastActivityAt:  lastActivity,
	}
}

func (m *Manager) sessionProto(s *protocol.SessionInfo) *hostapi.Session {
	out := session(s)
	if out != nil && m != nil {
		if inspector, ok := m.cfg.Agents.(SessionInspector); ok {
			out.Yolo, out.Sandbox = inspector.SessionSecurity(s.GetId())
		}
	}
	return out
}

func (h *host) SessionsListSessions(context.Context, *hostapi.ListSessionsRequest) (*hostapi.ListSessionsResponse, error) {
	out := &hostapi.ListSessionsResponse{}
	for _, s := range h.p.m.cfg.Sessions() {
		out.Sessions = append(out.Sessions, h.p.m.sessionProto(s))
	}
	return out, nil
}

func (h *host) SessionsGetSession(_ context.Context, req *hostapi.GetSessionRequest) (*hostapi.GetSessionResponse, error) {
	for _, s := range h.p.m.cfg.Sessions() {
		if s.GetId() == req.GetId() {
			return &hostapi.GetSessionResponse{Found: true, Session: h.p.m.sessionProto(s)}, nil
		}
	}
	return &hostapi.GetSessionResponse{}, nil
}

func meshNode(n *protocol.Node, selfNodeID string) *hostapi.Node {
	projects := make([]*hostapi.MeshProject, 0, len(n.GetProjects()))
	for _, p := range n.GetProjects() {
		projects = append(projects, &hostapi.MeshProject{
			Id:   p.GetId(),
			Name: p.GetName(),
		})
	}
	self := n.GetSource() == "self" || (selfNodeID != "" && n.GetId() == selfNodeID)
	return &hostapi.Node{
		Id:       n.GetId(),
		Name:     n.GetName(),
		Os:       n.GetOs(),
		Arch:     n.GetArch(),
		Link:     n.GetLink(),
		Self:     self,
		Trusted:  n.GetTrusted(),
		Projects: projects,
	}
}

func (h *host) MeshListNodes(context.Context, *hostapi.ListNodesRequest) (*hostapi.ListNodesResponse, error) {
	out := &hostapi.ListNodesResponse{}
	selfID := h.p.m.cfg.NodeID
	for _, n := range h.p.m.cfg.Nodes() {
		out.Nodes = append(out.Nodes, meshNode(n, selfID))
	}
	return out, nil
}

func (h *host) MeshListSessions(context.Context, *hostapi.MeshServiceListSessionsRequest) (*hostapi.MeshServiceListSessionsResponse, error) {
	out := &hostapi.MeshServiceListSessionsResponse{}
	for _, s := range h.p.m.cfg.MeshSessions() {
		out.Sessions = append(out.Sessions, h.p.m.sessionProto(s))
	}
	return out, nil
}

func (h *host) HttpFetch(ctx context.Context, req *hostapi.FetchRequest) (*hostapi.FetchResponse, error) {
	return h.p.m.net.fetch(ctx, h.p.id, pluginGrants{p: h.p}, h.p.netRate, req)
}

// The window's commands a plugin may run.
const (
	cmdOpenURL           = "mako.openUrl"
	cmdToast             = "mako.toast"
	cmdCopyText          = "mako.copyText"
	cmdOpenDiff          = "mako.openDiff"
	cmdSearchDiff        = "mako.searchDiff"
	cmdOpenFile          = "mako.openFile"
	cmdOpenForge         = "mako.openForge"
	cmdShowRepository    = "mako.showRepository"
	cmdCreatePullRequest = "mako.createPullRequest"
	cmdOpenTab           = "mako.openTab"
	cmdCloseTab          = "mako.closeTab"
	cmdOpenSession       = "mako.openSession"
	cmdNewSession        = "mako.newSession"
	cmdDraftMessage      = "mako.draftMessage"

	maxCopyText = 64 << 10
	// maxDraftText bounds a message a plugin drafts, or starts a session
	// with: what a session's message box holds.
	maxDraftText     = 32 << 10
	maxPluginIntents = 8
)

func (h *host) CommandsRunCommand(_ context.Context, req *hostapi.RunCommandRequest) (*hostapi.RunCommandResponse, error) {
	switch req.GetId() {
	case cmdOpenURL:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s opens a link only in answer to the user's tap or command", cmdOpenURL)
		}
		u, err := url.Parse(req.GetArg())
		if err != nil || !slices.Contains([]string{"http", "https"}, u.Scheme) || u.Host == "" || u.User != nil || len(req.GetArg()) > 2048 {
			return nil, fmt.Errorf("%s opens an http or https link, without a user in it", cmdOpenURL)
		}
		h.p.setOpenURL(u.String())
		return &hostapi.RunCommandResponse{}, nil
	case cmdToast:
		msg := strings.TrimSpace(protocol.Printable(req.GetArg()))
		if len([]rune(msg)) > 240 {
			msg = string([]rune(msg)[:240])
		}
		h.p.setToast(msg)
		return &hostapi.RunCommandResponse{}, nil
	case cmdCopyText:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s copies text only in answer to the user's tap or command", cmdCopyText)
		}
		arg := req.GetArg()
		if len(arg) > maxCopyText || !utf8.ValidString(arg) {
			return nil, fmt.Errorf("%s takes UTF-8 text of at most %d KiB", cmdCopyText, maxCopyText>>10)
		}
		h.p.setCopyText(arg)
		return &hostapi.RunCommandResponse{}, nil
	case cmdOpenDiff:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdOpenDiff)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node    string `json:"node"`
			Folder  string `json:"folder"`
			Repo    string `json:"repo"`
			Path    string `json:"path"`
			From    string `json:"from"`
			Status  string `json:"status"`
			Added   int64  `json:"added"`
			Removed int64  `json:"removed"`
			Binary  bool   `json:"binary"`
			Commit  string `json:"commit"`
			Base    string `json:"base"`
			Preview bool   `json:"preview"`
			// Pull is the pull request whose change at Commit, its
			// head, the diff is of.
			Pull       int64  `json:"pull"`
			DiffScope  string `json:"diffScope"`
			Checkpoint string `json:"checkpoint"`
			SessionID  string `json:"sessionId"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdOpenDiff, err)
		}
		if a.Pull < 0 || (a.Pull > 0 && a.Commit == "") {
			return nil, fmt.Errorf("%s: a pull request's diff needs its number and head commit", cmdOpenDiff)
		}
		if err := validatePluginDiffSelectors(a.DiffScope, a.Base, a.Commit, a.Checkpoint, a.SessionID, a.Pull); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenDiff, err)
		}
		if a.Folder == "" {
			if node, folder, ok := h.activeFolder(); ok {
				if a.Node == "" {
					a.Node = node
				}
				a.Folder = folder
			}
		}
		if err := h.allowIntentPath(a.Node, a.Folder); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenDiff, err)
		}
		if err := checkWorktreeRelPath(a.Path, false); err != nil {
			return nil, fmt.Errorf("%s: path: %w", cmdOpenDiff, err)
		}
		if err := checkWorktreeRelPath(a.From, true); err != nil {
			return nil, fmt.Errorf("%s: from: %w", cmdOpenDiff, err)
		}
		if a.Repo != "" {
			if err := h.allowIntentPath(a.Node, a.Repo); err != nil {
				return nil, fmt.Errorf("%s: repo %q is not allowed", cmdOpenDiff, a.Repo)
			}
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:       "diff",
			Node:       intentNode(a.Node),
			Folder:     a.Folder,
			Repo:       a.Repo,
			Path:       a.Path,
			From:       a.From,
			Status:     a.Status,
			Added:      a.Added,
			Removed:    a.Removed,
			Binary:     a.Binary,
			Commit:     a.Commit,
			Base:       a.Base,
			Preview:    a.Preview,
			Number:     a.Pull,
			DiffScope:  a.DiffScope,
			Checkpoint: a.Checkpoint,
			SessionId:  a.SessionID,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdSearchDiff:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdSearchDiff)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node       string `json:"node"`
			Folder     string `json:"folder"`
			Repo       string `json:"repo"`
			DiffScope  string `json:"diffScope"`
			Base       string `json:"base"`
			Commit     string `json:"commit"`
			Checkpoint string `json:"checkpoint"`
			SessionID  string `json:"sessionId"`
		}
		if raw := strings.TrimSpace(req.GetArg()); raw != "" {
			if err := json.Unmarshal([]byte(raw), &a); err != nil {
				return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdSearchDiff, err)
			}
		}
		if err := validatePluginDiffSelectors(a.DiffScope, a.Base, a.Commit, a.Checkpoint, a.SessionID, 0); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdSearchDiff, err)
		}
		if a.Folder == "" {
			if node, folder, ok := h.activeFolder(); ok {
				if a.Node == "" {
					a.Node = node
				}
				a.Folder = folder
			}
		}
		if err := h.allowIntentPath(a.Node, a.Folder); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdSearchDiff, err)
		}
		if a.Repo != "" {
			if err := h.allowIntentPath(a.Node, a.Repo); err != nil {
				return nil, fmt.Errorf("%s: repo %q is not allowed", cmdSearchDiff, a.Repo)
			}
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:       "search_diff",
			Node:       intentNode(a.Node),
			Folder:     a.Folder,
			Repo:       a.Repo,
			DiffScope:  a.DiffScope,
			Base:       a.Base,
			Commit:     a.Commit,
			Checkpoint: a.Checkpoint,
			SessionId:  a.SessionID,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdOpenFile:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdOpenFile)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node string `json:"node"`
			Path string `json:"path"`
			Line int32  `json:"line"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdOpenFile, err)
		}
		if a.Line < 0 {
			return nil, fmt.Errorf("%s: line must be >= 0", cmdOpenFile)
		}
		if a.Node == "" {
			if node, folder, ok := h.activeFolder(); ok && pathWithinOrEqual(a.Path, folder) {
				a.Node = node
			}
		}
		if err := h.allowIntentPath(a.Node, a.Path); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenFile, err)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind: "file",
			Node: intentNode(a.Node),
			Path: a.Path,
			Line: a.Line,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdOpenForge:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdOpenForge)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node   string `json:"node"`
			Folder string `json:"folder"`
			Kind   string `json:"kind"`
			Number int64  `json:"number"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdOpenForge, err)
		}
		if a.Kind != "pr" && a.Kind != "runs" {
			return nil, fmt.Errorf("%s: kind %q must be \"pr\" or \"runs\"", cmdOpenForge, a.Kind)
		}
		if a.Number < 0 {
			return nil, fmt.Errorf("%s: number must be >= 0", cmdOpenForge)
		}
		if a.Folder == "" {
			if node, folder, ok := h.activeFolder(); ok {
				if a.Node == "" {
					a.Node = node
				}
				a.Folder = folder
			}
		}
		if err := h.allowIntentPath(a.Node, a.Folder); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenForge, err)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:   a.Kind,
			Node:   intentNode(a.Node),
			Folder: a.Folder,
			Number: a.Number,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdShowRepository:
		// The source control tab shows folder, of the project's folders,
		// or the one it follows for "".
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdShowRepository)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node   string `json:"node"`
			Folder string `json:"folder"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdShowRepository, err)
		}
		if a.Folder != "" {
			if err := h.allowIntentPath(a.Node, a.Folder); err != nil && !h.isScopeFolder(a.Node, a.Folder) {
				return nil, fmt.Errorf("%s: %w", cmdShowRepository, err)
			}
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:   "repo",
			Node:   intentNode(a.Node),
			Folder: a.Folder,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdCreatePullRequest:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdCreatePullRequest)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node   string `json:"node"`
			Folder string `json:"folder"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdCreatePullRequest, err)
		}
		if a.Folder == "" {
			if node, folder, ok := h.activeFolder(); ok {
				if a.Node == "" {
					a.Node = node
				}
				a.Folder = folder
			}
		}
		if err := h.allowIntentPath(a.Node, a.Folder); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdCreatePullRequest, err)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:   "create_pr",
			Node:   intentNode(a.Node),
			Folder: a.Folder,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdOpenTab:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdOpenTab)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Block   string          `json:"block"`
			Key     string          `json:"key"`
			Title   string          `json:"title"`
			Icon    string          `json:"icon"`
			Params  json.RawMessage `json:"params"`
			Scope   string          `json:"scope"`
			Preview bool            `json:"preview"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdOpenTab, err)
		}
		decl, ok := h.tabBlockDecl(a.Block)
		if !ok {
			return nil, fmt.Errorf("%s: block %q is not a tab-slotted block of plugin %s", cmdOpenTab, a.Block, h.p.id)
		}
		key := strings.TrimSpace(a.Key)
		if key == "" {
			key = "default"
		}
		if err := validateInstanceID(key); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenTab, err)
		}
		if a.Title != "" {
			if err := checkText("tab title", a.Title, maxTitle, true); err != nil {
				return nil, fmt.Errorf("%s: %w", cmdOpenTab, err)
			}
		}
		icon := strings.TrimSpace(a.Icon)
		if icon != "" && !pluginmanifest.ValidIconName(icon) {
			return nil, fmt.Errorf("%s: icon %q is not an icon's name", cmdOpenTab, icon)
		}
		if icon == "" {
			icon = decl.Icon
		}
		if a.Scope != "" {
			if _, _, err := parseScopeKey(a.Scope); err != nil {
				return nil, fmt.Errorf("%s: %w", cmdOpenTab, err)
			}
		}
		var rawParams string
		if len(a.Params) > 0 && string(a.Params) != "null" {
			var str string
			if err := json.Unmarshal(a.Params, &str); err == nil {
				rawParams = str
			} else {
				rawParams = string(a.Params)
			}
		}
		paramsStr, err := validateTabParams(rawParams)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cmdOpenTab, err)
		}
		title := a.Title
		if title == "" {
			title = decl.Title
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:    "tab",
			Block:   blockName(h.p.id, decl.ID),
			Key:     key,
			Title:   title,
			Icon:    icon,
			Params:  paramsStr,
			Scope:   a.Scope,
			Preview: a.Preview,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdCloseTab:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdCloseTab)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Block string `json:"block"`
			Key   string `json:"key"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdCloseTab, err)
		}
		decl, ok := h.tabBlockDecl(a.Block)
		if !ok {
			return nil, fmt.Errorf("%s: block %q is not a tab-slotted block of plugin %s", cmdCloseTab, a.Block, h.p.id)
		}
		key := strings.TrimSpace(a.Key)
		if key == "" {
			key = "default"
		}
		if err := validateInstanceID(key); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdCloseTab, err)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:  "close_tab",
			Block: blockName(h.p.id, decl.ID),
			Key:   key,
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdOpenSession:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdOpenSession)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		if !(pluginGrants{p: h.p}).Has(hostapi.PermSessionsRead) {
			return nil, fmt.Errorf("%s requires %s permission", cmdOpenSession, hostapi.PermSessionsRead)
		}
		var a struct {
			SessionID string `json:"sessionId"`
			ID        string `json:"id"`
			Node      string `json:"node"`
		}
		raw := strings.TrimSpace(req.GetArg())
		if strings.HasPrefix(raw, "{") {
			if err := json.Unmarshal([]byte(raw), &a); err != nil {
				return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdOpenSession, err)
			}
		} else {
			a.SessionID = raw
		}
		sid := strings.TrimSpace(cmp.Or(a.SessionID, a.ID))
		if sid == "" || len(sid) > 128 || !utf8.ValidString(sid) {
			return nil, fmt.Errorf("%s: sessionId is required", cmdOpenSession)
		}
		found := false
		node := a.Node
		for _, s := range h.p.m.cfg.Sessions() {
			if s.GetId() == sid {
				found = true
				if node == "" {
					node = s.GetNodeId()
				}
				break
			}
		}
		if !found && h.p.m.cfg.MeshSessions != nil {
			for _, s := range h.p.m.cfg.MeshSessions() {
				if s.GetId() == sid {
					found = true
					if node == "" {
						node = s.GetNodeId()
					}
					break
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: unknown session %q", cmdOpenSession, sid)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind: "session",
			Key:  sid,
			Node: intentNode(node),
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdNewSession:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdNewSession)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		var a struct {
			Node     string `json:"node"`
			Folder   string `json:"folder"`
			Prompt   string `json:"prompt"`
			Worktree bool   `json:"worktree"`
			Branch   string `json:"branch"`
			Base     string `json:"base"`
			Start    string `json:"start"`
			// Pull starts the worktree at that pull request's head, which
			// the window fetches first.
			Pull int64 `json:"pull"`
		}
		if err := json.Unmarshal([]byte(req.GetArg()), &a); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON argument: %w", cmdNewSession, err)
		}
		if a.Folder == "" {
			if node, folder, ok := h.activeFolder(); ok {
				if a.Node == "" {
					a.Node = node
				}
				a.Folder = folder
			}
		}
		if err := h.allowIntentPath(a.Node, a.Folder); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdNewSession, err)
		}
		if a.Pull > 0 {
			// The window fetches the pull request's head: a forge read the
			// plugin asks for.
			if !(pluginGrants{p: h.p}).Has(hostapi.PermForgeRead) {
				return nil, fmt.Errorf("%s: pull requires %s permission", cmdNewSession, hostapi.PermForgeRead)
			}
			if !h.p.forgeListRate.take() {
				return nil, fmt.Errorf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin)
			}
		}
		if len(a.Prompt) > maxDraftText || !utf8.ValidString(a.Prompt) {
			return nil, fmt.Errorf("%s: prompt must be UTF-8 text of at most %d KiB", cmdNewSession, maxDraftText>>10)
		}
		for _, f := range []string{a.Branch, a.Base, a.Start} {
			if len(f) > 255 || strings.ContainsFunc(f, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return nil, fmt.Errorf("%s: branch, base and start are names of at most 255 bytes", cmdNewSession)
			}
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{
			Kind:     "new_session",
			Node:     intentNode(a.Node),
			Folder:   a.Folder,
			Text:     a.Prompt,
			Worktree: a.Worktree,
			Branch:   a.Branch,
			Base:     a.Base,
			Commit:   a.Start,
			Number:   max(a.Pull, 0),
		}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	case cmdDraftMessage:
		if !h.p.isGesture() {
			return nil, fmt.Errorf("%s runs only in answer to the user's tap or command", cmdDraftMessage)
		}
		if !h.p.canQueueIntent() {
			return nil, fmt.Errorf("at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		if !(pluginGrants{p: h.p}).Has(hostapi.PermSessionsWrite) {
			return nil, fmt.Errorf("%s requires %s permission", cmdDraftMessage, hostapi.PermSessionsWrite)
		}
		text := req.GetArg()
		if strings.TrimSpace(text) == "" || len(text) > maxDraftText || !utf8.ValidString(text) {
			return nil, fmt.Errorf("%s takes UTF-8 text of 1 byte to %d KiB", cmdDraftMessage, maxDraftText>>10)
		}
		if err := h.p.appendIntent(&protocol.PluginOpen{Kind: "draft_message", Text: text}); err != nil {
			return nil, err
		}
		return &hostapi.RunCommandResponse{}, nil
	}
	return nil, fmt.Errorf("command %q is not one a plugin may run", req.GetId())
}

func (h *host) tabBlockDecl(blockID string) (BlockDecl, bool) {
	v := h.p.current()
	if v == nil {
		return BlockDecl{}, false
	}
	for _, b := range v.man.Blocks {
		if b.ID == blockID && slices.Contains(b.Slots, "tab") {
			return b, true
		}
	}
	return BlockDecl{}, false
}

func (h *host) activeFolder() (node, folder string, ok bool) {
	inst := h.p.getActiveInstance()
	if inst == "" {
		return "", "", false
	}
	_, scopeKey := splitInstanceKey(inst)
	return protocol.ParseFolderScope(scopeKey)
}

// isScopeFolder says whether folder on node is one of the project's
// folders the active folder scope offers its block, ctx.folders.
func (h *host) isScopeFolder(node, folder string) bool {
	inst := h.p.getActiveInstance()
	if inst == "" || h.p.m.cfg.ResolveScope == nil {
		return false
	}
	_, scopeKey := splitInstanceKey(inst)
	instNode, _, ok := protocol.ParseFolderScope(scopeKey)
	if !ok || !sameGitNode(node, instNode) {
		return false
	}
	return slices.Contains(h.p.m.cfg.ResolveScope(scopeKey).Folders, folder)
}

func (h *host) allowIntentPath(node, p string) error {
	if p == "" || strings.ContainsRune(p, 0) || !utf8.ValidString(p) {
		return errors.New("path must be a non-empty valid UTF-8 path")
	}
	if hasDotDotSegment(p) {
		return fmt.Errorf("path %q must not contain \"..\" segments", p)
	}
	if instNode, instFolder, ok := h.activeFolder(); ok && sameGitNode(node, instNode) && pathWithinOrEqual(p, instFolder) {
		return nil
	}
	if h.p.hasWatchedFolderContaining(node, p) {
		return nil
	}
	if gh := h.p.m.cfg.Git; gh != nil && gh.Allowed(GitTarget{Node: gitHostNode(node), Path: p}) {
		return nil
	}
	return fmt.Errorf("path %q is not within an allowed or watched folder", p)
}

func checkWorktreeRelPath(p string, allowEmpty bool) error {
	if p == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("path is empty")
	}
	if len(p) > maxRelPath || !utf8.ValidString(p) || strings.ContainsAny(p, "\\\x00") || path.IsAbs(p) || hasDotDotSegment(p) {
		return fmt.Errorf("%q is not a valid relative worktree path", p)
	}
	return nil
}

func intentNode(node string) string {
	if node == protocol.LocalScopeNode {
		return ""
	}
	return node
}

// secretKey is the vault's name of a secret the plugin names, checked.
func (h *host) secretKey(name string) (string, error) {
	if !h.p.secRate.take() {
		return "", fmt.Errorf("the plugin called secrets more than %d times a minute", secretsPerMinute)
	}
	if !secretName.MatchString(name) {
		return "", fmt.Errorf("a secret's name is letters, digits and ._-, starting with a letter or digit, at most 64")
	}
	return vaultSecret + name, nil
}

func (h *host) SecretsGetSecret(_ context.Context, req *hostapi.GetSecretRequest) (*hostapi.GetSecretResponse, error) {
	key, err := h.secretKey(req.GetName())
	if err != nil {
		return nil, err
	}
	v, ok, err := h.p.vault.get(key)
	if err != nil {
		return nil, err
	}
	return &hostapi.GetSecretResponse{Found: ok, Value: v}, nil
}

func (h *host) SecretsSetSecret(_ context.Context, req *hostapi.SetSecretRequest) (*hostapi.SetSecretResponse, error) {
	key, err := h.secretKey(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := checkSecret("a secret", req.GetValue()); err != nil {
		return nil, err
	}
	if !h.p.vault.has(key) && len(h.p.vault.list(vaultSecret)) >= maxSecrets {
		return nil, fmt.Errorf("the plugin keeps %d secrets, its most", maxSecrets)
	}
	if err := h.p.vault.set(key, req.GetValue()); err != nil {
		return nil, err
	}
	return &hostapi.SetSecretResponse{}, nil
}

func (h *host) SecretsDeleteSecret(_ context.Context, req *hostapi.DeleteSecretRequest) (*hostapi.DeleteSecretResponse, error) {
	key, err := h.secretKey(req.GetName())
	if err != nil {
		return nil, err
	}
	found, err := h.p.vault.del(key)
	if err != nil {
		return nil, err
	}
	return &hostapi.DeleteSecretResponse{Found: found}, nil
}

func (h *host) SecretsListSecrets(context.Context, *hostapi.ListSecretsRequest) (*hostapi.ListSecretsResponse, error) {
	if !h.p.secRate.take() {
		return nil, fmt.Errorf("the plugin called secrets more than %d times a minute", secretsPerMinute)
	}
	return &hostapi.ListSecretsResponse{Names: h.p.vault.list(vaultSecret)}, nil
}

func (h *host) checkDBRate() error {
	if !h.p.dbRate.take() {
		return fmt.Errorf("the plugin called db more than %d times a minute", dbOpsPerMinute)
	}
	return nil
}

func (h *host) DbQuery(ctx context.Context, req *hostapi.QueryRequest) (*hostapi.QueryResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	return h.p.db.query(ctx, req.GetScope(), req.GetSql(), req.GetParamsJson())
}

func (h *host) DbExec(ctx context.Context, req *hostapi.ExecRequest) (*hostapi.ExecResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	return h.p.db.exec(ctx, req.GetScope(), req.GetSql(), req.GetParamsJson())
}

func (h *host) DbBatch(ctx context.Context, req *hostapi.BatchRequest) (*hostapi.BatchResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	return h.p.db.batch(ctx, req.GetScope(), req.GetStatements())
}

func (h *host) DbStats(ctx context.Context, req *hostapi.StatsRequest) (*hostapi.StatsResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	return h.p.db.stats(ctx, req.GetScope())
}

func (h *host) DbSyncEnable(ctx context.Context, req *hostapi.SyncEnableRequest) (*hostapi.SyncEnableResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	if err := h.p.db.syncEnable(ctx, req.GetScope(), req.GetTable()); err != nil {
		return nil, err
	}
	return &hostapi.SyncEnableResponse{Table: req.GetTable()}, nil
}

func (h *host) DbSyncPut(ctx context.Context, req *hostapi.SyncPutRequest) (*hostapi.SyncPutResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	ts, err := h.p.db.syncPut(ctx, req.GetScope(), req.GetTable(), req.GetId(), req.GetDocJson())
	if err != nil {
		return nil, err
	}
	return &hostapi.SyncPutResponse{UpdatedAt: float64(ts)}, nil
}

func (h *host) DbSyncDelete(ctx context.Context, req *hostapi.SyncDeleteRequest) (*hostapi.SyncDeleteResponse, error) {
	if err := h.checkDBRate(); err != nil {
		return nil, err
	}
	del, err := h.p.db.syncDelete(ctx, req.GetScope(), req.GetTable(), req.GetId())
	if err != nil {
		return nil, err
	}
	return &hostapi.SyncDeleteResponse{Deleted: del}, nil
}

func (h *host) checkDatafsRate() error {
	if !h.p.datafsRate.take() {
		return fmt.Errorf("the plugin called datafs more than %d times a minute", datafsOpsPerMinute)
	}
	return nil
}

func (h *host) DatafsReadData(_ context.Context, req *hostapi.ReadDataRequest) (*hostapi.ReadDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	return h.p.datafs.read(req.GetScope(), req.GetPath(), req.GetOffset(), req.GetLength())
}

func (h *host) DatafsWriteData(_ context.Context, req *hostapi.WriteDataRequest) (*hostapi.WriteDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	return h.p.datafs.write(req.GetScope(), req.GetPath(), req.GetText(), req.GetData(), req.GetMakeDirs())
}

func (h *host) DatafsListData(_ context.Context, req *hostapi.ListDataRequest) (*hostapi.ListDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	return h.p.datafs.list(req.GetScope(), req.GetPath(), req.GetRecursive())
}

func (h *host) DatafsStatData(_ context.Context, req *hostapi.StatDataRequest) (*hostapi.StatDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	return h.p.datafs.stat(req.GetScope(), req.GetPath())
}

func (h *host) DatafsMkdirData(_ context.Context, req *hostapi.MkdirDataRequest) (*hostapi.MkdirDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	if err := h.p.datafs.mkdir(req.GetScope(), req.GetPath()); err != nil {
		return nil, err
	}
	return &hostapi.MkdirDataResponse{}, nil
}

func (h *host) DatafsDeleteData(_ context.Context, req *hostapi.DeleteDataRequest) (*hostapi.DeleteDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	del, err := h.p.datafs.remove(req.GetScope(), req.GetPath(), req.GetRecursive())
	if err != nil {
		return nil, err
	}
	return &hostapi.DeleteDataResponse{Deleted: del}, nil
}

func (h *host) DatafsMoveData(_ context.Context, req *hostapi.MoveDataRequest) (*hostapi.MoveDataResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	if err := h.p.datafs.move(req.GetScope(), req.GetFromPath(), req.GetToPath(), req.GetMakeDirs()); err != nil {
		return nil, err
	}
	return &hostapi.MoveDataResponse{}, nil
}

func (h *host) DatafsDataStats(_ context.Context, req *hostapi.DataStatsRequest) (*hostapi.DataStatsResponse, error) {
	if err := h.checkDatafsRate(); err != nil {
		return nil, err
	}
	return h.p.datafs.stats(req.GetScope())
}

// validatePluginDiffSelectors rejects unknown diff scopes and conflicting
// selector tuples at the plugin open-intent boundary before the GUI can derive
// an unintended scope.
func validatePluginDiffSelectors(diffScope, base, commit, checkpoint, sessionID string, pull int64) error {
	scope := strings.TrimSpace(diffScope)
	base = strings.TrimSpace(base)
	commit = strings.TrimSpace(commit)
	checkpoint = strings.TrimSpace(checkpoint)
	sessionID = strings.TrimSpace(sessionID)

	if pull > 0 {
		if scope != "" || base != "" || checkpoint != "" || sessionID != "" {
			return errors.New("conflicting selectors: pull cannot be combined with diffScope/base/checkpoint/sessionId")
		}
		return nil
	}
	if scope == "" {
		// Legacy untagged openDiff / searchDiff: allow at most one selector family.
		n := 0
		for _, set := range []bool{commit != "", base != "", checkpoint != "" || sessionID != ""} {
			if set {
				n++
			}
		}
		if n > 1 {
			return errors.New("conflicting diff selectors: specify at most one of commit, base, or checkpoint/sessionId")
		}
		return nil
	}
	switch scope {
	case protocol.DiffScopeUncommitted:
		if base != "" || commit != "" || checkpoint != "" || sessionID != "" {
			return errors.New("conflicting selectors for uncommitted scope")
		}
	case protocol.DiffScopeLatestTurn:
		if base != "" || commit != "" {
			return errors.New("conflicting selectors for latest_turn scope")
		}
	case protocol.DiffScopeCommit:
		if commit == "" {
			return errors.New("commit scope requires commit")
		}
		if base != "" || checkpoint != "" || sessionID != "" {
			return errors.New("conflicting selectors for commit scope")
		}
	case protocol.DiffScopeBranch:
		if commit != "" || checkpoint != "" || sessionID != "" {
			return errors.New("conflicting selectors for branch scope")
		}
	default:
		return fmt.Errorf("unknown diffScope %q", scope)
	}
	return nil
}
