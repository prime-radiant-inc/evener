//go:build dst

package sim

import (
	"fmt"
	"regexp"
)

var crowdWork = regexp.MustCompile(`\[jobs (\d{2,}) `)

// crowd: a conversation has more commands in the background than a list shows
// at once. People go down that list and stay there while the commands end and
// new ones begin. One answer of the model may order at most 100 of them.
var _ = Register(&Feature{
	Name: "crowd",
	User: []Move{
		{16, func(g *generator, c int) (Step, bool) {
			chat, r := g.open[c], g.r
			if chat == 0 || g.ordered(crowdWork) > 0 { // each of them is a program of its own
				return Step{}, false
			}
			g.marker++
			g.last, g.lastBy = chat, c
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [jobs %d %d][jobs %d %d] [say]", g.marker, r.in(26, 55), r.in(2000, 30000), r.in(26, 55), r.in(2000, 30000))})
			for range r.in(1, 2) {
				g.at += int64(r.in(500, 6000))
				by := r.n(len(g.p.Clients))
				if g.open[by] != chat {
					by = c
				}
				if _, ok := pagesOf[g.p.Clients[by].Kind]; !ok {
					break
				}
				g.add(Step{Do: "visit", On: g.p.Clients[by].ID, Chat: chat, Mode: "overview jobs", N: r.in(1, 3)})
				if g.p.Clients[by].Kind != "web" { // it covers the conversation
					g.open[by] = 0
				}
			}
			g.at += int64(r.in(200, 4000))
			g.marker++
			return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d %s", g.marker, r.pick("[job 900] [say]", "[jobs 3 400] [say]", "[run 300] [say]"))}, true
		}},
	},
})
