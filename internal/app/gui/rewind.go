package gui

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	gitops "github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The rewind dialog rewinds a session from right before one of the user's
// messages: its conversation, forked into a new session, its code, from the
// checkpoint the daemon captured as that turn started, or both. A restore's
// safety snapshot is listed with the checkpoints, to undo it with.

// rewindDialogState is the rewind dialog's. The fields that are not states
// are set as it opens, before Open.
type rewindDialogState struct {
	Open *ggui.StateValue[bool]
	// gen counts the openings: a listing answered for an earlier one is
	// not this one's.
	gen           int
	SessionID     string
	Info          *protocol.SessionInfo
	MessageID     string
	UserTurnIndex int
	FullHistory   bool
	PromptText    string
	CanConv       bool
	// Code says whether the session's code can be rewound; CodeNote, when
	// it is in a repository and cannot, why.
	Code     bool
	CodeNote string
	// Turn is the message's, to find its checkpoint by; Texts are the
	// loaded user messages, by their PromptKey, to name checkpoints by.
	Turn  turnPrompt
	Texts map[string]string

	Checkpoints *ggui.StateValue[[]gitops.CheckpointEntry]
	Selected    *ggui.StateValue[string] // the Key of the checkpoint chosen, "" for none
	Own         *ggui.StateValue[string] // the Key of the message's own checkpoint, "" for none
	Loading     *ggui.StateValue[bool]
	Restoring   *ggui.StateValue[bool]
	Err         *ggui.StateValue[string]
}

func newRewindDialogState() *rewindDialogState {
	return &rewindDialogState{
		Open:        ggui.State(false),
		Checkpoints: ggui.State([]gitops.CheckpointEntry(nil)),
		Selected:    ggui.State(""),
		Own:         ggui.State(""),
		Loading:     ggui.State(false),
		Restoring:   ggui.State(false),
		Err:         ggui.State(""),
	}
}

// turnPrompt is a user message as its turn's checkpoint knows it: the
// PromptKey of its words, and how many later messages have the same.
type turnPrompt struct {
	Key   string
	Later int
}

// userTurnPrompt is the turnPrompt of the user message at userTurnIndex
// among messages in the current post-handoff segment (matching chatTurns),
// followed by those sent and not logged yet; ok is false when there is no
// such message.
func userTurnPrompt(messages []*protocol.ChatMessage, sent []string, userTurnIndex int) (turnPrompt, bool) {
	lastHandoff := -1
	for i, msg := range messages {
		if msg.GetRole() == "handoff" {
			lastHandoff = i
		}
	}
	var keys []string
	for i, msg := range messages {
		if i > lastHandoff && msg.GetRole() == "user" {
			keys = append(keys, gitops.PromptKey(msg.GetText()))
		}
	}
	if userTurnIndex < 0 || userTurnIndex >= len(keys) || keys[userTurnIndex] == "" {
		return turnPrompt{}, false
	}
	for _, text := range sent {
		keys = append(keys, gitops.PromptKey(text))
	}
	t := turnPrompt{Key: keys[userTurnIndex]}
	for _, k := range keys[userTurnIndex+1:] {
		if k == t.Key {
			t.Later++
		}
	}
	return t, true
}

// turnCheckpoint is the Key of the checkpoint of turn t's message among
// list, newest first, "" for none: the one of its prompt, as many back as
// later messages have the same words. A turn whose checkpoint was not
// captured has none rather than another's.
func turnCheckpoint(list []gitops.CheckpointEntry, t turnPrompt) string {
	if t.Key == "" {
		return ""
	}
	seen := 0
	for _, cp := range list {
		if cp.Kind != gitops.CheckpointTurn || cp.Prompt != t.Key {
			continue
		}
		if seen == t.Later {
			return cp.Key
		}
		seen++
	}
	return ""
}

// directSSHIn reports whether node in nodes is an SSH host reached without
// makod (direct SSH mode).
func directSSHIn(nodes []*protocol.Node, node string) bool {
	n, ok := nodeIn(nodes, node)
	return ok && n.HasFeature(sshremote.FeatureSSH) && !n.HasFeature(sshremote.FeatureSSHDaemon)
}

// directSSH reports whether node is an SSH host reached without makod,
// whose git operations are a few the daemon runs over SSH.
func (m *model) directSSH(node string) bool {
	return directSSHIn(m.sessions.peekNodes(), node)
}

// codeRewindIn says whether a session's code can be rewound given nodes, and
// when it is in a repository and cannot, why.
func (m *model) codeRewindIn(nodes []*protocol.Node, info *protocol.SessionInfo) (bool, string) {
	switch {
	case info.GetBranch() == "" || info.GetProject() == "":
		return false, ""
	case directSSHIn(nodes, info.GetNodeId()):
		return false, T("Code checkpoints need makod on this SSH host, so only the conversation can be rewound here.")
	}
	if n, ok := nodeIn(nodes, info.GetNodeId()); ok && n.GetRevision() > 0 && n.GetRevision() < protocol.RevisionCodeCheckpoints {
		return false, T("Code checkpoints need a newer makod on this node, so only the conversation can be rewound here.")
	}
	return true, ""
}

// codeRewind says whether a session's code can be rewound, and when it is
// in a repository and cannot, why.
func (m *model) codeRewind(info *protocol.SessionInfo) (bool, string) {
	return m.codeRewindIn(m.sessions.peekNodes(), info)
}

func (m *model) openRewindDialog(id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int, canConv bool) {
	m.openRewindDialogAt(id, info, msg, turnRewind{UserTurnIndex: userTurnIndex, FullHistory: true}, canConv)
}

func (m *model) openRewindDialogAt(id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, at turnRewind, canConv bool) {
	st := m.overlays.Rewind
	st.gen++
	gen := st.gen
	st.SessionID = id
	st.Info = info
	st.MessageID = msg.GetId()
	st.UserTurnIndex = at.UserTurnIndex
	st.FullHistory = at.FullHistory
	st.PromptText = msg.GetText()
	st.CanConv = canConv
	code, note := m.codeRewind(info)
	st.Code, st.CodeNote = code, note
	st.Turn, st.Texts = turnPrompt{}, map[string]string{}
	state := m.chatState(id)
	messages := chatMessages(signal.Peek(state.result), signal.Peek(state.older))
	var sent []string
	for _, p := range signal.Peek(state.pending) {
		sent = append(sent, p.Text)
	}
	st.Turn, _ = userTurnPrompt(messages, sent, at.UserTurnIndex)
	for _, msg := range messages {
		if msg.GetRole() == "user" {
			st.Texts[gitops.PromptKey(msg.GetText())] = msg.GetText()
		}
	}
	signal.Set(st.Checkpoints, nil)
	signal.Set(st.Selected, "")
	signal.Set(st.Own, "")
	signal.Set(st.Err, "")
	signal.Set(st.Loading, code)
	signal.Set(st.Open, true)
	if !code {
		return
	}
	req := &protocol.GitRun{
		NodeId:  m.remoteID(info.GetNodeId()),
		Root:    info.GetProject(),
		Op:      protocol.GitOpListCheckpoints,
		Message: id,
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.GitResult, error) {
		return c.GitRun(ctx, req)
	}, func(res *protocol.GitResult, err error) { m.rewindListed(gen, res, err) })
}

// rewindListed takes the listing of the checkpoints the dialog's opening
// gen asked for, choosing the message's own if there is one.
func (m *model) rewindListed(gen int, res *protocol.GitResult, err error) {
	st := m.overlays.Rewind
	if st.gen != gen || !signal.Peek(st.Open) {
		return // the dialog was closed, or opened for another message
	}
	signal.Set(st.Loading, false)
	var list []gitops.CheckpointEntry
	if err == nil {
		if raw := strings.TrimSpace(res.GetOutput()); raw != "" {
			err = json.Unmarshal([]byte(raw), &list)
		}
	}
	if err != nil {
		signal.Set(st.Err, nodeErr(err))
		return
	}
	own := turnCheckpoint(list, st.Turn)
	signal.Set(st.Own, own)
	signal.Set(st.Selected, own)
	signal.Set(st.Checkpoints, list)
}

// closeRewindDialog closes the dialog, and leaves a listing still on its
// way unheard.
func (m *model) closeRewindDialog() {
	m.overlays.Rewind.gen++
	signal.Set(m.overlays.Rewind.Open, false)
}

// restoreCodeCheckpoint puts the session's files back as checkpoint cp has
// them, reads the open diffs again, and runs after once it has.
func (m *model) restoreCodeCheckpoint(info *protocol.SessionInfo, cp gitops.CheckpointEntry, after func()) {
	if signal.Peek(m.overlays.Rewind.Restoring) {
		m.toaster.Push(ui.Toast(T("Could not restore code checkpoint"), T("Another code restore is already in progress.")).Destructive())
		return
	}
	signal.Set(m.overlays.Rewind.Restoring, true)
	m.restoreCodeCheckpointReserved(info, cp, after)
}

func (m *model) restoreCodeCheckpointReserved(info *protocol.SessionInfo, cp gitops.CheckpointEntry, after func()) {
	req := &protocol.GitRun{
		NodeId: m.remoteID(info.GetNodeId()),
		Root:   info.GetProject(),
		Op:     protocol.GitOpRestoreCheckpoint,
		Commit: cp.Commit,
	}
	fetch(m, 30*time.Second, func(ctx context.Context, c *client.Client) (*protocol.GitResult, error) {
		return c.GitRun(ctx, req)
	}, func(res *protocol.GitResult, err error) {
		signal.Set(m.overlays.Rewind.Restoring, false)
		// A restore that fails part way has changed files too.
		m.rereadDiffChanges(info.GetNodeId())
		if err != nil {
			m.toaster.Push(ui.Toast(T("Could not restore code checkpoint"), nodeErr(err)).Destructive())
			return
		}
		detail := shortHash(cp.Commit)
		var safety gitops.CheckpointEntry
		if json.Unmarshal([]byte(res.GetOutput()), &safety) == nil && safety.Commit != "" {
			detail = Tf("The files as they were are kept in safety snapshot %s.", shortHash(safety.Commit))
		}
		m.toaster.Push(ui.Toast(T("Code restored to checkpoint"), detail))
		if after != nil {
			after()
		}
	})
}

// startCombinedRewind reserves m.Rewind.Restoring before launching RewindSession
// so a concurrent code restore cannot cause the post-fork restore to be silently
// skipped. If RewindSession fails, the reservation is released and no files change.
func (m *model) startCombinedRewind(sid string, info *protocol.SessionInfo, msgID string, convTurnIdx int, prompt string, cp gitops.CheckpointEntry) {
	if signal.Peek(m.overlays.Rewind.Restoring) {
		m.toaster.Push(ui.Toast(T("Could not restore code checkpoint"), T("Another code restore is already in progress.")).Destructive())
		return
	}
	signal.Set(m.overlays.Rewind.Restoring, true)
	m.rewindSessionThen(sid, info, msgID, convTurnIdx, prompt, func() {
		m.restoreCodeCheckpointReserved(info, cp, nil)
	}, func() {
		signal.Set(m.overlays.Rewind.Restoring, false)
	})
}

// checkpointLabel is how the dialog names a checkpoint: when it was taken,
// and of what, with the words of its turn's message when they are loaded.
func checkpointLabel(cp gitops.CheckpointEntry, texts map[string]string) string {
	when := ""
	if cp.CreatedAt > 0 {
		t := time.UnixMilli(cp.CreatedAt).Local()
		when = t.Format("15:04:05")
		if y, mo, d := t.Date(); y != time.Now().Year() || mo != time.Now().Month() || d != time.Now().Day() {
			when = t.Format("Jan 2 15:04")
		}
	}
	what := Tf("Turn (%s)", shortHash(cp.Commit))
	switch {
	case cp.Kind == gitops.CheckpointPreRestore:
		what = Tf("Before a restore (%s)", shortHash(cp.Commit))
	case texts[cp.Prompt] != "" && cp.Prompt != "":
		line, _, _ := strings.Cut(strings.TrimSpace(texts[cp.Prompt]), "\n")
		if r := []rune(line); len(r) > 48 {
			line = string(r[:47]) + "…"
		}
		what = "“" + line + "”"
	}
	if when == "" {
		return what
	}
	return when + " · " + what
}

// rewindConversationTurnIndex returns the UserTurnIndex to send in
// RewindSession. On rev >= 77 daemons, partial-history message-ID rewinds
// send -1 so the daemon never interprets a truncated window offset as an
// absolute conversation turn; older daemons reject negative turn indices and
// expect the non-negative turnIdx alongside message_id.
func rewindConversationTurnIndex(turnIdx int, fullHistory bool, messageID string, supportsParity bool) int {
	if !fullHistory && messageID != "" && supportsParity {
		return -1
	}
	return turnIdx
}

func rewindDialog(m *model) ggui.Widget {
	st := m.overlays.Rewind
	body := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(st.Open) || st.Info == nil {
			return widget.EmptyBox()
		}
		loading := signal.Get(st.Loading)
		restoring := signal.Get(st.Restoring)
		checkpoints := signal.Get(st.Checkpoints)
		selectedKey := signal.Get(st.Selected)
		own := signal.Get(st.Own)
		errText := signal.Get(st.Err)

		intro := T("Choose what to rewind from right before this message. A safety snapshot is always saved before restoring files.")
		if !st.Code {
			intro = T("Opens a new forked session from right before this message without modifying the current session. This message will be placed in the new session's composer so you can edit and resend it.")
		}
		rows := []ggui.Widget{
			muted(widget.Text(intro).Size(12.5)),
		}
		var selected gitops.CheckpointEntry
		for _, cp := range checkpoints {
			if cp.Key == selectedKey {
				selected = cp
			}
		}
		switch {
		case !st.Code && st.CodeNote == "":
		case !st.Code:
			rows = append(rows, muted(widget.Text(st.CodeNote).Size(12)))
		case loading:
			rows = append(rows, widget.Row(ui.Spinner().Size(13), muted(widget.Text(T("Loading code checkpoints…")).Size(12.5))).Gap(8).Align(widget.AlignCenter))
		case errText != "":
			rows = append(rows, widget.Row(
				icon("info").Size(14).Color(skin.DotDown),
				widget.Expanded(widget.Text(Tf("Could not list code checkpoints: %s", errText)).Size(12).Color(skin.DotDown).Selectable()),
			).Gap(8))
		case len(checkpoints) > 0:
			opts := make([]string, len(checkpoints))
			byKey := make(map[string]gitops.CheckpointEntry, len(checkpoints))
			// The turns first, then the restores, each newest first.
			i := 0
			for _, kind := range []string{gitops.CheckpointTurn, gitops.CheckpointPreRestore} {
				for _, cp := range checkpoints {
					if cp.Kind == kind {
						opts[i], byKey[cp.Key] = cp.Key, cp
						i++
					}
				}
			}
			opts = opts[:i]
			rows = append(rows,
				widget.Text(T("Code checkpoint")).Size(12.5).Weight(ggui.WeightMedium),
				ui.Select(st.Selected).Options(opts).Placeholder(T("Choose a checkpoint")).
					Format(func(key string) string { return checkpointLabel(byKey[key], st.Texts) }).
					GroupBy(func(key string) string {
						return pick(byKey[key].Kind == gitops.CheckpointPreRestore, T("Before a restore"), T("Turns"))
					}).
					Name(T("Code checkpoint")),
			)
			switch {
			case selectedKey == "":
				rows = append(rows, muted(widget.Text(T("No checkpoint was captured for this message. Choose one to restore its code.")).Size(12)))
			case selectedKey != own:
				rows = append(rows, muted(widget.Text(T("This checkpoint is not the one captured for this message.")).Size(12)))
			}
		default:
			rows = append(rows, muted(widget.Text(T("No code checkpoints captured yet for this session.")).Size(12)))
		}

		hasCP := selected.Commit != "" && !restoring
		info, sid, msgID, turnIdx, fullHistory, prompt := st.Info, st.SessionID, st.MessageID, st.UserTurnIndex, st.FullHistory, st.PromptText
		supportsParity := nodeSupportsRevision(m.sessions.conn(), m.sessions.nodes(), info.GetNodeId(), protocol.RevisionProviderParity)
		convTurnIdx := rewindConversationTurnIndex(turnIdx, fullHistory, msgID, supportsParity)
		var buttons []ggui.Widget
		if st.CanConv && hasCP {
			buttons = append(buttons, ui.Button(T("Rewind conversation & code"), func(ggui.UI) {
				m.closeRewindDialog()
				// Reserve Restoring and rewind the conversation FIRST so a
				// rejected conversation RPC never changes files and a successful
				// fork never silently skips restoring the chosen checkpoint.
				m.startCombinedRewind(sid, info, msgID, convTurnIdx, prompt, selected)
			}))
		}
		if st.CanConv {
			btn := ui.Button(T("Conversation only"), func(ggui.UI) {
				m.closeRewindDialog()
				m.rewindSession(sid, info, msgID, convTurnIdx, prompt)
			})
			if hasCP {
				btn = btn.Outline()
			}
			buttons = append(buttons, btn)
		}
		if hasCP {
			btn := ui.Button(T("Code only"), func(ggui.UI) {
				m.closeRewindDialog()
				m.restoreCodeCheckpoint(info, selected, nil)
			})
			if st.CanConv {
				btn = btn.Outline()
			}
			buttons = append(buttons, btn)
		}
		buttons = append(buttons, ui.Button(T("Cancel"), signal.Action(m.closeRewindDialog)).Ghost())

		rows = append(rows, widget.Wrap(buttons...).Gap(8).RunGap(8).Align(widget.AlignCenter))
		return widget.Column(rows...).Gap(12).Stretch()
	})
	return surface.Present(st.Open, ui.Dialog(T("Rewind from here"), skin.ScrollControls(body)).Width(480))
}
