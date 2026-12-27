package termview

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/ggui"
)

// paneRow is how tall the rows of a testPane's terminal are.
const paneRow = 20.0

// testPane stands in for a view in a window: it paints a terminal only
// where and when it is asked to, and keeps what it painted.
type testPane struct {
	conn *Conn
	rows []string // as painted

	mu    sync.Mutex
	asked []ggui.Rect
	all   bool // the window was asked for whole
}

func newTestPane(t *testing.T, cols, rows int) (*fakeLink, *testPane) {
	t.Helper()
	link := newFakeLink()
	p := &testPane{rows: make([]string, rows)}
	conn, err := New("s1", link, uint16(cols), uint16(rows), func() { p.mu.Lock(); p.all = true; p.mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(link.in); conn.Close() })
	p.conn = conn
	conn.SetRepaint(func(r ggui.Rect) { p.mu.Lock(); p.asked = append(p.asked, r); p.mu.Unlock() })
	conn.painted(ggui.Rct(ggui.Pt(0, 0), ggui.Sz(800, paneRow*float64(rows))), true)
	conn.paintedRows(0, paneRow, true)
	synctest.Wait()
	p.all = true
	p.paint(t)
	return link, p
}

// paint paints what was asked for since the last call, and is how many rows
// that was.
func (p *testPane) paint(t *testing.T) int {
	t.Helper()
	p.mu.Lock()
	asked, all := p.asked, p.all
	p.asked, p.all = nil, false
	p.mu.Unlock()
	if len(asked) == 0 && !all {
		return 0
	}
	f, err := p.conn.Frame()
	if err != nil {
		t.Fatal(err)
	}
	painted := 0
	for y := range p.rows {
		row := ggui.Rct(ggui.Pt(0, float64(y)*paneRow), ggui.Sz(800, paneRow))
		in := all
		for _, r := range asked {
			in = in || !r.Intersect(row).Empty()
		}
		if !in {
			continue
		}
		painted++
		var b strings.Builder
		for x := range f.cols {
			b.WriteString(f.textAt(y*f.cols + x))
		}
		p.rows[y] = strings.TrimRight(b.String(), " \x00")
	}
	return painted
}

// A screen drawn inside a render hold that comes in pieces repaints the
// rows it changed, once, as one that comes whole does.
func TestAHoldInPiecesRepaintsTheRowsItChanged(t *testing.T) {
	for _, pieces := range [][]string{
		{"\x1b[?2026h\x1b[40;1Hdone\x1b[?2026l"},
		{"\x1b[?2026h\x1b[40;1H", "do", "ne\x1b[?2026l"},
		{"\x1b[?2026h\x1b[40;1Hdone\x1b[?20", "26l"},
	} {
		synctest.Test(t, func(t *testing.T) {
			link, p := newTestPane(t, 80, 50)
			link.output(t, "\x1b[40;1Hwork")
			synctest.Wait()
			p.paint(t)
			for i, piece := range pieces {
				link.output(t, piece)
				synctest.Wait()
				n := p.paint(t)
				if i < len(pieces)-1 {
					if n != 0 || p.rows[39] != "work" {
						t.Fatalf("%q: %d rows painted inside the hold, row 40 %q; want none, and work", pieces, n, p.rows[39])
					}
				} else if n != 3 || p.rows[39] != "done" {
					t.Fatalf("%q: %d rows painted once the hold ended, row 40 %q; want it and one each way, and done", pieces, n, p.rows[39])
				}
			}
		})
	}
}

// A program that never ends its hold is painted once renderHoldLimit
// passes, and from then on as it draws.
func TestAHoldThatNeverEndsDoesNotFreezeTheView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, p := newTestPane(t, 80, 50)
		link.output(t, "\x1b[?2026h\x1b[40;1Hone")
		synctest.Wait()
		if n := p.paint(t); n != 0 {
			t.Fatalf("%d rows painted inside the hold", n)
		}
		time.Sleep(renderHoldLimit)
		synctest.Wait()
		if p.paint(t); p.rows[39] != "one" {
			t.Fatalf("row 40 %q past the limit, want one", p.rows[39])
		}
		link.output(t, "\x1b[40;1Htwo")
		synctest.Wait()
		if n := p.paint(t); n != 3 || p.rows[39] != "two" {
			t.Fatalf("%d rows painted, row 40 %q for output past the limit; want 3, and two", n, p.rows[39])
		}
	})
}

// Screens drawn in render holds, cut into any pieces and painted at any
// time, are never seen half drawn, and the last is what the view is left
// showing though it paints only what it is asked to.
func FuzzHoldsAreNeverSeenHalfDrawn(f *testing.F) {
	f.Add([]byte{0x81, 0x02, 0x40}, []byte{61, 5, 77, 5, 200, 2, 101, 61})
	f.Add([]byte{0xff, 0x00, 0x18, 0x24}, []byte{1, 2, 3, 5, 8, 13, 21, 34, 55})
	f.Add([]byte{0x00, 0x00, 0x00}, []byte{101, 101, 101, 101, 101, 101, 101, 101})
	f.Fuzz(func(t *testing.T, screens, cuts []byte) {
		screens, cuts = screens[:min(len(screens), 12)], cuts[:min(len(cuts), 64)]
		// Each screen names itself on its first and last rows, and on those
		// between that its byte says; some have output after their hold.
		const rows = 10
		var out strings.Builder
		for i, s := range screens {
			fmt.Fprintf(&out, "\x1b[?2026h\x1b[1;1H\x1b[2Ks%d", i)
			for y := range 8 {
				if s>>y&1 != 0 {
					fmt.Fprintf(&out, "\x1b[%d;1H\x1b[2Kr%d", y+2, i)
				}
			}
			fmt.Fprintf(&out, "\x1b[%d;1H\x1b[2Ks%d\x1b[?2026l", rows, i)
			if s&3 == 3 {
				fmt.Fprintf(&out, "\x1b]0;t%d\x07\x1b[5;3H", i)
			}
		}
		synctest.Test(t, func(t *testing.T) {
			link, p := newTestPane(t, 20, rows)
			paint := func() {
				t.Helper()
				p.paint(t)
				if p.rows[0] != p.rows[rows-1] {
					t.Fatalf("half drawn: the first row is of screen %q, the last of %q", p.rows[0], p.rows[rows-1])
				}
			}
			slept := 0
			rest := out.String()
			for _, c := range cuts {
				n := min(int(c>>3), len(rest))
				if n > 0 {
					link.output(t, rest[:n])
					rest = rest[n:]
					synctest.Wait()
				}
				if c&4 != 0 { // something else has the window painted whole
					p.mu.Lock()
					p.all = true
					p.mu.Unlock()
				}
				if c&1 != 0 {
					paint()
				}
				// The paint is overdue; a few times only, for a hold to stay
				// within renderHoldLimit.
				if c&2 != 0 && slept < 3 {
					slept++
					time.Sleep(paintOverdue)
					synctest.Wait()
				}
			}
			if rest != "" {
				link.output(t, rest)
			}
			// What waits behind a paint, or for one overdue, comes in.
			for range 3 {
				time.Sleep(paintOverdue)
				synctest.Wait()
				paint()
			}
			want := strings.Split(screenText(p.conn), "\n")
			for y, got := range p.rows {
				w := ""
				if y < len(want) {
					w = strings.TrimRight(want[y], " \r")
				}
				if got != w {
					t.Fatalf("row %d was left showing %q, want %q", y+1, got, w)
				}
			}
		})
	})
}
