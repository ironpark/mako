//go:build homun_inject

package agentstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func sampleTreeJSON(label string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"kind":"text","text":%q}`, label))
}

func TestAgentStoreClockJumpHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		backward := t.Draw("backward", gen.Bool())
		magSec := t.Draw("jump_mag_sec", gen.IntRange(10, 300))
		jumpSec := magSec
		if backward {
			jumpSec = -magSec
		}
		rateScale := t.Draw("rate_scale", gen.OneOf(0.5, 1.0, 2.0))

		homun.SyncTest(t, func(t *homun.T) {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes: []sim.NodeID{"n0"},
				InitialRates: map[sim.NodeID]float64{
					"n0": rateScale,
				},
			})
			defer clk.Close()
			defer sim.BindClock(clk.Node("n0"))()

			st := New(nil)
			defer st.Shutdown()

			name, err := st.Show("sess1", "claude", "b1", "Title", sampleTreeJSON("init"))
			if err != nil {
				t.Fatalf("Show: %v", err)
			}

			// Exhaust the 1-second Update rate limit burst (updatesPerSecond = 10).
			for i := range updatesPerSecond {
				if err := st.Update("sess1", "b1", nil, sampleTreeJSON(fmt.Sprintf("u%d", i))); err != nil {
					t.Fatalf("Update #%d before limit failed: %v", i, err)
				}
			}
			// 11th update in the same instant must be rate-limited.
			if err := st.Update("sess1", "b1", nil, sampleTreeJSON("over")); err == nil {
				t.Fatalf("expected Update #%d to be rate-limited", updatesPerSecond+1)
			}

			// Inject an NTP wall-clock jump (backward or forward).
			clk.JumpWall("n0", time.Duration(jumpSec)*time.Second)

			// Advance virtual time cleanly past the 1-second rate window even at 0.5x rate.
			homun.Advance(2500 * time.Millisecond)

			// After >1s of real/virtual time elapsed, rate limiter MUST have recovered
			// and NOT stayed wedged by a backward wall-clock jump.
			if err := st.Update("sess1", "b1", nil, sampleTreeJSON("after-jump")); err != nil {
				t.Fatalf("Update remained wedged after %ds wall jump + 2.5s advance (%s): %v", jumpSec, name, err)
			}

			t.Cover("agentstore:clock_jump_backward", 30, jumpSec < 0)
			t.Cover("agentstore:clock_jump_forward", 30, jumpSec > 0)
		})
	}, homun.WithWorkers(1), homun.WithChecks(60))
}

func TestAgentStoreConcurrentSchedHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		doWatch := t.Draw("do_watch", gen.Bool())
		doCloseSession := t.Draw("do_close_session", gen.Bool())

		var notifyCount atomic.Int64
		var sawWatchUpdate atomic.Bool

		sched.Run(t, sched.Config{PCTDepth: 3, MaxSteps: 15_000}, func(ctx context.Context) {
			st := New(func() {
				notifyCount.Add(1)
				sched.Yield()
			})

			var wg sync.WaitGroup

			// Worker 1: Show + Updates + Close on b1.
			wg.Add(1)
			go func() {
				defer wg.Done()
				name, err := st.Show("sessA", "claude", "b1", "One", sampleTreeJSON("v0"))
				if err != nil {
					return
				}
				sched.Yield()
				_ = st.Update("sessA", "b1", nil, sampleTreeJSON("v1"))
				sched.Yield()
				_, _, _ = st.Event(&protocol.BlockEvent{Block: name, Kind: "click"})
				_ = st.Close("sessA", "b1")
			}()

			// Worker 2: Show + Update on b2, racing with CloseSession.
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := st.Show("sessA", "claude", "b2", "Two", sampleTreeJSON("w0"))
				if err != nil {
					return
				}
				sched.Yield()
				_ = st.Update("sessA", "b2", nil, sampleTreeJSON("w1"))
			}()

			// Worker 3: Optional Watch subscriber racing with updates and CloseSession.
			if doWatch {
				wg.Add(1)
				go func() {
					defer wg.Done()
					wctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
					defer cancel()
					for range 4 {
						err := st.Watch(wctx, Name("sessA", "b1"), func(_ *protocol.BlockUpdate) error {
							sawWatchUpdate.Store(true)
							return nil
						})
						if err == nil || wctx.Err() != nil {
							return
						}
						sched.Yield()
					}
				}()
			}

			// Worker 4: Optional CloseSession racing with Show/Update/Watch.
			if doCloseSession {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sched.Yield()
					st.CloseSession("sessA")
				}()
			}

			wg.Wait()
			st.CloseSession("sessA")
			st.Shutdown()

			if got := st.List(); len(got) != 0 {
				t.Fatalf("blocks remained after CloseSession: %d", len(got))
			}
		})

		t.Cover("agentstore:sched_notify", 50, notifyCount.Load() > 0)
		t.Cover("agentstore:sched_watch", 20, sawWatchUpdate.Load())
	}, homun.WithWorkers(1), homun.WithChecks(60))
}
