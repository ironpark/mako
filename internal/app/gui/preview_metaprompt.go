package gui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// metaPromptPreview renders the built-in //meta workflow through the window:
// the // list with the built-ins; the call as Chat sends it to the agent;
// the save_meta_prompt approval in Chat and over the terminal; saved via the
// daemon; then the refreshed // list and Settings ▸ Automation ▸ Meta prompts.
func metaPromptPreview(m *model, p func() *ggui.Probe, sig, call string, do func(func()) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	waitFor := func(what string, cond func() bool) previewStep {
		var since time.Time
		return func() (bool, error) {
			if since.IsZero() {
				since = time.Now()
			}
			if cond() {
				return true, nil
			}
			if time.Since(since) > 2*time.Minute {
				return false, fmt.Errorf("preview: timed out waiting for %s", what)
			}
			return false, nil
		}
	}
	notifyStep := func(name string) previewStep {
		return do(func() { _ = os.WriteFile(filepath.Join(sig, name), nil, 0o644) })
	}
	var id string
	agent := func() bool {
		for _, s := range m.sessions.peekList() {
			if s.GetAgent() != "" && !isShellTarget(s.GetAgent()) && s.GetState() == protocol.StateRunning {
				id = s.GetId()
				return true
			}
		}
		return false
	}
	asks := func() bool { return signal.Peek(m.approvalOfSession(id)).GetKind() == protocol.ToolMetaPrompt }
	draft := func(text string) previewStep {
		return do(func() { m.setComposerDraft(id, text); m.readMetaPrompts(m.chatMetaPrompts(id, m.chatState(id)), true) })
	}
	saved := func() bool {
		dir, _ := config.MetaPromptsDir()
		entries, _ := os.ReadDir(dir)
		return signal.Peek(m.approvalOfSession(id)) == nil && len(entries) > 0
	}
	return []previewStep{
		do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
		waitFor("the daemon", func() bool { return m.sessions.peekConn().OK }),
		waitFor("the agent's session", agent),
		do(func() { m.selectSession(id); m.setChatMode(id, true) }),
		waitFor("the session attached", func() bool { return m.sessions.connOf(id) != nil }),
		draft("//"), frames(30), shot("80-metaprompt-list"),
		draft("//" + spec.MetaName + " " + call), frames(20), shot("81-metaprompt-call"),
		do(func() { m.sendComposer(id) }),
		waitFor("the call sent", func() bool { return strings.TrimSpace(m.composerDraft(id)) == "" }),
		notifyStep("sent"),
		waitFor("the agent's meta prompt", asks), frames(60), shot("82-metaprompt-approval"),
		do(func() { m.setChatMode(id, false) }), frames(20), shot("83-metaprompt-bar"),
		do(func() { m.setChatMode(id, true) }), frames(20),
		do(func() { p().Tap(T("Save meta prompt")) }),
		waitFor("the meta prompt saved", saved), notifyStep("saved"),
		draft("//"), frames(30), shot("84-metaprompt-list-after"),
		draft(""),
		do(func() { signal.Set(m.settings.Page, "settings"); signal.Set(m.settings.Section, "metaprompts") }), frames(30), shot("85-metaprompt-settings"),
		do(func() { p().Tap(Tf("%s meta prompt", spec.MetaName)) }), frames(30), shot("86-metaprompt-builtin"),
		notifyStep("done"),
	}
}
