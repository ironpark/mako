//go:build homun_inject

package fsutil_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/pkg/fsutil"
)

func TestWriteModeCrashConsistencyHomun(t *testing.T) {
	const mountRoot = "/simfsutil"
	const relPath = "state/config.bin"
	fullPath := filepath.Join(mountRoot, relPath)

	modes := []fs.FileMode{0o600, 0o640, 0o644, 0o700}

	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
		defer sim.MountDisk(mountRoot, disk)()
		defer sim.SetStrictDiskMount(true)()
		disk.AttachTrace(t, "fsutil")

		if err := disk.MkdirAll("state", 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := disk.SyncDir("."); err != nil {
			t.Fatalf("SyncDir root: %v", err)
		}
		if err := disk.SyncDir("state"); err != nil {
			t.Fatalf("SyncDir state: %v", err)
		}

		var hasCommitted bool
		var committedData []byte
		var committedMode fs.FileMode

		steps := t.Draw("steps", gen.IntRange(2, 12))
		for step := range steps {
			payload := t.Draw("payload", gen.Bytes(0, 512))
			mode := t.Draw("mode", gen.OneOf(modes...))
			faultKind := t.Draw("fault", gen.IntRange(0, 5))

			switch faultKind {
			case 0, 1:
				// Normal write: once WriteMode returns nil, EVERY crash projection
				// must still contain the exact new payload and mode (durability).
				if err := fsutil.WriteMode(fullPath, payload, mode); err != nil {
					t.Fatalf("step %d: WriteMode failed unexpectedly: %v", step, err)
				}
				hasCommitted = true
				committedData = bytes.Clone(payload)
				committedMode = mode

				for plan, crashed := range disk.CrashStates(64) {
					got, err := crashed.ReadFile(relPath)
					if err != nil {
						t.Fatalf("step %d: WriteMode returned nil but file missing/unreadable after crash %+v: %v", step, plan, err)
					}
					if !bytes.Equal(got, committedData) {
						t.Fatalf("step %d: WriteMode not durable across crash %+v: got len=%d, want len=%d", step, plan, len(got), len(committedData))
					}
					fi, err := crashed.Stat(relPath)
					if err != nil {
						t.Fatalf("step %d: Stat after crash %+v: %v", step, plan, err)
					}
					if fi.Mode().Perm() != committedMode {
						t.Fatalf("step %d: mode after crash %+v = %o, want %o", step, plan, fi.Mode().Perm(), committedMode)
					}
				}
				t.Cover("fsutil:durable_commit", 30, true)

			case 2, 3:
				// Intra-operation power loss after k mutating ops: file must be
				// atomically either previous committed version or complete new version.
				after := t.Draw("arm_after", gen.IntRange(0, 8))
				keep := t.Draw("crash_keep", gen.IntRange(0, 8))
				skip := t.Draw("crash_skip", gen.IntRange(0, 4))
				torn := t.Draw("crash_torn", gen.IntRange(0, 128))
				disk.ArmPowerLoss(after, sim.CrashPlan{Keep: keep, Skip: skip, Torn: torn})

				err := fsutil.WriteMode(fullPath, payload, mode)
				if disk.IsDead() {
					disk.Reboot()
				} else {
					disk.ClearFaults()
				}
				got, rerr := disk.ReadFile(relPath)
				if errors.Is(rerr, os.ErrNotExist) {
					if hasCommitted {
						t.Fatalf("step %d: committed file vanished after armed power loss (err=%v)", step, err)
					}
				} else if rerr != nil {
					t.Fatalf("step %d: ReadFile after reboot: %v", step, rerr)
				} else {
					fi, serr := disk.Stat(relPath)
					if serr != nil {
						t.Fatalf("step %d: Stat after reboot: %v", step, serr)
					}
					matchesOld := hasCommitted && bytes.Equal(got, committedData) && fi.Mode().Perm() == committedMode
					matchesNew := bytes.Equal(got, payload) && fi.Mode().Perm() == mode
					if !matchesOld && !matchesNew {
						t.Fatalf("step %d: torn/corrupted file after power loss (err=%v): got len=%d mode=%o, old len=%d mode=%o, new len=%d mode=%o",
							step, err, len(got), fi.Mode().Perm(), len(committedData), committedMode, len(payload), mode)
					}
					if matchesNew {
						hasCommitted = true
						committedData = bytes.Clone(payload)
						committedMode = mode
					}
				}
				if err == nil && !bytes.Equal(got, payload) {
					t.Fatalf("step %d: WriteMode returned nil despite armed power loss but content reverted", step)
				}
				t.Cover("fsutil:armed_power_loss", 20, errors.Is(err, sim.ErrPowerLoss))

			case 4:
				// Inject write/sync I/O error: previous committed state must survive
				// and this failed call must not leak any new temp file.
				beforeEntries, derr := disk.ReadDir("state")
				if derr != nil {
					t.Fatalf("step %d: ReadDir before: %v", step, derr)
				}
				if t.Draw("fail_sync", gen.Bool()) {
					disk.FailNextSync(0, errors.New("injected sync error"))
				} else {
					disk.FailNextWrite(0, 32, errors.New("injected write error"))
				}
				err := fsutil.WriteMode(fullPath, payload, mode)
				disk.ClearFaults()
				if err == nil {
					// Empty payload may not trigger write error if Write isn't called or writes 0 bytes;
					// if it succeeded, it must be durable.
					hasCommitted = true
					committedData = bytes.Clone(payload)
					committedMode = mode
				} else {
					t.Cover("fsutil:io_fault_preserved", 15, true)
					if hasCommitted {
						got, rerr := disk.ReadFile(relPath)
						if rerr != nil || !bytes.Equal(got, committedData) {
							t.Fatalf("step %d: committed file damaged after I/O fault (%v): rerr=%v", step, err, rerr)
						}
					}
					afterEntries, derr := disk.ReadDir("state")
					if derr != nil {
						t.Fatalf("step %d: ReadDir after: %v", step, derr)
					}
					if len(afterEntries) > len(beforeEntries) {
						t.Fatalf("step %d: leaked temp file after I/O error (%v): before=%d after=%d", step, err, len(beforeEntries), len(afterEntries))
					}
				}

			case 5:
				// Tight capacity fault: ENOSPC must never corrupt previous committed file.
				if len(payload) > 0 {
					disk.SetCapacity(int64(len(committedData) + len(payload)/2))
					err := fsutil.WriteMode(fullPath, payload, mode)
					disk.ClearFaults()
					if err == nil {
						hasCommitted = true
						committedData = bytes.Clone(payload)
						committedMode = mode
					} else {
						t.Cover("fsutil:enospc_preserved", 10, true)
						if hasCommitted {
							got, rerr := disk.ReadFile(relPath)
							if rerr != nil || !bytes.Equal(got, committedData) {
								t.Fatalf("step %d: committed file damaged after ENOSPC (%v): rerr=%v", step, err, rerr)
							}
						}
					}
				}
			}
		}
	}, homun.WithWorkers(1), homun.WithChecks(80))
}
