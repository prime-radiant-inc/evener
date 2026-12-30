package watch

import "time"

// Clock tracks one registration's cadence. Its zero value is ready for the
// first tick. The manager guards the live value with its registration lock.
type Clock struct {
	lastClockFire       time.Time
	tickFired           bool
	lastTickOutputBytes int64
	firedPendingEnd     bool
}

// Tick holds the manager's observations at a ticker wake. TargetOutputBytes
// is the job's lifetime stream length, independent of output retention.
type Tick struct {
	Closing             bool
	StillRegistered     bool
	SessionTarget       bool
	TargetRunning       bool
	TargetTransitioning bool
	HasSend             bool
	OneShot             bool
	Timer               bool
	TargetOutputBytes   int64
	Target              string
}

// TickDecision routes a fire to either a send or a notification. A coalesced
// tick advances the cadence without delivering. EndOneShot accompanies the
// single fire and stands alone when retrying its durable teardown.
type TickDecision struct {
	KeepAlive    bool
	Fire         bool
	Coalesce     bool
	SendDelivery bool
	Notify       bool
	EndOneShot   bool
	NotifyJobID  string
}

// NeedsOutput reports whether job progress depends on the output cursor.
// The first tick and state transitions always have something to report.
func (c Clock) NeedsOutput(transitioning bool) bool {
	return c.tickFired && !transitioning
}

// HasNewOutput compares the stream with the last delivered tick.
func (c Clock) HasNewOutput(outputBytes int64) bool {
	return outputBytes > c.lastTickOutputBytes
}

// DecideTick decides what to deliver without sampling time or changing state.
func (c Clock) DecideTick(t Tick) TickDecision {
	if t.Closing || !t.StillRegistered {
		return TickDecision{}
	}
	// An installed one-shot still owes its end even if the target has exited.
	if c.firedPendingEnd {
		return TickDecision{KeepAlive: true, EndOneShot: true}
	}
	if !t.SessionTarget && !t.TargetRunning {
		return TickDecision{}
	}
	// Timers promise a time cadence, and session targets have no output stream.
	if !t.Timer && !t.SessionTarget && c.NeedsOutput(t.TargetTransitioning) && !c.HasNewOutput(t.TargetOutputBytes) {
		return TickDecision{KeepAlive: true, Coalesce: true}
	}
	dec := TickDecision{KeepAlive: !t.OneShot, Fire: true, EndOneShot: t.OneShot}
	if t.HasSend {
		dec.SendDelivery = true
		return dec
	}
	dec.Notify = true
	if !t.SessionTarget {
		dec.NotifyJobID = t.Target
	}
	return dec
}

// RecordTick advances the clock even for a coalesced tick. Only a fire
// changes the output baseline, including a send still awaiting settlement.
func (c *Clock) RecordTick(dec TickDecision, at time.Time, outputBytes int64) {
	if dec.Fire || dec.Coalesce {
		c.lastClockFire = at
	}
	if dec.Fire {
		c.tickFired = true
		c.lastTickOutputBytes = outputBytes
	}
}

// MarkEndPending leaves only teardown retries armed after a failed end.
func (c *Clock) MarkEndPending() {
	c.firedPendingEnd = true
}

// OneShotSpent also accounts for sends that fired before settlement and
// conditions that delivered before the clock fired.
func (c Clock) OneShotSpent(oneShot, delivered bool) bool {
	return oneShot && (c.firedPendingEnd || !c.lastClockFire.IsZero() || delivered)
}

// NextFire estimates the next tick from the later of installation and the
// clock's own fire. An unrelated condition delivery never shifts a cadence.
func (c Clock) NextFire(created time.Time, interval time.Duration, oneShot, delivered bool) (time.Time, bool) {
	if interval <= 0 || c.OneShotSpent(oneShot, delivered) {
		return time.Time{}, false
	}
	base := created
	if !c.lastClockFire.IsZero() && c.lastClockFire.After(base) {
		base = c.lastClockFire
	}
	if base.IsZero() {
		return time.Time{}, false
	}
	return base.Add(interval), true
}
