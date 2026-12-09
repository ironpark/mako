package daemon

import (
	"reflect"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// undoStart is the entry of a session whose start failed: cur, what is
// saved now, with each field the start changed, publishing published over
// base, as base had it, if nothing has changed it since. A field changed
// since (a rename, a titling) is kept as it was changed, and one the start
// left as base had it, as it is now. So is each of the session's Info.
//
// The fields of the start's own run (its StartID and Intent, its runs'
// IDs and its agent's PID) are base's whatever: only the start, which
// holds the session's claim, changes them as it runs.
func (published savedSession) undoStart(base, cur savedSession) savedSession {
	out := cur
	ov, bv, pv := reflect.ValueOf(&out).Elem(), reflect.ValueOf(base), reflect.ValueOf(published)
	for i := range ov.NumField() {
		f := ov.Type().Field(i)
		if !f.IsExported() || f.Name == "Info" {
			continue
		}
		if b, p := bv.Field(i), pv.Field(i); !sameValue(b, p) && sameValue(ov.Field(i), p) {
			ov.Field(i).Set(b)
		}
	}
	out.Info = undoStartInfo(base.Info, published.Info, cur.Info)
	out.StartID, out.Intent, out.RunID, out.CodexRunID, out.AgentPID = base.StartID, base.Intent, base.RunID, base.CodexRunID, base.AgentPID
	return out
}

// undoStartInfo is undoStart's rule for each field of a session's Info.
func undoStartInfo(base, published, cur *protocol.SessionInfo) *protocol.SessionInfo {
	out := proto.CloneOf(cur)
	if out == nil {
		out = &protocol.SessionInfo{}
	}
	m := out.ProtoReflect()
	b, p := base.ProtoReflect(), published.ProtoReflect()
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if sameField(b, p, fd) || !sameField(m, p, fd) {
			continue
		}
		if b.Has(fd) {
			m.Set(fd, b.Get(fd))
		} else {
			m.Clear(fd)
		}
	}
	return out
}

// sameField says whether x and y have the same fd. A nil message has
// none of its fields set.
func sameField(x, y protoreflect.Message, fd protoreflect.FieldDescriptor) bool {
	xs, ys := x.IsValid() && x.Has(fd), y.IsValid() && y.Has(fd)
	if !xs || !ys {
		return xs == ys
	}
	return x.Get(fd).Equal(y.Get(fd))
}

// sameValue compares two fields of savedSession: a message as messages
// are compared, anything else deeply.
func sameValue(x, y reflect.Value) bool {
	if xm, ok := x.Interface().(proto.Message); ok {
		return proto.Equal(xm, y.Interface().(proto.Message))
	}
	return reflect.DeepEqual(x.Interface(), y.Interface())
}
