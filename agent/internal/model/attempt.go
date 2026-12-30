package model

import (
	"time"

	"primeradiant.com/evener/llm"
)

// Attempt is one stream attempt's outcome inside a retry group: how it failed,
// how long it ran, and how much of the answer it managed to deliver.
type Attempt struct {
	Phase         llm.AttemptPhase
	Err           error
	Duration      time.Duration
	ContentWindow time.Duration
	SalvagedBytes int
}

// Group is one retry group — a single callModel invocation against one model —
// with every attempt it burned and the best partial any of them left behind.
// Best is the largest salvaged-byte snapshot, not the latest: a retry that
// trickled must never replace the attempt that streamed most of the answer.
type Group struct {
	Model, Provider string
	Attempts        []Attempt
	BestPartial     *llm.Response
	BestBytes       int
	// Elapsed is the group's own wall time on the session clock, from its
	// first attempt to its return: the unit a quota wait's elapsed sample
	// reports, so a fallback that hits quota after the primary failed is not
	// billed the primary's time.
	Elapsed time.Duration
}

// Observe folds one attempt into the group. Called per attempt from inside
// callModel's retry closure, so the snapshot is taken before RetryStream's
// OnReset discards the partial for the next try.
func (g *Group) Observe(rec Attempt, partial *llm.Response) {
	g.Attempts = append(g.Attempts, rec)
	// Salvage is what a FAILED attempt left behind; a successful attempt's
	// response is the round's answer, not salvage. Any nonzero salvage counts —
	// there is no byte floor, and a reasoning-only partial (zero salvaged
	// bytes) is never salvage.
	if rec.Err == nil || partial == nil || rec.SalvagedBytes <= 0 {
		return
	}
	if rec.SalvagedBytes > g.BestBytes {
		g.BestBytes = rec.SalvagedBytes
		g.BestPartial = partial
	}
}

// HasConsumePhaseFailure reports whether any attempt in the group failed after
// the stream opened — a mid-stream death or an accept-then-silence stall. The
// zero-content-fast shapes (open-phase rejections, in-band fast rejects) are
// request rejections, not a broken stream.
func (g *Group) HasConsumePhaseFailure() bool {
	for _, a := range g.Attempts {
		if a.Err != nil && (a.Phase == llm.PhaseConsume || a.Phase == llm.PhaseSilentStall) {
			return true
		}
	}
	return false
}

// consumePhaseAttempts returns the group's failures that happened after the
// stream opened — the only ones a consume-phase template may describe.
func consumePhaseAttempts(g *Group) []Attempt {
	if g == nil {
		return nil
	}
	var counted []Attempt
	for _, a := range g.Attempts {
		if a.Err != nil && (a.Phase == llm.PhaseConsume || a.Phase == llm.PhaseSilentStall) {
			counted = append(counted, a)
		}
	}
	return counted
}
