//go:build dst

package sim

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// disturb notes that something was broken or repaired just now.
func (r *Runner) disturb(what string) *trouble {
	t := &trouble{what: what, from: r.W.Now(), to: r.W.Now()}
	r.W.troubles = append(r.W.troubles, t)
	return t
}

// trouble is a time during which something was broken.
type trouble struct {
	what     string
	from, to time.Duration
}

const lasting = time.Duration(1<<63 - 1)

// calm reports whether nothing was broken or repaired from before until after
// the time at.
func (r *Runner) calm(at, before, after time.Duration) bool {
	return !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool { return t.to > at-before && t.from <= at+after })
}

// hadBadDisk reports whether the disk failed a program between two times.
func (w *World) hadBadDisk(from, to time.Duration) bool {
	return slices.ContainsFunc(w.troubles, func(t *trouble) bool {
		return (t.what == "bad file" || t.what == "full disk") && t.to >= from && t.from <= to
	})
}

// refused reports an action that the product turned down although nothing had
// been disturbed for a while. A person sees such a refusal as a malfunction.
func (r *Runner) refused(c *Client, what, why string) {
	if r.Plan.Guards != "" && why != "pending" {
		r.W.fault("harness", fmt.Sprintf("a step of this plan was not carried out: %s: %s", what, why))
	}
	if c == nil || !c.Running() || !c.joined || r.W.Now()-c.since < 5*time.Second || !r.calm(r.W.Now(), 10*time.Second, 0) {
		return
	}
	if !strings.Contains(why, "failed: ") && what != "start" { // the control was not there
		return
	}
	if why == "pending" || why == "abandoned" { // the person turned to something else before it was done
		return
	}
	r.W.fault("refused", fmt.Sprintf("%s refused to %s: %s", c.ID, what, why))
}

// checkRefusals finds messages that a client took and then handed back or gave
// up, although nothing was disturbed.
func (r *Runner) checkRefusals(kept map[string]string) {
	for _, s := range r.Sent {
		how := kept[s.Marker]
		if !s.Taken || s.Withdrawn != "" || !(strings.HasPrefix(how, "in the draft") || strings.HasPrefix(how, "failed")) {
			continue
		}
		excused := slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
			return (x.Marker == s.Marker || x.Client == s.Client && x.Asked >= s.At && x.Asked < s.At+5e6) &&
				(x.queueMoved() || x.Method == "turn/start" && x.Info == "conflict" && (r.together(x) || r.woke(x)))
		})
		if !excused && r.calm(time.Duration(s.At)*time.Microsecond, 10*time.Second, 5*time.Second) {
			r.W.fault("refused", fmt.Sprintf("message %s of %s for chat %d was given back to the person: %s", s.Marker, s.Client, s.Chat, how))
		}
	}
}

// Noise is what an installation does that has nothing to do.
type Noise struct {
	Writes, Frames int
	Files          map[string]int `json:",omitempty"`
}

// listen measures the noise over d, and finds what the hub tells the clients
// again and again.
func (r *Runner) listen(d time.Duration) {
	frames := 0
	for range 3 { // a timer may still start a turn, which is no silence; a third one is no accident
		r.noise = &Noise{Files: map[string]int{}}
		r.W.repeats = map[string]int{}
		asked := len(r.W.Provider.Calls)
		frames = r.W.frames
		r.W.Run(d, nil)
		if len(r.W.Provider.Calls) == asked {
			break
		}
	}
	said := r.W.repeats
	r.W.repeats = nil
	for _, k := range slices.Sorted(maps.Keys(said)) {
		if _, method, _ := strings.Cut(k, " "); said[k] > int(d/(20*time.Second)) && method != "initialized" {
			r.W.fault("restless", fmt.Sprintf("nothing goes on, but the hub sent %s %d times in %s", k, said[k], d))
		}
	}
	n := r.noise
	n.Frames = r.W.frames - frames
	r.W.K.Trace.Note("checker", "noise", fmt.Sprintf("%d writes, %d frames %v", n.Writes, n.Frames, n.Files))
}
