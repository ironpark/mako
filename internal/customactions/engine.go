// Package customactions executes Mako's single-file QuickJS custom actions
// script ($MAKO_HOME/actions.js), managing hot-reload by file mtime,
// cross-device interactive prompts (mako.input / mako.pick), session lifecycle
// event hooks (mako.on), periodic timers (mako.every), and validated host
// session callbacks (mako.sessions.{list,open,send,rename}).
package customactions

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/sys/jsrt"
	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/mako/internal/wire/protocol"
)

//go:embed prelude.js
var preludeJS string

const (
	jsMemoryLimit                  = 64 << 20
	jsStackLimit                   = 1 << 20
	defaultStepTimeout             = 5 * time.Second
	defaultWatchInterval           = 1 * time.Second
	defaultBackgroundPromptTimeout = 60 * time.Second
	maxConcurrentHostOps           = 16
	maxQueuedBackgroundEvents      = 512
	// maxEventRuns bounds the mako.on handlers yet to finish. As many as may
	// be queued can be in the batch the actor took from the queue too, so that
	// the oldest of more has begun.
	maxEventRuns      = 2 * maxQueuedBackgroundEvents
	maxRunLogs        = 200
	maxCallerRunIDLen = 128
)

// Config configures an Engine instance.
type Config struct {
	ScriptPath              string
	CacheDir                string
	Host                    Host
	Logger                  *slog.Logger
	MinInterval             time.Duration
	StepTimeout             time.Duration
	WatchInterval           time.Duration
	BackgroundPromptTimeout time.Duration
	OnChange                func()
}

// Engine manages the lifecycle, hot-reloading, prompt broker, and QuickJS
// execution of $MAKO_HOME/actions.js.
type Engine struct {
	scriptPath      string
	cacheDir        string
	host            Host
	log             *slog.Logger
	minInterval     time.Duration
	stepTimeout     time.Duration
	watchInterval   time.Duration
	bgPromptTimeout time.Duration
	onChange        func()

	prompts   *promptBroker
	nextGenID atomic.Uint64

	activeRunsMu sync.Mutex
	activeRunIDs map[string]struct{}

	syncMu sync.Mutex // serializes disk stat/reload transitions

	stateMu     sync.RWMutex
	closed      bool
	present     bool
	loadErr     string
	lastModTime time.Time
	lastSize    int64
	hasStat     bool
	gen         *generation

	bgCancel   context.CancelFunc
	bgDone     chan struct{}
	engineCtx  context.Context
	engineStop context.CancelFunc
}

// New creates a new custom actions Engine.
func New(cfg Config) *Engine {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	minIv := cfg.MinInterval
	if minIv <= 0 {
		minIv = spec.MinInterval
	}
	step := cfg.StepTimeout
	if step <= 0 {
		step = defaultStepTimeout
	}
	watchIv := cfg.WatchInterval
	if watchIv <= 0 {
		watchIv = defaultWatchInterval
	}
	bgPromptTimeout := cfg.BackgroundPromptTimeout
	if bgPromptTimeout <= 0 {
		bgPromptTimeout = defaultBackgroundPromptTimeout
	}
	engCtx, engStop := context.WithCancel(context.Background())
	return &Engine{
		scriptPath:      cfg.ScriptPath,
		cacheDir:        cfg.CacheDir,
		host:            cfg.Host,
		log:             log,
		minInterval:     minIv,
		stepTimeout:     step,
		watchInterval:   watchIv,
		bgPromptTimeout: bgPromptTimeout,
		onChange:        cfg.OnChange,
		prompts:         newPromptBroker(),
		activeRunIDs:    map[string]struct{}{},
		engineCtx:       engCtx,
		engineStop:      engStop,
	}
}

func validateCallerRunID(runID string) error {
	if len(runID) > maxCallerRunIDLen {
		return fmt.Errorf("run_id exceeds %d bytes", maxCallerRunIDLen)
	}
	for _, r := range runID {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return errors.New("run_id must not contain whitespace or control characters")
		}
	}
	return nil
}

func (e *Engine) claimRunID(runID string) error {
	if err := validateCallerRunID(runID); err != nil {
		return err
	}
	e.activeRunsMu.Lock()
	defer e.activeRunsMu.Unlock()
	if _, exists := e.activeRunIDs[runID]; exists {
		return &protocol.CodedError{
			Code:    protocol.CodeConflict,
			Message: fmt.Sprintf("custom action run_id %q is already in flight", runID),
		}
	}
	e.activeRunIDs[runID] = struct{}{}
	return nil
}

func (e *Engine) releaseRunID(runID string) {
	if runID == "" {
		return
	}
	e.activeRunsMu.Lock()
	delete(e.activeRunIDs, runID)
	e.activeRunsMu.Unlock()
}

// Start performs an initial load of actions.js and runs a background mtime
// watcher until ctx is cancelled or Close is called.
func (e *Engine) Start(ctx context.Context) {
	e.stateMu.Lock()
	if e.closed || e.bgCancel != nil {
		e.stateMu.Unlock()
		return
	}
	bgCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	e.bgCancel = cancel
	e.bgDone = done
	e.stateMu.Unlock()

	_ = e.Sync(bgCtx, false)

	go func() {
		defer close(done)
		t := time.NewTicker(e.watchInterval)
		defer t.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-t.C:
				_ = e.Sync(bgCtx, false)
			}
		}
	}()
}

// Close stops background watchers, periodic mako.every timers, tears down the
// active QuickJS runtime first, and then cancels any pending interactive prompts.
func (e *Engine) Close() {
	e.syncMu.Lock()
	e.stateMu.Lock()
	if e.closed {
		e.stateMu.Unlock()
		e.syncMu.Unlock()
		return
	}
	e.closed = true
	engStop := e.engineStop
	bgCancel := e.bgCancel
	bgDone := e.bgDone
	oldGen := e.gen
	e.gen = nil
	e.stateMu.Unlock()
	e.syncMu.Unlock()

	if engStop != nil {
		engStop()
	}

	if bgCancel != nil {
		bgCancel()
	}
	if bgDone != nil {
		<-bgDone
	}
	if oldGen != nil {
		oldGen.close()
	}
	if e.cacheDir != "" {
		qnggcache.Evict(e.cacheDir)
	}
	e.prompts.cancelAll()
}

// WatchPrompts subscribes to live mako.input / mako.pick prompt events on this node.
func (e *Engine) WatchPrompts(ctx context.Context, fn func(*protocol.ActionPromptEvent) error) error {
	return e.prompts.watch(ctx, fn)
}

// AnswerPrompt submits a device's answer or cancellation for promptID.
// The first valid answer across all connected devices wins.
func (e *Engine) AnswerPrompt(promptID, value string, cancelled bool) (*protocol.AnswerActionPromptResult, error) {
	return e.prompts.answer(promptID, value, cancelled)
}

// Check dry-validates src (or reads ScriptPath from disk when src is nil) in an
// isolated QuickJS runtime without touching the live host/prompt broker,
// replacing the active generation, or starting periodic timers.
func (e *Engine) Check(ctx context.Context, src []byte) (*protocol.CustomActions, error) {
	if src == nil {
		if e.scriptPath == "" {
			return &protocol.CustomActions{Present: false}, nil
		}
		data, err := os.ReadFile(e.scriptPath)
		if errors.Is(err, os.ErrNotExist) {
			return &protocol.CustomActions{Present: false}, nil
		}
		if err != nil {
			return &protocol.CustomActions{
				Present:   true,
				LoadError: err.Error(),
			}, nil
		}
		src = data
	}

	gen, err := e.buildGeneration(ctx, string(src), e.minInterval, true)
	if err != nil {
		return &protocol.CustomActions{
			Present:   true,
			LoadError: err.Error(),
		}, nil
	}
	summary := gen.protoSummary()
	gen.close()
	return summary, nil
}

// Sync checks whether ScriptPath appeared, disappeared, or changed mtime/size on
// disk (or reloads unconditionally when force is true). Generation compilation
// runs under the engine's own lifecycle context (bounded by stepTimeout) rather
// than an individual RPC caller's context so a cancelled client request can
// never tear down a healthy generation or cache a context error as loadErr.
func (e *Engine) Sync(ctx context.Context, force bool) error {
	if e.scriptPath == "" {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.stateMu.RLock()
	if e.closed {
		e.stateMu.RUnlock()
		return nil
	}
	hasStat := e.hasStat
	lastMod := e.lastModTime
	lastSize := e.lastSize
	wasPresent := e.present
	curGen := e.gen
	e.stateMu.RUnlock()

	if curGen != nil && curGen.poisoned.Load() {
		force = true
	}

	info, err := os.Stat(e.scriptPath)
	if errors.Is(err, os.ErrNotExist) {
		if !wasPresent && hasStat && !force {
			return nil
		}
		e.stateMu.Lock()
		old := e.gen
		e.gen = nil
		e.present = false
		e.loadErr = ""
		e.hasStat = true
		e.lastModTime = time.Time{}
		e.lastSize = 0
		e.stateMu.Unlock()

		if old != nil {
			old.close()
			e.prompts.cancelGeneration(old.id)
			e.notifyChange()
		}
		return nil
	}
	if err != nil {
		e.stateMu.Lock()
		e.present = true
		e.loadErr = err.Error()
		e.stateMu.Unlock()
		return err
	}

	if !force && hasStat && wasPresent && info.ModTime().Equal(lastMod) && info.Size() == lastSize {
		return nil
	}

	data, err := os.ReadFile(e.scriptPath)
	if err != nil {
		e.stateMu.Lock()
		e.present = true
		e.loadErr = err.Error()
		e.stateMu.Unlock()
		return err
	}

	var loadErrStr string
	var nextGen *generation
	gen, berr := e.buildGeneration(e.engineCtx, string(data), e.minInterval, false)
	if berr != nil {
		// If the engine itself is shutting down, abort without closing the previous
		// generation or caching a context cancellation error over the file's mtime/size.
		if e.engineCtx.Err() != nil || errors.Is(berr, context.Canceled) {
			return berr
		}
		loadErrStr = berr.Error()
	} else {
		nextGen = gen
	}

	e.stateMu.Lock()
	if e.closed {
		e.stateMu.Unlock()
		if nextGen != nil {
			nextGen.close()
		}
		return nil
	}
	oldGen := e.gen
	e.gen = nextGen
	e.present = true
	e.loadErr = loadErrStr
	e.hasStat = true
	e.lastModTime = info.ModTime()
	e.lastSize = info.Size()
	e.stateMu.Unlock()

	if oldGen != nil {
		// Close oldGen BEFORE cancelling its open prompts so prompt cancel
		// callbacks see oldGen closed and never resume JS continuations on it.
		oldGen.close()
		e.prompts.cancelGeneration(oldGen.id)
	}
	if nextGen != nil {
		nextGen.startTimers()
	}
	e.notifyChange()
	if loadErrStr != "" {
		e.log.Warn("custom actions failed to load", "path", e.scriptPath, "err", loadErrStr)
		return errors.New(loadErrStr)
	}
	return nil
}

func (e *Engine) notifyChange() {
	if e.onChange != nil {
		e.onChange()
	}
}

// List returns the currently registered custom actions, reloading from disk
// first if reload is true or if actions.js changed mtime.
func (e *Engine) List(ctx context.Context, reload bool) (*protocol.CustomActions, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	_ = e.Sync(ctx, reload)
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	e.stateMu.RLock()
	present := e.present
	loadErr := e.loadErr
	gen := e.gen
	e.stateMu.RUnlock()

	if !present {
		return &protocol.CustomActions{Present: false}, nil
	}
	if gen == nil {
		return &protocol.CustomActions{
			Present:   true,
			LoadError: loadErr,
		}, nil
	}
	out := gen.protoSummary()
	out.LoadError = loadErr
	return out, nil
}

// TopicWanted reports whether the currently loaded actions.js subscribed to
// lifecycle eventName via mako.on(eventName, ...).
func (e *Engine) TopicWanted(eventName string) bool {
	e.stateMu.RLock()
	gen := e.gen
	e.stateMu.RUnlock()
	if gen == nil || gen.poisoned.Load() {
		return false
	}
	return gen.eventSet[eventName]
}

// Emit dispatches a lifecycle event asynchronously to all mako.on(eventName)
// handlers in the active generation.
func (e *Engine) Emit(eventName string, ev LifecycleEvent) {
	e.stateMu.RLock()
	gen := e.gen
	e.stateMu.RUnlock()
	if gen == nil || gen.poisoned.Load() || !gen.eventSet[eventName] {
		return
	}
	ev.Event = eventName
	gen.dispatchEvent(eventName, ev)
}

// Run executes a registered custom action and waits for its sync or async
// handler (including any cross-device mako.input / mako.pick prompts) to settle.
func (e *Engine) Run(ctx context.Context, req *protocol.RunCustomAction) (*protocol.CustomActionResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if req == nil || strings.TrimSpace(req.GetActionId()) == "" {
		return nil, errors.New("custom action id is required")
	}
	_ = e.Sync(ctx, false)

	e.stateMu.RLock()
	present := e.present
	loadErr := e.loadErr
	gen := e.gen
	e.stateMu.RUnlock()

	if !present {
		return nil, errors.New("no custom actions configured (actions.js not found)")
	}
	if loadErr != "" {
		return nil, fmt.Errorf("actions.js error: %s", loadErr)
	}
	if gen == nil {
		return nil, errors.New("custom actions runtime is not available")
	}
	return gen.runAction(ctx, req)
}

// --- Generation & Actor ---

type preludeSummary struct {
	Actions []struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Shortcut    string `json:"shortcut"`
	} `json:"actions"`
	Events   []string `json:"events"`
	TimersMS []int64  `json:"timersMs"`
}

type runOutcome struct {
	valueJSON string
	logs      []string
	err       error
}

type inFlightRun struct {
	runID    string
	seq      uint64 // the order runs were registered in
	actionID string
	kind     string // "action", "event", "timer"
	ctx      context.Context
	claimed  bool
	logs     []string
	settled  bool
	done     chan runOutcome
}

type userTimerEntry struct {
	runID string
	timer *time.Timer
}

type generation struct {
	id          uint64
	engine      *Engine
	rt          *qngg.Runtime
	ctrl        *qngg.Value
	ctx         context.Context
	cancel      context.CancelFunc
	actorDone   chan struct{}
	hostSem     chan struct{}
	poisoned    atomic.Bool
	closeOnce   sync.Once
	timersWG    sync.WaitGroup
	timerCancel context.CancelFunc

	mailboxMu sync.Mutex
	closed    bool
	mailbox   []func()
	mailboxCh chan struct{}

	uTimersMu sync.Mutex
	uTimers   map[int64]*userTimerEntry

	actions   []*protocol.CustomActionInfo
	actionSet map[string]*protocol.CustomActionInfo
	events    []string
	eventSet  map[string]bool
	timers    []time.Duration

	runsMu  sync.Mutex
	runs    map[string]*inFlightRun
	lastRun uint64 // the last run's seq
}

func (e *Engine) newJSRuntime() (*qngg.Runtime, error) {
	return jsrt.New(jsrt.Config{Memory: jsMemoryLimit, Stack: jsStackLimit, CacheDir: e.cacheDir},
		qngg.WithTransform(typescript.Transform))
}

func (e *Engine) buildGeneration(parentCtx context.Context, src string, minInterval time.Duration, checkOnly bool) (_ *generation, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("custom actions runtime trapped: %v", r)
		}
	}()

	rt, err := e.newJSRuntime()
	if err != nil {
		return nil, fmt.Errorf("QuickJS init: %w", err)
	}

	genCtx, genCancel := context.WithCancel(context.Background())
	g := &generation{
		id:        e.nextGenID.Add(1),
		engine:    e,
		rt:        rt,
		ctx:       genCtx,
		cancel:    genCancel,
		actorDone: make(chan struct{}),
		mailboxCh: make(chan struct{}, 1),
		hostSem:   make(chan struct{}, maxConcurrentHostOps),
		uTimers:   map[int64]*userTimerEntry{},
		actionSet: map[string]*protocol.CustomActionInfo{},
		eventSet:  map[string]bool{},
		runs:      map[string]*inFlightRun{},
	}

	ok := false
	defer func() {
		if !ok {
			genCancel()
			if g.ctrl != nil {
				freeQuietly(g.ctrl)
				g.ctrl = nil
			}
			closeQuietly(rt)
			g.rt = nil
		}
	}()

	if err := g.installBindings(minInterval, checkOnly); err != nil {
		return nil, err
	}

	loadTimeout := e.stepTimeout
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	stepCtx, stepCancel := context.WithTimeout(parentCtx, loadTimeout)
	defer stepCancel()

	pVal, err := rt.Eval(stepCtx, preludeJS, qngg.WithFilename("@mako/actions-prelude.js"))
	if err != nil {
		return nil, fmt.Errorf("actions prelude: %w", formatJSError(err))
	}
	freeQuietly(pVal)

	ctrl, err := rt.Eval(stepCtx, "(() => { const c = globalThis.__makoActionsCtrl; delete globalThis.__makoActionsCtrl; return c; })()", qngg.WithFilename("@mako/actions-bind.js"))
	if err != nil {
		return nil, fmt.Errorf("actions prelude bind: %w", formatJSError(err))
	}
	g.ctrl = ctrl

	uVal, err := rt.Eval(stepCtx, src, qngg.WithFilename("actions.js"))
	if err != nil {
		return nil, formatJSError(err)
	}
	freeQuietly(uVal)

	summaryJSON, err := ctrl.InvokeAs[string](stepCtx, "sealAndSummarize")
	if err != nil {
		return nil, formatJSError(err)
	}
	var sum preludeSummary
	if err := json.Unmarshal([]byte(summaryJSON), &sum); err != nil {
		return nil, fmt.Errorf("decode actions summary: %w", err)
	}
	for _, a := range sum.Actions {
		info := &protocol.CustomActionInfo{
			Id:          a.ID,
			Title:       a.Title,
			Description: a.Description,
			Shortcut:    a.Shortcut,
		}
		g.actions = append(g.actions, info)
		g.actionSet[a.ID] = info
	}
	for _, ev := range sum.Events {
		g.events = append(g.events, ev)
		g.eventSet[ev] = true
	}
	for _, ms := range sum.TimersMS {
		g.timers = append(g.timers, time.Duration(ms)*time.Millisecond)
	}

	ok = true
	if checkOnly {
		g.mailboxMu.Lock()
		g.closed = true
		g.mailboxMu.Unlock()
		genCancel()
		freeQuietly(g.ctrl)
		g.ctrl = nil
		closeQuietly(g.rt)
		g.rt = nil
		close(g.actorDone)
		return g, nil
	}
	go g.actorLoop()
	return g, nil
}

func (g *generation) protoSummary() *protocol.CustomActions {
	actions := make([]*protocol.CustomActionInfo, len(g.actions))
	for i, a := range g.actions {
		actions[i] = proto.CloneOf(a)
	}
	events := make([]string, len(g.events))
	copy(events, g.events)
	return &protocol.CustomActions{
		Actions:    actions,
		Present:    true,
		Events:     events,
		TimerCount: uint32(len(g.timers)),
	}
}

func (g *generation) installBindings(minInterval time.Duration, checkOnly bool) error {
	if err := g.rt.Set("__makoValidateAction", func(id, rawShortcut string) (string, error) {
		if err := spec.ValidateActionID(id); err != nil {
			return "", err
		}
		if strings.TrimSpace(rawShortcut) == "" {
			return "", nil
		}
		return spec.ValidateChord(rawShortcut)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoValidateEvent", func(ev string) error {
		return spec.ValidateEvent(ev)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoParseInterval", func(raw string, isNum bool) (int64, error) {
		var d time.Duration
		var err error
		if isNum {
			var f float64
			if uerr := json.Unmarshal([]byte(raw), &f); uerr != nil {
				return 0, fmt.Errorf("invalid mako.every interval %q", raw)
			}
			d, err = spec.ParseInterval(f, minInterval)
		} else {
			d, err = spec.ParseInterval(raw, minInterval)
		}
		if err != nil {
			return 0, err
		}
		return d.Milliseconds(), nil
	}); err != nil {
		return err
	}

	if checkOnly {
		if err := g.rt.Set("__makoRecordLog", func(_, _, _ string) {}); err != nil {
			return err
		}
		if err := g.rt.Set("__makoSettleRun", func(_ string, _ bool, _, _ string) {}); err != nil {
			return err
		}
		if err := g.rt.Set("__makoStartHostOp", func(_, _, op, _ string) error {
			return fmt.Errorf("host operation %q is forbidden during check_only validation", op)
		}); err != nil {
			return err
		}
		if err := g.rt.Set("__makoScheduleTimer", func(_ string, _, _ int64) error {
			return errors.New("timers are forbidden during check_only validation")
		}); err != nil {
			return err
		}
		if err := g.rt.Set("__makoCancelTimer", func(_ int64) {}); err != nil {
			return err
		}
		return nil
	}

	if err := g.rt.Set("__makoRecordLog", func(runID, level, msg string) {
		g.appendRunLog(runID, level, msg)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoSettleRun", func(runID string, ok bool, valueJSON, errMsg string) {
		g.settleRun(runID, ok, valueJSON, errMsg)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoStartHostOp", func(runID, reqID, op, payloadJSON string) error {
		return g.startHostOp(runID, reqID, op, payloadJSON)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoScheduleTimer", func(runID string, timerID, delayMS int64) error {
		return g.scheduleUserTimer(runID, timerID, delayMS)
	}); err != nil {
		return err
	}

	if err := g.rt.Set("__makoCancelTimer", func(timerID int64) {
		g.cancelUserTimer(timerID)
	}); err != nil {
		return err
	}

	return nil
}

func (g *generation) scheduleUserTimer(runID string, timerID, delayMS int64) error {
	run := g.lookupRun(runID)
	if run == nil {
		return errors.New("timer requires an active custom action, event, or timer run")
	}
	if delayMS < 0 {
		delayMS = 0
	}
	d := time.Duration(delayMS) * time.Millisecond

	g.uTimersMu.Lock()
	if prev, ok := g.uTimers[timerID]; ok {
		prev.timer.Stop()
		delete(g.uTimers, timerID)
	}
	if g.ctx.Err() != nil || (run.ctx != nil && run.ctx.Err() != nil) {
		g.uTimersMu.Unlock()
		return nil
	}
	var entry *userTimerEntry
	tm := time.AfterFunc(d, func() {
		g.uTimersMu.Lock()
		if cur, ok := g.uTimers[timerID]; ok && cur == entry {
			delete(g.uTimers, timerID)
		}
		g.uTimersMu.Unlock()

		if g.ctx.Err() != nil || (run.ctx != nil && run.ctx.Err() != nil) {
			return
		}
		g.enqueue(func() {
			if ierr := g.invokeAndDrain("fireUserTimer", runID, timerID); ierr != nil {
				g.settleRun(runID, false, "", ierr.Error())
			}
		})
	})
	entry = &userTimerEntry{runID: runID, timer: tm}
	g.uTimers[timerID] = entry
	g.uTimersMu.Unlock()
	return nil
}

func (g *generation) cancelUserTimer(timerID int64) {
	g.uTimersMu.Lock()
	if entry, ok := g.uTimers[timerID]; ok {
		entry.timer.Stop()
		delete(g.uTimers, timerID)
	}
	g.uTimersMu.Unlock()
}

func (g *generation) cancelRunUserTimers(runID string) {
	if runID == "" {
		return
	}
	g.uTimersMu.Lock()
	for id, entry := range g.uTimers {
		if entry.runID == runID {
			entry.timer.Stop()
			delete(g.uTimers, id)
		}
	}
	g.uTimersMu.Unlock()
}

func (g *generation) cancelAllUserTimers() {
	g.uTimersMu.Lock()
	for id, entry := range g.uTimers {
		entry.timer.Stop()
		delete(g.uTimers, id)
	}
	g.uTimersMu.Unlock()
}

func (g *generation) actorLoop() {
	defer close(g.actorDone)
	defer func() {
		g.cancelAllUserTimers()
		if g.ctrl != nil {
			freeQuietly(g.ctrl)
			g.ctrl = nil
		}
		if g.rt != nil {
			closeQuietly(g.rt)
			g.rt = nil
		}
		g.failAllRuns(errors.New("custom actions runtime stopped"))
	}()

	for {
		g.mailboxMu.Lock()
		if g.closed {
			g.mailboxMu.Unlock()
			return
		}
		batch := g.mailbox
		g.mailbox = nil
		g.mailboxMu.Unlock()

		if len(batch) == 0 {
			select {
			case <-g.ctx.Done():
				return
			case <-g.mailboxCh:
				continue
			}
		}

		for _, fn := range batch {
			if g.poisoned.Load() || g.ctx.Err() != nil {
				break
			}
			fn()
		}
	}
}

// invokeAndDrain invokes a prelude method that returns the __drain() promise and
// awaits it under a bounded CPU step timeout so all ready microtasks execute.
func (g *generation) invokeAndDrain(method string, args ...any) error {
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("QuickJS runtime trap: %v", r)
				g.markPoisoned(err)
			}
		}()
		stepCtx, cancel := context.WithTimeout(g.ctx, g.engine.stepTimeout)
		defer cancel()

		scope := g.rt.Scope()
		defer closeScopeQuietly(scope)

		v, ierr := g.ctrl.Invoke(stepCtx, method, args...)
		if ierr != nil {
			err = ierr
			return
		}
		if v.IsPromise() {
			done, aerr := v.Await(stepCtx)
			if aerr != nil {
				err = aerr
				return
			}
			_ = done
		}
	}()
	if err != nil {
		if errors.Is(err, qngg.ErrInterrupted) || errors.Is(err, qngg.ErrWasmTrap) || errors.Is(err, qngg.ErrRuntimeClosed) {
			g.markPoisoned(err)
		}
		return formatJSError(err)
	}
	return nil
}

func (g *generation) markPoisoned(err error) {
	if g.poisoned.CompareAndSwap(false, true) {
		g.engine.log.Warn("custom actions QuickJS runtime exceeded step budget or trapped; isolating generation", "err", err)
		g.cancelAllUserTimers()
		g.failAllRuns(formatJSError(err))
	}
}

// enqueue appends fn to the generation's actor mailbox without ever blocking,
// preventing self-deadlock even if invoked synchronously from within actorLoop.
func (g *generation) enqueue(fn func()) bool {
	if g.poisoned.Load() {
		return false
	}
	g.mailboxMu.Lock()
	if g.closed || g.poisoned.Load() {
		g.mailboxMu.Unlock()
		return false
	}
	g.mailbox = append(g.mailbox, fn)
	g.mailboxMu.Unlock()

	select {
	case g.mailboxCh <- struct{}{}:
	default:
	}
	return true
}

func (g *generation) pendingMailboxLen() int {
	g.mailboxMu.Lock()
	n := len(g.mailbox)
	g.mailboxMu.Unlock()
	return n
}

func (g *generation) close() {
	g.closeOnce.Do(func() {
		g.mailboxMu.Lock()
		g.closed = true
		g.mailbox = nil
		g.mailboxMu.Unlock()

		g.cancelAllUserTimers()
		if g.timerCancel != nil {
			g.timerCancel()
		}
		g.cancel()
		g.timersWG.Wait()
		<-g.actorDone
	})
}

func (g *generation) startTimers() {
	if len(g.timers) == 0 {
		return
	}
	tCtx, tCancel := context.WithCancel(g.ctx)
	g.timerCancel = tCancel

	for idx, iv := range g.timers {
		timerIdx := idx
		interval := iv
		g.timersWG.Add(1)
		go func() {
			defer g.timersWG.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			var tickCount uint64
			var inFlight atomic.Bool
			for {
				select {
				case <-tCtx.Done():
					return
				case now := <-ticker.C:
					if !inFlight.CompareAndSwap(false, true) {
						continue
					}
					tickCount++
					g.dispatchTimer(tCtx, timerIdx, interval, tickCount, now, func() {
						inFlight.Store(false)
					})
				}
			}
		}()
	}
}

func (g *generation) registerRun(run *inFlightRun, claimGlobal bool) error {
	if claimGlobal {
		if err := g.engine.claimRunID(run.runID); err != nil {
			return err
		}
		run.claimed = true
	}
	g.runsMu.Lock()
	if _, exists := g.runs[run.runID]; exists {
		g.runsMu.Unlock()
		if run.claimed {
			g.engine.releaseRunID(run.runID)
			run.claimed = false
		}
		return &protocol.CodedError{
			Code:    protocol.CodeConflict,
			Message: fmt.Sprintf("custom action run_id %q is already in flight", run.runID),
		}
	}
	g.lastRun++
	run.seq = g.lastRun
	g.runs[run.runID] = run
	g.runsMu.Unlock()
	return nil
}

// cancelRun ends a run that has yet to settle: what it waits for in JavaScript
// is let go, and its handler told.
func (g *generation) cancelRun(runID, why string) {
	g.enqueue(func() {
		_ = g.invokeAndDrain("cancelRun", runID, why)
	})
	g.settleRun(runID, false, "", why)
}

// boundEventRuns cancels the oldest event run while there are more than
// maxEventRuns. A handler may wait for as long as it likes, for a later event
// say, but one that waits for what never comes would be kept for every event.
func (g *generation) boundEventRuns() {
	for {
		var oldest *inFlightRun
		n := 0
		g.runsMu.Lock()
		for _, r := range g.runs {
			if r.kind != "event" {
				continue
			}
			n++
			if oldest == nil || r.seq < oldest.seq {
				oldest = r
			}
		}
		g.runsMu.Unlock()
		if n <= maxEventRuns {
			return
		}
		g.cancelRun(oldest.runID, "cancelled: too many event handlers wait to finish")
	}
}

func (g *generation) lookupRun(runID string) *inFlightRun {
	if runID == "" {
		return nil
	}
	g.runsMu.Lock()
	defer g.runsMu.Unlock()
	r := g.runs[runID]
	if r != nil && r.settled {
		return nil
	}
	return r
}

func (g *generation) appendRunLog(runID, level, msg string) {
	line := msg
	if level != "" && level != "info" {
		line = "[" + level + "] " + msg
	}
	if runID != "" {
		g.runsMu.Lock()
		if r, ok := g.runs[runID]; ok && !r.settled {
			if len(r.logs) < maxRunLogs {
				r.logs = append(r.logs, line)
			}
			kind := r.kind
			g.runsMu.Unlock()
			if kind == "action" {
				return
			}
		} else {
			g.runsMu.Unlock()
		}
	}
	g.engine.log.Info("actions.js", "level", level, "msg", msg)
}

func (g *generation) settleRun(runID string, ok bool, valueJSON, errMsg string) {
	g.runsMu.Lock()
	r, exists := g.runs[runID]
	if !exists || r.settled {
		g.runsMu.Unlock()
		return
	}
	r.settled = true
	claimed := r.claimed
	r.claimed = false
	logs := make([]string, len(r.logs))
	copy(logs, r.logs)
	delete(g.runs, runID)
	g.runsMu.Unlock()

	if claimed {
		g.engine.releaseRunID(runID)
	}
	g.cancelRunUserTimers(runID)
	g.engine.prompts.cancelRun(runID)

	var err error
	if !ok {
		if errMsg == "" {
			errMsg = "custom action failed"
		}
		err = errors.New(errMsg)
		if r.kind != "action" {
			g.engine.log.Warn("actions.js background handler error", "kind", r.kind, "id", r.actionID, "err", errMsg)
		}
	}
	select {
	case r.done <- runOutcome{valueJSON: valueJSON, logs: logs, err: err}:
	default:
	}
}

func (g *generation) failAllRuns(err error) {
	g.runsMu.Lock()
	pending := make([]*inFlightRun, 0, len(g.runs))
	for id, r := range g.runs {
		if !r.settled {
			r.settled = true
			pending = append(pending, r)
		}
		delete(g.runs, id)
	}
	g.runsMu.Unlock()

	for _, r := range pending {
		if r.claimed {
			g.engine.releaseRunID(r.runID)
		}
		g.cancelRunUserTimers(r.runID)
		g.engine.prompts.cancelRun(r.runID)
		select {
		case r.done <- runOutcome{logs: r.logs, err: err}:
		default:
		}
	}
}

func (g *generation) runAction(ctx context.Context, req *protocol.RunCustomAction) (*protocol.CustomActionResult, error) {
	actionID := strings.TrimSpace(req.GetActionId())
	if _, ok := g.actionSet[actionID]; !ok {
		return nil, fmt.Errorf("unknown custom action %q", actionID)
	}
	runID := strings.TrimSpace(req.GetRunId())
	if runID == "" {
		runID = randomHexID("run-")
	}
	nodeID := ""
	if g.engine.host != nil {
		nodeID = g.engine.host.NodeID()
	}
	argsMap := req.GetArgs()
	if argsMap == nil {
		argsMap = map[string]string{}
	}
	ctxPayload, err := json.Marshal(map[string]any{
		"actionId":  actionID,
		"runId":     runID,
		"nodeId":    nodeID,
		"sessionId": req.GetSessionId(),
		"project":   req.GetProject(),
		"args":      argsMap,
	})
	if err != nil {
		return nil, err
	}

	runCtx := withCallerSessionID(ctx, req.GetSessionId())
	run := &inFlightRun{
		runID:    runID,
		actionID: actionID,
		kind:     "action",
		ctx:      runCtx,
		done:     make(chan runOutcome, 1),
	}
	if err := g.registerRun(run, true); err != nil {
		return nil, err
	}

	if !g.enqueue(func() {
		if ierr := g.invokeAndDrain("startAction", runID, actionID, string(ctxPayload)); ierr != nil {
			g.settleRun(runID, false, "", ierr.Error())
		}
	}) {
		g.settleRun(runID, false, "", "custom actions runtime stopped")
	}

	select {
	case out := <-run.done:
		if out.err != nil {
			return nil, out.err
		}
		return &protocol.CustomActionResult{
			ActionId:  actionID,
			RunId:     runID,
			ValueJson: out.valueJSON,
			Logs:      out.logs,
		}, nil

	case <-ctx.Done():
		g.engine.prompts.cancelRun(runID)
		g.cancelRun(runID, ctx.Err().Error())
		return nil, ctx.Err()

	case <-g.actorDone:
		g.settleRun(runID, false, "", "custom actions runtime reloaded or stopped")
		return nil, errors.New("custom actions runtime reloaded or stopped")
	}
}

func (g *generation) dispatchEvent(eventName string, ev LifecycleEvent) {
	if g.pendingMailboxLen() >= maxQueuedBackgroundEvents {
		g.engine.log.Warn("dropping custom actions lifecycle event; actor queue full", "event", eventName)
		return
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	evCtx := g.ctx
	if sid := strings.TrimSpace(ev.SessionID); sid != "" {
		localNode := ""
		if g.engine.host != nil {
			localNode = g.engine.host.NodeID()
		}
		if ev.NodeID == "" || ev.NodeID == localNode {
			evCtx = withCallerSessionID(evCtx, sid)
		}
	}
	runID := randomHexID("ev-")
	run := &inFlightRun{
		runID:    runID,
		actionID: eventName,
		kind:     "event",
		ctx:      evCtx,
		done:     make(chan runOutcome, 1),
	}
	if err := g.registerRun(run, false); err != nil {
		return
	}
	g.boundEventRuns()
	if !g.enqueue(func() {
		if ierr := g.invokeAndDrain("startEvent", runID, eventName, string(payload)); ierr != nil {
			g.settleRun(runID, false, "", ierr.Error())
		}
	}) {
		g.settleRun(runID, false, "", "stopped")
	}
}

func (g *generation) dispatchTimer(tCtx context.Context, idx int, iv time.Duration, tick uint64, firedAt time.Time, onDone func()) {
	payload, err := json.Marshal(map[string]any{
		"intervalMs": iv.Milliseconds(),
		"tick":       tick,
		"firedAtMs":  firedAt.UnixMilli(),
	})
	if err != nil {
		onDone()
		return
	}
	runID := randomHexID("tm-")
	run := &inFlightRun{
		runID:    runID,
		actionID: fmt.Sprintf("every[%d]", idx),
		kind:     "timer",
		ctx:      tCtx,
		done:     make(chan runOutcome, 1),
	}
	if err := g.registerRun(run, false); err != nil {
		onDone()
		return
	}

	go func() {
		defer onDone()
		select {
		case <-run.done:
		case <-tCtx.Done():
			g.settleRun(runID, false, "", "timer stopped")
		case <-g.actorDone:
			g.settleRun(runID, false, "", "runtime stopped")
		}
	}()

	if !g.enqueue(func() {
		if ierr := g.invokeAndDrain("startTimer", runID, idx, string(payload)); ierr != nil {
			g.settleRun(runID, false, "", ierr.Error())
		}
	}) {
		g.settleRun(runID, false, "", "stopped")
	}
}

func (g *generation) openManagedPrompt(run *inFlightRun, p *protocol.ActionPrompt, deliver func(ok bool, res any, opErr error)) error {
	var timeoutMu sync.Mutex
	var timeoutTimer *time.Timer
	stopTimeout := func() {
		timeoutMu.Lock()
		tm := timeoutTimer
		timeoutTimer = nil
		timeoutMu.Unlock()
		if tm != nil {
			tm.Stop()
		}
	}

	promptID, err := g.engine.prompts.openPrompt(g.id, p, func(out promptOutcome) {
		stopTimeout()
		deliver(true, out, nil)
	})
	if err != nil {
		return err
	}

	if run.kind != "action" && g.engine.bgPromptTimeout > 0 {
		timeoutMu.Lock()
		timeoutTimer = time.AfterFunc(g.engine.bgPromptTimeout, func() {
			g.engine.prompts.cancelPrompt(promptID)
		})
		timeoutMu.Unlock()
	}
	return nil
}

func (g *generation) startHostOp(runID, reqID, op, payloadJSON string) error {
	run := g.lookupRun(runID)
	if run == nil {
		return errors.New("host operation requires an active custom action, event, or timer run")
	}
	opCtx := g.ctx
	if run.ctx != nil {
		opCtx = run.ctx
	}
	actionID := run.actionID
	nodeID := ""
	if g.engine.host != nil {
		nodeID = g.engine.host.NodeID()
	}

	deliver := func(ok bool, res any, opErr error) {
		var valJSON, errMsg string
		if ok && opErr == nil {
			b, merr := json.Marshal(res)
			if merr != nil {
				ok = false
				errMsg = merr.Error()
			} else {
				valJSON = string(b)
			}
		} else {
			ok = false
			if opErr != nil {
				errMsg = opErr.Error()
			} else {
				errMsg = "host call failed"
			}
		}
		g.enqueue(func() {
			if ierr := g.invokeAndDrain("resolveHostOp", runID, reqID, ok, valJSON, errMsg); ierr != nil {
				g.settleRun(runID, false, "", ierr.Error())
			}
		})
	}

	switch op {
	case "prompt.input":
		var req struct {
			Title        string `json:"title"`
			Prompt       string `json:"prompt"`
			Placeholder  string `json:"placeholder"`
			DefaultValue string `json:"defaultValue"`
		}
		if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
			return err
		}
		return g.openManagedPrompt(run, &protocol.ActionPrompt{
			NodeId:       nodeID,
			ActionId:     actionID,
			RunId:        runID,
			Kind:         protocol.ActionPromptKindInput,
			Title:        req.Title,
			Prompt:       req.Prompt,
			Placeholder:  req.Placeholder,
			DefaultValue: req.DefaultValue,
		}, deliver)

	case "prompt.pick":
		var req struct {
			Title       string `json:"title"`
			Prompt      string `json:"prompt"`
			Placeholder string `json:"placeholder"`
			Items       []struct {
				ID          string `json:"id"`
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
			return err
		}
		items := make([]*protocol.ActionPromptItem, len(req.Items))
		for i, it := range req.Items {
			items[i] = &protocol.ActionPromptItem{
				Id:          it.ID,
				Label:       it.Label,
				Description: it.Description,
			}
		}
		return g.openManagedPrompt(run, &protocol.ActionPrompt{
			NodeId:      nodeID,
			ActionId:    actionID,
			RunId:       runID,
			Kind:        protocol.ActionPromptKindPick,
			Title:       req.Title,
			Prompt:      req.Prompt,
			Placeholder: req.Placeholder,
			Items:       items,
		}, deliver)

	case "sessions.list", "sessions.open", "sessions.send", "sessions.rename":
		go func() {
			if g.engine.host == nil {
				deliver(false, nil, errors.New("mako.sessions host is not configured"))
				return
			}
			select {
			case g.hostSem <- struct{}{}:
			case <-opCtx.Done():
				deliver(false, nil, opCtx.Err())
				return
			}
			defer func() { <-g.hostSem }()

			switch op {
			case "sessions.list":
				list, err := g.engine.host.ListSessions(opCtx)
				if list == nil {
					list = []SessionSummary{}
				}
				deliver(err == nil, list, err)

			case "sessions.open":
				var req OpenSessionRequest
				if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
					deliver(false, nil, err)
					return
				}
				sum, err := g.engine.host.OpenSession(opCtx, req)
				deliver(err == nil, sum, err)

			case "sessions.send":
				var req SendSessionRequest
				if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
					deliver(false, nil, err)
					return
				}
				sum, err := g.engine.host.SendSession(opCtx, req)
				deliver(err == nil, sum, err)

			case "sessions.rename":
				var req struct {
					SessionID string `json:"sessionId"`
					Name      string `json:"name"`
				}
				if err := json.Unmarshal([]byte(payloadJSON), &req); err != nil {
					deliver(false, nil, err)
					return
				}
				sum, err := g.engine.host.RenameSession(opCtx, req.SessionID, req.Name)
				deliver(err == nil, sum, err)
			}
		}()
		return nil

	default:
		return fmt.Errorf("unknown host op %q", op)
	}
}

func formatJSError(err error) error {
	if err == nil {
		return nil
	}
	if jsErr, ok := errors.AsType[*qngg.Error](err); ok {
		if jsErr.Name == "" {
			return errors.New(jsErr.Message)
		}
		return fmt.Errorf("%s: %s", jsErr.Name, jsErr.Message)
	}
	return err
}

func closeScopeQuietly(s *qngg.Scope) {
	defer func() { _ = recover() }()
	s.Close()
}

func freeQuietly(v *qngg.Value) {
	defer func() { _ = recover() }()
	v.Free()
}

func closeQuietly(rt *qngg.Runtime) {
	defer func() { _ = recover() }()
	_ = rt.Close()
}
