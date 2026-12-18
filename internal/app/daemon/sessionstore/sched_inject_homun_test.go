//go:build homun_inject

package sessionstore

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSessionStoreLeaseHomeGateShutdownSchedHomun(t *testing.T) {
	sessions := []string{"s0", "s1"}
	agents := []string{"claude", "codex"}

	homun.Check(t, func(t *homun.T) {
		doShutdown := t.Draw("do_shutdown", gen.Bool())
		nLeaseWorkers := t.Draw("lease_workers", gen.IntRange(2, 3))
		cancelWorker := t.Draw("cancel_worker", gen.Bool())

		st := New("node-sched", slog.New(slog.NewTextHandler(io.Discard, nil)))
		st.SetWriteFunc(func(string, []byte) error { return nil })

		// Track mutual exclusion invariants atomically across scheduled workers.
		var leaseHeld [2]atomic.Int32
		var homeReaders [2]atomic.Int32
		var homeExcl [2]atomic.Int32
		var vioMu sync.Mutex
		var violation string
		setVio := func(msg string) {
			vioMu.Lock()
			if violation == "" {
				violation = msg
			}
			vioMu.Unlock()
		}

		var sawExcl, sawShutdown, sawLeaseContend atomic.Bool

		sched.Run(t, sched.Config{PCTDepth: 3, MaxSteps: 15_000}, func(ctx context.Context) {
			var wg sync.WaitGroup

			// Lease + HomeRead + Commit workers contending on s0/s1 and claude/codex.
			for w := range nLeaseWorkers {
				sidIdx := w % len(sessions)
				agentIdx := w % len(agents)
				sid := sessions[sidIdx]
				ag := agents[agentIdx]

				wg.Add(1)
				go func(workerID, sIdx, aIdx int, sessionID, agent string) {
					defer wg.Done()
					lctx := ctx
					var cancel context.CancelFunc
					if cancelWorker && workerID == 1 {
						lctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
						defer cancel()
					}
					lease, err := st.AcquireLease(lctx, sessionID, LeaseStart)
					if err != nil {
						if !errors.Is(err, ErrShuttingDown) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
							setVio("unexpected AcquireLease err: " + err.Error())
						}
						return
					}
					if leaseHeld[sIdx].Add(1) > 1 {
						setVio("mutual exclusion violated on lease " + sessionID)
					}
					if workerID > 0 {
						sawLeaseContend.Store(true)
					}

					// Acquire home read gate while holding lease.
					hr, herr := st.AcquireHomeRead(lctx, agent, sessionID)
					if herr == nil {
						if homeExcl[aIdx].Load() > 0 {
							setVio("HomeRead overlapped HomeExclusive on " + agent)
						}
						homeReaders[aIdx].Add(1)

						_ = st.Commit(func(tx *Tx) error {
							if _, exists := st.Get(sessionID); !exists {
								_, err := tx.SeedRecord(lease, Record{
									ID: sessionID,
									Def: Definition{
										Agent:   agent,
										Sandbox: "workspace",
										Request: &protocol.OpenSession{Agent: agent, Project: "/repo/" + sessionID, NodeId: "node-sched"},
									},
									Place: Place{Project: "/repo/" + sessionID},
									Meta:  Meta{Name: "w"},
								})
								return err
							}
							return nil
						})

						homeReaders[aIdx].Add(-1)
						hr.Release()
					}

					leaseHeld[sIdx].Add(-1)
					lease.Release()
				}(w, sidIdx, agentIdx, sid, ag)
			}

			// Exclusive home-gate worker racing against HomeRead workers.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 3 {
					gate, busy := st.TryAcquireHomeExclusive("claude", "codex")
					if gate != nil {
						sawExcl.Store(true)
						if homeReaders[0].Load() > 0 || homeReaders[1].Load() > 0 {
							setVio("HomeExclusive acquired while HomeRead active")
						}
						if st.ActiveAgentCount("claude") != 0 || st.ActiveAgentCount("codex") != 0 {
							setVio("HomeExclusive acquired with non-zero ActiveAgentCount")
						}
						homeExcl[0].Add(1)
						homeExcl[1].Add(1)
						sched.Yield()
						homeExcl[0].Add(-1)
						homeExcl[1].Add(-1)
						gate.Release()
						return
					}
					_ = busy
					sched.Yield()
				}
			}()

			// Optional shutdown coordinator racing with active leases.
			if doShutdown {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sched.Yield()
					waits := st.BeginShutdown()
					sawShutdown.Store(true)
					for _, ch := range waits {
						<-ch
					}
					// After BeginShutdown, non-close leases MUST be rejected while LeaseClose works.
					if _, ok, err := st.TryAcquireLease("s0", LeaseStart); ok || !errors.Is(err, ErrShuttingDown) {
						setVio("TryAcquireLease(LeaseStart) not rejected during shutdown")
					}
					cl, ok, err := st.TryAcquireLease("s0", LeaseClose)
					if err != nil || !ok {
						setVio("TryAcquireLease(LeaseClose) failed during shutdown")
					} else {
						cl.Release()
					}
				}()
			}

			wg.Wait()
		})

		vioMu.Lock()
		v := violation
		vioMu.Unlock()
		if v != "" {
			t.Fatalf("invariant violation: %s", v)
		}
		if st.HasLease("s0") || st.HasLease("s1") {
			t.Fatalf("leaked active lease after all workers exited")
		}
		if st.ActiveAgentCount("claude") != 0 || st.ActiveAgentCount("codex") != 0 {
			t.Fatalf("leaked active agent home gate after all workers exited")
		}
		t.Cover("sessionstore:sched_excl", 30, sawExcl.Load())
		t.Cover("sessionstore:sched_shutdown", 30, sawShutdown.Load())
		t.Cover("sessionstore:sched_contend", 30, sawLeaseContend.Load())
	}, homun.WithWorkers(1), homun.WithChecks(60))
}
