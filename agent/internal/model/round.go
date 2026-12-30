package model

import (
	"slices"
	"time"

	"primeradiant.com/evener/llm"
)

// Round aggregates every retry group one round ran — the primary, the
// continuation-recovery retry, and each model fallback — so the settlement path
// can see what the model actually produced before the round failed. The groups
// list is private: the round alone appends to it, so no holder of a group
// pointer can be left addressing a stale copy after a fallback group lands.
type Round struct {
	groups []Group
}

// Append records one completed group, including the empty group a failed
// admission leaves behind. Groups are appended whole, never held by pointer
// across the append: a later group's growth can relocate an earlier one.
func (r *Round) Append(g Group) {
	r.groups = append(r.groups, g)
}

// GroupCount reports how many retry groups the round has run. It reads a nil
// round as zero, so callers derive the last group's index from it without a
// separate nil or empty check.
func (r *Round) GroupCount() int {
	if r == nil {
		return 0
	}
	return len(r.groups)
}

// BestSalvage returns the largest partial the round produced and the group that
// produced it, or (nil, nil) when nothing was salvaged. Selection spans ALL
// groups: a fallback group that failed with a trickle must not shadow the
// primary group's far larger partial.
//
// The returned group is an INTERIOR POINTER into the round's groups, so it
// stays valid only until the next append: appending a fallback group can
// relocate the backing array and leave the pointer addressing a stale copy.
// Read what you need off it (model, provider, partial) before the round
// appends another group; never stash it across a callModel invocation.
//
// The constraint binds inside callModelWithFallback's chain walk, the only
// place groups are appended: its continuation-recovery and fallback-loop
// group-transition resets both call this immediately before appending a group,
// and both keep the result if-scoped and merely nil-test it. A mid-walk caller
// that instead held the pointer across its append is the hazard this documents.
func (r *Round) BestSalvage() (partial *llm.Response, from *Group) {
	if r == nil {
		return nil, nil
	}
	var best *Group
	for i := range r.groups {
		g := &r.groups[i]
		if g.BestPartial == nil {
			continue
		}
		if best == nil || g.BestBytes > best.BestBytes {
			best = g
		}
	}
	if best == nil {
		return nil, nil
	}
	return best.BestPartial, best
}

// SteeringGroup returns the group the round's failure steering should describe:
// the salvage-producing group, else the last group that failed in the consume
// phase, else nil. Never "whichever group failed last" — a chain walk ending on
// an open-phase fallback rejection must still describe the group whose stream
// actually broke.
//
// Like BestSalvage, the result is an interior pointer into the round's groups
// and is only valid until the next append; see BestSalvage for the constraint.
func (r *Round) SteeringGroup() *Group {
	if r == nil {
		return nil
	}
	if _, from := r.BestSalvage(); from != nil {
		return from
	}
	for i := range slices.Backward(r.groups) {
		if r.groups[i].HasConsumePhaseFailure() {
			return &r.groups[i]
		}
	}
	return nil
}

// HasConsumePhaseFailure reports whether any group in the round failed after
// its stream opened.
func (r *Round) HasConsumePhaseFailure() bool {
	if r == nil {
		return false
	}
	for i := range r.groups {
		if r.groups[i].HasConsumePhaseFailure() {
			return true
		}
	}
	return false
}

// GroupSample is the model and elapsed time of one retry group — the pair a
// quota wait reports. Both come from the same group, so a fallback that meets
// the limit is neither billed the primary's runtime nor reported under the
// primary's name.
type GroupSample struct {
	Model   string
	Elapsed time.Duration
}

// QuotaSample is the sample of the last retry group the round ran — the group
// whose error the round holds. Each callModel invocation stamps its own
// group's model and elapsed time, and the round's error always comes from the
// most recently appended group, so the last entry is the quota error's group
// even when a fallback produced it. Zero when the round ran no group (the
// error came from request preparation or admission).
func (r *Round) QuotaSample() GroupSample {
	last := r.GroupCount() - 1
	if last < 0 {
		return GroupSample{}
	}
	g := r.groups[last]
	return GroupSample{Model: g.Model, Elapsed: g.Elapsed}
}
