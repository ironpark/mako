package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ironpark/gostty"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// AttachSpec configures reattaching a Session to an already-running PTY core.
type AttachSpec struct {
	Spec           Spec
	Scope          string
	StartedAt      time.Time
	ConversationID string
	TranscriptPath string
	Name           string
	AutoTitle      string
	CoreAddr       string
	CoreToken      string
}

// AttachCore reconstructs a live Session from an existing core backend using
// silent replay (Invariant I5) and 3-case recovery.
func AttachCore(
	spec Spec,
	p proc,
	hello corewire.HelloPayload,
	checkpointHdr *corewire.CheckpointHeader,
	checkpointVT []byte,
	replayFrames <-chan []byte,
	doneReplay <-chan error,
) (*Session, error) {
	return AttachCoreWithSpec(AttachSpec{Spec: spec}, p, hello, checkpointHdr, checkpointVT, replayFrames, doneReplay)
}

// AttachCoreWithSpec reconstructs a live Session from an existing core backend
// with additional saved session metadata.
func AttachCoreWithSpec(
	cfg AttachSpec,
	p proc,
	hello corewire.HelloPayload,
	checkpointHdr *corewire.CheckpointHeader,
	checkpointVT []byte,
	replayFrames <-chan []byte,
	doneReplay <-chan error,
) (*Session, error) {
	if p == nil {
		return nil, errors.New("session: nil proc")
	}
	spec := cfg.Spec
	if hello.Cols > 0 {
		spec.Cols = hello.Cols
	} else if spec.Cols == 0 {
		spec.Cols = 80
	}
	if hello.Rows > 0 {
		spec.Rows = hello.Rows
	} else if spec.Rows == 0 {
		spec.Rows = 24
	}
	if hello.CellW > 0 || hello.CellH > 0 {
		spec.CellWidth = hello.CellW
		spec.CellHeight = hello.CellH
	}

	term, err := newSessionTerminal(spec.Cols, spec.Rows, spec.MaxDetachedLogBytes)
	if err != nil {
		return nil, fmt.Errorf("session: terminal: %w", err)
	}

	scope := cfg.Scope
	if scope == "" {
		var token [16]byte
		_, _ = rand.Read(token[:])
		scope = hex.EncodeToString(token[:])
	}
	env := sessionEnv(os.Environ(), spec.ID, scope, spec.Env)
	started := cfg.StartedAt
	if started.IsZero() {
		started = time.Now()
	}

	s := &Session{
		spec:                  spec,
		proc:                  p,
		env:                   env,
		scope:                 scope,
		closeCh:               make(chan struct{}),
		checkpointCh:          make(chan struct{}, 1),
		term:                  term,
		state:                 protocol.StateRunning,
		subs:                  map[int]*Subscription{},
		conversationID:        cfg.ConversationID,
		transcriptPath:        cfg.TranscriptPath,
		name:                  cfg.Name,
		autoTitle:             cfg.AutoTitle,
		started:               started,
		done:                  make(chan struct{}),
		replies:               make(chan []byte, replyQueue),
		reattachedNoColorSync: true,
	}

	s.initProgramScanner()
	if spec.InitialResumeHint != nil {
		s.resumeHint = spec.InitialResumeHint.Clone()
		s.resumeParser.Seed(spec.InitialResumeHint)
	}

	if err := s.replayCore(hello, checkpointHdr, checkpointVT, replayFrames, doneReplay); err != nil {
		term.Close()
		return nil, err
	}
	if spec.OnResumeHint != nil && !s.ResumeHint().Equal(spec.InitialResumeHint) {
		spec.OnResumeHint(s.ResumeHint())
	}

	if hello.RingStartSeq > 0 && !isValidCheckpoint(hello, spec.Cols, spec.Rows, checkpointHdr, checkpointVT) {
		if !hello.Exited && hello.TrackedModes.AltScreen {
			_ = p.resize(spec.Cols, spec.Rows, spec.CellWidth, spec.CellHeight)
		}
	}
	s.refreshTUIActions(false)

	if d, ok := registry.As[agent.Screen](spec.Agent); ok {
		s.screen = &screenWatch{rules: d.ScreenRules()}
		go s.watchScreen()
	}
	go s.pump()
	go s.writeReplies()
	if wantsCheckpoint(p) {
		go s.watchCheckpoint()
	}
	if s.screen == nil {
		go s.watchTime()
	}
	return s, nil
}

func isValidCheckpoint(hello corewire.HelloPayload, cols, rows uint16, hdr *corewire.CheckpointHeader, vt []byte) bool {
	if hdr == nil || len(vt) == 0 {
		return false
	}
	return hdr.Cols == cols && hdr.Rows == rows && hdr.Seq >= hello.RingStartSeq
}

func (s *Session) replayCore(
	hello corewire.HelloPayload,
	checkpointHdr *corewire.CheckpointHeader,
	checkpointVT []byte,
	replayFrames <-chan []byte,
	doneReplay <-chan error,
) error {
	trimFirstUTF8 := false
	switch {
	case hello.RingStartSeq == 0:
		// Case 1: full ring history from byte 0.
	case isValidCheckpoint(hello, s.spec.Cols, s.spec.Rows, checkpointHdr, checkpointVT):
		// Case 2: active-screen checkpoint + trailing ring frames.
		if checkpointHdr.Title != "" {
			s.mu.Lock()
			s.title = checkpointHdr.Title
			s.mu.Unlock()
		}
		s.feedReplay(checkpointVT)
	default:
		// Case 3: fallback mode seeding + safe UTF-8/Ground ring tail.
		if seed := trackedModesSeed(hello.TrackedModes); len(seed) > 0 {
			s.feedReplay(seed)
		}
		trimFirstUTF8 = true
	}

	for replayFrames != nil {
		select {
		case chunk, ok := <-replayFrames:
			if !ok {
				replayFrames = nil
				continue
			}
			if trimFirstUTF8 && len(chunk) > 0 {
				chunk = trimLeadingUTF8Continuation(chunk)
				if len(chunk) == 0 {
					continue
				}
				trimFirstUTF8 = false
			}
			s.feedReplay(chunk)
		case err, ok := <-doneReplay:
			if !ok {
				doneReplay = nil
				continue
			}
			if err != nil {
				return err
			}
			doneReplay = nil
		}
	}
	if doneReplay != nil {
		if err, ok := <-doneReplay; ok && err != nil {
			return err
		}
	}
	if sp, ok := s.currentProc().(seqProc); ok {
		s.mu.Lock()
		if seq := sp.outputSeq(); seq > s.appliedSeq {
			s.appliedSeq = seq
		}
		s.mu.Unlock()
	}
	return nil
}

func trackedModesSeed(m corewire.TrackedModes) []byte {
	var b strings.Builder
	if m.AltScreen {
		b.WriteString("\x1b[?1049h")
	}
	if m.BracketedPaste {
		b.WriteString("\x1b[?2004h")
	}
	for range min(max(m.KittyKbdDepth, 0), 16) {
		b.WriteString("\x1b[>1u")
	}
	if b.Len() == 0 {
		return nil
	}
	return []byte(b.String())
}

func trimLeadingUTF8Continuation(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i]&0xC0) == 0x80 {
		i++
	}
	return b[i:]
}

// feedReplay feeds historical bytes into the terminal during core reattachment,
// updating s.outputs, s.lastOutput, and s.title while strictly suppressing PTY
// replies, bells, desktop notifications, and progress-remove turn-end signals
// (Invariant I5).
func (s *Session) feedReplay(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	s.outputs.Add(1)
	s.outputBytes.Add(uint64(len(chunk)))
	now := time.Now()
	s.lastOutput.Store(now.UnixNano())
	s.mu.Lock()
	if _, err := s.term.Write(chunk); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		_ = err
	}
	stream := s.term.Stream()
	if stream.HasReplies() {
		_ = stream.WriteReplies(io.Discard)
	}
	// Restore OSC 7501 program status silently during replay: OnQuery and
	// attention notifications remain suppressed to preserve Invariant I5.
	s.scanProgramStatusLocked(chunk, now, true)
	// Replay OSC 7577 resume hints silently without per-chunk persistence
	// callbacks; AttachCoreWithSpec persists the final reconciled hint once.
	if changed, hint := s.resumeParser.Feed(chunk, now); changed {
		s.resumeHint = hint.Clone()
	}
	for ev, err := range stream.EventValues() {
		if err != nil {
			break
		}
		if ev.Kind == gostty.StreamEventTitleChanged {
			s.title = ev.Title
		}
	}
	s.mu.Unlock()
}
