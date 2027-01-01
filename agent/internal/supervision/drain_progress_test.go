package supervision

import "testing"

func TestDrainProgressIdleBackoffCadence(t *testing.T) {
	t.Parallel()
	progress := NewDrainProgress(2, 2, 5, 3)
	wantSkip := []bool{false, false, false, true, false, true, false, true, true, false}
	for pass, want := range wantSkip {
		woke := progress.ObserveWake(false)
		if woke {
			t.Fatalf("pass %d woke without an edge", pass)
		}
		if got := progress.SkipKick(woke); got != want {
			t.Fatalf("pass %d skipKick = %v, want %v", pass, got, want)
		}
		progress.ObserveOutstanding(true)
	}
}

func TestDrainProgressWakeCarriesAcrossParkOnce(t *testing.T) {
	t.Parallel()
	progress := NewDrainProgress(2, 4, 100, 20)
	progress.ObserveOutstanding(true)
	progress.ObserveOutstanding(true)
	if !progress.SkipKick(false) {
		t.Fatal("quiet passes did not reach the throttled cadence")
	}
	if progress.SkipKick(true) {
		t.Fatal("a woken pass must kick at full rate")
	}

	progress.WaitReturned(true)
	if !progress.ObserveWake(false) {
		t.Fatal("the wake carried across the park was not observed")
	}
	if progress.ObserveWake(false) {
		t.Fatal("the carried wake was observed twice")
	}

	progress.WaitReturned(true)
	if !progress.ObserveWake(true) {
		t.Fatal("a channel wake must report the pass woke")
	}
	if progress.ObserveWake(false) {
		t.Fatal("a channel wake must clear the carried wake")
	}

	progress.WaitReturned(true)
	progress.WaitReturned(false)
	if progress.ObserveWake(false) {
		t.Fatal("a non-waking wait must clear the carried wake")
	}

	progress.WaitReturned(true)
	woke := progress.ObserveWake(false)
	if !woke {
		t.Fatal("expected the carried wake to report this pass woke")
	}
	if progress.SkipKick(woke) {
		t.Fatal("a woken pass must kick at full rate")
	}
	progress.ObserveOutstanding(true)
	if progress.SkipKick(false) {
		t.Fatal("a wake must reset the full-rate quiet prefix")
	}
}

func TestDrainProgressOutstandingTransitions(t *testing.T) {
	t.Parallel()
	progress := NewDrainProgress(2, 4, 100, 20)
	progress.ObserveOutstanding(true)
	progress.ObserveOutstanding(true)
	if !progress.SkipKick(false) {
		t.Fatal("repeated outstanding passes did not extend the quiet streak")
	}

	progress.ObserveOutstanding(false)
	progress.ObserveOutstanding(true)
	if progress.SkipKick(false) {
		t.Fatal("outstanding work after a quiet gap must reset the quiet streak")
	}
	progress.ObserveOutstanding(true)
	if !progress.SkipKick(false) {
		t.Fatal("repeated outstanding passes after the gap did not throttle")
	}

	progress.NoteWork()
	if progress.SkipKick(false) {
		t.Fatal("recorded work must reset the quiet streak")
	}
	progress.ObserveOutstanding(true)
	progress.ObserveOutstanding(true)
	if !progress.SkipKick(false) {
		t.Fatal("outstanding passes after recorded work did not throttle")
	}
	progress.TurnRan()
	if progress.SkipKick(false) {
		t.Fatal("a turn must reset the quiet streak")
	}
}
