package supervision

import "testing"

func TestDrainProgressIdleBackoffCadence(t *testing.T) {
	t.Parallel()
	// Production schedule: full rate for quiet passes 0..15, every 4th pass
	// from 16, and every 20th from 48.
	cases := []struct {
		quiet    int
		wantSkip bool
	}{
		{0, false},
		{15, false},
		{16, false},
		{17, true},
		{19, true},
		{20, false},
		{44, false},
		{45, true},
		{47, true},
		{48, true},
		{59, true},
		{60, false},
		{61, true},
		{79, true},
		{80, false},
		{81, true},
	}
	for _, tc := range cases {
		var progress DrainProgress
		for range tc.quiet {
			progress.ObserveOutstanding(true)
		}
		if got := progress.SkipKick(); got != tc.wantSkip {
			t.Fatalf("quiet pass %d: SkipKick = %v, want %v", tc.quiet, got, tc.wantSkip)
		}
	}
}

func TestDrainProgressWakeCarriesAcrossParkOnce(t *testing.T) {
	t.Parallel()
	var progress DrainProgress
	for range 17 {
		progress.ObserveOutstanding(true)
	}
	if !progress.SkipKick() {
		t.Fatal("quiet pass 17 did not reach the throttled cadence")
	}
	progress.WaitReturned(true)
	progress.ObserveWake(false)
	if progress.SkipKick() {
		t.Fatal("a woken pass must kick at full rate")
	}
	progress.ObserveOutstanding(true)
	if progress.SkipKick() {
		t.Fatal("a wake must reset the full-rate quiet prefix")
	}
}

func TestDrainProgressOutstandingTransitions(t *testing.T) {
	t.Parallel()
	var progress DrainProgress
	for range 17 {
		progress.ObserveOutstanding(true)
	}
	if !progress.SkipKick() {
		t.Fatal("repeated outstanding passes did not extend the quiet streak")
	}

	progress.ObserveOutstanding(false)
	progress.ObserveOutstanding(true)
	if progress.SkipKick() {
		t.Fatal("outstanding work after a quiet gap must reset the quiet streak")
	}
	for range 16 {
		progress.ObserveOutstanding(true)
	}
	if !progress.SkipKick() {
		t.Fatal("repeated outstanding passes after the gap did not throttle")
	}

	progress.NoteWork()
	if progress.SkipKick() {
		t.Fatal("recorded work must reset the quiet streak")
	}
	for range 17 {
		progress.ObserveOutstanding(true)
	}
	if !progress.SkipKick() {
		t.Fatal("outstanding passes after recorded work did not throttle")
	}
	progress.TurnRan()
	if progress.SkipKick() {
		t.Fatal("a turn must reset the quiet streak")
	}
}
