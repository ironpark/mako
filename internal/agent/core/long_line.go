package core

import (
	"encoding/json"
	"fmt"
)

// longLineKeep is how much of a top-level name or value longLineError holds.
const longLineKeep = 1 << 10

// longLineError is a line over the limit. It was read to its end but not held;
// env has the id and method of the JSON-RPC message it is, wherever in the
// line they are.
type longLineError struct {
	size int
	env  rpcEnvelope

	depth           int
	quoted, escaped bool   // in a string; after a backslash in it
	name, value     []byte // of the top-level member being read
	inValue         bool
}

func (e *longLineError) Error() string {
	return fmt.Sprintf("core: line of %d bytes exceeds limit", e.size)
}

// write reads on through the line. Only what is directly in the top-level
// object is kept, so a member that holds an object or array has no value.
func (e *longLineError) write(p []byte) {
	e.size += len(p)
	for _, c := range p {
		if e.quoted {
			e.keep(c)
			switch {
			case e.escaped:
				e.escaped = false
			case c == '\\':
				e.escaped = true
			case c == '"':
				e.quoted = false
			}
			continue
		}
		switch c {
		case '"':
			e.quoted = true
			e.keep(c)
		case '{', '[':
			e.depth++
		case '}', ']':
			if e.depth == 1 {
				e.endMember()
			}
			e.depth--
		case ':':
			e.inValue = e.inValue || e.depth == 1
		case ',':
			if e.depth == 1 {
				e.endMember()
			}
		case ' ', '\t', '\r', '\n':
		default:
			e.keep(c)
		}
	}
}

func (e *longLineError) keep(c byte) {
	if e.depth != 1 {
		return
	}
	to := &e.name
	if e.inValue {
		to = &e.value
	}
	if len(*to) <= longLineKeep {
		*to = append(*to, c)
	}
}

func (e *longLineError) endMember() {
	var name string
	if json.Unmarshal(e.name, &name) == nil && len(e.value) <= longLineKeep && json.Valid(e.value) {
		switch name {
		case "id":
			e.env.ID = append(json.RawMessage(nil), e.value...)
		case "method":
			_ = json.Unmarshal(e.value, &e.env.Method)
		}
	}
	e.name, e.value, e.inValue = e.name[:0], e.value[:0], false
}
