package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errCPUBudget   = errors.New("script CPU budget exceeded")
	errWallTimeout = errors.New("script wall-clock timeout exceeded")
)

// scriptBudget implements context.Context with separate JS CPU time and total
// wall-clock budgets. While JS is idle waiting on Go host calls, the CPU timer
// pauses while the wall-clock timer continues running. A lightweight timer ping
// watchdog resumes CPU accounting if JS executes busy code while a host call is
// in flight.
type scriptBudget struct {
	parent        context.Context
	done          chan struct{}
	deadline      time.Time
	cpu           time.Duration
	pingInterval  time.Duration
	watchdogGrace time.Duration

	mu            sync.Mutex
	err           error
	released      bool
	left          time.Duration
	started       time.Time
	jsActive      bool
	syncPaused    int
	inFlight      int
	epoch         int64
	timer         *time.Timer
	wall          *time.Timer
	watchdog      *time.Timer
	lastPing      time.Time
	watchdogEpoch int64
	stop          func() bool
}

func watchdogIntervals(cpu time.Duration) (pingInterval, watchdogGrace time.Duration) {
	if cpu <= 0 {
		return 10 * time.Millisecond, 30 * time.Millisecond
	}
	pingInterval = min(max(cpu/6, 10*time.Millisecond), 50*time.Millisecond)
	watchdogGrace = min(max(pingInterval*3, 75*time.Millisecond), 200*time.Millisecond)
	if capGrace := max(cpu/2, 30*time.Millisecond); watchdogGrace > capGrace {
		watchdogGrace = capGrace
		pingInterval = max(watchdogGrace/3, 5*time.Millisecond)
	}
	return pingInterval, watchdogGrace
}

func newScriptBudget(parent context.Context, cpu, wall time.Duration) *scriptBudget {
	if parent == nil {
		parent = context.Background()
	}
	deadline := time.Now().Add(wall)
	if pd, ok := parent.Deadline(); ok && pd.Before(deadline) {
		deadline = pd
	}
	b := &scriptBudget{
		parent:   parent,
		done:     make(chan struct{}),
		deadline: deadline,
		cpu:      cpu,
		left:     cpu,
		started:  time.Now(),
		jsActive: true,
	}
	b.pingInterval, b.watchdogGrace = watchdogIntervals(b.cpu)
	b.mu.Lock()
	if err := parent.Err(); err != nil {
		b.endLocked(err)
	} else {
		b.timer = time.AfterFunc(cpu, b.endCPU)
		b.wall = time.AfterFunc(wall, func() { b.end(errWallTimeout) })
		b.stop = context.AfterFunc(parent, func() { b.end(parent.Err()) })
	}
	b.mu.Unlock()
	return b
}

func (b *scriptBudget) endCPU() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.jsActive || b.syncPaused > 0 || b.err != nil || b.released {
		return
	}
	if elapsed := time.Since(b.started); elapsed < b.left {
		if b.timer != nil {
			b.timer.Reset(b.left - elapsed)
		}
		return
	}
	b.endLocked(errCPUBudget)
}

func (b *scriptBudget) endLocked(err error) {
	if b.err != nil {
		return
	}
	b.err = err
	b.stopWatchdogLocked()
	if b.timer != nil {
		b.timer.Stop()
	}
	close(b.done)
}

func (b *scriptBudget) end(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endLocked(err)
}

func (b *scriptBudget) stopWatchdogLocked() {
	if b.watchdog != nil {
		b.watchdog.Stop()
		b.watchdog = nil
	}
	b.watchdogEpoch = 0
}

func (b *scriptBudget) armWatchdogLocked(ep int64) {
	b.stopWatchdogLocked()
	b.lastPing = time.Now()
	b.watchdogEpoch = ep
	b.watchdog = time.AfterFunc(b.watchdogGrace, func() {
		b.onWatchdog(ep)
	})
}

func (b *scriptBudget) pingMs() int {
	return max(int(b.pingInterval/time.Millisecond), 1)
}

func (b *scriptBudget) setIdleLocked() {
	if !b.jsActive || b.err != nil || b.released {
		return
	}
	b.jsActive = false
	if b.timer != nil {
		b.timer.Stop()
	}
	b.left -= time.Since(b.started)
}

func (b *scriptBudget) setActiveLocked() {
	b.stopWatchdogLocked()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released {
		return
	}
	b.jsActive = true
	b.started = time.Now()
	if b.left <= 0 {
		b.endLocked(errCPUBudget)
		return
	}
	if b.timer != nil {
		b.timer.Reset(b.left)
	}
}

func (b *scriptBudget) pauseSync() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.syncPaused++
	if b.syncPaused == 1 {
		b.stopWatchdogLocked()
		b.setIdleLocked()
	}
}

func (b *scriptBudget) resumeSync() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.syncPaused > 0 {
		b.syncPaused--
	}
	if b.syncPaused == 0 {
		b.epoch++
		b.setActiveLocked()
	}
}

func (b *scriptBudget) beginHostCall() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight++
	b.epoch++
	b.setActiveLocked()
	return b.epoch
}

func (b *scriptBudget) endHostCall() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight > 0 {
		b.inFlight--
	}
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) markActive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) markIdle(expectedEpoch int64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch {
		return 0
	}
	b.setIdleLocked()
	if b.left <= 0 {
		b.endLocked(errCPUBudget)
		return 0
	}
	b.armWatchdogLocked(expectedEpoch)
	return b.pingMs()
}

func (b *scriptBudget) pingIdle(expectedEpoch int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch || b.watchdogEpoch != expectedEpoch {
		return false
	}
	b.lastPing = time.Now()
	if b.watchdog != nil {
		b.watchdog.Reset(b.watchdogGrace)
	} else {
		b.armWatchdogLocked(expectedEpoch)
	}
	return true
}

func (b *scriptBudget) onWatchdog(expectedEpoch int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch || b.watchdogEpoch != expectedEpoch {
		return
	}
	if elapsed := time.Since(b.lastPing); elapsed < b.watchdogGrace {
		if b.watchdog != nil {
			b.watchdog.Reset(b.watchdogGrace - elapsed)
		}
		return
	} else {
		b.left -= elapsed
	}
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) idleEpoch() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight == 0 {
		return 0
	}
	return b.epoch
}

func (b *scriptBudget) release() {
	b.mu.Lock()
	b.released = true
	b.stopWatchdogLocked()
	timer := b.timer
	wall := b.wall
	stop := b.stop
	b.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if wall != nil {
		wall.Stop()
	}
	if stop != nil {
		stop()
	}
}

func (b *scriptBudget) reason() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

func (b *scriptBudget) Deadline() (time.Time, bool) { return b.deadline, true }
func (b *scriptBudget) Done() <-chan struct{}       { return b.done }
func (b *scriptBudget) Value(key any) any           { return b.parent.Value(key) }

func (b *scriptBudget) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		return nil
	}
	if errors.Is(b.err, errCPUBudget) || errors.Is(b.err, errWallTimeout) {
		return context.DeadlineExceeded
	}
	return b.err
}

// logBuffer captures bounded console/mako.log lines during a script run.
type logBuffer struct {
	mu        sync.Mutex
	maxLines  int
	maxBytes  int
	total     int
	lines     []string
	truncated bool
}

func newLogBuffer(maxLines, maxBytes int) *logBuffer {
	return &logBuffer{
		maxLines: maxLines,
		maxBytes: maxBytes,
	}
}

func (l *logBuffer) append(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) >= l.maxLines || l.total >= l.maxBytes {
		l.truncated = true
		return
	}
	line := msg
	if level != "" && level != "log" {
		line = "[" + level + "] " + msg
	}
	rem := l.maxBytes - l.total
	if len(line) > rem {
		line = trimUTF8Bytes(line, rem)
		l.truncated = true
	}
	l.lines = append(l.lines, line)
	l.total += len(line)
}

func (l *logBuffer) snapshot() ([]string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == 0 {
		return nil, l.truncated
	}
	out := make([]string, len(l.lines))
	copy(out, l.lines)
	return out, l.truncated
}

func trimUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}

// imageStore holds raw image attachments on the Go side for a single script run,
// issuing lightweight handles to QuickJS and promoting referenced handles into
// RunResult.Images.
type imageStore struct {
	mu         sync.Mutex
	maxImages  int
	maxBytes   int
	totalBytes int
	nextID     int
	items      map[string]ImageAttachment
	explicit   []string
	dropped    int
}

func newImageStore(maxImages, maxBytes int) *imageStore {
	return &imageStore{
		maxImages: maxImages,
		maxBytes:  maxBytes,
		items:     make(map[string]ImageAttachment),
	}
}

func (s *imageStore) add(att ImageAttachment) (ImageHandle, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(att.Data) == 0 {
		return ImageHandle{}, false
	}
	if len(s.items) >= s.maxImages || s.totalBytes+len(att.Data) > s.maxBytes {
		s.dropped++
		return ImageHandle{}, false
	}
	s.nextID++
	id := "img_" + strconv.Itoa(s.nextID)
	mime := strings.TrimSpace(att.MIMEType)
	if mime == "" {
		mime = "image/png"
	}
	data := make([]byte, len(att.Data))
	copy(data, att.Data)
	s.items[id] = ImageAttachment{MIMEType: mime, Data: data}
	s.totalBytes += len(data)
	return ImageHandle{
		ID:       id,
		MIMEType: mime,
		Bytes:    len(data),
	}, true
}

func (s *imageStore) attach(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return fmt.Errorf("unknown image handle %q", id)
	}
	s.explicit = append(s.explicit, id)
	return nil
}

// collect returns all images either explicitly attached via mako.attachImage or
// referenced by __mako_image_id anywhere in rawValue, deduplicated in order.
func (s *imageStore) collect(rawValue json.RawMessage) ([]ImageAttachment, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.items) == 0 {
		return nil, s.dropped
	}
	seen := make(map[string]struct{}, len(s.items))
	var out []ImageAttachment
	addID := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		att, ok := s.items[id]
		if !ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, att)
	}
	for _, id := range s.explicit {
		addID(id)
	}
	if len(rawValue) > 0 {
		var parsed any
		if err := json.Unmarshal(rawValue, &parsed); err == nil {
			walkImageIDs(parsed, addID)
		}
	}
	return out, s.dropped
}

func walkImageIDs(v any, visit func(string)) {
	switch x := v.(type) {
	case map[string]any:
		if id, ok := x["__mako_image_id"].(string); ok {
			visit(id)
		}
		for _, child := range x {
			walkImageIDs(child, visit)
		}
	case []any:
		for _, child := range x {
			walkImageIDs(child, visit)
		}
	}
}

// sessionLimiter caps concurrent script executions per session key.
type sessionLimiter struct {
	mu     sync.Mutex
	max    int
	active map[string]int
}

func newSessionLimiter(maxPerSession int) *sessionLimiter {
	return &sessionLimiter{
		max:    maxPerSession,
		active: make(map[string]int),
	}
}

func (l *sessionLimiter) acquire(key string) bool {
	if key == "" || l.max <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[key] >= l.max {
		return false
	}
	l.active[key]++
	return true
}

func (l *sessionLimiter) release(key string) {
	if key == "" || l.max <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.active[key]; n <= 1 {
		delete(l.active, key)
	} else {
		l.active[key] = n - 1
	}
}
