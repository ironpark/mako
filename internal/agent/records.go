package agent

import (
	"bufio"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"sync"
)

// readers are the buffered readers reads of logs borrow, and longLines the
// room they put a long record together in. A log is read by many scans,
// one for each subagent and for each session, but by few at once: each
// holding a reader of its own would keep tens of megabytes.
var (
	readers   = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 64<<10) }}
	longLines sync.Pool
)

// maxLongLine is the room for a long record kept for the next.
const maxLongLine = 1 << 20

// MaxRecord is the longest record ReadRecord puts together. A longer one,
// as a log may hold when a tool's output or an attachment is written into
// it whole, is passed over rather than held: a read of a log never needs
// more memory than this for one record, however long its lines.
const MaxRecord = 64 << 20

// LongRecordError reports a record longer than MaxRecord, which
// ReadRecord passed over whole: the next read starts at the record after.
type LongRecordError struct {
	Size int64 // the record's length, its newline included
}

func (e *LongRecordError) Error() string {
	return fmt.Sprintf("log record of %d bytes exceeds the %d-byte limit", e.Size, MaxRecord)
}

// SkippedRecord reports whether err is a record ReadRecord passed over,
// and its length, which a reader keeping its offset in the log adds.
func SkippedRecord(err error) (int64, bool) {
	if long, ok := errors.AsType[*LongRecordError](err); ok {
		return long.Size, true
	}
	return 0, false
}

// DecodeOutput decodes JSON an agent wrote. One in JavaScript that cuts a
// string in the middle of an emoji writes half of a surrogate pair, which
// encoding/json/v2 refuses: here it reads as U+FFFD, as encoding/json has it.
func DecodeOutput(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v, jsontext.AllowInvalidUTF8(true))
}

// BorrowReader is a buffered reader of r, to give back with GiveBack.
func BorrowReader(r io.Reader) *bufio.Reader {
	reader := readers.Get().(*bufio.Reader)
	reader.Reset(r)
	return reader
}

// GiveBack returns reader, and the room ReadRecord put long records
// together in, for other reads to use.
func GiveBack(reader *bufio.Reader, long []byte) {
	reader.Reset(nil) // not to keep the file
	readers.Put(reader)
	if cap(long) > 0 && cap(long) <= maxLongLine {
		longLines.Put(&long)
	}
}

// ReadRecord is the next line of reader, up to and with its newline: in
// reader's own buffer, valid until it reads again, when it fits, else put
// together in long, which comes from longLines when it is nil. A line
// that does not end in a newline comes with an error. A line longer than
// MaxRecord is read past, not kept: it comes as a *LongRecordError, or as
// the error that ended it with no line when it does not end.
func ReadRecord(reader *bufio.Reader, long *[]byte) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return line, err
	}
	if *long == nil {
		if p, ok := longLines.Get().(*[]byte); ok {
			*long = *p
		}
	}
	buf := append((*long)[:0], line...)
	for err == bufio.ErrBufferFull {
		if len(buf) > MaxRecord {
			// Not to keep a buffer this long for the records after.
			*long = nil
			rest, err := SkipRecord(reader)
			if err != nil {
				return nil, err
			}
			return nil, &LongRecordError{Size: int64(len(buf)) + rest}
		}
		line, err = reader.ReadSlice('\n')
		buf = append(buf, line...)
	}
	*long = buf
	if len(buf) > MaxRecord {
		*long = nil
		if err == nil {
			return nil, &LongRecordError{Size: int64(len(buf))}
		}
		return nil, err
	}
	return buf, err
}

// SkipRecord reads past the rest of reader's line, up to and with its
// newline, without keeping it, and is how many bytes it read. A line that
// does not end comes with the error that ended it.
func SkipRecord(reader *bufio.Reader) (int64, error) {
	var n int64
	for {
		line, err := reader.ReadSlice('\n')
		n += int64(len(line))
		if err != bufio.ErrBufferFull {
			return n, err
		}
	}
}
