package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/wire/protocol"
)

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

// emitWindowEffect commits to the invocation response under the same lock as revoke.
// Validation may have called a backend and outlived the guest invocation.
func (h *host) emitWindowEffect(ctx context.Context, gesture GesturePolicy, emit func(*protocol.PluginDone)) error {
	p := h.p
	t := tokenFromContext(ctx)
	p.effectMu.Lock()
	defer p.effectMu.Unlock()
	if t == nil || t.p != p || !t.liveLocked(ctx) {
		return &HostError{Code: ErrCanceled, Message: "the window invocation has ended"}
	}
	if gesture != GestureNone {
		if p.invocations.intents >= maxPluginIntents {
			return hostErrorf(ErrQuotaExceeded, "at most %d window intents may be queued per gesture", maxPluginIntents)
		}
		p.invocations.intents++
	}
	if p.effects == nil {
		p.effects = &protocol.PluginDone{}
	}
	emit(p.effects)
	return nil
}

func (h *host) appendWindowIntent(ctx context.Context, intent *protocol.PluginOpen) error {
	return h.emitWindowEffect(ctx, GestureAny, func(e *protocol.PluginDone) { e.Open = append(e.Open, intent) })
}

func (h *host) WindowOpenUrl(ctx context.Context, a *hostapi.OpenUrlRequest) (*hostapi.OpenUrlResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	u, err := url.Parse(a.Url)
	if err != nil || !slices.Contains([]string{"http", "https"}, u.Scheme) || u.Host == "" || u.User != nil || len(a.Url) > 2048 {
		return nil, hostErrorf(ErrInvalidArgument, "%s opens an http or https link, without a user in it", cmdOpenURL)
	}
	return &hostapi.OpenUrlResponse{}, h.emitWindowEffect(ctx, GestureAny, func(e *protocol.PluginDone) { e.OpenUrl = u.String() })
}

func (h *host) WindowToast(ctx context.Context, a *hostapi.ToastRequest) (*hostapi.ToastResponse, error) {
	if err := checkGesture(ctx, GestureNone); err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(protocol.Printable(a.Message))
	if len([]rune(msg)) > 240 {
		msg = string([]rune(msg)[:240])
	}
	return &hostapi.ToastResponse{}, h.emitWindowEffect(ctx, GestureNone, func(e *protocol.PluginDone) {
		e.Toast = msg
		if ds := h.p.bgDispatches; len(ds) > 0 && ds[len(ds)-1].body == "" {
			ds[len(ds)-1].body = msg
		}
	})
}

func (h *host) WindowCopyText(ctx context.Context, a *hostapi.CopyTextRequest) (*hostapi.CopyTextResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	arg := a.Text
	if len(arg) > maxCopyText || !utf8.ValidString(arg) {
		return nil, hostErrorf(ErrInvalidArgument, "%s takes UTF-8 text of at most %d KiB", cmdCopyText, maxCopyText>>10)
	}
	return &hostapi.CopyTextResponse{}, h.emitWindowEffect(ctx, GestureAny, func(e *protocol.PluginDone) { e.CopyText = arg })
}

func (h *host) WindowOpenDiff(ctx context.Context, a *hostapi.OpenDiffRequest) (*hostapi.OpenDiffResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if int64(a.Pull) < 0 || (int64(a.Pull) > 0 && a.Commit == "") {
		return nil, hostErrorf(ErrInvalidArgument, "%s: a pull request's diff needs its number and head commit", cmdOpenDiff)
	}
	if err := validatePluginDiffSelectors(enumText(a.GetDiffScope(), "DIFF_SCOPE_"), a.Base, a.Commit, a.Checkpoint, a.SessionId, int64(a.Pull)); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenDiff, err)
	}
	a.Node, a.Folder = h.windowFolder(ctx, a.Node, a.Folder)
	if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenDiff, err)
	}
	if err := checkWorktreeRelPath(a.Path, false); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: path: %w", cmdOpenDiff, err)
	}
	if err := checkWorktreeRelPath(a.From, true); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: from: %w", cmdOpenDiff, err)
	}
	if a.Repo != "" {
		if err := h.allowIntentPath(ctx, a.Node, a.Repo); err != nil {
			return nil, hostErrorf(ErrInvalidArgument, "%s: repo %q is not allowed", cmdOpenDiff, a.Repo)
		}
	}
	return &hostapi.OpenDiffResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:       "diff",
		Node:       intentNode(a.Node),
		Folder:     a.Folder,
		Repo:       a.Repo,
		Path:       a.Path,
		From:       a.From,
		Status:     enumText(a.GetStatus(), "GIT_FILE_STATUS_"),
		Added:      int64(a.Added),
		Removed:    int64(a.Removed),
		Binary:     a.Binary,
		Commit:     a.Commit,
		Base:       a.Base,
		Preview:    a.Preview,
		Number:     int64(a.Pull),
		DiffScope:  enumText(a.GetDiffScope(), "DIFF_SCOPE_"),
		Checkpoint: a.Checkpoint,
		SessionId:  a.SessionId,
	})
}

func (h *host) WindowSearchDiff(ctx context.Context, a *hostapi.SearchDiffRequest) (*hostapi.SearchDiffResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if err := validatePluginDiffSelectors(enumText(a.GetDiffScope(), "DIFF_SCOPE_"), a.Base, a.Commit, a.Checkpoint, a.SessionId, 0); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdSearchDiff, err)
	}
	a.Node, a.Folder = h.windowFolder(ctx, a.Node, a.Folder)
	if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdSearchDiff, err)
	}
	if a.Repo != "" {
		if err := h.allowIntentPath(ctx, a.Node, a.Repo); err != nil {
			return nil, hostErrorf(ErrInvalidArgument, "%s: repo %q is not allowed", cmdSearchDiff, a.Repo)
		}
	}
	return &hostapi.SearchDiffResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:       "search_diff",
		Node:       intentNode(a.Node),
		Folder:     a.Folder,
		Repo:       a.Repo,
		DiffScope:  enumText(a.GetDiffScope(), "DIFF_SCOPE_"),
		Base:       a.Base,
		Commit:     a.Commit,
		Checkpoint: a.Checkpoint,
		SessionId:  a.SessionId,
	})
}

func (h *host) WindowOpenFile(ctx context.Context, a *hostapi.OpenFileRequest) (*hostapi.OpenFileResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if a.Line > math.MaxInt32 {
		return nil, hostErrorf(ErrInvalidArgument, "%s: line exceeds the supported range", cmdOpenFile)
	}
	if a.Node == "" {
		if node, folder, ok := h.activeFolder(ctx); ok && pathWithinOrEqual(a.Path, folder) {
			a.Node = node
		}
	}
	if err := h.allowIntentPath(ctx, a.Node, a.Path); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenFile, err)
	}
	return &hostapi.OpenFileResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind: "file",
		Node: intentNode(a.Node),
		Path: a.Path,
		Line: int32(a.Line),
	})
}

func (h *host) WindowOpenForge(ctx context.Context, a *hostapi.OpenForgeRequest) (*hostapi.OpenForgeResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if a.Kind != hostapi.ForgeView_FORGE_VIEW_PR && a.Kind != hostapi.ForgeView_FORGE_VIEW_RUNS {
		return nil, hostErrorf(ErrInvalidArgument, "%s: kind %q must be \"pr\" or \"runs\"", cmdOpenForge, enumText(a.Kind, "FORGE_VIEW_"))
	}
	number := int64(a.Number)
	if a.Kind == hostapi.ForgeView_FORGE_VIEW_RUNS && a.Number != 0 {
		return nil, hostErrorf(ErrInvalidArgument, "use runId for a forge run")
	}
	if a.RunId != "" {
		var err error
		number, err = parseRunID(a.RunId)
		if err != nil || a.Kind != hostapi.ForgeView_FORGE_VIEW_RUNS {
			return nil, hostErrorf(ErrInvalidArgument, "invalid forge run id")
		}
	}
	a.Node, a.Folder = h.windowFolder(ctx, a.Node, a.Folder)
	if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenForge, err)
	}
	return &hostapi.OpenForgeResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:   enumText(a.Kind, "FORGE_VIEW_"),
		Node:   intentNode(a.Node),
		Folder: a.Folder,
		Number: number,
	})
}

func (h *host) WindowShowRepository(ctx context.Context, a *hostapi.ShowRepositoryRequest) (*hostapi.ShowRepositoryResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	// The source control tab shows folder, of the project's folders,
	// or the one it follows for "".

	if a.Folder != "" {
		if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil && !h.isScopeFolder(ctx, a.Node, a.Folder) {
			return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdShowRepository, err)
		}
	}
	return &hostapi.ShowRepositoryResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:   "repo",
		Node:   intentNode(a.Node),
		Folder: a.Folder,
	})
}

func (h *host) WindowCreatePullRequest(ctx context.Context, a *hostapi.CreatePullRequestRequest) (*hostapi.CreatePullRequestResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	a.Node, a.Folder = h.windowFolder(ctx, a.Node, a.Folder)
	if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdCreatePullRequest, err)
	}
	return &hostapi.CreatePullRequestResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:   "create_pr",
		Node:   intentNode(a.Node),
		Folder: a.Folder,
	})
}

func (h *host) WindowOpenTab(ctx context.Context, a *hostapi.OpenTabRequest) (*hostapi.OpenTabResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	decl, ok := h.tabBlockDecl(a.Block)
	if !ok {
		return nil, hostErrorf(ErrInvalidArgument, "%s: block %q is not a tab-slotted block of plugin %s", cmdOpenTab, a.Block, h.p.id)
	}
	key := strings.TrimSpace(a.Key)
	if key == "" {
		key = "default"
	}
	if err := validateInstanceID(key); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenTab, err)
	}
	if a.Title != "" {
		if err := checkText("tab title", a.Title, maxTitle, true); err != nil {
			return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenTab, err)
		}
	}
	icon := strings.TrimSpace(a.Icon)
	if icon != "" && !pluginmanifest.ValidIconName(icon) {
		return nil, hostErrorf(ErrInvalidArgument, "%s: icon %q is not an icon's name", cmdOpenTab, icon)
	}
	if icon == "" {
		icon = decl.Icon
	}
	if a.Scope != "" {
		if _, _, err := parseScopeKey(a.Scope); err != nil {
			return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenTab, err)
		}
	}
	var params string
	if a.Params != nil {
		b, err := json.Marshal(a.Params)
		if err != nil {
			return nil, err
		}
		params = string(b)
	}
	paramsStr, err := validateTabParams(params)
	if err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdOpenTab, err)
	}
	title := a.Title
	if title == "" {
		title = decl.Title
	}
	return &hostapi.OpenTabResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:    "tab",
		Block:   blockName(h.p.id, decl.ID),
		Key:     key,
		Title:   title,
		Icon:    icon,
		Params:  paramsStr,
		Scope:   a.Scope,
		Preview: a.Preview,
	})
}

func (h *host) WindowCloseTab(ctx context.Context, a *hostapi.CloseTabRequest) (*hostapi.CloseTabResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	decl, ok := h.tabBlockDecl(a.Block)
	if !ok {
		return nil, hostErrorf(ErrInvalidArgument, "%s: block %q is not a tab-slotted block of plugin %s", cmdCloseTab, a.Block, h.p.id)
	}
	key := strings.TrimSpace(a.Key)
	if key == "" {
		key = "default"
	}
	if err := validateInstanceID(key); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdCloseTab, err)
	}
	return &hostapi.CloseTabResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:  "close_tab",
		Block: blockName(h.p.id, decl.ID),
		Key:   key,
	})
}

func (h *host) WindowOpenSession(ctx context.Context, a *hostapi.OpenSessionRequest) (*hostapi.OpenSessionResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if !(pluginGrants{p: h.p}).Has(hostapi.PermSessionsRead) {
		return nil, hostErrorf(ErrPermissionDenied, "%s requires %s permission", cmdOpenSession, hostapi.PermSessionsRead)
	}

	sid := strings.TrimSpace(a.SessionId)
	if sid == "" || len(sid) > 128 || !utf8.ValidString(sid) {
		return nil, hostErrorf(ErrInvalidArgument, "%s: sessionId is required", cmdOpenSession)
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
		return nil, hostErrorf(ErrNotFound, "%s: unknown session %q", cmdOpenSession, sid)
	}
	return &hostapi.OpenSessionResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind: "session",
		Key:  sid,
		Node: intentNode(node),
	})
}

func (h *host) WindowNewSession(ctx context.Context, a *hostapi.NewSessionRequest) (*hostapi.NewSessionResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	a.Node, a.Folder = h.windowFolder(ctx, a.Node, a.Folder)
	if err := h.allowIntentPath(ctx, a.Node, a.Folder); err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "%s: %w", cmdNewSession, err)
	}
	if int64(a.Pull) > 0 {
		// The window fetches the pull request's head: a forge read the
		// plugin asks for.
		if !(pluginGrants{p: h.p}).Has(hostapi.PermForgeRead) {
			return nil, hostErrorf(ErrPermissionDenied, "%s: pull requires %s permission", cmdNewSession, hostapi.PermForgeRead)
		}
		if ok, retry := h.p.rates.forgeList.takeWithRetry(); !ok {
			return nil, rateLimited(retry, fmt.Sprintf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin))
		}
	}
	if len(a.Prompt) > maxDraftText || !utf8.ValidString(a.Prompt) {
		return nil, hostErrorf(ErrInvalidArgument, "%s: prompt must be UTF-8 text of at most %d KiB", cmdNewSession, maxDraftText>>10)
	}
	for _, f := range []string{a.Branch, a.Base, a.Start} {
		if len(f) > 255 || strings.ContainsFunc(f, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return nil, hostErrorf(ErrInvalidArgument, "%s: branch, base and start are names of at most 255 bytes", cmdNewSession)
		}
	}
	return &hostapi.NewSessionResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{
		Kind:     "new_session",
		Node:     intentNode(a.Node),
		Folder:   a.Folder,
		Text:     a.Prompt,
		Worktree: a.Worktree,
		Branch:   a.Branch,
		Base:     a.Base,
		Commit:   a.Start,
		Number:   max(int64(a.Pull), 0),
	})
}

func (h *host) WindowDraftMessage(ctx context.Context, a *hostapi.DraftMessageRequest) (*hostapi.DraftMessageResponse, error) {
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, err
	}
	if !(pluginGrants{p: h.p}).Has(hostapi.PermSessionsWrite) {
		return nil, hostErrorf(ErrPermissionDenied, "%s requires %s permission", cmdDraftMessage, hostapi.PermSessionsWrite)
	}
	text := a.Text
	if strings.TrimSpace(text) == "" || len(text) > maxDraftText || !utf8.ValidString(text) {
		return nil, hostErrorf(ErrInvalidArgument, "%s takes UTF-8 text of 1 byte to %d KiB", cmdDraftMessage, maxDraftText>>10)
	}
	return &hostapi.DraftMessageResponse{}, h.appendWindowIntent(ctx, &protocol.PluginOpen{Kind: "draft_message", Text: text})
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

func (h *host) windowFolder(ctx context.Context, node, folder string) (string, string) {
	if folder == "" {
		if activeNode, activeFolder, ok := h.activeFolder(ctx); ok {
			if node == "" {
				node = activeNode
			}
			folder = activeFolder
		}
	}
	return node, folder
}

func (h *host) activeFolder(ctx context.Context) (node, folder string, ok bool) {
	in, _ := invocationFromContext(ctx)
	inst := in.MountKey
	if inst == "" {
		return "", "", false
	}
	_, scopeKey := splitInstanceKey(inst)
	return protocol.ParseFolderScope(scopeKey)
}

// isScopeFolder says whether folder on node is one of the project's
// folders the active folder scope offers its block, ctx.folders.
func (h *host) isScopeFolder(ctx context.Context, node, folder string) bool {
	in, _ := invocationFromContext(ctx)
	inst := in.MountKey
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

func (h *host) allowIntentPath(ctx context.Context, node, p string) error {
	if p == "" || strings.ContainsRune(p, 0) || !utf8.ValidString(p) {
		return errors.New("path must be a non-empty valid UTF-8 path")
	}
	if hasDotDotSegment(p) {
		return fmt.Errorf("path %q must not contain \"..\" segments", p)
	}
	if instNode, instFolder, ok := h.activeFolder(ctx); ok && sameGitNode(node, instNode) && pathWithinOrEqual(p, instFolder) {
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
