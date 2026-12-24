package daemon

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A side question an agent's mod answers is answered off the terminal: the
// mod forks the session's own conversation for a reply that calls no tool
// and leaves the conversation as it was (Claude Code's $.model.fork, what
// its /btw does). Nothing is pasted into the prompt and no overlay is read
// off the screen, so it is asked whatever the terminal shows.

// sideForkPrompt is the one user message a fork of the conversation
// answers question with. It tells the model the question is none of the
// work in hand: a fork taken while a turn runs ends on that turn's last
// step, and a model left to itself carries the work on, with tool calls a
// fork cannot make, and so says nothing.
func sideForkPrompt(history []*protocol.SideChatTurn, question string) string {
	var b strings.Builder
	b.WriteString("<side-question>\n")
	b.WriteString("The user asks this on the side, while the work above goes on. It is no part of that work: do not carry the work on, and call no tool. No tool runs here, and a reply that calls one is lost. Answer the question itself, once, in plain text, from what this conversation already holds; where it does not hold the answer, say so in a line. Answer straight away, without thinking it over at length. The answer is shown to the user beside the conversation and is not added to it.\n")
	if len(history) > 0 {
		b.WriteString("\nAsked and answered on the side before this, oldest first:\n")
		for _, turn := range history {
			if q := strings.TrimSpace(turn.GetQuestion()); q != "" {
				fmt.Fprintf(&b, "\nQuestion: %s\n", q)
			}
			if a := strings.TrimSpace(turn.GetAnswer()); a != "" {
				fmt.Fprintf(&b, "Answer: %s\n", a)
			}
		}
	}
	fmt.Fprintf(&b, "\nQuestion: %s\n", strings.TrimSpace(question))
	b.WriteString("</side-question>")
	return b.String()
}

// askSideQuestionFork asks session's mod, when one polls for side
// questions; ok false says it was not answered this way and is to be asked
// another.
func (d *Daemon) askSideQuestionFork(ctx context.Context, session string, history []*protocol.SideChatTurn, question string) (answer string, ok bool, err error) {
	if !d.mods.connected(session) {
		return "", false, nil
	}
	reply, err := d.mods.ask(ctx, session, modRequest{Kind: modFork, Prompt: sideForkPrompt(history, question)})
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if text := strings.TrimSpace(reply.Text); err == nil && text != "" {
		return text, true, nil
	}
	// A fork has no reply before the conversation's first turn has ended.
	d.log.Debug("side question: the mod's fork did not answer", "session", session, "err", err, "reason", cmp.Or(reply.Reason, "empty-reply"))
	return "", false, nil
}
