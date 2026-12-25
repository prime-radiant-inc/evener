//go:build dst

package sim

import (
	"fmt"
	"strings"
)

// turns: somebody writes, steers or presses Stop just as a turn begins or
// ends, while other messages wait behind it.
var _ = Register(&Feature{
	Name: "turns",
	User: []Move{
		{80, func(g *generator, c int) (Step, bool) {
			chat, r := g.open[c], g.r
			say := func(by int, mode, verbs string) {
				g.marker++
				g.last, g.lastBy = chat, by
				g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "send", On: g.p.Clients[by].ID, Chat: chat, Mode: mode, Text: fmt.Sprintf("m%d %s", g.marker, verbs)})
			}
			by := func() int { // the same person, or another one who looks at it too
				if d := r.n(len(g.p.Clients)); g.open[d] == chat {
					return d
				}
				return c
			}
			say(c, "", r.pick("[say]", "[run %d] [say]", "[wait %d]", "[say 4 %d]", "[ask] [say]", "[job %d] [say]", "[limit 1] [run %d] [say]", "[fail %d]"))
			first := &g.p.Steps[len(g.p.Steps)-1]
			if strings.Contains(first.Text, "%d") {
				first.Text = fmt.Sprintf(first.Text, r.in(5, 700))
			}
			g.at += int64(r.in(1, 150))
			for range r.weighted([]int{35, 40, 25}) {
				say(by(), r.pick("queue", "queue", "", "steer"), r.pick("[say]", "[run 50] [say]"))
				g.at += int64(r.in(0, 60))
			}
			act := func(w *When) {
				d := by()
				do := r.pick("stop", "stop", "stop", "steer", "steer", "queue", "send", "answer", "remove")
				if w != nil && w.Op == 0 { // the screen still shows the turn that is over
					do = r.pick("queue", "queue", "send", "steer", "stop")
				}
				if do == "stop" || do == "answer" || do == "remove" {
					g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: do, On: g.p.Clients[d].ID, Chat: chat, When: w})
				} else {
					say(d, strings.TrimSuffix(do, "send"), "[say]")
					g.p.Steps[len(g.p.Steps)-1].When = w
				}
			}
			w := &When{On: "daemon", Op: r.in(1, 60), After: r.one(50), For: int64(r.in(5, 1500)), Limit: 5000}
			if r.one(60) { // one save is up to four calls
				w.File, w.Op = r.pick("mutations/", "mutations/", "transcript.jsonl$"), r.in(1, 40)
			}
			if r.one(50) { // where one turn ends and the next may begin
				w = g.brink("said")
			}
			act(w)
			for range r.weighted([]int{55, 35, 10}) { // and again before that is through
				g.at += int64(r.in(0, 40))
				act(nil)
			}
			last := g.p.Steps[len(g.p.Steps)-1]
			g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
			return last, true
		}},
	},
})
