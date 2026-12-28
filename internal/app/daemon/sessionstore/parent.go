package sessionstore

import (
	"errors"
	"fmt"
)

// ErrOwnTeam is why a session cannot be led by one it leads itself.
var ErrOwnTeam = errors.New("an agent cannot join its own team")

// SetParent has session id led by the session parent of this node, or by none
// with "", whoever started it. It is independent of any Lease, as a rename is:
// the session's program goes on, and a start or switch under way keeps what is
// set here. It reports who led it before, and whether that changed.
func (tx *Tx) SetParent(id, parent string) (prev string, changed bool, err error) {
	cur := tx.nextRecords[id]
	if cur == nil {
		return "", false, fmt.Errorf("unknown session %q", id)
	}
	if parent != "" && tx.nextRecords[parent] == nil {
		return "", false, fmt.Errorf("unknown session %q", parent)
	}
	if cur.Def.ParentNodeID != "" {
		return "", false, errors.New("an agent led from another node stays in its team")
	}
	prev = cur.Def.ParentID
	if prev == parent {
		return prev, false, nil
	}
	seen := map[string]bool{}
	for up := parent; up != "" && !seen[up]; {
		if up == id {
			return "", false, ErrOwnTeam
		}
		seen[up] = true
		rec := tx.nextRecords[up]
		if rec == nil || rec.Def.ParentNodeID != "" {
			break
		}
		up = rec.Def.ParentID
	}
	rec := tx.mutRecord(id)
	starter := rec.Def.Starter()
	rec.Def.ParentID = parent
	rec.Def.Joined = parent != "" && parent != starter
	rec.Def.StartedBy = ""
	if parent != starter {
		rec.Def.StartedBy = starter
	}
	rec.Rev++
	tx.dirty = true
	return prev, true, nil
}

// LedBy lists the sessions of this node that session id leads, whoever started
// them.
func (tx *Tx) LedBy(id string) []string {
	var ids []string
	for led, rec := range tx.nextRecords {
		if rec.Def.ParentID == id && rec.Def.ParentNodeID == "" {
			ids = append(ids, led)
		}
	}
	return ids
}
