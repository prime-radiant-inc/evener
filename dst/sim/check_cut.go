//go:build dst

package sim

import (
	"fmt"
	"slices"
	"strings"
	"time"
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
			if !slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Marker == ms[0] && s.Taken }) || r.stoppedAt(c, e.At.Sub(Epoch).Microseconds()) {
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
// pressed, and a daemon may have saved one before it could answer.
func (r *Runner) stoppedAt(c *Chat, began int64) bool {
	return r.stoppedSince(c, began) || slices.ContainsFunc(r.asked, func(e End) bool {
		return e.Session == c.ID && e.At >= began
	}) || slices.ContainsFunc(r.W.heeded, func(h heeded) bool {
		_, id, _ := strings.Cut(h.thread, ":")
		return id == c.ID && h.at >= began
	})
}

// cutOff reports whether a turn has neither come to an end of its own, given
// its last answer nor failed with an error that is recorded.
func cutOff(entries []Entry, turn string) bool {
	return !slices.ContainsFunc(entries, func(e Entry) bool {
		return e.Turn == turn && (e.Final || e.Kind == "TURN_FAILURE" || e.Kind == "TURN_COMPLETION" && e.Broken != "interrupted")
	})
}

// runs reports whether a turn is the last one of a conversation whose daemon is
// there: whether it gets on is what the clients show.
func runs(turn string, rec *Record) bool {
	last := rec.Entries[len(rec.Entries)-1]
	return last.Turn == turn && last.Kind != "TURN_COMPLETION"
}
