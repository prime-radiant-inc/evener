//go:build dst

package sim

import "slices"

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
		{40, func(g *generator, c int) (Step, bool) { // a message goes out past the storage, and the connection is gone before its answer
			if g.open[c] == 0 {
				return Step{}, false
			}
			r, id, chat := g.r, g.p.Clients[c].ID, g.open[c]
			fails := Step{Do: "storage", On: id, Mode: r.pick("quota", "quota", "abort-next-tx", "open"), For: int64(r.in(3000, 60000))}
			if fails.Mode == "open" && g.p.Clients[c].Kind == "ios" { // its database is in the app and is always open
				fails.Mode = "quota"
			}
			g.add(fails)
			g.at += int64(r.in(0, 500))
			g.send(c, chat, r.pick("", "", "queue", "steer"))
			s := Step{Do: "cut", On: id, Chat: chat, Mode: r.pick("reset", "silent"), For: int64(r.in(1, 1500))}
			if r.one(75) {
				s.When = &When{On: r.pick("daemon", "daemon", "hub"), Op: r.in(1, 8), After: r.one(50), For: int64(r.in(1, 400)), Limit: 1500}
			} else {
				g.at += int64(r.in(0, 40+2*g.p.Slow))
			}
			return s, true
		}},
		{60, func(g *generator, c int) (Step, bool) { return g.storageFails(c), true }},
		{40, func(g *generator, c int) (Step, bool) { // it fails in the middle of something
			if g.open[c] == 0 {
				return Step{}, false
			}
			r, chat := g.r, g.open[c]
			fails := Step{Do: "storage", On: g.p.Clients[c].ID, Mode: r.pick("quota", "abort-next-tx", "abort-next-tx"), N: r.in(0, 12), For: int64(r.in(500, 20000))}
			if r.one(50) { // once and again, each time a little earlier or later in what the Stop has to keep
				for n := r.in(1, 3); ; n-- {
					stop, _ := g.stopInList(c)
					fails.Mode, fails.N, fails.For = r.pick("quota", "open", "abort-next-tx", "abort-next-tx", "abort-next-tx"), r.in(0, 9), int64(r.in(500, 4000))
					switch kind := g.p.Clients[c].Kind; {
					case fails.Mode != "open":
					case kind == "ios":
						fails.Mode = "quota"
					case kind == "expo": // reading counts as well
						fails.N = r.in(0, 30)
					default:
						fails.N = 0
					}
					g.add(fails)
					if n == 1 {
						return stop, true
					}
					g.add(stop)
					g.at += fails.For + int64(r.in(500, 3000))
					g.open[c] = chat
					g.add(Step{Do: "open", On: fails.On, Chat: chat})
					g.at += int64(r.in(200, 1000))
				}
			}
			g.add(fails)
			g.send(c, g.open[c], r.pick("", "queue", "steer"))
			g.at += int64(r.in(0, 300))
			return Step{Do: "stop", On: fails.On, Chat: g.last}, true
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
			text, _ := attachments(s.Text)
			r.act(c, map[string]any{"do": "draft", "text": text})
		},
		"storage": func(r *Runner, c *Client, s Step) {
			if c == nil || c.Host.Kind == "ios" && s.Mode != "quota" && s.Mode != "abort-next-tx" { // its host has no other faults
				return
			}
			ms, after := 0, s.N
			if s.Mode == "slow" {
				ms, after = s.N, 0
			}
			c.storage(s.Mode, ms, after)
			what := "storage "
			if s.Mode == "locked" { // what the app itself saves goes on
				what = "key store "
			}
			r.later(what+s.On, s.For, func() { c.storage("none", 0, 0) })
		},
	},
})

// storageFails lets the storage of a client fail for a while.
func (g *generator) storageFails(c int) Step {
	kind := g.p.Clients[c].Kind
	s := Step{Do: "storage", On: g.p.Clients[c].ID, Mode: g.r.pick("quota", "abort-next-tx", "open", "slow"), For: g.hold()}
	if kind == "ios" { // its database is in the app and has no queue
		s.Mode = g.r.pick("quota", "abort-next-tx")
	}
	if s.Mode == "slow" {
		s.N = g.r.in(20, 20000)
	}
	return s
}

// keysShut has a phone, now and then as its app comes back, not open its key
// store yet: it is not unlocked, and the app needs the token.
func (p *Plan) keysShut(r *rng) {
	phone := map[string]bool{}
	for _, c := range p.Clients {
		phone[c.ID] = c.Kind == "expo"
	}
	for i := len(p.Steps) - 1; i >= 0; i-- {
		s := p.Steps[i]
		away := s.Do == "reload" || s.Do == "hide" && (s.Mode == "hidden" || s.Mode == "frozen")
		if !phone[s.On] || !away || s.For <= 0 || !r.one(10) {
			continue
		}
		shut := Step{At: max(s.At, s.At+s.For+int64(r.in(-400, 100))), Do: "storage", On: s.On, Mode: "locked", For: int64(r.in(500, 20000))}
		at := i + 1
		for at < len(p.Steps) && p.Steps[at].At <= shut.At {
			at++
		}
		p.Steps = slices.Insert(p.Steps, at, shut)
	}
}
