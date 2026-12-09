package sessionstore

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func FuzzMigrateV1(f *testing.F) {
	// Corrupt / invalid / fail-closed seeds.
	f.Add([]byte(``), "node-1")
	f.Add([]byte(`   `), "node-1")
	f.Add([]byte(`null`), "node-1")
	f.Add([]byte(`[]`), "node-1")
	f.Add([]byte(`123`), "node-1")
	f.Add([]byte(`{corrupt`), "node-1")
	f.Add([]byte(`{"version":2,"node_id":"node-1","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":99,"node_id":"node-1","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":-1,"node_id":"node-1","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"other-node","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"node-1","sessions":{"s1":null}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"node-1","sessions":{"s1":"bad"}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"node-1","sessions":{"s1":{"info":"not-proto"}}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"node-1","sessions":{"s1":{"request":[]}}}`), "node-1")

	// Valid minimal seeds (version omitted, version 0, version 1).
	f.Add([]byte(`{"node_id":"node-1","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":0,"node_id":"node-1","sessions":{}}`), "node-1")
	f.Add([]byte(`{"version":1,"node_id":"node-1","sessions":{}}`), "node-1")

	// Rich legacy v1 seed with Sandbox, PinnedRepo, PinnedRemote, ExternalRemote,
	// Conv, Meta, ephemeral UI fields, Intent -> Runs, and pending_promotion -> LegacyPromotions.
	f.Add([]byte(`{
		"version": 1,
		"node_id": "node-1",
		"sessions": {
			"s1": {
				"run_id": "0123456789abcdef",
				"codex_run_id": "fedcba9876543210",
				"intent": "live",
				"agent_pid": 4321,
				"info": {
					"id": "s1",
					"node_id": "node-1",
					"agent": "agent-a",
					"profile": "default",
					"agent_protocol": "acp",
					"headless": true,
					"name": "Alpha",
					"auto_title": "Auto Alpha",
					"title": "Title Alpha",
					"project": "/repo/wt1",
					"worktree": {"repo": "/repo", "path": "/repo/wt1", "branch": "feat/a"},
					"conversation_id": "conv-a",
					"controls": {"models": ["m1"], "fast_mode": true},
					"goal": {"source": "agent-a", "status": "active", "text": "finish"},
					"fast_mode": true,
					"cols": 120,
					"rows": 40,
					"turns": 5,
					"state": "running",
					"busy": true,
					"idle": true,
					"status": "working"
				},
				"request": {
					"node_id": "node-1",
					"agent": "agent-a",
					"project": "/repo/wt1"
				},
				"transcript_path": "/tr/s1.jsonl",
				"acp_session_id": "acp-1",
				"acp": {"transport": "acphttp", "protocol_version": "v2", "agent_session_id": "acp-1", "endpoint": "http://127.0.0.1:7777"},
				"acp_init": {"version": 2},
				"parent_session": "p0",
				"parent_node": "node-0",
				"plugin_id": "plug-a",
				"plugin_install_id": 3,
				"pinned_repo": "/repo",
				"pinned_remote": "origin",
				"sandbox": "workspace",
				"segments": [{"agent": "agent-b", "conversation_id": "seg-1", "switched_at": "2026-04-01T00:00:00Z"}],
				"pending_handoff": "ho-1",
				"force_fresh": true,
				"pending_promotion": {
					"repo": "/repo",
					"worktree_path": "/repo/wt1",
					"branch": "feat/a",
					"snapshot_prefix": "refs/mako/promote/s1",
					"phase": "made"
				},
				"turn_checkpoint": {"commit": "abc123", "captured": true, "seq": 0},
				"resume_hint": {"argv": ["sh", "-l"], "cwd": "/repo/wt1", "source": "osc7577", "updated_at": "2026-04-01T00:00:00Z"},
				"was_running": true,
				"restored": false,
				"work_dir": "/repo/wt1",
				"omp_transcript_expected": true,
				"external_remote": true,
				"exempt_adb_ports": [5558, 5555, 5558]
			},
			"s2": {
				"info": {
					"id": "s2",
					"node_id": "ssh:remote",
					"agent": "shell",
					"name": "Beta",
					"project": "/other"
				},
				"sandbox": "workspace-ssh",
				"pending_promotion": {
					"repo": "/repo",
					"worktree_path": "/repo/wt-mismatch",
					"branch": "feat/b",
					"phase": "intended"
				}
			}
		}
	}`), "node-1")

	// Additional R9 migration seed: empty non-nil pinned_repo, starting/stopping intents,
	// moved/orphaned promotions, and sandboxed SSH session.
	f.Add([]byte(`{
		"version": 1,
		"node_id": "node-1",
		"sessions": {
			"s-start": {
				"intent": "starting",
				"run_id": "aaaa1111bbbb2222",
				"sandbox": "workspace-ssh",
				"pinned_repo": "",
				"pinned_remote": "",
				"was_running": false,
				"info": {"id": "s-start", "agent": "codex", "name": "StartMidCrash", "state": "starting"}
			},
			"s-stop": {
				"intent": "stopping",
				"sandbox": "workspace",
				"parent_session": "s-parent",
				"parent_node": "node-1",
				"plugin_id": "plug-1",
				"plugin_install_id": 7,
				"pending_handoff": "handoff-body",
				"force_fresh": true,
				"info": {"id": "s-stop", "agent": "omp", "project": "/repo/wt-moved", "worktree": {"repo": "/repo", "path": "/repo/wt-moved", "branch": "feat/m"}},
				"pending_promotion": {"repo": "/repo", "worktree_path": "/repo/wt-moved", "branch": "feat/m", "phase": "moved"}
			}
		}
	}`), "node-1")

	f.Fuzz(func(t *testing.T, data []byte, nodeID string) {
		res, err := MigrateV1(data, nodeID)

		// Independent fail-closed checks on raw input.
		trimmed := bytes.TrimSpace(data)
		mustFail := len(trimmed) == 0 || trimmed[0] != '{'
		var raw legacyV1File
		if !mustFail {
			if uerr := json.Unmarshal(trimmed, &raw); uerr != nil {
				mustFail = true
			}
		}
		if !mustFail {
			if raw.Version != nil && (*raw.Version > 1 || *raw.Version < 0) {
				mustFail = true
			}
			if raw.NodeID != nodeID {
				mustFail = true
			}
		}
		if !mustFail {
			for _, v := range raw.Sessions {
				tv := bytes.TrimSpace(v)
				if len(tv) == 0 || tv[0] != '{' {
					mustFail = true
					break
				}
			}
		}

		if mustFail {
			if err == nil {
				t.Fatalf("MigrateV1 did not fail closed on invalid input (nodeID=%q): %q", nodeID, data)
			}
			return
		}
		if err != nil {
			// Other fail-closed rejections (e.g. malformed entry or protojson) are expected.
			return
		}

		if res.File.Version != FormatVersion {
			t.Fatalf("Version = %d, want %d", res.File.Version, FormatVersion)
		}
		if res.File.NodeID != nodeID {
			t.Fatalf("NodeID = %q, want %q", res.File.NodeID, nodeID)
		}

		// Determinism / idempotence: calling MigrateV1 twice must produce identical output.
		res2, err2 := MigrateV1(data, nodeID)
		if err2 != nil {
			t.Fatalf("second MigrateV1 failed after first succeeded: %v", err2)
		}
		v2Bytes1, err := marshalFileV2(nodeID, res.File.Records, res.File.Runs)
		if err != nil {
			t.Fatalf("marshalFileV2 #1: %v", err)
		}
		v2Bytes2, err := marshalFileV2(nodeID, res2.File.Records, res2.File.Runs)
		if err != nil {
			t.Fatalf("marshalFileV2 #2: %v", err)
		}
		if !reflect.DeepEqual(canonicalJSONTree(t, v2Bytes1), canonicalJSONTree(t, v2Bytes2)) {
			t.Fatalf("MigrateV1 is not deterministic!\n#1:\n%s\n#2:\n%s", v2Bytes1, v2Bytes2)
		}
		if !reflect.DeepEqual(res.LegacyPromotions, res2.LegacyPromotions) {
			t.Fatalf("LegacyPromotions not deterministic: %+v vs %+v", res.LegacyPromotions, res2.LegacyPromotions)
		}

		// Lossless JSON round-trip through ParseFileV2.
		parsed, err := ParseFileV2(v2Bytes1, nodeID)
		if err != nil {
			t.Fatalf("ParseFileV2 failed on MigrateV1 output: %v\n%s", err, v2Bytes1)
		}
		v2BytesRT, err := marshalFileV2(nodeID, parsed.Records, parsed.Runs)
		if err != nil {
			t.Fatalf("marshalFileV2 round-trip: %v", err)
		}
		if !reflect.DeepEqual(canonicalJSONTree(t, v2Bytes1), canonicalJSONTree(t, v2BytesRT)) {
			t.Fatalf("ParseFileV2 round-trip is not lossless!\nbefore:\n%s\nafter:\n%s", v2Bytes1, v2BytesRT)
		}

		// 100% field preservation oracle for every session.
		if len(res.File.Records) != len(raw.Sessions) {
			t.Fatalf("record count = %d, want %d", len(res.File.Records), len(raw.Sessions))
		}
		promoByID := make(map[string]LegacyPromotion, len(res.LegacyPromotions))
		for _, lp := range res.LegacyPromotions {
			promoByID[lp.SessionID] = lp
		}

		expectedPromos := 0
		for id, entryBytes := range raw.Sessions {
			var e legacyV1Entry
			if err := json.Unmarshal(entryBytes, &e); err != nil {
				t.Fatalf("re-unmarshal valid entry %q: %v", id, err)
			}
			info := &protocol.SessionInfo{}
			if len(e.Info) > 0 && string(bytes.TrimSpace(e.Info)) != "null" {
				if err := protoUnmarshal.Unmarshal(e.Info, info); err != nil {
					t.Fatalf("re-unmarshal valid info %q: %v", id, err)
				}
			}

			rec, ok := res.File.Records[id]
			if !ok || rec == nil {
				t.Fatalf("missing migrated record %q", id)
			}
			if rec.ID != id {
				t.Fatalf("record ID = %q, want %q", rec.ID, id)
			}
			if rec.Def.Sandbox != e.Sandbox {
				t.Fatalf("session %q: Sandbox = %q, want %q", id, rec.Def.Sandbox, e.Sandbox)
			}
			if !strPtrEqual(rec.Def.PinnedRepo, e.PinnedRepo) {
				t.Fatalf("session %q: PinnedRepo mismatch", id)
			}
			if !strPtrEqual(rec.Def.PinnedRemote, e.PinnedRemote) {
				t.Fatalf("session %q: PinnedRemote mismatch", id)
			}
			if rec.Def.ExternalRemote != e.ExternalRemote {
				t.Fatalf("session %q: ExternalRemote = %v, want %v", id, rec.Def.ExternalRemote, e.ExternalRemote)
			}
			if rec.Def.ParentID != e.ParentID || rec.Def.ParentNodeID != e.ParentNodeID ||
				rec.Def.PluginID != e.PluginID || rec.Def.PluginInstallID != e.PluginInstallID {
				t.Fatalf("session %q: lineage mismatch: got=%+v", id, rec.Def)
			}
			if rec.Outbox.PendingHandoff != e.PendingHandoff || rec.Outbox.ForceFresh != e.ForceFresh {
				t.Fatalf("session %q: Outbox mismatch: got=%+v", id, rec.Outbox)
			}
			if rec.Restore.WasRunning != e.WasRunning {
				t.Fatalf("session %q: WasRunning = %v, want %v", id, rec.Restore.WasRunning, e.WasRunning)
			}
			if (rec.Checkpoint == nil) != (e.TurnCheckpoint == nil) {
				t.Fatalf("session %q: Checkpoint presence mismatch", id)
			}
			if rec.Meta.Name != info.GetName() || rec.Meta.AutoTitle != info.GetAutoTitle() || rec.Meta.Title != info.GetTitle() {
				t.Fatalf("session %q: Meta mismatch: got=%+v", id, rec.Meta)
			}
			if rec.Conv.ConversationID != info.GetConversationId() ||
				rec.Conv.TranscriptPath != e.TranscriptPath ||
				rec.Conv.ACPSessionID != e.ACPSessionID ||
				rec.Conv.OMPTranscriptExpected != e.OMPTranscriptExpected ||
				len(rec.Conv.Segments) != len(e.Segments) {
				t.Fatalf("session %q: Conv mismatch: got=%+v", id, rec.Conv)
			}

			// SynthesizeStoppedInfo must never carry ephemeral UI fields.
			stopped := SynthesizeStoppedInfo(rec, nodeID)
			if stopped.State != protocol.StateStopped || stopped.Busy || stopped.Idle || stopped.Status != "" ||
				stopped.Approval != nil || stopped.Dialog != nil || stopped.AuthError != nil ||
				stopped.ProgramStatus != nil || len(stopped.Tasks) != 0 || stopped.Caps != 0 {
				t.Fatalf("session %q: SynthesizeStoppedInfo leaked ephemeral UI state: %+v", id, stopped)
			}

			// Intent -> Runs check.
			rp, hasRun := res.File.Runs[id]
			if e.Intent != "" {
				if !hasRun {
					t.Fatalf("session %q: Intent=%q did not produce RunPersist", id, e.Intent)
				}
				if rp.Phase != RunPhase(e.Intent) || rp.Launch.Sandbox != e.Sandbox ||
					rp.Exec.RunID != e.RunID || rp.Exec.CodexRunID != e.CodexRunID ||
					rp.Exec.AgentPID != e.AgentPID ||
					!slices.Equal(rp.Exec.ExemptADBPorts, normalizePorts(e.ExemptADBPorts)) {
					t.Fatalf("session %q: RunPersist mismatch: got=%+v", id, rp)
				}
			} else if hasRun {
				t.Fatalf("session %q: empty Intent unexpectedly produced RunPersist", id)
			}

			// pending_promotion -> LegacyPromotions check.
			if e.PendingPromotion != nil {
				expectedPromos++
				lp, ok := promoByID[id]
				if !ok {
					t.Fatalf("session %q: pending_promotion missing from LegacyPromotions", id)
				}
				if lp.Repo != e.PendingPromotion.Repo ||
					lp.WorktreePath != e.PendingPromotion.WorktreePath ||
					lp.Branch != e.PendingPromotion.Branch ||
					lp.SnapshotPrefix != e.PendingPromotion.SnapshotPrefix ||
					lp.Phase != e.PendingPromotion.Phase {
					t.Fatalf("session %q: LegacyPromotion mismatch: got=%+v want=%+v", id, lp, e.PendingPromotion)
				}
				wantMatched := rec.Place.Worktree.GetPath() != "" &&
					e.PendingPromotion.WorktreePath != "" &&
					cleanPathEqual(rec.Place.Worktree.GetPath(), e.PendingPromotion.WorktreePath)
				if lp.MatchedPlace != wantMatched {
					t.Fatalf("session %q: LegacyPromotion.MatchedPlace = %v, want %v", id, lp.MatchedPlace, wantMatched)
				}
			}
		}
		if len(res.LegacyPromotions) != expectedPromos {
			t.Fatalf("LegacyPromotions count = %d, want %d", len(res.LegacyPromotions), expectedPromos)
		}
	})
}
