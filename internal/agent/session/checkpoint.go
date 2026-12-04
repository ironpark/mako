package session

import (
	"fmt"
	"strings"
	"time"

	"github.com/ironpark/gostty"

	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

const (
	checkpointInterval      = 30 * time.Second
	checkpointByteThreshold = shimwire.MaxCheckpointVTBytes
)

func wantsCheckpoint(p proc) bool {
	if p == nil {
		return false
	}
	_, isDirect := p.(*directProc)
	return !isDirect
}

// activeScreenCheckpointLocked formats only the active viewport screen (omitting
// scrollback history) wrapped with active terminal modes, respecting the
// shimwire.MaxCheckpointVTBytes (512 KiB) budget. Kitty graphics replay is
// included only if it fits within the remaining budget.
func (s *Session) activeScreenCheckpointLocked() ([]byte, bool) {
	if s.term == nil || s.state == protocol.StateExited {
		return nil, false
	}
	t := s.term.Terminal()
	total := t.ActiveScreen().Scrollbar().Total
	rows := min(uint64(t.Rows()), total)
	cols := t.Cols()
	if rows == 0 || cols == 0 {
		return nil, false
	}
	var textBuf strings.Builder
	sel := gostty.Selection{
		StartX: 0,
		StartY: uint32(total - rows),
		EndX:   cols - 1,
		EndY:   uint32(total - 1),
	}
	ok, err := t.FormatSelection(gostty.FormatOptions{
		Format: gostty.FormatterFormatVt,
		Unwrap: false,
		Cursor: true,
	}, sel, &textBuf)
	if err != nil || !ok {
		return nil, false
	}
	vt, ok := modesAroundBudget(t, textBuf.String(), shimwire.MaxCheckpointVTBytes)
	if !ok {
		return nil, false
	}
	return []byte(vt), true
}

func modesAroundBudget(term *gostty.Terminal, text string, maxBytes int) (string, bool) {
	var prefix, suffix strings.Builder
	if term.ActiveScreenKey() == gostty.ScreenKeyAlternate {
		prefix.WriteString("\x1b[?1049h")
	}
	suffix.WriteString(kitty.Flags(term).Restore())
	for _, m := range replayedModes {
		if on := term.ModeEnabled(m.mode); on != m.on {
			set := byte('l')
			if on {
				set = 'h'
			}
			fmt.Fprintf(&suffix, "\x1b[?%d%c", int(m.mode), set)
		}
	}
	baseLen := prefix.Len() + len(text) + suffix.Len()
	if maxBytes > 0 && baseLen > maxBytes {
		return "", false
	}
	img := kitty.Replay(term)
	if maxBytes > 0 && baseLen+len(img) > maxBytes {
		img = ""
	}
	var out strings.Builder
	out.Grow(baseLen + len(img))
	out.WriteString(prefix.String())
	out.WriteString(text)
	out.WriteString(img)
	out.WriteString(suffix.String())
	return out.String(), true
}

type checkpointSnapshot struct {
	proc  proc
	seq   uint64
	cols  uint16
	rows  uint16
	cellW uint16
	cellH uint16
	title string
	vt    []byte
}

func (s *Session) captureCheckpointLocked() (checkpointSnapshot, bool) {
	if s.headless || s.state != protocol.StateRunning || !wantsCheckpoint(s.proc) {
		return checkpointSnapshot{}, false
	}
	vt, ok := s.activeScreenCheckpointLocked()
	if !ok {
		return checkpointSnapshot{}, false
	}
	var seq uint64
	if sp, ok := s.proc.(seqProc); ok {
		seq = s.appliedSeq
		if seq == 0 {
			seq = sp.outputSeq()
		}
	} else {
		seq = s.outputBytes.Load()
	}
	return checkpointSnapshot{
		proc:  s.proc,
		seq:   seq,
		cols:  s.spec.Cols,
		rows:  s.spec.Rows,
		cellW: s.spec.CellWidth,
		cellH: s.spec.CellHeight,
		title: s.title,
		vt:    vt,
	}, true
}

func (s *Session) sendCheckpoint() {
	s.checkpointMu.Lock()
	defer s.checkpointMu.Unlock()
	s.mu.Lock()
	snap, ok := s.captureCheckpointLocked()
	s.mu.Unlock()
	if !ok {
		return
	}
	s.checkpointBytes.Store(0)
	_ = snap.proc.sendCheckpoint(snap.seq, snap.cols, snap.rows, snap.cellW, snap.cellH, snap.title, snap.vt)
}

func (s *Session) triggerCheckpoint() {
	if s.checkpointCh == nil {
		return
	}
	select {
	case s.checkpointCh <- struct{}{}:
	default:
	}
}

func (s *Session) watchCheckpoint() {
	t := time.NewTicker(checkpointInterval)
	defer t.Stop()
	var lastOutputs uint64
	for {
		select {
		case <-s.closeCh:
			return
		case <-s.done:
			return
		case <-s.checkpointCh:
			lastOutputs = s.outputs.Load()
			s.sendCheckpoint()
		case <-t.C:
			cur := s.outputs.Load()
			if cur == lastOutputs {
				continue
			}
			lastOutputs = cur
			s.sendCheckpoint()
		}
	}
}
