//go:build dst

package sim

import "fmt"

// manage: what people do to a conversation besides talking in it, often from
// two clients at once: they write its shared note, change the model, compact
// it, pin it, shut it down, read the pages beside it, and press the controls
// of a message that waits. In the end all clients must show the same.
var _ = Register(&Feature{
	Name:  "manage",
	Setup: func(r *Runner) error { r.W.Provider.second = true; return nil },
	User: []Move{
		{14, manage("notes", func(g *generator) string { return fmt.Sprintf("note %d", g.r.n(1000)) })},
		{8, manage("model", func(g *generator) string { return g.r.pick("sim/sim-1", "sim/sim-2") })},
		{6, manage("compact", nil)},
		{8, manage("pin", func(g *generator) string { return g.r.pick("First", "Second") })},
		{5, manage("unpin", nil)},
		{5, manage("effort", func(g *generator) string { return g.r.pick("low", "medium", "high") })},
		{5, manage("end", nil)},
		{10, manage("visit", func(g *generator) string {
			return g.r.pick("overview agents", "overview jobs", "overview tasks", "session notes")
		})},
		{9, together("steer-pending")},
		{5, together("retry-pending")},
	},
	Settle: (*Runner).saveNotes,
	Do: map[string]func(r *Runner, c *Client, s Step){
		"notes": func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do, "text": s.Text}) },
		"model": func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do, "model": s.Text}) },
		"compact": func(r *Runner, c *Client, s Step) {
			if r.pressAgain(c, false, "") == "" { // the command takes the place of what the box holds
				r.act(c, map[string]any{"do": s.Do})
			}
		},
		"pin":    func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do, "section": s.Text}) },
		"effort": func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do, "level": s.Text}) },
		"end":    func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do}) },
		"visit": func(r *Runner, c *Client, s Step) {
			page := s.Text
			if c != nil && c.Host.Kind == "expo" && page == "session notes" {
				page = "overview notes and links"
			}
			r.act(c, map[string]any{"do": s.Do, "page": page})
		},
		"unpin":         func(r *Runner, c *Client, s Step) { r.act(c, map[string]any{"do": s.Do}) },
		"steer-pending": pressWaiting,
		"retry-pending": pressWaiting,
	},
})

// saveNotes goes to the notes that a page could not save and leaves them again,
// as the page asks the person to do.
func (r *Runner) saveNotes() {
	for _, c := range r.W.Clients {
		if c.Host.Kind == "web" && c.Running() {
			r.act(c, map[string]any{"do": "notes", "again": true})
		}
	}
}

// manage makes a step on the conversation that a client has open. Half the
// time another client that has it open does the same right after.
func manage(do string, text func(g *generator) string) func(g *generator, c int) (Step, bool) {
	make1 := func(g *generator, c int) Step {
		s := Step{Do: do, On: g.p.Clients[c].ID, Chat: g.open[c]}
		if text != nil {
			s.Text = text(g)
		}
		return s
	}
	return func(g *generator, c int) (Step, bool) {
		if g.open[c] == 0 {
			return Step{}, false
		}
		s := make1(g, c)
		for i := range g.p.Clients {
			if i != c && g.open[i] == g.open[c] && g.r.one(50) {
				g.add(s)
				g.at += int64(g.r.in(0, 300))
				return make1(g, i), true
			}
		}
		return s, true
	}
}

// together queues a message behind a running turn, for the press to act on.
func together(do string) func(g *generator, c int) (Step, bool) {
	return func(g *generator, c int) (Step, bool) {
		if g.open[c] == 0 {
			return Step{}, false
		}
		if g.r.one(60) {
			g.send(c, g.open[c], "queue")
			g.at += int64(g.r.in(0, 400))
		}
		return Step{Do: do, On: g.p.Clients[c].ID, Chat: g.open[c]}, true
	}
}

// pressWaiting presses a control of the last message that waits and offers it.
// Its place among the others is then no longer the one it was written in.
func pressWaiting(r *Runner, c *Client, s Step) {
	if c == nil {
		return
	}
	v := c.Look()
	if v == nil || v.Open == nil || len(v.Open.Pending) == 0 {
		return
	}
	row := v.Open.Pending[len(v.Open.Pending)-1]
	moved := func(taken bool, _ string) {
		for _, x := range r.Sent {
			if taken && x.Marker == markerOf(row.Text) {
				x.again = true
			}
		}
	}
	moved(r.actThen(c, map[string]any{"do": s.Do, "key": row.Key}, moved))
}
