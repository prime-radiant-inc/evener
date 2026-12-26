package schedule

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func mustParseCron(t *testing.T, spec string) CronSchedule {
	t.Helper()
	sched, err := ParseCron(spec)
	if err != nil {
		t.Fatalf("ParseCron(%q): %v", spec, err)
	}
	return sched
}

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestParseCron(t *testing.T) {
	t.Parallel()

	valid := []string{
		"* * * * *",
		"0 0 * * *",
		"30 8 * * MON-FRI",
		"*/15 * * * *",
		"0-30/10 9-17 1,15 JAN,JUN,DEC mon,wed,fri",
		"5/15 * * * *",
		"0 0 1-31/2 jan-dec/3 0-6",
		"0 0 * * 7",
		"0 0 * * 5-7",
		"0 0 * * 1-7",
		"0 0 * * mon-sun",
		"0 0 * * fri-sun",
		"0 0 * * sun-sat",
		"0 0 * * sun-sun",
		"  30\t8  * *  Mon-Fri  ",
		"@hourly",
		"@daily",
		"@weekly",
		"@monthly",
		"0 0 31 2 *",
	}
	for _, spec := range valid {
		t.Run("valid/"+spec, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseCron(spec); err != nil {
				t.Fatalf("ParseCron(%q) unexpected error: %v", spec, err)
			}
		})
	}

	invalid := []struct {
		name      string
		spec      string
		wantField string
	}{
		{name: "empty", spec: "", wantField: ""},
		{name: "whitespace", spec: "   \t  ", wantField: ""},
		{name: "too_few_fields", spec: "* * * *", wantField: ""},
		{name: "seconds_field", spec: "0 0 8 * * *", wantField: "seconds"},
		{name: "too_many_fields", spec: "0 0 8 * * * 2027", wantField: ""},
		{name: "unknown_descriptor_yearly", spec: "@yearly", wantField: "descriptor"},
		{name: "unknown_descriptor_reboot", spec: "@reboot", wantField: "descriptor"},
		{name: "unknown_descriptor_every", spec: "@every 5m", wantField: "descriptor"},
		{name: "descriptor_with_extra", spec: "@daily extra", wantField: ""},
		{name: "minute_out_of_range", spec: "60 * * * *", wantField: "minute"},
		{name: "minute_negative", spec: "-1 * * * *", wantField: "minute"},
		{name: "minute_zero_step", spec: "*/0 * * * *", wantField: "minute"},
		{name: "minute_empty_step", spec: "*/ * * * *", wantField: "minute"},
		{name: "minute_double_slash", spec: "*/2/3 * * * *", wantField: "minute"},
		{name: "minute_reversed_range", spec: "30-10 * * * *", wantField: "minute"},
		{name: "minute_empty_list_item", spec: "1,,2 * * * *", wantField: "minute"},
		{name: "minute_trailing_comma", spec: "1, * * * *", wantField: "minute"},
		{name: "minute_plus_sign", spec: "+5 * * * *", wantField: "minute"},
		{name: "hour_out_of_range", spec: "0 24 * * *", wantField: "hour"},
		{name: "hour_reversed_range", spec: "0 17-9 * * *", wantField: "hour"},
		{name: "dom_zero", spec: "0 0 0 * *", wantField: "day-of-month"},
		{name: "dom_out_of_range", spec: "0 0 32 * *", wantField: "day-of-month"},
		{name: "dom_L", spec: "0 0 L * *", wantField: "day-of-month"},
		{name: "dom_W", spec: "0 0 15W * *", wantField: "day-of-month"},
		{name: "dom_LW", spec: "0 0 LW * *", wantField: "day-of-month"},
		{name: "dom_question", spec: "0 0 ? * MON", wantField: "day-of-month"},
		{name: "dom_name_rejected", spec: "0 0 jan * *", wantField: "day-of-month"},
		{name: "month_zero", spec: "0 0 1 0 *", wantField: "month"},
		{name: "month_out_of_range", spec: "0 0 1 13 *", wantField: "month"},
		{name: "month_bad_name", spec: "0 0 1 foo *", wantField: "month"},
		{name: "month_full_name_rejected", spec: "0 0 1 january *", wantField: "month"},
		{name: "month_reversed_names", spec: "0 0 1 dec-jan *", wantField: "month"},
		{name: "dow_out_of_range", spec: "0 0 * * 8", wantField: "day-of-week"},
		{name: "dow_question", spec: "0 0 15 * ?", wantField: "day-of-week"},
		{name: "dow_L", spec: "0 0 * * 5L", wantField: "day-of-week"},
		{name: "dow_hash", spec: "0 0 * * MON#2", wantField: "day-of-week"},
		{name: "dow_bad_name", spec: "0 0 * * foo", wantField: "day-of-week"},
		{name: "dow_full_name_rejected", spec: "0 0 * * monday", wantField: "day-of-week"},
		{name: "dow_reversed_names", spec: "0 0 * * fri-mon", wantField: "day-of-week"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseCron(tc.spec)
			if err == nil {
				t.Fatalf("ParseCron(%q) succeeded, want error", tc.spec)
			}
			if tc.wantField != "" && !strings.Contains(strings.ToLower(err.Error()), tc.wantField) {
				t.Fatalf("ParseCron(%q) error %q does not name field %q", tc.spec, err.Error(), tc.wantField)
			}
		})
	}
}

func TestNext_Descriptors(t *testing.T) {
	t.Parallel()

	// 2026-12-07 is a Monday.
	base := time.Date(2026, time.December, 7, 8, 15, 30, 0, time.UTC)

	cases := []struct {
		spec  string
		after time.Time
		want  time.Time
	}{
		{
			spec:  "@hourly",
			after: base,
			want:  time.Date(2026, time.December, 7, 9, 0, 0, 0, time.UTC),
		},
		{
			spec:  "@hourly",
			after: time.Date(2026, time.December, 7, 9, 0, 0, 0, time.UTC),
			want:  time.Date(2026, time.December, 7, 10, 0, 0, 0, time.UTC),
		},
		{
			spec:  "@daily",
			after: base,
			want:  time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC),
		},
		{
			spec:  "@weekly",
			after: base,
			want:  time.Date(2026, time.December, 13, 0, 0, 0, 0, time.UTC),
		},
		{
			spec:  "@weekly",
			after: time.Date(2026, time.December, 6, 0, 0, 0, 0, time.UTC),
			want:  time.Date(2026, time.December, 13, 0, 0, 0, 0, time.UTC),
		},
		{
			spec:  "@monthly",
			after: base,
			want:  time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			spec:  "0 0 29 2 *",
			after: base,
			want:  time.Date(2028, time.February, 29, 0, 0, 0, 0, time.UTC),
		},
	}

	for _, tc := range cases {
		sched := mustParseCron(t, tc.spec)
		got := sched.Next(tc.after, time.UTC)
		if !got.Equal(tc.want) {
			t.Fatalf("spec %q Next(%s) = %s, want %s", tc.spec, tc.after, got, tc.want)
		}
		if got.Location() != time.UTC {
			t.Fatalf("spec %q Next location = %v, want UTC", tc.spec, got.Location())
		}
	}

	// Impossible calendar date yields zero time before year 3000.
	impossible := mustParseCron(t, "0 0 31 2 *")
	if got := impossible.Next(base, time.UTC); !got.IsZero() {
		t.Fatalf("impossible schedule Next = %s, want zero time", got)
	}

	// Zero-value schedule yields zero time rather than looping.
	var zero CronSchedule
	if got := zero.Next(base, time.UTC); !got.IsZero() {
		t.Fatalf("zero schedule Next = %s, want zero time", got)
	}
}

func TestNext_VixieDOMDOWOr(t *testing.T) {
	t.Parallel()

	// December 2026: 13=Sun, 14=Mon, 15=Tue, 21=Mon.
	start := time.Date(2026, time.December, 13, 9, 0, 0, 0, time.UTC)

	// Both DOM and DOW constrained -> Vixie OR (14th Mon, 15th Tue, 21st Mon).
	both, err := ParseCron("0 9 15 * MON")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	wantBoth := []time.Time{
		time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC),
		time.Date(2026, time.December, 15, 9, 0, 0, 0, time.UTC),
		time.Date(2026, time.December, 21, 9, 0, 0, 0, time.UTC),
	}
	cur := start
	for i, want := range wantBoth {
		got := both.Next(cur, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("both constrained slot %d = %s, want %s", i, got, want)
		}
		cur = got
	}

	// Only DOW constrained -> Mondays only (skips 15th).
	dowOnly, err := ParseCron("0 9 * * MON")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	got1 := dowOnly.Next(start, time.UTC)
	got2 := dowOnly.Next(got1, time.UTC)
	if !got1.Equal(time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC)) ||
		!got2.Equal(time.Date(2026, time.December, 21, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("dow only = [%s, %s], want Dec 14 and Dec 21", got1, got2)
	}

	// Only DOM constrained -> 15th only (skips 14th).
	domOnly, err := ParseCron("0 9 15 * *")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	gotDOM := domOnly.Next(start, time.UTC)
	if !gotDOM.Equal(time.Date(2026, time.December, 15, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("dom only = %s, want Dec 15", gotDOM)
	}
}

func TestNext_SpringForwardSkipped(t *testing.T) {
	t.Parallel()

	ny := mustLoadLocation(t, "America/New_York")

	// America/New_York springs forward on 2027-03-14: 01:59 EST (-05:00) -> 03:00 EDT (-04:00).
	// 01:00 EST is 06:00 UTC; 03:00 EDT is 07:00 UTC.
	beforeGap := time.Date(2027, time.March, 14, 6, 0, 0, 0, time.UTC)

	sched := mustParseCron(t, "0 2,3 * * *")
	first := sched.Next(beforeGap, ny)
	wantFirst := time.Date(2027, time.March, 14, 7, 0, 0, 0, time.UTC) // 03:00 EDT
	if !first.Equal(wantFirst) {
		t.Fatalf("0 2,3 * * * first = %s (%s), want %s (03:00 EDT)", first, first.In(ny), wantFirst)
	}
	second := sched.Next(first, ny)
	wantSecond := time.Date(2027, time.March, 15, 6, 0, 0, 0, time.UTC) // 02:00 EDT next day
	if !second.Equal(wantSecond) {
		t.Fatalf("0 2,3 * * * second = %s (%s), want %s (02:00 EDT next day)", second, second.In(ny), wantSecond)
	}

	// 02:30 on 2027-03-14 does not exist and is skipped completely rather than shifted.
	inGap := mustParseCron(t, "30 2 * * *")
	gotGap := inGap.Next(beforeGap, ny)
	wantGap := time.Date(2027, time.March, 15, 6, 30, 0, 0, time.UTC) // 02:30 EDT next day
	if !gotGap.Equal(wantGap) {
		t.Fatalf("30 2 * * * = %s (%s), want %s (next day 02:30 EDT)", gotGap, gotGap.In(ny), wantGap)
	}

	// 15-minute schedule skips the nonexistent hour cleanly and resumes at 03:00 EDT.
	quarter := mustParseCron(t, "*/15 * * * *")
	after0145 := time.Date(2027, time.March, 14, 6, 45, 0, 0, time.UTC) // 01:45 EST
	gotQuarter := quarter.Next(after0145, ny)
	if !gotQuarter.Equal(wantFirst) {
		t.Fatalf("*/15 after 01:45 EST = %s (%s), want %s (03:00 EDT)", gotQuarter, gotQuarter.In(ny), wantFirst)
	}
}

func TestNext_FallBackFiresOnce(t *testing.T) {
	t.Parallel()

	ny := mustLoadLocation(t, "America/New_York")

	// America/New_York falls back on 2027-11-07: 02:00 EDT (-04:00) -> 01:00 EST (-05:00).
	// Transition instant: 2027-11-07 06:00 UTC.
	// 00:45 EDT is 04:45 UTC; 01:00 EDT is 05:00 UTC; 02:00 EST is 07:00 UTC.
	quarter := mustParseCron(t, "*/15 * * * *")
	wantSlots := []time.Time{
		time.Date(2027, time.November, 7, 5, 0, 0, 0, time.UTC),  // 01:00 EDT
		time.Date(2027, time.November, 7, 5, 15, 0, 0, time.UTC), // 01:15 EDT
		time.Date(2027, time.November, 7, 5, 30, 0, 0, time.UTC), // 01:30 EDT
		time.Date(2027, time.November, 7, 5, 45, 0, 0, time.UTC), // 01:45 EDT
		time.Date(2027, time.November, 7, 7, 0, 0, 0, time.UTC),  // 02:00 EST
	}
	cur := time.Date(2027, time.November, 7, 4, 45, 0, 0, time.UTC) // 00:45 EDT
	for i, want := range wantSlots {
		got := quarter.Next(cur, ny)
		if !got.Equal(want) {
			t.Fatalf("*/15 fall-back slot %d = %s (%s), want %s (%s)", i, got, got.In(ny), want, want.In(ny))
		}
		cur = got
	}

	// Starting during the second pass of the repeated hour (01:10 EST = 06:10 UTC)
	// must advance past the repeated hour to 02:00 EST, never backwards or repeating.
	secondPass := time.Date(2027, time.November, 7, 6, 10, 0, 0, time.UTC)
	gotAfterSecondPass := quarter.Next(secondPass, ny)
	want0200EST := time.Date(2027, time.November, 7, 7, 0, 0, 0, time.UTC)
	if !gotAfterSecondPass.Equal(want0200EST) {
		t.Fatalf("*/15 from 01:10 EST = %s (%s), want %s (02:00 EST)", gotAfterSecondPass, gotAfterSecondPass.In(ny), want0200EST)
	}

	// Single daily slot inside the repeated hour fires once at the earlier offset (01:00 EDT).
	oneAM := mustParseCron(t, "0 1 * * *")
	beforeMidnightEnd := time.Date(2027, time.November, 7, 4, 0, 0, 0, time.UTC) // 00:00 EDT
	first := oneAM.Next(beforeMidnightEnd, ny)
	wantFirst := time.Date(2027, time.November, 7, 5, 0, 0, 0, time.UTC) // 01:00 EDT
	if !first.Equal(wantFirst) {
		t.Fatalf("0 1 * * * first = %s (%s), want %s (01:00 EDT)", first, first.In(ny), wantFirst)
	}
	second := oneAM.Next(first, ny)
	wantSecond := time.Date(2027, time.November, 8, 6, 0, 0, 0, time.UTC) // 01:00 EST next day
	if !second.Equal(wantSecond) {
		t.Fatalf("0 1 * * * second = %s (%s), want %s (next day 01:00 EST)", second, second.In(ny), wantSecond)
	}
}

func TestNext_LordHowe30Minute(t *testing.T) {
	t.Parallel()

	lh := mustLoadLocation(t, "Australia/Lord_Howe")

	// Spring forward: 2027-10-03 02:00 +10:30 -> 02:30 +11:00 (transition at 2027-10-02 15:30 UTC).
	beforeSpring := time.Date(2027, time.October, 2, 14, 30, 0, 0, time.UTC) // 2027-10-03 01:00 +10:30
	springSched := mustParseCron(t, "0,30 2 * * *")
	gotSpring := springSched.Next(beforeSpring, lh)
	wantSpring := time.Date(2027, time.October, 2, 15, 30, 0, 0, time.UTC) // 2027-10-03 02:30 +11:00
	if !gotSpring.Equal(wantSpring) {
		t.Fatalf("Lord Howe spring 0,30 2 = %s (%s), want %s (02:30 +11:00)", gotSpring, gotSpring.In(lh), wantSpring)
	}

	inHalfHourGap := mustParseCron(t, "15 2 * * *")
	gotGap := inHalfHourGap.Next(beforeSpring, lh)
	wantGap := time.Date(2027, time.October, 3, 15, 15, 0, 0, time.UTC) // 2027-10-04 02:15 +11:00
	if !gotGap.Equal(wantGap) {
		t.Fatalf("Lord Howe spring 15 2 = %s (%s), want %s (next day 02:15 +11:00)", gotGap, gotGap.In(lh), wantGap)
	}

	// Fall back: 2027-04-04 02:00 +11:00 -> 01:30 +10:30 (transition at 2027-04-03 15:00 UTC).
	// Positive offset zone: earlier offset for 01:30..01:59 is +11:00 (14:30..14:59 UTC),
	// later offset is +10:30 (15:00..15:29 UTC).
	quarter := mustParseCron(t, "*/15 * * * *")
	wantFallSlots := []time.Time{
		time.Date(2027, time.April, 3, 14, 30, 0, 0, time.UTC), // 01:30 +11:00 (earlier)
		time.Date(2027, time.April, 3, 14, 45, 0, 0, time.UTC), // 01:45 +11:00 (earlier)
		time.Date(2027, time.April, 3, 15, 30, 0, 0, time.UTC), // 02:00 +10:30
	}
	cur := time.Date(2027, time.April, 3, 14, 15, 0, 0, time.UTC) // 01:15 +11:00
	for i, want := range wantFallSlots {
		got := quarter.Next(cur, lh)
		if !got.Equal(want) {
			t.Fatalf("Lord Howe fall */15 slot %d = %s (%s), want %s (%s)", i, got, got.In(lh), want, want.In(lh))
		}
		cur = got
	}

	// Single slot at 01:30 resolves to the earlier offset (+11:00 = 14:30 UTC) and fires once.
	halfPastOne := mustParseCron(t, "30 1 * * *")
	beforeFall := time.Date(2027, time.April, 3, 13, 0, 0, 0, time.UTC) // 00:00 +11:00
	first := halfPastOne.Next(beforeFall, lh)
	wantFirst := time.Date(2027, time.April, 3, 14, 30, 0, 0, time.UTC) // 01:30 +11:00
	if !first.Equal(wantFirst) {
		t.Fatalf("Lord Howe fall 30 1 first = %s (%s), want %s (01:30 +11:00)", first, first.In(lh), wantFirst)
	}
	second := halfPastOne.Next(first, lh)
	wantSecond := time.Date(2027, time.April, 4, 15, 0, 0, 0, time.UTC) // 2027-04-05 01:30 +10:30
	if !second.Equal(wantSecond) {
		t.Fatalf("Lord Howe fall 30 1 second = %s (%s), want %s (next day 01:30 +10:30)", second, second.In(lh), wantSecond)
	}

	// Starting during the second pass (01:35 +10:30 = 15:05 UTC) advances to 02:00 +10:30.
	secondPass := time.Date(2027, time.April, 3, 15, 5, 0, 0, time.UTC)
	gotSecondPass := quarter.Next(secondPass, lh)
	want0200 := time.Date(2027, time.April, 3, 15, 30, 0, 0, time.UTC)
	if !gotSecondPass.Equal(want0200) {
		t.Fatalf("Lord Howe fall */15 from 01:35 +10:30 = %s (%s), want %s", gotSecondPass, gotSecondPass.In(lh), want0200)
	}
}

func TestLatestSlotWindow(t *testing.T) {
	t.Parallel()

	daily := mustParseCron(t, "0 8 * * *")
	anchor := time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC)
	if got := daily.LatestSlot(anchor, anchor, time.UTC); !got.IsZero() {
		t.Fatalf("equal bounds = %s, want zero", got)
	}
	if got := daily.LatestSlot(anchor, anchor.Add(-time.Minute), time.UTC); !got.IsZero() {
		t.Fatalf("reversed bounds = %s, want zero", got)
	}
	if got := daily.LatestSlot(anchor, anchor.Add(23*time.Hour), time.UTC); !got.IsZero() {
		t.Fatalf("no match in window = %s, want zero", got)
	}

	// Half-open (after, until]: a match at after is excluded; a match at until is included.
	nextDay := anchor.Add(24 * time.Hour)
	if got := daily.LatestSlot(anchor, nextDay, time.UTC); !got.Equal(nextDay) {
		t.Fatalf("(after, until] = %s, want %s", got, nextDay)
	}

	// Several missed daily slots resolve to the latest match.
	after := time.Date(2026, time.December, 1, 9, 0, 0, 0, time.UTC)
	until := time.Date(2026, time.December, 4, 9, 0, 0, 0, time.UTC)
	wantLatest := time.Date(2026, time.December, 4, 8, 0, 0, 0, time.UTC)
	if got := daily.LatestSlot(after, until, time.UTC); !got.Equal(wantLatest) {
		t.Fatalf("three missed daily slots = %s, want %s", got, wantLatest)
	}
}

func TestLatestSlotBoundedOnLargeClockGap(t *testing.T) {
	t.Parallel()

	everyMin := mustParseCron(t, "* * * * *")

	// 10-year jump on * * * * * (~5.26M minutes) must resolve exactly without walking them.
	after := time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 7, 15, 42, 37, 0, time.UTC)
	wantLatest := time.Date(2026, 12, 7, 15, 42, 0, 0, time.UTC)
	start := time.Now()
	got := everyMin.LatestSlot(after, until, time.UTC)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("10-year LatestSlot took %v, want bounded (<200ms)", elapsed)
	}
	if !got.Equal(wantLatest) {
		t.Fatalf("10-year LatestSlot = %s, want %s", got, wantLatest)
	}

	leapDay := mustParseCron(t, "0 0 29 2 *")
	wantLeap := time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC)
	got = leapDay.LatestSlot(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), time.UTC)
	if !got.Equal(wantLeap) {
		t.Fatalf("leap-day 56-year LatestSlot = %s, want %s", got, wantLeap)
	}

	ny := mustLoadLocation(t, "America/New_York")
	biz := mustParseCron(t, "*/5 9-17 * * 1-5")
	// Saturday afternoon: latest match was Friday 17:55 EST = 22:55 UTC.
	satUntil := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	wantBiz := time.Date(2026, 12, 4, 22, 55, 0, 0, time.UTC)
	got = biz.LatestSlot(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), satUntil, ny)
	if !got.Equal(wantBiz) {
		t.Fatalf("NY business hours 56-year LatestSlot = %s, want %s", got, wantBiz)
	}

	// Recent window still returns the exact latest match.
	got = everyMin.LatestSlot(time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC), time.Date(2026, 12, 7, 15, 5, 30, 0, time.UTC), time.UTC)
	wantRecent := time.Date(2026, 12, 7, 15, 5, 0, 0, time.UTC)
	if !got.Equal(wantRecent) {
		t.Fatalf("recent LatestSlot = %s, want %s", got, wantRecent)
	}

	// December-only cron woken in February collapses the whole gap to the latest December slot.
	decOnly := mustParseCron(t, "*/5 9-17 * 12 MON-FRI")
	decAfter := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	febUntil := time.Date(2027, 2, 5, 12, 0, 0, 0, time.UTC)
	wantDecLast := time.Date(2026, 12, 31, 17, 55, 0, 0, time.UTC)
	if got := decOnly.LatestSlot(decAfter, febUntil, time.UTC); !got.Equal(wantDecLast) {
		t.Fatalf("December-only February wake LatestSlot = %s, want %s", got, wantDecLast)
	}

	// Fall-back fold: at 01:15 EST (06:15 UTC), 01:30 EDT (05:30 UTC) already elapsed.
	foldCron := mustParseCron(t, "30 1 * * *")
	foldAfter := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)  // 00:00 EDT
	foldUntil := time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC) // 01:15 EST (second pass)
	wantFold := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)  // 01:30 EDT (first pass)
	if got := foldCron.LatestSlot(foldAfter, foldUntil, ny); !got.Equal(wantFold) {
		t.Fatalf("DST fall-back LatestSlot = %s, want %s", got, wantFold)
	}
}

func TestNext_SteppedDayWildcardSemantics(t *testing.T) {
	t.Parallel()
	// 2026-06-01 is Monday, 2026-06-02 is Tuesday, 2026-06-08 is Monday, 2026-06-15 is Monday.
	start := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

	// */1 in DOM is a wildcard: matches ONLY Mondays (AND), not Tuesday June 2.
	step1DOM, err := ParseCron("0 9 */1 * MON")
	if err != nil {
		t.Fatalf("ParseCron */1 DOM: %v", err)
	}
	if got, want := step1DOM.Next(start, time.UTC), time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("0 9 */1 * MON Next = %s, want Monday %s", got, want)
	}

	// */2 in DOM is a stepped wildcard: matches ONLY odd-numbered Mondays (June 15, skipping even Monday June 8).
	step2DOM, err := ParseCron("0 9 */2 * MON")
	if err != nil {
		t.Fatalf("ParseCron */2 DOM: %v", err)
	}
	if got, want := step2DOM.Next(start, time.UTC), time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("0 9 */2 * MON Next = %s, want odd Monday %s", got, want)
	}

	// */1 in DOW is a wildcard: matches ONLY the 15th (AND), not June 2.
	step1DOW, err := ParseCron("0 9 15 * */1")
	if err != nil {
		t.Fatalf("ParseCron */1 DOW: %v", err)
	}
	if got, want := step1DOW.Next(start, time.UTC), time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("0 9 15 * */1 Next = %s, want %s", got, want)
	}

	// Two explicitly restricted day fields continue to match with OR (June 8 Monday before June 15).
	explicitBoth, err := ParseCron("0 9 15 * MON")
	if err != nil {
		t.Fatalf("ParseCron explicit OR: %v", err)
	}
	if got, want := explicitBoth.Next(start, time.UTC), time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("0 9 15 * MON Next = %s, want %s", got, want)
	}
}

func TestNext_DayFieldMatching(t *testing.T) {
	t.Parallel()
	dec13 := time.Date(2026, time.December, 13, 9, 0, 0, 0, time.UTC)
	jun1 := time.Date(2026, time.June, 1, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		spec  string
		start time.Time
		want  []time.Time
	}{
		{
			name:  "both day fields constrained match on either",
			spec:  "0 9 15 * MON",
			start: dec13,
			want: []time.Time{
				time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC),
				time.Date(2026, time.December, 15, 9, 0, 0, 0, time.UTC),
				time.Date(2026, time.December, 21, 9, 0, 0, 0, time.UTC),
			},
		},
		{
			name:  "only day of week constrained matches Mondays",
			spec:  "0 9 * * MON",
			start: dec13,
			want: []time.Time{
				time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC),
				time.Date(2026, time.December, 21, 9, 0, 0, 0, time.UTC),
			},
		},
		{
			name:  "only day of month constrained matches the fifteenth",
			spec:  "0 9 15 * *",
			start: dec13,
			want:  []time.Time{time.Date(2026, time.December, 15, 9, 0, 0, 0, time.UTC)},
		},
		{
			name:  "step one day of month matches only Mondays",
			spec:  "0 9 */1 * MON",
			start: jun1,
			want:  []time.Time{time.Date(2026, time.June, 8, 9, 0, 0, 0, time.UTC)},
		},
		{
			name:  "step two day of month matches only odd numbered Mondays",
			spec:  "0 9 */2 * MON",
			start: jun1,
			want:  []time.Time{time.Date(2026, time.June, 15, 9, 0, 0, 0, time.UTC)},
		},
		{
			name:  "step one day of week matches only the fifteenth",
			spec:  "0 9 15 * */1",
			start: jun1,
			want:  []time.Time{time.Date(2026, time.June, 15, 9, 0, 0, 0, time.UTC)},
		},
		{
			name:  "two restricted day fields match on either",
			spec:  "0 9 15 * MON",
			start: jun1,
			want:  []time.Time{time.Date(2026, time.June, 8, 9, 0, 0, 0, time.UTC)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sched := mustParseCron(t, test.spec)
			cur := test.start
			for i, want := range test.want {
				got := sched.Next(cur, time.UTC)
				if !got.Equal(want) {
					t.Fatalf("slot %d = %s, want %s", i, got, want)
				}
				cur = got
			}
		})
	}
}

func TestLatestSlotPastMaxCronYearTerminatesWithoutOverflow(t *testing.T) {
	t.Parallel()

	everyMin := mustParseCron(t, "* * * * *")
	runBounded := func(t *testing.T, loc *time.Location, after, until time.Time) time.Time {
		t.Helper()
		ch := make(chan time.Time, 1)
		go func() { ch <- everyMin.LatestSlot(after, until, loc) }()
		select {
		case got := <-ch:
			return got
		case <-time.After(2 * time.Second):
			t.Fatalf("LatestSlot(%s, %s, %s) hung (>2s)", after, until, loc)
			return time.Time{}
		}
	}

	until := time.Date(3300, 1, 1, 0, 0, 0, 0, time.UTC)
	wantUTC := time.Date(2999, 12, 31, 23, 59, 0, 0, time.UTC)
	if got := runBounded(t, time.UTC, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), until); !got.Equal(wantUTC) {
		t.Fatalf("UTC year-3300 LatestSlot = %s, want %s", got, wantUTC)
	}

	ny := mustLoadLocation(t, "America/New_York")
	got := runBounded(t, ny, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), until)
	if got.IsZero() || got.After(time.Date(3000, time.January, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("NY year-3300 LatestSlot = %s, want a clamped non-zero match", got)
	}
}
