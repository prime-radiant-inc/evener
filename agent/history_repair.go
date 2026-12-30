package agent

import (
	"context"
	"fmt"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
)

// repairOrphanedToolResults captures, repairs, and publishes s.history under
// ONE critical section: a turn appended concurrently is either inside the
// captured history (and so preserved by the repair) or lands after the
// publish, and a fold publishing concurrently either wins before the capture
// (so the repair operates on its result) or conflicts on the revision this
// bump moves (a snapshot/repair/replace split across two lock acquisitions
// would drop concurrent appends and clobber concurrent publishes). ctx
// scopes only the post-repair watch-send retry; boundary callers with no
// turn context pass context.Background().
func (s *Session) repairOrphanedToolResults(ctx context.Context, reason string) int {
	if hook := s.cfg.testOnly.beforeHistoryRepairPublish; hook != nil {
		hook()
	}
	s.mu.Lock()
	repaired, repairs, insertedAt := conversation.RepairOrphanedToolResults(s.history)
	if repairs > 0 {
		s.history = repaired
		// A synthetic turn spliced at or before the N4 boundary shifts every
		// in-flight turn right by one, so the boundary moves with them —
		// atomically with the mutation, in this same locked section. The
		// image-ownership baseline moves by the same rule. "At or before" is
		// deliberate: a synthetic landing exactly at the boundary completes
		// the pre-boundary call it repairs (a call at or after the boundary
		// always yields a synthetic strictly past it), so the boundary must
		// still move past the insertion. insertedAt ascends in post-repair
		// coordinates, matching this incremental comparison.
		s.turnBoundaries.Grow(insertedAt, true)
		// Repair splices a synthetic turn wherever the orphaned tool call
		// was, not just at the end — a fold snapshotted before this must not
		// be able to publish over it.
		s.bumpHistoryRevisionLocked()
	}
	s.mu.Unlock()

	if repairs > 0 {
		msg := fmt.Sprintf("Recovered %d interrupted tool call(s)", repairs)
		if reason != "" {
			msg += ": " + reason
		}
		s.emit(events.WarningData{Message: msg})
		s.maybeAutoSave()
		s.retryPendingCallerWatchSendsAfterRepair(ctx)
	}
	return repairs
}

func (s *Session) retryPendingCallerWatchSendsAfterRepair(ctx context.Context) {
	if err := s.drainPendingWatchSends(ctx); err != nil {
		s.emit(events.WarningData{Message: "watch send retry after history repair failed: " + err.Error()})
	}
}
