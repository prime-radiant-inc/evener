//go:build dst

package sim

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

const (
	// standstill is how long a message may wait in a conversation in which
	// nothing goes on, and recovery how long everything may take after a
	// fault to work as before.
	standstill = 5 * time.Second
	recovery   = 15 * time.Second
)

// checkLate finds messages that waited although nothing went before them, and
// that came to the model only because something else happened later. Who
// writes and then waits sees such a conversation stand still.
func (r *Runner) checkLate() {
	calls := map[string][]*Call{}
	for _, p := range r.W.Provider.Calls {
		if !p.Side {
			calls[p.Session] = append(calls[p.Session], p)
		}
	}
	for _, all := range calls {
		slices.SortStableFunc(all, func(a, b *Call) int { return cmp.Compare(a.At, b.At) })
	}
	for _, s := range r.Sent {
		c := r.Chats[s.Chat]
		has := r.W.agreed[s.Marker]
		if has == 0 || s.Withdrawn != "" || s.again || c == nil || c.ID == "" || c.Gone == "deleted" {
			continue
		}
		came := slices.IndexFunc(calls[c.ID], func(p *Call) bool { return slices.Contains(p.Users, s.Marker) })
		free := has // since when nothing goes before the message
		for i, p := range calls[c.ID][:came+1] {
			// A turn whose request failed is not over while it asks again.
			again := i > 0 && p.Marker == calls[c.ID][i-1].Marker && p.Round == calls[c.ID][i-1].Round
			if p.At > free && !again && !r.endedBetween(c, s.At-5e6, p.At) {
				from, to := time.Duration(free)*time.Microsecond, time.Duration(p.At)*time.Microsecond
				if from = r.recovered(from, to); to-from > standstill {
					r.W.fault("late", fmt.Sprintf("message %s of %s waited %v in chat %d, though nothing ran there and nobody had pressed Stop", s.Marker, s.Client, (to-from).Round(time.Second), s.Chat))
					break
				}
			}
			if free = max(has, p.Ended); p.Did == "ask" || !p.last && !p.failed { // it waits for a person, or is between two rounds
				free = int64(lasting / time.Microsecond)
			}
		}
	}
}

// recovered is the time between two others from which on nothing was broken.
func (r *Runner) recovered(from, to time.Duration) time.Duration {
	for _, t := range r.W.troubles {
		if t.within(from-recovery, to) {
			from = max(from, min(t.to, to)+recovery)
		}
	}
	return from
}
