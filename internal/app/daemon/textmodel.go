package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	textModelMaxConcurrency   = 4
	textModelTestTimeout      = 20 * time.Second
	branchBreakerThreshold    = 3
	branchBreakerCooldown     = 60 * time.Second
	projectTaskPromptSentinel = "[Mako project task"
)

type routineSessionKey struct{}

func withRoutineSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, routineSessionKey{}, true)
}

func isRoutineSession(ctx context.Context) bool {
	v, _ := ctx.Value(routineSessionKey{}).(bool)
	return v
}

func (d *Daemon) textGenClient() *textgen.Client {
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	if d.textGen == nil {
		d.textGen = textgen.NewClient(d.providerVaultLocked())
	}
	return d.textGen
}

func (d *Daemon) textGenSemaphore() chan struct{} {
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	if d.textGenSem == nil {
		d.textGenSem = make(chan struct{}, textModelMaxConcurrency)
	}
	return d.textGenSem
}

func (d *Daemon) branchSlugBreaker() *textgen.CircuitBreaker {
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	if d.branchBreaker == nil {
		d.branchBreaker = textgen.NewCircuitBreaker(branchBreakerThreshold, branchBreakerCooldown)
	}
	return d.branchBreaker
}

func (d *Daemon) resetBranchBreaker() {
	d.decisionsMu.Lock()
	cb := d.branchBreaker
	d.decisionsMu.Unlock()
	if cb != nil {
		cb.Reset()
	}
}

func (d *Daemon) activeTextModel() (config.TextModel, bool) {
	cfg := d.textModelConfig()
	if textgen.IsEmpty(cfg) {
		return config.TextModel{}, false
	}
	if err := textgen.ValidateConfig(cfg); err != nil {
		d.warnInvalidTextModelOnce(cfg, err)
		return config.TextModel{}, false
	}
	return cfg, true
}

func (d *Daemon) warnInvalidTextModelOnce(cfg config.TextModel, err error) {
	key := fmt.Sprintf("%s|%s|%s|%s|%s", cfg.Provider, textgen.RedactBaseURL(cfg.BaseURL), cfg.Model, cfg.APIKeyEnv, err.Error())
	d.decisionsMu.Lock()
	already := d.textModelWarnKey == key
	if !already {
		d.textModelWarnKey = key
	}
	d.decisionsMu.Unlock()
	if !already && d.log != nil {
		d.log.Warn("invalid text_model configuration; treating as unconfigured", "err", err)
	}
}

// preserveAPIKeyEnv preserves a config-only api_key_env across SetTextModel
// and TestTextModel only when the canonical (provider, scheme, host, port)
// origin matches prev, so testing or saving a different custom endpoint never
// sends a saved env key to another host.
func preserveAPIKeyEnv(prev, next config.TextModel) string {
	envName := strings.TrimSpace(prev.APIKeyEnv)
	if envName == "" {
		return ""
	}
	if textgen.SameOrigin(prev, next) {
		return envName
	}
	return ""
}

func (d *Daemon) textModelStatus() *protocol.TextModelStatus {
	cfg := d.textModelConfig()
	out := &protocol.TextModelStatus{
		Provider:  strings.TrimSpace(cfg.Provider),
		BaseUrl:   textgen.RedactBaseURL(cfg.BaseURL),
		Model:     strings.TrimSpace(cfg.Model),
		ApiKeyEnv: strings.TrimSpace(cfg.APIKeyEnv),
		Tasks: &protocol.TextModelTasks{
			SessionTitle:  cfg.Tasks.SessionTitleEnabled(),
			BranchName:    cfg.Tasks.BranchNameEnabled(),
			CommitMessage: cfg.Tasks.CommitMessageEnabled(),
			PrDescription: cfg.Tasks.PRDescriptionEnabled(),
		},
	}
	if textgen.IsEmpty(cfg) {
		return out
	}
	if err := textgen.ValidateConfig(cfg); err != nil {
		out.Warning = err.Error()
		return out
	}
	out.Provider = textgen.NormalizeProvider(cfg.Provider)
	out.Configured = true
	key, src, err := textgen.ResolveKey(cfg, d.providerVault())
	out.KeySource = src
	if err != nil {
		out.Warning = err.Error()
		out.HasApiKey = false
		return out
	}
	out.HasApiKey = key != ""
	return out
}

func (d *Daemon) handleGetTextModel(_ context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	return stream.Send(protocol.TypeTextModelStatus, env.GetId(), d.textModelStatus())
}

func (d *Daemon) handleSetTextModel(_ context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	req, err := protocol.Body[*protocol.SetTextModel](env)
	if err != nil {
		return err
	}

	d.textModelSetMu.Lock()
	defer d.textModelSetMu.Unlock()

	vault := d.providerVault()
	prev := d.textModelConfig()

	var oldCustomSlot string
	if textgen.NormalizeProvider(prev.Provider) == textgen.ProviderOpenAICompatible {
		if slot, serr := providervault.CustomSlot(prev.BaseURL); serr == nil {
			oldCustomSlot = slot
		}
	}

	if req.GetClear() {
		// Save config first; only delete the old custom slot after config save succeeds.
		if err := d.setTextModelConfig(config.TextModel{}); err != nil {
			return err
		}
		if oldCustomSlot != "" {
			if delErr := vault.Delete(oldCustomSlot); delErr != nil {
				return fmt.Errorf("cleared text model config, but failed to remove stored API key: %w", delErr)
			}
		}
		return stream.Send(protocol.TypeTextModelStatus, env.GetId(), d.textModelStatus())
	}

	prov := textgen.NormalizeProvider(req.GetProvider())
	next := config.TextModel{
		Provider: prov,
		BaseURL:  strings.TrimSpace(req.GetBaseUrl()),
		Model:    strings.TrimSpace(req.GetModel()),
	}
	next.APIKeyEnv = preserveAPIKeyEnv(prev, next)
	if t := req.GetTasks(); t != nil {
		st, bn, cm, pr := t.GetSessionTitle(), t.GetBranchName(), t.GetCommitMessage(), t.GetPrDescription()
		next.Tasks = config.TextModelTasks{
			SessionTitle:  &st,
			BranchName:    &bn,
			CommitMessage: &cm,
			PRDescription: &pr,
		}
	}
	if err := textgen.ValidateConfig(next); err != nil {
		return err
	}

	newSlot, _ := textgen.VaultSlot(next)
	// Write/clear the target slot before saving config, capturing prior state so
	// we can roll back the vault mutation cleanly if saving config.json fails.
	var rollback func()
	if newSlot != "" {
		clearKey := req.GetClearApiKey()
		newKey := strings.TrimSpace(req.GetApiKey())
		if clearKey || newKey != "" {
			priorVal, hadPrior, priorErr := vault.Get(newSlot)
			if priorErr != nil {
				return priorErr
			}
			if clearKey {
				if err := vault.Delete(newSlot); err != nil {
					return err
				}
			} else {
				if err := vault.Set(newSlot, newKey); err != nil {
					return err
				}
			}
			rollback = func() {
				if hadPrior {
					if rerr := vault.Set(newSlot, priorVal); rerr != nil && d.log != nil {
						d.log.Warn("failed to restore previous vault key after config save error", "err", rerr)
					}
					return
				}
				if rerr := vault.Delete(newSlot); rerr != nil && d.log != nil {
					d.log.Warn("failed to roll back new vault key after config save error", "err", rerr)
				}
			}
		}
	}

	if err := d.setTextModelConfig(next); err != nil {
		if rollback != nil {
			rollback()
		}
		return err
	}

	// Delete the previous origin-bound custom slot ONLY after config save succeeds.
	if oldCustomSlot != "" && oldCustomSlot != newSlot {
		if delErr := vault.Delete(oldCustomSlot); delErr != nil {
			return fmt.Errorf("saved text model config, but failed to remove previous endpoint API key: %w", delErr)
		}
	}
	return stream.Send(protocol.TypeTextModelStatus, env.GetId(), d.textModelStatus())
}

func (d *Daemon) handleTestTextModel(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	req, err := protocol.Body[*protocol.TestTextModel](env)
	if err != nil {
		return err
	}
	var cfg config.TextModel
	if strings.TrimSpace(req.GetProvider()) != "" {
		cfg = config.TextModel{
			Provider: textgen.NormalizeProvider(req.GetProvider()),
			BaseURL:  strings.TrimSpace(req.GetBaseUrl()),
			Model:    strings.TrimSpace(req.GetModel()),
		}
		cfg.APIKeyEnv = preserveAPIKeyEnv(d.textModelConfig(), cfg)
	} else {
		cfg = d.textModelConfig()
	}

	res := &protocol.TextModelTestResult{
		Provider: strings.TrimSpace(cfg.Provider),
		Model:    strings.TrimSpace(cfg.Model),
	}
	if err := textgen.ValidateConfig(cfg); err != nil {
		res.Error = err.Error()
		return stream.Send(protocol.TypeTextModelTestResult, env.GetId(), res)
	}
	res.Provider = textgen.NormalizeProvider(cfg.Provider)

	testCtx, cancel := context.WithTimeout(ctx, textModelTestTimeout)
	defer cancel()
	start := time.Now()
	out, genErr := d.textGenClient().Test(testCtx, cfg, req.GetApiKey())
	res.LatencyMs = uint32(time.Since(start).Milliseconds())
	if genErr != nil {
		res.Error = genErr.Error()
		return stream.Send(protocol.TypeTextModelTestResult, env.GetId(), res)
	}
	res.Ok = true
	res.Output = out
	return stream.Send(protocol.TypeTextModelTestResult, env.GetId(), res)
}

func isRawUserPrompt(prompt string) bool {
	p := strings.TrimSpace(prompt)
	return p != "" && !strings.HasPrefix(p, projectTaskPromptSentinel)
}

// maybeGenerateBranchSlug synchronously generates a worktree branch slug hint
// (2.5s budget + circuit breaker) outside lockRepo and outside WorktreeTimeout.
func (d *Daemon) maybeGenerateBranchSlug(ctx context.Context, req *protocol.OpenSession, rawPrompt string) {
	if peerOf(ctx) != "" || hopsOf(ctx) > 0 || isRoutineSession(ctx) {
		return
	}
	if req.GetAgent() == agentspec.ShellName {
		return
	}
	w := req.GetWorktree()
	if w == nil || w.GetPath() != "" || w.GetBranch() != "" || w.GetSuggest() != "" {
		return
	}
	if !isRawUserPrompt(rawPrompt) {
		return
	}
	cfg, ok := d.activeTextModel()
	if !ok || !cfg.Tasks.BranchNameEnabled() {
		return
	}
	cb := d.branchSlugBreaker()
	if !cb.Allow() {
		return
	}
	genCtx, cancel := context.WithTimeout(ctx, textgen.TimeoutBranchName)
	defer cancel()
	slug, err := d.textGenClient().GenerateBranchSlug(genCtx, cfg, rawPrompt)
	if err != nil {
		cb.RecordFailure()
		if d.log != nil {
			d.log.Debug("text_model branch slug fallback", "err", err)
		}
		return
	}
	cb.RecordSuccess()
	w.Suggest = slug
}

// needsSessionAutoTitle reports whether session id still exists and has neither
// a user-assigned Name nor an existing AutoTitle.
func (d *Daemon) needsSessionAutoTitle(id string) bool {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	if !ok && !live {
		return false
	}
	if ok && (entry.Info.GetName() != "" || entry.Info.GetAutoTitle() != "") {
		return false
	}
	if live && (s.Info().GetName() != "" || s.AutoTitle() != "") {
		return false
	}
	return true
}

// maybeGenerateSessionTitle launches asynchronous auto-title generation off
// the session-open critical path on d.ctx with bounded try-acquire admission,
// pre-clipped prompts, admission-time deadlines, and pre-dispatch config/state
// re-verification so disabling or switching endpoints never uploads stale data.
func (d *Daemon) maybeGenerateSessionTitle(ctx context.Context, s *session.Session, explicitName, rawPrompt string) {
	if peerOf(ctx) != "" || hopsOf(ctx) > 0 || isRoutineSession(ctx) {
		return
	}
	if strings.TrimSpace(explicitName) != "" || s == nil || s.Agent() == agentspec.ShellName {
		return
	}
	if !isRawUserPrompt(rawPrompt) {
		return
	}
	cfg, ok := d.activeTextModel()
	if !ok || !cfg.Tasks.SessionTitleEnabled() {
		return
	}
	clippedPrompt := textgen.ClipUTF8(rawPrompt, textgen.MaxPromptClipBytes)
	if clippedPrompt == "" {
		return
	}
	sem := d.textGenSemaphore()
	select {
	case sem <- struct{}{}:
	default:
		// Drop rather than spawning unbounded goroutines during bursts.
		return
	}
	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	deadline := time.Now().Add(textgen.TimeoutSessionTitle)
	sessionID := s.ID()
	go func() {
		defer func() { <-sem }()
		if baseCtx.Err() != nil {
			return
		}
		// Re-verify active text_model config and session state immediately
		// before dispatching so opt-out or endpoint changes take effect cleanly.
		curCfg, ok := d.activeTextModel()
		if !ok || !curCfg.Tasks.SessionTitleEnabled() {
			return
		}
		if !d.needsSessionAutoTitle(sessionID) {
			return
		}
		genCtx, cancel := context.WithDeadline(baseCtx, deadline)
		defer cancel()
		if genCtx.Err() != nil {
			return
		}
		title, err := d.textGenClient().GenerateSessionTitle(genCtx, curCfg, clippedPrompt)
		if err != nil {
			if d.log != nil {
				d.log.Debug("text_model session title skipped", "session", sessionID, "err", err)
			}
			return
		}
		d.setSessionAutoTitleIfEmpty(sessionID, title)
	}()
}

// setSessionAutoTitle sets a session's auto_title unconditionally (used when
// an ACP agent reports a title via SessionInfoUpdate, which supersedes any
// prior LLM-generated auto_title).
func (d *Daemon) setSessionAutoTitle(id, title string) {
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return
	}
	d.sessionMu.Lock()
	changed := d.setSessionAutoTitleLocked(id, title)
	d.sessionMu.Unlock()
	if changed {
		d.changes.fire(true, false)
		d.pokeStatus()
	}
}

// setSessionAutoTitleLocked is setSessionAutoTitle for a caller holding
// sessionMu, which fires no change: it reports whether there was one.
func (d *Daemon) setSessionAutoTitleLocked(id, title string) bool {
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	changed := false
	if live && s.AutoTitle() != title {
		s.SetAutoTitle(title)
		changed = true
	}
	if ok && entry.Info.GetAutoTitle() != title {
		entry.Info = proto.CloneOf(entry.Info)
		entry.Info.AutoTitle = title
		d.journalSessionLocked(id, entry)
		changed = true
	}
	return changed
}

// setAgentAutoTitle is setSessionAutoTitle of a title b's agent gave its
// session. Given as the session's start is under way, the title is the
// start's alone: its live session's, kept for its commit to save over the
// one saved (acpBridge.startTitle, commitStartLocked), and gone with a
// start that fails, which leaves the session as it was, titled as it was.
func (d *Daemon) setAgentAutoTitle(b *acpBridge, title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		return
	}
	d.sessionMu.Lock()
	var changed bool
	if d.saved[b.sessionID].StartID == "" {
		changed = d.setSessionAutoTitleLocked(b.sessionID, title)
	} else {
		b.startTitle = title
		if s := b.session(); s != nil && s.AutoTitle() != title {
			s.SetAutoTitle(title)
			changed = true
		}
	}
	d.sessionMu.Unlock()
	if changed {
		d.changes.fire(true, false)
		d.pokeStatus()
	}
}

// setSessionAutoTitleIfEmpty atomically sets a session's auto_title under
// sessionMu only if the session still exists and has neither a user-assigned
// Name nor an existing AutoTitle (e.g. from ACP SessionInfoUpdate).
func (d *Daemon) setSessionAutoTitleIfEmpty(id, title string) bool {
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return false
	}
	d.sessionMu.Lock()
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	if !ok && !live {
		d.sessionMu.Unlock()
		return false
	}
	if ok && (entry.Info.GetName() != "" || entry.Info.GetAutoTitle() != "") {
		d.sessionMu.Unlock()
		return false
	}
	if live && (s.Info().GetName() != "" || s.AutoTitle() != "") {
		d.sessionMu.Unlock()
		return false
	}
	if live {
		if !s.SetAutoTitleIfEmpty(title) {
			d.sessionMu.Unlock()
			return false
		}
	}
	if ok {
		entry.Info = proto.CloneOf(entry.Info)
		entry.Info.AutoTitle = title
		d.journalSessionLocked(id, entry)
	}
	d.sessionMu.Unlock()
	d.changes.fire(true, false)
	d.pokeStatus()
	return true
}
