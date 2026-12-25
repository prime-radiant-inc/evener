//go:build dst

package sim

// storage: the browser's or phone's own storage fails. What a person sends
// over a healthy connection must still arrive.
var _ = Register(&Feature{
	Name: "storage",
	User: []Move{
		{6, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: "draft", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.text()}, true
		}},
	},
	Fault: []Move{
		{60, func(g *generator, c int) (Step, bool) {
			s := Step{Do: "storage", On: g.p.Clients[c].ID, Mode: g.r.pick("quota", "abort-next-tx", "open", "slow"), For: g.hold()}
			if g.p.Clients[c].Kind == "ios" { // its database is in the app and has no queue
				s.Mode = g.r.pick("quota", "abort-next-tx")
			}
			if s.Mode == "slow" {
				s.N = g.r.in(20, 20000)
			}
			return s, true
		}},
	},
	Settle: func(r *Runner) { // the phone asks the person to save a draft or to bring back a message again
		for _, c := range r.W.Clients {
			if c.Host.Kind == "expo" && c.Running() {
				r.act(c, map[string]any{"do": "press", "label": "Retry saving"})
				r.act(c, map[string]any{"do": "press", "label": "Retry", "beside": "Error code 1"})
			}
		}
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"draft": func(r *Runner, c *Client, s Step) {
			if c == nil || !c.Running() || r.pressAgain(c, false, "") != "" {
				return
			}
			r.act(c, map[string]any{"do": "draft", "text": s.Text})
		},
		"storage": func(r *Runner, c *Client, s Step) {
			if c == nil {
				return
			}
			c.storage(s.Mode, s.N)
			r.later("storage "+s.On, s.For, func() { c.storage("none", 0) })
		},
	},
})
