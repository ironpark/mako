package daemon

import (
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's entry has two owners while a start of it is under way: the
// start, which holds its claim, owns all of it but for the names the
// user's renames and the titling give it (userOwned), which the start
// never writes (publishStartLocked saves them as they are). Each owner's
// fields are undone, or kept, as theirs: no value is compared, so no
// history of writes that comes back to a value is mistaken for none.

// userOwned copies the fields of a session's Info a start does not own
// from src to dst.
func userOwned(dst, src *protocol.SessionInfo) {
	dst.Name, dst.AutoTitle = src.GetName(), src.GetAutoTitle()
}

// undoStart is the entry of a session whose start failed: base, as it was
// before the start saved over it, with the user's fields as they are now,
// in cur. Whatever else changed of it since was the start's (its launch,
// state, run, restore state; a switch's segments, a rewind's fork).
func undoStart(base, cur savedSession) savedSession {
	out := base
	out.Info = proto.CloneOf(base.Info)
	if out.Info == nil {
		out.Info = &protocol.SessionInfo{}
	}
	userOwned(out.Info, cur.Info)
	return out
}
