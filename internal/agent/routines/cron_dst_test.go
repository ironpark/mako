package routines

import (
	"testing"
	"time"
	_ "time/tzdata" // the zones, where the system has none
)

// dstZones are zones whose clocks change at different hours, by different
// steps, on either side of UTC, and some that do not change.
var dstZones = []string{
	"America/New_York",    // 02:00, an hour
	"America/Los_Angeles", // 02:00
	"America/Santiago",    // midnight: a day that begins at 01:00
	"America/Sao_Paulo",   // midnight, until 2019
	"America/St_Johns",    // 00:01, until 2011: midnight comes twice
	"Europe/Berlin",       // 02:00, east of UTC
	"Australia/Lord_Howe", // 02:00, half an hour
	"Asia/Seoul",          // none
	"UTC",
}

var dstSchedules = []string{
	"* * * * *",
	"0 * * * *",
	"*/20 1-3 * * *",
	"0 0 * * *",
	"30 0 * * *",
	"15 1 * * *",
	"45 1 * * *",
	"30 2 * * *",
	"0 9 * * *",
	"30 23 * * *",
	"30 23 * * 6",
	"0 9 * * 0",
	"0 9 * * 1-5",
	"0 9 14 * *",
	"30 2 1 */2 *",
	"0 0 1 1 *",
}

func location(t testing.TB, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// checkNext checks Next(after) against a scan of each minute up to end.
func checkNext(t testing.TB, s Schedule, after, end time.Time) {
	t.Helper()
	var want time.Time
	for m := after.Truncate(time.Minute).Add(time.Minute); m.Before(end); m = m.Add(time.Minute) {
		if s.Matches(m) {
			want = m
			break
		}
	}
	got := s.Next(after)
	switch {
	case !want.IsZero():
		if !got.Equal(want) {
			t.Fatalf("%q: Next(%v) = %v, want %v", s, after, got, want)
		}
	case !got.IsZero() && (got.Before(end) || !s.Matches(got)):
		t.Fatalf("%q: Next(%v) = %v, which does not match, or is before %v with no match", s, after, got, end)
	}
}

// Around each change of the clocks, from any minute, Next is the first
// minute that matches: it ends, never goes back, and passes over none.
func TestNextIsTheFirstMatchAcrossClockChanges(t *testing.T) {
	for _, name := range dstZones {
		loc := location(t, name)
		// The changes of the years, or a day of a zone that has none.
		var changes []time.Time
		for at := time.Date(2009, 1, 1, 0, 0, 0, 0, loc); ; {
			_, end := at.ZoneBounds()
			if end.IsZero() || end.Year() > 2020 {
				break
			}
			changes, at = append(changes, end), end
		}
		if len(changes) == 0 {
			changes = []time.Time{time.Date(2027, 3, 14, 7, 0, 0, 0, loc)}
		}
		for _, expr := range dstSchedules {
			s, err := ParseSchedule(expr)
			if err != nil {
				t.Fatal(err)
			}
			for _, change := range changes {
				end := change.Add(30 * time.Hour)
				for after := change.Add(-30 * time.Hour); after.Before(end); after = after.Add(47*time.Minute + 13*time.Second) {
					checkNext(t, s, after, end)
				}
			}
		}
	}
}

// A time the clocks skip does not come that day; one they repeat comes
// twice.
func TestNextOfASkippedAndARepeatedTime(t *testing.T) {
	ny := location(t, "America/New_York")
	s, err := ParseSchedule("30 2 * * *")
	if err != nil {
		t.Fatal(err)
	}
	// 02:00 of 14 March 2027 is 03:00.
	if got, want := s.Next(time.Date(2027, 3, 13, 12, 0, 0, 0, ny)), time.Date(2027, 3, 15, 2, 30, 0, 0, ny); !got.Equal(want) {
		t.Errorf("02:30 skipped: Next = %v, want %v", got, want)
	}
	if s, err = ParseSchedule("30 1 * * *"); err != nil {
		t.Fatal(err)
	}
	// 02:00 of 7 November 2027 is 01:00 again.
	first := time.Date(2027, 11, 7, 5, 30, 0, 0, time.UTC).In(ny)
	for _, want := range []time.Time{first, first.Add(time.Hour), time.Date(2027, 11, 8, 1, 30, 0, 0, ny)} {
		if got := s.Next(want.Add(-time.Minute)); !got.Equal(want) {
			t.Errorf("01:30 repeated: Next = %v, want %v", got, want)
		}
	}
}

func FuzzNext(f *testing.F) {
	f.Add("0 9 * * *", uint8(0), int64(1805034600)) // the day before New York's clocks go forward in 2027
	f.Add("0 9 * * 0", uint8(2), int64(1788566400))
	f.Add("30 23 * * 6", uint8(4), int64(1257000000))
	f.Add("*/7 1,2 * */3 *", uint8(6), int64(1790000000))
	f.Fuzz(func(t *testing.T, expr string, zone uint8, unix int64) {
		s, err := ParseSchedule(expr)
		if err != nil || unix < 0 || unix > 4e9 {
			t.Skip()
		}
		after := time.Unix(unix, 0).In(location(t, dstZones[int(zone)%len(dstZones)]))
		if s.IsInterval() {
			if got := s.Next(after); !got.After(after) || !s.Matches(got) {
				t.Fatalf("%q: Next(%v) = %v", s, after, got)
			}
			return
		}
		checkNext(t, s, after, after.Add(4*24*time.Hour))
	})
}
