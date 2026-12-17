package agentstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

var (
	homunVTSessions  = []string{"s1", "s2"}
	homunParSessions = []string{"s1", "s2"}
	homunAgents      = []string{"claude", "codex"}
	homunTitles      = []string{"", "T1", "T2", "T3"}
	homunTargetIDs   = []string{"b1", "b2", "b3", "b4", "b5", "ui-1", "ui-2", "ui-3", "ui-4"}
	homunParents     = []string{"", "main", "sidebar"}
	homunSizes       = []string{"S", "M", "L"}
	homunTrees       = []json.RawMessage{
		homunMakeTree(0),
		homunMakeTree(1),
		homunMakeTree(2),
		homunMakeTree(3),
	}
)

func homunMakeTree(variant int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"kind":"column","children":[`+
			`{"kind":"text","key":"q","text":"Version v%d"},`+
			`{"kind":"select","key":"size","value":"M","options":["S","M","L"]},`+
			`{"kind":"button","key":"send","text":"Send","onTap":["submit","v%d"]}`+
			`]}`, variant, variant))
}

func homunExpectedMsg(variant int) string {
	return fmt.Sprintf(`["submit","v%d"]`, variant)
}

func homunModelRateTake(times []time.Time, now time.Time, limit int, window time.Duration) ([]time.Time, bool) {
	i := 0
	for i < len(times) && now.Sub(times[i]) > window {
		i++
	}
	if i > 0 {
		times = times[i:]
	}
	if len(times) >= limit {
		return times, false
	}
	return append(times, now), true
}

func homunRecordMaxInFlight(inFlight, maxInFlight *atomic.Int32) {
	n := inFlight.Add(1)
	for {
		cur := maxInFlight.Load()
		if n <= cur || maxInFlight.CompareAndSwap(cur, n) {
			break
		}
	}
}

type homunBlockSnap struct {
	Name      string
	SessionID string
	Agent     string
	Title     string
	Document  string
	Parent    string
	Index     int32
	Size      float64
}

func homunSnapList(list []*protocol.AgentBlock) []homunBlockSnap {
	out := make([]homunBlockSnap, len(list))
	for i, b := range list {
		out[i] = homunBlockSnap{
			Name:      b.GetName(),
			SessionID: b.GetSessionId(),
			Agent:     b.GetAgent(),
			Title:     b.GetTitle(),
			Document:  b.GetDocument(),
			Parent:    b.GetParent(),
			Index:     b.GetIndex(),
			Size:      b.GetSize(),
		}
	}
	return out
}

func homunVerifyEventJSON(session, text, wantSession, wantBlock, wantID, wantSize string, wantVariant int) error {
	if session != wantSession {
		return fmt.Errorf("Event session = %q, want %q", session, wantSession)
	}
	if strings.Contains(text, "\n") {
		return fmt.Errorf("Event JSON contains newline: %q", text)
	}
	var ev Event
	if err := json.Unmarshal([]byte(text), &ev); err != nil {
		return fmt.Errorf("Event JSON unmarshal failed: %w (%q)", err, text)
	}
	if ev.Block != wantBlock || ev.ID != wantID || ev.Node != "/send" || ev.Kind != protocol.UiTap {
		return fmt.Errorf("Event header mismatch: got=%+v want=(%s,%s,/send,%s)", ev, wantBlock, wantID, protocol.UiTap)
	}
	if string(ev.Message) != homunExpectedMsg(wantVariant) {
		return fmt.Errorf("Event message = %s, want %s", ev.Message, homunExpectedMsg(wantVariant))
	}
	if ev.Value != nil {
		return fmt.Errorf("Event tap carried non-nil value: %q", *ev.Value)
	}
	if ev.Values["/size"] != wantSize {
		return fmt.Errorf("Event values[/size] = %q, want %q", ev.Values["/size"], wantSize)
	}
	return nil
}

// ============================================================================
// 1. Virtual-Time Stateful Test (synctest + Watch coalescing + Rate Limits)
// ============================================================================

type vtWatcher struct {
	id     int
	name   string
	cancel context.CancelFunc
	done   chan error

	mu       sync.Mutex
	updates  []*protocol.BlockUpdate
	err      error
	finished bool
}

func (w *vtWatcher) snapshot() (updates []*protocol.BlockUpdate, err error, finished bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.updates), w.err, w.finished
}

type vtSUT struct {
	store *Store

	notifyInFlight    atomic.Int32
	notifyMaxInFlight atomic.Int32
	notifyCalls       atomic.Int64
	afterShutdown     atomic.Bool
	notifyAfterShut   atomic.Bool

	snapMu     sync.Mutex
	lastNotify []homunBlockSnap

	watchMu  sync.Mutex
	nextWID  int
	watchers map[int]*vtWatcher

	// Observation flags recorded across steps & invariant checks.
	sawNotifyCausal     bool
	sawWatchCoalesce    bool
	sawWatchGone        bool
	sawShutdownNoNotify bool
}

func newVTSUT() *vtSUT {
	sut := &vtSUT{
		watchers: map[int]*vtWatcher{},
	}
	sut.store = New(func() {
		homunRecordMaxInFlight(&sut.notifyInFlight, &sut.notifyMaxInFlight)
		defer sut.notifyInFlight.Add(-1)
		if sut.afterShutdown.Load() {
			sut.notifyAfterShut.Store(true)
		}
		snap := homunSnapList(sut.store.List())
		sut.snapMu.Lock()
		sut.lastNotify = snap
		sut.snapMu.Unlock()
		sut.notifyCalls.Add(1)
	})
	return sut
}

func (s *vtSUT) startWatch(name string) (*vtWatcher, error) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &vtWatcher{
		name:   name,
		cancel: cancel,
		done:   make(chan error, 1),
	}
	go func() {
		err := s.store.Watch(ctx, name, func(u *protocol.BlockUpdate) error {
			w.mu.Lock()
			w.updates = append(w.updates, u)
			w.mu.Unlock()
			return nil
		})
		w.mu.Lock()
		w.err = err
		w.finished = true
		w.mu.Unlock()
		w.done <- err
		close(w.done)
	}()
	synctest.Wait()

	s.watchMu.Lock()
	s.nextWID++
	w.id = s.nextWID
	s.watchers[w.id] = w
	s.watchMu.Unlock()
	return w, nil
}

func (s *vtSUT) stopWatch(wid int) (*vtWatcher, error) {
	s.watchMu.Lock()
	w := s.watchers[wid]
	s.watchMu.Unlock()
	if w == nil {
		return nil, nil
	}
	w.cancel()
	<-w.done
	synctest.Wait()
	return w, nil
}

func (s *vtSUT) close() {
	s.watchMu.Lock()
	ws := make([]*vtWatcher, 0, len(s.watchers))
	for _, w := range s.watchers {
		ws = append(ws, w)
	}
	s.watchMu.Unlock()
	for _, w := range ws {
		w.cancel()
	}
	for _, w := range ws {
		<-w.done
	}
	s.store.Shutdown()
	s.afterShutdown.Store(true)
	synctest.Wait()
}

type vtBlock struct {
	Name          string
	Session       string
	ID            string
	Agent         string
	Title         string
	Place         Place
	TreeVariant   int
	LastMutatedAt time.Time
	UpdateTimes   []time.Time
	EventTimes    []time.Time
}

type vtWatchModel struct {
	Name              string
	Canceled          bool
	BlockEverClosed   bool
	ClosedAt          time.Time
	UpdatesWhileLive  int
	SawBurstWhileLive bool
}

type vtModel struct {
	Now              time.Time
	Blocks           map[string]*vtBlock
	Order            []string
	Shutdown         bool
	NotifyExpected   bool
	NotifyAtShutdown int64

	ActiveWatches stateful.Bundle[int]
	Watches       map[int]*vtWatchModel

	SessionWasAtCap     map[string]bool
	HitUpdateRateLimit  map[string]bool
	HitEventRateLimit   map[string]bool
	SawCapReject        bool
	SawUpdateAtCap      bool
	SawCloseFreedSlot   bool
	SawDuplicateReject  bool
	SawAutoID           bool
	SawCrossSessionIso  bool
	SawUpdateRateReject bool
	SawUpdateRateRefill bool
	SawEventRateReject  bool
	SawEventRateRefill  bool
	SawShutdownMutation bool
}

func newVTModel() vtModel {
	return vtModel{
		Now:                time.Now(),
		Blocks:             map[string]*vtBlock{},
		Watches:            map[int]*vtWatchModel{},
		SessionWasAtCap:    map[string]bool{},
		HitUpdateRateLimit: map[string]bool{},
		HitEventRateLimit:  map[string]bool{},
	}
}

func (m *vtModel) sessionCount(session string) int {
	n := 0
	for _, b := range m.Blocks {
		if b.Session == session {
			n++
		}
	}
	return n
}

func (m *vtModel) hasOtherSessionBlocks(session string) bool {
	for _, b := range m.Blocks {
		if b.Session != session {
			return true
		}
	}
	return false
}

func (m *vtModel) nextAutoID(session string) string {
	for i := 1; ; i++ {
		id := fmt.Sprintf("ui-%d", i)
		if _, taken := m.Blocks[Name(session, id)]; !taken {
			return id
		}
	}
}

func (m *vtModel) expectedList() []homunBlockSnap {
	out := make([]homunBlockSnap, len(m.Order))
	for i, name := range m.Order {
		b := m.Blocks[name]
		out[i] = homunBlockSnap{
			Name:      b.Name,
			SessionID: b.Session,
			Agent:     b.Agent,
			Title:     b.Title,
			Document:  b.Place.Document,
			Parent:    b.Place.Parent,
			Index:     int32(b.Place.Index),
			Size:      b.Place.Size,
		}
	}
	return out
}

func (m *vtModel) removeOrder(name string) {
	idx := slices.Index(m.Order, name)
	if idx >= 0 {
		m.Order = slices.Delete(m.Order, idx, idx+1)
	}
}

func (m *vtModel) markBlockClosed(name string) {
	for _, wm := range m.Watches {
		if wm.Name == name && !wm.Canceled {
			wm.BlockEverClosed = true
			wm.ClosedAt = m.Now
		}
	}
}

func (m *vtModel) markNotifyTrigger() {
	if !m.Shutdown {
		m.NotifyExpected = true
	} else {
		m.SawShutdownMutation = true
	}
}

func TestAgentStoreVirtualTimeStatefulHomun(t *testing.T) {
	type showArgs struct {
		Session     string
		Agent       string
		ID          string
		Title       string
		TreeVariant int
	}
	type showRes struct {
		ID  string
		Err error
	}
	type updateArgs struct {
		Session     string
		ID          string
		HasTitle    bool
		Title       string
		TreeVariant int
		Burst       int
	}
	type updateStepRes struct {
		Errs []error
	}
	type eventArgs struct {
		Session string
		ID      string
		BadNode bool
		SizeVal string
		Burst   int
	}
	type eventCallRes struct {
		Session string
		Text    string
		Err     error
	}
	type placeArgs struct {
		Session string
		ID      string
		Place   Place
	}
	type closeArgs struct {
		Session string
		ID      string
	}
	type startWatchRes struct {
		WID         int
		InitUpdates []*protocol.BlockUpdate
		InitErr     error
		InitDone    bool
	}
	type stopWatchRes struct {
		Updates []*protocol.BlockUpdate
		Err     error
	}
	type snapCheckRes struct {
		List            []homunBlockSnap
		Has             map[string]bool
		Props           map[string]bool
		MissingWatchErr error
	}

	sessGen := gen.OneOf(homunVTSessions...)
	agentGen := gen.OneOf(homunAgents...)
	titleGen := gen.OneOf(homunTitles...)
	showIDGen := gen.Weighted(
		gen.Weight(45, gen.Const("")),
		gen.Weight(55, gen.OneOf("b1", "b2", "b3", "b4", "b5")),
	)
	targetIDGen := gen.OneOf(homunTargetIDs...)
	treeVarGen := gen.IntRange(0, len(homunTrees)-1)

	showArgsGen := homun.Custom(func(s *homun.Source) showArgs {
		return showArgs{
			Session:     s.Draw(sessGen),
			Agent:       s.Draw(agentGen),
			ID:          s.Draw(showIDGen),
			Title:       s.Draw(titleGen),
			TreeVariant: s.Draw(treeVarGen),
		}
	})
	updateArgsGen := homun.Custom(func(s *homun.Source) updateArgs {
		return updateArgs{
			Session:     s.Draw(sessGen),
			ID:          s.Draw(targetIDGen),
			HasTitle:    s.Draw(gen.Bool()),
			Title:       s.Draw(titleGen),
			TreeVariant: s.Draw(treeVarGen),
			Burst: s.Draw(gen.Weighted(
				gen.Weight(40, gen.Const(1)),
				gen.Weight(60, gen.IntRange(6, updatesPerSecond+2)),
			)),
		}
	})
	eventArgsGen := homun.Custom(func(s *homun.Source) eventArgs {
		return eventArgs{
			Session: s.Draw(sessGen),
			ID:      s.Draw(targetIDGen),
			BadNode: s.Draw(gen.Weighted(gen.Weight(90, gen.Const(false)), gen.Weight(10, gen.Const(true)))),
			SizeVal: s.Draw(gen.OneOf(homunSizes...)),
			Burst: s.Draw(gen.Weighted(
				gen.Weight(35, gen.Const(1)),
				gen.Weight(65, gen.IntRange(14, eventsPerSecond+3)),
			)),
		}
	})
	placeArgsGen := homun.Custom(func(s *homun.Source) placeArgs {
		return placeArgs{
			Session: s.Draw(sessGen),
			ID:      s.Draw(targetIDGen),
			Place: Place{
				Document: s.Draw(gen.OneOf("", "doc-1")),
				Parent:   s.Draw(gen.OneOf(homunParents...)),
				Index:    s.Draw(gen.IntRange(-1, 3)),
				Size:     s.Draw(gen.OneOf(0.0, 240.0, 360.0)),
			},
		}
	})
	closeArgsGen := homun.Custom(func(s *homun.Source) closeArgs {
		return closeArgs{
			Session: s.Draw(sessGen),
			ID:      s.Draw(targetIDGen),
		}
	})
	advanceGen := gen.OneOf(
		50*time.Millisecond,
		Updates,
		250*time.Millisecond,
		time.Second,
		time.Second+time.Millisecond,
		1500*time.Millisecond,
	)

	showRule := stateful.StaticRule("Show", 42, showArgsGen,
		func(sut *vtSUT, a showArgs) showRes {
			id, err := sut.store.Show(a.Session, a.Agent, a.ID, a.Title, homunTrees[a.TreeVariant])
			return showRes{ID: id, Err: err}
		},
		func(m *vtModel, a showArgs, got showRes) error {
			sessN := m.sessionCount(a.Session)
			if sessN >= MaxPerSession {
				if got.Err == nil {
					return fmt.Errorf("Show(%s,%q) succeeded at MaxPerSession=%d (id=%q)", a.Session, a.ID, MaxPerSession, got.ID)
				}
				m.SawCapReject = true
				return nil
			}
			expID := a.ID
			if expID == "" {
				expID = m.nextAutoID(a.Session)
			}
			name := Name(a.Session, expID)
			if _, exists := m.Blocks[name]; exists {
				if got.Err == nil {
					return fmt.Errorf("Show(%s,%q) succeeded for already-shown block", a.Session, expID)
				}
				m.SawDuplicateReject = true
				return nil
			}
			if got.Err != nil || got.ID != expID {
				return fmt.Errorf("Show(%s,%q) = (%q, %v), want (%q, nil)", a.Session, a.ID, got.ID, got.Err, expID)
			}
			m.Blocks[name] = &vtBlock{
				Name:          name,
				Session:       a.Session,
				ID:            expID,
				Agent:         a.Agent,
				Title:         a.Title,
				TreeVariant:   a.TreeVariant,
				LastMutatedAt: m.Now,
			}
			m.Order = append(m.Order, name)
			if a.ID == "" {
				m.SawAutoID = true
			}
			if m.SessionWasAtCap[a.Session] {
				m.SawCloseFreedSlot = true
				delete(m.SessionWasAtCap, a.Session)
			}
			for _, wm := range m.Watches {
				if wm.Name == name && !wm.Canceled {
					wm.UpdatesWhileLive++
					wm.ClosedAt = time.Time{}
				}
			}
			m.markNotifyTrigger()
			return nil
		},
	)

	// Prefer targeting an existing block (and rate-limited blocks for refill checks)
	// when available so rate limits, updates-at-cap, and Watch coalescing get heavy
	// exercise, while still allowing cross-session misses.
	updateRule := stateful.Rule("Update", 24,
		func(m vtModel) homun.Gen[updateArgs] {
			if len(m.Order) == 0 {
				return updateArgsGen
			}
			var rateLimited []string
			for _, name := range m.Order {
				if m.HitUpdateRateLimit[name] {
					rateLimited = append(rateLimited, name)
				}
			}
			pickName := func(pool []string) homun.Gen[updateArgs] {
				return homun.Custom(func(s *homun.Source) updateArgs {
					name := s.Draw(gen.OneOf(pool...))
					b := m.Blocks[name]
					return updateArgs{
						Session:     b.Session,
						ID:          b.ID,
						HasTitle:    s.Draw(gen.Bool()),
						Title:       s.Draw(titleGen),
						TreeVariant: s.Draw(treeVarGen),
						Burst: s.Draw(gen.Weighted(
							gen.Weight(35, gen.Const(1)),
							gen.Weight(65, gen.IntRange(6, updatesPerSecond+2)),
						)),
					}
				})
			}
			if len(rateLimited) > 0 {
				return gen.Weighted(
					gen.Weight(40, pickName(rateLimited)),
					gen.Weight(45, pickName(m.Order)),
					gen.Weight(15, updateArgsGen),
				)
			}
			return gen.Weighted(
				gen.Weight(85, pickName(m.Order)),
				gen.Weight(15, updateArgsGen),
			)
		},
		func(sut *vtSUT, a updateArgs) updateStepRes {
			errs := make([]error, a.Burst)
			var titlePtr *string
			if a.HasTitle {
				title := a.Title
				titlePtr = &title
			}
			for i := range a.Burst {
				variant := (a.TreeVariant + i) % len(homunTrees)
				errs[i] = sut.store.Update(a.Session, a.ID, titlePtr, homunTrees[variant])
			}
			return updateStepRes{Errs: errs}
		},
		func(m *vtModel, a updateArgs, got updateStepRes) error {
			name := Name(a.Session, a.ID)
			b, exists := m.Blocks[name]
			if !exists {
				for i, err := range got.Errs {
					if err == nil {
						return fmt.Errorf("Update(%s,%q)[%d] succeeded on missing block", a.Session, a.ID, i)
					}
				}
				if m.hasOtherSessionBlocks(a.Session) {
					m.SawCrossSessionIso = true
				}
				return nil
			}
			sessAtCap := m.sessionCount(a.Session) == MaxPerSession
			acceptedDistinct := 0
			for i, err := range got.Errs {
				variant := (a.TreeVariant + i) % len(homunTrees)
				nextTimes, allowed := homunModelRateTake(b.UpdateTimes, m.Now, updatesPerSecond, time.Second)
				b.UpdateTimes = nextTimes
				if !allowed {
					if err == nil {
						return fmt.Errorf("Update(%s,%q)[%d] exceeded rate limit (%d/s)", a.Session, a.ID, i, updatesPerSecond)
					}
					m.SawUpdateRateReject = true
					m.HitUpdateRateLimit[name] = true
					continue
				}
				if err != nil {
					return fmt.Errorf("Update(%s,%q)[%d] unexpected error: %v", a.Session, a.ID, i, err)
				}
				changedTree := variant != b.TreeVariant
				changedTitle := a.HasTitle && a.Title != b.Title
				b.TreeVariant = variant
				if changedTitle {
					b.Title = a.Title
					m.markNotifyTrigger()
				}
				if changedTree || changedTitle {
					b.LastMutatedAt = m.Now
					acceptedDistinct++
				}
				if sessAtCap {
					m.SawUpdateAtCap = true
				}
				if m.HitUpdateRateLimit[name] {
					m.SawUpdateRateRefill = true
				}
			}
			if acceptedDistinct > 0 {
				for _, wm := range m.Watches {
					if wm.Name == name && !wm.Canceled {
						wm.UpdatesWhileLive += acceptedDistinct
						if acceptedDistinct >= 4 {
							wm.SawBurstWhileLive = true
						}
					}
				}
			}
			return nil
		},
	)

	eventRule := stateful.Rule("Event", 22,
		func(m vtModel) homun.Gen[eventArgs] {
			if len(m.Order) == 0 {
				return eventArgsGen
			}
			var rateLimited []string
			for _, name := range m.Order {
				if m.HitEventRateLimit[name] {
					rateLimited = append(rateLimited, name)
				}
			}
			pickName := func(pool []string) homun.Gen[eventArgs] {
				return homun.Custom(func(s *homun.Source) eventArgs {
					name := s.Draw(gen.OneOf(pool...))
					b := m.Blocks[name]
					return eventArgs{
						Session: b.Session,
						ID:      b.ID,
						BadNode: s.Draw(gen.Weighted(gen.Weight(90, gen.Const(false)), gen.Weight(10, gen.Const(true)))),
						SizeVal: s.Draw(gen.OneOf(homunSizes...)),
						Burst: s.Draw(gen.Weighted(
							gen.Weight(30, gen.Const(1)),
							gen.Weight(70, gen.IntRange(14, eventsPerSecond+3)),
						)),
					}
				})
			}
			if len(rateLimited) > 0 {
				return gen.Weighted(
					gen.Weight(40, pickName(rateLimited)),
					gen.Weight(45, pickName(m.Order)),
					gen.Weight(15, eventArgsGen),
				)
			}
			return gen.Weighted(
				gen.Weight(85, pickName(m.Order)),
				gen.Weight(15, eventArgsGen),
			)
		},
		func(sut *vtSUT, a eventArgs) []eventCallRes {
			res := make([]eventCallRes, a.Burst)
			node := "/send"
			if a.BadNode {
				node = "/q"
			}
			name := Name(a.Session, a.ID)
			for i := range a.Burst {
				sess, txt, err := sut.store.Event(&protocol.BlockEvent{
					Block:  name,
					Node:   node,
					Kind:   protocol.UiTap,
					Values: map[string]string{"/size": a.SizeVal},
				})
				res[i] = eventCallRes{Session: sess, Text: txt, Err: err}
			}
			return res
		},
		func(m *vtModel, a eventArgs, got []eventCallRes) error {
			name := Name(a.Session, a.ID)
			b, exists := m.Blocks[name]
			if !exists {
				for i, r := range got {
					if r.Err == nil {
						return fmt.Errorf("Event(%s)[%d] succeeded on missing block", name, i)
					}
				}
				return nil
			}
			for i, r := range got {
				nextTimes, allowed := homunModelRateTake(b.EventTimes, m.Now, eventsPerSecond, time.Second)
				b.EventTimes = nextTimes
				if !allowed {
					if r.Err == nil {
						return fmt.Errorf("Event(%s)[%d] exceeded rate limit (%d/s)", name, i, eventsPerSecond)
					}
					m.SawEventRateReject = true
					m.HitEventRateLimit[name] = true
					continue
				}
				if a.BadNode {
					if r.Err == nil {
						return fmt.Errorf("Event(%s)[%d] on non-action node /q succeeded", name, i)
					}
					continue
				}
				if r.Err != nil {
					return fmt.Errorf("Event(%s)[%d] unexpected error: %v", name, i, r.Err)
				}
				if err := homunVerifyEventJSON(r.Session, r.Text, a.Session, name, a.ID, a.SizeVal, b.TreeVariant); err != nil {
					return fmt.Errorf("Event(%s)[%d]: %w", name, i, err)
				}
				if m.HitEventRateLimit[name] {
					m.SawEventRateRefill = true
				}
			}
			return nil
		},
	)

	placeRule := stateful.StaticRule("Place", 6, placeArgsGen,
		func(sut *vtSUT, a placeArgs) error {
			return sut.store.Place(a.Session, a.ID, a.Place)
		},
		func(m *vtModel, a placeArgs, err error) error {
			name := Name(a.Session, a.ID)
			b, exists := m.Blocks[name]
			if !exists {
				if err == nil {
					return fmt.Errorf("Place(%s,%q) succeeded on missing block", a.Session, a.ID)
				}
				if m.hasOtherSessionBlocks(a.Session) {
					m.SawCrossSessionIso = true
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Place(%s,%q) unexpected error: %v", a.Session, a.ID, err)
			}
			b.Place = a.Place
			m.markNotifyTrigger()
			return nil
		},
	)

	closeRule := stateful.Rule("Close", 9,
		func(m vtModel) homun.Gen[closeArgs] {
			if len(m.Order) == 0 {
				return closeArgsGen
			}
			liveCloseGen := homun.Custom(func(s *homun.Source) closeArgs {
				name := s.Draw(gen.OneOf(m.Order...))
				b := m.Blocks[name]
				return closeArgs{Session: b.Session, ID: b.ID}
			})
			return gen.Weighted(
				gen.Weight(75, liveCloseGen),
				gen.Weight(25, closeArgsGen),
			)
		},
		func(sut *vtSUT, a closeArgs) error {
			return sut.store.Close(a.Session, a.ID)
		},
		func(m *vtModel, a closeArgs, err error) error {
			name := Name(a.Session, a.ID)
			if _, exists := m.Blocks[name]; !exists {
				if err == nil {
					return fmt.Errorf("Close(%s,%q) succeeded on missing block", a.Session, a.ID)
				}
				if m.hasOtherSessionBlocks(a.Session) {
					m.SawCrossSessionIso = true
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Close(%s,%q) unexpected error: %v", a.Session, a.ID, err)
			}
			if m.sessionCount(a.Session) == MaxPerSession {
				m.SessionWasAtCap[a.Session] = true
			}
			delete(m.Blocks, name)
			m.removeOrder(name)
			if m.hasOtherSessionBlocks(a.Session) {
				m.SawCrossSessionIso = true
			}
			m.markBlockClosed(name)
			m.markNotifyTrigger()
			return nil
		},
	)

	closeSessionRule := stateful.StaticRule("CloseSession", 4, sessGen,
		func(sut *vtSUT, sess string) struct{} {
			sut.store.CloseSession(sess)
			return struct{}{}
		},
		func(m *vtModel, sess string, _ struct{}) error {
			if m.sessionCount(sess) == MaxPerSession {
				m.SessionWasAtCap[sess] = true
			}
			removed := 0
			for name, b := range m.Blocks {
				if b.Session == sess {
					delete(m.Blocks, name)
					m.removeOrder(name)
					m.markBlockClosed(name)
					removed++
				}
			}
			if removed > 0 {
				if m.hasOtherSessionBlocks(sess) {
					m.SawCrossSessionIso = true
				}
				m.markNotifyTrigger()
			}
			return nil
		},
	)

	advanceTimeRule := stateful.StaticRule("AdvanceTime", 22, advanceGen,
		func(_ *vtSUT, d time.Duration) time.Time {
			time.Sleep(d)
			synctest.Wait()
			return time.Now()
		},
		func(m *vtModel, d time.Duration, gotNow time.Time) error {
			wantNow := m.Now.Add(d)
			if !gotNow.Equal(wantNow) {
				return fmt.Errorf("virtual clock after sleep(%v) = %v, want %v", d, gotNow, wantNow)
			}
			m.Now = gotNow
			return nil
		},
	)

	startWatchRule := stateful.Rule("StartWatch", 14,
		func(m vtModel) homun.Gen[string] {
			if len(m.Order) == 0 {
				return gen.Const("")
			}
			return gen.OneOf(m.Order...)
		},
		func(sut *vtSUT, name string) startWatchRes {
			w, _ := sut.startWatch(name)
			upds, err, done := w.snapshot()
			return startWatchRes{
				WID:         w.id,
				InitUpdates: upds,
				InitErr:     err,
				InitDone:    done,
			}
		},
		func(m *vtModel, name string, got startWatchRes) error {
			b, ok := m.Blocks[name]
			if !ok {
				return fmt.Errorf("StartWatch called on missing block %q", name)
			}
			if got.InitDone || got.InitErr != nil {
				return fmt.Errorf("StartWatch(%s) exited prematurely: done=%v err=%v", name, got.InitDone, got.InitErr)
			}
			if len(got.InitUpdates) != 1 {
				return fmt.Errorf("StartWatch(%s) initial updates = %d, want 1", name, len(got.InitUpdates))
			}
			u := got.InitUpdates[0]
			if u.GetSeq() != 1 || u.GetTree() == nil || u.GetBlock() != name ||
				u.GetSessionId() != b.Session || u.GetAgent() != b.Agent ||
				u.GetTitle() != b.Title || u.GetGone() {
				return fmt.Errorf("StartWatch(%s) initial update mismatch: %+v (want session=%s agent=%s title=%q)",
					name, u, b.Session, b.Agent, b.Title)
			}
			m.ActiveWatches.Add(got.WID)
			m.Watches[got.WID] = &vtWatchModel{Name: name}
			return nil
		},
		stateful.RuleOpts[vtModel, string]{
			Pre: func(m vtModel, name string) bool {
				return name != "" && m.ActiveWatches.Len() < 3
			},
		},
	)

	stopWatchRule := stateful.BundleRule("StopWatch", 5,
		func(m vtModel) stateful.Bundle[int] { return m.ActiveWatches },
		nil,
		func(sut *vtSUT, wid int, _ struct{}) stopWatchRes {
			w, _ := sut.stopWatch(wid)
			if w == nil {
				return stopWatchRes{}
			}
			upds, err, _ := w.snapshot()
			return stopWatchRes{Updates: upds, Err: err}
		},
		func(m *vtModel, wid int, _ struct{}, got stopWatchRes) error {
			wm := m.Watches[wid]
			if wm == nil {
				return nil
			}
			wm.Canceled = true
			m.ActiveWatches.Remove(wid)
			if !errors.Is(got.Err, context.Canceled) && !errors.Is(got.Err, uiblock.ErrGone) {
				return fmt.Errorf("StopWatch(%s) err = %v, want Canceled or ErrGone", wm.Name, got.Err)
			}
			if errors.Is(got.Err, uiblock.ErrGone) && !wm.BlockEverClosed {
				return fmt.Errorf("StopWatch(%s) returned ErrGone although block was never closed", wm.Name)
			}
			return nil
		},
	)

	shutdownRule := stateful.Rule("Shutdown", 3,
		func(_ vtModel) homun.Gen[struct{}] { return gen.Const(struct{}{}) },
		func(sut *vtSUT, _ struct{}) int64 {
			synctest.Wait()
			sut.store.Shutdown()
			sut.afterShutdown.Store(true)
			synctest.Wait()
			return sut.notifyCalls.Load()
		},
		func(m *vtModel, _ struct{}, calls int64) error {
			m.Shutdown = true
			m.NotifyAtShutdown = calls
			return nil
		},
		stateful.RuleOpts[vtModel, struct{}]{
			Pre: func(m vtModel, _ struct{}) bool {
				return !m.Shutdown && m.NotifyExpected
			},
		},
	)

	snapshotRule := stateful.StaticRule("Snapshot", 6, gen.Const(struct{}{}),
		func(sut *vtSUT, _ struct{}) snapCheckRes {
			has := make(map[string]bool, len(homunVTSessions)*len(homunTargetIDs))
			props := make(map[string]bool, len(homunVTSessions)*len(homunTargetIDs))
			for _, sess := range homunVTSessions {
				for _, id := range homunTargetIDs {
					name := Name(sess, id)
					has[name] = sut.store.Has(sess, id)
					_, ok := sut.store.BlockProps(name)
					props[name] = ok
				}
			}
			missingErr := sut.store.Watch(context.Background(), "agent:s1/missing", func(*protocol.BlockUpdate) error {
				return nil
			})
			return snapCheckRes{
				List:            homunSnapList(sut.store.List()),
				Has:             has,
				Props:           props,
				MissingWatchErr: missingErr,
			}
		},
		func(m *vtModel, _ struct{}, got snapCheckRes) error {
			if got.MissingWatchErr == nil {
				return errors.New("Watch on missing block succeeded")
			}
			wantList := m.expectedList()
			if !slices.Equal(got.List, wantList) {
				return fmt.Errorf("List mismatch:\ngot  = %+v\nwant = %+v", got.List, wantList)
			}
			for name, gotHas := range got.Has {
				_, want := m.Blocks[name]
				if gotHas != want {
					return fmt.Errorf("Has(%s) = %v, want %v", name, gotHas, want)
				}
				if got.Props[name] != want {
					return fmt.Errorf("BlockProps(%s) = %v, want %v", name, got.Props[name], want)
				}
			}
			return nil
		},
	)

	var curSUT *vtSUT
	var curModel vtModel

	cfg := stateful.Config[*vtSUT, vtModel]{
		MaxSteps: 85,
		NewSUT: func() *vtSUT {
			curSUT = newVTSUT()
			return curSUT
		},
		CloseSUT: func(sut *vtSUT) {
			sut.close()
		},
		NewModel: func() vtModel {
			curModel = newVTModel()
			return curModel
		},
		AfterStep: func(_ *homun.T, _ *vtSUT, m vtModel) {
			curModel = m
		},
		CheckInvariant: func(sut *vtSUT, m vtModel) error {
			synctest.Wait()

			// 1. Store List() matches model order and contents; cap <= MaxPerSession.
			liveList := homunSnapList(sut.store.List())
			wantList := m.expectedList()
			if !slices.Equal(liveList, wantList) {
				return fmt.Errorf("List() invariant failed:\ngot  = %+v\nwant = %+v", liveList, wantList)
			}
			perSess := map[string]int{}
			for _, b := range liveList {
				perSess[b.SessionID]++
				if perSess[b.SessionID] > MaxPerSession {
					return fmt.Errorf("session %s exceeded MaxPerSession=%d: %d", b.SessionID, MaxPerSession, perSess[b.SessionID])
				}
			}

			// 2. Causal notify & Shutdown invariants.
			if got := sut.notifyMaxInFlight.Load(); got > 1 {
				return fmt.Errorf("notify overlapped: maxInFlight=%d", got)
			}
			if sut.notifyAfterShut.Load() {
				return errors.New("notify fired after Shutdown")
			}
			if m.Shutdown {
				if got := sut.notifyCalls.Load(); got != m.NotifyAtShutdown {
					return fmt.Errorf("notify count advanced after Shutdown: %d -> %d", m.NotifyAtShutdown, got)
				}
				if m.SawShutdownMutation {
					sut.sawShutdownNoNotify = true
				}
			} else if m.NotifyExpected {
				if sut.notifyCalls.Load() == 0 {
					return errors.New("notify never ran after notify-triggering mutation")
				}
				sut.snapMu.Lock()
				lastNotify := slices.Clone(sut.lastNotify)
				sut.snapMu.Unlock()
				if !slices.Equal(lastNotify, liveList) {
					return fmt.Errorf("causal notify snapshot mismatch:\nnotify = %+v\nlive   = %+v", lastNotify, liveList)
				}
				sut.sawNotifyCausal = true
			}

			// 3. Watch stream invariants (monotonic seq, coalescing, Gone on close).
			sut.watchMu.Lock()
			ws := maps.Clone(sut.watchers)
			sut.watchMu.Unlock()
			for wid, w := range ws {
				wm := m.Watches[wid]
				if wm == nil {
					continue
				}
				upds, err, finished := w.snapshot()
				if len(upds) == 0 {
					return fmt.Errorf("watcher %d (%s) has 0 updates", wid, wm.Name)
				}
				for i, u := range upds {
					if u.GetSeq() != uint64(i+1) {
						return fmt.Errorf("watcher %d (%s) update[%d].Seq = %d, want %d", wid, wm.Name, i, u.GetSeq(), i+1)
					}
					if u.GetBlock() != wm.Name {
						return fmt.Errorf("watcher %d (%s) update[%d].Block = %q", wid, wm.Name, i, u.GetBlock())
					}
					if i == 0 && u.GetTree() == nil {
						return fmt.Errorf("watcher %d (%s) first update missing full tree", wid, wm.Name)
					}
					if i < len(upds)-1 && u.GetGone() {
						return fmt.Errorf("watcher %d (%s) emitted Gone before final update", wid, wm.Name)
					}
				}
				goneExtra := 0
				if wm.BlockEverClosed {
					goneExtra = 1
				}
				if len(upds) > 1+wm.UpdatesWhileLive+goneExtra {
					return fmt.Errorf("watcher %d (%s) emitted spurious updates: got=%d max=%d (liveUpdates=%d)",
						wid, wm.Name, len(upds), 1+wm.UpdatesWhileLive+goneExtra, wm.UpdatesWhileLive)
				}
				if wm.SawBurstWhileLive && len(upds) < 1+wm.UpdatesWhileLive {
					sut.sawWatchCoalesce = true
				}
				if finished {
					if !wm.Canceled {
						if !errors.Is(err, uiblock.ErrGone) {
							return fmt.Errorf("watcher %d (%s) finished without cancel, err=%v (want ErrGone)", wid, wm.Name, err)
						}
						if !upds[len(upds)-1].GetGone() {
							return fmt.Errorf("watcher %d (%s) finished ErrGone without Gone:true", wid, wm.Name)
						}
						if !wm.BlockEverClosed {
							return fmt.Errorf("watcher %d (%s) received Gone while block never closed", wid, wm.Name)
						}
						sut.sawWatchGone = true
					}
				} else if !wm.Canceled && !wm.ClosedAt.IsZero() {
					if _, stillLive := m.Blocks[wm.Name]; !stillLive && m.Now.Sub(wm.ClosedAt) >= Updates {
						return fmt.Errorf("watcher %d (%s) did not terminate after block closed and %v elapsed",
							wid, wm.Name, m.Now.Sub(wm.ClosedAt))
					}
				} else if !wm.Canceled {
					if b, stillLive := m.Blocks[wm.Name]; stillLive && m.Now.Sub(b.LastMutatedAt) >= Updates {
						if gotTitle := upds[len(upds)-1].GetTitle(); gotTitle != b.Title {
							return fmt.Errorf("watcher %d (%s) stale title after %v: got=%q want=%q",
								wid, wm.Name, m.Now.Sub(b.LastMutatedAt), gotTitle, b.Title)
						}
					}
				}
			}

			return nil
		},
		Actions: []stateful.ActionSpec[*vtSUT, vtModel]{
			showRule,
			updateRule,
			eventRule,
			placeRule,
			closeRule,
			closeSessionRule,
			advanceTimeRule,
			startWatchRule,
			stopWatchRule,
			shutdownRule,
			snapshotRule,
		},
	}

	prop := stateful.Property(cfg)

	homun.Check(t, func(t *homun.T) {
		homun.SyncTest(t, func(t *homun.T) {
			prop(t)

			m := curModel
			s := curSUT

			t.Cover("cap_rejected", 15, m.SawCapReject)
			t.Cover("update_at_cap", 10, m.SawUpdateAtCap)
			t.Cover("close_freed_slot", 10, m.SawCloseFreedSlot)
			t.Cover("duplicate_id_rejected", 10, m.SawDuplicateReject)
			t.Cover("auto_id_assigned", 45, m.SawAutoID)
			t.Cover("session_isolation", 40, m.SawCrossSessionIso)
			t.Cover("update_rate_rejected", 25, m.SawUpdateRateReject)
			t.Cover("update_rate_refilled", 10, m.SawUpdateRateRefill)
			t.Cover("event_rate_rejected", 25, m.SawEventRateReject)
			t.Cover("event_rate_refilled", 10, m.SawEventRateRefill)
			t.Cover("watch_coalesced", 15, s.sawWatchCoalesce)
			t.Cover("watch_gone_on_close", 15, s.sawWatchGone)
			t.Cover("notify_causal_match", 60, s.sawNotifyCausal)
			t.Cover("shutdown_stops_notify", 15, s.sawShutdownNoNotify)
		})
	}, homun.WithChecks(100), homun.WithPropID("agentstore_virtual_time_stateful"))
}

// ============================================================================
// 2. Concurrent Linearizability Test (stateful.RunParallel + UseSyncTest)
// ============================================================================

type parSUT struct {
	store *Store

	notifyInFlight    atomic.Int32
	notifyMaxInFlight atomic.Int32
	notifyCalls       atomic.Int64
	afterShutdown     atomic.Bool
	notifyAfterShut   atomic.Bool

	snapMu     sync.Mutex
	lastNotify []homunBlockSnap
}

func newParSUT() *parSUT {
	sut := &parSUT{}
	sut.store = New(func() {
		homunRecordMaxInFlight(&sut.notifyInFlight, &sut.notifyMaxInFlight)
		defer sut.notifyInFlight.Add(-1)
		if sut.afterShutdown.Load() {
			sut.notifyAfterShut.Store(true)
		}
		snap := homunSnapList(sut.store.List())
		sut.snapMu.Lock()
		sut.lastNotify = snap
		sut.snapMu.Unlock()
		sut.notifyCalls.Add(1)
	})
	return sut
}

func (s *parSUT) close() {
	s.store.Shutdown()
	s.afterShutdown.Store(true)
	synctest.Wait()
}

type parBlockKey struct {
	Session string
	ID      string
}

type parBlock struct {
	Session     string
	ID          string
	Agent       string
	Title       string
	Place       Place
	TreeVariant int
	UpdateCount int
	EventCount  int
}

type parModel struct {
	Blocks         map[string]parBlock
	Order          []string
	LiveBlocks     stateful.Bundle[parBlockKey]
	NotifyExpected bool
}

func newParModel() parModel {
	return parModel{
		Blocks: map[string]parBlock{},
	}
}

func cloneParModel(m parModel) parModel {
	return parModel{
		Blocks:         maps.Clone(m.Blocks),
		Order:          slices.Clone(m.Order),
		LiveBlocks:     m.LiveBlocks.Clone(),
		NotifyExpected: m.NotifyExpected,
	}
}

func equalParModel(a, b parModel) bool {
	return a.NotifyExpected == b.NotifyExpected &&
		slices.Equal(a.Order, b.Order) &&
		maps.Equal(a.Blocks, b.Blocks)
}

func hashParModel(m parModel) uint64 {
	h := fnv.New64a()
	writeStr := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writeU64 := func(v uint64) {
		var buf [8]byte
		for i := range 8 {
			buf[i] = byte(v >> (8 * i))
		}
		_, _ = h.Write(buf[:])
	}
	if m.NotifyExpected {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	writeU64(uint64(len(m.Order)))
	for _, name := range m.Order {
		b := m.Blocks[name]
		writeStr(name)
		writeStr(b.Agent)
		writeStr(b.Title)
		writeStr(b.Place.Document)
		writeStr(b.Place.Parent)
		writeU64(uint64(b.Place.Index))
		writeU64(uint64(b.Place.Size))
		writeU64(uint64(b.TreeVariant))
		writeU64(uint64(b.UpdateCount))
		writeU64(uint64(b.EventCount))
	}
	return h.Sum64()
}

func (m *parModel) sessionCount(session string) int {
	n := 0
	for _, b := range m.Blocks {
		if b.Session == session {
			n++
		}
	}
	return n
}

func (m *parModel) nextAutoID(session string) string {
	for i := 1; ; i++ {
		id := fmt.Sprintf("ui-%d", i)
		if _, taken := m.Blocks[Name(session, id)]; !taken {
			return id
		}
	}
}

func (m *parModel) removeOrder(name string) {
	if idx := slices.Index(m.Order, name); idx >= 0 {
		m.Order = slices.Delete(m.Order, idx, idx+1)
	}
}

func (m parModel) expectedList() []homunBlockSnap {
	out := make([]homunBlockSnap, len(m.Order))
	for i, name := range m.Order {
		b := m.Blocks[name]
		out[i] = homunBlockSnap{
			Name:      name,
			SessionID: b.Session,
			Agent:     b.Agent,
			Title:     b.Title,
			Document:  b.Place.Document,
			Parent:    b.Place.Parent,
			Index:     int32(b.Place.Index),
			Size:      b.Place.Size,
		}
	}
	return out
}

func TestAgentStoreParallelLinearizabilityHomun(t *testing.T) {
	type showArgs struct {
		Session     string
		Agent       string
		ID          string
		Title       string
		TreeVariant int
	}
	type showRes struct {
		ID  string
		Err error
	}
	type updatePayload struct {
		HasTitle    bool
		Title       string
		TreeVariant int
	}
	type updateAnyArgs struct {
		Session     string
		ID          string
		HasTitle    bool
		Title       string
		TreeVariant int
	}
	type eventPayload struct {
		SizeVal string
	}
	type eventRes struct {
		Session string
		Text    string
		Err     error
	}
	type keyArgs struct {
		Session string
		ID      string
	}

	sessGen := gen.OneOf(homunParSessions...)
	agentGen := gen.OneOf(homunAgents...)
	titleGen := gen.OneOf("", "T1", "T2")
	showIDGen := gen.Weighted(
		gen.Weight(50, gen.Const("")),
		gen.Weight(50, gen.OneOf("b1", "b2", "b3", "b4", "b5")),
	)
	targetIDGen := gen.OneOf(homunTargetIDs...)
	treeVarGen := gen.IntRange(0, 2)

	showArgsGen := homun.Custom(func(s *homun.Source) showArgs {
		return showArgs{
			Session:     s.Draw(sessGen),
			Agent:       s.Draw(agentGen),
			ID:          s.Draw(showIDGen),
			Title:       s.Draw(titleGen),
			TreeVariant: s.Draw(treeVarGen),
		}
	})
	updatePayloadGen := homun.Custom(func(s *homun.Source) updatePayload {
		return updatePayload{
			HasTitle:    s.Draw(gen.Bool()),
			Title:       s.Draw(titleGen),
			TreeVariant: s.Draw(treeVarGen),
		}
	})
	updateAnyGen := homun.Custom(func(s *homun.Source) updateAnyArgs {
		return updateAnyArgs{
			Session:     s.Draw(sessGen),
			ID:          s.Draw(targetIDGen),
			HasTitle:    s.Draw(gen.Bool()),
			Title:       s.Draw(titleGen),
			TreeVariant: s.Draw(treeVarGen),
		}
	})
	placeGen := homun.Custom(func(s *homun.Source) Place {
		return Place{
			Document: s.Draw(gen.OneOf("", "doc-1")),
			Parent:   s.Draw(gen.OneOf(homunParents...)),
			Index:    s.Draw(gen.IntRange(-1, 2)),
			Size:     s.Draw(gen.OneOf(0.0, 240.0)),
		}
	})
	eventPayloadGen := homun.Custom(func(s *homun.Source) eventPayload {
		return eventPayload{SizeVal: s.Draw(gen.OneOf(homunSizes...))}
	})
	keyArgsGen := homun.Custom(func(s *homun.Source) keyArgs {
		return keyArgs{Session: s.Draw(sessGen), ID: s.Draw(targetIDGen)}
	})

	stepUpdate := func(m *parModel, session, id string, hasTitle bool, title string, variant int, err error) error {
		name := Name(session, id)
		b, exists := m.Blocks[name]
		if !exists {
			if err == nil {
				return fmt.Errorf("Update(%s,%q) succeeded on missing block", session, id)
			}
			return nil
		}
		if b.UpdateCount >= updatesPerSecond {
			if err == nil {
				return fmt.Errorf("Update(%s,%q) exceeded rate limit", session, id)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("Update(%s,%q) unexpected err: %v", session, id, err)
		}
		b.UpdateCount++
		b.TreeVariant = variant
		if hasTitle && title != b.Title {
			b.Title = title
			m.NotifyExpected = true
		}
		m.Blocks[name] = b
		return nil
	}

	stepClose := func(m *parModel, session, id string, err error) error {
		name := Name(session, id)
		if _, exists := m.Blocks[name]; !exists {
			if err == nil {
				return fmt.Errorf("Close(%s,%q) succeeded on missing block", session, id)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("Close(%s,%q) unexpected err: %v", session, id, err)
		}
		delete(m.Blocks, name)
		m.removeOrder(name)
		m.LiveBlocks.Remove(parBlockKey{Session: session, ID: id})
		m.NotifyExpected = true
		return nil
	}

	showRule := stateful.StaticRule("Show", 36, showArgsGen,
		func(sut *parSUT, a showArgs) showRes {
			id, err := sut.store.Show(a.Session, a.Agent, a.ID, a.Title, homunTrees[a.TreeVariant])
			return showRes{ID: id, Err: err}
		},
		func(m *parModel, a showArgs, got showRes) error {
			if m.sessionCount(a.Session) >= MaxPerSession {
				if got.Err == nil {
					return fmt.Errorf("Show(%s,%q) succeeded past MaxPerSession=%d (id=%q)", a.Session, a.ID, MaxPerSession, got.ID)
				}
				return nil
			}
			expID := a.ID
			if expID == "" {
				expID = m.nextAutoID(a.Session)
			}
			name := Name(a.Session, expID)
			if _, exists := m.Blocks[name]; exists {
				if got.Err == nil {
					return fmt.Errorf("Show(%s,%q) succeeded on duplicate ID", a.Session, expID)
				}
				return nil
			}
			if got.Err != nil || got.ID != expID {
				return fmt.Errorf("Show(%s,%q) = (%q,%v), want (%q,nil)", a.Session, a.ID, got.ID, got.Err, expID)
			}
			m.Blocks[name] = parBlock{
				Session:     a.Session,
				ID:          expID,
				Agent:       a.Agent,
				Title:       a.Title,
				TreeVariant: a.TreeVariant,
			}
			m.Order = append(m.Order, name)
			m.LiveBlocks.Add(parBlockKey{Session: a.Session, ID: expID})
			m.NotifyExpected = true
			return nil
		},
	)

	updateLiveRule := stateful.BundleRule("UpdateLive", 16,
		func(m parModel) stateful.Bundle[parBlockKey] { return m.LiveBlocks },
		func(_ parBlockKey, _ parModel) homun.Gen[updatePayload] { return updatePayloadGen },
		func(sut *parSUT, k parBlockKey, a updatePayload) error {
			var tp *string
			if a.HasTitle {
				title := a.Title
				tp = &title
			}
			return sut.store.Update(k.Session, k.ID, tp, homunTrees[a.TreeVariant])
		},
		func(m *parModel, k parBlockKey, a updatePayload, err error) error {
			return stepUpdate(m, k.Session, k.ID, a.HasTitle, a.Title, a.TreeVariant, err)
		},
	)

	updateAnyRule := stateful.StaticRule("UpdateAny", 6, updateAnyGen,
		func(sut *parSUT, a updateAnyArgs) error {
			var tp *string
			if a.HasTitle {
				title := a.Title
				tp = &title
			}
			return sut.store.Update(a.Session, a.ID, tp, homunTrees[a.TreeVariant])
		},
		func(m *parModel, a updateAnyArgs, err error) error {
			return stepUpdate(m, a.Session, a.ID, a.HasTitle, a.Title, a.TreeVariant, err)
		},
	)

	placeLiveRule := stateful.BundleRule("PlaceLive", 8,
		func(m parModel) stateful.Bundle[parBlockKey] { return m.LiveBlocks },
		func(_ parBlockKey, _ parModel) homun.Gen[Place] { return placeGen },
		func(sut *parSUT, k parBlockKey, p Place) error {
			return sut.store.Place(k.Session, k.ID, p)
		},
		func(m *parModel, k parBlockKey, p Place, err error) error {
			name := Name(k.Session, k.ID)
			b, exists := m.Blocks[name]
			if !exists {
				if err == nil {
					return fmt.Errorf("Place(%s,%q) succeeded on missing block", k.Session, k.ID)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Place(%s,%q) unexpected err: %v", k.Session, k.ID, err)
			}
			b.Place = p
			m.Blocks[name] = b
			m.NotifyExpected = true
			return nil
		},
	)

	closeLiveRule := stateful.BundleRule("CloseLive", 12,
		func(m parModel) stateful.Bundle[parBlockKey] { return m.LiveBlocks },
		nil,
		func(sut *parSUT, k parBlockKey, _ struct{}) error {
			return sut.store.Close(k.Session, k.ID)
		},
		func(m *parModel, k parBlockKey, _ struct{}, err error) error {
			return stepClose(m, k.Session, k.ID, err)
		},
	)

	closeAnyRule := stateful.StaticRule("CloseAny", 5, keyArgsGen,
		func(sut *parSUT, a keyArgs) error {
			return sut.store.Close(a.Session, a.ID)
		},
		func(m *parModel, a keyArgs, err error) error {
			return stepClose(m, a.Session, a.ID, err)
		},
	)

	closeSessionRule := stateful.StaticRule("CloseSession", 8, sessGen,
		func(sut *parSUT, sess string) struct{} {
			sut.store.CloseSession(sess)
			return struct{}{}
		},
		func(m *parModel, sess string, _ struct{}) error {
			removed := false
			for name, b := range m.Blocks {
				if b.Session == sess {
					delete(m.Blocks, name)
					m.removeOrder(name)
					m.LiveBlocks.Remove(parBlockKey{Session: b.Session, ID: b.ID})
					removed = true
				}
			}
			if removed {
				m.NotifyExpected = true
			}
			return nil
		},
	)

	eventLiveRule := stateful.BundleRule("EventLive", 18,
		func(m parModel) stateful.Bundle[parBlockKey] { return m.LiveBlocks },
		func(_ parBlockKey, _ parModel) homun.Gen[eventPayload] { return eventPayloadGen },
		func(sut *parSUT, k parBlockKey, a eventPayload) eventRes {
			sess, txt, err := sut.store.Event(&protocol.BlockEvent{
				Block:  Name(k.Session, k.ID),
				Node:   "/send",
				Kind:   protocol.UiTap,
				Values: map[string]string{"/size": a.SizeVal},
			})
			return eventRes{Session: sess, Text: txt, Err: err}
		},
		func(m *parModel, k parBlockKey, a eventPayload, got eventRes) error {
			name := Name(k.Session, k.ID)
			b, exists := m.Blocks[name]
			if !exists {
				if got.Err == nil {
					return fmt.Errorf("Event(%s) succeeded on missing block", name)
				}
				return nil
			}
			if b.EventCount >= eventsPerSecond {
				if got.Err == nil {
					return fmt.Errorf("Event(%s) exceeded rate limit", name)
				}
				return nil
			}
			if got.Err != nil {
				return fmt.Errorf("Event(%s) unexpected err: %v", name, got.Err)
			}
			if err := homunVerifyEventJSON(got.Session, got.Text, k.Session, name, k.ID, a.SizeVal, b.TreeVariant); err != nil {
				return err
			}
			b.EventCount++
			m.Blocks[name] = b
			return nil
		},
	)

	listRule := stateful.StaticRule("List", 8, gen.Const(struct{}{}),
		func(sut *parSUT, _ struct{}) []homunBlockSnap {
			return homunSnapList(sut.store.List())
		},
		func(m *parModel, _ struct{}, got []homunBlockSnap) error {
			want := m.expectedList()
			if !slices.Equal(got, want) {
				return fmt.Errorf("List() mismatch:\ngot  = %+v\nwant = %+v", got, want)
			}
			perSess := map[string]int{}
			for _, b := range got {
				perSess[b.SessionID]++
				if perSess[b.SessionID] > MaxPerSession {
					return fmt.Errorf("List() session %s count=%d > MaxPerSession=%d", b.SessionID, perSess[b.SessionID], MaxPerSession)
				}
			}
			return nil
		},
	)

	hasRule := stateful.StaticRule("Has", 5, keyArgsGen,
		func(sut *parSUT, a keyArgs) bool {
			return sut.store.Has(a.Session, a.ID)
		},
		func(m *parModel, a keyArgs, got bool) error {
			_, want := m.Blocks[Name(a.Session, a.ID)]
			if got != want {
				return fmt.Errorf("Has(%s,%q) = %v, want %v", a.Session, a.ID, got, want)
			}
			return nil
		},
	)

	blockPropsRule := stateful.StaticRule("BlockProps", 5, keyArgsGen,
		func(sut *parSUT, a keyArgs) bool {
			_, ok := sut.store.BlockProps(Name(a.Session, a.ID))
			return ok
		},
		func(m *parModel, a keyArgs, got bool) error {
			_, want := m.Blocks[Name(a.Session, a.ID)]
			if got != want {
				return fmt.Errorf("BlockProps(%s,%q) = %v, want %v", a.Session, a.ID, got, want)
			}
			return nil
		},
	)

	stateful.RunParallel(t, stateful.ParallelConfig[*parSUT, parModel]{
		Config: stateful.Config[*parSUT, parModel]{
			NewSUT:   newParSUT,
			CloseSUT: func(sut *parSUT) { sut.close() },
			NewModel: newParModel,
			Actions: []stateful.ActionSpec[*parSUT, parModel]{
				showRule,
				updateLiveRule,
				updateAnyRule,
				placeLiveRule,
				closeLiveRule,
				closeAnyRule,
				closeSessionRule,
				eventLiveRule,
				listRule,
				hasRule,
				blockPropsRule,
			},
			AfterStep: func(t *homun.T, _ *parSUT, m parModel) {
				s1N := m.sessionCount("s1")
				s2N := m.sessionCount("s2")
				score := float64(len(m.Order) * 10)
				if s1N > 0 && s2N > 0 {
					score += 20
				}
				if s1N == MaxPerSession || s2N == MaxPerSession {
					score += 25
				}
				t.Target(score)
				t.Cover("prefix_has_blocks", 30, len(m.Order) > 0)
				t.Cover("prefix_multi_session", 5, s1N > 0 && s2N > 0)
			},
		},
		Workers:          3,
		MaxPrefixSteps:   8,
		MaxParallelSteps: 4,
		ParallelRetries:  4,
		CloneModel:       cloneParModel,
		EqualModel:       equalParModel,
		HashModel:        hashParModel,
		UseSyncTest:      true,
		FinalSnapshot: func(sut *parSUT) func(parModel) error {
			synctest.Wait()

			liveList := homunSnapList(sut.store.List())
			hasMap := make(map[string]bool, len(homunParSessions)*len(homunTargetIDs))
			propsMap := make(map[string]bool, len(homunParSessions)*len(homunTargetIDs))
			for _, sess := range homunParSessions {
				for _, id := range homunTargetIDs {
					name := Name(sess, id)
					hasMap[name] = sut.store.Has(sess, id)
					_, ok := sut.store.BlockProps(name)
					propsMap[name] = ok
				}
			}
			maxInFlight := sut.notifyMaxInFlight.Load()
			notifyCalls := sut.notifyCalls.Load()
			notifyAfterShut := sut.notifyAfterShut.Load()
			sut.snapMu.Lock()
			lastNotify := slices.Clone(sut.lastNotify)
			sut.snapMu.Unlock()

			return func(finalM parModel) error {
				if maxInFlight > 1 {
					return fmt.Errorf("notify overlapped: maxInFlight=%d", maxInFlight)
				}
				if notifyAfterShut {
					return errors.New("notify ran after shutdown")
				}
				wantList := finalM.expectedList()
				if !slices.Equal(liveList, wantList) {
					return fmt.Errorf("FinalSnapshot List mismatch:\ngot  = %+v\nwant = %+v", liveList, wantList)
				}
				perSess := map[string]int{}
				for _, b := range liveList {
					perSess[b.SessionID]++
					if perSess[b.SessionID] > MaxPerSession {
						return fmt.Errorf("FinalSnapshot session %s count=%d > MaxPerSession=%d", b.SessionID, perSess[b.SessionID], MaxPerSession)
					}
				}
				for name, gotHas := range hasMap {
					_, want := finalM.Blocks[name]
					if gotHas != want {
						return fmt.Errorf("FinalSnapshot Has(%s) = %v, want %v", name, gotHas, want)
					}
					if propsMap[name] != want {
						return fmt.Errorf("FinalSnapshot BlockProps(%s) = %v, want %v", name, propsMap[name], want)
					}
				}
				if finalM.NotifyExpected {
					if notifyCalls == 0 {
						return errors.New("FinalSnapshot: notify never fired despite mutations")
					}
					if !slices.Equal(lastNotify, liveList) {
						return fmt.Errorf("FinalSnapshot causal notify mismatch:\nnotify = %+v\nlive   = %+v", lastNotify, liveList)
					}
				}
				return nil
			}
		},
	}, homun.WithChecks(120), homun.WithPropID("agentstore_parallel_linearizability"))
}
