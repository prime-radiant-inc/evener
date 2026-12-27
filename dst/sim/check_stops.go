//go:build dst

package sim

import (
	"fmt"
	"slices"
	"time"
)

// checkStopped finds a turn that asks the model again long after a client took
// a Stop for it, whether or not the Stop ever left that client.
func (r *Runner) checkStopped(e End, stop, next time.Duration) {
	for _, p := range r.W.Provider.Calls {
		at := time.Duration(p.At) * time.Microsecond
		if p.Session != e.Session || p.Side || p.notice || p.Round == 0 || at <= stop+10*time.Second || at >= next {
			continue
		}
		ran := slices.ContainsFunc(r.W.Provider.Calls, func(x *Call) bool {
			return x.Session == p.Session && x.Marker == p.Marker && x.Round < p.Round && !x.Side && time.Duration(x.At)*time.Microsecond < stop-2*time.Second
		})
		if ran && r.calm(stop, 10*time.Second, at-stop) {
			r.W.fault("unheeded", fmt.Sprintf("the turn of message %s in chat %d goes on %v after Stop", p.Marker, e.chat.Slot, at-stop))
			return
		}
	}
}

// checkStops finds messages that the model was asked although somebody had
// pressed Stop and nobody has done anything since: what waits then goes on
// waiting until the person writes again (docs/product/session-input.md). A turn
// that begins before the daemon has heard of the Stop is what the Stop ends.
// Background work goes on after a Stop, and its reports have turns of their own.
// So has the start that a program sent while the stopped turn ran: it begins at
// once, unless a message from before it now waits.
func (r *Runner) checkStops(records map[int]*Record) {
	for _, e := range r.Ends {
		if e.Why != "stopped" {
			continue
		}
		stop, next := time.Duration(e.At)*time.Microsecond, lasting
		done := time.Duration(min(r.heededAt(e), int64(lasting)/1000)) * time.Microsecond
		if rec := records[e.chat.Slot]; rec != nil { // the daemon ends the turn before its answer to the Stop arrives
			for _, x := range rec.Entries {
				if at := x.At.Sub(Epoch); x.Kind == "TURN_COMPLETION" && x.Broken == "interrupted" && at >= stop {
					done = min(done, at)
				}
			}
		}
		for _, c := range append(slices.Clone(r.W.Clients), r.peer) {
			if c == nil { // no program has talked to the hub
				continue
			}
			said := c.wrote
			if c != r.peer && c.ID != e.by {
				// What somebody else wrote before the Stop and sent after it is
				// new to the daemon: it cannot tell that it is the older of the two.
				said = append(slices.Clone(said), c.spoke...)
			}
			for _, x := range said {
				if x.at >= stop && !r.elsewhere(x, e.chat) {
					next = min(next, x.at)
				}
			}
		}
		r.checkStopped(e, stop, next)
		for _, p := range r.W.Provider.Calls {
			at := time.Duration(p.At) * time.Microsecond
			if p.Session != e.Session || p.Side || p.notice || !p.Done || p.Round > 0 || at < done || at >= next {
				continue
			}
			waited := slices.ContainsFunc(r.Sent, func(s *Submission) bool {
				return s.Marker == p.Marker && time.Duration(s.At)*time.Microsecond < stop-2*time.Second
			})
			if waited && !r.nextStart(p) && r.calm(stop, 10*time.Second, at-stop) {
				r.W.fault("unheeded", fmt.Sprintf("message %s began %v after Stop, though nobody had asked for more", p.Marker, at-stop))
			}
		}
	}
}

// elsewhere reports whether what somebody wrote went to another conversation
// for certain.
func (r *Runner) elsewhere(x utterance, chat *Chat) bool {
	to := r.chatOf(x.ref)
	return x.ref == "new" || to != nil && to != chat && to.Of != chat.Slot && chat.Of != to.Slot
}

// nextStart reports whether p is a turn that a program asked for with a start,
// and nothing that was sent before it still waits.
func (r *Runner) nextStart(p *Call) bool {
	i := slices.IndexFunc(r.Sent, func(s *Submission) bool { return s.Marker == p.Marker })
	if i < 0 || r.Sent[i].Client != "peer" || r.Sent[i].Mode != "" {
		return false
	}
	start := r.Sent[i]
	return !slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Chat == start.Chat && s.At < start.At && s.Taken && s.Mode != "steer" && s.Withdrawn == "" &&
			!slices.ContainsFunc(r.W.Provider.Calls, func(c *Call) bool { return c.Marker == s.Marker && c.At <= p.At })
	})
}

// stopStays reports whether a client may keep showing that nobody knows what
// became of a Stop: no daemon runs the session, and the client sent nothing
// after the Stop. See docs/product/message-recovery.md, "A Stop whose session
// has no daemon".
func (r *Runner) stopStays(client string, c *Chat) bool {
	last := int64(-1)
	for _, e := range r.Ends {
		if e.Session == c.ID && e.Why == "stopped" {
			last = max(last, e.At)
		}
	}
	return last >= 0 && c.Daemon != nil && c.Daemon.Exited && !slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Client == client && s.Chat == c.Slot && s.Taken && s.At > last
	})
}
