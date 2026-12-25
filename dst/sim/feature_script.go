//go:build dst

package sim

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// script: a program that somebody wrote uses the hub as well. It says all it
// has to say in one go, without waiting for answers. One connection is one
// line of thought: what it asks for happens in the order in which it asked.
var _ = Register(&Feature{
	Name: "script",
	User: []Move{
		{40, func(g *generator, c int) (Step, bool) {
			chat := g.open[c]
			if chat == 0 {
				return Step{}, false
			}
			var lines []string
			if g.r.one(65) {
				lines = append(lines, "start "+g.text())
			}
			for range g.r.in(1, 5) {
				switch g.r.weighted([]int{30, 30, 25, 6}) {
				case 0:
					lines = append(lines, "queue "+g.text())
				case 1:
					lines = append(lines, "steer "+g.text())
				case 2:
					lines = append(lines, fmt.Sprintf("title title %d", g.r.n(1000)))
				case 3:
					lines = append(lines, "stop")
				}
			}
			return Step{Do: "script", Chat: chat, Text: strings.Join(lines, "\n")}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"script": func(r *Runner, _ *Client, s Step) {
			if chat := r.Chats[s.Chat]; chat != nil && chat.ID != "" {
				r.recite(chat, strings.Split(s.Text, "\n"))
			}
		},
	},
	Check: func(r *Runner, e *Evidence) { r.checkRecitals(e) },
})

// line is one request of a script.
type line struct {
	verb, rest string
	said       *Submission
	outcome    string
}

// recital is what a script asked for on one connection.
type recital struct {
	chat  *Chat
	at    time.Duration
	lines []*line
}

var lineMethods = map[string]string{
	"start": "turn/start", "queue": "turn/queue", "steer": "turn/steer", "title": "evener/thread/name/set", "stop": "turn/interrupt",
}

// recite asks for things about a conversation without waiting in between.
func (r *Runner) recite(chat *Chat, lines []string) {
	w := r.W
	x := &recital{chat: chat, at: w.Now()}
	r.recitals = append(r.recitals, x)
	var demands []demand
	for i, text := range lines {
		l := &line{outcome: unknown}
		l.verb, l.rest, _ = strings.Cut(text, " ")
		params := map[string]any{"ref": r.refOf(chat)}
		switch l.verb {
		case "title":
			params["name"] = l.rest
		default:
			params["clientMutationId"], params["expectedInstanceId"] = fmt.Sprintf("script-%d-%d", len(r.recitals), i), chat.ID
			if l.verb == "stop" {
				r.asked = append(r.asked, End{chat.ID, w.Now().Microseconds(), "stopped", chat})
			} else {
				params["input"] = inputOf(l.rest)
				l.said = &Submission{Marker: markerOf(l.rest), Client: "peer", Chat: chat.Slot, Mode: l.verb, At: w.Now().Microseconds(), text: l.rest}
				r.Sent = append(r.Sent, l.said)
			}
		}
		x.lines = append(x.lines, l)
		demands = append(demands, demand{lineMethods[l.verb], params})
	}
	r.talk(demands, func(i int, end reply) {
		l := x.lines[i]
		l.outcome = end.outcome
		if l.said != nil {
			l.said.Taken, l.said.Why = l.outcome == agreed, cmp.Or(end.why, l.outcome)
		}
		if l.verb == "stop" { // it can have met what a line before it began
			r.asked = append(r.asked, End{chat.ID, w.Now().Microseconds(), "stopped", chat})
		}
		if l.verb == "stop" && l.outcome == agreed {
			r.Ends = append(r.Ends, End{chat.ID, x.at.Microseconds(), "stopped", chat})
		}
		w.K.Trace.Note("script", l.verb, markerOf(l.rest)+" "+l.outcome)
	})
	more := false // it asked for more after its last Stop
	for _, l := range x.lines {
		more = l.said != nil || more && l.verb != "stop"
	}
	if more && r.peer != nil {
		r.peer.wrote = append(r.peer.wrote, w.Now())
	}
}

// checkRecitals compares the order in which things happened with the order in
// which a script asked for them.
func (r *Runner) checkRecitals(e *Evidence) {
	for i, x := range r.recitals {
		id := fmt.Sprintf("script %d", i+1)
		place, turn, rec := map[string]int{}, map[string]string{}, e.Records[x.chat.Slot]
		if rec == nil {
			continue
		}
		for n, entry := range rec.Entries {
			if entry.Kind == "USER_INPUT" || entry.Kind == "STEERING" {
				for _, m := range markersIn(entry.Text) {
					place[m], turn[m] = n+1, entry.Turn
				}
			}
		}
		var last, first *line
		for _, l := range x.lines {
			if l.verb == "stop" { // what waits is held, and what comes later may go first
				last, first = nil, nil
			}
			if l.said == nil || l.outcome != agreed || place[l.said.Marker] == 0 {
				continue
			}
			if l.verb == "start" { // it runs after what was queued before it, unless a Stop came in between
				if last != nil && place[last.said.Marker] > place[l.said.Marker] && !r.stoppedBetween(x.chat.Slot, last.said.At, l.said.At+1e6) {
					r.W.fault("order", fmt.Sprintf("%s queued %s before it started %s, but they ran the other way round", id, last.said.Marker, l.said.Marker))
				}
				first = l
			} else if first != nil && place[first.said.Marker] > place[l.said.Marker] && !x.joined(turn, l) {
				r.W.fault("order", fmt.Sprintf("%s started %s before it had %s, but they ran the other way round", id, first.said.Marker, l.said.Marker))
			}
			if l.verb != "queue" {
				continue
			}
			if last != nil && place[last.said.Marker] > place[l.said.Marker] {
				r.W.fault("order", fmt.Sprintf("%s queued %s before %s, but they ran the other way round", id, last.said.Marker, l.said.Marker))
			}
			last = l
		}
	}
	r.checkTitles(e)
}

// joined reports whether a message went into a turn that began with somebody
// else's.
func (x *recital) joined(turn map[string]string, l *line) bool {
	for m, t := range turn {
		if t == turn[l.said.Marker] && !slices.ContainsFunc(x.lines, func(l *line) bool { return l.said != nil && l.said.Marker == m }) {
			return true
		}
	}
	return false
}

// checkTitles compares the names of conversations with what a script called
// them last, if nobody else named them since.
func (r *Runner) checkTitles(e *Evidence) {
	for i, x := range r.recitals {
		var named []*line
		for _, l := range x.lines {
			if l.verb == "title" {
				named = append(named, l)
			}
		}
		if len(named) == 0 || slices.ContainsFunc(named, func(l *line) bool { return l.outcome != agreed }) || r.namedSince(x) {
			continue
		}
		last := named[len(named)-1].rest
		for id, p := range e.Shown[x.chat.Slot] {
			if strings.HasPrefix(id, "fresh-") && p.Title != last {
				r.W.fault("order", fmt.Sprintf("script %d called chat %d %q in the end, but its name is %q", i+1, x.chat.Slot, last, p.Title))
			}
		}
	}
}

// namedSince reports whether somebody named the conversation at the time of a
// script or later, other than the script itself.
func (r *Runner) namedSince(x *recital) bool {
	ref := r.refOf(x.chat) // it outlives a Clear, the conversation's id does not
	address := ref[strings.LastIndex(ref, ":")+1:]
	return slices.ContainsFunc(r.W.Decided, func(d *Decision) bool {
		return d.What == "title" && (d.Of == x.chat.ID || d.Of == address) && !d.No && (d.At == 0 || d.At > x.at) &&
			!(d.Client == "peer" && slices.ContainsFunc(x.lines, func(l *line) bool { return l.rest == d.Value }))
	})
}
