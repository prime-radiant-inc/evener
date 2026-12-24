//go:build dst

package sim

import (
	"fmt"
	"slices"
	"time"
)

// checkStops finds messages that the model was asked although somebody had
// pressed Stop and nobody has done anything since: what waits then goes on
// waiting until the person writes again (docs/product/session-input.md).
func (r *Runner) checkStops() {
	for _, e := range r.Ends {
		if e.Why != "stopped" {
			continue
		}
		stop, next := time.Duration(e.At)*time.Microsecond, lasting
		for _, c := range r.W.Clients {
			for _, at := range c.wrote {
				if at >= stop {
					next = min(next, at)
				}
			}
		}
		for _, p := range r.W.Provider.Calls {
			at := time.Duration(p.At) * time.Microsecond
			if p.Session != e.Session || p.Side || !p.Done || p.Round > 0 || at < stop+50*time.Millisecond || at >= next {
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
