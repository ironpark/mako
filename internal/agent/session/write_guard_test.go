package session

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestKeyModeMatchesGosttyAcrossAllModes(t *testing.T) {
	t.Parallel()
	type modeCase struct {
		name string
		seq  string
	}
	modes := []modeCase{
		{name: "legacy", seq: ""},
		{name: "mok1", seq: "\x1b[>4;1m"},
		{name: "mok2", seq: "\x1b[>4;2m"},
		{name: "decckm", seq: "\x1b[?1h"},
	}
	for flags := 1; flags <= 31; flags++ {
		modes = append(modes, modeCase{
			name: fmt.Sprintf("kitty_%d", flags),
			seq:  fmt.Sprintf("\x1b[>%du", flags),
		})
	}

	tokens := []string{
		"Enter", "Backspace", "Tab",
		"Ctrl+U", "Ctrl+A", "Ctrl+K", "Ctrl+W", "Ctrl+C", "Ctrl+E", "Ctrl+Z",
		"Delete", "Left", "Right", "Up", "Down", "Home", "End",
		"a", "A", "Alt+x", "Alt+A", "Alt+Space", "Ctrl+Alt+x", "Super+a",
	}

	for _, mc := range modes {
		t.Run(mc.name, func(t *testing.T) {
			s, err := StartHeadless(Spec{ID: "km-" + mc.name, NodeID: "local", Agent: "shell", Cols: 80, Rows: 24})
			if err != nil {
				t.Fatalf("StartHeadless: %v", err)
			}
			defer s.ExitHeadless(0)
			if mc.seq != "" {
				s.FeedVirtual([]byte(mc.seq))
			}

			snap, ok := s.ViewportSnapshot()
			if !ok {
				t.Fatal("ViewportSnapshot returned ok=false")
			}

			// Verify Enter parity.
			liveEnter, err := s.encodeKeys(nil)
			_ = liveEnter
			_ = err
			liveEnterBytes, err := s.EncodeNamedKeys([]string{"Enter"})
			if err != nil {
				t.Fatalf("live EncodeNamedKeys(Enter): %v", err)
			}
			if !bytes.Equal(snap.EncodeEnter(), liveEnterBytes) {
				t.Errorf("EncodeEnter() = %q, want %q", snap.EncodeEnter(), liveEnterBytes)
			}

			for _, tok := range tokens {
				want, wantErr := s.EncodeNamedKeys([]string{tok})
				got, gotErr := snap.EncodeNamedKeys([]string{tok})
				if (gotErr != nil) != (wantErr != nil) {
					t.Errorf("%s token %q err = %v (got=%q), wantErr=%v (want=%q)", mc.name, tok, gotErr, got, wantErr, want)
					continue
				}
				if gotErr == nil && !bytes.Equal(got, want) {
					t.Errorf("%s token %q = %q (%x), want %q (%x)", mc.name, tok, got, got, want, want)
				}
			}
		})
	}
}

func TestWriteGuardDualGenerationsAndLockOrder(t *testing.T) {
	t.Parallel()
	term, err := gostty.New(40, 6)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()

	var (
		writtenMu sync.Mutex
		written   [][]byte
	)
	fp := &fakeWriteProc{
		onWrite: func(b []byte) (int, error) {
			writtenMu.Lock()
			written = append(written, append([]byte(nil), b...))
			writtenMu.Unlock()
			return len(b), nil
		},
	}

	s := &Session{
		spec:    Spec{ID: "wg-test", Agent: "claude", Cols: 40, Rows: 6},
		proc:    fp,
		term:    term,
		state:   protocol.StateRunning,
		started: time.Now(),
		done:    make(chan struct{}),
		closeCh: make(chan struct{}),
	}

	// Fill scrollback so active viewport only shows recent lines, and place a
	// full-width line to verify CursorPendingWrap -> CursorX == Cols.
	for i := range 10 {
		_, _ = term.Write([]byte(fmt.Sprintf("old-%d\r\n", i)))
	}
	_, _ = term.Write([]byte("\x1b[>5u")) // Kitty flags = 5 (Codex-like)
	_, _ = term.Write([]byte("1234567890123456789012345678901234567890"))

	// 1. PasteTracked bumps both writeGen and userGen.
	wg1, ug1, err := s.PasteTracked("/btw hello")
	if err != nil {
		t.Fatalf("PasteTracked: %v", err)
	}
	if wg1 != 1 || ug1 != 1 {
		t.Fatalf("PasteTracked gens = (%d, %d), want (1, 1)", wg1, ug1)
	}

	// 2. writeRawNoGen (used by writeReplies) does NOT bump either gen.
	if _, err := s.writeRawNoGen([]byte("\x1b[?62;c")); err != nil {
		t.Fatalf("writeRawNoGen: %v", err)
	}
	if s.WriteGen() != wg1 || s.UserGen() != ug1 {
		t.Fatalf("writeRawNoGen bumped gens to (%d, %d), want (%d, %d)", s.WriteGen(), s.UserGen(), wg1, ug1)
	}

	// 3. Zero GenFence fails closed.
	if wrote, err := s.WriteIfGen(GenFence{}, func(ViewportSnapshot) ([]byte, bool) {
		t.Error("build should not be called for zero fence")
		return []byte("x"), true
	}); err != nil || wrote {
		t.Fatalf("zero fence WriteIfGen = (%v, %v), want (false, nil)", wrote, err)
	}

	// 4. WriteIfGen releases s.mu BEFORE calling build(snap): calling s.Info()
	// and s.ScreenState() inside build must NOT deadlock, snapshot must omit
	// scrollback ("old-0"), and CursorX must equal Cols (40) on pending wrap.
	wrote, err := s.WriteIfGen(FenceWriteGen(wg1), func(snap ViewportSnapshot) ([]byte, bool) {
		_ = s.Info()
		_, _, _ = s.ScreenState()
		if strings.Contains(snap.Screen, "old-0") {
			t.Errorf("ViewportSnapshot leaked scrollback: %q", snap.Screen)
		}
		if snap.Cols != 40 || snap.Rows != 6 || snap.CursorX != 40 {
			t.Errorf("unexpected cursor/geometry: cols=%d rows=%d curX=%d curY=%d", snap.Cols, snap.Rows, snap.CursorX, snap.CursorY)
		}
		// Lock-free Kitty >5u encoding for Ctrl+U.
		ctrlU, encErr := snap.EncodeNamedKeys([]string{"Ctrl+U"})
		if encErr != nil || string(ctrlU) != "\x1b[117;5u" {
			t.Errorf("lock-free Ctrl+U in Kitty>5u = (%q, %v), want %q", ctrlU, encErr, "\x1b[117;5u")
		}
		return snap.EncodeEnter(), true
	})
	if err != nil || !wrote {
		t.Fatalf("WriteIfGen(FenceWriteGen) = (%v, %v), want (true, nil)", wrote, err)
	}
	if s.WriteGen() != 2 || s.UserGen() != 2 {
		t.Fatalf("gens after WriteIfGen = (%d, %d), want (2, 2)", s.WriteGen(), s.UserGen())
	}

	// 5. TypeDialogAnswer bumps writeGen ONLY (fencing Enter submit), NOT userGen
	// (preserving abort cleanup eligibility after GUI dialog approval).
	wg2, ug2, err := s.PasteTracked("/btw dialog case")
	if err != nil {
		t.Fatalf("PasteTracked 2: %v", err)
	}
	if err := s.TypeDialogAnswer([]agent.Keystroke{{Text: "y"}}); err != nil {
		t.Fatalf("TypeDialogAnswer: %v", err)
	}
	if s.WriteGen() == wg2 {
		t.Fatalf("TypeDialogAnswer did not advance writeGen (still %d)", wg2)
	}
	if s.UserGen() != ug2 {
		t.Fatalf("TypeDialogAnswer unexpectedly advanced userGen from %d to %d", ug2, s.UserGen())
	}
	// FenceWriteGen(wg2) must now abstain.
	if wrote, err := s.WriteIfGen(FenceWriteGen(wg2), func(snap ViewportSnapshot) ([]byte, bool) {
		return snap.EncodeEnter(), true
	}); err != nil || wrote {
		t.Fatalf("FenceWriteGen after TypeDialogAnswer = (%v, %v), want (false, nil)", wrote, err)
	}
	// FenceUserGen(ug2) MUST still succeed.
	if wrote, err := s.WriteIfGen(FenceUserGen(ug2), func(snap ViewportSnapshot) ([]byte, bool) {
		b, _ := snap.EncodeNamedKeys([]string{"Ctrl+U"})
		return b, true
	}); err != nil || !wrote {
		t.Fatalf("FenceUserGen after TypeDialogAnswer = (%v, %v), want (true, nil)", wrote, err)
	}

	// 6. Direct user s.Write bumps BOTH writeGen and userGen, aborting BOTH fences.
	wg3, ug3, err := s.PasteTracked("/btw user race")
	if err != nil {
		t.Fatalf("PasteTracked 3: %v", err)
	}
	if _, err := s.Write([]byte("x")); err != nil {
		t.Fatalf("s.Write: %v", err)
	}
	if wrote, err := s.WriteIfGen(FenceWriteGen(wg3), func(snap ViewportSnapshot) ([]byte, bool) {
		return snap.EncodeEnter(), true
	}); err != nil || wrote {
		t.Fatalf("FenceWriteGen after s.Write = (%v, %v), want (false, nil)", wrote, err)
	}
	if wrote, err := s.WriteIfGen(FenceUserGen(ug3), func(snap ViewportSnapshot) ([]byte, bool) {
		return []byte{0x15}, true
	}); err != nil || wrote {
		t.Fatalf("FenceUserGen after s.Write = (%v, %v), want (false, nil)", wrote, err)
	}
}

func TestWriteRepliesAndWriteIfGenNoInterleaving(t *testing.T) {
	t.Parallel()
	term, err := gostty.New(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()

	var (
		active atomic.Int32
		mu     sync.Mutex
		seqs   []string
	)
	fp := &fakeWriteProc{
		onWrite: func(b []byte) (int, error) {
			// Verify no concurrent caller enters proc.Write simultaneously.
			if active.Add(1) != 1 {
				t.Error("concurrent proc.Write detected — writeMu failed to serialize writes")
			}
			defer active.Add(-1)
			mu.Lock()
			seqs = append(seqs, string(b))
			mu.Unlock()
			return len(b), nil
		},
	}

	s := &Session{
		spec:    Spec{ID: "wg-serial", Agent: "codex", Cols: 80, Rows: 24},
		proc:    fp,
		term:    term,
		state:   protocol.StateRunning,
		started: time.Now(),
		done:    make(chan struct{}),
		closeCh: make(chan struct{}),
		replies: make(chan []byte, 64),
	}
	go s.writeReplies()
	defer close(s.done)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			s.replies <- []byte("\x1b[?62;1;2;6;7;8;9;15;22c")
		}
	})
	wg.Go(func() {
		for range 50 {
			_, _ = s.Write([]byte("\x1b[117;5u"))
		}
	})
	wg.Wait()
	// Drain queued replies briefly.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(seqs)
		mu.Unlock()
		if n >= 100 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, seq := range seqs {
		if seq != "\x1b[?62;1;2;6;7;8;9;15;22c" && seq != "\x1b[117;5u" {
			t.Fatalf("interleaved or corrupted write chunk: %q", seq)
		}
	}
}

func TestRestartInvalidatesWriteAndUserGens(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	s, err := Start(Spec{
		ID:      "wg-restart",
		Agent:   "shell",
		Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	wg, ug, err := s.PasteTracked("/btw before restart")
	if err != nil {
		t.Fatalf("PasteTracked: %v", err)
	}
	err = s.Restart(func(context.Context) ([]string, map[string]string, error) {
		return []string{"/bin/sh", "-c", "sleep 30"}, nil, nil
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if s.WriteGen() <= wg || s.UserGen() <= ug {
		t.Fatalf("Restart did not advance gens: got (%d, %d), prior (%d, %d)", s.WriteGen(), s.UserGen(), wg, ug)
	}
	if wrote, err := s.WriteIfGen(FenceWriteGen(wg), func(ViewportSnapshot) ([]byte, bool) {
		return []byte{'\r'}, true
	}); err != nil || wrote {
		t.Fatalf("FenceWriteGen after Restart = (%v, %v), want (false, nil)", wrote, err)
	}
	if wrote, err := s.WriteIfGen(FenceUserGen(ug), func(ViewportSnapshot) ([]byte, bool) {
		return []byte{0x15}, true
	}); err != nil || wrote {
		t.Fatalf("FenceUserGen after Restart = (%v, %v), want (false, nil)", wrote, err)
	}
}

type fakeWriteProc struct {
	onWrite func([]byte) (int, error)
}

func (p *fakeWriteProc) Read([]byte) (int, error)                    { return 0, nil }
func (p *fakeWriteProc) Write(b []byte) (int, error)                 { return p.onWrite(b) }
func (p *fakeWriteProc) Close() error                                { return nil }
func (p *fakeWriteProc) resize(uint16, uint16, uint16, uint16) error { return nil }
func (p *fakeWriteProc) kill()                                       {}
func (p *fakeWriteProc) wait() int64                                 { return 0 }
func (p *fakeWriteProc) endOutput(time.Duration)                     {}
func (p *fakeWriteProc) pid() int                                    { return 0 }
func (p *fakeWriteProc) idle() bool                                  { return false }
func (p *fakeWriteProc) detach() error                               { return nil }
func (p *fakeWriteProc) sweepsInternally() bool                      { return false }
func (p *fakeWriteProc) sendCheckpoint(uint64, uint16, uint16, uint16, uint16, string, []byte) error {
	return nil
}
