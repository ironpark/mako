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
	key := fmt.Sprintf("%s|%s|%s|%s|%s", cfg.Provider, cfg.BaseURL, cfg.Model, cfg.APIKeyEnv, err.Error())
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

func (d *Daemon) textModelStatus() *protocol.TextModelStatus {
	cfg := d.textModelConfig()
	out := &protocol.TextModelStatus{
		Provider:  strings.TrimSpace(cfg.Provider),
		BaseUrl:   strings.TrimSpace(cfg.BaseURL),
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
	vault := d.providerVault()
	prev := d.textModelConfig()

	if req.GetClear() {
		if textgen.NormalizeProvider(prev.Provider) == textgen.ProviderOpenAICompatible {
			if oldSlot, serr := providervault.CustomSlot(prev.BaseURL); serr == nil {
				_ = vault.Delete(oldSlot)
			}
		}
		if err := d.setTextModelConfig(config.TextModel{}); err != nil {
			return err
		}
		return stream.Send(protocol.TypeTextModelStatus, env.GetId(), d.textModelStatus())
	}

	prov := textgen.NormalizeProvider(req.GetProvider())
	next := config.TextModel{
		Provider: prov,
		BaseURL:  strings.TrimSpace(req.GetBaseUrl()),
		Model:    strings.TrimSpace(req.GetModel()),
	}
	// Preserve config-only api_key_env only when provider (and custom origin) stays the same.
	if prev.APIKeyEnv != "" && textgen.NormalizeProvider(prev.Provider) == prov {
		sameOrigin := true
		if prov == textgen.ProviderOpenAICompatible {
			s1, e1 := providervault.CustomSlot(prev.BaseURL)
			s2, e2 := providervault.CustomSlot(next.BaseURL)
			sameOrigin = e1 == nil && e2 == nil && s1 == s2
		}
		if sameOrigin {
			next.APIKeyEnv = prev.APIKeyEnv
		}
	}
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

	// Clear old origin-bound custom slot if the origin changed or provider moved away.
	if textgen.NormalizeProvider(prev.Provider) == textgen.ProviderOpenAICompatible {
		if oldSlot, err := providervault.CustomSlot(prev.BaseURL); err == nil {
			newSlot := ""
			if next.Provider == textgen.ProviderOpenAICompatible {
				newSlot, _ = providervault.CustomSlot(next.BaseURL)
			}
			if oldSlot != newSlot {
				_ = vault.Delete(oldSlot)
			}
		}
	}

	if slot, err := textgen.VaultSlot(next); err == nil && slot != "" {
		if req.GetClearApiKey() {
			if err := vault.Delete(slot); err != nil {
				return err
			}
		} else if key := strings.TrimSpace(req.GetApiKey()); key != "" {
			if err := vault.Set(slot, key); err != nil {
				return err
			}
		}
	}

	if err := d.setTextModelConfig(next); err != nil {
		return err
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
		if prev := d.textModelConfig(); prev.APIKeyEnv != "" && textgen.NormalizeProvider(prev.Provider) == cfg.Provider {
			cfg.APIKeyEnv = prev.APIKeyEnv
		}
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

// maybeGenerateSessionTitle launches asynchronous auto-title generation off
// the session-open critical path on d.ctx with a bounded concurrency semaphore.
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
	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	sessionID := s.ID()
	sem := d.textGenSemaphore()
	go func() {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-baseCtx.Done():
			return
		}
		genCtx, cancel := context.WithTimeout(baseCtx, textgen.TimeoutSessionTitle)
		defer cancel()
		title, err := d.textGenClient().GenerateSessionTitle(genCtx, cfg, rawPrompt)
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
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	if !ok && !live {
		d.sessionMu.Unlock()
		return
	}
	changed := false
	if live && s.AutoTitle() != title {
		s.SetAutoTitle(title)
		changed = true
	}
	if ok && entry.Info.GetAutoTitle() != title {
		entry.Info = proto.CloneOf(entry.Info)
		entry.Info.AutoTitle = title
		d.saved[id] = entry
		_ = d.saveSessionsLocked()
		changed = true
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
		d.saved[id] = entry
		_ = d.saveSessionsLocked()
	}
	d.sessionMu.Unlock()
	d.changes.fire(true, false)
	d.pokeStatus()
	return true
}
