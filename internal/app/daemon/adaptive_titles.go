package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// adaptiveTitleTimeout covers starting an agent's CLI for one answer.
const adaptiveTitleTimeout = 30 * time.Second

// adaptSessionTitle moves s's automatic name to the topic of rawPrompt, in the
// background. The session keeps the name it shows until a title is written,
// and only the newest prompt's title is taken.
func (d *Daemon) adaptSessionTitle(ctx context.Context, s *session.Session, rawPrompt string) {
	if ctx != nil && (peerOf(ctx) != "" || hopsOf(ctx) > 0 || isRoutineSession(ctx)) {
		return
	}
	id := s.ID()
	if !isRawUserPrompt(rawPrompt) || !promptCarriesTopic(rawPrompt) || d.sessionHasCustomUserName(id) {
		return
	}
	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ticket := d.titleTickets.Add(1)
	d.titleLatest.Store(id, ticket)
	go func() {
		defer d.titleLatest.CompareAndDelete(id, ticket)
		genCtx, cancel := context.WithTimeout(baseCtx, adaptiveTitleTimeout)
		defer cancel()
		sem := d.textGenSemaphore()
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-genCtx.Done():
			return
		}
		newest := func() bool {
			latest, _ := d.titleLatest.Load(id)
			return latest == ticket
		}
		if !newest() || !d.adaptiveTitles() {
			return
		}
		title, err := d.adaptiveTitle(genCtx, s, d.autoSessionName(id), textgen.ClipUTF8(rawPrompt, textgen.MaxPromptClipBytes))
		if err != nil {
			if d.log != nil {
				d.log.Info("adaptive title skipped", "session", id, "err", err)
			}
			return
		}
		if newest() {
			d.setAutoSessionNameIfAllowed(id, textgen.ClipUTF8(title, maxSessionName), d.autoSessionName(id))
		}
	}()
}

// adaptiveTitle writes the title for prompt in a session named current, with
// the configured text_model or else Claude Code and its login.
func (d *Daemon) adaptiveTitle(ctx context.Context, s *session.Session, current, prompt string) (string, error) {
	var modelErr error
	if cfg, ok := d.activeTextModel(); ok && cfg.Tasks.SessionTitleEnabled() {
		title, err := d.textGenClient().RefreshSessionTitle(ctx, cfg, current, prompt)
		if err == nil {
			return title, nil
		}
		modelErr = err
	}
	// Claude Code is the one agent that answers with every tool off, so it
	// writes the titles of other agents' sessions too.
	req := &protocol.RunAgentPrompt{
		Agent:           "claude",
		Model:           "haiku",
		Project:         s.Info().GetProject(),
		Prompt:          textgen.RefreshTitlePrompt(current, prompt),
		ParentSessionId: s.ID(),
	}
	res, err := d.runAgentPromptWith(ctx, req, oneShotOptions{stripYolo: true, noTools: true, skipTemplateGate: true})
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
		thank thanks that the then this try wait yeah yep yes you`) {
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
