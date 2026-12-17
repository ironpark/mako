package routines

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

const (
	cronNextMatchesPropID    = "routines_cron_next_matches_oracle"
	cronParseUntrustedPropID = "routines_cron_parse_untrusted"
	cronInvalidRejectPropID  = "routines_cron_invalid_rejected"
	seenStatefulPropID       = "routines_seen_stateful"
	seenDiffPropID           = "routines_seen_diff"
)

// ---------------------------------------------------------------------------
// Independent Vixie Cron Reference Oracle
// ---------------------------------------------------------------------------

// refCronSchedule is an independent set-based Vixie cron reference evaluator
// used to cross-check ParseSchedule, Matches, and Next without sharing code.
type refCronSchedule struct {
	intervalMin   int64
	minutes       map[int]struct{}
	hours         map[int]struct{}
	doms          map[int]struct{}
	months        map[int]struct{}
	dows          map[int]struct{}
	domRestricted bool
	dowRestricted bool
}

func refParseCron(expr string) (refCronSchedule, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return refCronSchedule{}, fmt.Errorf("empty schedule")
	}
	lower := strings.ToLower(raw)
	switch {
	case lower == "@hourly":
		return refParseCron("0 * * * *")
	case lower == "@daily" || lower == "@midnight":
		return refParseCron("0 0 * * *")
	case lower == "@weekly":
		return refParseCron("0 0 * * 0")
	case strings.HasPrefix(lower, "@every "):
		d, err := time.ParseDuration(strings.TrimSpace(raw[len("@every "):]))
		if err != nil || d < time.Minute || d%time.Minute != 0 {
			return refCronSchedule{}, fmt.Errorf("bad @every: %q", raw)
		}
		return refCronSchedule{intervalMin: int64(d / time.Minute)}, nil
	}

	parts := strings.Fields(raw)
	if len(parts) != 5 {
		return refCronSchedule{}, fmt.Errorf("bad field count: %d", len(parts))
	}
	mins, err := refParseField(parts[0], 0, 59, 59)
	if err != nil {
		return refCronSchedule{}, err
	}
	hrs, err := refParseField(parts[1], 0, 23, 23)
	if err != nil {
		return refCronSchedule{}, err
	}
	doms, err := refParseField(parts[2], 1, 31, 31)
	if err != nil {
		return refCronSchedule{}, err
	}
	months, err := refParseField(parts[3], 1, 12, 12)
	if err != nil {
		return refCronSchedule{}, err
	}
	rawDows, err := refParseField(parts[4], 0, 7, 6)
	if err != nil {
		return refCronSchedule{}, err
	}
	dows := make(map[int]struct{}, len(rawDows))
	for d := range rawDows {
		if d == 7 {
			dows[0] = struct{}{}
		} else {
			dows[d] = struct{}{}
		}
	}
	return refCronSchedule{
		minutes:       mins,
		hours:         hrs,
		doms:          doms,
		months:        months,
		dows:          dows,
		domRestricted: !strings.HasPrefix(parts[2], "*"),
		dowRestricted: !strings.HasPrefix(parts[4], "*"),
	}, nil
}

func refParseField(field string, minVal, maxVal, starMax int) (map[int]struct{}, error) {
	out := make(map[int]struct{})
	for item := range strings.SplitSeq(field, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("empty list item")
		}
		step := 1
		base := item
		hasStep := false
		if b, s, ok := strings.Cut(item, "/"); ok {
			hasStep = true
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("invalid step %q", s)
			}
			step = n
			base = b
		}
		var lo, hi int
		switch {
		case base == "*":
			lo, hi = minVal, starMax
		case strings.Contains(base, "-"):
			aStr, bStr, _ := strings.Cut(base, "-")
			a, err := strconv.Atoi(aStr)
			if err != nil {
				return nil, err
			}
			b, err := strconv.Atoi(bStr)
			if err != nil {
				return nil, err
			}
			if a < minVal || b > maxVal || a > b {
				return nil, fmt.Errorf("range out of bounds")
			}
			lo, hi = a, b
		default:
			v, err := strconv.Atoi(base)
			if err != nil || v < minVal || v > maxVal {
				return nil, fmt.Errorf("value out of bounds")
			}
			lo = v
			if !hasStep || v > starMax {
				hi = v
			} else {
				hi = starMax
			}
		}
		for v := lo; ; v += step {
			out[v] = struct{}{}
			if v > hi-step {
				break
			}
		}
	}
	return out, nil
}

func (r refCronSchedule) matchesDay(t time.Time) bool {
	if _, ok := r.months[int(t.Month())]; !ok {
		return false
	}
	_, domOK := r.doms[t.Day()]
	_, dowOK := r.dows[int(t.Weekday())]
	// Independent Vixie cron semantics: when both DOM and DOW are restricted,
	// either matching satisfies the day; otherwise both must match.
	if r.domRestricted && r.dowRestricted {
		return domOK || dowOK
	}
	return domOK && dowOK
}

func (r refCronSchedule) Matches(t time.Time) bool {
	if r.intervalMin > 0 {
		return t.Truncate(time.Minute).Unix()/60%r.intervalMin == 0
	}
	if _, ok := r.minutes[t.Minute()]; !ok {
		return false
	}
	if _, ok := r.hours[t.Hour()]; !ok {
		return false
	}
	return r.matchesDay(t)
}

// refFindEarlierMatch returns the earliest matching timestamp in [start, before)
// according to the independent reference oracle (and also checks s.Matches when
// stepping minute-by-minute for gaps <= 48h). Returns (zero, false) when none exists.
func refFindEarlierMatch(ref refCronSchedule, s Schedule, start, before time.Time) (time.Time, bool) {
	if !start.Before(before) {
		return time.Time{}, false
	}
	if ref.intervalMin > 0 {
		if before.Sub(start) <= 48*time.Hour {
			for cur := start; cur.Before(before); cur = cur.Add(time.Minute) {
				if ref.Matches(cur) || s.Matches(cur) {
					return cur, true
				}
			}
			return time.Time{}, false
		}
		// Exact arithmetic check for large @every gaps: find smallest aligned
		// minute >= startMin and verify it is not < beforeMin.
		startMin := start.Unix() / 60
		beforeMin := before.Unix() / 60
		n := ref.intervalMin
		rem := startMin % n
		if rem < 0 {
			rem += n
		}
		firstAligned := startMin
		if rem != 0 {
			firstAligned += n - rem
		}
		if firstAligned < beforeMin {
			return time.Unix(firstAligned*60, 0).In(start.Location()), true
		}
		return time.Time{}, false
	}

	// Minute-by-minute exhaustive scan for gaps <= 48h.
	if before.Sub(start) <= 48*time.Hour {
		for cur := start; cur.Before(before); cur = cur.Add(time.Minute) {
			if ref.Matches(cur) || s.Matches(cur) {
				return cur, true
			}
		}
		return time.Time{}, false
	}

	// For gaps > 48h (e.g., Feb 29 leap years or rare month-end schedules),
	// start and before are guaranteed to be on distinct calendar days.
	// Verify remaining minutes of start's hour, remaining hours of start's day,
	// every full intervening day, hours 0..before.Hour()-1 on before's day, and
	// minutes 0..before.Minute()-1 of before's hour.
	loc := start.Location()
	hasAnyMin := len(ref.minutes) > 0
	hasAnyHour := len(ref.hours) > 0

	// 1. Remaining minutes of start's hour.
	startNextHour := time.Date(start.Year(), start.Month(), start.Day(), start.Hour()+1, 0, 0, 0, loc)
	for cur := start; cur.Before(startNextHour); cur = cur.Add(time.Minute) {
		if ref.Matches(cur) || s.Matches(cur) {
			return cur, true
		}
	}
	// 2. Remaining hours of start's calendar day.
	if hasAnyMin && ref.matchesDay(start) {
		for h := start.Hour() + 1; h < 24; h++ {
			if _, ok := ref.hours[h]; ok {
				for m := range 60 {
					if _, mok := ref.minutes[m]; mok {
						return time.Date(start.Year(), start.Month(), start.Day(), h, m, 0, 0, loc), true
					}
				}
			}
		}
	}
	// 3. Full intervening calendar days strictly between start's day and before's day.
	beforeDay := time.Date(before.Year(), before.Month(), before.Day(), 0, 0, 0, 0, loc)
	if hasAnyMin && hasAnyHour {
		for d := time.Date(start.Year(), start.Month(), start.Day()+1, 0, 0, 0, 0, loc); d.Before(beforeDay); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, loc) {
			if ref.matchesDay(d) {
				for h := range 24 {
					if _, hok := ref.hours[h]; hok {
						for m := range 60 {
							if _, mok := ref.minutes[m]; mok {
								return time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, loc), true
							}
						}
					}
				}
			}
		}
	}
	// 4. Hours 0..before.Hour()-1 on before's calendar day.
	if hasAnyMin && ref.matchesDay(beforeDay) {
		for h := 0; h < before.Hour(); h++ {
			if _, ok := ref.hours[h]; ok {
				for m := range 60 {
					if _, mok := ref.minutes[m]; mok {
						return time.Date(beforeDay.Year(), beforeDay.Month(), beforeDay.Day(), h, m, 0, 0, loc), true
					}
				}
			}
		}
	}
	// 5. Minutes 0..before.Minute()-1 of before's hour.
	beforeHourStart := time.Date(before.Year(), before.Month(), before.Day(), before.Hour(), 0, 0, 0, loc)
	for cur := beforeHourStart; cur.Before(before); cur = cur.Add(time.Minute) {
		if ref.Matches(cur) || s.Matches(cur) {
			return cur, true
		}
	}
	return time.Time{}, false
}

// ---------------------------------------------------------------------------
// Cron & Timestamp Generators
// ---------------------------------------------------------------------------

type generatedCron struct {
	Expr         string
	Kind         string
	IntervalMin  int64
	HasDow7      bool
	BothRestrict bool
	EitherStar   bool
	LeapDay      bool
	MonthEnd     bool
}

func cronPartGen(minVal, maxVal, starMax int, allowStar bool) homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		minKind := 0
		if !allowStar {
			minKind = 2
		}
		kind := s.Draw(gen.IntRange(minKind, 5))
		maxStep := max(2, starMax-minVal+2)
		switch kind {
		case 0:
			return "*"
		case 1:
			step := s.Draw(gen.IntRange(1, maxStep))
			return fmt.Sprintf("*/%d", step)
		case 2:
			v := s.Draw(gen.IntRange(minVal, maxVal))
			return strconv.Itoa(v)
		case 3:
			v := s.Draw(gen.IntRange(minVal, maxVal))
			step := s.Draw(gen.IntRange(1, maxStep))
			return fmt.Sprintf("%d/%d", v, step)
		case 4:
			lo := s.Draw(gen.IntRange(minVal, maxVal))
			hi := s.Draw(gen.IntRange(lo, maxVal))
			return fmt.Sprintf("%d-%d", lo, hi)
		default:
			lo := s.Draw(gen.IntRange(minVal, maxVal))
			hi := s.Draw(gen.IntRange(lo, maxVal))
			step := s.Draw(gen.IntRange(1, max(2, hi-lo+2)))
			return fmt.Sprintf("%d-%d/%d", lo, hi, step)
		}
	})
}

func cronFieldGen(minVal, maxVal, starMax int, allowStar bool) homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		n := s.Draw(gen.IntRange(1, 3))
		parts := make([]string, n)
		for i := range n {
			parts[i] = s.Draw(cronPartGen(minVal, maxVal, starMax, allowStar))
		}
		return strings.Join(parts, ",")
	})
}

func padWhitespaceGen(s *homun.Source, expr string) string {
	switch s.Draw(gen.IntRange(0, 3)) {
	case 0:
		return expr
	case 1:
		return " " + expr
	case 2:
		return expr + "  "
	default:
		return "\t " + expr + " \n"
	}
}

func validCronGen() homun.Gen[generatedCron] {
	return homun.Custom(func(s *homun.Source) generatedCron {
		kind := s.Draw(gen.IntRange(0, 9))
		switch kind {
		case 0, 1, 2:
			// Arbitrary 5-field Vixie cron expression.
			minF := s.Draw(cronFieldGen(0, 59, 59, true))
			hrF := s.Draw(cronFieldGen(0, 23, 23, true))
			domF := s.Draw(cronFieldGen(1, 31, 31, true))
			monF := s.Draw(cronFieldGen(1, 12, 12, true))
			dowF := s.Draw(cronFieldGen(0, 7, 6, true))
			expr := fmt.Sprintf("%s %s %s %s %s", minF, hrF, domF, monF, dowF)
			domStar := strings.HasPrefix(domF, "*")
			dowStar := strings.HasPrefix(dowF, "*")
			return generatedCron{
				Expr:         padWhitespaceGen(s, expr),
				Kind:         "cron5",
				HasDow7:      strings.Contains(dowF, "7"),
				BothRestrict: !domStar && !dowStar,
				EitherStar:   domStar || dowStar,
			}
		case 3:
			// Both DOM and DOW restricted (Vixie OR semantics), biasing DOW 7.
			minF := s.Draw(cronFieldGen(0, 59, 59, true))
			hrF := s.Draw(cronFieldGen(0, 23, 23, true))
			domF := s.Draw(cronFieldGen(1, 31, 31, false))
			monF := s.Draw(cronFieldGen(1, 12, 12, true))
			var dowF string
			if s.Draw(gen.Bool()) {
				dowF = s.Draw(gen.OneOf("7", "5-7", "5-7/2", "7/2", "1,7", "6-7"))
			} else {
				dowF = s.Draw(cronFieldGen(0, 7, 6, false))
			}
			expr := fmt.Sprintf("%s %s %s %s %s", minF, hrF, domF, monF, dowF)
			return generatedCron{
				Expr:         padWhitespaceGen(s, expr),
				Kind:         "vixie_or",
				HasDow7:      strings.Contains(dowF, "7"),
				BothRestrict: true,
			}
		case 4:
			// Explicitly one star ("*" or "*/step") and one restricted (Vixie AND semantics).
			minF := s.Draw(cronFieldGen(0, 59, 59, true))
			hrF := s.Draw(cronFieldGen(0, 23, 23, true))
			monF := s.Draw(cronFieldGen(1, 12, 12, true))
			var domF, dowF string
			if s.Draw(gen.Bool()) {
				domF = s.Draw(gen.OneOf("*", "*/2", "*/3", "*/5"))
				dowF = s.Draw(cronFieldGen(0, 7, 6, false))
			} else {
				domF = s.Draw(cronFieldGen(1, 31, 31, false))
				dowF = s.Draw(gen.OneOf("*", "*/2", "*/3"))
			}
			expr := fmt.Sprintf("%s %s %s %s %s", minF, hrF, domF, monF, dowF)
			return generatedCron{
				Expr:       padWhitespaceGen(s, expr),
				Kind:       "vixie_and",
				HasDow7:    strings.Contains(dowF, "7"),
				EitherStar: true,
			}
		case 5:
			// Feb 29 leap-day schedule.
			minVal := s.Draw(gen.IntRange(0, 59))
			hrVal := s.Draw(gen.IntRange(0, 23))
			dowF := s.Draw(gen.OneOf("*", "*/2", "2", "4", "7"))
			expr := fmt.Sprintf("%d %d 29 2 %s", minVal, hrVal, dowF)
			dowStar := strings.HasPrefix(dowF, "*")
			return generatedCron{
				Expr:         padWhitespaceGen(s, expr),
				Kind:         "leap_day",
				HasDow7:      dowF == "7",
				BothRestrict: !dowStar,
				EitherStar:   dowStar,
				LeapDay:      true,
			}
		case 6:
			// Month-end 30/31 schedule (across 28/29/30/31-day months).
			minVal := s.Draw(gen.IntRange(0, 59))
			hrVal := s.Draw(gen.IntRange(0, 23))
			domVal := s.Draw(gen.OneOf("30", "31", "30-31"))
			monF := s.Draw(gen.OneOf("*", "1,3,5,7,8,10,12", "4,6,9,11", "2,4", "2", "4"))
			dowF := s.Draw(gen.OneOf("*", "1-5", "0,6", "7"))
			expr := fmt.Sprintf("%d %d %s %s %s", minVal, hrVal, domVal, monF, dowF)
			dowStar := strings.HasPrefix(dowF, "*")
			return generatedCron{
				Expr:         padWhitespaceGen(s, expr),
				Kind:         "month_end",
				HasDow7:      strings.Contains(dowF, "7"),
				BothRestrict: !dowStar,
				EitherStar:   dowStar,
				MonthEnd:     true,
			}
		case 7:
			// Shorthand descriptors (with case and whitespace variations).
			desc := s.Draw(gen.OneOf("@hourly", "@HOURLY", "@daily", "@Daily", "@midnight", "@MIDNIGHT", "@weekly", "@Weekly"))
			return generatedCron{
				Expr:       padWhitespaceGen(s, desc),
				Kind:       "shorthand",
				EitherStar: true,
			}
		default:
			// @every <N>m (including hour+minute whole-minute forms).
			var mins int64
			var durStr string
			switch s.Draw(gen.IntRange(0, 3)) {
			case 0:
				mins = int64(s.Draw(gen.IntRange(1, 60)))
				durStr = fmt.Sprintf("%dm", mins)
			case 1:
				h := int64(s.Draw(gen.IntRange(1, 24)))
				m := int64(s.Draw(gen.IntRange(0, 59)))
				mins = h*60 + m
				if m == 0 {
					durStr = fmt.Sprintf("%dh", h)
				} else {
					durStr = fmt.Sprintf("%dh%dm", h, m)
				}
			case 2:
				mins = int64(s.Draw(gen.OneOf(1, 2, 5, 10, 15, 30, 45, 60, 90, 120, 1440)))
				durStr = fmt.Sprintf("%dm", mins)
			default:
				mins = int64(s.Draw(gen.IntRange(61, 1440)))
				durStr = fmt.Sprintf("%dm", mins)
			}
			prefix := s.Draw(gen.OneOf("@every ", "@EVERY ", "@Every  "))
			return generatedCron{
				Expr:        padWhitespaceGen(s, prefix+durStr),
				Kind:        "every",
				IntervalMin: mins,
			}
		}
	})
}

type generatedTime struct {
	T          time.Time
	IsMonthEnd bool
	SubMinute  bool
	PreEpoch   bool
}

var testLocations = []*time.Location{
	time.UTC,
	time.FixedZone("KST", 9*3600),
	time.FixedZone("EST", -5*3600),
	time.FixedZone("IST", 5*3600+30*60),
}

func cronTimestampGen() homun.Gen[generatedTime] {
	return homun.Custom(func(s *homun.Source) generatedTime {
		loc := testLocations[s.Draw(gen.IntRange(0, len(testLocations)-1))]
		sec := s.Draw(gen.OneOf(0, 0, 1, 29, 30, 59, s.Draw(gen.IntRange(0, 59))))
		nsec := 0
		if s.Draw(gen.Bool()) {
			nsec = s.Draw(gen.IntRange(1, 999_999_999))
		}
		subMin := sec != 0 || nsec != 0

		kind := s.Draw(gen.IntRange(0, 6))
		switch kind {
		case 0:
			// Leap-day vicinity (2024 and 2028).
			year := s.Draw(gen.OneOf(2024, 2028))
			day := s.Draw(gen.OneOf(28, 29))
			hr := s.Draw(gen.IntRange(0, 23))
			min := s.Draw(gen.IntRange(0, 59))
			return generatedTime{
				T:          time.Date(year, time.February, day, hr, min, sec, nsec, loc),
				IsMonthEnd: day == 29,
				SubMinute:  subMin,
			}
		case 1:
			// Year boundary (Dec 31 23:xx or Jan 1 00:xx).
			year := s.Draw(gen.IntRange(2024, 2028))
			if s.Draw(gen.Bool()) {
				min := s.Draw(gen.IntRange(50, 59))
				return generatedTime{
					T:          time.Date(year, time.December, 31, 23, min, sec, nsec, loc),
					IsMonthEnd: true,
					SubMinute:  subMin,
				}
			}
			min := s.Draw(gen.IntRange(0, 10))
			return generatedTime{
				T:         time.Date(year, time.January, 1, 0, min, sec, nsec, loc),
				SubMinute: subMin,
			}
		case 2:
			// Month ends: Jan 31, Feb 28 (non-leap), Apr 30, Jun 30.
			choice := s.Draw(gen.IntRange(0, 3))
			hr := s.Draw(gen.IntRange(0, 23))
			min := s.Draw(gen.IntRange(0, 59))
			var ts time.Time
			switch choice {
			case 0:
				ts = time.Date(2026, time.January, 31, hr, min, sec, nsec, loc)
			case 1:
				ts = time.Date(2025, time.February, 28, hr, min, sec, nsec, loc)
			case 2:
				ts = time.Date(2026, time.April, 30, hr, min, sec, nsec, loc)
			default:
				ts = time.Date(2027, time.June, 30, hr, min, sec, nsec, loc)
			}
			return generatedTime{T: ts, IsMonthEnd: true, SubMinute: subMin}
		case 3:
			// Pre-1970 Unix epoch boundary (tests negative Unix timestamps).
			min := s.Draw(gen.IntRange(0, 59))
			return generatedTime{
				T:         time.Date(1969, time.December, 31, 23, min, sec, nsec, time.UTC),
				SubMinute: subMin,
				PreEpoch:  true,
			}
		default:
			// General timestamp across 2024..2028.
			year := s.Draw(gen.IntRange(2024, 2028))
			month := time.Month(s.Draw(gen.IntRange(1, 12)))
			maxDay := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
			day := s.Draw(gen.IntRange(1, maxDay))
			hr := s.Draw(gen.IntRange(0, 23))
			min := s.Draw(gen.IntRange(0, 59))
			return generatedTime{
				T:          time.Date(year, month, day, hr, min, sec, nsec, loc),
				IsMonthEnd: day == maxDay,
				SubMinute:  subMin,
			}
		}
	})
}

// ---------------------------------------------------------------------------
// 1a. Cron Schedule Oracle Property Test
// ---------------------------------------------------------------------------

func TestCronScheduleNextAndMatchesOracleHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		gc := t.Draw("cron", validCronGen())
		gt := t.Draw("after", cronTimestampGen())

		s, err := ParseSchedule(gc.Expr)
		if err != nil {
			t.Fatalf("ParseSchedule(%q) failed: %v", gc.Expr, err)
		}
		ref, err := refParseCron(gc.Expr)
		if err != nil {
			t.Fatalf("refParseCron(%q) failed: %v", gc.Expr, err)
		}

		// String() must preserve trimmed raw expression (including @hourly/@daily/@midnight/@weekly).
		if got, want := s.String(), strings.TrimSpace(gc.Expr); got != want {
			t.Fatalf("Schedule.String() = %q, want trimmed raw %q", got, want)
		}

		// Interval metadata parity.
		if gc.IntervalMin > 0 {
			if !s.IsInterval() || s.Interval() != time.Duration(gc.IntervalMin)*time.Minute {
				t.Fatalf("interval mismatch for %q: IsInterval=%v Interval=%v want=%dm", gc.Expr, s.IsInterval(), s.Interval(), gc.IntervalMin)
			}
		} else {
			if s.IsInterval() || s.Interval() != 0 {
				t.Fatalf("calendar schedule %q reported interval %v", gc.Expr, s.Interval())
			}
		}

		after := gt.T
		// Independent Vixie Matches agreement at after and surrounding probes.
		probes := []time.Time{
			after,
			after.Truncate(time.Minute),
			after.Add(time.Minute),
			after.Add(24 * time.Hour),
			after.Add(7 * 24 * time.Hour),
		}
		for _, p := range probes {
			if got, want := s.Matches(p), ref.Matches(p); got != want {
				t.Fatalf("Matches(%v) mismatch for %q: got %v, ref %v", p, gc.Expr, got, want)
			}
		}

		start := after.Truncate(time.Minute).Add(time.Minute)
		next := s.Next(after)

		if gc.IntervalMin > 0 {
			if next.IsZero() {
				t.Fatalf("@every %q returned zero Next(%v)", gc.Expr, after)
			}
			// Alignment to Unix epoch minutes.
			if next.Unix()%60 != 0 || (next.Unix()/60)%gc.IntervalMin != 0 {
				t.Fatalf("@every %q Next(%v)=%v (unix=%d) not aligned to %dm", gc.Expr, after, next, next.Unix(), gc.IntervalMin)
			}
			// Exact spacing to subsequent firing.
			wantFollowing := next.Add(time.Duration(gc.IntervalMin) * time.Minute)
			if gotFollowing := s.Next(next); !gotFollowing.Equal(wantFollowing) {
				t.Fatalf("@every %q Next(Next(%v))=%v, want %v", gc.Expr, after, gotFollowing, wantFollowing)
			}
			if gc.IntervalMin > 1 {
				if s.Matches(next.Add(-time.Minute)) || s.Matches(next.Add(time.Minute)) {
					t.Fatalf("@every %q matched adjacent minute around %v", gc.Expr, next)
				}
			}
		}

		multiDayGap := false
		if !next.IsZero() {
			if !next.After(after) {
				t.Fatalf("Next(%v) = %v is not strictly after after for %q", after, next, gc.Expr)
			}
			if next.Before(start) {
				t.Fatalf("Next(%v) = %v precedes earliest candidate minute %v for %q", after, next, start, gc.Expr)
			}
			if next.Second() != 0 || next.Nanosecond() != 0 {
				t.Fatalf("Next(%v) = %v has non-zero sub-minute components for %q", after, next, gc.Expr)
			}
			if next.Location() != after.Location() {
				t.Fatalf("Next(%v) location = %v, want %v", after, next.Location(), after.Location())
			}
			if !s.Matches(next) || !ref.Matches(next) {
				t.Fatalf("Next(%v) = %v does not match schedule %q (sut=%v ref=%v)", after, next, gc.Expr, s.Matches(next), ref.Matches(next))
			}
			if earlier, found := refFindEarlierMatch(ref, s, start, next); found {
				t.Fatalf("Next(%v) = %v is not minimal for %q: earlier match at %v", after, next, gc.Expr, earlier)
			}
			multiDayGap = next.Sub(start) > 48*time.Hour
		} else {
			// Verify no match exists within the documented 4-year search window.
			limit := start.Add(4 * 366 * 24 * time.Hour)
			if earlier, found := refFindEarlierMatch(ref, s, start, limit); found {
				t.Fatalf("Next(%v) returned zero for %q, but reference found match at %v before limit %v", after, gc.Expr, earlier, limit)
			}
		}

		t.Cover("every_interval", 10, gc.IntervalMin > 0)
		t.Cover("shorthand_descriptor", 5, gc.Kind == "shorthand")
		t.Cover("vixie_both_restricted_or", 12, gc.BothRestrict)
		t.Cover("vixie_star_and", 20, gc.EitherStar)
		t.Cover("dow_7_sunday", 5, gc.HasDow7)
		t.Cover("leap_day_schedule", 5, gc.LeapDay)
		t.Cover("month_end_timestamp", 20, gt.IsMonthEnd)
		t.Cover("sub_minute_after", 40, gt.SubMinute)
		t.Cover("pre_epoch_timestamp", 5, gt.PreEpoch)
		t.Cover("multi_day_gap", 10, multiDayGap)
	}, homun.WithChecks(300), homun.WithPropID(cronNextMatchesPropID))
}

// ---------------------------------------------------------------------------
// 1b. Untrusted Schedule Parsing & Invalid Rejection (+ Fuzz)
// ---------------------------------------------------------------------------

func untrustedCronExprGen() homun.Gen[string] {
	tokens := gen.OneOf(
		"*", "/", "-", ",", "0", "1", "7", "29", "30", "31", "59", "60", "99",
		"-1", "+1", "9223372036854775807", "9223372036854775808",
		"@every", "@hourly", "@daily", "@midnight", "@weekly", "@yearly",
		"1m", "30s", "90s", "1m30s", "0s", "-5m", "1h30m", "2562047h47m",
		" ", "\t", "\n", "a", "MON",
	)
	mutated := homun.Custom(func(s *homun.Source) string {
		n := s.Draw(gen.IntRange(0, 10))
		var b strings.Builder
		for range n {
			b.WriteString(s.Draw(tokens))
		}
		return b.String()
	})
	overflowStep := homun.Custom(func(s *homun.Source) string {
		lo := s.Draw(gen.IntRange(0, 10))
		step := s.Draw(gen.OneOf(
			strconv.Itoa(math.MaxInt),
			strconv.Itoa(math.MaxInt-1),
			strconv.Itoa(math.MaxInt-lo),
		))
		return fmt.Sprintf("%d/%s * * * *", lo, step)
	})
	return gen.Weighted(
		gen.Weight(4, gen.StringUTF8Edge(0, 64)),
		gen.Weight(5, mutated),
		gen.Weight(1, overflowStep),
	)
}

func propCronParseUntrusted(t *homun.T) {
	raw := t.Draw("raw", untrustedCronExprGen())
	gt := t.Draw("after", cronTimestampGen())

	s, err := ParseSchedule(raw)
	if err != nil {
		return
	}
	if got, want := s.String(), strings.TrimSpace(raw); got != want {
		t.Fatalf("ParseSchedule(%q).String() = %q, want %q", raw, got, want)
	}
	_ = s.IsInterval()
	_ = s.Interval()
	_ = s.Matches(gt.T)

	next := s.Next(gt.T)
	if !next.IsZero() {
		if !next.After(gt.T) {
			t.Fatalf("ParseSchedule(%q).Next(%v) = %v not after input", raw, gt.T, next)
		}
		if next.Second() != 0 || next.Nanosecond() != 0 {
			t.Fatalf("ParseSchedule(%q).Next(%v) = %v has non-zero sec/nsec", raw, gt.T, next)
		}
		if !s.Matches(next) {
			t.Fatalf("ParseSchedule(%q).Matches(Next(%v)=%v) is false", raw, gt.T, next)
		}
	}
}

type invalidCronCase struct {
	Category string
	Expr     string
}

func invalidCronGen() homun.Gen[invalidCronCase] {
	return homun.Custom(func(s *homun.Source) invalidCronCase {
		cat := s.Draw(gen.IntRange(0, 4))
		switch cat {
		case 0:
			// Impossible calendar dates (with star DOW so DOM and DOW are ANDed).
			pair := s.Draw(gen.OneOf(
				[2]int{30, 2},
				[2]int{31, 2},
				[2]int{31, 4},
				[2]int{31, 6},
				[2]int{31, 9},
				[2]int{31, 11},
			))
			minV := s.Draw(gen.IntRange(0, 59))
			hrV := s.Draw(gen.IntRange(0, 23))
			dow := s.Draw(gen.OneOf("*", "*/2", "*/3"))
			return invalidCronCase{
				Category: "impossible_date",
				Expr:     fmt.Sprintf("%d %d %d %d %s", minV, hrV, pair[0], pair[1], dow),
			}
		case 1:
			// Invalid @every intervals (sub-minute, non-whole-minute, negative, zero, unparseable).
			bad := s.Draw(gen.OneOf(
				"@every 30s",
				"@every 90s",
				"@every 1m30s",
				"@every 61s",
				"@every 59s",
				"@every 500ms",
				"@every 0s",
				"@every 0m",
				"@every -5m",
				"@every 1m1ns",
				"@every ",
				"@every nope",
				"@every 1d",
			))
			return invalidCronCase{Category: "bad_every", Expr: bad}
		case 2:
			// Out-of-range fields or reversed ranges.
			bad := s.Draw(gen.OneOf(
				fmt.Sprintf("%d * * * *", s.Draw(gen.IntRange(60, 120))),
				fmt.Sprintf("* %d * * *", s.Draw(gen.IntRange(24, 99))),
				fmt.Sprintf("* * %d * *", s.Draw(gen.OneOf(0, s.Draw(gen.IntRange(32, 99))))),
				fmt.Sprintf("* * * %d *", s.Draw(gen.OneOf(0, s.Draw(gen.IntRange(13, 99))))),
				fmt.Sprintf("* * * * %d", s.Draw(gen.IntRange(8, 99))),
				"10-5 * * * *",
				"* 20-10 * * *",
				"* * 15-10 * *",
				"* * * 9-3 *",
				"* * * * 5-2",
				"-1 * * * *",
			))
			return invalidCronCase{Category: "out_of_range", Expr: bad}
		case 3:
			// Bad step syntax.
			bad := s.Draw(gen.OneOf(
				"*/0 * * * *",
				"*/-1 * * * *",
				"1-5/0 * * * *",
				"1-5/-2 * * * *",
				"*/abc * * * *",
				"*/ * * * *",
				"/5 * * * *",
				"1/2/3 * * * *",
				"* * * * */0",
			))
			return invalidCronCase{Category: "bad_step", Expr: bad}
		default:
			// Wrong field counts or empty list items.
			bad := s.Draw(gen.OneOf(
				"",
				"   ",
				"*",
				"* *",
				"* * *",
				"* * * *",
				"* * * * * *",
				"1, * * * *",
				",1 * * * *",
				"1,,2 * * * *",
				"@yearly",
				"@monthly",
			))
			return invalidCronCase{Category: "malformed", Expr: bad}
		}
	})
}

func TestCronParseUntrustedHomun(t *testing.T) {
	homun.Check(t, propCronParseUntrusted,
		homun.WithChecks(300),
		homun.WithPropID(cronParseUntrustedPropID),
	)

	homun.Check(t, func(t *homun.T) {
		c := t.Draw("invalid", invalidCronGen())
		gt := t.Draw("after", cronTimestampGen())

		if c.Category == "impossible_date" {
			sched, err := ParseSchedule(c.Expr)
			if err == nil {
				if next := sched.Next(gt.T); !next.IsZero() {
					t.Fatalf("impossible date %q unexpectedly produced Next(%v) = %v", c.Expr, gt.T, next)
				}
			}
			r := Routine{
				Name:     "invalid-cron",
				Project:  "/tmp/repo",
				Agent:    "claude",
				Trigger:  TriggerCron,
				Schedule: c.Expr,
				Prompt:   "run",
			}
			if err := r.Validate(); err == nil {
				t.Fatalf("Routine.Validate() accepted impossible date schedule %q", c.Expr)
			}
		} else {
			if sched, err := ParseSchedule(c.Expr); err == nil {
				t.Fatalf("ParseSchedule(%q) [%s] unexpectedly succeeded: %+v", c.Expr, c.Category, sched)
			}
		}

		t.Cover("invalid_impossible_date", 10, c.Category == "impossible_date")
		t.Cover("invalid_bad_every", 10, c.Category == "bad_every")
		t.Cover("invalid_out_of_range", 10, c.Category == "out_of_range")
		t.Cover("invalid_bad_step", 10, c.Category == "bad_step")
		t.Cover("invalid_malformed", 10, c.Category == "malformed")
	}, homun.WithChecks(200), homun.WithPropID(cronInvalidRejectPropID))
}

func FuzzParseScheduleHomun(f *testing.F) {
	homun.Fuzz(f, propCronParseUntrusted, homun.WithPropID(cronParseUntrustedPropID))
}

// ---------------------------------------------------------------------------
// 2. Seen Bounded Set & TriggerState Stateful + Differential Tests
// ---------------------------------------------------------------------------

type seenSUT struct {
	state TriggerState
}

type seenModel struct {
	source           string
	lastCronMinute   int64
	baselined        bool
	prWatermark      int64
	lastForgeRun     int64
	added            map[int64]bool
	addedList        []int64
	maxAdded         int64
	prevFloor        int64
	everOverflowed   bool
	everAtCapacity   bool
	addedNonPositive bool
	addedOutOfOrder  bool
	addedDuplicate   bool
	didJSONRoundTrip bool
	didSameSource    bool
	didOtherSource   bool
}

func newSeenModel() seenModel {
	return seenModel{
		source:         "forge_ci_failed /repo-a",
		lastCronMinute: 29_500_000,
		baselined:      true,
		prWatermark:    100,
		lastForgeRun:   1_770_000_000,
		added:          make(map[int64]bool),
	}
}

func newSeenSUT() *seenSUT {
	return &seenSUT{
		state: TriggerState{
			Source:         "forge_ci_failed /repo-a",
			LastCronMinute: 29_500_000,
			Baselined:      true,
			PRWatermark:    100,
			LastForgeRun:   1_770_000_000,
		},
	}
}

func (m *seenModel) recordAdd(id int64) {
	if id <= 0 {
		m.addedNonPositive = true
	}
	if m.added[id] {
		m.addedDuplicate = true
	} else {
		if len(m.addedList) > 0 && id < m.maxAdded {
			m.addedOutOfOrder = true
		}
		m.added[id] = true
		m.addedList = append(m.addedList, id)
		if len(m.addedList) == 1 || id > m.maxAdded {
			m.maxAdded = id
		}
	}
}

func drawInterestingID(s *homun.Source, m seenModel) int64 {
	kind := s.Draw(gen.IntRange(0, 6))
	switch kind {
	case 0:
		// Negative or zero IDs.
		return s.Draw(gen.OneOf(int64(0), int64(-1), int64(-42), int64(math.MinInt64/2), s.Draw(gen.IntRange[int64](-500, 0))))
	case 1:
		// Monotonic increment past current max.
		base := max(m.maxAdded, int64(0))
		return base + s.Draw(gen.IntRange[int64](1, 5))
	case 2:
		// Duplicate from previously added IDs.
		if len(m.addedList) > 0 {
			return m.addedList[s.Draw(gen.IntRange(0, len(m.addedList)-1))]
		}
		return s.Draw(gen.IntRange[int64](1, 50))
	case 3:
		// Out-of-order smaller positive ID (near or below floor/max).
		hi := max(m.maxAdded, int64(20))
		return s.Draw(gen.IntRange[int64](1, hi))
	case 4:
		// Near prevFloor boundary.
		delta := s.Draw(gen.IntRange[int64](-3, 3))
		return m.prevFloor + delta
	case 5:
		// Small dense positive range to provoke collisions and gaps.
		return s.Draw(gen.IntRange[int64](1, 400))
	default:
		// Wide positive range.
		return s.Draw(gen.IntRange[int64](1, 100_000))
	}
}

func drawBurstIDs(s *homun.Source, m seenModel) []int64 {
	pattern := s.Draw(gen.IntRange(0, 3))
	n := s.Draw(gen.IntRange(maxSeenRuns/2, maxSeenRuns+80))
	out := make([]int64, n)
	base := max(m.maxAdded, int64(0)) + 1
	switch pattern {
	case 0:
		// Monotonic ascending burst.
		cur := base
		for i := range n {
			cur += s.Draw(gen.IntRange[int64](1, 3))
			out[i] = cur
		}
	case 1:
		// Strictly descending burst (out-of-order arrivals).
		start := base + int64(n)*2
		for i := range n {
			out[i] = start - int64(i)*2
		}
	case 2:
		// Mixed duplicates, negatives, zeros, and positives.
		for i := range n {
			switch i % 9 {
			case 0:
				out[i] = -int64(i)
			case 1:
				out[i] = 0
			case 2:
				out[i] = base + int64(i/2)
			default:
				out[i] = base + int64(i) + s.Draw(gen.IntRange[int64](0, 4))
			}
		}
	default:
		// Shuffled contiguous range.
		for i := range n {
			out[i] = base + int64(i)
		}
		out = s.Draw(gen.Permutation(out))
	}
	return out
}

func checkSeenInvariants(sut *seenSUT, m seenModel) error {
	s := sut.state.FailedRuns
	if len(s.IDs) > maxSeenRuns {
		return fmt.Errorf("len(IDs)=%d exceeds maxSeenRuns=%d", len(s.IDs), maxSeenRuns)
	}
	if s.Floor < m.prevFloor {
		return fmt.Errorf("Floor regressed from %d to %d", m.prevFloor, s.Floor)
	}
	for i, id := range s.IDs {
		if id <= s.Floor {
			return fmt.Errorf("IDs[%d]=%d is not strictly > Floor=%d", i, id, s.Floor)
		}
		if i > 0 && s.IDs[i-1] >= id {
			return fmt.Errorf("IDs not strictly ascending at %d: %d >= %d", i, s.IDs[i-1], id)
		}
		if !m.added[id] {
			return fmt.Errorf("IDs contains phantom id %d never added", id)
		}
	}
	// Every ID ever added must report Has(id) == true forever (no false negatives).
	// Every added ID > Floor must still be present in IDs (no premature eviction).
	aboveFloorCount := 0
	for id := range m.added {
		if !s.Has(id) {
			return fmt.Errorf("false negative: added id %d not reported by Has (Floor=%d)", id, s.Floor)
		}
		if id > s.Floor {
			aboveFloorCount++
			if _, ok := slices.BinarySearch(s.IDs, id); !ok {
				return fmt.Errorf("added id %d > Floor=%d missing from IDs", id, s.Floor)
			}
		}
	}
	if aboveFloorCount != len(s.IDs) {
		return fmt.Errorf("above-floor added count %d != len(IDs) %d", aboveFloorCount, len(s.IDs))
	}
	// Every id <= Floor must return Has(id) == true.
	for _, probe := range []int64{s.Floor, 0, -1, -999} {
		if probe <= s.Floor && !s.Has(probe) {
			return fmt.Errorf("Has(%d) = false, want true (<= Floor=%d)", probe, s.Floor)
		}
	}
	if s.Floor > math.MinInt64 && !s.Has(s.Floor-1) {
		return fmt.Errorf("Has(Floor-1=%d) = false, want true", s.Floor-1)
	}
	// No false positives strictly above Floor: check gaps and above max.
	aboveMax := max(s.Floor, m.maxAdded) + 1
	if s.Has(aboveMax) {
		return fmt.Errorf("false positive: Has(%d) = true for never-added id > Floor=%d", aboveMax, s.Floor)
	}
	if len(s.IDs) > 0 && s.IDs[0] > s.Floor+1 {
		gap := s.Floor + 1
		if s.Has(gap) != m.added[gap] {
			return fmt.Errorf("gap probe Has(%d) = %v, want %v", gap, s.Has(gap), m.added[gap])
		}
	}
	for i := 1; i < len(s.IDs) && i < 16; i++ {
		if s.IDs[i] > s.IDs[i-1]+1 {
			gap := s.IDs[i-1] + 1
			if s.Has(gap) != m.added[gap] {
				return fmt.Errorf("interior gap probe Has(%d) = %v, want %v", gap, s.Has(gap), m.added[gap])
			}
		}
	}
	return nil
}

type seenDiffCase struct {
	Adds          []int64
	Queries       []int64
	RoundTripJSON bool
}

type seenDiffResult struct {
	Floor        int64
	IDs          []int64
	QueryResults []bool
}

// refEvalSeen is an independent, order-invariant reference model for Seen:
// it takes the unique positive added IDs, keeps the maxSeenRuns highest in IDs,
// and sets Floor to the highest evicted ID (or 0 if <= maxSeenRuns).
func refEvalSeen(c seenDiffCase) (seenDiffResult, error) {
	posSet := make(map[int64]struct{}, len(c.Adds))
	for _, id := range c.Adds {
		if id > 0 {
			posSet[id] = struct{}{}
		}
	}
	sorted := make([]int64, 0, len(posSet))
	for id := range posSet {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)

	var floor int64
	kept := sorted
	if len(sorted) > maxSeenRuns {
		cut := len(sorted) - maxSeenRuns
		floor = sorted[cut-1]
		kept = slices.Clone(sorted[cut:])
	}
	keptSet := make(map[int64]bool, len(kept))
	for _, id := range kept {
		keptSet[id] = true
	}

	res := make([]bool, len(c.Queries))
	for i, q := range c.Queries {
		res[i] = q <= floor || keptSet[q]
	}
	if len(kept) == 0 {
		kept = nil
	}
	return seenDiffResult{Floor: floor, IDs: kept, QueryResults: res}, nil
}

func candEvalSeen(c seenDiffCase) (seenDiffResult, error) {
	var s Seen
	for _, id := range c.Adds {
		s.Add(id)
	}
	if c.RoundTripJSON {
		raw, err := json.Marshal(s)
		if err != nil {
			return seenDiffResult{}, err
		}
		var decoded Seen
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return seenDiffResult{}, err
		}
		s = decoded
	}
	res := make([]bool, len(c.Queries))
	for i, q := range c.Queries {
		res[i] = s.Has(q)
	}
	ids := slices.Clone(s.IDs)
	if len(ids) == 0 {
		ids = nil
	}
	return seenDiffResult{Floor: s.Floor, IDs: ids, QueryResults: res}, nil
}

func seenDiffCaseGen() homun.Gen[seenDiffCase] {
	return homun.Custom(func(s *homun.Source) seenDiffCase {
		var adds []int64
		kind := s.Draw(gen.IntRange(0, 3))
		switch kind {
		case 0:
			// Small mixed list (often below capacity).
			n := s.Draw(gen.IntRange(0, 40))
			adds = make([]int64, n)
			for i := range n {
				adds[i] = s.Draw(gen.IntRange[int64](-10, 60))
			}
		case 1:
			// Burst > maxSeenRuns in random/shuffled order with duplicates & negatives.
			n := s.Draw(gen.IntRange(maxSeenRuns+1, maxSeenRuns+80))
			adds = make([]int64, n)
			for i := range n {
				switch i % 11 {
				case 0:
					adds[i] = -int64(i)
				case 1:
					adds[i] = 0
				default:
					adds[i] = s.Draw(gen.IntRange[int64](1, int64(maxSeenRuns+120)))
				}
			}
		case 2:
			// Monotonic burst exceeding capacity, followed by late out-of-order IDs.
			n := s.Draw(gen.IntRange(maxSeenRuns+5, maxSeenRuns+60))
			adds = make([]int64, n)
			for i := range n {
				adds[i] = int64(i + 1)
			}
			late := s.Draw(gen.IntRange(1, 15))
			for range late {
				adds = append(adds, s.Draw(gen.IntRange[int64](-5, int64(n+10))))
			}
		default:
			// Descending burst > capacity.
			n := s.Draw(gen.IntRange(maxSeenRuns+1, maxSeenRuns+50))
			adds = make([]int64, n)
			for i := range n {
				adds[i] = int64(n-i) * 2
			}
		}

		// Build targeted queries covering added IDs, gaps, negatives, zero, and above-max.
		queries := make([]int64, 0, 24)
		queries = append(queries, math.MinInt64, -100, -1, 0, 1, 2, int64(maxSeenRuns), int64(maxSeenRuns+1), int64(maxSeenRuns+200))
		for range s.Draw(gen.IntRange(4, 14)) {
			if len(adds) > 0 && s.Draw(gen.Bool()) {
				base := adds[s.Draw(gen.IntRange(0, len(adds)-1))]
				offset := s.Draw(gen.IntRange[int64](-1, 1))
				queries = append(queries, base+offset)
			} else {
				queries = append(queries, s.Draw(gen.IntRange[int64](-20, int64(maxSeenRuns+150))))
			}
		}
		return seenDiffCase{
			Adds:          adds,
			Queries:       queries,
			RoundTripJSON: s.Draw(gen.Bool()),
		}
	})
}

func TestSeenBoundedSetStatefulHomun(t *testing.T) {
	type addObs struct {
		Floor int64
		Len   int
	}
	addSingleRule := stateful.Rule("Add", 6,
		func(m seenModel) homun.Gen[int64] {
			return homun.Custom(func(s *homun.Source) int64 { return drawInterestingID(s, m) })
		},
		func(sut *seenSUT, id int64) addObs {
			sut.state.FailedRuns.Add(id)
			return addObs{Floor: sut.state.FailedRuns.Floor, Len: len(sut.state.FailedRuns.IDs)}
		},
		func(m *seenModel, id int64, obs addObs) error {
			m.recordAdd(id)
			if obs.Floor > 0 {
				m.everOverflowed = true
			}
			if obs.Len == maxSeenRuns {
				m.everAtCapacity = true
			}
			m.prevFloor = obs.Floor
			return nil
		},
	)

	addBurstRule := stateful.Rule("AddBurst", 4,
		func(m seenModel) homun.Gen[[]int64] {
			return homun.Custom(func(s *homun.Source) []int64 { return drawBurstIDs(s, m) })
		},
		func(sut *seenSUT, ids []int64) addObs {
			for _, id := range ids {
				sut.state.FailedRuns.Add(id)
			}
			return addObs{Floor: sut.state.FailedRuns.Floor, Len: len(sut.state.FailedRuns.IDs)}
		},
		func(m *seenModel, ids []int64, obs addObs) error {
			for _, id := range ids {
				m.recordAdd(id)
			}
			if obs.Floor > 0 {
				m.everOverflowed = true
			}
			if obs.Len == maxSeenRuns {
				m.everAtCapacity = true
			}
			m.prevFloor = obs.Floor
			return nil
		},
		stateful.RuleOpts[seenModel, []int64]{
			CloneArgs: slices.Clone[[]int64],
		},
	)

	type hasObs struct {
		Has   bool
		Floor int64
	}
	hasRule := stateful.Rule("Has", 5,
		func(m seenModel) homun.Gen[int64] {
			return homun.Custom(func(s *homun.Source) int64 { return drawInterestingID(s, m) })
		},
		func(sut *seenSUT, id int64) hasObs {
			return hasObs{Has: sut.state.FailedRuns.Has(id), Floor: sut.state.FailedRuns.Floor}
		},
		func(m *seenModel, id int64, obs hasObs) error {
			if m.added[id] && !obs.Has {
				return fmt.Errorf("Has(%d) = false for previously added id (Floor=%d)", id, obs.Floor)
			}
			if id <= obs.Floor {
				if !obs.Has {
					return fmt.Errorf("Has(%d) = false for id <= Floor=%d", id, obs.Floor)
				}
				return nil
			}
			if want := m.added[id]; obs.Has != want {
				return fmt.Errorf("Has(%d) = %v, want %v (above Floor=%d)", id, obs.Has, want, obs.Floor)
			}
			return nil
		},
	)

	type roundTripObs struct {
		BeforeFloor int64
		AfterFloor  int64
		BeforeIDs   []int64
		AfterIDs    []int64
		CronBefore  int64
		CronAfter   int64
		Err         error
	}
	jsonRoundTripRule := stateful.StaticRule("JSONRoundTrip", 3, gen.Const(struct{}{}),
		func(sut *seenSUT, _ struct{}) roundTripObs {
			obs := roundTripObs{
				BeforeFloor: sut.state.FailedRuns.Floor,
				BeforeIDs:   slices.Clone(sut.state.FailedRuns.IDs),
				CronBefore:  sut.state.LastCronMinute,
			}
			// Round-trip standalone Seen.
			rawSeen, err := json.Marshal(sut.state.FailedRuns)
			if err != nil {
				obs.Err = err
				return obs
			}
			var decodedSeen Seen
			if err := json.Unmarshal(rawSeen, &decodedSeen); err != nil {
				obs.Err = err
				return obs
			}
			// Round-trip full TriggerState.
			rawState, err := json.Marshal(sut.state)
			if err != nil {
				obs.Err = err
				return obs
			}
			var decodedState TriggerState
			if err := json.Unmarshal(rawState, &decodedState); err != nil {
				obs.Err = err
				return obs
			}
			if decodedSeen.Floor != decodedState.FailedRuns.Floor || !slices.Equal(decodedSeen.IDs, decodedState.FailedRuns.IDs) {
				obs.Err = fmt.Errorf("standalone Seen round-trip %+v != TriggerState.FailedRuns %+v", decodedSeen, decodedState.FailedRuns)
				return obs
			}
			sut.state = decodedState
			obs.AfterFloor = sut.state.FailedRuns.Floor
			obs.AfterIDs = slices.Clone(sut.state.FailedRuns.IDs)
			obs.CronAfter = sut.state.LastCronMinute
			return obs
		},
		func(m *seenModel, _ struct{}, obs roundTripObs) error {
			if obs.Err != nil {
				return fmt.Errorf("JSON round-trip failed: %w", obs.Err)
			}
			if obs.BeforeFloor != obs.AfterFloor || !slices.Equal(obs.BeforeIDs, obs.AfterIDs) {
				return fmt.Errorf("Seen changed across JSON round-trip: (%d, %v) -> (%d, %v)",
					obs.BeforeFloor, obs.BeforeIDs, obs.AfterFloor, obs.AfterIDs)
			}
			if obs.CronBefore != obs.CronAfter {
				return fmt.Errorf("LastCronMinute changed across JSON round-trip: %d -> %d", obs.CronBefore, obs.CronAfter)
			}
			m.didJSONRoundTrip = true
			return nil
		},
	)

	type forSourceObs struct {
		PrevSource string
		Next       TriggerState
		Prev       TriggerState
	}
	forSourceRule := stateful.Rule("ForSource", 2,
		func(m seenModel) homun.Gen[string] {
			return gen.OneOf(
				m.source,
				"forge_ci_failed /repo-a",
				"forge_ci_failed /repo-b",
				"forge_pr_opened /repo-a",
			)
		},
		func(sut *seenSUT, src string) forSourceObs {
			prev := sut.state
			prev.FailedRuns.IDs = slices.Clone(prev.FailedRuns.IDs)
			next := sut.state.For(src)
			sut.state = next
			return forSourceObs{PrevSource: prev.Source, Prev: prev, Next: next}
		},
		func(m *seenModel, src string, obs forSourceObs) error {
			if obs.Next.LastCronMinute != m.lastCronMinute {
				return fmt.Errorf("For(%q) lost LastCronMinute: got %d, want %d", src, obs.Next.LastCronMinute, m.lastCronMinute)
			}
			if src == obs.PrevSource {
				m.didSameSource = true
				if obs.Next.Source != src ||
					obs.Next.Baselined != obs.Prev.Baselined ||
					obs.Next.PRWatermark != obs.Prev.PRWatermark ||
					obs.Next.LastForgeRun != obs.Prev.LastForgeRun ||
					obs.Next.FailedRuns.Floor != obs.Prev.FailedRuns.Floor ||
					!slices.Equal(obs.Next.FailedRuns.IDs, obs.Prev.FailedRuns.IDs) {
					return fmt.Errorf("For(same source %q) altered state: %+v -> %+v", src, obs.Prev, obs.Next)
				}
				return nil
			}
			// Source changed: forge cursors must be reset while LastCronMinute is kept.
			m.didOtherSource = true
			if obs.Next.Source != src {
				return fmt.Errorf("For(%q).Source = %q", src, obs.Next.Source)
			}
			if obs.Next.Baselined || obs.Next.PRWatermark != 0 || obs.Next.LastForgeRun != 0 ||
				obs.Next.FailedRuns.Floor != 0 || len(obs.Next.FailedRuns.IDs) != 0 {
				return fmt.Errorf("For(new source %q) failed to reset forge cursors: %+v", src, obs.Next)
			}
			m.source = src
			m.baselined = false
			m.prWatermark = 0
			m.lastForgeRun = 0
			m.added = make(map[int64]bool)
			m.addedList = nil
			m.maxAdded = 0
			m.prevFloor = 0
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*seenSUT, seenModel]{
		MaxSteps:       20,
		NewSUT:         newSeenSUT,
		NewModel:       newSeenModel,
		Actions:        []stateful.ActionSpec[*seenSUT, seenModel]{addSingleRule, addBurstRule, hasRule, jsonRoundTripRule, forSourceRule},
		CheckInvariant: checkSeenInvariants,
		AfterStep: func(t *homun.T, _ *seenSUT, m seenModel) {
			t.Cover("overflowed_floor", 25, m.everOverflowed)
			t.Cover("at_capacity", 25, m.everAtCapacity)
			t.Cover("non_positive_added", 25, m.addedNonPositive)
			t.Cover("out_of_order_added", 30, m.addedOutOfOrder)
			t.Cover("duplicate_added", 25, m.addedDuplicate)
			t.Cover("json_roundtrip", 25, m.didJSONRoundTrip)
			t.Cover("same_source_preserved", 15, m.didSameSource)
			t.Cover("other_source_reset", 15, m.didOtherSource)
		},
	}, homun.WithChecks(150), homun.WithPropID(seenStatefulPropID))

	// Differential oracle check comparing Seen (with arbitrary order & JSON round-trip)
	// against the independent sorted-unique-positive-keys reference model.
	homun.CheckDiff(t, homun.DiffSpec[seenDiffCase, seenDiffResult]{
		Gen: seenDiffCaseGen(),
		Clone: func(c seenDiffCase) seenDiffCase {
			return seenDiffCase{
				Adds:          slices.Clone(c.Adds),
				Queries:       slices.Clone(c.Queries),
				RoundTripJSON: c.RoundTripJSON,
			}
		},
		Reference: refEvalSeen,
		Candidate: candEvalSeen,
		Equal: func(ref, cand seenDiffResult) bool {
			return ref.Floor == cand.Floor &&
				slices.Equal(ref.IDs, cand.IDs) &&
				slices.Equal(ref.QueryResults, cand.QueryResults)
		},
	}, homun.WithChecks(200), homun.WithPropID(seenDiffPropID))
}
