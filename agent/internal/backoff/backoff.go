// Package backoff owns the retry pacing that the agent's retry rails share:
// the doubling delay of an attempt counter and the generation-guarded one-shot
// timer a rail re-arms while its work stays pending. It knows nothing about
// the work it paces; each rail keeps its timer under the mutex that guards that
// work and decides when to arm, settle or reset it.
package backoff

import "time"

// InitialDelay is the delay of the first retry of the shared retry rails, and
// the delay every rail returns to once its work is done.
const InitialDelay = 250 * time.Millisecond

// MaxDelay is the ceiling the shared retry rails double up to.
const MaxDelay = 5 * time.Second

// Delay is attempt's (zero-based) retry delay: initial, doubling each attempt,
// capped at limit.
func Delay(attempt int, initial, limit time.Duration) time.Duration {
	delay := initial
	for range attempt {
		delay *= 2
		if delay >= limit {
			return limit
		}
	}
	return delay
}

// Timer is the state of one generation-guarded retry rail: a one-shot clock
// timer that re-arms with a doubling delay while its work stays pending. The
// timer cannot be cancelled once armed, so every cancel bumps the generation
// and a firing proceeds only if the generation it captured at arm time is
// still current.
//
// The zero value is ready to arm. It is not self-locking: each rail keeps it
// under the mutex that guards the work it retries, and the firing callback
// takes that mutex before calling Fire.
type Timer struct {
	active     bool
	delay      time.Duration
	generation int
}

// Arm marks the timer armed and returns the delay to schedule and the
// generation the firing must still own. The delay becomes the timer's current
// delay, so a rail that doubles from the current delay doubles from the one it
// was armed with unless a ResetDelay landed while it was armed.
func (b *Timer) Arm() (time.Duration, int) {
	delay := b.delay
	if delay <= 0 {
		delay = InitialDelay
	}
	b.active = true
	b.delay = delay
	b.generation++
	return delay, b.generation
}

// Active reports whether an armed firing may still fire. It is false once
// that firing has fired, been superseded or been disarmed.
func (b *Timer) Active() bool {
	return b.active
}

// Delay reports the delay the timer was last armed with, or the one its next
// arm uses: doubled after a firing that left work pending, the initial delay
// once the work was done or ResetDelay ended the episode.
func (b *Timer) Delay() time.Duration {
	return b.delay
}

// Superseded reports whether a cancel or a newer arm has invalidated the
// firing that captured generation, and so whether that firing owns nothing.
func (b *Timer) Superseded(generation int) bool {
	return b.generation != generation
}

// Fire reports whether the firing that captured generation still owns the
// timer, and if so marks the timer no longer armed. A firing refused before
// it could run may treat a true result as the end of its arming and arm again.
func (b *Timer) Fire(generation int) bool {
	if b.Superseded(generation) {
		return false
	}
	b.active = false
	return true
}

// Disarm strands an armed firing and leaves the backoff delay where it is.
func (b *Timer) Disarm() {
	b.generation++
	b.active = false
}

// DisarmIfArmed is Disarm for a timer that may not be armed: an idle timer
// keeps its generation.
func (b *Timer) DisarmIfArmed() {
	if b.active {
		b.Disarm()
	}
}

// Reset ends the backoff episode: it strands an armed firing and returns the
// delay to the initial one.
func (b *Timer) Reset() {
	b.Disarm()
	b.delay = InitialDelay
}

// ResetDelay ends a backoff episode whose work succeeded while a retry armed
// for other work stays armed: the next delay is the initial one and the armed
// firing still fires, backing off from the reset delay rather than from the
// delay it was armed with.
func (b *Timer) ResetDelay() {
	b.delay = InitialDelay
}

// Settle sets the delay of the next arm after a firing. Work still pending
// doubles from, up to ceiling; a rail whose work is done starts over. Most
// rails double the delay they were armed with. The stable-delegate rail passes
// the current delay instead, so a delay reset that landed while the timer was
// armed holds rather than being doubled back up.
func (b *Timer) Settle(pending bool, from, ceiling time.Duration) {
	if pending {
		b.delay = min(from*2, ceiling)
		return
	}
	b.delay = InitialDelay
}
