//go:build dst

package sim

import (
	"fmt"
	"maps"
	"slices"
	"time"
)

// list: people act on conversations in the list, without opening them.
var _ = Register(&Feature{
	Name: "list",
	User: []Move{
		{60, func(g *generator, c int) (Step, bool) { return g.stopInList(c) }},
		{25, func(g *generator, c int) (Step, bool) {
			id := g.p.Clients[c].ID
			if g.open[c] != 0 && g.p.Clients[c].Kind != "web" { // the conversation covers the list
				g.open[c] = 0
				g.add(Step{Do: "leave", On: id})
				g.at += int64(g.r.in(50, 900))
			}
			return Step{Do: "favorite", On: id, N: g.r.n(4) / 3}, g.p.Clients[c].Kind != "ios"
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"stop-in-list": func(r *Runner, c *Client, s Step) {
			if chat := r.Chats[s.Chat]; chat != nil && chat.ID != "" {
				r.pressStop(c, chat, map[string]any{"do": "stop", "session": r.refOf(chat)}, 0)
			}
		},
		"favorite": func(r *Runner, c *Client, s Step) { // N: 0 keeps the project at the top, 1 no longer
			if c == nil {
				return
			}
			if v := c.Look(); v != nil && len(v.Projects) > 0 {
				x := favor{c, v.Projects[0].Key, s.N == 0, r.W.Now()}
				if v.Projects[0].Favorite == x.on {
					return
				}
				if c.Host.Kind == "web" && v.Phase != "ready" { // the page says that it could not, and keeps nothing
					r.act(c, map[string]any{"do": "favorite", "project": x.project, "on": x.on})
					return
				}
				done := func(taken bool, _ string) {
					if taken {
						r.favors = append(r.favors, x)
					}
				}
				if taken, why := r.actThen(c, map[string]any{"do": "favorite", "project": x.project, "on": x.on}, done); taken {
					done(taken, why)
				}
			}
		},
	},
	Check: func(r *Runner, e *Evidence) { r.checkFavorites(e) },
})

// favor is a person's wish to keep a project at the top of the list, or no
// longer.
type favor struct {
	client  *Client
	project string
	on      bool
	at      time.Duration
}

// checkFavorites checks that the last wish holds, when it was made in quiet
// times and nobody made another at about the same time.
func (r *Runner) checkFavorites(e *Evidence) {
	n := len(r.favors)
	if n == 0 {
		return
	}
	last := r.favors[n-1]
	if !r.calmFor(last.client, last.at, 10*time.Second, 5*time.Second) || n > 1 && last.at-r.favors[n-2].at < 5*time.Second {
		return
	}
	for _, chat := range slices.Sorted(maps.Keys(e.Views)) {
		views := e.Views[chat]
		for _, id := range slices.Sorted(maps.Keys(views)) {
			if views[id] == nil {
				continue
			}
			for _, p := range views[id].Projects {
				if p.Key == last.project && p.Favorite != last.on {
					r.W.fault("lost", fmt.Sprintf("%s kept project %s at the top: %v, but %s shows %v", last.client.ID, p.Key, last.on, id, p.Favorite))
					return
				}
			}
		}
	}
}

// stopInList lets a conversation work, goes back to the list and stops it
// there.
func (g *generator) stopInList(c int) (Step, bool) {
	r, id, chat := g.r, g.p.Clients[c].ID, g.open[c]
	if chat == 0 {
		return Step{}, false
	}
	g.marker++
	g.last, g.lastBy = chat, c
	g.add(Step{Do: "send", On: id, Chat: chat, Text: fmt.Sprintf("m%d [run %d] [wait %d]", g.marker, r.in(0, 4000), r.in(1000, 6000))})
	g.at += int64(r.in(50, 900))
	g.open[c] = 0
	g.add(Step{Do: "leave", On: id})
	g.at += int64(r.in(50, 900))
	return Step{Do: "stop-in-list", On: id, Chat: chat}, true
}
