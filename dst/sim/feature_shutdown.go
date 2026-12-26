//go:build dst

package sim

import (
	"fmt"
	"slices"
	"syscall"

	"primeradiant.com/evener/dst/kernel"
)

// endings are the files that a daemon writes when something ends or is taken
// over, and what it is asked to do in between.
var endings = []string{"transcript.jsonl$", "transcript.jsonl$", "mutations/", "delegates.jsonl", "jobs.jsonl", ""}

// shutdown: programs are asked to end instead of being killed. That happens to
// a single daemon, or to every program of the machine when it is switched off
// in order. They have a while to put their work away; what still runs then is
// killed. Meanwhile people and models go on, and what a program has taken over
// by then is as good as saved.
var _ = Register(&Feature{
	Name: "shutdown",
	Fault: []Move{
		{80, func(g *generator, c int) (Step, bool) {
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			if r.one(70) {
				g.send(c, chat, r.pick("", "", "queue", "steer"))
				g.at += g.pause() / 2
			}
			g.add(Step{Do: "dismiss", On: "daemon", Chat: chat, For: int64(r.pickInt(50, 1000, 20000, 90000)), When: g.midway()})
			for range r.n(3) {
				g.at += int64(r.n(r.pickInt(5, 60, 600)))
				g.send(c, chat, r.pick("", "queue", "steer"))
			}
			g.at += g.pause()
			return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}, true
		}},
		{40, func(g *generator, c int) (Step, bool) { // while a model talks to its helpers
			r := g.r
			first, n := g.hire(0)
			chat := g.work(c, fmt.Sprintf("crew %d %d 0 %d", first, n, r.in(1000, 6000)))
			g.at += int64(r.in(100, 1500))
			g.marker++
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [follow 0 0 50] [follow 1 0 50] [say]", g.marker)})
			w := &When{On: "daemon", From: "called", Op: r.in(1, 8), File: r.pick("", "transcript.jsonl$", "delegates.jsonl"), After: r.one(70), For: int64(r.in(100, 6000)), Limit: 6000}
			if r.one(60) {
				w.Locks = r.in(1, 1<<r.in(1, 9))
			}
			return Step{Do: "dismiss", On: "daemon", Chat: chat, For: int64(r.pickInt(1000, 20000, 90000)), When: w}, true
		}},
		{40, func(g *generator, c int) (Step, bool) {
			if g.open[c] != 0 && g.r.one(70) {
				g.send(c, g.open[c], g.r.pick("", "queue", "steer"))
				g.at += g.pause() / 2
			}
			return Step{Do: "shutdown", Chat: g.target(), N: g.r.pickInt(50, 1000, 20000), For: g.hold(), When: g.midway()}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"dismiss": func(r *Runner, _ *Client, s Step) {
			chat := r.Chats[s.Chat]
			if chat == nil || !alive(chat.Daemon) {
				return
			}
			p := chat.Daemon
			r.terminate(p, r.step)
			r.later("dismiss", s.For, func() {
				if !p.Exited {
					r.W.K.Kill(p, "did not end in time")
				}
			})
		},
		"shutdown": func(r *Runner, _ *Client, s Step) {
			w := r.W
			if w.Off {
				return
			}
			step := r.step
			w.Off = true
			m := w.K.First()
			for _, p := range m.Procs() {
				if !p.Exited && !w.elsewhere(p) {
					w.K.Signal(p, syscall.SIGTERM)
				}
			}
			r.later("shutdown", int64(s.N), func() {
				m.Sync()
				r.switchOff(false)
				step.did(true)
				r.later("power", s.For, r.switchOn)
			})
		},
	},
})

// midway is a time in which the daemon of a conversation is in the middle of
// putting something away.
func (g *generator) midway() *When {
	if g.r.one(20) {
		return nil
	}
	return &When{On: "daemon", Op: g.r.in(1, 6), File: endings[g.r.n(len(endings))], After: g.r.one(50), For: int64(g.r.in(20, 2000)), Limit: 5000}
}

// elsewhere reports whether a process stands for something that is not on the
// hub's machine: the model, or the device of a person.
func (w *World) elsewhere(p *kernel.Proc) bool {
	return p.Label == "provider" || slices.ContainsFunc(w.Clients, func(c *Client) bool { return c.Proc == p })
}

// switchOff ends everything on the hub's machine at once.
func (r *Runner) switchOff(lazy bool) {
	w := r.W
	for _, c := range w.Clients {
		r.links[c.ID].Down = true
		r.going["down "+c.ID]++
	}
	w.Off = true
	r.cuts = append(r.cuts, cut{"", w.Now().Microseconds()})
	w.K.First().PowerOff(lazy, w.elsewhere)
	r.tookBack(w.K.First())
}

func (r *Runner) switchOn() {
	w := r.W
	w.Off = false
	w.K.First().PowerOn()
	r.vanished = w.Now()
	for _, c := range w.Clients {
		if r.going["down "+c.ID]--; r.going["down "+c.ID] == 0 {
			r.links[c.ID].Heal()
		}
	}
	r.startHub()
}
