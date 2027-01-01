package model

import (
	"errors"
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

// AttemptObservation carries one stream attempt's phase/stats back to the
// retry loop, feeding llm.RetryStream's early-stop rules. It is populated on
// every return path, including errors, so a mid-stream failure is classified
// from what the stream actually did.
type AttemptObservation struct {
	// Partial is the accumulator's best-effort snapshot at the point of
	// return — nil only when nothing was accumulated.
	Partial *llm.Response
	// Phase classifies the failure per llm.AttemptPhase; meaningful only when
	// the attempt returned a non-nil error.
	Phase llm.AttemptPhase
	// ContentWindow is first-content-event to last-content-event, zero if no
	// content event was ever seen. Content events are text deltas, reasoning
	// deltas, and tool-call argument bytes (delta OR end — some adapters,
	// e.g. google, emit a tool call's complete arguments on end alone, with
	// no preceding delta) — not wall-clock attempt duration, since SSE
	// keep-alive comments reset the read timer and let a stalled attempt run
	// minutes with zero output.
	ContentWindow time.Duration
	// SalvagedBytes counts text + tool-arg bytes only; reasoning is never
	// salvaged even though it moves ContentWindow.
	SalvagedBytes int
}

// AttemptObserver tracks one stream attempt's content-event window and
// classifies its failure phase from the stream's actual events, independent of
// the response accumulator and the Session.
type AttemptObserver struct {
	firstContent time.Time
	lastContent  time.Time
	contentSeen  bool
}

// NoteContent records a content event at the content clock's timestamp. The
// first event sets both ends of the window so a single content event reports
// a zero window; contentSeen is tracked separately so an event stamped with
// the zero time still counts as content.
func (o *AttemptObserver) NoteContent(at time.Time) {
	if !o.contentSeen {
		o.firstContent = at
		o.contentSeen = true
	}
	o.lastContent = at
}

// Observe builds the attempt's observation from the accumulator's partial
// snapshot, the terminal error, and the wall-clock start of stream consumption.
// Phase is classified only when err is non-nil; the wall elapsed read is
// skipped whenever content was seen or the failure is a read/idle timeout.
func (o *AttemptObserver) Observe(partial *llm.Response, err error, started time.Time) AttemptObservation {
	obs := AttemptObservation{
		Partial:       partial,
		SalvagedBytes: SalvagedContentBytes(partial),
	}
	if o.contentSeen {
		obs.ContentWindow = o.lastContent.Sub(o.firstContent)
	}
	if err == nil {
		return obs
	}
	switch {
	case o.contentSeen:
		obs.Phase = llm.PhaseConsume
	case errors.Is(err, llm.ErrSSEReadTimeout) || errors.Is(err, llm.ErrResponseIdleTimeout) || time.Since(started) >= 30*time.Second:
		obs.Phase = llm.PhaseSilentStall
	default:
		obs.Phase = llm.PhaseFastReject
	}
	return obs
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
