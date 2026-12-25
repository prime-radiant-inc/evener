//go:build dst

package sim

import (
	"fmt"
	"slices"
)

// failures: the model refuses for good, so that a turn ends with an error, and
// people go on from there.
var _ = Register(&Feature{
	Name:         "failures",
	ScriptWeight: 30,
	Script:       func(g *generator) string { return fmt.Sprintf("fail %d", g.r.in(1, 900)) },
	User: []Move{
		{20, func(g *generator, c int) (Step, bool) {
			return Step{Do: "retry-pending", On: g.p.Clients[c].ID, Chat: g.open[c]}, g.open[c] != 0
		}},
		{60, func(g *generator, c int) (Step, bool) {
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			g.marker++
			g.last, g.lastBy = chat, c
			text := fmt.Sprintf("m%d ", g.marker)
			if r.one(50) {
				text += fmt.Sprintf("[run %d] ", r.in(5, 1500))
			}
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("%s[fail %d] [say]", text, r.in(1, 900))})
			g.at += int64(r.in(100, 5000))
			if g.p.Clients[c].Kind == "expo" && r.one(75) {
				return Step{Do: "retry-turn", On: g.p.Clients[c].ID, Chat: chat}, true
			}
			g.send(c, chat, "")
			s := g.p.Steps[len(g.p.Steps)-1]
			g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
			return s, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"retry-turn":    func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": "retry-turn"}) },
		"retry-pending": func(r *Runner, c *Client, s Step) { r.retryPending(c, "") },
	},
})

// retryPending has the user of a client ask again about the first message, or
// the first in the given state, that did not go out or is not known to have.
func (r *Runner) retryPending(c *Client, state string) bool {
	v := c.Look()
	if v == nil || v.Open == nil {
		return false
	}
	for _, x := range v.Open.Pending {
		if state != "" && x.State != state || !slices.ContainsFunc(x.Controls, func(l string) bool { return l == "Check" || l == "Retry" || l == "Send now" }) {
			continue
		}
		again := func(taken bool, _ string) {
			for _, s := range r.Sent {
				s.again = s.again || taken && s.Marker == markerOf(x.Text)
			}
		}
		taken, why := r.actThen(c, map[string]any{"do": "retry-pending", "key": x.Key}, again)
		again(taken, why)
		return taken
	}
	return false
}
