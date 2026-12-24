//go:build dst

package sim

import "fmt"

// long: conversations, job lists and answers that need more than one page.
var _ = Register(&Feature{
	Name:         "long",
	ScriptWeight: 25,
	Script: func(g *generator) string {
		if g.r.one(30) {
			return fmt.Sprintf("jobs %d %d", g.r.in(30, 60), g.r.in(200, 90000))
		}
		return fmt.Sprintf("x%d run 0", g.r.in(20, 90))
	},
	User: []Move{
		{25, func(g *generator, c int) (Step, bool) {
			return Step{Do: "older", On: g.p.Clients[c].ID, Chat: g.open[c], N: g.r.in(1, 3)}, g.open[c] != 0
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"older": func(r *Runner, c *Client, s Step) {
			for range s.N {
				if ok, _ := r.act(c, map[string]any{"do": "load-older"}); !ok {
					return
				}
				r.W.Run(ms2(200), nil)
			}
		},
	},
})
