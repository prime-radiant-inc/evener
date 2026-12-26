//go:build dst

package sim

import (
	"fmt"
	"regexp"
)

var longWork = regexp.MustCompile(`\[x(\d+) (?:run|(?:jobs|crowd) (\d+))|\[jobs (\d+) `)

// long: conversations, job lists and answers that need more than one page.
var _ = Register(&Feature{
	Name:         "long",
	ScriptWeight: 25,
	Script: func(g *generator) string {
		if g.ordered(longWork) > 50 {
			return fmt.Sprintf("x%d run 0", g.r.in(2, 9))
		}
		if g.r.one(30) {
			return fmt.Sprintf("x%d jobs 10 %d", g.r.in(3, 5), g.r.in(200, 90000))
		}
		return fmt.Sprintf("x%d run 0", g.r.in(20, 50))
	},
	Fault: []Move{
		{50, func(g *generator, c int) (Step, bool) { // somebody reads back when it happens, and goes on reading
			chat := g.open[c]
			if chat == 0 {
				return Step{}, false
			}
			r, id := g.r, g.p.Clients[c].ID
			older := Step{Do: "older", On: id, Chat: chat, N: r.in(1, 3)}
			if r.one(70) {
				g.add(older)
				g.at += int64(r.in(0, 100+4*g.p.Slow))
			}
			switch r.n(4) {
			case 0:
				g.add(Step{Do: "kill", On: "hub", For: int64(r.in(1, 4000))})
			case 1:
				g.add(Step{Do: "kill", On: "daemon", Chat: chat})
			case 2:
				g.add(Step{Do: "reload", On: id, Mode: r.pick("close", "crash"), For: int64(r.in(1, 1500))})
			default:
				g.add(Step{Do: "cut", On: id, Mode: r.pick("reset", "silent"), For: int64(r.in(1, 4000))})
			}
			g.at += int64(r.in(0, 6000))
			return older, true
		}},
	},
	User: []Move{
		{25, func(g *generator, c int) (Step, bool) { // somebody has a list of more than one page open, and it is read again
			r, id, chat := g.r, g.p.Clients[c].ID, g.open[c]
			if chat == 0 || g.p.Clients[c].Kind == "ios" || g.ordered(longWork) > 50 {
				return Step{}, false
			}
			g.marker, g.last, g.lastBy = g.marker+1, chat, c
			g.add(Step{Do: "send", On: id, Chat: chat, Text: fmt.Sprintf("m%d [x%d crowd 10 %d] [say]", g.marker, r.in(6, 7), r.in(20000, 60000))})
			g.at += int64(r.in(3000, 8000))
			g.add(Step{Do: "visit", On: id, Chat: chat, Mode: "overview jobs", N: 2})
			for range r.in(1, 3) {
				g.at += int64(r.in(1000, 5000))
				switch r.n(3) {
				case 0:
					g.add(Step{Do: "kill", On: "hub", For: int64(r.in(1, 3000))})
				case 1:
					g.add(Step{Do: "hide", On: id, Mode: r.pick("hidden", "frozen", "offline"), For: int64(r.in(1, 5000))})
				default:
					g.add(Step{Do: "cut", On: id, Mode: r.pick("reset", "silent"), For: int64(r.in(1, 3000))})
				}
			}
			g.at += int64(r.in(1000, 5000))
			return Step{Do: "open", On: id, Chat: chat}, true
		}},
		{25, func(g *generator, c int) (Step, bool) {
			return Step{Do: "older", On: g.p.Clients[c].ID, Chat: g.open[c], N: g.r.in(1, 3)}, g.open[c] != 0
		}},
	},
	Model: map[string]func(t *Round, d directive){
		"crowd": func(t *Round, d directive) { // jobs that all run at the same time
			for i := range d.n {
				t.Tool("shell", map[string]any{"mode": "background", "command": fmt.Sprintf("sleep %.3f; echo done-%s", float64(d.m+i)/1000, t.ID(i))})
			}
		},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"older": func(r *Runner, c *Client, s Step) {
			for range s.N {
				if ok, _ := r.perform(c, map[string]any{"do": "load-older"}); !ok {
					return
				}
				r.W.Run(ms2(200), nil)
			}
		},
	},
})
