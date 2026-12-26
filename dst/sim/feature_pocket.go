//go:build dst

package sim

import "fmt"

// pocket: a phone goes into a pocket in the middle of something. The system
// suspends the app for minutes or hours, or ends it between two of its writes;
// messages are written where there is no network; and the same question waits
// on two phones.
var _ = Register(&Feature{
	Name: "pocket",
	User: []Move{
		{30, func(g *generator, c int) (Step, bool) { // suspended in the middle of a send, and awake again with dead connections
			if !g.onPhone(c) {
				return Step{}, false
			}
			id := g.p.Clients[c].ID
			for range g.r.in(1, 3) {
				g.say(c, g.r.pick("", "", "queue", "steer"))
				g.at += int64(g.r.in(0, 3))
			}
			asleep := g.r.span(20_000, 3_600_000)
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "hide", On: id, Chat: g.open[c], Mode: "frozen", For: asleep})
			if g.r.one(40) { // the connections die on the way, and nobody tells the phone
				g.p.Steps = append(g.p.Steps, Step{At: g.at + int64(g.r.in(0, 50)), Do: "cut", On: id, Mode: "silent", For: asleep / 2})
			}
			if g.r.one(50) {
				do := Step{At: g.at + asleep/3, Do: "restart", On: "hub"}
				if g.r.one(50) {
					do = Step{At: do.At, Do: "kill", On: "daemon", Chat: g.open[c]}
				}
				g.p.Steps = append(g.p.Steps, do)
			}
			g.at += asleep + int64(g.r.in(0, 400))
			return Step{Do: "send", On: id, Chat: g.open[c], Text: g.short()}, true
		}},
		{30, func(g *generator, c int) (Step, bool) { // ended between two writes of the app
			if !g.onPhone(c) {
				return Step{}, false
			}
			id := g.p.Clients[c].ID
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "arm", On: id, N: g.r.in(0, 12), For: g.hold()})
			if g.r.one(50) {
				return Step{Do: g.r.pick("remove", "edit", "stop", "answer"), On: id, Chat: g.open[c], Text: g.short()}, true
			}
			return Step{Do: "send", On: id, Chat: g.open[c], Text: g.short(), Mode: g.r.pick("", "", "queue", "steer")}, true
		}},
		{30, func(g *generator, c int) (Step, bool) { // several messages without a network, while the hub starts again
			if !g.onPhone(c) {
				return Step{}, false
			}
			id := g.p.Clients[c].ID
			away := g.r.span(3_000, 600_000)
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "hide", On: id, Chat: g.open[c], Mode: "offline", For: away})
			part := away / 8
			for range g.r.in(2, 5) {
				g.at += g.r.span(1, int(part))
				g.say(c, g.r.pick("", "", "queue", "steer"))
			}
			if g.r.one(65) {
				g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "restart", On: "hub"})
			} else {
				g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "kill", On: "daemon", Chat: g.open[c]})
			}
			if g.r.one(30) { // and the app is ended before the network is back
				g.p.Steps = append(g.p.Steps, Step{At: g.at + part/2, Do: "reload", On: id, Mode: "crash", For: part / 2})
			}
			g.at += away - part
			return Step{Do: "send", On: id, Chat: g.open[c], Text: g.short()}, true
		}},
		{30, func(g *generator, c int) (Step, bool) { // one question, two people
			d := g.r.n(len(g.p.Clients))
			if g.open[c] == 0 || d == c {
				return Step{}, false
			}
			chat := g.open[c]
			g.marker++
			g.last, g.lastBy = chat, c
			g.p.Steps = append(g.p.Steps,
				Step{At: g.at, Do: "open", On: g.p.Clients[d].ID, Chat: chat},
				Step{At: g.at, Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [ask] %s", g.marker, g.r.pick("[say]", "[run 50] [say]", "[ask] [say]"))})
			g.open[d] = chat
			g.at += int64(g.r.in(300, 4000))
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "answer", On: g.p.Clients[c].ID, Chat: chat, N: 0})
			g.at += int64(g.r.in(0, 30))
			return Step{Do: "answer", On: g.p.Clients[d].ID, Chat: chat, N: 1}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"arm": func(r *Runner, c *Client, s Step) {
			if c == nil || !c.Running() {
				return
			}
			c.arms++ // which takes the place of an earlier one
			n, came := c.arms, r.due(s, "the app did not write so often")
			r.later("disarm "+s.On, 2000, func() { // a crash that did not come by then has nothing to do with this moment
				if c.arms != n {
					return
				}
				if c.Running() {
					c.do(map[string]any{"op": "arm", "crashAfterWrites": 1 << 40})
				}
				c.revive = nil
			})
			c.revive = func() {
				c.revive = nil
				c.arms++
				came()
				r.later("arm "+s.On, s.For, func() {
					if !c.Running() {
						_ = c.Start()
					}
				})
			}
			c.do(map[string]any{"op": "arm", "crashAfterWrites": s.N})
		},
	},
})

// onPhone reports whether the client is an iPhone that shows a conversation.
func (g *generator) onPhone(c int) bool {
	return g.p.Clients[c].Kind == "ios" && g.open[c] != 0
}

// short is a message that takes the model little time.
func (g *generator) short() string {
	g.marker++
	return fmt.Sprintf("m%d %s", g.marker, g.r.pick("[say]", "[say]", "[run 50] [say]", "[run 900] [say]", "[ask] [say]"))
}

// say has a client send a short message to the conversation it shows.
func (g *generator) say(c int, mode string) {
	g.last, g.lastBy = g.open[c], c
	g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "send", On: g.p.Clients[c].ID, Chat: g.open[c], Mode: mode, Text: g.short()})
}

// span draws a time between lo and hi: as often near one end as near the other.
func (r *rng) span(lo, hi int) int64 {
	x := int64(lo)
	for x*3 < int64(hi) && r.one(65) {
		x *= 3
	}
	return x + int64(r.n(int(min(x*2, int64(hi)-x+1))+1))
}
