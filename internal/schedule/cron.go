// Package schedule parses 5-field cron expressions and evaluates their
// occurrences in an IANA timezone with DST-correct wall-clock semantics.
package schedule

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

const (
	maxCronYear = 3000
	// dstBacktrackMargin covers any IANA DST fall-back fold (standard 1h or 30m)
	// when scanning wall-clock minutes backward from until.
	dstBacktrackMargin = 2 * time.Hour
)

type CronSchedule struct {
	minute  uint64 // bits 0..59
	hour    uint32 // bits 0..23
	dom     uint32 // bits 1..31
	month   uint16 // bits 1..12
	dow     uint8  // bits 0..6 (0 = Sunday)
	domWild bool
	dowWild bool
}

type fieldSpec struct {
	name      string
	lo        int
	hi        int
	names     map[string]int
	sundaySev bool
}

var (
	monthNames = map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4,
		"may": 5, "jun": 6, "jul": 7, "aug": 8,
		"sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}
	dowNames = map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3,
		"thu": 4, "fri": 5, "sat": 6,
	}
	minuteFieldSpec = fieldSpec{name: "minute", lo: 0, hi: 59}
	hourFieldSpec   = fieldSpec{name: "hour", lo: 0, hi: 23}
	domFieldSpec    = fieldSpec{name: "day-of-month", lo: 1, hi: 31}
	monthFieldSpec  = fieldSpec{name: "month", lo: 1, hi: 12, names: monthNames}
	dowFieldSpec    = fieldSpec{name: "day-of-week", lo: 0, hi: 6, names: dowNames, sundaySev: true}
)

func ParseCron(spec string) (CronSchedule, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return CronSchedule{}, errors.New("cron expression is empty")
	}
	fields := strings.Fields(trimmed)
	if strings.HasPrefix(trimmed, "@") {
		if len(fields) != 1 {
			return CronSchedule{}, fmt.Errorf("cron descriptor %q is not supported", trimmed)
		}
		switch strings.ToLower(fields[0]) {
		case "@hourly":
			fields = []string{"0", "*", "*", "*", "*"}
		case "@daily":
			fields = []string{"0", "0", "*", "*", "*"}
		case "@weekly":
			fields = []string{"0", "0", "*", "*", "0"}
		case "@monthly":
			fields = []string{"0", "0", "1", "*", "*"}
		default:
			return CronSchedule{}, fmt.Errorf("cron descriptor %q is not supported", fields[0])
		}
	}
	if len(fields) == 6 {
		return CronSchedule{}, errors.New("cron seconds field is not supported: expected 5 fields, got 6")
	}
	if len(fields) != 5 {
		return CronSchedule{}, fmt.Errorf("cron expression must have 5 fields, got %d", len(fields))
	}
	specs := []fieldSpec{minuteFieldSpec, hourFieldSpec, domFieldSpec, monthFieldSpec, dowFieldSpec}
	masks := make([]uint64, len(specs))
	for i, spec := range specs {
		var err error
		if masks[i], err = parseCronField(fields[i], spec); err != nil {
			return CronSchedule{}, err
		}
	}
	return CronSchedule{
		minute:  masks[0],
		hour:    uint32(masks[1]),
		dom:     uint32(masks[2]),
		month:   uint16(masks[3]),
		dow:     uint8(masks[4]),
		domWild: strings.HasPrefix(fields[2], "*"),
		dowWild: strings.HasPrefix(fields[4], "*"),
	}, nil
}

func parseCronField(raw string, spec fieldSpec) (uint64, error) {
	var mask uint64
	for item := range strings.SplitSeq(raw, ",") {
		if item == "" {
			return 0, fmt.Errorf("cron %s field: empty list item in %q", spec.name, raw)
		}
		base, stepStr, hasStep := strings.Cut(item, "/")
		if hasStep && strings.Contains(stepStr, "/") {
			return 0, fmt.Errorf("cron %s field: invalid step in %q", spec.name, item)
		}
		step := 1
		if hasStep {
			n, ok := parseDigits(stepStr, 1)
			if !ok {
				return 0, fmt.Errorf("cron %s field: invalid step %q", spec.name, stepStr)
			}
			step = n
		}
		var start, end int
		switch {
		case base == "*":
			start = spec.lo
			end = spec.hi
		case strings.Contains(base, "-"):
			startStr, endStr, _ := strings.Cut(base, "-")
			if startStr == "" || endStr == "" || strings.Contains(endStr, "-") {
				return 0, fmt.Errorf("cron %s field: invalid range %q", spec.name, base)
			}
			var ok bool
			start, ok = parseAtom(startStr, spec, false)
			if !ok {
				return 0, fmt.Errorf("cron %s field: invalid value %q", spec.name, startStr)
			}
			end, ok = parseAtom(endStr, spec, start > 0)
			if !ok {
				return 0, fmt.Errorf("cron %s field: invalid value %q", spec.name, endStr)
			}
			if start > end {
				return 0, fmt.Errorf("cron %s field: range start exceeds end in %q", spec.name, base)
			}
		default:
			val, ok := parseAtom(base, spec, false)
			if !ok {
				return 0, fmt.Errorf("cron %s field: invalid value %q", spec.name, base)
			}
			if hasStep {
				if spec.sundaySev && val == 7 {
					val = 0
				}
				start = val
				end = spec.hi
			} else {
				start = val
				end = val
			}
		}
		for v := start; ; {
			bit := v
			if spec.sundaySev && bit == 7 {
				bit = 0
			}
			mask |= 1 << uint(bit)
			if step > end-v {
				break
			}
			v += step
		}
	}
	return mask, nil
}

func parseAtom(raw string, spec fieldSpec, allowSunSeven bool) (int, bool) {
	if raw == "" {
		return 0, false
	}
	if spec.names != nil {
		lower := strings.ToLower(raw)
		if v, ok := spec.names[lower]; ok {
			if spec.sundaySev && allowSunSeven && v == 0 {
				return 7, true
			}
			return v, true
		}
	}
	n, ok := parseDigits(raw, 0)
	if !ok {
		return 0, false
	}
	hi := spec.hi
	if spec.sundaySev {
		hi = 7
	}
	if n < spec.lo || n > hi {
		return 0, false
	}
	return n, true
}

func parseDigits(s string, lowest int) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lowest {
		return 0, false
	}
	return n, true
}

func (s CronSchedule) Next(after time.Time, loc *time.Location) time.Time {
	if s.minute == 0 || s.hour == 0 || s.dom == 0 || s.month == 0 || s.dow == 0 {
		return time.Time{}
	}
	if loc == nil {
		loc = time.UTC
	}
	local := after.In(loc)
	year, month, day := local.Date()
	hour, minute := local.Hour(), local.Minute()
	advanceMinute(&year, &month, &day, &hour, &minute)
	for year < maxCronYear {
		nextMonth, ok := nextSetBit(uint64(s.month), int(month))
		if !ok {
			year++
			month = time.January
			day = 1
			hour = 0
			minute = 0
			continue
		}
		if nextMonth != int(month) {
			month = time.Month(nextMonth)
			day = 1
			hour = 0
			minute = 0
			continue
		}
		dim := daysInMonth(year, month)
		if day > dim {
			advanceMonth(&year, &month, &day, &hour, &minute)
			continue
		}
		dow := int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday())
		if !s.matchDay(day, dow) {
			if s.dowWild {
				nextDOM, ok := nextSetBit(uint64(s.dom), day+1)
				if !ok || nextDOM > dim {
					advanceMonth(&year, &month, &day, &hour, &minute)
				} else {
					day = nextDOM
					hour = 0
					minute = 0
				}
			} else {
				advanceDay(&year, &month, &day, &hour, &minute)
			}
			continue
		}
		nextHour, ok := nextSetBit(uint64(s.hour), hour)
		if !ok {
			advanceDay(&year, &month, &day, &hour, &minute)
			continue
		}
		if nextHour != hour {
			hour = nextHour
			minute = 0
			continue
		}
		nextMin, ok := nextSetBit(s.minute, minute)
		if !ok {
			advanceHour(&year, &month, &day, &hour, &minute)
			continue
		}
		if nextMin != minute {
			minute = nextMin
			continue
		}
		if inst, ok := resolveWallTime(year, month, day, hour, minute, loc); ok && inst.After(after) {
			return inst
		}
		advanceMinute(&year, &month, &day, &hour, &minute)
	}
	return time.Time{}
}

func (s CronSchedule) LatestSlot(after, until time.Time, loc *time.Location) time.Time {
	if s.minute == 0 || s.hour == 0 || s.dom == 0 || s.month == 0 || s.dow == 0 {
		return time.Time{}
	}
	if loc == nil {
		loc = time.UTC
	}
	if limit := time.Date(maxCronYear, time.January, 2, 0, 0, 0, 0, time.UTC); until.After(limit) {
		until = limit
	}
	if !until.After(after) {
		return time.Time{}
	}
	// resolveWallTime maps valid wall minutes monotonically to their earliest UTC
	// instant, so starting dstBacktrackMargin past until and scanning backward
	// visits valid instants in strictly decreasing UTC order (catching fall-back
	// first-pass slots whose wall clock exceeds until's second-pass wall clock).
	cursor := until.Add(dstBacktrackMargin).In(loc)
	year, month, day := cursor.Date()
	hour, minute := cursor.Hour(), cursor.Minute()
	if year >= maxCronYear {
		year, month, day, hour, minute = maxCronYear-1, time.December, 31, 23, 59
	}
	minYear := after.In(loc).Year() - 1
	for year >= minYear {
		prevMonth, ok := prevSetBit(uint64(s.month), int(month))
		if !ok {
			year--
			month = time.December
			day = 31
			hour = 23
			minute = 59
			continue
		}
		if prevMonth != int(month) {
			month = time.Month(prevMonth)
			day = daysInMonth(year, month)
			hour = 23
			minute = 59
			continue
		}
		dim := daysInMonth(year, month)
		if day > dim {
			day = dim
			hour = 23
			minute = 59
		}
		dow := int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday())
		if !s.matchDay(day, dow) {
			if s.dowWild {
				prevDOM, ok := prevSetBit(uint64(s.dom), day-1)
				if !ok {
					retreatMonth(&year, &month, &day, &hour, &minute)
				} else {
					day = prevDOM
					hour = 23
					minute = 59
				}
			} else {
				retreatDay(&year, &month, &day, &hour, &minute)
			}
			continue
		}
		prevHour, ok := prevSetBit(uint64(s.hour), hour)
		if !ok {
			retreatDay(&year, &month, &day, &hour, &minute)
			continue
		}
		if prevHour != hour {
			hour = prevHour
			minute = 59
			continue
		}
		prevMin, ok := prevSetBit(s.minute, minute)
		if !ok {
			retreatHour(&year, &month, &day, &hour, &minute)
			continue
		}
		if prevMin != minute {
			minute = prevMin
			continue
		}
		if inst, ok := resolveWallTime(year, month, day, hour, minute, loc); ok && !inst.After(until) {
			if inst.After(after) {
				return inst
			}
			return time.Time{}
		}
		retreatMinute(&year, &month, &day, &hour, &minute)
	}
	return time.Time{}
}

func nextOccurrences(s CronSchedule, after time.Time, loc *time.Location, n int) []time.Time {
	var occurrences []time.Time
	for cur := after; len(occurrences) < n; {
		next := s.Next(cur, loc)
		if next.IsZero() {
			break
		}
		occurrences = append(occurrences, next)
		cur = next
	}
	return occurrences
}

func (s CronSchedule) matchDay(dom, dow int) bool {
	domMatch := s.dom&(1<<uint(dom)) != 0
	dowMatch := s.dow&(1<<uint(dow)) != 0
	if !s.domWild && !s.dowWild {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func resolveWallTime(year int, month time.Month, day, hour, minute int, loc *time.Location) (time.Time, bool) {
	cand := time.Date(year, month, day, hour, minute, 0, 0, loc)
	if !sameWallMinute(cand, year, month, day, hour, minute) {
		return time.Time{}, false
	}
	for {
		start, _ := cand.ZoneBounds()
		if start.IsZero() {
			break
		}
		_, curOff := cand.Zone()
		_, prevOff := start.Add(-time.Second).Zone()
		if prevOff <= curOff {
			break
		}
		earlier := cand.Add(-time.Duration(prevOff-curOff) * time.Second)
		if !sameWallMinute(earlier, year, month, day, hour, minute) {
			break
		}
		cand = earlier
	}
	return cand.UTC(), true
}

func sameWallMinute(t time.Time, year int, month time.Month, day, hour, minute int) bool {
	return t.Year() == year &&
		t.Month() == month &&
		t.Day() == day &&
		t.Hour() == hour &&
		t.Minute() == minute &&
		t.Second() == 0
}

func nextSetBit(mask uint64, from int) (int, bool) {
	if from < 0 || from >= 64 {
		return 0, false
	}
	shifted := mask >> uint(from)
	if shifted == 0 {
		return 0, false
	}
	return from + bits.TrailingZeros64(shifted), true
}

func prevSetBit(mask uint64, from int) (int, bool) {
	if from < 0 {
		return 0, false
	}
	if from < 63 {
		mask &= (uint64(1) << uint(from+1)) - 1
	}
	if mask == 0 {
		return 0, false
	}
	return 63 - bits.LeadingZeros64(mask), true
}

func retreatMinute(year *int, month *time.Month, day, hour, minute *int) {
	*minute--
	if *minute >= 0 {
		return
	}
	retreatHour(year, month, day, hour, minute)
}

func retreatHour(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 59
	*hour--
	if *hour >= 0 {
		return
	}
	retreatDay(year, month, day, hour, minute)
}

func retreatDay(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 59
	*hour = 23
	*day--
	if *day >= 1 {
		return
	}
	retreatMonth(year, month, day, hour, minute)
}

func retreatMonth(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 59
	*hour = 23
	*month--
	if *month < time.January {
		*month = time.December
		*year--
	}
	*day = daysInMonth(*year, *month)
}

func advanceMinute(year *int, month *time.Month, day, hour, minute *int) {
	*minute++
	if *minute < 60 {
		return
	}
	advanceHour(year, month, day, hour, minute)
}

func advanceHour(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 0
	*hour++
	if *hour < 24 {
		return
	}
	advanceDay(year, month, day, hour, minute)
}

func advanceDay(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 0
	*hour = 0
	*day++
	if *day <= daysInMonth(*year, *month) {
		return
	}
	advanceMonth(year, month, day, hour, minute)
}

func advanceMonth(year *int, month *time.Month, day, hour, minute *int) {
	*minute = 0
	*hour = 0
	*day = 1
	*month++
	if *month <= time.December {
		return
	}
	*month = time.January
	*year++
}

func daysInMonth(year int, month time.Month) int {
	switch month {
	case time.April, time.June, time.September, time.November:
		return 30
	case time.February:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	default:
		return 31
	}
}
