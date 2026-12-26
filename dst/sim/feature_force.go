//go:build dst

package sim

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// force: a person ends the program of a conversation by force, as its menu
// offers at any moment: while the program starts, folds the history, runs
// commands or has helpers at work, also while the disk is slow or takes
// nothing. What is saved stays. The program runs again when somebody writes to
// the conversation or resumes it, and never by itself: a person ended it.
var _ = Register(&Feature{
	Name: "force",
	User: []Move{
		{15, func(g *generator, c int) (Step, bool) { // whatever goes on there just now
			return g.endByForce(c, g.open[c], nil), g.open[c] != 0
		}},
		{40, func(g *generator, c int) (Step, bool) {
			r := g.r
			kind := r.pick("jobs", "helpers", "messages", "history")
			chat, from := g.open[c], "called"
			switch kind {
			case "jobs":
				chat, from = g.work(c, fmt.Sprintf("jobs %d %d", r.in(1, 4), r.in(200, 20000))), "exit"
			case "helpers":
				chat, from = g.work(c, r.pick(treeWork(g), unfinished(g))), "helper"
			case "messages":
				if chat == 0 {
					return Step{}, false
				}
				for range r.in(1, 3) {
					g.send(c, chat, r.pick("", "queue", "steer"))
					g.at += int64(r.n(r.pickInt(5, 60, 600)))
				}
				from = r.pick("said", "called")
			case "history":
				if chat == 0 {
					return Step{}, false
				}
				g.add(Step{Do: "compact", On: g.p.Clients[c].ID, Chat: chat})
			}
			if r.one(30) {
				g.at += g.pause()
				return g.endByForce(c, chat, nil), true
			}
			return g.endByForce(c, chat, g.brink(r.pick(from, from, "called"))), true
		}},
		{20, func(g *generator, c int) (Step, bool) { // it was over, and has just begun to start again
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			switch r.n(3) {
			case 0:
				g.add(Step{Do: "kill", On: "daemon", Chat: chat})
			case 1:
				g.add(Step{Do: "end", On: g.p.Clients[c].ID, Chat: chat})
			default:
				g.add(Step{Do: "force", On: g.p.Clients[c].ID, Chat: chat})
			}
			g.at += int64(r.in(20, 4000))
			if r.one(70) {
				g.send(c, chat, "")
			} else {
				g.add(Step{Do: "resume", On: g.p.Clients[c].ID, Chat: chat})
			}
			return g.endByForce(c, chat, &When{On: "daemon", At: r.pick("spawned", "listens", "called"), Op: 1, For: int64(r.n(r.pickInt(3, 100, 1500))), Limit: 8000}), true
		}},
	},
	Fault: []Move{
		{25, func(g *generator, c int) (Step, bool) { // the disk is in the way of the program, or of the hub that writes down what a person wanted
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			file := r.pick("recovery/", "recovery/", "transcript.jsonl$", "delegates.jsonl", "mutations/")
			switch r.n(4) {
			case 0:
				g.add(Step{Do: "full", For: int64(r.in(500, 8000))})
			case 1:
				g.add(Step{Do: "slowfile", Text: file, Mode: r.pick("write", "sync"), N: r.in(50, 3000), For: int64(r.in(2000, 20000))})
			case 2:
				g.add(Step{Do: "badfile", Text: file, Mode: r.pick("write", "sync", "replace"), N: r.n(r.pickInt(1, 1000)), For: int64(r.in(500, 8000))})
			default: // or the hub ends while it does that
				g.add(Step{Do: "crash", On: "hub", Text: "recovery/", N: r.in(1, 8), Mode: r.pick("before", "during", "after")})
			}
			if r.one(60) {
				g.send(c, chat, r.pick("", "queue"))
				g.at += g.pause() / 2
			}
			g.add(Step{Do: "force", On: g.p.Clients[c].ID, Chat: chat})
			g.at += int64(r.in(1000, 10000)) // it may not have worked, and the person presses once more
			return g.endByForce(c, chat, nil), true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"force": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{}, "evener/thread/forceStop", map[string]any{"ref": nil})
		},
		"resume": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{}, "thread/resume", map[string]any{"ref": nil})
		},
	},
	Settle: (*Runner).learn,
	Check:  func(r *Runner, _ *Evidence) { r.checkForced() },
})

// endByForce has somebody end the program of a conversation, now and then
// while somebody else does something with it, and then leaves it alone, writes
// to it or resumes it, from any client. It returns the last of these steps.
func (g *generator) endByForce(c, chat int, when *When) Step {
	r := g.r
	anybody := func() int { return r.n(len(g.p.Clients)) }
	s := Step{Do: "force", On: g.p.Clients[c].ID, Chat: chat, When: when}
	if chat == 0 {
		return s
	}
	if r.one(25) {
		g.add(s)
		g.at += int64(r.n(r.pickInt(5, 50, 500)))
		s = Step{Do: r.pick("force", "stop", "end", "resume"), On: g.p.Clients[anybody()].ID, Chat: chat}
		if r.one(40) {
			g.marker++
			s = Step{Do: "send", On: s.On, Chat: chat, Text: fmt.Sprintf("m%d [say]", g.marker), Mode: r.pick("", "queue", "steer")}
		}
	}
	next := r.weighted([]int{30, 40, 30})
	if next == 0 { // nobody needs it for some time
		g.rest = int64(r.in(2000, 60000))
		return s
	}
	g.add(s)
	g.at += int64(r.n(r.pickInt(20, 1000, 15000)))
	if next == 1 {
		return Step{Do: "send", On: g.p.Clients[anybody()].ID, Chat: chat, Text: g.text()}
	}
	return Step{Do: "resume", On: g.p.Clients[anybody()].ID, Chat: chat}
}

// forced is a program that a person has ended by force: what it worked on, and
// when the hub was asked and said that it is done.
type forced struct {
	chat        *Chat
	session, by string
	asked, done time.Duration
}

// endedByForce hears that the hub has ended the program of a conversation.
func (r *Runner) endedByForce(chat *Chat, from ask) {
	f := forced{chat: chat, session: chat.ID, by: from.client, asked: time.Duration(from.at) * time.Microsecond, done: r.W.Now()}
	r.Ends = append(r.Ends, End{chat.ID, from.at, "ended", chat, ""})
	r.forced = append(r.forced, f)
	r.excuses = append(r.excuses, regexp.MustCompile(fmt.Sprintf(fenced, regexp.QuoteMeta(chat.ID))))
	for _, p := range chat.daemons {
		if !p.Exited && !p.Ending && r.since(p) < f.asked {
			r.W.fault("unheeded", fmt.Sprintf("the hub told %s that chat %d is ended by force, but %s goes on", f.by, chat.Slot, p.Label))
		}
	}
}

// fenced is how the hub's own start of a session with messages to run is
// turned down after a person ended its program.
const fenced = `^\[hub\] a crashed session could not be restarted .*%s.*session recovery (changed before resume|requires a fresh explicit)`

// heldByForce reports when somebody ended the program of a conversation by
// force, if it has not run again since. The session then keeps what was on its
// way to it until a person has it go on (docs/product/message-recovery.md).
func (r *Runner) heldByForce(c *Chat) (time.Duration, bool) {
	for _, f := range slices.Backward(r.forced) {
		if f.chat == c {
			return f.done, !slices.ContainsFunc(c.daemons, func(p *kernel.Proc) bool { return r.since(p) >= f.done })
		}
	}
	return 0, false
}

// keptByForce reports whether a message, by its markers, was sent before the
// program of its conversation was ended by force and waits until that goes on.
func (r *Runner) keptByForce(c *Chat, markers []string) bool {
	ended, held := r.heldByForce(c)
	return held && slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return slices.Contains(markers, s.Marker) && time.Duration(s.At)*time.Microsecond < ended
	})
}

// metForce reports whether the hub refused something because somebody had
// ended the program of the conversation by force. It takes nothing that a client
// sent before that, also when the conversation goes on, and until then nothing
// but what has it go on (docs/product/message-recovery.md).
func (r *Runner) metForce(x Refusal) bool {
	c := r.chatOf(x.Thread)
	first, at := time.Duration(x.First)*time.Microsecond, time.Duration(x.At)*time.Microsecond
	return slices.ContainsFunc(r.forced, func(f forced) bool {
		return f.chat == c && at >= f.asked && (first < f.done || !slices.Contains(goingOn, x.Method) &&
			!slices.ContainsFunc(c.daemons, func(p *kernel.Proc) bool { return r.since(p) >= f.done && r.since(p) <= at }))
	})
}

// givenUp reports whether a message came back to the person because the program
// that it was for, or that it was about to start, was ended by force.
func (r *Runner) givenUp(s *Submission) bool {
	return slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
		return r.metForce(x) && (slices.Contains(strings.Fields(x.Marker), s.Marker) ||
			x.Method == "thread/resume" && x.Client == s.Client && x.First >= s.At && r.chatOf(x.Thread) == r.Chats[s.Chat])
	})
}

// goingOn are the requests with which somebody has a conversation go on whose
// program is ended.
var goingOn = []string{"turn/start", "thread/resume"}

// checkForced finds conversations that went on by themselves after a person had
// ended them by force, and presses that did nothing though all was well.
func (r *Runner) checkForced() {
	for _, f := range r.forced {
		for _, p := range f.chat.daemons {
			at := r.since(p)
			if at < f.done || !slices.Contains(p.Argv, f.session) {
				continue
			}
			woken := slices.ContainsFunc(r.W.wakes, func(x ask) bool {
				chat := r.chatOf(x.thread)
				return chat == f.chat && x.at >= f.asked.Microseconds() && x.at <= at.Microseconds()
			})
			if !woken {
				r.W.faultAt(at, "unheeded", fmt.Sprintf("%s ended chat %d by force at %v, and at %v it started again though nobody had asked for it", f.by, f.chat.Slot, f.done, at))
			}
			break // what happens from then on somebody wanted
		}
	}
	for _, x := range r.W.Refusals {
		asked, at := time.Duration(x.Asked)*time.Microsecond, time.Duration(x.At)*time.Microsecond
		chat := r.chatOf(x.Thread)
		if x.Method != "evener/thread/forceStop" || chat == nil || !r.calm(asked, 10*time.Second, at-asked) {
			continue
		}
		if slices.ContainsFunc(chat.daemons, func(p *kernel.Proc) bool {
			return r.since(p) < asked-5*time.Second && (!p.Exited && !p.Ending || p.Fell.Sub(r.W.Start) > at)
		}) {
			r.W.faultAt(at, "refused", fmt.Sprintf("the hub did not end chat %d by force for %s: %s", chat.Slot, x.Client, x.Message))
		}
	}
}

// since is when a process began.
func (r *Runner) since(p *kernel.Proc) time.Duration {
	return time.Unix(0, p.Start).Sub(r.W.Start)
}
