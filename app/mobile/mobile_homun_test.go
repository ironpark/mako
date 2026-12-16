package mobile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"github.com/ironpark/mako/internal/mesh/p2p"
)

// --- 1. NetworkChange Coalescing Differential PBT & Fuzzing ---

func cloneNetworkChanges(xs []p2p.NetworkChange) []p2p.NetworkChange {
	out := make([]p2p.NetworkChange, len(xs))
	for i, c := range xs {
		c.Networks = slices.Clone(c.Networks)
		out[i] = c
	}
	return out
}

func networkChangeSeqGen() homun.Gen[[]p2p.NetworkChange] {
	scopes := [][]string{
		nil,
		{},
		{"lan"},
		{"@wan"},
		{"ivnp_net"},
		{"lan", "ivnp_net"},
		{" ivnp_net ", "lan", "lan"},
		{"  ", ""},
	}
	kinds := []p2p.NetworkChangeKind{
		p2p.NetworkChangeTopology,
		p2p.NetworkChangeUp,
		p2p.NetworkChangeDown,
	}
	changeGen := homun.Custom(func(s *homun.Source) p2p.NetworkChange {
		return p2p.NetworkChange{
			Kind:             s.Draw(gen.OneOf(kinds...)),
			Networks:         slices.Clone(s.Draw(gen.OneOf(scopes...))),
			ResetConnections: s.Draw(gen.Bool()),
		}
	})
	return gen.SliceOf(changeGen, 0, 14)
}

func canonicalScopeKey(nets []string) string {
	norm := normalizeNetworks(nets)
	if len(norm) == 0 {
		return ""
	}
	return strings.Join(norm, ",")
}

func equalNetworkChangeSlices(a, b []p2p.NetworkChange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind || a[i].ResetConnections != b[i].ResetConnections || !slices.Equal(a[i].Networks, b[i].Networks) {
			return false
		}
	}
	return true
}

// oracleCoalesceNetworkChanges implements the coalescing contract from scratch
// as a pure sequential specification for differential comparison.
func oracleCoalesceNetworkChanges(seq []p2p.NetworkChange) ([]p2p.NetworkChange, error) {
	var cur []p2p.NetworkChange
	for _, ev := range seq {
		normNets := normalizeNetworks(ev.Networks)
		ev.Networks = normNets
		global := len(normNets) == 0
		switch {
		case global && (ev.Kind == p2p.NetworkChangeUp || ev.Kind == p2p.NetworkChangeDown):
			reset := ev.ResetConnections
			for _, item := range cur {
				if item.ResetConnections {
					reset = true
					break
				}
			}
			ev.ResetConnections = reset
			cur = []p2p.NetworkChange{ev}
		case !global && (ev.Kind == p2p.NetworkChangeUp || ev.Kind == p2p.NetworkChangeDown):
			reset := ev.ResetConnections
			next := make([]p2p.NetworkChange, 0, len(cur)+1)
			for _, item := range cur {
				if slices.Equal(item.Networks, normNets) {
					reset = reset || item.ResetConnections
					continue
				}
				next = append(next, item)
			}
			ev.ResetConnections = reset
			cur = append(next, ev)
		case ev.Kind == p2p.NetworkChangeTopology:
			merged := false
			for i := range cur {
				if slices.Equal(cur[i].Networks, normNets) {
					cur[i].ResetConnections = cur[i].ResetConnections || ev.ResetConnections
					if i == 0 && cur[0].Kind == p2p.NetworkChangeDown && len(cur[0].Networks) == 0 && cur[0].ResetConnections {
						cur = slices.DeleteFunc(cur, func(item p2p.NetworkChange) bool {
							return item.Kind == p2p.NetworkChangeTopology && len(item.Networks) > 0
						})
					}
					merged = true
					break
				}
			}
			if merged {
				continue
			}
			if len(cur) > 0 && cur[0].Kind == p2p.NetworkChangeDown && len(cur[0].Networks) == 0 &&
				(cur[0].ResetConnections || !ev.ResetConnections) {
				continue
			}
			cur = append(cur, ev)
		}
	}
	return cur, nil
}

func runCoalesceProperties(t *homun.T, seq []p2p.NetworkChange) {
	var got []p2p.NetworkChange
	for _, ev := range cloneNetworkChanges(seq) {
		got = coalesceNetworkChanges(got, ev)
	}

	// 1. Canonical normalized networks and unique scope keys in output.
	seenScope := map[string]int{}
	for i, item := range got {
		norm := normalizeNetworks(item.Networks)
		if !slices.Equal(item.Networks, norm) {
			t.Fatalf("output[%d] networks not canonical: got=%q want=%q", i, item.Networks, norm)
		}
		if len(item.Networks) == 0 && item.Networks != nil {
			t.Fatalf("output[%d] empty networks slice should be nil", i)
		}
		key := canonicalScopeKey(item.Networks)
		if prev, dup := seenScope[key]; dup {
			t.Fatalf("duplicate scope %q in output[%d] and output[%d]: %+v", key, prev, i, got)
		}
		seenScope[key] = i
	}

	// 2. Idempotence: re-coalescing the coalesced result from empty is a fixed point.
	var recoalesced []p2p.NetworkChange
	for _, item := range cloneNetworkChanges(got) {
		recoalesced = coalesceNetworkChanges(recoalesced, item)
	}
	if !equalNetworkChangeSlices(got, recoalesced) {
		t.Fatalf("coalescing not idempotent:\n  first:  %+v\n  second: %+v", got, recoalesced)
	}

	// 3. Per-scope reset preservation, no cross-scope reset leak, and last direction wins.
	lastGlobalDirIdx := -1
	var lastGlobalDir p2p.NetworkChangeKind
	anyResetInSeq := false
	for i, ev := range seq {
		if ev.ResetConnections {
			anyResetInSeq = true
		}
		if canonicalScopeKey(ev.Networks) == "" && (ev.Kind == p2p.NetworkChangeUp || ev.Kind == p2p.NetworkChangeDown) {
			lastGlobalDirIdx = i
			lastGlobalDir = ev.Kind
		}
	}

	scopeResetAfterGlobal := map[string]bool{}
	scopeLastDirAfterGlobal := map[string]p2p.NetworkChangeKind{}
	for i := lastGlobalDirIdx + 1; i < len(seq); i++ {
		ev := seq[i]
		key := canonicalScopeKey(ev.Networks)
		if ev.ResetConnections {
			scopeResetAfterGlobal[key] = true
		}
		if ev.Kind == p2p.NetworkChangeUp || ev.Kind == p2p.NetworkChangeDown {
			scopeLastDirAfterGlobal[key] = ev.Kind
		}
	}

	if lastGlobalDirIdx >= 0 {
		globalIdx, hasGlobal := seenScope[""]
		if !hasGlobal {
			t.Fatalf("global direction at index %d missing from output %+v", lastGlobalDirIdx, got)
		}
		if got[globalIdx].Kind != lastGlobalDir {
			t.Fatalf("global direction = %v, want %v", got[globalIdx].Kind, lastGlobalDir)
		}
		// Any hard reset before or at the last global Up/Down MUST survive on the global entry.
		priorReset := false
		for i := 0; i <= lastGlobalDirIdx; i++ {
			if seq[i].ResetConnections {
				priorReset = true
				break
			}
		}
		if (priorReset || scopeResetAfterGlobal[""]) && !got[globalIdx].ResetConnections {
			t.Fatalf("hard reset lost on superseding global event: seq=%+v got=%+v", seq, got)
		}
	}

	// Check every non-global scope that arrived after the last global Up/Down:
	// - No cross-scope reset leak: output.ResetConnections=true requires that scope to have had a reset.
	// - No lost hard reset: if that scope had a reset, either its output carries ResetConnections=true
	//   or a preceding global Down(reset=true) in the same batch already resets all networks.
	// - Last Up/Down direction on that scope must match.
	sawMultiScope := len(got) >= 2
	sawIsolatedReset := false
	for i, item := range got {
		key := canonicalScopeKey(item.Networks)
		if key == "" {
			continue
		}
		if item.ResetConnections && !scopeResetAfterGlobal[key] {
			t.Fatalf("cross-scope reset leak for scope %q: got=true want=false (seq=%+v out=%+v)",
				key, seq, got)
		}
		if !item.ResetConnections && scopeResetAfterGlobal[key] {
			absorbedByGlobalDown := i > 0 && got[0].Kind == p2p.NetworkChangeDown && len(got[0].Networks) == 0 && got[0].ResetConnections
			if !absorbedByGlobalDown {
				t.Fatalf("hard reset lost for scope %q: got=false without preceding global Down(reset=true) (seq=%+v out=%+v)",
					key, seq, got)
			}
		}
		if wantDir, ok := scopeLastDirAfterGlobal[key]; ok && item.Kind != wantDir {
			t.Fatalf("scope %q direction = %v, want %v (seq=%+v out=%+v)", key, item.Kind, wantDir, seq, got)
		}
		if !item.ResetConnections && anyResetInSeq {
			sawIsolatedReset = true
		}
	}

	// Every scoped hard reset after the last global Up/Down must survive on either its scope
	// or an absorbing global Down with ResetConnections=true.
	for key, hadReset := range scopeResetAfterGlobal {
		if !hadReset || key == "" {
			continue
		}
		globalIdx, hasGlobal := seenScope[""]
		hasGlobalDownReset := hasGlobal && got[globalIdx].Kind == p2p.NetworkChangeDown && got[globalIdx].ResetConnections
		if idx, ok := seenScope[key]; ok {
			if !got[idx].ResetConnections && !(hasGlobalDownReset && globalIdx < idx) {
				t.Fatalf("scope %q lost ResetConnections=true in %+v", key, got)
			}
		} else if !hasGlobalDownReset {
			t.Fatalf("scope %q with ResetConnections=true vanished without global Down(reset=true): %+v", key, got)
		}
	}

	t.Cover("multi_scope_output", 15, sawMultiScope)
	t.Cover("isolated_non_reset_alongside_reset", 10, sawIsolatedReset)
	t.Cover("global_supersede", 15, lastGlobalDirIdx >= 0)
}

func TestCoalesceNetworkChangesHomunDiff(t *testing.T) {
	// 1. Differential comparison against pure reference oracle.
	homun.CheckDiff(t, homun.DiffSpec[[]p2p.NetworkChange, []p2p.NetworkChange]{
		Gen:       networkChangeSeqGen(),
		Clone:     cloneNetworkChanges,
		Reference: oracleCoalesceNetworkChanges,
		Candidate: func(seq []p2p.NetworkChange) ([]p2p.NetworkChange, error) {
			var out []p2p.NetworkChange
			for _, ev := range seq {
				out = coalesceNetworkChanges(out, ev)
			}
			return out, nil
		},
		Equal: equalNetworkChangeSlices,
	}, homun.WithChecks(300), homun.WithPropID("mobile_coalesce_network_changes_diff"))

	// 2. Algebraic/semantic properties with coverage guards + shared fuzz PropID.
	seqGen := networkChangeSeqGen()
	homun.Check(t, func(t *homun.T) {
		seq := t.Draw("seq", seqGen)
		runCoalesceProperties(t, seq)
	}, homun.WithChecks(300), homun.WithPropID("mobile_coalesce_network_changes"))
}

func FuzzCoalesceNetworkChangesHomun(f *testing.F) {
	seqGen := networkChangeSeqGen()
	homun.Fuzz(f, func(t *homun.T) {
		seq := t.Draw("seq", seqGen)
		runCoalesceProperties(t, seq)
	}, homun.WithPropID("mobile_coalesce_network_changes"))
}

// --- 2. Virtual-Time Coalescer Property (homun.SyncTest) ---

type coalescerOpKind int

const (
	coalescerOpEnqueue coalescerOpKind = iota
	coalescerOpSleep
	coalescerOpReset
)

type coalescerStep struct {
	Kind   coalescerOpKind
	Change p2p.NetworkChange
	Sleep  time.Duration
}

func TestNetworkChangeCoalescerHomunSyncTest(t *testing.T) {
	scopes := [][]string{nil, {"lan"}, {"@wan"}}
	kinds := []p2p.NetworkChangeKind{p2p.NetworkChangeTopology, p2p.NetworkChangeUp, p2p.NetworkChangeDown}
	sleeps := []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		300 * time.Millisecond,
		600 * time.Millisecond,
	}

	stepGen := homun.Custom(func(s *homun.Source) coalescerStep {
		return coalescerStep{
			Kind: s.Draw(gen.OneOf(
				coalescerOpEnqueue,
				coalescerOpEnqueue,
				coalescerOpSleep,
				coalescerOpSleep,
				coalescerOpReset,
			)),
			Change: p2p.NetworkChange{
				Kind:             s.Draw(gen.OneOf(kinds...)),
				Networks:         slices.Clone(s.Draw(gen.OneOf(scopes...))),
				ResetConnections: s.Draw(gen.Bool()),
			},
			Sleep: s.Draw(gen.OneOf(sleeps...)),
		}
	})

	homun.Check(t, func(t *homun.T) {
		steps := t.Draw("steps", gen.SliceOf(stepGen, 1, 20))
		sawFlushedBatch := false
		sawResetDrop := false
		sawMaxWaitFlush := false

		homun.SyncTest(t, func(t *homun.T) {
			const (
				debounce = 250 * time.Millisecond
				maxWait  = defaultNetworkChangeMaxWait // 2s
			)
			var (
				mu         sync.Mutex
				dispatched []p2p.NetworkChange
				dispatchAt []time.Time
			)
			c := newNetworkChangeCoalescer(debounce, 5*time.Second, func(_ context.Context, _ time.Duration, ch p2p.NetworkChange) {
				mu.Lock()
				dispatched = append(dispatched, ch)
				dispatchAt = append(dispatchAt, time.Now())
				mu.Unlock()
			})
			t.Cleanup(func() { c.reset() })

			// Reference timer model matching armLocked / flush / reset in virtual time.
			var (
				pending  []p2p.NetworkChange
				firstAt  time.Time
				fireAt   time.Time
				expected []p2p.NetworkChange
			)

			armModel := func(now time.Time) {
				wait := debounce
				if !firstAt.IsZero() {
					rem := maxWait - now.Sub(firstAt)
					wait = min(wait, max(rem, 0))
				}
				fireAt = now.Add(wait)
			}

			for i, st := range steps {
				switch st.Kind {
				case coalescerOpEnqueue:
					now := time.Now()
					c.enqueue(st.Change)
					pending = coalesceNetworkChanges(pending, st.Change)
					if firstAt.IsZero() {
						firstAt = now
					}
					armModel(now)
					// If maxWait has already elapsed (wait == 0), AfterFunc(0) fires immediately on Wait().
					synctest.Wait()
					if !fireAt.IsZero() && !now.Before(fireAt) {
						if now.Sub(firstAt) >= maxWait {
							sawMaxWaitFlush = true
						}
						expected = append(expected, pending...)
						pending = nil
						firstAt = time.Time{}
						fireAt = time.Time{}
						sawFlushedBatch = true
					}

				case coalescerOpSleep:
					before := time.Now()
					target := before.Add(st.Sleep)
					time.Sleep(st.Sleep)
					synctest.Wait()
					if !fireAt.IsZero() && !target.Before(fireAt) {
						if fireAt.Sub(firstAt) >= maxWait {
							sawMaxWaitFlush = true
						}
						expected = append(expected, pending...)
						pending = nil
						firstAt = time.Time{}
						fireAt = time.Time{}
						sawFlushedBatch = true
					}

				case coalescerOpReset:
					if len(pending) > 0 {
						sawResetDrop = true
					}
					c.reset()
					synctest.Wait()
					pending = nil
					firstAt = time.Time{}
					fireAt = time.Time{}
				}

				mu.Lock()
				got := append([]p2p.NetworkChange(nil), dispatched...)
				mu.Unlock()
				if !equalNetworkChangeSlices(got, expected) {
					t.Fatalf("step %d (%v): dispatched=%+v, want %+v", i, st.Kind, got, expected)
				}
			}

			// Final drain: sleeping past debounce flushes any remaining pending batch cleanly.
			if len(pending) > 0 {
				time.Sleep(debounce)
				synctest.Wait()
				expected = append(expected, pending...)
				pending = nil
				sawFlushedBatch = true
			}
			mu.Lock()
			got := append([]p2p.NetworkChange(nil), dispatched...)
			mu.Unlock()
			if !equalNetworkChangeSlices(got, expected) {
				t.Fatalf("final drain: dispatched=%+v, want %+v", got, expected)
			}
		})

		t.Cover("flushed_batch", 30, sawFlushedBatch)
		t.Cover("reset_cancelled_pending", 15, sawResetDrop)
		t.Classify("max_wait_flush", sawMaxWaitFlush)
	}, homun.WithChecks(200), homun.WithPropID("mobile_network_change_coalescer_synctest"))
}

// --- 3. Rotating Log Writer Stateful Fault-Injection & Budget Verification ---

type logWriterSUT struct {
	dir      string
	logPath  string
	prevPath string
	budget   int64
	now      time.Time
	w        *rotatingLogWriter
}

func newLogWriterSUT(budget int64) *logWriterSUT {
	dir, err := os.MkdirTemp("", "mako-log-homun-*")
	if err != nil {
		panic(err)
	}
	logPath := filepath.Join(dir, nodeLogFileName)
	prevPath := filepath.Join(dir, nodePrevLogName)
	w, err := openRotatingLogWriter(logPath, prevPath, budget)
	if err != nil {
		_ = os.RemoveAll(dir)
		panic(err)
	}
	sut := &logWriterSUT{
		dir:      dir,
		logPath:  logPath,
		prevPath: prevPath,
		budget:   budget,
		now:      time.Unix(1_700_000_000, 0),
		w:        w,
	}
	w.now = func() time.Time { return sut.now }
	return sut
}

func (s *logWriterSUT) close() {
	if s.w != nil {
		_ = s.w.Close()
		s.w = nil
	}
	_ = os.RemoveAll(s.dir)
}

type logWriterModel struct {
	Budget      int64
	Now         time.Time
	Blocked     bool // directory obstacles at logPath & prevPath
	Unavailable bool // w.file == nil waiting on RetryAt
	RetryAt     time.Time
	FileSize    int64
	Rotations   int
	Recoveries  int
	Oversized   int
}

func checkLogBudgetInvariant(sut *logWriterSUT, m logWriterModel) error {
	for _, p := range []string{sut.logPath, sut.prevPath} {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.Size() > m.Budget {
			return fmt.Errorf("%s size %d exceeds budget %d", filepath.Base(p), info.Size(), m.Budget)
		}
	}
	return nil
}

func TestRotatingLogWriterHomunStateful(t *testing.T) {
	const budget int64 = 128

	writeRule := stateful.StaticRule("WriteRecord", 8, gen.OneOf(1, 16, 48, 96, 128, 200, 300),
		func(sut *logWriterSUT, size int) error {
			rec := bytes.Repeat([]byte("a"), size)
			n, err := sut.w.Write(rec)
			if err == nil && n != size {
				return fmt.Errorf("short write count %d != %d", n, size)
			}
			return err
		},
		func(m *logWriterModel, size int, err error) error {
			eff := int64(size)
			if eff > m.Budget {
				eff = m.Budget
				m.Oversized++
			}
			if m.Unavailable {
				// Still waiting for cooldown or still blocked.
				if m.Now.Before(m.RetryAt) {
					if !errors.Is(err, errNodeLogUnavailable) {
						return fmt.Errorf("write during reopen cooldown = %v, want errNodeLogUnavailable", err)
					}
					return nil
				}
				if m.Blocked {
					if !errors.Is(err, errNodeLogUnavailable) {
						return fmt.Errorf("write while FS blocked = %v, want errNodeLogUnavailable", err)
					}
					m.RetryAt = m.Now.Add(nodeLogReopenEvery)
					return nil
				}
				// Reopen succeeds!
				if err != nil {
					return fmt.Errorf("write after unblock + cooldown failed: %v", err)
				}
				m.Unavailable = false
				m.RetryAt = time.Time{}
				m.FileSize = eff
				m.Recoveries++
				return nil
			}

			// File currently open: check if rotation triggers.
			rotate := m.FileSize > 0 && m.FileSize+eff > m.Budget
			if rotate {
				if m.Blocked {
					if !errors.Is(err, errNodeLogUnavailable) {
						return fmt.Errorf("write triggering rotation while FS blocked = %v, want errNodeLogUnavailable", err)
					}
					m.Unavailable = true
					m.RetryAt = m.Now.Add(nodeLogReopenEvery)
					m.FileSize = 0
					return nil
				}
				if err != nil {
					return fmt.Errorf("write with rotation failed: %v", err)
				}
				m.FileSize = eff
				m.Rotations++
				return nil
			}
			if err != nil {
				return fmt.Errorf("normal write failed: %v", err)
			}
			m.FileSize += eff
			return nil
		},
	)

	blockFSRule := stateful.StaticRule("BlockFS", 2, gen.Const(struct{}{}),
		func(sut *logWriterSUT, _ struct{}) error {
			// Replace logPath and prevPath on disk with non-empty directories so
			// neither Rename nor OpenFile can succeed when the next rotation occurs.
			_ = os.RemoveAll(sut.logPath)
			_ = os.RemoveAll(sut.prevPath)
			if err := os.MkdirAll(filepath.Join(sut.logPath, "x"), 0o700); err != nil {
				return err
			}
			return os.MkdirAll(filepath.Join(sut.prevPath, "x"), 0o700)
		},
		func(m *logWriterModel, _ struct{}, err error) error {
			if err != nil {
				return err
			}
			m.Blocked = true
			return nil
		},
		stateful.RuleOpts[logWriterModel, struct{}]{
			Pre: func(m logWriterModel, _ struct{}) bool { return !m.Blocked },
		},
	)

	unblockFSRule := stateful.StaticRule("UnblockFS", 3, gen.Const(struct{}{}),
		func(sut *logWriterSUT, _ struct{}) error {
			if err := os.RemoveAll(sut.logPath); err != nil {
				return err
			}
			return os.RemoveAll(sut.prevPath)
		},
		func(m *logWriterModel, _ struct{}, err error) error {
			if err != nil {
				return err
			}
			m.Blocked = false
			return nil
		},
		stateful.RuleOpts[logWriterModel, struct{}]{
			Pre: func(m logWriterModel, _ struct{}) bool { return m.Blocked },
		},
	)

	advanceClockRule := stateful.StaticRule("AdvanceClock", 4, gen.OneOf(3*time.Second, 5*time.Second, 6*time.Second),
		func(sut *logWriterSUT, delta time.Duration) struct{} {
			sut.now = sut.now.Add(delta)
			return struct{}{}
		},
		func(m *logWriterModel, delta time.Duration, _ struct{}) error {
			m.Now = m.Now.Add(delta)
			return nil
		},
	)

	type restartRes struct {
		Size int64
		Err  error
	}

	restartRule := stateful.StaticRule("ReopenRestart", 1, gen.Const(struct{}{}),
		func(sut *logWriterSUT, _ struct{}) restartRes {
			if err := sut.w.Close(); err != nil {
				return restartRes{Err: err}
			}
			w, err := openRotatingLogWriter(sut.logPath, sut.prevPath, sut.budget)
			if err != nil {
				return restartRes{Err: err}
			}
			w.now = func() time.Time { return sut.now }
			sut.w = w
			w.mu.Lock()
			sz := w.size
			w.mu.Unlock()
			return restartRes{Size: sz}
		},
		func(m *logWriterModel, _ struct{}, res restartRes) error {
			if res.Err != nil {
				return fmt.Errorf("ReopenRestart failed: %v", res.Err)
			}
			if res.Size <= 0 || res.Size > m.Budget {
				return fmt.Errorf("ReopenRestart size = %d, want (0, %d]", res.Size, m.Budget)
			}
			m.Unavailable = false
			m.RetryAt = time.Time{}
			m.FileSize = res.Size
			return nil
		},
		stateful.RuleOpts[logWriterModel, struct{}]{
			Pre: func(m logWriterModel, _ struct{}) bool { return !m.Blocked },
		},
	)

	startupBannerLen := int64(len("=== mako mobile node start 2006-01-02T15:04:05Z ===\n"))

	stateful.Run(t, stateful.Config[*logWriterSUT, logWriterModel]{
		MaxSteps: 28,
		NewSUT:   func() *logWriterSUT { return newLogWriterSUT(budget) },
		CloseSUT: func(s *logWriterSUT) { s.close() },
		NewModel: func() logWriterModel {
			return logWriterModel{
				Budget:   budget,
				Now:      time.Unix(1_700_000_000, 0),
				FileSize: startupBannerLen,
			}
		},
		Actions: []stateful.ActionSpec[*logWriterSUT, logWriterModel]{
			writeRule,
			blockFSRule,
			unblockFSRule,
			advanceClockRule,
			restartRule,
		},
		CheckInvariant: checkLogBudgetInvariant,
		AfterStep: func(t *homun.T, _ *logWriterSUT, m logWriterModel) {
			t.Target(float64(m.Recoveries*20 + m.Rotations*5 + m.Oversized*3))
			t.Cover("rotated", 30, m.Rotations > 0)
			t.Cover("oversized_capped", 30, m.Oversized > 0)
			t.Cover("reopen_recovered", 10, m.Recoveries > 0)
		},
	}, homun.WithChecks(80), homun.WithPropID("mobile_rotating_log_writer_stateful"))
}
