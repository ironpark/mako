package daemon

import (
	"context"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
)

func mustCheckTestLaunch(t testing.TB, d *Daemon, agentName, dir string, raw agentspec.Launch) launchgate.CheckedLaunch {
	t.Helper()
	cl, err := d.checkLaunchAndSandbox(context.Background(), raw, checkLaunchOpts{
		AgentName: agentName,
		Dir:       dir,
	})
	if err != nil {
		t.Fatalf("checkLaunchAndSandbox(%s): %v", agentName, err)
	}
	return cl
}

// seedTestRecord inserts or replaces rec in d.storeSessions() via SeedRecord.
func seedTestRecord(t testing.TB, d *Daemon, rec sessionstore.Record) *sessionstore.Record {
	t.Helper()
	if rec.ID == "" {
		t.Fatal("seedTestRecord: empty record ID")
	}
	if rec.Def.NodeID == "" {
		rec.Def.NodeID = d.config().NodeID
	}
	lease, err := d.storeSessions().AcquireLease(context.Background(), rec.ID, sessionstore.LeaseStart)
	if err != nil {
		t.Fatalf("seedTestRecord(%s): acquire lease: %v", rec.ID, err)
	}
	defer lease.Release()
	var out *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var serr error
		out, serr = tx.SeedRecord(lease, rec)
		return serr
	}); err != nil {
		t.Fatalf("seedTestRecord(%s): commit: %v", rec.ID, err)
	}
	return out
}

// seedTestRecordWithRun seeds rec and attaches an active durable Run in phase.
func seedTestRecordWithRun(t testing.TB, d *Daemon, rec sessionstore.Record, phase sessionstore.RunPhase, exec sessionstore.ExecState) (*sessionstore.Record, *sessionstore.Run) {
	t.Helper()
	out := seedTestRecord(t, d, rec)
	rp := sessionstore.RunPersist{
		SessionID: out.ID,
		Phase:     phase,
		Launch:    out.Def.Clone(),
		Place:     out.Place.Clone(),
		Exec:      exec.Clone(),
	}
	run := d.storeSessions().ReattachRun(out.ID, rp, nil)
	// Persist the attached Run if a backing path is configured.
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.RunSetExec(run, func(*sessionstore.ExecState) {})
		return err
	}); err != nil {
		t.Fatalf("seedTestRecordWithRun(%s): persist run: %v", rec.ID, err)
	}
	return out, run
}

// deleteTestRecord removes id from d.storeSessions() via DeleteSession.
func deleteTestRecord(t testing.TB, d *Daemon, id string) {
	t.Helper()
	lease, err := d.storeSessions().AcquireLease(context.Background(), id, sessionstore.LeaseClose)
	if err != nil {
		t.Fatalf("deleteTestRecord(%s): acquire lease: %v", id, err)
	}
	defer lease.Release()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.DeleteSession(lease)
	}); err != nil {
		t.Fatalf("deleteTestRecord(%s): commit: %v", id, err)
	}
}

// mustTestRecord fetches id from d.storeSessions() or fails the test.
func mustTestRecord(t testing.TB, d *Daemon, id string) *sessionstore.Record {
	t.Helper()
	rec, ok := d.storeSessions().Get(id)
	if !ok {
		t.Fatalf("expected session record %q to exist in sessionstore", id)
	}
	return rec
}
