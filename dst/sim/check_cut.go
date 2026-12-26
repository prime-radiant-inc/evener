//go:build dst

package sim

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// checkCutTurns checks that a turn which a person's message began is finished
// after a crash or a fault of the disk cut it off, however the message was sent
// (docs/product/message-recovery.md).
func (r *Runner) checkCutTurns(records map[int]*Record) {
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil || c.Gone != "" || c.past {
			continue
		}
		begun := map[string]bool{}
		for i, e := range rec.Entries {
			if e.Turn == "" || begun[e.Turn] || e.Kind == "ENVIRONMENT" {
				continue
			}
			begun[e.Turn] = true
			ms := markersIn(e.Text)
			if e.Old || len(ms) == 0 || e.Kind != "USER_INPUT" && e.Kind != "STEERING" {
				continue
			}
			at := slices.IndexFunc(r.Sent, func(s *Submission) bool { return s.Marker == ms[0] && s.Taken })
			if at < 0 || r.stoppedAt(c, e.At.Sub(Epoch).Microseconds()) || r.stoppedUnsaved(c, rec.Entries[i:], r.Sent[at].At) {
				continue
			}
			if !cutOff(rec.Entries[i:], e.Turn) || c.Daemon != nil && !c.Daemon.Exited && runs(e.Turn, rec) {
				continue
			}
			r.W.fault("unanswered", fmt.Sprintf("message %s in chat %d began a turn at %.3fs that was cut off, and nothing finished it", ms[0], c.Slot, float64(e.At.Sub(Epoch))/float64(time.Second)))
		}
	}
}

// stoppedAt reports whether a Stop, or an end that a person chose, can have cut
// off a turn that began at a time. A Stop may be carried out long after it was
// pressed, and a daemon may have saved one before it could answer. One that was
// pressed long after the turn was lost comes too late.
func (r *Runner) stoppedAt(c *Chat, began int64) bool {
	return slices.ContainsFunc(r.stops(c), func(s heeded) bool { return s.at >= began && !r.lostBefore(c, began, s.asked) })
}

// stops lists when somebody stopped or ended a conversation, and when that was
// carried out as far as anybody knows.
func (r *Runner) stops(c *Chat) (all []heeded) {
	for _, e := range slices.Concat(r.Ends, r.asked) {
		if e.Session == c.ID && slices.Contains(stopping, e.Why) {
			all = append(all, heeded{asked: e.At, at: e.At})
		}
	}
	for _, h := range r.W.heeded {
		if _, id, _ := strings.Cut(h.thread, ":"); id == c.ID {
			all = append(all, h)
		}
	}
	return all
}

// lostBefore reports whether a turn that began at a time had been cut off by a
// crash, and nothing had gone on in the last minute before a Stop, though the
// next daemon was there and all was well.
func (r *Runner) lostBefore(c *Chat, began, stop int64) bool {
	since := stop - time.Minute.Microseconds()
	during := func(from, to int64) bool { return from < stop && (to == 0 || to >= since) }
	died := func(e End) bool { return e.Session == c.ID && e.Why == "died" && e.At >= began && e.At < since }
	back := func(p *kernel.Proc) bool {
		start := time.Unix(0, p.Start).Sub(r.W.Start).Microseconds()
		return start > began && start < since && (p.Fell.IsZero() || p.Fell.Sub(r.W.Start).Microseconds() > stop)
	}
	return slices.ContainsFunc(r.Ends, died) && slices.ContainsFunc(c.daemons, back) && r.calm(time.Duration(stop)*time.Microsecond, time.Minute, 0) &&
		!slices.ContainsFunc(r.W.Provider.Calls, func(x *Call) bool { return during(x.At, x.Ended) }) &&
		!slices.ContainsFunc(r.W.Ran, func(x *Execution) bool { return during(x.At, x.Until) }) &&
		!slices.ContainsFunc(slices.Collect(maps.Values(r.W.Requests)), func(q request) bool { return q.Ref == r.refOf(c) })
}

// stoppedUnsaved reports whether the first of the entries began a turn that a
// person had stopped before the disk took its message. The daemon then writes
// the message together with a note that says so.
func (r *Runner) stoppedUnsaved(c *Chat, entries []Entry, sent int64) bool {
	began := entries[0].At.Sub(Epoch)
	return slices.ContainsFunc(entries, func(e Entry) bool {
		return e.Turn == entries[0].Turn && e.Stopped
	}) && slices.ContainsFunc(r.Ends, func(e End) bool {
		at := time.Duration(e.At) * time.Microsecond
		return e.Session == c.ID && e.Why == "stopped" && e.At >= sent && at < began && r.W.hadBadDisk(at, began)
	})
}

// cutOff reports whether a turn has neither come to an end of its own nor
// given its last answer.
func cutOff(entries []Entry, turn string) bool {
	cut := true
	for _, e := range entries {
		switch {
		case e.Turn != turn:
		case e.Final || e.Kind == "TURN_COMPLETION" && e.Broken != "interrupted":
			return false
		default: // a turn that the model refused is over, though the crash came before the note of its end
			cut = e.Kind == "TURN_COMPLETION" && cut || e.Kind != "TURN_COMPLETION" && e.Kind != "TURN_FAILURE"
		}
	}
	return cut
}

// runs reports whether a turn is the last one of a conversation whose daemon is
// there: whether it gets on is what the clients show.
func runs(turn string, rec *Record) bool {
	last := rec.Entries[len(rec.Entries)-1]
	return last.Turn == turn && last.Kind != "TURN_COMPLETION"
}
