package children

import (
	"testing"
	"time"
)

func TestDelegateAbandonedByDrainExplicitStopStillWorksWithoutDrainReference(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	const timeout = time.Minute
	var drain Drain
	stopped := DrainRow{DelegateID: "d", Generation: 1, RunOpen: true, StopPending: true, StopAt: base}
	for _, step := range []struct {
		elapsed time.Duration
		want    GraceResult
	}{
		{timeout - time.Nanosecond, GraceWalkChild},
		{timeout, GracePending},
		{2 * timeout, GracePending},
		{2*timeout + time.Nanosecond, GraceAbandoned},
	} {
		if got := drain.AdvanceGrace("child", stopped, base.Add(step.elapsed), time.Time{}, timeout, false); got != step.want {
			t.Fatalf("grace %v after stop = %v, want %v", step.elapsed, got, step.want)
		}
	}
	unstopped := DrainRow{DelegateID: "other", Generation: 1, RunOpen: true, ActivityAt: base}
	if got := drain.AdvanceGrace("other-child", unstopped, base.Add(10*timeout), time.Time{}, timeout, true); got != GraceWalkChild {
		t.Fatalf("unstopped delegate without a terminal drain reference: grace = %v", got)
	}
}
