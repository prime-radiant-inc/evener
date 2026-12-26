//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// moment: people and faults meet a process as it begins to load, first answers,
// falls silent or is gone. Others know of that only a little later, and act on
// what was true before. A program that dies with accepted messages is started
// again without anybody's doing, and may meet all that too.
var _ = Register(&Feature{
	Name: "moment",
	User: []Move{
		{45, func(g *generator, c int) (Step, bool) { return g.meet(c, 20) }},
		{8, func(g *generator, c int) (Step, bool) {
			return Step{Do: g.r.pick("promote", "drain"), On: g.p.Clients[c].ID, Chat: g.open[c], N: g.r.n(3)}, true
		}},
	},
	Fault: []Move{
		{90, func(g *generator, c int) (Step, bool) { return g.meet(c, 65) }},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"retire": func(r *Runner, _ *Client, s Step) { // on the page of the programs that run, as before an update of the machine
			chat := r.Chats[s.Chat]
			if chat == nil || chat.ID == "" {
				return
			}
			step := r.step
			r.call("evener/daemon/list", map[string]any{}, func(outcome string, raw json.RawMessage) {
				var m struct {
					Daemons []struct {
						Identity map[string]any `json:"identity"`
					} `json:"daemons"`
				}
				if outcome != agreed || json.Unmarshal(raw, &m) != nil {
					return
				}
				for _, d := range m.Daemons {
					if ref, _ := d.Identity["ref"].(string); strings.HasSuffix(ref, chat.ID) {
						r.call("evener/daemon/retire", map[string]any{"identity": d.Identity}, step.heard())
						return
					}
				}
			})
		},
		"promote": func(r *Runner, c *Client, s Step) {
			if c == nil {
				return
			}
			if v := c.Look(); v != nil && v.Open != nil && len(v.Open.Pending) > 0 {
				row := v.Open.Pending[s.N%len(v.Open.Pending)]
				r.steered(c, map[string]any{"do": "steer-pending", "key": row.Key}, row)
			}
		},
		"drain": func(r *Runner, c *Client, s Step) {
			if c == nil {
				return
			}
			if v := c.Look(); v != nil && v.Open != nil && len(v.Open.Pending) > 0 {
				r.steered(c, map[string]any{"do": "steer-queue"}, v.Open.Pending...)
			}
		},
	},
})

// steered moves waiting messages into the turn that runs, so that they no
// longer keep their place in the queue.
func (r *Runner) steered(c *Client, action map[string]any, rows ...Row) {
	step := r.step
	done := func(taken bool, _ string) {
		step.did(taken)
		if !taken {
			return
		}
		for _, x := range r.Sent {
			for _, row := range rows {
				if x.Marker == markerOf(row.Text) {
					x.Mode = "steer"
				}
			}
		}
	}
	if taken, why := r.actThen(c, action, done); taken {
		done(taken, why)
	}
}

// meet brings a process to some point of its life and has somebody do
// something just then, or a moment later. With the given chance, in percent,
// that is a fault.
func (g *generator) meet(c, faults int) (Step, bool) {
	r := g.r
	chat, id := g.open[c], g.p.Clients[c].ID
	if chat == 0 {
		return Step{}, false
	}
	away := 0
	for _, s := range g.p.Steps {
		if s.Do != "start" || s.Chat != chat {
			continue
		}
		if r.one(85) { // its daemon is up by then
			g.at = max(g.at, s.At+int64(r.in(1500, 3000)))
		}
		if s.Host == farHost {
			away = 60
		}
	}
	w := &When{On: "daemon", Op: 1, Limit: 8000}
	born := func() { // a process that comes up is found at work already before it is ready
		w.At = r.pick("spawned", "listens", "called")
		if w.At == "called" {
			w.Op = r.in(1, 9)
		}
	}
	gone := func() { w.At = r.pick("dying", "dead", "dead") }
	deed := func() Step { return g.deed(c, chat, faults) }
	switch r.weighted([]int{26, 24, 22, 14, 14, away, 30}) {
	case 0: // a new conversation
		if g.chats >= 4 {
			return Step{}, false
		}
		g.start(c)
		chat = g.chats
		born()
	case 1: // its program is killed
		g.add(Step{Do: "kill", On: "daemon", Chat: chat})
		gone()
	case 2: // somebody goes on after its program is gone
		g.add(Step{Do: "kill", On: "daemon", Chat: chat})
		g.at += int64(r.in(0, 3000))
		g.send(c, chat, r.pick("", "", "queue", "steer"))
		born()
	case 3: // its program ends by itself, because there is nothing left to do
		if r.one(25) {
			g.add(Step{Do: "retire", Chat: chat})
		} else {
			g.add(Step{Do: "archive", On: id, Chat: chat})
			g.add(Step{Do: "open", On: id, Chat: chat})
		}
		gone()
		w.Limit = 150_000
		if r.one(70) { // it is half way through its last few writes
			w = &When{On: "daemon", Op: r.in(1, 12), Quiet: 45_000, After: r.one(30), For: int64(r.in(100, 3000)), Limit: 150_000}
			if r.one(75) {
				w.Locks, w.Any = r.in(1, 2<<r.in(1, 7)), r.one(50)
			}
		}
	case 5: // the machines lose each other
		if w.On = r.pick("ssh", "ssh", farHost); r.one(50) {
			g.add(Step{Do: "far-hub", Mode: r.pick("kill", "term"), For: int64(r.in(1, 3000))})
		} else {
			g.add(Step{Do: "cut", On: "ssh", Mode: r.pick(cuts...), For: int64(r.in(1, 3000))})
		}
		if gone(); r.one(35) {
			born()
		}
	case 6: // it dies with work that it has taken, and is started again for that while people go on
		g.marker++
		g.add(Step{Do: "send", On: id, Chat: chat, Text: fmt.Sprintf("m%d [run %d] [say]", g.marker, r.in(200, 6000))})
		for range r.n(3) {
			g.at += int64(r.in(0, 400))
			g.send(c, chat, r.pick("queue", "queue", "steer", ""))
		}
		g.at += int64(r.in(50, 3000))
		if r.one(25) { // nobody sees it die
			g.add(Step{Do: "kill", On: "hub", For: int64(r.in(100, 6000))})
			g.at += int64(r.pickInt(0, r.in(0, 1000)))
		}
		g.add(Step{Do: "kill", On: "daemon", Chat: chat})
		if born(); r.one(30) {
			gone()
		}
		deed = func() Step {
			switch r.weighted([]int{40, 18, 12, 15, 10, 5}) {
			case 1:
				return Step{Do: "kill", On: "daemon", Chat: chat}
			case 2:
				return Step{Do: "stop", On: id, Chat: chat}
			case 3:
				g.last, g.lastBy = chat, c
				return Step{Do: "send", On: id, Chat: chat, Text: g.text(), Mode: r.pick("", "queue", "steer")}
			case 4:
				return Step{Do: "kill", On: "hub", For: int64(r.in(1, 3000))}
			case 5:
				return Step{Do: "retire", Chat: chat}
			}
			return g.deed(c, chat, 30)
		}
	default: // the hub comes back
		g.add(Step{Do: r.pick("kill", "term"), On: "hub", For: int64(r.in(1, 2000))})
		w.On = "hub"
		if born(); r.one(30) {
			gone()
		}
	}
	if w.At != "" {
		w.For = int64(r.pickInt(0, r.in(0, 5), r.in(0, 60), r.in(0, 900)))
	}
	s := deed()
	s.When, s.Chat = w, chat
	for range r.pickInt(0, 0, 1, 2) {
		g.add(s)
		g.at += int64(r.pickInt(0, r.in(0, 5), r.in(0, 60), r.in(0, 900)))
		s = deed()
	}
	if r.one(30) { // whatever comes of it shows in peace
		g.rest = int64(r.in(10_000, 45_000))
	}
	return s, true
}

// deed is one thing that somebody does to a conversation, or, with the given
// chance, that breaks.
func (g *generator) deed(c, chat, faults int) Step {
	r := g.r
	id := g.p.Clients[c].ID
	fault := r.one(faults)
	if s, ok := g.borrow(c, fault); ok {
		return s
	}
	if fault {
		short := int64(r.pickInt(r.in(1, 300), r.in(300, 6000)))
		switch r.weighted([]int{36, 12, 10, 8, 20, 14}) {
		case 0:
			return Step{Do: "cut", On: id, Mode: r.pick(cuts...), For: short}
		case 1:
			return Step{Do: "reload", On: id, Mode: r.pick("close", "crash"), For: short}
		case 2:
			return Step{Do: "hide", On: id, Mode: r.pick("frozen", "offline"), For: short}
		case 3:
			return Step{Do: "stall", On: r.pick(id, "daemons"), For: short}
		case 4:
			return Step{Do: "kill", On: "daemon", Chat: chat}
		}
		return Step{Do: "kill", On: "hub", For: short}
	}
	if d := r.n(len(g.p.Clients)); g.open[d] == chat { // whoever looks at it
		id = g.p.Clients[d].ID
	}
	switch r.weighted([]int{34, 14, 10, 6, 6, 9, 6, 5, 5, 5}) {
	case 0, 1, 2:
		g.last, g.lastBy = chat, c
		return Step{Do: "send", On: id, Chat: chat, Text: g.text(), Mode: r.pick("", "", "queue", "steer")}
	case 3:
		return Step{Do: "promote", On: id, Chat: chat, N: r.n(3)}
	case 4:
		return Step{Do: "drain", On: id, Chat: chat}
	case 5:
		return Step{Do: "stop", On: id, Chat: chat}
	case 6:
		return Step{Do: "rename", On: id, Chat: chat, Text: fmt.Sprintf("title %d", r.n(1000))}
	case 7:
		return Step{Do: "answer", On: id, Chat: chat, N: r.n(2)}
	case 8:
		return Step{Do: "edit", On: id, Chat: chat, Text: g.text()}
	}
	return Step{Do: "archive", On: id, Chat: chat}
}

// borrow makes a step of the other features of the plan, with the chance that
// their weights give them.
func (g *generator) borrow(c int, fault bool) (Step, bool) {
	all := g.features
	defer func() { g.features = all }()
	g.features = slices.DeleteFunc(slices.Clone(all), func(f *Feature) bool { return f.Name == "moment" })
	m := g.choose(func(f *Feature) []Move {
		if fault {
			return f.Fault
		}
		return f.User
	})
	if m == nil {
		return Step{}, false
	}
	return m.Make(g, c)
}
