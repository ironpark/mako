package agent

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"testing"
)

var xs = bytes.Repeat([]byte{'x'}, 64<<10)

// lineReader is a log of lines of the given lengths, newlines not counted,
// the last without one when open, made up as it is read rather than kept.
type lineReader struct {
	lines []int
	open  bool
	at    int // into lines[0]
}

func (r *lineReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) && len(r.lines) > 0 {
		if r.at < r.lines[0] {
			k := copy(p[n:min(len(p), n+r.lines[0]-r.at)], xs)
			n += k
			r.at += k
			continue
		}
		if len(r.lines) == 1 && r.open {
			r.lines = nil
			break
		}
		p[n] = '\n'
		n++
		r.lines, r.at = r.lines[1:], 0
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

// A record longer than MaxRecord is passed over, its length said, and the
// next read where the record after starts; one never ended is not.
func TestTranscriptReadRecordPassesOverRecordsTooLongToKeep(t *testing.T) {
	sizes := []int{10, MaxRecord, 200 << 10, MaxRecord + 1, 3, MaxRecord + 5}
	reader := BorrowReader(&lineReader{lines: sizes, open: true})
	var long []byte
	defer func() { GiveBack(reader, long) }()
	for i, size := range sizes[:len(sizes)-1] {
		line, err := ReadRecord(reader, &long)
		if size+1 > MaxRecord {
			if n, ok := SkippedRecord(err); !ok || n != int64(size+1) || line != nil {
				t.Fatalf("record %d of %d bytes: %d bytes, skipped %d %v", i, size+1, len(line), n, err)
			}
			continue
		}
		if err != nil || len(line) != size+1 || line[size] != '\n' || strings.Trim(string(line[:size]), "x") != "" {
			t.Fatalf("record %d: %d bytes, %v; want %d", i, len(line), err, size+1)
		}
	}
	if line, err := ReadRecord(reader, &long); line != nil || err != io.EOF {
		t.Fatalf("a long record still being written: %d bytes, %v", len(line), err)
	}
	if cap(long) > MaxRecord {
		t.Fatalf("kept %d bytes of room after passing over long records", cap(long))
	}
}

// However long a line, reading past it takes no more memory than
// MaxRecord's worth of room as it grows, not the line's length.
func TestTranscriptReadRecordMemoryIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("reads a line of hundreds of megabytes")
	}
	const size = 6 * MaxRecord
	reader := BorrowReader(&lineReader{lines: []int{size, 1}})
	var long []byte
	defer func() { GiveBack(reader, long) }()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ReadRecord(reader, &long)
	runtime.ReadMemStats(&after)
	if n, ok := SkippedRecord(err); !ok || n != size+1 {
		t.Fatalf("skipped %d, %v", n, err)
	}
	// Growing a buffer to MaxRecord allocates a few times it in all;
	// keeping the line would allocate several times the line.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > size {
		t.Fatalf("allocated %d MiB reading past a %d MiB line", alloc>>20, size>>20)
	}
	if line, err := ReadRecord(reader, &long); err != nil || string(line) != "x\n" {
		t.Fatalf("the record after: %q, %v", line, err)
	}
}
