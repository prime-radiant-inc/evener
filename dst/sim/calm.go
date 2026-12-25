//go:build dst

package sim

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// disturb notes that something was broken or repaired just now. A name that
// ends with a client's says that only that client has to do with it.
func (r *Runner) disturb(what string) *trouble {
	t := &trouble{what: what, from: r.W.Now(), to: r.W.Now()}
	if i := strings.LastIndexByte(what, ' '); i > 0 && r.client(what[i+1:]) != nil {
		t.what, t.client = what[:i], r.client(what[i+1:])
	}
	r.W.troubles = append(r.W.troubles, t)
	return t
}

// trouble is a time during which something was broken.
type trouble struct {
	what     string
	client   *Client // whose connection, storage or page it was; nil for what everybody uses
	daemon   bool    // it was the program of one conversation
	from, to time.Duration
}

const lasting = time.Duration(1<<63 - 1)

// shortly is how long a connection may be gone without anybody having to notice:
// clients connect again by themselves and repeat what had no answer.
const shortly = 2 * time.Second

// calm reports whether nothing was broken or repaired from before until after
// the time at.
func (r *Runner) calm(at, before, after time.Duration) bool {
	return !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool { return t.within(at-before, at+after) })
}

func (t *trouble) within(from, to time.Duration) bool { return t.to > from && t.from <= to }

// calmFor is calm without the troubles that only other clients had.
func (r *Runner) calmFor(c *Client, at, before, after time.Duration) bool {
	return !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		return t.within(at-before, at+after) && (t.client == nil || t.client == c || t.what == "storage" && t.client.Profile == c.Profile)
	})
}

// deliverable reports whether a message that somebody sent at the first time,
// and that the client gave up at the second, could have been delivered: the
// client was connected, and neither storage that fails nor a short cut of the
// connection keeps a message from its conversation.
func (r *Runner) deliverable(c *Client, sent, ended time.Duration) bool {
	cuts := 0
	return !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		if !t.within(sent-10*time.Second, ended) || t.client != nil && t.client != c || t.what == "storage" {
			return false
		}
		if t.what == "cut" && t.to-t.from <= shortly {
			if t.to > t.from {
				cuts++
			}
			return cuts > 1
		}
		return true
	})
}

// hadBadDisk reports whether the disk failed a program between two times.
func (w *World) hadBadDisk(from, to time.Duration) bool {
	return slices.ContainsFunc(w.troubles, func(t *trouble) bool {
		return (t.what == "bad file" || t.what == "full disk") && t.to >= from && t.from <= to
	})
}

// turndown is an action that the product turned down.
type turndown struct {
	client    *Client
	what, why string
	asked, at time.Duration
	joined    time.Duration // when the client had last connected: before a message was sent, else before the refusal
	message   bool
	behind    bool // see overtakes
}

// refused notes an action that the product turned down.
func (r *Runner) refused(c *Client, what, why string) {
	r.turnedDown(turndown{client: c, what: what, why: why, asked: r.W.Now()})
}

func (r *Runner) turnedDown(x turndown) {
	if r.retries {
		return
	}
	if r.Plan.Guards != "" && x.why != "pending" {
		r.W.fault("harness", fmt.Sprintf("a step of this plan was not carried out: %s: %s", x.what, x.why))
	}
	c := x.client
	if c == nil || !c.Running() || !c.joined {
		return
	}
	if r.vanished > 0 && r.W.Now()-r.vanished < 2*time.Minute { // the client may not know yet that its connection is gone
		return
	}
	if r.versions != nil && r.versions.parted(c) { // it says that something must be updated first
		return
	}
	if !strings.Contains(x.why, "failed: ") && x.what != "start" { // the control was not there
		return
	}
	if x.why == "pending" || x.why == "abandoned" { // the person turned to something else before it was done
		return
	}
	x.at = r.W.Now()
	if x.message {
		x.behind = r.overtakes(x)
	} else {
		x.joined = c.since
	}
	r.downs = append(r.downs, x)
}

// checkTurndowns finds actions that were turned down although nothing had been
// disturbed for a while. A person sees such a refusal as a malfunction.
// In the first second after a client has connected, a message may be turned
// down, but its words have to stay: the hosts call a message turned down only
// while the box still holds exactly what was in it at the press (send in
// dst/clients/*/compose.mjs). Any other counts as taken, and is reported as
// lost if it is neither saved nor shown in the end.
func (r *Runner) checkTurndowns() {
	for _, x := range r.downs {
		if x.message && x.asked-x.joined >= time.Second && r.deliverable(x.client, x.asked, x.at) && !x.behind ||
			!x.message && x.at-x.joined >= 5*time.Second && r.calmFor(x.client, x.at, 10*time.Second, 0) {
			r.W.faultAt(x.at, "refused", fmt.Sprintf("%s refused to %s: %s", x.client.ID, x.what, x.why))
		}
	}
}

// overtakes reports whether a message that its client refused could only have
// overtaken another. While its storage fails a client sends directly, but not
// past a message of the same conversation that it shows as not handed over yet
// (docs/product/message-recovery.md).
func (r *Runner) overtakes(x turndown) bool {
	if !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		return t.what == "storage" && t.client == x.client && t.within(x.asked-time.Second, x.at)
	}) {
		return false
	}
	v := x.client.Look()
	return v != nil && v.Open != nil && slices.ContainsFunc(v.Open.Pending, func(y Row) bool {
		return slices.Contains([]string{"waiting", "sending"}, y.State) || strings.HasPrefix(y.State, "uncertain")
	})
}

// checkRefusals finds messages that a client took and then handed back or gave
// up, although nothing was in their way.
func (r *Runner) checkRefusals(kept map[string]string) {
	for _, s := range r.Sent {
		how := kept[s.Marker]
		if !s.Taken || s.Withdrawn != "" || !(strings.HasPrefix(how, "in the draft") || strings.HasPrefix(how, "failed")) {
			continue
		}
		if strings.HasPrefix(how, "in the draft") && slices.ContainsFunc(r.wanted, func(x wanted) bool { return x.marker == s.Marker }) {
			continue // a client puts it there before it asks for it
		}
		if r.givenUp(s) || r.versions != nil && slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
			return r.versions.declined[x.mutation] && slices.Contains(strings.Fields(x.Marker), s.Marker)
		}) {
			continue
		}
		at := time.Duration(s.At) * time.Microsecond
		if slices.ContainsFunc(r.chats(), func(c *Chat) bool { // it was meant for what the client still showed
			return c.Gone == "cleared" && c.Of == s.Chat && at > c.Born-3*time.Second && at < c.Born+5*time.Second
		}) {
			continue
		}
		if c := r.Chats[s.Chat]; c != nil && c.undone { // sent to the conversation that a crash took back
			continue
		}
		if r.deliverable(r.client(s.Client), at, at+5*time.Second) {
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
