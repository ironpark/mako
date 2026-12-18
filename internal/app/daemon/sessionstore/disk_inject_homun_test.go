//go:build homun_inject

package sessionstore_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/encoding/protojson"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func makeLegacyV1Bytes(t *homun.T, nodeID string, ids []string, secretMarker string) []byte {
	sessions := make(map[string]json.RawMessage, len(ids))
	for i, id := range ids {
		info := &protocol.SessionInfo{
			Id:      id,
			NodeId:  nodeID,
			Agent:   "claude",
			Name:    fmt.Sprintf("sess-%d", i),
			Project: fmt.Sprintf("/repo/%s", id),
		}
		req := &protocol.OpenSession{
			Agent:   "claude",
			Project: fmt.Sprintf("/repo/%s", id),
			NodeId:  nodeID,
		}
		if secretMarker != "" {
			req.Env = map[string]string{
				"API_KEY": secretMarker,
			}
		}
		infoRaw, err := protojson.Marshal(info)
		if err != nil {
			t.Fatalf("marshal info: %v", err)
		}
		reqRaw, err := protojson.Marshal(req)
		if err != nil {
			t.Fatalf("marshal req: %v", err)
		}
		entryObj := map[string]any{
			"info":    json.RawMessage(infoRaw),
			"request": json.RawMessage(reqRaw),
			"sandbox": "workspace",
		}
		eb, err := json.Marshal(entryObj)
		if err != nil {
			t.Fatalf("marshal entry: %v", err)
		}
		sessions[id] = eb
	}
	doc := map[string]any{
		"version":  1,
		"node_id":  nodeID,
		"sessions": sessions,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal v1: %v", err)
	}
	return append(raw, '\n')
}

func TestSessionStoreV1MigrationCrashConsistencyHomun(t *testing.T) {
	const mountRoot = "/simsessionmig"
	const nodeID = "node-mig"

	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
		defer sim.MountDisk(mountRoot, disk)()
		defer sim.SetStrictDiskMount(true)()
		disk.AttachTrace(t, "sessionstore-mig")

		nSess := t.Draw("num_sessions", gen.IntRange(1, 3))
		ids := make([]string, nSess)
		for i := range nSess {
			ids[i] = fmt.Sprintf("s-%d", i)
		}
		withSecret := t.Draw("with_secret", gen.Bool())
		secretMarker := ""
		if withSecret {
			secretMarker = "MAKO_SUPER_SECRET_TOKEN_987654321"
		}
		v1Raw := makeLegacyV1Bytes(t, nodeID, ids, secretMarker)

		if err := disk.WriteFile(sessionstore.V1Filename, v1Raw, 0o600); err != nil {
			t.Fatalf("seed v1: %v", err)
		}
		preMigratedBak := withSecret && t.Draw("pre_migrated_bak", gen.Bool())
		if preMigratedBak {
			// Simulate an older Mako upgrade that left an unscrubbed backup + sha256
			// alongside sessions.v2.json before scrubLegacyV1FilesOnDisk existed.
			mig, merr := sessionstore.MigrateV1(v1Raw, nodeID)
			if merr != nil {
				t.Fatalf("seed MigrateV1: %v", merr)
			}
			v2Seed, merr := json.MarshalIndent(mig.File, "", "  ")
			if merr != nil {
				t.Fatalf("marshal v2 seed: %v", merr)
			}
			if err := disk.WriteFile(sessionstore.V2Filename, append(v2Seed, '\n'), 0o600); err != nil {
				t.Fatalf("seed v2: %v", err)
			}
			if err := disk.WriteFile(sessionstore.V1Filename+".bak", v1Raw, 0o600); err != nil {
				t.Fatalf("seed bak: %v", err)
			}
			oldSum := sha256.Sum256(v1Raw)
			if err := disk.WriteFile(sessionstore.V1Filename+".bak.sha256",
				[]byte(hex.EncodeToString(oldSum[:])+"  "+sessionstore.V1Filename+"\n"), 0o600); err != nil {
				t.Fatalf("seed sha: %v", err)
			}
		}
		if err := disk.SyncAll(); err != nil {
			t.Fatalf("SyncAll seed: %v", err)
		}

		// Crash rounds: interrupt Load with armed power loss up to 2 times,
		// then run a clean recovery Load.
		crashRounds := t.Draw("crash_rounds", gen.IntRange(1, 2))
		hitPowerLoss := false
		for range crashRounds {
			after := t.Draw("arm_after", gen.IntRange(0, 24))
			keep := t.Draw("keep", gen.IntRange(0, 12))
			skip := t.Draw("skip", gen.IntRange(0, 4))
			torn := t.Draw("torn", gen.IntRange(0, 128))
			disk.ArmPowerLoss(after, sim.CrashPlan{Keep: keep, Skip: skip, Torn: torn})

			st := sessionstore.New(nodeID, quietLogger())
			_, err := st.Load(mountRoot, nodeID)
			if disk.IsDead() {
				hitPowerLoss = true
				disk.Reboot()
			} else {
				disk.ClearFaults()
			}
			if err != nil && !errors.Is(err, sim.ErrPowerLoss) {
				t.Fatalf("Load failed with non-power-loss error during crash round: %v", err)
			}
		}

		// Final clean recovery boot must ALWAYS succeed.
		st := sessionstore.New(nodeID, quietLogger())
		if _, err := st.Load(mountRoot, nodeID); err != nil {
			t.Fatalf("recovery Load failed after power loss: %v", err)
		}

		// Verify all sessions survived recovery.
		for _, id := range ids {
			rec, ok := st.Get(id)
			if !ok {
				t.Fatalf("session %q missing after recovery Load", id)
			}
			if rec.Def.Sandbox != "workspace" {
				t.Fatalf("session %q sandbox = %q, want workspace", id, rec.Def.Sandbox)
			}
		}

		// Exhaustively verify durability & zero secret leakage across all crash states.
		for plan, crashed := range disk.CrashStates(64) {
			v2Bytes, err := crashed.ReadFile(sessionstore.V2Filename)
			if err != nil {
				t.Fatalf("sessions.v2.json missing after crash %+v post-recovery: %v", plan, err)
			}
			parsed, err := sessionstore.ParseFileV2(v2Bytes, nodeID)
			if err != nil {
				t.Fatalf("ParseFileV2 failed on crashed image %+v: %v", plan, err)
			}
			if len(parsed.Records) != len(ids) {
				t.Fatalf("crashed image %+v record count = %d, want %d", plan, len(parsed.Records), len(ids))
			}

			if secretMarker != "" {
				for _, fname := range []string{
					sessionstore.V2Filename,
					sessionstore.V1Filename,
					sessionstore.V1Filename + ".bak",
				} {
					raw, rerr := crashed.ReadFile(fname)
					if errors.Is(rerr, os.ErrNotExist) {
						continue
					}
					if rerr != nil {
						t.Fatalf("read %s on crashed image %+v: %v", fname, plan, rerr)
					}
					if bytes.Contains(raw, []byte(secretMarker)) {
						t.Fatalf("plaintext request.env secret leaked in %s after crash %+v", fname, plan)
					}
				}
			}

			// If backup sha256 file exists, it MUST match sessions.json.bak.
			shaRaw, shaErr := crashed.ReadFile(sessionstore.V1Filename + ".bak.sha256")
			if shaErr == nil {
				bakRaw, bakErr := crashed.ReadFile(sessionstore.V1Filename + ".bak")
				if bakErr != nil {
					t.Fatalf("sha256 file exists without backup after crash %+v: %v", plan, bakErr)
				}
				fields := strings.Fields(string(shaRaw))
				if len(fields) == 0 {
					t.Fatalf("empty sha256 file after crash %+v", plan)
				}
				sum := sha256.Sum256(bakRaw)
				wantHex := hex.EncodeToString(sum[:])
				if fields[0] != wantHex {
					t.Fatalf("backup sha256 mismatch after crash %+v: file=%s actual=%s", plan, fields[0], wantHex)
				}
			}
		}

		t.Cover("sessionstore:mig_power_loss", 30, hitPowerLoss)
		t.Cover("sessionstore:mig_secret_scrubbed", 25, withSecret && hitPowerLoss)
	}, homun.WithWorkers(1), homun.WithChecks(60))
}

func TestSessionStoreCommitCrashConsistencyHomun(t *testing.T) {
	const mountRoot = "/simsessioncommit"
	const nodeID = "node-commit"

	sessIDs := []string{"s0", "s1", "s2"}
	names := []string{"Alpha", "Beta", "Gamma", "Delta"}

	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
		defer sim.MountDisk(mountRoot, disk)()
		defer sim.SetStrictDiskMount(true)()
		disk.AttachTrace(t, "sessionstore-commit")

		st := sessionstore.New(nodeID, quietLogger())
		if _, err := st.Load(mountRoot, nodeID); err != nil {
			t.Fatalf("initial Load: %v", err)
		}

		// Snapshot of durable session names known on disk.
		durableNames := map[string]string{}
		sawPowerLoss := false
		sawIOFault := false

		snapshotMatches := func(parsed *sessionstore.FileV2, want map[string]string) bool {
			if len(parsed.Records) != len(want) {
				return false
			}
			for id, name := range want {
				rec, ok := parsed.Records[id]
				if !ok || rec.Meta.Name != name {
					return false
				}
			}
			return true
		}

		steps := t.Draw("steps", gen.IntRange(3, 12))
		for step := range steps {
			sid := t.Draw("sid", gen.OneOf(sessIDs...))
			name := t.Draw("name", gen.OneOf(names...))
			op := t.Draw("op", gen.IntRange(0, 3))

			// Prepare candidate next durable map if this op succeeds.
			nextNames := make(map[string]string, len(durableNames)+1)
			for k, v := range durableNames {
				nextNames[k] = v
			}

			applyCommit := func() error {
				if _, exists := durableNames[sid]; !exists {
					nextNames[sid] = name
					lease, ok, lerr := st.TryAcquireLease(sid, sessionstore.LeaseStart)
					if lerr != nil || !ok {
						return fmt.Errorf("acquire lease %s: ok=%v err=%v", sid, ok, lerr)
					}
					defer lease.Release()
					return st.Commit(func(tx *sessionstore.Tx) error {
						_, err := tx.SeedRecord(lease, sessionstore.Record{
							ID: sid,
							Def: sessionstore.Definition{
								Agent:   "claude",
								Sandbox: "workspace",
								Request: &protocol.OpenSession{
									Agent:   "claude",
									Project: "/repo/" + sid,
									NodeId:  nodeID,
								},
							},
							Place: sessionstore.Place{Project: "/repo/" + sid},
							Meta:  sessionstore.Meta{Name: name},
						})
						return err
					})
				}
				nextNames[sid] = name
				_, err := st.SetName(sid, name)
				return err
			}

			switch op {
			case 0, 1:
				// Normal commit: must be durable across all CrashStates.
				if err := applyCommit(); err != nil {
					t.Fatalf("step %d: normal commit failed: %v", step, err)
				}
				durableNames = nextNames
				for plan, crashed := range disk.CrashStates(32) {
					raw, err := crashed.ReadFile(sessionstore.V2Filename)
					if err != nil {
						t.Fatalf("step %d: v2 missing after crash %+v: %v", step, plan, err)
					}
					parsed, err := sessionstore.ParseFileV2(raw, nodeID)
					if err != nil {
						t.Fatalf("step %d: ParseFileV2 failed after crash %+v: %v", step, plan, err)
					}
					if !snapshotMatches(parsed, durableNames) {
						t.Fatalf("step %d: crashed state %+v diverged from durableNames %v", step, plan, durableNames)
					}
				}

			case 2:
				// Armed power loss mid-commit: after reboot, fresh Load MUST succeed
				// and match either previous durableNames OR nextNames.
				after := t.Draw("arm_after", gen.IntRange(0, 8))
				keep := t.Draw("keep", gen.IntRange(0, 6))
				skip := t.Draw("skip", gen.IntRange(0, 3))
				torn := t.Draw("torn", gen.IntRange(0, 128))
				disk.ArmPowerLoss(after, sim.CrashPlan{Keep: keep, Skip: skip, Torn: torn})

				err := applyCommit()
				if disk.IsDead() {
					sawPowerLoss = true
					disk.Reboot()
				} else {
					disk.ClearFaults()
				}

				reloaded := sessionstore.New(nodeID, quietLogger())
				if _, lerr := reloaded.Load(mountRoot, nodeID); lerr != nil {
					t.Fatalf("step %d: reload after power loss failed (commit err=%v): %v", step, err, lerr)
				}
				gotNames := map[string]string{}
				for _, rec := range reloaded.AllRecords() {
					gotNames[rec.ID] = rec.Meta.Name
				}
				matchesOld := mapsEqual(gotNames, durableNames)
				matchesNew := mapsEqual(gotNames, nextNames)
				if !matchesOld && !matchesNew {
					t.Fatalf("step %d: torn store state after power loss (err=%v): got=%v old=%v new=%v",
						step, err, gotNames, durableNames, nextNames)
				}
				if err == nil && !matchesNew {
					t.Fatalf("step %d: commit returned nil despite power loss, yet state reverted to old", step)
				}
				st = reloaded
				durableNames = gotNames

			case 3:
				// Inject write/sync fault: Commit must fail without corrupting disk or in-memory state.
				if t.Draw("fail_sync", gen.Bool()) {
					disk.FailNextSync(0, errors.New("injected sync err"))
				} else {
					disk.FailNextWrite(0, 32, errors.New("injected write err"))
				}
				err := applyCommit()
				disk.ClearFaults()
				if err == nil {
					durableNames = nextNames
				} else {
					sawIOFault = true
					// Reload from disk must still equal durableNames.
					check := sessionstore.New(nodeID, quietLogger())
					if _, lerr := check.Load(mountRoot, nodeID); lerr != nil {
						t.Fatalf("step %d: reload after IO fault failed: %v", step, lerr)
					}
					gotNames := map[string]string{}
					for _, rec := range check.AllRecords() {
						gotNames[rec.ID] = rec.Meta.Name
					}
					if !mapsEqual(gotNames, durableNames) {
						t.Fatalf("step %d: disk state mutated on failed commit (%v): got=%v want=%v", step, err, gotNames, durableNames)
					}
					// In-memory store must also not have partial state.
					memNames := map[string]string{}
					for _, rec := range st.AllRecords() {
						memNames[rec.ID] = rec.Meta.Name
					}
					if !mapsEqual(memNames, durableNames) {
						t.Fatalf("step %d: in-memory state mutated on failed commit (%v): got=%v want=%v", step, err, memNames, durableNames)
					}
				}
			}
		}

		// Keep imports clean; verify sorted key stability.
		keys := make([]string, 0, len(durableNames))
		for k := range durableNames {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		t.Cover("sessionstore:commit_power_loss", 25, sawPowerLoss)
		t.Cover("sessionstore:commit_io_fault", 20, sawIOFault)
	}, homun.WithWorkers(1), homun.WithChecks(60))
}

func mapsEqual(a, b map[string]string) bool {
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

var _ = filepath.Join
