package gui

import (
	"cmp"
	"image/color"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// noteSkippedHooks tells of a session's worktree made without its
// repository's setup_cmd, its .mako/worktree.toml not trusted as it
// reads: a toast that stays until it is answered, whose Review opens the
// file to trust it. A file is told of once a minute, however many
// teammates' worktrees skipped it.
func (m *model) noteSkippedHooks(s *protocol.SessionInfo) {
	f := s.GetWorktree().GetSkippedHooks()
	if f == "" {
		return
	}
	node := m.remoteID(s.GetNodeId())
	key := node + "\x00" + f
	if at, ok := m.hooksNoted[key]; ok && time.Since(at) < time.Minute {
		return
	}
	if m.hooksNoted == nil {
		m.hooksNoted = map[string]time.Time{}
	}
	m.hooksNoted[key] = time.Now()
	note := T("Mako made the worktree but did not run the setup_cmd this file gives, since you have not trusted the file as it reads. Once you trust it, it runs for the worktrees made after.")
	m.toast(ui.Toast(T("Worktree setup skipped"), Tf("%s is not trusted, so its setup_cmd did not run.", protocol.Printable(f))).
		Duration(0).Action(T("Review…"), func() { m.askRepoTrust(node, f, note) }))
}

// noteWorktreeSetupStatuses emits a one-time destructive toast whenever an
// asynchronous worktree setup_cmd transitions to failed.
func (m *model) noteWorktreeSetupStatuses(sessions []*protocol.SessionInfo) {
	for _, s := range sessions {
		ws := s.GetWorktreeSetup()
		if ws == nil || ws.GetState() != protocol.WorktreeSetupFailed {
			continue
		}
		wtPath := cmp.Or(s.GetWorktree().GetPath(), s.GetProject())
		key := m.remoteID(s.GetNodeId()) + "\x00setup-failed\x00" + wtPath + "\x00" + ws.GetError()
		if _, seen := m.hooksNoted[key]; seen {
			continue
		}
		if m.hooksNoted == nil {
			m.hooksNoted = map[string]time.Time{}
		}
		m.hooksNoted[key] = time.Now()
		detail := cmp.Or(protocol.Printable(ws.GetError()), T("Check daemon logs for details."))
		m.toast(ui.Toast(T("Worktree setup failed"), detail).Destructive())
	}
}

// worktreeSetupChip renders a subtle status chip for an active or failed
// asynchronous worktree setup_cmd hook, or nil when no chip applies.
func worktreeSetupChip(s *protocol.SessionInfo) ggui.Widget {
	ws := s.GetWorktreeSetup()
	if ws == nil {
		return nil
	}
	var (
		label   string
		tip     string
		fg      color.Color = skin.Muted
		spin    bool
		showErr bool
	)
	switch ws.GetState() {
	case protocol.WorktreeSetupQueued:
		label = T("Setup queued…")
		tip = T("Repository worktree setup_cmd is queued to run.")
		spin = true
	case protocol.WorktreeSetupRunning:
		label = T("Setup running…")
		tip = T("Repository worktree setup_cmd is running in the background.")
		fg = skin.AccentBright
		spin = true
	case protocol.WorktreeSetupFailed:
		label = T("Setup failed")
		tip = cmp.Or(protocol.Printable(ws.GetError()), T("Repository worktree setup_cmd failed."))
		fg = skin.DotDown
		showErr = true
	case protocol.WorktreeSetupInterrupted:
		label = T("Setup interrupted")
		tip = cmp.Or(protocol.Printable(ws.GetError()), T("Repository worktree setup_cmd was interrupted."))
		fg = skin.DotWaiting
		showErr = true
	default:
		return nil
	}
	var items []ggui.Widget
	if spin {
		items = append(items, ui.Spinner().Size(10))
	} else if showErr {
		items = append(items, icon("info").Size(11).Color(fg))
	}
	items = append(items, widget.Text(label).Size(11).Color(fg).NoWrap())
	chip := widget.Box(widget.Row(items...).Gap(4).Align(widget.AlignCenter)).
		Pad(2, 6).Radius(5).Fill(skin.Surface2)
	return ui.Tooltip(chip, tip)
}
