package sessionstore

import (
	"testing"
	"time"
)

// A commit that checked its Lease is over before another holds the session.
func TestReleaseWaitsForACommitByTheLease(t *testing.T) {
	s := New("node", nil)
	lease, err := s.AcquireLease(t.Context(), "s1", LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	if err := s.Commit(func(tx *Tx) error {
		if _, err := tx.SeedRecord(lease, Record{ID: "s1"}); err != nil {
			return err
		}
		go func() {
			lease.Release()
			close(released)
		}()
		select {
		case <-released:
			t.Error("the lease was released amid the commit")
		case <-time.After(100 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-released
	next, err := s.AcquireLease(t.Context(), "s1", LeaseClose)
	if err != nil {
		t.Fatal(err)
	}
	next.Release()
}

// A commit that panics holds up neither its Lease nor the commits after it.
func TestAPanicInACommitLeavesTheStoreFree(t *testing.T) {
	s := New("node", nil)
	lease, err := s.AcquireLease(t.Context(), "s1", LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		func() {
			defer func() { _ = recover() }()
			defer lease.Release()
			_ = s.Commit(func(*Tx) error { panic("at it") })
		}()
		_ = s.Commit(func(*Tx) error { return nil })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the store is held for good")
	}
}
