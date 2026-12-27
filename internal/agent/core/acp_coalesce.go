package core

import (
	"bytes"
	"encoding/json"

	"github.com/ironpark/mako/internal/wire/corewire"
)

const (
	acpQueueLimit        = 8 << 20
	acpCoalesceThreshold = 4 << 20
	acpCoalesceBatch     = 256 << 10
	acpLineLimit         = corewire.MaxRPCLine
	// Merged deltas stay within a frame, which every controller takes.
	acpMergeLimit = corewire.MaxFramePayload - 8
)

// Records are immutable once handed to a controller, including their sequence.
// The first sequence keeps gaps (e.g. an answered reverse request) a boundary.
type recvRecord struct {
	first, seq uint64
	line       []byte
	reverse    string
	reply      *daemonRequest
	sent       bool
	boundary   bool
}

func (r recvRecord) size() int {
	if r.line == nil {
		return 0
	}
	return 8 + len(r.line)
}

type recvQueue struct {
	records []recvRecord
	bytes   int
	// compacted is the already-scanned prefix. Batch new records above the
	// threshold so a long turn of incompressible updates takes linear work.
	compacted int
	nextScan  int
}

func (q *recvQueue) append(r recvRecord) {
	q.records = append(q.records, r)
	q.bytes += r.size()
}

func (q *recvQueue) ack(seq uint64, coalesceThreshold int) {
	if coalesceThreshold <= 0 {
		coalesceThreshold = acpCoalesceThreshold
	}
	n := 0
	for n < len(q.records) && q.records[n].seq <= seq {
		q.bytes -= q.records[n].size()
		n++
	}
	clear(q.records[:n])
	q.records = q.records[n:]
	q.compacted = max(0, q.compacted-n)
	if q.bytes < coalesceThreshold {
		q.compacted = 0
		q.nextScan = 0
	}
}

// textDelta retains every field other than text in its comparison key. Both
// ACP versions use content.text. V2 also identifies interleaved messages by
// messageId. Unknown metadata, annotations, and extension fields survive.
type textDelta struct {
	object  map[string]any
	content map[string]any
	key     string
	escaped []byte // JSON string contents without quotes
}

func parseTextDelta(r recvRecord) *textDelta {
	if r.sent || r.reverse != "" || r.reply != nil || !bytes.Contains(r.line, []byte("session/update")) {
		return nil
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(r.line))
	dec.UseNumber()
	if dec.Decode(&obj) != nil || obj["method"] != "session/update" || obj["id"] != nil {
		return nil
	}
	params, _ := obj["params"].(map[string]any)
	session, _ := params["sessionId"].(string)
	update, _ := params["update"].(map[string]any)
	content, _ := update["content"].(map[string]any)
	s, ok := content["text"].(string)
	if session == "" || content["type"] != "text" || !ok {
		return nil
	}
	switch update["sessionUpdate"] {
	case "agent_message_chunk", "agent_thought_chunk", "thought_message_chunk":
	default:
		return nil
	}
	content["text"] = ""
	key, _ := json.Marshal(obj)
	escaped, _ := json.Marshal(s)
	return &textDelta{object: obj, content: content, key: string(key), escaped: escaped[1 : len(escaped)-1]}
}

func (q *recvQueue) compact() {
	// Outputs never overtake unread inputs. Writing back to the same slice
	// also lets us clear all obsolete line references after the pass.
	out := q.records[:q.compacted]
	var group *textDelta
	var first, last recvRecord
	var text []byte
	flush := func() {
		if group == nil {
			return
		}
		if first.seq != last.seq {
			group.content["text"] = json.RawMessage(append(text, '"'))
			last.line, _ = json.Marshal(group.object)
			last.first = first.first
			last.boundary = first.boundary
		}
		out = append(out, last)
		q.bytes += last.size()
		group = nil
	}
	for _, r := range q.records[q.compacted:] {
		q.bytes -= r.size()
		d := parseTextDelta(r)
		if d == nil {
			flush()
			out = append(out, r)
			q.bytes += r.size()
			continue
		}
		if group != nil && (r.boundary || last.seq+1 != r.first || group.key != d.key || len(group.key)+len(text)-1+len(d.escaped) > acpMergeLimit) {
			flush()
		}
		if group == nil {
			group = d
			first = r
			text = []byte{'"'}
		}
		last = r
		text = append(text, d.escaped...)
	}
	flush()
	clear(q.records[len(out):])
	q.records = out
	q.compacted = len(out)
	q.nextScan = q.bytes + acpCoalesceBatch
}
