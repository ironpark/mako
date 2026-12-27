package sessionstore

import (
	"fmt"
	"os"
	"testing"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// FuzzRestartKeepsReports: whatever a run's agent reports, and the user
// renames, while the run is restarted in place, any number of times and
// whether or not the restart goes through, is in the session's Record as soon
// as it is accepted, and on disk once flushed.
func FuzzRestartKeepsReports(f *testing.F) {
	const (
		opRestart = iota
		opLive
		opConversation
		opTitle
		opProvider
		opHint
		opRename
		opCount
	)
	// A report of each kind in the middle of a restart, then live again.
	f.Add([]byte{opRestart, opConversation, opTitle, opProvider, opHint, opRename, opLive})
	// The same, the restart never done.
	f.Add([]byte{opRestart, opConversation, opTitle, opProvider, opHint})
	// Reports on both sides of two restarts, one tried twice.
	f.Add([]byte{opTitle, opRestart, opRestart, opTitle, opLive, opConversation, opRestart, opConversation, opLive, opHint})

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 32 {
			ops = ops[:32]
		}
		s, dir := newTempStore(t, "n")
		s.SetWriteFunc(func(path string, data []byte) error { return os.WriteFile(path, data, 0o600) })
		l, err := s.AcquireLease(t.Context(), "s1", LeaseStart)
		if err != nil {
			t.Fatal(err)
		}
		def := Definition{NodeID: "n", Agent: "codex", Request: &protocol.OpenSession{Agent: "codex"}}
		var run *Run
		if err := s.Commit(func(tx *Tx) (err error) {
			run, err = tx.BeginRun(l, def, Place{}, ExecState{RunID: "r"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(func(tx *Tx) error {
			_, err := tx.CommitRun(l, run, CommitRunOpts{Def: def, Conv: Conversation{ConversationID: "first"}, Exec: ExecState{RunID: "r"}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		l.Release()

		conv, title, name, hint, cols := "first", "", "", "", uint32(0)
		check := func(where string, s *Store) {
			t.Helper()
			rec, ok := s.Get("s1")
			if !ok {
				t.Fatalf("%s: no record", where)
			}
			gotHint := ""
			if h := rec.Restore.Hint; h != nil {
				gotHint = h.Argv[0]
			}
			if rec.Conv.ConversationID != conv || rec.Meta.Title != title || rec.Meta.AutoTitle != title || rec.Meta.Name != name || gotHint != hint || rec.Provider.Cols != cols {
				t.Fatalf("%s: conversation %q title %q/%q name %q hint %q cols %d;\nwant %q %q %q %q %d", where,
					rec.Conv.ConversationID, rec.Meta.Title, rec.Meta.AutoTitle, rec.Meta.Name, gotHint, rec.Provider.Cols,
					conv, title, name, hint, cols)
			}
		}
		for i, op := range ops {
			value := fmt.Sprintf("v%d", i)
			ok, err := true, error(nil)
			switch op % opCount {
			case opRestart:
				ok, err = s.RunSetPhaseAndExec(run, PhaseStarting, func(ex *ExecState) { ex.RunID = value })
			case opLive:
				ok, err = s.RunSetPhaseAndExec(run, PhaseLive, nil)
			case opConversation:
				ok, err = s.RunBindConversation(run, ConversationUpdate{ConversationID: &value})
				conv = value
			case opTitle:
				ok = s.RunSetAgentTitle(run, value, value)
				title = value
			case opProvider:
				cols = uint32(i + 1)
				ok = s.RunReportProvider(run, ProviderUpdate{Cols: &cols})
			case opHint:
				ok, _ = s.RunSetHint(run, &resume.Hint{Argv: []string{value}})
				hint = value
			case opRename:
				_, err = s.SetName("s1", value)
				name = value
			}
			if !ok || err != nil {
				t.Fatalf("op %d (%d) = %v, %v", i, op%opCount, ok, err)
			}
			check(fmt.Sprintf("after op %d (%d)", i, op%opCount), s)
		}

		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
		again := New("n", testLogger())
		if _, err := again.Load(dir, "n"); err != nil {
			t.Fatal(err)
		}
		check("on disk", again)
	})
}
