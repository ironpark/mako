package codexbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const codexModelListTimeout = 3 * time.Second

// codexEffortOrder defines the canonical ascending display order for Codex
// reasoning effort tiers.
var codexEffortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// codexAllowedModes returns the Mako permission modes selectable on a managed
// Codex session. When Mako's workspace sandbox wraps Codex, Codex's own
// read-only and workspace-write sandboxes are omitted because nested sandboxes
// (e.g. Seatbelt inside Seatbelt on macOS) break command execution.
func codexAllowedModes(sandboxed bool) []string {
	if sandboxed {
		return []string{"default", "plan", "bypassPermissions"}
	}
	return []string{"default", "readOnly", "acceptEdits", "plan", "bypassPermissions"}
}

func codexCatalogModelIDs(models []agent.ModelInfo) []string {
	if len(models) == 0 {
		return nil
	}
	ids := make([]string, 0, len(models))
	for _, m := range models {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func codexCatalogEfforts(models []agent.ModelInfo) []string {
	if len(models) == 0 {
		return nil
	}
	present := map[string]string{}
	var extras []string
	for _, m := range models {
		for _, e := range m.Efforts {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			key := strings.ToLower(e)
			if _, ok := present[key]; !ok {
				present[key] = e
				if !slices.Contains(codexEffortOrder, key) {
					extras = append(extras, e)
				}
			}
		}
	}
	if len(present) == 0 {
		return nil
	}
	out := make([]string, 0, len(present))
	for _, key := range codexEffortOrder {
		if v, ok := present[key]; ok {
			out = append(out, v)
		}
	}
	out = append(out, extras...)
	return out
}

func ParseApproval(raw json.RawMessage) string {
	var approval string
	if json.Unmarshal(raw, &approval) == nil {
		return strings.TrimSpace(approval)
	}
	return ""
}

func NormalizeSandbox(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil && str != "" {
		return appserver.SandboxModeOf(str)
	}
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Type != "" {
		return appserver.SandboxModeOf(obj.Type)
	}
	return ""
}

// codexModeToSettings gives the Codex settings that stand for a Mako
// permission mode, which appserver.PermissionMode reads back.
//
// "default", which the GUI calls "Ask first", is Codex's "untrusted"
// policy: it asks before every command and edit it does not know to be
// harmless, then runs what was allowed in the workspace sandbox and asks
// again to leave it. Codex's own "on-request" asks only to leave the
// sandbox, so it stands for the modes that let the agent work unasked
// inside one.
//
// In Mako's own workspace sandbox (sandboxed) Codex runs without its own,
// which cannot nest, and Mako's holds the writes in.
func codexModeToSettings(
	mode string,
	sandboxed bool,
	writableRoots []string,
	effectiveModel, effectiveEffort string,
) (approval, sandboxStr string, sandboxPolicy *appserver.SandboxPolicy, collab *appserver.CollaborationMode, ok bool) {
	var effortPtr *string
	if effectiveEffort != "" {
		effortPtr = new(effectiveEffort)
	}
	makeCollab := func(kind string) *appserver.CollaborationMode {
		if effectiveModel == "" {
			return nil
		}
		return &appserver.CollaborationMode{
			Mode: kind,
			Settings: appserver.CollaborationSettings{
				Model:           effectiveModel,
				ReasoningEffort: effortPtr,
			},
		}
	}
	switch mode {
	case "plan":
		return "", "", nil, makeCollab("plan"), true
	case "bypassPermissions":
		return "never", "danger-full-access", appserver.SandboxDangerFullAccess(), makeCollab("default"), true
	case "default":
		if sandboxed {
			return "untrusted", appserver.FullAccess, appserver.SandboxDangerFullAccess(), makeCollab("default"), true
		}
		return "untrusted", "workspace-write", appserver.SandboxWorkspaceWrite(writableRoots), makeCollab("default"), true
	case "acceptEdits":
		if sandboxed {
			return "", "", nil, nil, false
		}
		return "on-request", "workspace-write", appserver.SandboxWorkspaceWrite(writableRoots), makeCollab("default"), true
	case "readOnly":
		if sandboxed {
			return "", "", nil, nil, false
		}
		return "on-request", "read-only", appserver.SandboxReadOnly(), makeCollab("default"), true
	default:
		return "", "", nil, nil, false
	}
}

func findCodexCatalogModel(catalog []agent.ModelInfo, id string) (agent.ModelInfo, bool) {
	for _, m := range catalog {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return agent.ModelInfo{}, false
}

func matchEffortInList(efforts []string, target string) (string, bool) {
	for _, e := range efforts {
		if strings.EqualFold(e, target) {
			return e, true
		}
	}
	return "", false
}

func codexDefaultEffortForModel(entries []appserver.ModelListEntry, m agent.ModelInfo) string {
	for _, e := range entries {
		if strings.EqualFold(cmp.Or(e.ID, e.Model), m.ID) && e.DefaultReasoningEffort != "" {
			if len(m.Efforts) == 0 {
				return e.DefaultReasoningEffort
			}
			if canonical, ok := matchEffortInList(m.Efforts, e.DefaultReasoningEffort); ok {
				return canonical
			}
		}
	}
	if canonical, ok := matchEffortInList(m.Efforts, "medium"); ok {
		return canonical
	}
	if len(m.Efforts) > 0 {
		return m.Efforts[0]
	}
	return ""
}

// FetchModelCatalog queries available models from the live app-server
// client, falling back to Codex's local models_cache.json if the live query
// fails or returns no models.
func FetchModelCatalog(ctx context.Context, client *appserver.AppServerClient, env map[string]string) (entries []appserver.ModelListEntry, models []agent.ModelInfo, defaultModel, defaultEffort string) {
	if client != nil {
		qctx, cancel := context.WithTimeout(ctx, codexModelListTimeout)
		got, err := client.ListAllModels(qctx)
		cancel()
		if err == nil && len(got) > 0 {
			models, defaultModel, defaultEffort = appserver.ModelEntriesToInfos(got)
			if len(models) > 0 {
				return got, models, defaultModel, defaultEffort
			}
		}
	}
	if cached := codexCachedCatalog(ctx, env); len(cached) > 0 {
		return nil, cached, "", ""
	}
	return nil, nil, "", ""
}

// codexCachedCatalog asks the registered Codex driver's model catalog, which
// reads Codex's local models cache, through the capability interface rather
// than the concrete driver package. It is cache-only: it runs no codex, the
// session's own app-server (in its sandbox) being the one that is asked.
func codexCachedCatalog(ctx context.Context, env map[string]string) []agent.ModelInfo {
	entry, ok := agentreg.Lookup("codex")
	if !ok {
		return nil
	}
	catalog, ok := entry.Driver.(agent.ModelCatalog)
	if !ok {
		return nil
	}
	models, err := catalog.Catalog(ctx, agent.CatalogRequest{Env: env, Mode: agent.CatalogCacheOnly})
	if err != nil {
		return nil
	}
	return models
}

// persistedCodexOverrides is the durable JSON representation stored in
// RunPersist.Exec.CodexOverrides so runtime Codex control overrides survive
// daemon restart reattachment (#184-4).
type persistedCodexOverrides struct {
	Model            string `json:"model,omitempty"`
	ModelDirty       bool   `json:"model_dirty,omitempty"`
	Effort           string `json:"effort,omitempty"`
	EffortDirty      bool   `json:"effort_dirty,omitempty"`
	Mode             string `json:"mode,omitempty"`
	ModeDirty        bool   `json:"mode_dirty,omitempty"`
	Approval         string `json:"approval,omitempty"`
	Sandbox          string `json:"sandbox,omitempty"`
	ServiceTier      string `json:"service_tier,omitempty"`
	ServiceTierDirty bool   `json:"service_tier_dirty,omitempty"`
}

func (p persistedCodexOverrides) collabMode() string {
	if p.Mode == "plan" {
		return "plan"
	}
	return "default"
}

func (p persistedCodexOverrides) isZero() bool {
	return p == (persistedCodexOverrides{})
}

func (b *Bridge) isSandboxedLocked() bool {
	if b.sandboxed {
		return true
	}
	if b.launchCfg != nil && (b.launchCfg.Sandboxed || b.launchCfg.Sandbox != nil) {
		return true
	}
	if b.run != nil && b.run.Persist().Launch.Sandbox != "" {
		return true
	}
	if b.store != nil && b.sessionID != "" {
		if mode, known := b.store.Sandbox(b.sessionID); known && mode != "" {
			return true
		}
	}
	return false
}

// IsSandboxed reports whether this bridge runs under Mako's workspace sandbox.
func (b *Bridge) IsSandboxed() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.isSandboxedLocked()
}

// ControlsSnapshot returns the current dynamic control options advertised by b.
func (b *Bridge) ControlsSnapshot() (modes, modelIDs, efforts []string, protoCatalog []*protocol.AgentModel, ok bool) {
	if b == nil {
		return nil, nil, nil, nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.controlsSnapshotLocked()
}

func (b *Bridge) snapshotPersistedOverridesLocked() persistedCodexOverrides {
	return persistedCodexOverrides{
		Model:            b.modelOverride,
		ModelDirty:       b.modelDirty,
		Effort:           b.effortOverride,
		EffortDirty:      b.effortDirty,
		Mode:             b.modeOverride,
		ModeDirty:        b.modeDirty,
		Approval:         b.approvalPolicy,
		Sandbox:          b.sandboxMode,
		ServiceTier:      b.serviceTierOverride,
		ServiceTierDirty: b.serviceTierDirty,
	}
}

func (b *Bridge) persistOverrides() {
	if b == nil {
		return
	}
	b.mu.Lock()
	store, run := b.store, b.run
	if store == nil || run == nil {
		b.mu.Unlock()
		return
	}
	snap := b.snapshotPersistedOverridesLocked()
	b.mu.Unlock()

	var raw json.RawMessage
	if !snap.isZero() {
		if encoded, err := json.Marshal(snap); err == nil {
			raw = encoded
		}
	}
	_, _ = store.RunSetExec(run, func(ex *sessionstore.ExecState) {
		ex.CodexOverrides = raw
	})
}

// applyPersistedOverridesLocked restores runtime Codex control overrides from
// RunPersist.Exec.CodexOverrides during crash reattachment (#184-4). Any mode
// disallowed under Mako's workspace sandbox is rejected so reattached sandboxed
// sessions never inherit relaxed nested-sandbox modes.
func (b *Bridge) applyPersistedOverridesLocked(raw json.RawMessage, snap *BootSnapshot) {
	if len(raw) == 0 {
		return
	}
	var ov persistedCodexOverrides
	if err := json.Unmarshal(raw, &ov); err != nil || ov.isZero() {
		return
	}
	sandboxed := b.isSandboxedLocked()
	if ov.Mode != "" && ov.Mode != appserver.PermissionMode(ov.Approval, ov.Sandbox, ov.collabMode()) {
		// The thread runs with settings that no longer stand for the mode it
		// was put in, as an "Ask first" of an earlier Mako that never asked:
		// put it in the mode again.
		if approval, sandbox, _, _, ok := codexModeToSettings(ov.Mode, sandboxed, nil, "", ""); ok {
			ov.Approval, ov.Sandbox, ov.ModeDirty = approval, sandbox, true
		}
	}
	if ov.Model != "" {
		b.modelOverride = ov.Model
		b.modelDirty = ov.ModelDirty
		b.model = ov.Model
		if snap != nil {
			snap.Model = ov.Model
			snap.Usage.Model = ov.Model
		}
	}
	if ov.Effort != "" {
		b.effortOverride = ov.Effort
		b.effortDirty = ov.EffortDirty
		b.effort = ov.Effort
		if snap != nil {
			snap.Effort = ov.Effort
			snap.Usage.Effort = ov.Effort
		}
	}
	if ov.Mode != "" && slices.Contains(codexAllowedModes(sandboxed), ov.Mode) {
		b.modeOverride = ov.Mode
		b.modeDirty = ov.ModeDirty
		b.permissionMode = ov.Mode
		b.collabMode = ov.collabMode()
		if snap != nil {
			snap.PermMode = ov.Mode
			snap.CollabMode = b.collabMode
			snap.Usage.PermissionMode = ov.Mode
		}
	}
	if ov.Approval != "" {
		b.approvalPolicy = ov.Approval
		if snap != nil {
			snap.Approval = ov.Approval
		}
	}
	if ov.Sandbox != "" {
		normSB := appserver.SandboxModeOf(ov.Sandbox)
		if !sandboxed || normSB == appserver.FullAccess {
			b.sandboxMode = normSB
			if snap != nil {
				snap.Sandbox = normSB
			}
		}
	}
	if ov.ServiceTier != "" {
		b.serviceTierOverride = ov.ServiceTier
		b.serviceTierDirty = ov.ServiceTierDirty
		b.fastMode = appserver.IsFastServiceTier(ov.ServiceTier)
		b.initFastMode = b.fastMode
		if snap != nil {
			snap.FastMode = b.fastMode
			snap.Usage.FastMode = new(b.fastMode)
		}
	}
}

func (b *Bridge) writableRootsLocked() []string {
	if b.launchCfg == nil {
		return nil
	}
	return slices.Clone(b.launchCfg.Split.WritableRoots)
}

func (b *Bridge) serverEnvLocked() map[string]string {
	if b.launchCfg == nil {
		return nil
	}
	return b.launchCfg.ServerEnv
}

func (b *Bridge) controlsSnapshotLocked() (modes, modelIDs, efforts []string, protoCatalog []*protocol.AgentModel, ok bool) {
	if b.closed || (b.client == nil && len(b.modelCatalog) == 0) {
		return nil, nil, nil, nil, false
	}
	modes = codexAllowedModes(b.isSandboxedLocked())
	modelIDs = codexCatalogModelIDs(b.modelCatalog)
	efforts = codexCatalogEfforts(b.modelCatalog)
	if len(b.modelCatalog) > 0 {
		protoCatalog = bridgehost.ToProtoModels(b.modelCatalog)
	}
	return modes, modelIDs, efforts, protoCatalog, true
}

func (b *Bridge) publishControls(s *session.Session) {
	if b == nil || s == nil {
		return
	}
	b.mu.Lock()
	modes, modelIDs, efforts, protoCatalog, ok := b.controlsSnapshotLocked()
	store, run := b.store, b.run
	b.mu.Unlock()
	if !ok {
		return
	}
	s.SetDynamicControls(modes, modelIDs, efforts, protoCatalog)
	if store != nil && run != nil {
		store.RunReportProvider(run, sessionstore.ProviderUpdate{
			Controls:    s.Info().GetControls(),
			SetControls: true,
		})
	}
}

func (b *Bridge) hasPendingSettingsLocked() bool {
	return (b.serviceTierDirty && b.serviceTierOverride != "") ||
		(b.modelDirty && b.modelOverride != "") ||
		(b.effortDirty && b.effortOverride != "") ||
		(b.modeDirty && b.modeOverride != "")
}

func (b *Bridge) applyTurnStartOverridesLocked(params *appserver.TurnStartParams) (sentModel, sentEffort, sentMode, sentTier string) {
	if b.serviceTierDirty && b.serviceTierOverride != "" {
		params.ServiceTier = b.serviceTierOverride
		sentTier = b.serviceTierOverride
	}
	if b.modelDirty && b.modelOverride != "" {
		params.Model = b.modelOverride
		sentModel = b.modelOverride
	}
	if b.effortDirty && b.effortOverride != "" {
		params.Effort = b.effortOverride
		sentEffort = b.effortOverride
	}
	if b.modeDirty && b.modeOverride != "" {
		effectiveModel := cmp.Or(b.modelOverride, b.model)
		effectiveEffort := cmp.Or(b.effortOverride, b.effort)
		approval, _, sandboxPolicy, collab, ok := codexModeToSettings(
			b.modeOverride, b.isSandboxedLocked(), b.writableRootsLocked(), effectiveModel, effectiveEffort,
		)
		if ok {
			if approval != "" {
				params.ApprovalPolicy = approval
			}
			if sandboxPolicy != nil {
				params.SandboxPolicy = sandboxPolicy
			}
			if collab != nil {
				params.CollaborationMode = collab
			}
			sentMode = b.modeOverride
		}
	}
	return sentModel, sentEffort, sentMode, sentTier
}

func (b *Bridge) clearSentOverridesLocked(sentModel, sentEffort, sentMode, sentTier string) {
	if sentTier != "" && b.serviceTierOverride == sentTier {
		b.serviceTierDirty = false
	}
	if sentModel != "" && b.modelOverride == sentModel {
		b.modelDirty = false
	}
	if sentEffort != "" && b.effortOverride == sentEffort {
		b.effortDirty = false
	}
	if sentMode != "" && b.modeOverride == sentMode {
		b.modeDirty = false
	}
}

// configure applies session/thread-scoped model, reasoning effort, and
// permission/collaboration mode changes via `thread/settings/update`, falling
// back to `thread/resume` or deferred `turn/start` overrides on older Codex
// versions or unmaterialized threads. Global Codex config is never modified.
func (b *Bridge) Configure(ctx context.Context, s *session.Session, mode, model, effort string) error {
	if mode == "" && model == "" && effort == "" {
		return nil
	}
	if ctx == nil {
		ctx = b.ctx
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()

	if err := b.waitAbort(tctx); err != nil {
		return err
	}

	b.mu.Lock()
	client := b.client
	epoch := b.epoch
	tid := b.tid
	turnActive := b.turnActive
	closed := b.closed
	sandboxed := b.isSandboxedLocked()
	writableRoots := b.writableRootsLocked()
	settingsUnsupported := b.settingsUpdateUnsupported
	curModel := b.model
	curEffort := b.effort
	catalog := slices.Clone(b.modelCatalog)
	entries := slices.Clone(b.modelEntries)
	serverEnv := b.serverEnvLocked()
	b.mu.Unlock()

	if closed || client == nil {
		return errors.New("codex app-server: disconnected")
	}

	// Validate permission mode against allowed modes for this session.
	if mode != "" && !slices.Contains(codexAllowedModes(sandboxed), mode) {
		return fmt.Errorf("codex does not support mode %q", mode)
	}

	// Validate model against catalog, refreshing live from model/list if needed.
	var matchedModel agent.ModelInfo
	var hasMatchedModel bool
	if model != "" {
		matchedModel, hasMatchedModel = findCodexCatalogModel(catalog, model)
		if !hasMatchedModel {
			if freshEntries, freshModels, _, _ := FetchModelCatalog(tctx, client, serverEnv); len(freshModels) > 0 {
				entries, catalog = freshEntries, freshModels
				b.mu.Lock()
				if !b.closed && b.epoch == epoch {
					b.modelEntries = slices.Clone(freshEntries)
					b.modelCatalog = slices.Clone(freshModels)
				}
				b.mu.Unlock()
				b.publishControls(s)
				matchedModel, hasMatchedModel = findCodexCatalogModel(catalog, model)
			}
		}
		if hasMatchedModel {
			model = matchedModel.ID
		} else if len(catalog) > 0 {
			return fmt.Errorf("codex does not offer model %q", model)
		}
	}

	// Determine effective model and validate/clamp effort.
	effectiveModel := cmp.Or(model, curModel)
	if effectiveModel == "" && s != nil {
		effectiveModel = s.Reported().GetModel()
	}
	if effort != "" {
		if targetInfo, ok := findCodexCatalogModel(catalog, effectiveModel); ok && len(targetInfo.Efforts) > 0 {
			canonical, supported := matchEffortInList(targetInfo.Efforts, effort)
			if !supported {
				return fmt.Errorf("codex model %q does not support effort %q", targetInfo.ID, effort)
			}
			effort = canonical
		} else if offered := codexCatalogEfforts(catalog); len(offered) > 0 {
			canonical, supported := matchEffortInList(offered, effort)
			if !supported {
				return fmt.Errorf("codex does not support effort %q", effort)
			}
			effort = canonical
		} else if canonical, supported := matchEffortInList(codexEffortOrder, effort); supported {
			effort = canonical
		} else {
			return fmt.Errorf("codex does not support effort %q", effort)
		}
	} else if model != "" && hasMatchedModel && len(matchedModel.Efforts) > 0 {
		// When switching models, ensure the active effort stays valid for the
		// newly chosen model; if unsupported, clamp to the model's default.
		if curEffort != "" {
			if _, supported := matchEffortInList(matchedModel.Efforts, curEffort); !supported {
				effort = codexDefaultEffortForModel(entries, matchedModel)
			}
		}
	}

	effectiveEffort := cmp.Or(effort, curEffort)
	if effectiveEffort == "" && s != nil {
		effectiveEffort = s.Reported().GetEffort()
	}

	// Best-effort resolve active thread ID if not yet recorded.
	if tid == "" {
		if resolved, err := b.resolveThreadID(tctx, client); err == nil {
			tid = resolved
		}
	}

	// Plan/mode transitions need a concrete model ID for CollaborationMode.Settings.Model.
	if mode != "" && effectiveModel == "" {
		if tid != "" {
			if readRes, err := client.ThreadRead(tctx, tid, false); err == nil && readRes.Thread.Model != "" {
				effectiveModel = readRes.Thread.Model
			}
		}
		if effectiveModel == "" {
			for _, e := range entries {
				if e.IsDefault {
					effectiveModel = cmp.Or(e.ID, e.Model)
					break
				}
			}
		}
		if effectiveModel == "" && len(catalog) > 0 {
			effectiveModel = catalog[0].ID
		}
	}

	var (
		approval      string
		sandboxStr    string
		sandboxPolicy *appserver.SandboxPolicy
		collab        *appserver.CollaborationMode
	)
	if mode != "" {
		var ok bool
		approval, sandboxStr, sandboxPolicy, collab, ok = codexModeToSettings(
			mode, sandboxed, writableRoots, effectiveModel, effectiveEffort,
		)
		if !ok {
			return fmt.Errorf("codex does not support mode %q", mode)
		}
	}

	dirty := true
	usedSettingsUpdate := false
	if tid != "" && !settingsUnsupported {
		params := appserver.ThreadSettingsUpdateParams{ThreadID: tid}
		if model != "" {
			params.Model = new(model)
		}
		if effort != "" {
			params.Effort = new(effort)
		}
		if approval != "" {
			params.ApprovalPolicy = new(approval)
		}
		if sandboxPolicy != nil {
			params.SandboxPolicy = sandboxPolicy
		}
		if collab != nil {
			params.CollaborationMode = collab
		}
		err := client.ThreadSettingsUpdate(tctx, params)
		switch {
		case err == nil:
			dirty = false
			usedSettingsUpdate = true
		case appserver.IsMethodNotFound(err):
			b.mu.Lock()
			if b.epoch == epoch {
				b.settingsUpdateUnsupported = true
			}
			b.mu.Unlock()
			settingsUnsupported = true
		case appserver.IsInvalidRequest(err):
			dirty = true
		default:
			return err
		}
	}

	// Legacy fallback for older app-server builds without thread/settings/update.
	if !usedSettingsUpdate && settingsUnsupported && tid != "" && !turnActive {
		needsPlanCollab := mode == "plan"
		if !needsPlanCollab && (model != "" || effort != "" || approval != "" || sandboxStr != "") {
			resumeParams := appserver.ThreadResumeParams{
				ThreadID:       tid,
				ExcludeTurns:   true,
				Model:          model,
				ApprovalPolicy: approval,
				Sandbox:        sandboxStr,
			}
			if effort != "" {
				resumeParams.Config = map[string]any{"model_reasoning_effort": effort}
			}
			_, err := ResumeThread(tctx, client, resumeParams)
			switch {
			case err == nil:
				dirty = false
			case appserver.IsInvalidRequest(err):
				dirty = true
			default:
				return err
			}
		}
	}

	b.mu.Lock()
	if b.closed || b.epoch != epoch {
		b.mu.Unlock()
		return errors.New("codex app-server: disconnected")
	}
	if !dirty && tid != "" && b.tid != tid {
		// Active thread switched while the RPC was in flight: keep overrides
		// dirty so they still apply on the newly active thread's next turn.
		dirty = true
	}
	if model != "" {
		b.model = model
		b.modelOverride = model
		b.modelDirty = dirty
	}
	if effort != "" {
		b.effort = effort
		b.effortOverride = effort
		b.effortDirty = dirty
	}
	if mode != "" {
		b.permissionMode = mode
		b.modeOverride = mode
		b.modeDirty = dirty
		if mode == "plan" {
			b.collabMode = "plan"
		} else {
			b.collabMode = "default"
			if approval != "" {
				b.approvalPolicy = approval
			}
			if sandboxStr != "" {
				b.sandboxMode = sandboxStr
			}
		}
	}
	b.mu.Unlock()

	b.persistOverrides()

	if s != nil {
		u := &protocol.Usage{}
		if model != "" {
			u.Model = model
		}
		if effort != "" {
			u.Effort = effort
		}
		if mode != "" {
			u.PermissionMode = mode
		}
		if !u.IsZero() {
			s.Report(u)
		}
	}
	return nil
}

// flushPendingSettings proactively pushes any settings configured before the
// TUI created its initial thread as soon as `thread/started` binds b.tid.
func (b *Bridge) flushPendingSettings(s *session.Session, epoch uint64) {
	b.mu.Lock()
	if b.closed || b.epoch != epoch || b.client == nil || b.tid == "" || b.settingsUpdateUnsupported {
		b.mu.Unlock()
		return
	}
	if !b.modelDirty && !b.effortDirty && !b.modeDirty {
		b.mu.Unlock()
		return
	}
	client := b.client
	tid := b.tid
	model := ""
	if b.modelDirty {
		model = b.modelOverride
	}
	effort := ""
	if b.effortDirty {
		effort = b.effortOverride
	}
	mode := ""
	if b.modeDirty {
		mode = b.modeOverride
	}
	effectiveModel := cmp.Or(b.modelOverride, b.model)
	effectiveEffort := cmp.Or(b.effortOverride, b.effort)
	sandboxed := b.isSandboxedLocked()
	writableRoots := b.writableRootsLocked()
	b.mu.Unlock()

	params := appserver.ThreadSettingsUpdateParams{ThreadID: tid}
	if model != "" {
		params.Model = new(model)
	}
	if effort != "" {
		params.Effort = new(effort)
	}
	if mode != "" {
		approval, _, sandboxPolicy, collab, ok := codexModeToSettings(
			mode, sandboxed, writableRoots, effectiveModel, effectiveEffort,
		)
		if ok {
			if approval != "" {
				params.ApprovalPolicy = new(approval)
			}
			if sandboxPolicy != nil {
				params.SandboxPolicy = sandboxPolicy
			}
			if collab != nil {
				params.CollaborationMode = collab
			}
		}
	}

	tctx, cancel := context.WithTimeout(b.ctx, codexRPCTimeout)
	defer cancel()
	err := client.ThreadSettingsUpdate(tctx, params)
	if err != nil {
		if appserver.IsMethodNotFound(err) {
			b.mu.Lock()
			if b.epoch == epoch {
				b.settingsUpdateUnsupported = true
			}
			b.mu.Unlock()
		}
		return
	}
	b.mu.Lock()
	if !b.closed && b.epoch == epoch && b.tid == tid {
		b.clearSentOverridesLocked(model, effort, mode, "")
	}
	b.mu.Unlock()
	b.persistOverrides()
	_ = s
}
