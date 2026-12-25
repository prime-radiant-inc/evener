//go:build dst

package sim

import (
	"fmt"
	"strings"
)

// goal: people give a conversation a goal, change it or take it away again.
// While it stands, the program begins the next turn by itself.
var _ = Register(&Feature{
	Name: "goal",
	User: []Move{
		{12, goalStep(func(g *generator) string {
			g.marker++
			return fmt.Sprintf("g%d [strive %d] [say]", g.marker, g.r.in(1, 5))
		})},
		{4, goalStep(func(*generator) string { return "" })},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"goal": func(r *Runner, c *Client, s Step) {
			if r.pressAgain(c, false, "") == "" { // the phone writes the command into the composer
				r.act(c, map[string]any{"do": s.Do, "objective": s.Text})
			}
		},
	},
	Model: map[string]func(t *Round, d directive){
		"strive": func(t *Round, d directive) { // works towards the goal for n turns
			if t.Try < d.n {
				t.Tool("shell", map[string]any{"command": fmt.Sprintf("mark %s; echo done-%s", t.ID(0), t.ID(0))})
			} else {
				t.Tool("update_goal", map[string]any{"status": "complete"})
			}
		},
	},
	Side: func(_ *Provider, prompt string) (string, bool) {
		return `{"status":"progressing","evidence":"it goes on","next_step":"go on","impediment_key":""}`, strings.Contains(prompt, "goal_iterations: ")
	},
})

func goalStep(text func(g *generator) string) func(g *generator, c int) (Step, bool) {
	return func(g *generator, c int) (Step, bool) {
		if g.open[c] == 0 {
			return Step{}, false
		}
		return Step{Do: "goal", On: g.p.Clients[c].ID, Chat: g.open[c], Text: text(g)}, true
	}
}
