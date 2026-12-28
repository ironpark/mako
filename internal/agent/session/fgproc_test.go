//go:build unix

package session

import (
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
)

func TestSessionOSC7577AndForegroundDetection(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("foreground process argv inspection only supported on darwin/linux")
	}

	dir := t.TempDir()
	var (
		mu       sync.Mutex
		gotHints []*resume.Hint
	)
	hintCh := make(chan *resume.Hint, 4)

	s, err := Start(Spec{
		ID:      "fg-test",
		Project: dir,
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		OnResumeHint: func(h *resume.Hint) {
			mu.Lock()
			gotHints = append(gotHints, h.Clone())
			mu.Unlock()
			hintCh <- h.Clone()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Launch a sub-command via sh -c "sleep 30" (or run sleep in foreground).
	// Wait briefly until ForegroundHint observes sleep (or sh exec'd sleep).
	// Note: some /bin/sh implementations exec the final command, making sleep
	// the session root pid itself. Start an interactive-style subshell that
	// keeps sh alive while running a foreground child so TIOCGPGRP != root pid.
	_ = s.Close()

	s2, err := Start(Spec{
		ID:      "fg-test-2",
		Project: dir,
		Command: []string{"/bin/sh", "-i"},
		OnResumeHint: func(h *resume.Hint) {
			mu.Lock()
			gotHints = append(gotHints, h.Clone())
			mu.Unlock()
			hintCh <- h.Clone()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	// Start a foreground sleep process inside the interactive shell.
	if _, err := s2.Write([]byte("sleep 30\r")); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	var fg *resume.Hint
	for time.Now().Before(deadline) {
		if h := s2.ForegroundHint(); h != nil && len(h.Argv) >= 2 && filepath.Base(h.Argv[0]) == "sleep" {
			fg = h
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if fg == nil {
		t.Fatalf("ForegroundHint did not detect foreground sleep process; last=%+v", s2.ForegroundHint())
	}
	if fg.Source != resume.SourceForeground {
		t.Fatalf("fg.Source = %q, want %q", fg.Source, resume.SourceForeground)
	}
	if fg.Argv[1] != "30" {
		t.Fatalf("fg.Argv = %q, want sleep 30", fg.Argv)
	}

	// Now feed an OSC 7577 sequence and verify it overrides ForegroundHint in EffectiveResumeHint.
	s2.feed([]byte("\x1b]7577;{\"argv\":[\"nvim\",\"-S\",\"s.vim\"],\"cwd\":\"" + dir + "\"}\x07"))
	select {
	case h := <-hintCh:
		if h == nil || !slices.Equal(h.Argv, []string{"nvim", "-S", "s.vim"}) {
			t.Fatalf("OnResumeHint got %+v", h)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnResumeHint")
	}

	eff := s2.EffectiveResumeHint()
	if eff == nil || eff.Source != resume.SourceOSC7577 || !slices.Equal(eff.Argv, []string{"nvim", "-S", "s.vim"}) {
		t.Fatalf("EffectiveResumeHint = %+v, want OSC 7577 hint", eff)
	}
}

func TestSessionIdleShellClearsStaleOSC7577Hint(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("foreground process detection requires darwin or linux")
	}
	dir := t.TempDir()
	clearedCh := make(chan struct{}, 4)
	s, err := Start(Spec{
		ID:      "idle-clear-test",
		Agent:   "shell",
		Project: dir,
		Command: []string{"/bin/sh", "-i"},
		OnResumeHint: func(h *resume.Hint) {
			if h == nil {
				select {
				case clearedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Start foreground sleep so shell is not idle.
	if _, err := s.Write([]byte("sleep 30\r")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h := s.ForegroundHint(); h != nil && len(h.Argv) >= 2 && filepath.Base(h.Argv[0]) == "sleep" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h := s.ForegroundHint(); h == nil {
		t.Fatal("foreground sleep not detected")
	}

	// Emit OSC 7577 while foreground program is running.
	s.feed([]byte("\x1b]7577;{\"argv\":[\"nvim\",\"-S\",\"s.vim\"],\"cwd\":\"" + dir + "\"}\x07"))
	if eff := s.EffectiveResumeHint(); eff == nil || eff.Source != resume.SourceOSC7577 {
		t.Fatalf("expected active OSC 7577 hint while program runs, got %+v", eff)
	}

	// Interrupt sleep so control returns to the idle shell prompt.
	if _, err := s.Write([]byte{0x03}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if s.EffectiveResumeHint() == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if eff := s.EffectiveResumeHint(); eff != nil {
		t.Fatalf("expected stale OSC 7577 hint cleared at idle shell, got %+v", eff)
	}
	if h := s.ResumeHint(); h != nil {
		t.Fatalf("expected stored ResumeHint cleared, got %+v", h)
	}
	select {
	case <-clearedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected OnResumeHint(nil) callback when stale hint cleared")
	}
}
