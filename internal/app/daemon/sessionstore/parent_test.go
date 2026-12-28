package sessionstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// FuzzSetParent has sessions join and leave each other's teams in any order:
// none ends in a ring, one refused changes nothing, and each remembers who
// started it.
func FuzzSetParent(f *testing.F) {
	f.Add([]byte{0x12, 0x23, 0x31, 0x1f, 0x31})
	f.Add([]byte{0x01, 0x10, 0x00, 0x0f, 0x43, 0x32, 0x24})
	f.Fuzz(func(t *testing.T, ops []byte) {
		s := New("node", nil)
		const n = 5
		started := map[string]string{"s1": "s0", "s2": "s1"}
		for i := range n {
			id := fmt.Sprint("s", i)
			lease, err := s.AcquireLease(context.Background(), id, LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(func(tx *Tx) error {
				_, err := tx.SeedRecord(lease, Record{ID: id, Def: Definition{ParentID: started[id]}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			lease.Release()
		}
		parents := map[string]string{"s1": "s0", "s2": "s1"}
		for _, op := range ops {
			id, parent := fmt.Sprint("s", int(op>>4)%n), ""
			if op&0xf < n {
				parent = fmt.Sprint("s", op&0xf)
			}
			ring := false
			for up := parent; up != ""; up = parents[up] {
				ring = ring || up == id
			}
			err := s.Commit(func(tx *Tx) error {
				_, _, err := tx.SetParent(id, parent)
				return err
			})
			if ring != errors.Is(err, ErrOwnTeam) || !ring && err != nil {
				t.Fatalf("%s under %q of %v: %v", id, parent, parents, err)
			}
			if !ring {
				parents[id] = parent
			}
			for i := range n {
				id := fmt.Sprint("s", i)
				rec, _ := s.Get(id)
				if rec.Def.ParentID != parents[id] {
					t.Fatalf("%s is led by %q, want %q", id, rec.Def.ParentID, parents[id])
				}
				if rec.Def.Starter() != started[id] {
					t.Fatalf("%s was started by %q, want %q", id, rec.Def.Starter(), started[id])
				}
				if want := parents[id] != "" && parents[id] != started[id]; rec.Def.Joined != want {
					t.Fatalf("%s joined %v, want %v", id, rec.Def.Joined, want)
				}
			}
		}
	})
}
