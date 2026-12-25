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
func (r *Runner) checkStops() {
	for _, e := range r.Ends {
		if e.Why != "stopped" {
			continue
		}
		stop, next := time.Duration(e.At)*time.Microsecond, lasting
		done := time.Duration(min(r.heededAt(e), int64(lasting)/1000)) * time.Microsecond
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
			if waited && !r.startsAfterStop(p, stop) && r.calm(stop, 10*time.Second, at-stop) {
				r.W.fault("unheeded", fmt.Sprintf("message %s began %v after Stop, though nobody had asked for more", p.Marker, at-stop))
			}
		}
	}
}

// startsAfterStop reports whether a question to the model is that of a start
// with nothing parked ahead of it, which runs once the Stop is done
// (docs/product/session-input.md). Only programs start a turn while another
// one runs; the apps queue a message then.
func (r *Runner) startsAfterStop(p *Call, stop time.Duration) bool {
	i := slices.IndexFunc(r.Sent, func(s *Submission) bool { return s.Marker == p.Marker })
	if i < 0 || r.Sent[i].Client != "peer" || r.Sent[i].Mode != "" && r.Sent[i].Mode != "start" {
		return false
	}
	return !slices.ContainsFunc(r.Sent[:i], func(s *Submission) bool {
		return s.Chat == r.Sent[i].Chat && s.Taken && s.Withdrawn == "" && !slices.ContainsFunc(r.W.Provider.Calls, func(c *Call) bool {
			return slices.Contains(c.Users, s.Marker) && time.Duration(c.At)*time.Microsecond < stop
		})
	})
}
