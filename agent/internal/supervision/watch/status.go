package watch

import "time"

// Cadence describes one of the independent trigger sources on a live watch.
type Cadence struct {
	Kind              string
	Seconds           float64
	DerivedNextFireAt string
	Every             int
	Filter            string
}

// Cadences emits rows in condition-summary order directly into the public
// status projection. A timer uses the progress ticker, but has only one row.
func (s *Snapshot) Cadences(yield func(Cadence) bool) {
	if s.OutputMatch != "" && !yield(Cadence{Kind: "output"}) {
		return
	}
	var clock Cadence
	switch {
	case s.Timer:
		clock.Kind = "every"
		if s.OneShot {
			clock.Kind = "after"
		}
		clock.Seconds = float64(s.TimerSeconds)
		clock.DerivedNextFireAt = s.nextFire(time.Duration(s.TimerSeconds) * time.Second)
	case s.ProgressIntervalMS > 0:
		clock.Kind = "progress"
		clock.Seconds = float64(s.ProgressIntervalMS) / 1000
		clock.DerivedNextFireAt = s.nextFire(time.Duration(s.ProgressIntervalMS) * time.Millisecond)
	}
	if clock.Kind != "" && !yield(clock) {
		return
	}
	if s.WildcardEvents || len(s.Events) > 0 {
		events := Cadence{Kind: "events"}
		if !s.WildcardEvents {
			events.Every = s.TriggerEvery
			events.Filter = EventFilterSummary(s.EventFilter)
		}
		yield(events)
	}
}

// Active and the derived next fire must agree even while teardown is pending.
func (s *Snapshot) Active() bool {
	return !s.Clock.OneShotSpent(s.OneShot, s.Accounting.HasDeliveryTime())
}

func (s *Snapshot) nextFire(interval time.Duration) string {
	next, ok := s.Clock.NextFire(s.CreatedAt, interval, s.OneShot, s.Accounting.HasDeliveryTime())
	if !ok {
		return ""
	}
	return next.Format(time.RFC3339Nano)
}
