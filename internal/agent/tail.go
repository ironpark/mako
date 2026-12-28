package agent

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// StaleAgent is how long a subagent can go without writing before it is
// taken to have stopped, as when its session was killed under it.
const StaleAgent = 15 * time.Minute

// Tail reads a log as it grows, a complete record at a time, on from where
// the last read stopped, and keeps when its records say they were written.
type Tail struct {
	path             string
	confined         bool
	offset           int64
	file             os.FileInfo
	Started, Updated time.Time
	// stamps reads a record's time out of it, kept not to allocate one
	// for each record.
	stamps struct {
		record bytes.Buffer
		dec    jsontext.Decoder
	}
}

// TailAt is a Tail that reads a log on from offset, the size LogSize said it
// had.
func TailAt(offset int64) Tail { return Tail{offset: offset} }

// LogSize is how much of a log there is.
func LogSize(path string) (int64, error) {
	stat, err := statLog(path, homefs.InSandbox(path))
	if err != nil {
		return 0, err
	}
	return stat.Size(), nil
}

func statLog(path string, confined bool) (os.FileInfo, error) {
	if !confined {
		return os.Stat(path)
	}
	if err := homefs.CheckConfined(path); err != nil {
		return nil, err
	}
	return homefs.Stat(path)
}

// Read reads path's records written since the last read, handing each to
// line, but for one longer than MaxRecord, which it passes over. A replaced, truncated or rewritten log is read again from its
// start, after reset drops what the caller kept of it.
//
// The record line is given is valid only until line returns: it lies in a
// buffer the next record is read into, which other reads use after, so
// line copies what it keeps of it.
func (t *Tail) Read(path string, reset func(), line func([]byte)) {
	if t.path != path {
		t.path, t.confined = path, homefs.InSandbox(path)
	}
	stat, err := statLog(path, t.confined)
	if err != nil {
		return
	}
	if stat.Size() < t.offset || (t.file != nil && (!os.SameFile(t.file, stat) || (t.file.Size() == stat.Size() && !t.file.ModTime().Equal(stat.ModTime())))) {
		confined := t.confined
		*t = Tail{path: path, confined: confined}
		reset()
	}
	t.file = stat
	if stat.Size() == t.offset {
		return
	}
	var f *os.File
	if t.confined {
		f, err = homefs.Open(path)
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return
	}
	reader := BorrowReader(f)
	var long []byte // a record longer than reader's buffer, put together
	defer func() {
		GiveBack(reader, long)
		t.stamps.record = bytes.Buffer{} // not to keep the last record
		t.stamps.dec.Reset(&t.stamps.record)
	}()
	for {
		l, err := ReadRecord(reader, &long)
		if n, ok := SkippedRecord(err); ok {
			t.offset += n
			continue
		}
		if err != nil {
			return // the writer may be in the middle of a record
		}
		t.offset += int64(len(l))
		if at := t.stamp(l); !at.IsZero() {
			t.Started = cmp.Or(t.Started, at)
			t.Updated = at
		}
		line(l)
	}
}

// stamp is when record says it was written, its top-level "timestamp", or
// "created_at" as Antigravity has it:
// found by passing over the members before it, not decoding the record,
// which the reader of each line decodes as it needs.
func (t *Tail) stamp(record []byte) time.Time {
	s := &t.stamps
	s.record = *bytes.NewBuffer(record)
	s.dec.Reset(&s.record)
	if tok, err := s.dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return time.Time{}
	}
	for s.dec.PeekKind() == '"' {
		name, err := s.dec.ReadValue()
		if err != nil {
			return time.Time{}
		}
		if n := string(name); n != `"timestamp"` && n != `"created_at"` {
			if s.dec.SkipValue() != nil {
				return time.Time{}
			}
			continue
		}
		value, err := s.dec.ReadValue()
		var at time.Time
		if err != nil || at.UnmarshalJSON(value) != nil {
			return time.Time{}
		}
		return at
	}
	return time.Time{}
}

// SortAgents puts subagents in the order they started.
func SortAgents(agents []*protocol.SubAgent) {
	slices.SortStableFunc(agents, func(a, b *protocol.SubAgent) int { return cmp.Compare(a.GetStarted(), b.GetStarted()) })
}
