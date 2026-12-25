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
			said := c.wrote
			if c != r.peer && c.ID != e.by {
				// What somebody else wrote before the Stop and sent after it is
				// new to the daemon: it cannot tell that it is the older of the two.
				said = append(slices.Clone(said), c.spoke...)
			}
			for _, at := range said {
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
			if waited && r.calm(stop, 10*time.Second, at-stop) {
				r.W.fault("unheeded", fmt.Sprintf("message %s began %v after Stop, though nobody had asked for more", p.Marker, at-stop))
			}
		}
	}
}
