//go:build dst

package sim

import (
	"fmt"
	"slices"
	"time"
)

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
			for _, at := range c.wrote {
				if at >= stop {
					next = min(next, at)
				}
			}
		}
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

// nextStart reports whether p is a turn that a program asked for with a start,
// and nothing that was sent before it still waits.
func (r *Runner) nextStart(p *Call) bool {
	i := slices.IndexFunc(r.Sent, func(s *Submission) bool { return s.Marker == p.Marker })
	if i < 0 || r.Sent[i].Client != "peer" || r.Sent[i].Mode != "" && r.Sent[i].Mode != "start" {
		return false
	}
	start := r.Sent[i]
	return !slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Chat == start.Chat && s.At < start.At && s.Taken && s.Mode != "steer" && s.Withdrawn == "" &&
			!slices.ContainsFunc(r.W.Provider.Calls, func(c *Call) bool { return slices.Contains(c.Users, s.Marker) && c.At <= p.At })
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
