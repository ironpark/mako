//go:build homun_inject

package providervault_test

import (
	"errors"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/internal/sys/providervault"
)

func TestVaultCrashConsistencyHomun(t *testing.T) {
	const mountRoot = "/simprovidervault"

	slots := []string{
		providervault.ProviderAnthropic,
		providervault.ProviderOpenAI,
		providervault.ProviderGoogle,
		"text_model:https://api.example.com:443",
	}
	secrets := []string{
		"sk-ant-111",
		"sk-openai-222",
		"sk-gemini-333",
		"sk-custom-444",
	}

	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
		defer sim.MountDisk(mountRoot, disk)()
		defer sim.SetStrictDiskMount(true)()
		disk.AttachTrace(t, "providervault")

		if err := disk.SyncAll(); err != nil {
			t.Fatalf("SyncAll: %v", err)
		}

		v := providervault.New(mountRoot, nil, "no keychain")
		durable := map[string]string{}
		sawDeleteLast := false
		sawPowerLoss := false

		verifyCrashDurable := func(step int, want map[string]string) {
			for plan, crashed := range disk.CrashStates(32) {
				// Mount crashed snapshot at a separate prefix to reload cleanly.
				const checkRoot = "/simprovidervault_check"
				unmount := sim.MountDisk(checkRoot, crashed)
				checkV := providervault.New(checkRoot, nil, "no keychain")
				for _, slot := range slots {
					got, ok, err := checkV.Get(slot)
					if err != nil {
						unmount()
						t.Fatalf("step %d: crash %+v Get(%s): %v", step, plan, slot, err)
					}
					wval, wok := want[slot]
					if ok != wok || got != wval {
						unmount()
						t.Fatalf("step %d: crash %+v slot %s = (%q, %v), want (%q, %v)",
							step, plan, slot, got, ok, wval, wok)
					}
				}
				unmount()
			}
		}

		steps := t.Draw("steps", gen.IntRange(3, 14))
		for step := range steps {
			slot := t.Draw("slot", gen.OneOf(slots...))
			op := t.Draw("op", gen.IntRange(0, 3))

			next := make(map[string]string, len(durable)+1)
			for k, val := range durable {
				next[k] = val
			}

			switch op {
			case 0, 1:
				// Normal Set or Delete: once it returns nil, MUST survive every CrashState.
				isDelete := op == 1 && len(durable) > 0
				if isDelete {
					// Prefer deleting an existing slot so we frequently hit delete-last.
					for k := range durable {
						slot = k
						break
					}
					wasLast := len(durable) == 1
					if err := v.Delete(slot); err != nil {
						t.Fatalf("step %d: Delete(%s): %v", step, slot, err)
					}
					delete(next, slot)
					if wasLast {
						sawDeleteLast = true
					}
				} else {
					val := t.Draw("secret", gen.OneOf(secrets...))
					if err := v.Set(slot, val); err != nil {
						t.Fatalf("step %d: Set(%s): %v", step, slot, err)
					}
					next[slot] = val
				}
				durable = next
				verifyCrashDurable(step, durable)

			case 2:
				// Armed power loss mid-Set or mid-Delete: rebooted vault MUST match
				// either previous durable state or next state, never torn/corrupt.
				after := t.Draw("arm_after", gen.IntRange(0, 8))
				keep := t.Draw("keep", gen.IntRange(0, 6))
				skip := t.Draw("skip", gen.IntRange(0, 3))
				torn := t.Draw("torn", gen.IntRange(0, 128))
				disk.ArmPowerLoss(after, sim.CrashPlan{Keep: keep, Skip: skip, Torn: torn})

				var err error
				if t.Draw("crash_delete", gen.Bool()) && len(durable) > 0 {
					for k := range durable {
						slot = k
						break
					}
					delete(next, slot)
					err = v.Delete(slot)
				} else {
					val := t.Draw("secret", gen.OneOf(secrets...))
					next[slot] = val
					err = v.Set(slot, val)
				}
				if disk.IsDead() {
					sawPowerLoss = true
					disk.Reboot()
				} else {
					disk.ClearFaults()
				}

				reloaded := providervault.New(mountRoot, nil, "no keychain")
				gotMap := map[string]string{}
				for _, s := range slots {
					val, ok, gerr := reloaded.Get(s)
					if gerr != nil {
						t.Fatalf("step %d: reload Get(%s): %v", step, s, gerr)
					}
					if ok {
						gotMap[s] = val
					}
				}
				matchesOld := vaultMapsEqual(gotMap, durable)
				matchesNew := vaultMapsEqual(gotMap, next)
				if !matchesOld && !matchesNew {
					t.Fatalf("step %d: torn vault state after power loss (err=%v): got=%v old=%v new=%v",
						step, err, gotMap, durable, next)
				}
				if err == nil && !matchesNew {
					t.Fatalf("step %d: op returned nil despite power loss, yet state reverted to old", step)
				}
				v = reloaded
				durable = gotMap

			case 3:
				// I/O fault on Set: must not corrupt durable or in-memory state.
				val := t.Draw("secret", gen.OneOf(secrets...))
				if t.Draw("fail_sync", gen.Bool()) {
					disk.FailNextSync(0, errors.New("injected sync err"))
				} else {
					disk.FailNextWrite(0, 32, errors.New("injected write err"))
				}
				err := v.Set(slot, val)
				disk.ClearFaults()
				if err == nil {
					next[slot] = val
					durable = next
				} else {
					check := providervault.New(mountRoot, nil, "no keychain")
					for _, s := range slots {
						got, ok, gerr := check.Get(s)
						if gerr != nil {
							t.Fatalf("step %d: check Get(%s): %v", step, s, gerr)
						}
						wval, wok := durable[s]
						if ok != wok || got != wval {
							t.Fatalf("step %d: disk mutated after failed Set(%v): %s=(%q,%v) want (%q,%v)",
								step, err, s, got, ok, wval, wok)
						}
					}
				}
			}
		}

		t.Cover("providervault:delete_last", 25, sawDeleteLast)
		t.Cover("providervault:power_loss", 25, sawPowerLoss)
	}, homun.WithWorkers(1), homun.WithChecks(60))
}

func vaultMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
