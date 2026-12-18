//go:build homun_inject

package routines_test

import (
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/internal/agent/routines"
)

func TestRoutinesClockAndStateCrashConsistencyHomun(t *testing.T) {
	const mountRoot = "/simroutines"

	validCrons := []string{
		"*/5 * * * *",
		"0 9 * * 1-5",
		"30 23 31 12 *",
		"0 0 29 2 *",
		"@hourly",
		"@every 15m",
	}
	impossibleCrons := []string{
		"0 0 31 2 *",
		"0 0 31 4 *",
		"0 0 30 2 *",
	}

	homun.Check(t, func(t *homun.T) {
		year := t.Draw("year", gen.OneOf(2025, 2026, 2028, 2031, 2032))
		month := time.Month(t.Draw("month", gen.IntRange(1, 12)))
		day := t.Draw("day", gen.IntRange(1, 28))
		jumpSec := t.Draw("jump_sec", gen.IntRange(-7200, 7200))

		homun.SyncTest(t, func(t *homun.T) {
			disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
			defer sim.MountDisk(mountRoot, disk)()
			defer sim.SetStrictDiskMount(true)()

			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n0"},
				BaseTime: time.Date(year, month, day, 23, 55, 0, 0, time.UTC),
			})
			defer clk.Close()
			defer sim.BindClock(clk.Node("n0"))()

			// Jump wall clock forward or backward before validating cron schedules.
			clk.JumpWall("n0", time.Duration(jumpSec)*time.Second)

			goodExpr := t.Draw("good_cron", gen.OneOf(validCrons...))
			r := routines.Routine{
				ID:       "r1",
				Name:     "Nightly",
				Project:  "/repo/app",
				Agent:    "claude",
				Schedule: goodExpr,
				Prompt:   "check tests",
			}
			if err := r.Validate(); err != nil {
				t.Fatalf("valid routine %q failed Validate() at %s: %v", goodExpr, clk.Node("n0").Now(), err)
			}

			badExpr := t.Draw("bad_cron", gen.OneOf(impossibleCrons...))
			rBad := r
			rBad.Schedule = badExpr
			if err := rBad.Validate(); err == nil {
				t.Fatalf("impossible routine %q passed Validate() at %s", badExpr, clk.Node("n0").Now())
			}

			// Verify SaveState durability across CrashStates & armed power loss.
			state1 := map[string]routines.TriggerState{
				"r1": {
					Source:         "cron:/repo/app",
					LastCronMinute: clk.Node("n0").Now().Unix() / 60,
					Baselined:      true,
					PRWatermark:    42,
				},
			}
			if err := routines.SaveState(mountRoot, state1); err != nil {
				t.Fatalf("SaveState 1: %v", err)
			}
			for plan, crashed := range disk.CrashStates(32) {
				const checkMount = "/simroutines_check"
				unmount := sim.MountDisk(checkMount, crashed)
				got, lerr := routines.LoadState(checkMount)
				unmount()
				if lerr != nil || got["r1"].PRWatermark != 42 || got["r1"].LastCronMinute != state1["r1"].LastCronMinute {
					t.Fatalf("crash %+v lost routines state: err=%v got=%+v", plan, lerr, got)
				}
			}

			// Armed power loss during second SaveState: must recover to state1 or state2.
			state2 := map[string]routines.TriggerState{
				"r1": {
					Source:         "cron:/repo/app",
					LastCronMinute: state1["r1"].LastCronMinute + 5,
					Baselined:      true,
					PRWatermark:    99,
				},
			}
			disk.ArmPowerLoss(t.Draw("arm_after", gen.IntRange(0, 6)), sim.CrashPlan{Keep: t.Draw("keep", gen.IntRange(0, 5))})
			err := routines.SaveState(mountRoot, state2)
			hitPL := disk.IsDead()
			if hitPL {
				disk.Reboot()
			} else {
				disk.ClearFaults()
			}
			got, lerr := routines.LoadState(mountRoot)
			if lerr != nil {
				t.Fatalf("LoadState after power loss (save err=%v): %v", err, lerr)
			}
			if got["r1"].PRWatermark != 42 && got["r1"].PRWatermark != 99 {
				t.Fatalf("corrupted routines state after power loss: %+v", got)
			}
			if err == nil && got["r1"].PRWatermark != 99 {
				t.Fatalf("SaveState returned nil despite power loss, yet state reverted to 42")
			}

			t.Cover("routines:clock_jump_back", 30, jumpSec < 0)
			t.Cover("routines:state_power_loss", 25, hitPL)
		})
	}, homun.WithWorkers(1), homun.WithChecks(60))
}
