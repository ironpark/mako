package sessionstore

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// FuzzSessionStoreNeverPersistsRequestEnv verifies that arbitrary OpenSession.Env
// keys and secret-like values NEVER survive Definition.Clone, Definition JSON
// round-trips, Store.Commit operations (BeginRun, CommitRun, CommitSwitch, Move,
// MarkClosing, SeedRecord), MigrateV1, scrubLegacyV1RequestEnv, or Store.Load
// on legacy v2 files.
func FuzzSessionStoreNeverPersistsRequestEnv(f *testing.F) {
	f.Add("ANTHROPIC_API_KEY", "sk-ant-api03-fuzz-secret-0123456789")
	f.Add("OPENAI_API_KEY", "sk-proj-fuzz-secret-abcdef")
	f.Add("HOME", "/tmp/secret-home-token-99999")
	f.Add("CODEX_HOME", "/tmp/codex-secret-token-88888")
	f.Add("MAKO_PLUGINS", "plugin-secret-marker-77777")
	f.Add("AGENT_MAKO_PLUGINS", "agent-plugin-secret-66666")
	f.Add("CUSTOM_KEY", "op://vault/item/field-secret")
	f.Add("KEYCHAIN_VAR", "keychain://mako/secret-token")
	f.Add("JSON_ESCAPE", "quote\"slash\\newline\nctrl\x00\x1f<tag>&end")
	f.Add("EMPTY_VAL", "")

	f.Fuzz(func(t *testing.T, key, val string) {
		const markerPrefix = "MAKO_FUZZ_ENV_SECRET_"
		secretVal := markerPrefix + val + "_END"
		if key == "" {
			key = "FUZZ_EMPTY_KEY"
		}
		env := map[string]string{
			key:            secretVal,
			"HOME":         "/tmp/" + markerPrefix + "HOME",
			"MAKO_PLUGINS": markerPrefix + "PLUGINS",
		}
		encodedSecret, err := json.Marshal(secretVal)
		if err != nil {
			t.Fatalf("marshal secretVal: %v", err)
		}
		encodedInner := bytes.Trim(encodedSecret, `"`)
		markers := [][]byte{[]byte(markerPrefix)}
		if len(encodedInner) > 0 {
			markers = append(markers, encodedInner)
		}

		assertNoMarkers := func(where string, data []byte) {
			t.Helper()
			for _, m := range markers {
				if bytes.Contains(data, m) {
					t.Fatalf("%s leaked request.env marker %q:\n%s", where, string(m), string(data))
				}
			}
		}

		// 1. Definition.Clone and Definition MarshalJSON/UnmarshalJSON.
		def := Definition{
			NodeID:  "node-fuzz",
			Agent:   "shell",
			Profile: "default",
			Request: &protocol.OpenSession{
				NodeId:  "node-fuzz",
				Agent:   "shell",
				Project: "/tmp/project",
				Env:     env,
			},
		}
		cloned := def.Clone()
		if len(cloned.Request.GetEnv()) != 0 {
			t.Fatalf("Definition.Clone retained Request.Env: %v", cloned.Request.GetEnv())
		}
		rawDef, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("Marshal Definition: %v", err)
		}
		assertNoMarkers("Definition.MarshalJSON", rawDef)
		var decoded Definition
		if err := json.Unmarshal(rawDef, &decoded); err != nil {
			t.Fatalf("Unmarshal Definition: %v", err)
		}
		if len(decoded.Request.GetEnv()) != 0 {
			t.Fatalf("Definition.UnmarshalJSON retained Request.Env: %v", decoded.Request.GetEnv())
		}

		// 2. Store lifecycle with in-memory write capture (zero fsync bottleneck):
		// SeedRecord -> BeginRun -> CommitRun -> Move -> CommitSwitch -> MarkClosing.
		store := New("node-fuzz", testLogger())
		store.BindPath(filepath.Join(t.TempDir(), V2Filename), "node-fuzz")
		var written []byte
		store.SetWriteFunc(func(_ string, data []byte) error {
			assertNoMarkers("Store.Commit", data)
			written = bytes.Clone(data)
			return nil
		})
		lease, err := store.AcquireLease(t.Context(), "s1", LeaseStart)
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		defer lease.Release()

		if err := store.Commit(func(tx *Tx) error {
			_, serr := tx.SeedRecord(lease, Record{ID: "s1", Def: def, Place: Place{Project: "/tmp/project"}})
			return serr
		}); err != nil {
			t.Fatalf("SeedRecord: %v", err)
		}
		if rec, ok := store.Get("s1"); !ok || len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("SeedRecord retained Request.Env: ok=%v env=%v", ok, rec.Def.Request.GetEnv())
		}

		var run *Run
		if err := store.Commit(func(tx *Tx) error {
			var berr error
			run, berr = tx.BeginRun(lease, def, Place{Project: "/tmp/project"}, ExecState{RunID: "r1"})
			return berr
		}); err != nil {
			t.Fatalf("BeginRun: %v", err)
		}
		if rp, ok := store.RunPersist("s1"); !ok || len(rp.Launch.Request.GetEnv()) != 0 {
			t.Fatalf("BeginRun retained Request.Env: ok=%v env=%v", ok, rp.Launch.Request.GetEnv())
		}

		if err := store.Commit(func(tx *Tx) error {
			_, cerr := tx.CommitRun(lease, run, CommitRunOpts{
				Def:   def,
				Place: Place{Project: "/tmp/project"},
			})
			return cerr
		}); err != nil {
			t.Fatalf("CommitRun: %v", err)
		}
		if rec, ok := store.Get("s1"); !ok || len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("CommitRun retained Request.Env: ok=%v env=%v", ok, rec.Def.Request.GetEnv())
		}

		if err := store.Commit(func(tx *Tx) error {
			_, merr := tx.Move(lease, MoveOpts{
				Place:   Place{Project: "/tmp/worktree"},
				Request: def.Request,
			})
			return merr
		}); err != nil {
			t.Fatalf("Move: %v", err)
		}
		if rec, ok := store.Get("s1"); !ok || len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("Move retained Request.Env: ok=%v env=%v", ok, rec.Def.Request.GetEnv())
		}

		if err := store.Commit(func(tx *Tx) error {
			_, serr := tx.CommitSwitch(lease, SwitchOpts{Def: def})
			return serr
		}); err != nil {
			t.Fatalf("CommitSwitch: %v", err)
		}
		if rec, ok := store.Get("s1"); !ok || len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("CommitSwitch retained Request.Env: ok=%v env=%v", ok, rec.Def.Request.GetEnv())
		}

		if err := store.Commit(func(tx *Tx) error {
			return tx.MarkClosing(lease)
		}); err != nil {
			t.Fatalf("MarkClosing: %v", err)
		}
		if len(written) == 0 {
			t.Fatal("expected Commit to write serialized sessions.v2.json")
		}

		// 3. MigrateV1 + scrubLegacyV1RequestEnv on legacy v1 sessions.json containing request.env.
		v1Payload := map[string]any{
			"node_id": "node-fuzz",
			"sessions": map[string]any{
				"s1": map[string]any{
					"info": map[string]any{
						"id": "s1", "node_id": "node-fuzz", "agent": "shell", "project": "/tmp/project",
					},
					"request": map[string]any{
						"agent":   "shell",
						"project": "/tmp/project",
						"env":     env,
					},
				},
			},
		}
		v1Bytes, err := json.Marshal(v1Payload)
		if err != nil {
			t.Fatalf("marshal v1: %v", err)
		}
		mig, err := MigrateV1(v1Bytes, "node-fuzz")
		if err != nil {
			t.Fatalf("MigrateV1: %v", err)
		}
		if len(mig.File.Records["s1"].Def.Request.GetEnv()) != 0 {
			t.Fatalf("MigrateV1 retained Request.Env: %v", mig.File.Records["s1"].Def.Request.GetEnv())
		}
		v2FromV1, err := marshalFileV2("node-fuzz", mig.File.Records, mig.File.Runs)
		if err != nil {
			t.Fatalf("marshalFileV2 from v1: %v", err)
		}
		assertNoMarkers("MigrateV1 -> sessions.v2.json", v2FromV1)

		scrubbedV1, changed, err := scrubLegacyV1RequestEnv(v1Bytes)
		if err != nil {
			t.Fatalf("scrubLegacyV1RequestEnv: %v", err)
		}
		if !changed {
			t.Fatal("scrubLegacyV1RequestEnv failed to detect non-empty request.env")
		}
		assertNoMarkers("scrubLegacyV1RequestEnv", scrubbedV1)

		// 4. Store.Load on legacy v2 sessions.v2.json containing plaintext request.env.
		v2Dir := t.TempDir()
		v2Payload := map[string]any{
			"version": FormatVersion,
			"node_id": "node-fuzz",
			"records": map[string]any{
				"s1": map[string]any{
					"id":  "s1",
					"rev": 1,
					"def": map[string]any{
						"node_id": "node-fuzz",
						"agent":   "shell",
						"request": map[string]any{
							"agent":   "shell",
							"project": "/tmp/project",
							"env":     env,
						},
					},
					"place": map[string]any{"project": "/tmp/project"},
				},
			},
			"runs": map[string]any{
				"s2": map[string]any{
					"session_id": "s2",
					"phase":      string(PhaseStarting),
					"launch": map[string]any{
						"node_id": "node-fuzz",
						"agent":   "shell",
						"request": map[string]any{
							"agent":   "shell",
							"project": "/tmp/project",
							"env":     env,
						},
					},
					"place": map[string]any{"project": "/tmp/project"},
				},
			},
		}
		v2Bytes, err := json.Marshal(v2Payload)
		if err != nil {
			t.Fatalf("marshal v2: %v", err)
		}
		if err := os.WriteFile(filepath.Join(v2Dir, V2Filename), v2Bytes, 0o600); err != nil {
			t.Fatalf("write v2: %v", err)
		}
		v2Store := New("node-fuzz", testLogger())
		rewritten := false
		v2Store.SetWriteFunc(func(_ string, data []byte) error {
			assertNoMarkers("Store.Load v2 rewrite", data)
			rewritten = true
			return nil
		})
		if _, err := v2Store.Load(v2Dir, "node-fuzz"); err != nil {
			t.Fatalf("Store.Load v2: %v", err)
		}
		if !rewritten {
			t.Fatal("Store.Load v2 did not rewrite sessions.v2.json containing plaintext request.env")
		}
		if rec, ok := v2Store.Get("s1"); !ok || len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("Store.Load v2 record retained Request.Env: ok=%v env=%v", ok, rec.Def.Request.GetEnv())
		}
		if rp, ok := v2Store.RunPersist("s2"); !ok || len(rp.Launch.Request.GetEnv()) != 0 {
			t.Fatalf("Store.Load v2 run retained Request.Env: ok=%v env=%v", ok, rp.Launch.Request.GetEnv())
		}
	})
}
