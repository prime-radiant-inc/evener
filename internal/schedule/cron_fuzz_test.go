package schedule

import (
	"testing"
	"time"
)

// FuzzParseCron exercises cron expression parsing and occurrence enumeration
// against arbitrary strings, checking parser determinism and Next/LatestSlot
// ordering invariants on every accepted schedule.
func FuzzParseCron(f *testing.F) {
	for _, seed := range []string{
		"* * * * *",
		"30 8 * * MON-FRI",
		"*/15 0-23 1,15 JAN-DEC 0-7",
		"0 0 29 2 *",
		"@hourly",
		"@daily",
		"@weekly",
		"@monthly",
		"",
		"* * * *",
		"60 * * * *",
		"0 0 31 2 *",
		"*/0 * * * *",
		"@reboot",
	} {
		f.Add(seed)
	}
	anchor := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, expr string) {
		sched, err := ParseCron(expr)
		if err != nil {
			return
		}
		again, err := ParseCron(expr)
		if err != nil {
			t.Fatalf("ParseCron(%q) succeeded once then failed: %v", expr, err)
		}
		next := sched.Next(anchor, time.UTC)
		if !next.Equal(again.Next(anchor, time.UTC)) {
			t.Fatalf("ParseCron(%q).Next is non-deterministic", expr)
		}
		if next.IsZero() {
			return
		}
		if !next.After(anchor) {
			t.Fatalf("Next(%q, %v) = %v, want strictly after anchor", expr, anchor, next)
		}
		if next.Second() != 0 || next.Nanosecond() != 0 {
			t.Fatalf("Next(%q) = %v, want minute-aligned", expr, next)
		}
		latest := sched.LatestSlot(anchor, next, time.UTC)
		if !latest.Equal(next) {
			t.Fatalf("LatestSlot(%q, %v, %v) = %v, want %v", expr, anchor, next, latest, next)
		}
	})
}
