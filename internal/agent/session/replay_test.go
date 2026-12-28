package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/gostty"

	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type checkpointCall struct {
	seq   uint64
	cols  uint16
	rows  uint16
	cellW uint16
	cellH uint16
	title string
	vt    []byte
}

type resizeCall struct {
	cols, rows, cellW, cellH uint16
}

type mockProc struct {
	mu          sync.Mutex
	agentPID    int
	writes      bytes.Buffer
	resizes     []resizeCall
	checkpoints []checkpointCall
	closed      bool
	detached    bool
	killed      bool
	isIdle      bool
	seq         atomic.Uint64

	readPipeR *io.PipeReader
	readPipeW *io.PipeWriter
	exitOnce  sync.Once
	exitCh    chan int64
	cpCh      chan checkpointCall
}

func newMockProc(agentPID int) *mockProc {
	r, w := io.Pipe()
	return &mockProc{
		agentPID:  agentPID,
		readPipeR: r,
		readPipeW: w,
		exitCh:    make(chan int64, 1),
		cpCh:      make(chan checkpointCall, 16),
	}
}

func (p *mockProc) Read(b []byte) (int, error) { return p.readPipeR.Read(b) }

func (p *mockProc) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes.Write(b)
}

func (p *mockProc) finish(code int64) {
	p.exitOnce.Do(func() {
		p.exitCh <- code
	})
}

func (p *mockProc) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.readPipeW.Close()
	_ = p.readPipeR.Close()
	p.finish(0)
	return nil
}

func (p *mockProc) detach() error {
	p.mu.Lock()
	p.detached = true
	p.mu.Unlock()
	_ = p.readPipeW.Close()
	_ = p.readPipeR.Close()
	p.finish(0)
	return nil
}

func (p *mockProc) resize(cols, rows, cellW, cellH uint16) error {
	p.mu.Lock()
	p.resizes = append(p.resizes, resizeCall{cols: cols, rows: rows, cellW: cellW, cellH: cellH})
	p.mu.Unlock()
	return nil
}

func (p *mockProc) pid() int { return p.agentPID }

func (p *mockProc) kill() {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	_ = p.readPipeW.Close()
	p.finish(-1)
}

func (p *mockProc) wait() int64             { return <-p.exitCh }
func (p *mockProc) idle() bool              { return p.isIdle }
func (p *mockProc) endOutput(time.Duration) {}
func (p *mockProc) sweepsInternally() bool  { return true }
func (p *mockProc) outputSeq() uint64       { return p.seq.Load() }
func (p *mockProc) readSeq() uint64         { return p.seq.Load() }
func (p *mockProc) transportLost() bool     { return false }

func (p *mockProc) sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error {
	cp := checkpointCall{
		seq:   seq,
		cols:  cols,
		rows:  rows,
		cellW: cellW,
		cellH: cellH,
		title: title,
		vt:    append([]byte(nil), vt...),
	}
	p.mu.Lock()
	p.checkpoints = append(p.checkpoints, cp)
	p.mu.Unlock()
	select {
	case p.cpCh <- cp:
	default:
	}
	return nil
}

func (p *mockProc) pushOutput(data []byte) {
	p.seq.Add(uint64(len(data)))
	_, _ = p.readPipeW.Write(data)
}

func (p *mockProc) written() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes.String()
}

func (p *mockProc) resizeCalls() []resizeCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]resizeCall(nil), p.resizes...)
}

func (p *mockProc) checkpointCalls() []checkpointCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]checkpointCall(nil), p.checkpoints...)
}

func (p *mockProc) wasClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *mockProc) wasDetached() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.detached
}

func replaySlice(chunks ...[]byte) (<-chan []byte, <-chan error) {
	frames := make(chan []byte, len(chunks))
	for _, c := range chunks {
		frames <- c
	}
	close(frames)
	done := make(chan error, 1)
	done <- nil
	close(done)
	return frames, done
}

func TestFeedReplaySuppressesRepliesBellsNoticesAndProgress(t *testing.T) {
	t.Parallel()
	p := newMockProc(4242)
	frames, done := replaySlice([]byte(
		"\x1b[c" + // DA1 query
			"\x1b[6n" + // DSR cursor position query
			"\x1b]10;?\x07" + // OSC 10 foreground query
			"\x1b]11;?\x07" + // OSC 11 background query
			"\x1b[?996n" + // Mode 2031 color scheme query
			"\x07\x07" + // two bells
			"\x1b]9;hello\x07" + // desktop notification (OSC 9)
			"\x1b]777;notify;Built;all done\x1b\\" + // desktop notification (OSC 777)
			"\x1b]9;4;3\x07" + // progress busy
			"\x1b]9;4;0\x07" + // progress remove (must NOT trigger endWorkLocked)
			"\x1b]2;hi\x07" + // title change (MUST update s.title)
			"visible-body",
	))
	s, err := AttachCore(
		Spec{ID: "replay-silent", Cols: 80, Rows: 24},
		p,
		corewire.HelloPayload{AgentPID: 4242, Cols: 80, Rows: 24},
		nil,
		nil,
		frames,
		done,
	)
	if err != nil {
		t.Fatalf("AttachCore: %v", err)
	}
	defer s.Close()

	if got := s.PID(); got != 4242 {
		t.Fatalf("PID() = %d, want 4242", got)
	}
	if got := p.written(); got != "" {
		t.Fatalf("replay wrote to PTY stdin: %q", got)
	}
	info := s.Info()
	if info.GetBells() != 0 {
		t.Fatalf("bells = %d, want 0", info.GetBells())
	}
	if info.GetNotice() != nil {
		t.Fatalf("notice = %+v, want nil", info.GetNotice())
	}
	if info.GetBusy() {
		t.Fatal("busy = true after replay, want false")
	}
	if info.GetTitle() != "hi" {
		t.Fatalf("title = %q, want %q", info.GetTitle(), "hi")
	}
	snap, err := s.Snapshot(false)
	if err != nil || !strings.Contains(snap.GetText(), "visible-body") {
		t.Fatalf("snapshot = %q, err=%v", snap.GetText(), err)
	}

	// Ensure no stale replies buffered inside gostty.Stream leak out when the
	// first live byte arrives: send one live DSR (\x1b[6n) and expect ONLY "\x1b[1;13R" (or similar CPR),
	// NOT the DA1/OSC 10/11 replies from replay!
	p.pushOutput([]byte("\x1b[5n"))
	deadline := time.Now().Add(2 * time.Second)
	for p.written() == "" {
		if time.Now().After(deadline) {
			t.Fatal("live DSR reply was not written")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := p.written(); got != "\x1b[0n" {
		t.Fatalf("live reply = %q, want only %q (stale replay replies leaked)", got, "\x1b[0n")
	}
}

func TestSetColorsGuardAfterAttachCore(t *testing.T) {
	t.Parallel()
	p := newMockProc(1001)
	// Enable Mode 2031 (color scheme notifications) during silent replay.
	frames, done := replaySlice([]byte("\x1b[?2031h"))
	s, err := AttachCore(
		Spec{ID: "color-guard", Cols: 80, Rows: 24},
		p,
		corewire.HelloPayload{AgentPID: 1001, Cols: 80, Rows: 24},
		nil,
		nil,
		frames,
		done,
	)
	if err != nil {
		t.Fatalf("AttachCore: %v", err)
	}
	defer s.Close()

	// First SetColors after AttachCore must store palette & scheme without emitting Mode 2031 reply.
	s.SetColors(&protocol.TerminalColors{Foreground: 0xfafafa, Background: 0x181b1a, Dark: true})
	time.Sleep(30 * time.Millisecond)
	if got := p.written(); got != "" {
		t.Fatalf("first SetColors after AttachCore wrote %q, want empty", got)
	}

	// Calling again with the same scheme still emits nothing.
	s.SetColors(&protocol.TerminalColors{Foreground: 0xfafafa, Background: 0x181b1a, Dark: true})
	time.Sleep(30 * time.Millisecond)
	if got := p.written(); got != "" {
		t.Fatalf("unchanged SetColors wrote %q, want empty", got)
	}

	// Second SetColors with a scheme change MUST emit Mode 2031 light-mode reply.
	s.SetColors(&protocol.TerminalColors{Foreground: 0x111111, Background: 0xffffff, Dark: false})
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(p.written(), "\x1b[?997;2n") {
		if time.Now().After(deadline) {
			t.Fatalf("second SetColors did not emit Mode 2031 reply; wrote %q", p.written())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestActiveScreenCheckpointOmitsScrollbackAndRespectsBudget(t *testing.T) {
	t.Parallel()
	p := newMockProc(2002)
	var streamData strings.Builder
	for i := range 30 {
		fmt.Fprintf(&streamData, "scrolled-%02d\r\n", i)
	}
	streamData.WriteString("\x1b[?2004h\x1b[>1u")
	streamData.WriteString("active-row-1\r\nactive-row-2\x1b[3;6H")

	frames, done := replaySlice([]byte(streamData.String()))
	s, err := AttachCore(
		Spec{ID: "cp-scrollback", Cols: 40, Rows: 4},
		p,
		corewire.HelloPayload{AgentPID: 2002, Cols: 40, Rows: 4},
		nil,
		nil,
		frames,
		done,
	)
	if err != nil {
		t.Fatalf("AttachCore: %v", err)
	}
	defer s.Close()

	s.mu.Lock()
	vt, ok := s.activeScreenCheckpointLocked()
	s.mu.Unlock()
	if !ok {
		t.Fatal("activeScreenCheckpointLocked returned false")
	}
	if len(vt) > corewire.MaxCheckpointVTBytes {
		t.Fatalf("checkpoint len = %d exceeds %d", len(vt), corewire.MaxCheckpointVTBytes)
	}

	// Feed checkpoint VT into a fresh 40x4 terminal and verify scrollback is absent
	// while active screen text and modes are preserved.
	dst, err := gostty.New(40, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.Write(vt); err != nil {
		t.Fatal(err)
	}
	plain, err := dst.FormatString(gostty.FormatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "scrolled-00") || strings.Contains(plain, "scrolled-20") {
		t.Fatalf("checkpoint leaked scrollback history: %q", plain)
	}
	if !strings.Contains(plain, "active-row-1") || !strings.Contains(plain, "active-row-2") {
		t.Fatalf("checkpoint lost active rows: %q", plain)
	}
	if !dst.Terminal().ModeEnabled(gostty.ModeBracketedPaste) {
		t.Fatal("checkpoint lost BracketedPaste mode")
	}
	if got := kitty.Flags(dst.Terminal()); got&kitty.Disambiguate == 0 {
		t.Fatalf("checkpoint lost Kitty keyboard flags: %v", got)
	}

	// Budget checks:
	// 1. Kitty image included when it fits, omitted when base+image exceeds budget.
	pixels := bytes.Repeat([]byte{0xff, 0x00, 0x00}, 2*2)
	b64 := base64.StdEncoding.EncodeToString(pixels)
	s.feedReplay([]byte(fmt.Sprintf("\x1b[H\x1b_Ga=T,f=24,s=2,v=2,t=d,i=7;%s\x1b\\", b64)))
	s.mu.Lock()
	vtWithImg, ok := s.activeScreenCheckpointLocked()
	s.mu.Unlock()
	if !ok || !bytes.Contains(vtWithImg, []byte("\x1b_Ga=t")) {
		t.Fatalf("expected small Kitty image to be included in checkpoint (ok=%v)", ok)
	}
	// Budget tighter than base+image but larger than base drops only Kitty image.
	s.mu.Lock()
	baseOnly, ok := modesAroundBudget(s.term.Terminal(), "hello", 50)
	s.mu.Unlock()
	if !ok || strings.Contains(baseOnly, "\x1b_G") {
		t.Fatalf("tight budget did not drop Kitty replay cleanly: ok=%v, len=%d", ok, len(baseOnly))
	}
	// Budget smaller than base returns false.
	s.mu.Lock()
	_, ok = modesAroundBudget(s.term.Terminal(), strings.Repeat("x", 60), 50)
	s.mu.Unlock()
	if ok {
		t.Fatal("modesAroundBudget succeeded when base text exceeded budget")
	}
}

func TestAttachCoreThreeCaseRecovery(t *testing.T) {
	t.Parallel()
	t.Run("Case 1 RingStartSeq == 0 replays full ring", func(t *testing.T) {
		p := newMockProc(3001)
		frames, done := replaySlice([]byte("line-1\r\nline-2\r\n"), []byte("line-3"))
		s, err := AttachCore(
			Spec{ID: "case1", Cols: 40, Rows: 2},
			p,
			corewire.HelloPayload{AgentPID: 3001, Cols: 40, Rows: 2, RingStartSeq: 0, HeadSeq: 22},
			nil,
			nil,
			frames,
			done,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		snap, err := s.Snapshot(false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(snap.GetText(), "line-1") || !strings.Contains(snap.GetText(), "line-3") {
			t.Fatalf("Case 1 snapshot = %q, want line-1..line-3", snap.GetText())
		}
		if s.PID() != 3001 {
			t.Fatalf("PID() = %d, want 3001", s.PID())
		}
	})

	t.Run("Case 2 RingStartSeq > 0 with matching checkpoint", func(t *testing.T) {
		p := newMockProc(3002)
		hdr := &corewire.CheckpointHeader{
			Seq:   2048,
			Cols:  40,
			Rows:  4,
			Title: "saved-title",
		}
		cpVT := []byte("from-checkpoint\r\n")
		frames, done := replaySlice([]byte("trailing-delta"))
		s, err := AttachCore(
			Spec{ID: "case2", Cols: 40, Rows: 4},
			p,
			corewire.HelloPayload{AgentPID: 3002, Cols: 40, Rows: 4, RingStartSeq: 1024, HeadSeq: 2062, HasCheckpoint: true},
			hdr,
			cpVT,
			frames,
			done,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := s.Info().GetTitle(); got != "saved-title" {
			t.Fatalf("title = %q, want saved-title", got)
		}
		snap, err := s.Snapshot(false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(snap.GetText(), "from-checkpoint") || !strings.Contains(snap.GetText(), "trailing-delta") {
			t.Fatalf("Case 2 snapshot = %q", snap.GetText())
		}
	})

	t.Run("Case 3 Fallback seeds modes, trims partial UTF-8, and resizes alt-screen", func(t *testing.T) {
		p := newMockProc(3003)
		// Leading orphaned UTF-8 continuation bytes (\x80\xbf) followed by valid UTF-8.
		frames, done := replaySlice([]byte("\x80\xbf안녕-tui"))
		s, err := AttachCore(
			Spec{ID: "case3", Cols: 80, Rows: 24},
			p,
			corewire.HelloPayload{
				AgentPID:     3003,
				Cols:         80,
				Rows:         24,
				CellW:        8,
				CellH:        16,
				RingStartSeq: 4096,
				HeadSeq:      4200,
				TrackedModes: corewire.TrackedModes{
					AltScreen:      true,
					BracketedPaste: true,
					KittyKbdDepth:  2,
				},
			},
			// Stale/mismatched checkpoint must fall back to Case 3.
			&corewire.CheckpointHeader{Seq: 5000, Cols: 40, Rows: 10},
			[]byte("stale-size-checkpoint"),
			frames,
			done,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		resizes := p.resizeCalls()
		if len(resizes) != 1 || resizes[0] != (resizeCall{cols: 80, rows: 24, cellW: 8, cellH: 16}) {
			t.Fatalf("resizes = %+v, want single (80,24,8,16)", resizes)
		}
		if !s.BracketedPaste() {
			t.Fatal("BracketedPaste = false, want true from TrackedModes")
		}
		s.mu.Lock()
		alt := s.term.Terminal().ActiveScreenKey() == gostty.ScreenKeyAlternate
		// Pop once: depth 2 -> depth 1, Kitty disambiguation must remain enabled.
		_, _ = s.term.Write([]byte("\x1b[<u"))
		flagsAfterOnePop := kitty.Flags(s.term.Terminal())
		_, _ = s.term.Write([]byte("\x1b[<u"))
		flagsAfterTwoPops := kitty.Flags(s.term.Terminal())
		s.mu.Unlock()
		if !alt {
			t.Fatal("ActiveScreenKey != Alternate")
		}
		if flagsAfterOnePop == 0 {
			t.Fatal("Kitty keyboard stack depth was < 2")
		}
		if flagsAfterTwoPops != 0 {
			t.Fatalf("Kitty keyboard flags after 2 pops = %v, want 0", flagsAfterTwoPops)
		}
		snap, err := s.Snapshot(false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(snap.GetText(), '\uFFFD') || !strings.Contains(snap.GetText(), "안녕-tui") {
			t.Fatalf("Case 3 snapshot = %q", snap.GetText())
		}
	})
}

type mockSpawner struct {
	mu       sync.Mutex
	requests []SpawnRequest
	procs    []*mockProc
	nextPID  int
}

func (m *mockSpawner) Spawn(_ context.Context, req SpawnRequest) (proc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextPID++
	p := newMockProc(5000 + m.nextPID)
	m.requests = append(m.requests, req)
	m.procs = append(m.procs, p)
	return p, nil
}

func TestSpawnerStartRestartResizeDetachAnd512KBCheckpoint(t *testing.T) {
	t.Parallel()
	sp := &mockSpawner{}
	s, err := Start(Spec{
		ID:      "spawner-1",
		RunID:   "0123456789abcdef",
		Command: []string{"mock-agent"},
		Cols:    40,
		Rows:    10,
		Spawner: sp,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	if s.PID() != 5001 {
		t.Fatalf("PID() = %d, want 5001", s.PID())
	}
	p1 := sp.procs[0]
	p1.pushOutput([]byte("first-screen"))
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, _ := s.Snapshot(false)
		if strings.Contains(snap.GetText(), "first-screen") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for first-screen")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Trigger (b): ResizeCells sends checkpoint immediately with updated dimensions.
	if err := s.ResizeCells(90, 30, 9, 18); err != nil {
		t.Fatalf("ResizeCells: %v", err)
	}
	cps := p1.checkpointCalls()
	if len(cps) == 0 {
		t.Fatal("ResizeCells did not trigger sendCheckpoint")
	}
	lastCP := cps[len(cps)-1]
	if lastCP.cols != 90 || lastCP.rows != 30 || lastCP.cellW != 9 || lastCP.cellH != 18 || lastCP.seq == 0 {
		t.Fatalf("unexpected ResizeCells checkpoint: %+v", lastCP)
	}

	// Trigger (a): 512 KiB output accumulation triggers checkpoint.
	chunk := bytes.Repeat([]byte("a"), 64<<10)
	for range 9 {
		p1.pushOutput(chunk)
	}
	select {
	case cp := <-p1.cpCh:
		_ = cp
	case <-time.After(2 * time.Second):
		// Even if ResizeCells drained the first signal, ensure at least 2 checkpoints arrived.
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(p1.checkpointCalls()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("512 KiB output did not trigger periodic checkpoint (count=%d)", len(p1.checkpointCalls()))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Restart goes through Spec.Spawner with a fresh RunID.
	if err := s.Restart(func(context.Context) ([]string, map[string]string, error) {
		return []string{"mock-agent-v2"}, map[string]string{"FOO": "bar"}, nil
	}); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if s.PID() != 5002 {
		t.Fatalf("PID after Restart = %d, want 5002", s.PID())
	}
	sp.mu.Lock()
	req2 := sp.requests[1]
	sp.mu.Unlock()
	if req2.RunID == "" || req2.RunID == "0123456789abcdef" {
		t.Fatalf("Restart RunID = %q, want fresh non-empty RunID", req2.RunID)
	}
	if len(req2.Command) != 1 || req2.Command[0] != "mock-agent-v2" {
		t.Fatalf("Restart Command = %+v", req2.Command)
	}

	// Trigger (c): Detach sends final checkpoint BEFORE calling detach() and never Close().
	p2 := sp.procs[1]
	p2.pushOutput([]byte("before-detach"))
	deadline = time.Now().Add(2 * time.Second)
	for {
		snap, _ := s.Snapshot(false)
		if strings.Contains(snap.GetText(), "before-detach") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for before-detach")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := s.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false")
	}
	if p2.wasClosed() {
		t.Fatal("Detach called p.Close() instead of p.detach()")
	}
	if !p2.wasDetached() {
		t.Fatal("Detach did not call p.detach()")
	}
	if len(p2.checkpointCalls()) == 0 {
		t.Fatal("Detach did not send final checkpoint")
	}
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("s.Done() not closed after Detach")
	}
}
