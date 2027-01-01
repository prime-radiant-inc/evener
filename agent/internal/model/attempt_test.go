package model

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/llm"
)

// TestAttemptObserver_ContentWindow pins the content-event span to first to
// last content event on the content clock, and proves content events still
// count when the clock reads zero time.
func TestAttemptObserver_ContentWindow(t *testing.T) {
	t.Parallel()
	base := time.Unix(100, 0)
	cases := []struct {
		name       string
		events     []time.Time
		wantPhase  llm.AttemptPhase
		wantWindow time.Duration
	}{
		{
			name:       "NoContent",
			wantPhase:  llm.PhaseFastReject,
			wantWindow: 0,
		},
		{
			name:       "ZeroTimeEventCounts",
			events:     []time.Time{{}},
			wantPhase:  llm.PhaseConsume,
			wantWindow: 0,
		},
		{
			name:       "SpanFirstToLast",
			events:     []time.Time{base, base.Add(40 * time.Millisecond), base.Add(70 * time.Millisecond)},
			wantPhase:  llm.PhaseConsume,
			wantWindow: 70 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var attempt AttemptObserver
				for _, at := range tc.events {
					attempt.NoteContent(at)
				}
				obs := attempt.Observe(nil, errors.New("boom"), time.Now())

				if obs.Phase != tc.wantPhase {
					t.Fatalf("Phase = %v, want %v", obs.Phase, tc.wantPhase)
				}
				if obs.ContentWindow != tc.wantWindow {
					t.Fatalf("ContentWindow = %v, want %v", obs.ContentWindow, tc.wantWindow)
				}
			})
		})
	}
}

// TestAttemptObserver_SuccessObservation pins the accumulator's partial
// snapshot and salvageable bytes (text plus tool arguments, never reasoning)
// on a successful attempt, where phase stays unclassified.
func TestAttemptObserver_SuccessObservation(t *testing.T) {
	t.Parallel()
	const text = "hello"
	const args = `{"path":"/tmp/x"}`
	partial := responseWith(
		thinkingPart("reasoning is not salvaged"),
		textPart(text),
		toolCallPart("read_file", args),
	)
	var attempt AttemptObserver
	attempt.NoteContent(time.Unix(10, 0))
	attempt.NoteContent(time.Unix(12, 0))

	obs := attempt.Observe(partial, nil, time.Now())

	if obs.Partial != partial {
		t.Fatalf("Partial = %p, want the accumulator snapshot %p", obs.Partial, partial)
	}
	if want := len(text) + len(args); obs.SalvagedBytes != want {
		t.Fatalf("SalvagedBytes = %d, want %d (text plus tool args, no reasoning)", obs.SalvagedBytes, want)
	}
	if obs.ContentWindow != 2*time.Second {
		t.Fatalf("ContentWindow = %v, want 2s", obs.ContentWindow)
	}
	if obs.Phase != llm.PhaseOpen {
		t.Fatalf("success Phase = %v, want the zero/unclassified phase", obs.Phase)
	}
}
