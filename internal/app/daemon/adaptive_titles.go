package daemon

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// adaptiveTitleTimeout covers starting an agent's CLI for one answer.
const adaptiveTitleTimeout = 30 * time.Second

type adaptiveTitleJob struct {
	ticket uint64
	cancel context.CancelFunc
}

// adaptSessionTitle moves s's automatic name to the topic of rawPrompt, in the
// background. An unnamed session immediately gets a deterministic CleanTitle
// fallback so it is never left blank when offline; subsequent prompts keep the
// current name until the newest prompt's title is written, cancelling any
// superseded in-flight refresh.
func (d *Daemon) adaptSessionTitle(ctx context.Context, s *session.Session, rawPrompt string) {
	if ctx != nil && (peerOf(ctx) != "" || hopsOf(ctx) > 0 || isRoutineSession(ctx)) {
		return
	}
	id := s.ID()
	if !isRawUserPrompt(rawPrompt) || !promptCarriesTopic(rawPrompt) || d.sessionHasCustomUserName(id) {
		return
	}
	clipped := textgen.ClipUTF8(rawPrompt, textgen.MaxPromptClipBytes)
	if clipped == "" {
		return
	}

	// Capture the current auto-assigned name once for both the prompt context
	// and the final compare-and-swap so concurrent renames (such as the
	// rename_session MCP tool) are never overwritten.
	promptCurrent := d.autoSessionName(id)
	expectedPrev := promptCurrent
	if expectedPrev == "" {
		if fallback := textgen.ClipUTF8(protocol.CleanTitle(rawPrompt), maxSessionName); fallback != "" {
			if d.setAutoSessionNameIfAllowed(id, fallback, "") {
				expectedPrev = fallback
			} else if d.sessionHasCustomUserName(id) {
				return
			} else {
				// Another path named the session concurrently; re-read.
				promptCurrent = d.autoSessionName(id)
				expectedPrev = promptCurrent
			}
		}
	}

	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	genCtx, cancel := context.WithTimeout(baseCtx, adaptiveTitleTimeout)

	d.titleMu.Lock()
	if d.titleJobs == nil {
		d.titleJobs = make(map[string]adaptiveTitleJob)
	}
	if prev, ok := d.titleJobs[id]; ok && prev.cancel != nil {
		prev.cancel()
	}
	d.titleTickets++
	ticket := d.titleTickets
	d.titleJobs[id] = adaptiveTitleJob{ticket: ticket, cancel: cancel}
	d.titleMu.Unlock()

	newest := func() bool {
		d.titleMu.Lock()
		cur, ok := d.titleJobs[id]
		d.titleMu.Unlock()
		return ok && cur.ticket == ticket
	}

	go func() {
		defer func() {
			cancel()
			d.titleMu.Lock()
			if cur, ok := d.titleJobs[id]; ok && cur.ticket == ticket {
				delete(d.titleJobs, id)
			}
			d.titleMu.Unlock()
		}()
		sem := d.textGenSemaphore()
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-genCtx.Done():
			return
		}
		if !newest() || !d.adaptiveTitles() || d.sessionHasCustomUserName(id) {
			return
		}
		title, err := d.adaptiveTitle(genCtx, s, promptCurrent, clipped)
		if err != nil {
			if d.log != nil && !errors.Is(err, context.Canceled) {
				d.log.Info("adaptive title skipped", "session", id, "err", err)
			}
			return
		}
		if newest() {
			if len(title) > maxSessionName {
				title = protocol.CleanTitle(title)
			}
			d.setAutoSessionNameIfAllowed(id, textgen.ClipUTF8(title, maxSessionName), expectedPrev)
		}
	}()
}

// adaptiveTitle writes the title for prompt in a session named current, with
// the configured text_model or else an isolated zero-tool one-shot agent
// (Claude Code Haiku on its existing login).
func (d *Daemon) adaptiveTitle(ctx context.Context, s *session.Session, current, prompt string) (string, error) {
	var modelErr error
	if cfg, ok := d.activeTextModel(); ok && cfg.Tasks.SessionTitleEnabled() {
		title, err := d.textGenClient().RefreshSessionTitle(ctx, cfg, current, prompt)
		if err == nil {
			return title, nil
		}
		modelErr = err
	}
	agentName, profile := d.pickSideFallbackAgent(s.Info().GetAgent(), s.Info().GetProfile())
	if agentName == "" {
		if modelErr != nil {
			return "", modelErr
		}
		return "", errors.New("no text_model or zero-tool fallback agent available")
	}
	// Run in an empty temp directory (like side questions) so the CLI never
	// loads project CLAUDE.md, hooks, or repository context for a title call.
	emptyDir, err := os.MkdirTemp("", "mako-title-*")
	if err != nil {
		return "", errors.Join(modelErr, err)
	}
	defer os.RemoveAll(emptyDir)

	model := ""
	if fm, ok := agentreg.As[agent.FastOneShotModel](agentName); ok {
		model = fm.FastOneShotModel()
	}
	parentSandbox, _ := d.storeSessions().Sandbox(s.ID())
	req := &protocol.RunAgentPrompt{
		Agent:           agentName,
		Profile:         profile,
		Model:           model,
		Project:         emptyDir,
		Prompt:          textgen.RefreshTitlePrompt(current, prompt),
		ParentSessionId: s.ID(),
	}
	res, err := d.runAgentPromptWith(ctx, req, oneShotOptions{
		stripYolo:        true,
		noTools:          true,
		skipTemplateGate: true,
		minSandbox:       parentSandbox,
	})
	if err != nil {
		return "", errors.Join(modelErr, err)
	}
	title := textgen.SanitizeSessionTitle(res.GetOutput())
	if title == "" {
		return "", textgen.ErrEmptyOutput
	}
	return title, nil
}

// autoSessionName returns session id's name if it was assigned automatically,
// or "" if it has none or the user chose it.
func (d *Daemon) autoSessionName(id string) string {
	if rec, ok := d.storeSessions().Get(id); ok && rec.Meta.AutoNamed && !rec.Meta.UserNamed {
		return rec.Meta.Name
	}
	return ""
}

// fillerWords are the words of replies that steer the work under way without
// saying what it is.
var fillerWords = func() map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(`a again ahead alright and continue cool do done fine go good great hello
		hey hi it k keep lets nice no nope now ok okay on perfect please proceed retry right stop sure
		thank thanks that the then this try wait yeah yep yes you
		네 예 응 음 ㅇㅇ ㄴㄴ ㄱㄱ 좋아 좋아요 오케이 진행 진행해 진행해줘 계속 계속해 계속해줘
		해줘 해주세요 확인 고마워 고마워요 감사 감사합니다 알겠어 알겠습니다 맞아 맞아요 그래 그래요
		はい うん 了解 続けて 好的 继续`) {
		set[w] = true
	}
	return set
}()

// promptCarriesTopic reports whether prompt says enough about the work to
// title a session by. Adaptive titles skip prompts that do not: a bare slash
// command, or a reply of nothing but filler such as "yes, go ahead".
func promptCarriesTopic(prompt string) bool {
	words := strings.Fields(strings.ToLower(prompt))
	if len(words) > 0 && strings.HasPrefix(words[0], "/") && !strings.Contains(strings.TrimLeft(words[0], "/"), "/") {
		words = words[1:] // a command's arguments may still name a topic
	}
	return slices.ContainsFunc(words, func(w string) bool {
		w = strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) {
				return r
			}
			return -1
		}, w)
		return w != "" && !fillerWords[w]
	})
}
