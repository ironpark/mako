package gui

import (
	"context"
	"errors"
	"strings"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// attachForCloud has node put the files of out, which are on it, where a
// cloud session on a clone of project's repository can read them, and gives
// done out with a note for Claude of how.
func (m *model) attachForCloud(node, project string, out outgoing, done func(outgoing, error)) {
	op := protocol.ForgeOpAttachText
	if signal.Peek(m.Prefs).CloudFiles {
		op = protocol.ForgeOpAttach
	}
	req := &protocol.ForgeRun{NodeId: m.remoteID(node), Root: project, Op: op, Paths: out.files}
	if project == "" {
		done(out, errors.New(T("Pick a project folder first.")))
		return
	}
	fetch(m, gitOpTimeout, func(ctx context.Context, c *client.Client) (*protocol.GitResult, error) {
		return c.ForgeRun(ctx, req)
	}, func(r *protocol.GitResult, err error) {
		if err == nil {
			out.notes = strings.TrimPrefix(out.notes+"\n\n"+r.GetOutput(), "\n\n")
		}
		done(out, err)
	})
}

// withCloudFiles is send, but for a cloud session's files, which are put
// where it can read them first. Until they are no other message goes before
// this one, and when they cannot be, t is put back.
func (m *model) withCloudFiles(id string, state *chatState, t takenFiles, send func(outgoing)) func(outgoing) {
	return func(out outgoing) {
		s, _ := m.session(id)
		if !isCloudTarget(s.GetAgent()) || len(out.files) == 0 {
			send(out)
			return
		}
		state.sendingMarks = true
		state.host.setSendNote(T("Attaching the files…"))
		m.attachForCloud(s.GetNodeId(), s.GetProject(), out, func(out outgoing, err error) {
			state.sendingMarks = false
			if !m.sessions.isCurrentChat(id, state) {
				return
			}
			if err != nil {
				state.putBack(t)
				state.host.setSendNote(Tf("Could not attach the files: %s", nodeErr(err)))
				return
			}
			state.host.setSendNote("")
			send(out)
		})
	}
}
