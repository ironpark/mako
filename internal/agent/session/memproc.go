package session

import (
	"context"
	"io"
	"sync"
	"time"
)

// Program stands in for a session's process: it runs until it returns, reading
// what is typed and writing what the terminal shows. in ends as the session is
// closed or its program killed.
type Program func(req SpawnRequest, in io.Reader, out io.Writer) (exit int64)

// Spawn runs the program in this process, for tests of what does not depend on
// how a process runs.
func (run Program) Spawn(_ context.Context, req SpawnRequest) (proc, error) {
	p := &memProc{exited: make(chan struct{})}
	p.typed.wake = sync.NewCond(&p.typed.mu)
	out, shown := io.Pipe()
	p.out = out
	go func() {
		p.exit = run(req, &p.typed, shown)
		_ = shown.Close()
		close(p.exited)
	}()
	return p, nil
}

// memProc is a Program that runs. It has no PID, and as such none of a
// process's files, children or signals.
type memProc struct {
	typed  typedInput
	out    *io.PipeReader
	exited chan struct{}
	exit   int64 // once exited
}

func (p *memProc) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *memProc) Write(b []byte) (int, error) { return p.typed.Write(b) }

func (p *memProc) Close() error {
	p.kill()
	return p.out.Close()
}

func (p *memProc) detach() error                                { return p.Close() }
func (p *memProc) resize(cols, rows, cellW, cellH uint16) error { return nil }
func (p *memProc) pid() int                                     { return 0 }
func (p *memProc) kill()                                        { p.typed.end() }
func (p *memProc) idle() bool                                   { return false }
func (p *memProc) endOutput(time.Duration)                      {}
func (p *memProc) sweepsInternally() bool                       { return true }

func (p *memProc) wait() int64 {
	<-p.exited
	return p.exit
}

func (p *memProc) sendCheckpoint(uint64, uint16, uint16, uint16, uint16, string, []byte) error {
	return nil
}

// typedInput holds what is typed until it is read, as a terminal does.
type typedInput struct {
	mu    sync.Mutex
	wake  *sync.Cond
	held  []byte
	ended bool
}

func (t *typedInput) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return 0, io.ErrClosedPipe
	}
	t.held = append(t.held, b...)
	t.wake.Broadcast()
	return len(b), nil
}

func (t *typedInput) Read(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.held) == 0 {
		if t.ended {
			return 0, io.EOF
		}
		t.wake.Wait()
	}
	n := copy(b, t.held)
	t.held = t.held[n:]
	return n, nil
}

func (t *typedInput) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = true
	t.wake.Broadcast()
}
