package supervision

// DrainProgress owns the pass-to-pass bookkeeping of a session drain: the
// quiet streak that throttles idle kicks, the wake edge carried across a
// park, and the previous pass's outstanding verdict.
//
// quietPasses counts consecutive passes that changed nothing: the wake edge
// was clear at the top, no notification turn ran, and the outstanding scan
// found nothing the pass had not already seen. Once the streak passes the
// full-rate prefix, the loop skips its kickDriveTree fan-out on idle ticks
// (the ticker and every verdict still run every pass). Any sign of work
// resets the streak: a wake edge (top of loop or mid-pass), a queued turn
// (notification or announcement), or newly-appeared outstanding work.
//
// prevOutstanding remembers the previous pass's outstanding verdict so the
// loop can tell "still waiting on the same stalled set" (streak grows) from
// "new work appeared" (streak resets). It tracks only the boolean — a flap
// between two non-empty sets still shows outstanding on both passes, and
// re-kicking a flap is exactly the backstop behavior to keep.
//
// wakePending carries a wake edge that waitDrainWake consumed at the bottom
// of the previous pass into this pass's skip decision. Without it the edge
// would vanish inside waitDrainWake and the next pass could read woke==false
// and skip the kick the wake arrived to trigger. It is consumed once, at the
// top of the loop, so a single wake buys exactly one full-rate pass.
type DrainProgress struct {
	fullRatePasses  int
	slowEvery       int
	deepAfter       int
	deepEvery       int
	quietPasses     int
	prevOutstanding bool
	wakePending     bool
}

// NewDrainProgress bounds the quiet-pass backoff cadence: fullRatePasses
// consecutive quiet passes kick at full rate, then every slowEvery-th pass
// kicks until deepAfter quiet passes, after which every deepEvery-th pass
// kicks.
func NewDrainProgress(fullRatePasses, slowEvery, deepAfter, deepEvery int) *DrainProgress {
	return &DrainProgress{
		fullRatePasses: fullRatePasses,
		slowEvery:      slowEvery,
		deepAfter:      deepAfter,
		deepEvery:      deepEvery,
	}
}

// ObserveWake consumes the wake edge carried into this pass alongside the
// channel wake already sampled for it, and reports whether the pass woke. A
// wake resets the quiet streak.
func (p *DrainProgress) ObserveWake(channelWoke bool) bool {
	woke := channelWoke || p.wakePending
	p.wakePending = false
	if woke {
		p.quietPasses = 0
	}
	return woke
}

// SkipKick reports whether this pass may skip its kickDriveTree fan-out. A
// woken pass always runs at full rate; otherwise the quiet streak throttles
// its cadence.
func (p *DrainProgress) SkipKick(woke bool) bool {
	if woke || p.quietPasses < p.fullRatePasses {
		return false
	}
	every := p.slowEvery
	if p.quietPasses >= p.deepAfter {
		every = p.deepEvery
	}
	return p.quietPasses%every != 0
}

// ObserveOutstanding records this pass's outstanding verdict. A pass with no
// outstanding work forgets the previous verdict; a pass with outstanding work
// after a gap resets the quiet streak, and repeated outstanding passes extend
// it.
func (p *DrainProgress) ObserveOutstanding(outstanding bool) {
	if !outstanding {
		p.prevOutstanding = false
		return
	}
	if !p.prevOutstanding {
		p.quietPasses = 0
	}
	p.prevOutstanding = true
	p.quietPasses++
}

// NoteWork resets the quiet streak after real progress observed outside a
// turn, such as a re-kick or a wake raised mid-pass.
func (p *DrainProgress) NoteWork() {
	p.quietPasses = 0
}

// TurnRan records a notification or announcement turn: real work, back to
// full kick rate, with the previous outstanding verdict reading as seen.
func (p *DrainProgress) TurnRan() {
	p.quietPasses = 0
	p.prevOutstanding = true
}

// WaitReturned carries the wake edge waitDrainWake consumed into the next
// pass, so the next pass runs at full rate.
func (p *DrainProgress) WaitReturned(wokeByWait bool) {
	p.wakePending = wokeByWait
}
