package replay

// Boundaries pairs the two history boundaries that track the in-flight
// turn: InFlight opens its N4 replay-provenance region, and Image marks the
// end of the user images it owns for an image-blind target (#7719). Capture
// and history adjustments move both together; only a quota-wait model switch
// moves InFlight alone (see applyModelSwitchPickedDuringWait). Callers mutate
// the session's pair under its lock. Fold-context callbacks carry the same pair as
// contextmgr.TurnBoundaries.
type Boundaries struct {
	InFlight int
	Image    int
}

// Capture sets both boundaries one past the opening user turn at historyLen.
func (b *Boundaries) Capture(historyLen int) {
	b.InFlight = historyLen
	b.Image = historyLen
}

// ShiftForDrops moves each boundary left by the number of dropped rows
// strictly before it, clamped at 0.
func (b *Boundaries) ShiftForDrops(droppedAt []int) {
	b.InFlight = ShiftBoundaryForDrops(b.InFlight, droppedAt)
	b.Image = ShiftBoundaryForDrops(b.Image, droppedAt)
}

// Grow moves each boundary past inserted rows in insertion order. An
// insertion strictly before a boundary shifts it; atOrBefore also shifts a
// boundary an insertion lands exactly on: repair splices a synthetic result
// that completes the pre-boundary call at that index, while restored attention
// rows only precede the turn they were inserted ahead of.
func (b *Boundaries) Grow(insertedAt []int, atOrBefore bool) {
	for _, at := range insertedAt {
		if at < b.InFlight || (atOrBefore && at == b.InFlight) {
			b.InFlight++
		}
		if at < b.Image || (atOrBefore && at == b.Image) {
			b.Image++
		}
	}
}

// Shrink adjusts both Boundaries down for a fold. preLen/postLen are the
// caller's own turn counts immediately before/after the fold call
// (ManageContext or ForceCompact); injected is that same call's per-boundary
// correction for turns appended mid-fold after the fold's layers
// (runPreCompactHook's pinned-note handoff, PreCompact plugin hook,
// goal-objective steering, plus any ooda marker removal shifts relative to
// each boundary).
//
// A plain preLen-postLen delta nets the fold's real removal against those
// appends and under-shrinks the Boundaries by exactly the injected count: the
// injected turns land strictly after whatever the fold preserved, so they
// never change where an earlier turn ends up, but they do inflate postLen.
// Adding injected back (preLen - postLen + injected) recovers the count the
// fold actually removed regardless of which compaction layers ran or how they
// interacted with the injected turns — issue #634 Finding 1.
//
// The two injected counts are separate because Image can stay at the opening
// user turn while a quota-wait model switch moves InFlight to the end of
// history (#7719). An ooda marker removed between them shifts InFlight but not
// Image; sharing the in-flight count would decrement Image past the opening
// prompt and let an older historical Image survive to an image-blind target.
// Clamped at 0. Shared by prepareModelRequestWithError's mid-turn
// ManageContext shrink and every ForceCompact caller that keeps the boundary
// consistent (handleModelError's content-filter retry,
// applyPendingForceCompact's compact_context tool) — they all fold history
// through the same compactionEmitFunc/runPreCompactHook mechanism and so
// share this correction.
func (b *Boundaries) Shrink(preLen, postLen int, injected Boundaries) {
	if shrink := preLen - postLen + injected.InFlight; shrink > 0 {
		b.InFlight = max(0, b.InFlight-shrink)
	}
	if shrink := preLen - postLen + injected.Image; shrink > 0 {
		b.Image = max(0, b.Image-shrink)
	}
}

// ShiftBoundaryForDrops moves a boundary that indexes a projection down by the
// number of dropped rows strictly before it, clamped at 0. Each drop shifts
// every later turn one position left, so the boundary moves with each drop that
// precedes it.
func ShiftBoundaryForDrops(boundary int, droppedAt []int) int {
	shifted := boundary
	for _, at := range droppedAt {
		if at < boundary {
			shifted--
		}
	}
	if shifted < 0 {
		shifted = 0
	}
	return shifted
}

// RebaseAfterFilteredFold adjusts both boundaries for a fold that ran over a
// watch-filtered projection of resident history. The boundaries were captured
// against the unfiltered resident history, so withheld rows before them are
// shifted out first, then the fold's own shrink (measured against the filtered
// pre-fold length, with each boundary's own injected-turn correction) and any
// restored attention rows are applied.
func (b *Boundaries) RebaseAfterFilteredFold(droppedAt []int, filteredPreLen, postLen int, injected Boundaries, restoredAt []int) {
	b.ShiftForDrops(droppedAt)
	b.Shrink(filteredPreLen, postLen, injected)
	b.Grow(restoredAt, false)
}
