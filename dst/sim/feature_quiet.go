//go:build dst

package sim

// quiet: long pauses. A daemon with nothing to do ends itself, after an hour
// or, once its conversation is archived, after a minute; the next message
// needs a new one. Routers forget idle connections.
var _ = Register(&Feature{
	Name: "quiet",
	User: []Move{
		{12, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			id, chat := g.p.Clients[c].ID, g.open[c]
			wait := int64(3_600_000)
			if g.r.one(75) {
				g.add(Step{Do: "archive", On: id, Chat: chat})
				g.add(Step{Do: "open", On: id, Chat: chat})
				wait = 60_000
			}
			s := Step{Do: "send", On: id, Chat: chat, Text: g.text()}
			if g.r.one(70) {
				s.When = &When{On: "daemon", Op: g.r.in(1, 25), Quiet: wait * 3 / 4, After: g.r.one(50), For: int64(g.r.in(1, 3000)), Limit: wait + 90_000}
			} else {
				g.at += wait + int64(g.r.in(-3000, 5000))
			}
			return s, true
		}},
	},
	Fault: []Move{
		{30, func(g *generator, c int) (Step, bool) { return Step{Do: "vanish", On: g.p.Clients[c].ID}, true }},
	},
})
