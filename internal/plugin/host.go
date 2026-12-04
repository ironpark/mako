package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ironpark/mako/internal/plugin/hostapi"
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

// CommandsRunCommand adapts the v1 string and JSON arguments to typed window requests.
func (h *host) CommandsRunCommand(ctx context.Context, req *hostapi.RunCommandRequest) (*hostapi.RunCommandResponse, error) {
	if tokenFromContext(ctx) == nil {
		var revoke func()
		var err error
		ctx, revoke, err = h.p.directWindowInvocation(ctx)
		if err != nil {
			return nil, err
		}
		defer revoke()
	}
	id, arg := req.GetId(), req.GetArg()
	var err error
	switch id {
	case cmdOpenURL:
		err = h.WindowOpenURL(ctx, OpenURLRequest{URL: arg})
	case cmdToast:
		err = h.WindowToast(ctx, ToastRequest{Message: arg})
	case cmdCopyText:
		err = h.WindowCopyText(ctx, CopyTextRequest{Text: arg})
	case cmdOpenDiff:
		err = runWindowJSON(ctx, id, arg, h.WindowOpenDiff)
	case cmdSearchDiff:
		if strings.TrimSpace(arg) == "" {
			arg = "{}"
		}
		err = runWindowJSON(ctx, id, arg, h.WindowSearchDiff)
	case cmdOpenFile:
		err = runWindowJSON(ctx, id, arg, h.WindowOpenFile)
	case cmdOpenForge:
		err = runWindowJSON(ctx, id, arg, h.WindowOpenForge)
	case cmdShowRepository:
		err = runWindowJSON(ctx, id, arg, h.WindowShowRepository)
	case cmdCreatePullRequest:
		err = runWindowJSON(ctx, id, arg, h.WindowCreatePullRequest)
	case cmdOpenTab:
		err = runWindowJSON(ctx, id, arg, h.openTabV1)
	case cmdCloseTab:
		err = runWindowJSON(ctx, id, arg, h.WindowCloseTab)
	case cmdOpenSession:
		err = h.openSessionV1(ctx, arg)
	case cmdNewSession:
		err = runWindowJSON(ctx, id, arg, h.WindowNewSession)
	case cmdDraftMessage:
		err = h.WindowDraftMessage(ctx, DraftMessageRequest{Text: arg})
	default:
		err = hostErrorf(ErrNotFound, "command %q is not one a plugin may run", id)
	}
	if err != nil {
		return nil, err
	}
	return &hostapi.RunCommandResponse{}, nil
}

func runWindowJSON[T any](ctx context.Context, id, arg string, run func(context.Context, T) error) error {
	var a T
	if err := json.Unmarshal([]byte(arg), &a); err != nil {
		return hostErrorf(ErrInvalidArgument, "%s: invalid JSON argument: %w", id, err)
	}
	return run(ctx, a)
}

func (h *host) openSessionV1(ctx context.Context, arg string) error {
	raw := strings.TrimSpace(arg)
	if !strings.HasPrefix(raw, "{") {
		return h.WindowOpenSession(ctx, OpenSessionRequest{SessionID: raw})
	}
	var a struct {
		OpenSessionRequest
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return hostErrorf(ErrInvalidArgument, "%s: invalid JSON argument: %w", cmdOpenSession, err)
	}
	a.SessionID = cmp.Or(a.SessionID, a.ID)
	return h.WindowOpenSession(ctx, a.OpenSessionRequest)
}

func (h *host) openTabV1(ctx context.Context, arg struct {
	OpenTabRequest
	Params json.RawMessage `json:"params"`
}) error {
	a := arg.OpenTabRequest
	if len(arg.Params) != 0 && string(arg.Params) != "null" {
		if err := json.Unmarshal(arg.Params, &a.Params); err != nil {
			a.Params = string(arg.Params)
		}
	}
	return h.WindowOpenTab(ctx, a)
}

// secretKey is the vault's name of a secret the plugin names, checked.
func (h *host) secretKey(name string) (string, error) {
	if ok, retry := h.p.secRate.takeWithRetry(); !ok {
		return "", rateLimited(retry, fmt.Sprintf("the plugin called secrets more than %d times a minute", secretsPerMinute))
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
	if ok, retry := h.p.secRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called secrets more than %d times a minute", secretsPerMinute))
	}
	return &hostapi.ListSecretsResponse{Names: h.p.vault.list(vaultSecret)}, nil
}

func (h *host) checkDBRate() error {
	if ok, retry := h.p.dbRate.takeWithRetry(); !ok {
		return rateLimited(retry, fmt.Sprintf("the plugin called db more than %d times a minute", dbOpsPerMinute))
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
	if ok, retry := h.p.datafsRate.takeWithRetry(); !ok {
		return rateLimited(retry, fmt.Sprintf("the plugin called datafs more than %d times a minute", datafsOpsPerMinute))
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
