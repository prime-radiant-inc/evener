//go:build dst

package sim

// pause: one goroutine of a busy process falls behind the others for a moment,
// inside a write of its own. Whatever it was about to do is then overtaken by
// everything else that goes on.
var _ = Register(&Feature{
	Name: "pause",
	User: []Move{
		{60, func(g *generator, c int) (Step, bool) {
			r := g.r
			w := &When{On: r.pick("daemon", "daemon", "daemon", "hub"), Op: r.in(1, 60), After: r.one(50), For: int64(r.in(20, 1500)), Limit: 6000}
			if r.one(40) {
				w.File, w.Op = g.fileOf(w.On), r.in(1, 20)
			}
			chat := g.last
			if g.p.Steps[len(g.p.Steps)-1].Do != "send" || r.one(30) { // give it something to do
				g.send(c, g.open[c], "")
				chat = g.open[c]
				g.at += int64(r.in(0, 1200))
			}
			return Step{Do: "pause", Chat: chat, When: w}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"pause": func(r *Runner, _ *Client, _ Step) { r.step.did(true) }, // its When is all there is to it
	},
})
