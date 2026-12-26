//go:build dst

package sim

import (
	"fmt"
	"slices"
	"strings"
)

// lone: one message in an otherwise quiet installation, perhaps with others
// that wait behind it, and one more thing: a fault, or something that somebody
// does. It comes at any one of the writes that the message causes. In plans
// with more in them the same thing mostly finds nothing half done, or what it
// does is hidden behind the next one. With the flag -sweep such a plan is taken
// once for every write there is.
var _ = Register(&Feature{Name: "lone"})

func (g *generator) lone() {
	r := g.r
	g.races = 0
	if r.one(80) {
		g.p.Clients, g.open = g.p.Clients[:1], g.open[:1]
	}
	g.at = int64(r.in(0, 300))
	on, early := r.pick("daemon", "daemon", "hub"), r.one(15)
	if early { // the fault meets the start of the conversation
		g.chats++
		g.add(g.alone("hub"))
		g.chats--
		g.start(0)
	} else {
		g.start(0)
		g.at += int64(r.in(1500, 5000))
		f := g.alone(on)
		if f.When == nil {
			g.add(f)
		}
		g.at++
		g.send(0, 1, "")
		for range r.weighted([]int{50, 35, 15}) {
			g.at += int64(r.in(0, 60))
			g.send(0, 1, r.pick("queue", "queue", ""))
		}
		if f.When != nil {
			g.at++
			g.add(f)
		}
	}
	if r.one(40) { // something else that the person does meanwhile
		g.at += int64(r.in(0, 900))
		id := g.p.Clients[0].ID
		switch r.n(4) {
		case 0:
			g.add(Step{Do: "stop", On: id, Chat: 1})
		case 1:
			g.send(0, 1, "steer")
		default:
			g.send(0, 1, "queue")
		}
	}
	if r.one(50) {
		g.at += int64(r.in(2000, 40000))
		g.send(0, 1, "")
	}
}

// alone makes the one thing that a plan is about.
func (g *generator) alone(on string) Step {
	r := g.r
	s := Step{On: on, N: r.in(1, 40<<r.n(3))}
	if on == "daemon" {
		s.Chat = 1
	}
	if r.one(50) { // files that are seldom written get their share
		s.Text, s.N = g.fileOf(on), r.in(1, 12)
	}
	switch r.weighted([]int{25, 25, 10, 40}) {
	case 0:
		s.Do, s.Mode, s.For = "crash", r.pick("before", "during", "after"), g.hold()
	case 1:
		s.Do, s.Mode, s.For = "fail", r.pick("io", "io", "space"), int64(r.pickInt(0, 0, 300, 5000))
	case 2:
		w := &When{On: on, Op: s.N, File: s.Text, After: r.one(50), For: 1, Limit: 8000}
		s = Step{Do: "cut", On: g.p.Clients[0].ID, Mode: r.pick("reset", "silent"), For: g.hold(), When: w}
		if on == "daemon" {
			s.Chat = 1
		}
	default:
		w := &When{On: on, Op: s.N, File: s.Text, After: r.one(50), For: int64(r.in(20, 1500)), Limit: 8000}
		if r.one(50) {
			w = g.brink("said")
		}
		s = g.press(r.pick(g.p.Clients[0].ID, g.p.Clients[0].ID, scripted), 1, r.pick("stop", "stop", "steer", "queue", "send", "answer"), w)
	}
	return s
}

// press is something that a client or the program does in a conversation once w
// has come.
func (g *generator) press(on string, chat int, do string, w *When) Step {
	s := Step{At: g.at, Do: do, On: on, Chat: chat, When: w}
	switch do {
	case "send", "queue", "steer":
		g.marker++
		s.Do, s.Mode, s.Text = "send", strings.TrimSuffix(do, "send"), fmt.Sprintf("m%d [say]", g.marker)
	}
	return s
}

// lonely returns the step of a plan that waits for a certain write, message to
// a client or point in the life of a process, or nil.
func (p *Plan) lonely() *Step {
	i := slices.IndexFunc(p.Steps, func(s Step) bool {
		if s.When == nil {
			return s.Do == "crash" || s.Do == "fail"
		}
		return s.When.Op > 0
	})
	if i < 0 {
		return nil
	}
	return &p.Steps[i]
}

// atWrite returns the plan with its fault at the n-th write, and false if none
// of its steps waits for a write.
func (p Plan) atWrite(n int) (Plan, bool) {
	p.Steps = slices.Clone(p.Steps)
	s := p.lonely()
	if s == nil {
		return p, false
	}
	if s.When != nil {
		w := *s.When
		w.Op, s.When = n, &w
	} else {
		s.N = n
	}
	return p, true
}

// write is the number of the write that the fault of the plan waits for, or 0.
func (p Plan) write() int {
	switch s := p.lonely(); {
	case s == nil:
		return 0
	case s.When != nil:
		return s.When.Op
	default:
		return s.N
	}
}
