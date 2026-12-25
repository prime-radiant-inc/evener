//go:build dst

package sim

import (
	"fmt"
	"slices"
	"strings"
)

// goalMark ends every goal of the plan. The number says how often the model
// goes on before it calls the goal reached.
const goalMark = "[goal "

// judging begins the question whether a session gets nearer to its goal.
const judging = "You evaluate whether an autonomous"

// otherModel is offered besides sim-1 when a plan uses the controls. It
// answers in the same way.
const otherModel = "sim-2"

// controls: the buttons and pages beside the box. Somebody gives a session a
// goal, another model or a shorter memory, pins it, or steers with what
// already waits, while the rest goes on.
var _ = Register(&Feature{
	Name:  "controls",
	Setup: func(r *Runner) error { r.W.Provider.other = true; return nil },
	User: []Move{
		{18, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			s := Step{Do: "goal", On: g.p.Clients[c].ID, Chat: g.open[c]}
			if g.r.one(75) {
				g.goals++
				s.Text = fmt.Sprintf("Objective %d %s%d]", g.goals, goalMark, g.r.n(6))
			}
			return s, true
		}},
		{20, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: g.r.pick("steer-queue", "steer-pending"), On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
		{8, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: "model", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.r.pick("sim/sim-1", "sim/"+otherModel, "sim/"+otherModel)}, true
		}},
		{8, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: g.r.pick("shorten", "retry-turn", "stop-helper"), On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
		{8, func(g *generator, c int) (Step, bool) { // a session that is not needed now is shut down, and perhaps woken again
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: "end", On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
		{6, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 {
				return Step{}, false
			}
			return Step{Do: g.r.pick("pin", "pin", "unpin"), On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.r.pick("Mine", "Later")}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"end":         func(r *Runner, c *Client, s Step) { r.organize(c, s, map[string]any{"do": "end"}) },
		"goal":        func(r *Runner, c *Client, s Step) { r.control(c, map[string]any{"do": "goal", "objective": s.Text}) },
		"model":       func(r *Runner, c *Client, s Step) { r.control(c, map[string]any{"do": "model", "model": s.Text}) },
		"shorten":     func(r *Runner, c *Client, s Step) { r.control(c, map[string]any{"do": "compact"}) },
		"retry-turn":  func(r *Runner, c *Client, s Step) { r.control(c, map[string]any{"do": "retry-turn"}) },
		"stop-helper": func(r *Runner, c *Client, s Step) { r.control(c, map[string]any{"do": "stop-helper"}) },
		"pin":         func(r *Runner, c *Client, s Step) { r.organize(c, s, map[string]any{"do": "pin", "section": s.Text}) },
		"unpin":       func(r *Runner, c *Client, s Step) { r.organize(c, s, map[string]any{"do": "unpin"}) },
		"steer-queue": func(r *Runner, c *Client, s Step) {
			if v := r.control(c, map[string]any{"do": "steer-queue"}); v != nil {
				for _, row := range v.Open.Pending {
					r.steers(markerOf(row.Text))
				}
			}
		},
		"steer-pending": func(r *Runner, c *Client, s Step) {
			if c == nil {
				return
			}
			v := c.Look()
			if v == nil || v.Open == nil || len(v.Open.Pending) == 0 {
				return
			}
			row := v.Open.Pending[len(v.Open.Pending)-1]
			if r.control(c, map[string]any{"do": "steer-pending", "key": row.Key}) != nil {
				r.steers(markerOf(row.Text))
			}
		},
	},
	Side: func(p *Provider, prompt string) (string, bool) {
		if !strings.HasPrefix(prompt, judging) {
			return "", false
		}
		status := []string{"progressing", "waiting", "stalled", "uncertain"}[mix(p.w.Seed^uint64(len(p.Calls)))%4]
		return fmt.Sprintf(`{"status":%q,"evidence":"seen","next_step":"another way","impediment_key":"same"}`, status), true
	},
	Model: map[string]func(t *Round, d directive){
		"goal": func(t *Round, d directive) {
			t.Tool("update_goal", map[string]any{"intent": "Done", "status": []string{"complete", "blocked"}[d.n%2]})
		},
	},
	Check: func(r *Runner, e *Evidence) {
		for _, chat := range r.Chats {
			shown, fresh := e.Shown[chat.Slot], map[*Client]*PaneState{}
			for _, c := range r.W.Clients {
				fresh[c] = shown[freshOf(c)]
			}
			for id, p := range shown {
				if p == nil || p.Loading || p.Error != "" {
					continue
				}
				if p.Goal != nil && p.Goal.Status == "active" && p.Status == "idle" {
					what := fmt.Sprintf("%s: goal %q of chat %d is active, but nothing works on it", id, p.Goal.Objective, chat.Slot)
					if r.restsOnStop(chat) {
						continue
					}
					if r.diedSince(chat, 0) { // it goes on when somebody writes, docs/product/friction.md
						r.W.known("R07", what)
					} else {
						r.W.fault("stuck", what)
					}
				}
				if f := fresh[r.client(id)]; f != nil && f != p && !f.Loading && f.Error == "" {
					if f.Model != p.Model {
						r.W.fault("disagree", fmt.Sprintf("chat %d runs with %q in a fresh client and with %q in %s", chat.Slot, f.Model, p.Model, id))
					}
					if a, b := goalOf(f), goalOf(p); a != b {
						r.W.fault("disagree", fmt.Sprintf("the goal of chat %d is %q in a fresh client and %q in %s", chat.Slot, a, b, id))
					}
				}
			}
			for _, kind := range []string{"goal", "model"} {
				last := r.settledChange(r.refOf(chat), kind)
				if last == nil {
					continue
				}
				for id, p := range shown {
					if !strings.HasPrefix(id, "fresh-") || p == nil || p.Loading || p.Error != "" {
						continue
					}
					is := p.Model
					if kind == "goal" {
						is, _, _ = strings.Cut(goalOf(p), " | ")
					}
					if is == "" && kind == "goal" && r.diedSince(chat, last.Asked) && r.goalEnded(chat, last.Asked) {
						continue // a daemon that starts again does not load a goal that is over
					}
					if is != last.To {
						r.W.fault("lost", fmt.Sprintf("the %s of chat %d was changed to %q, but it is %q", kind, chat.Slot, last.To, is))
					}
				}
			}
		}
	},
})

// diedSince reports whether a daemon of the conversation has ended.
func (r *Runner) diedSince(chat *Chat, at int64) bool {
	return slices.ContainsFunc(r.Ends, func(e End) bool { return e.Session == chat.ID && e.Why == "died" && e.At >= at })
}

// restsOnStop reports whether nothing has happened in the conversation since
// somebody pressed Stop. A goal stays active then and waits for a message.
func (r *Runner) restsOnStop(chat *Chat) bool {
	last := int64(0)
	for _, c := range r.W.Provider.Calls {
		if c.Session == chat.ID && !c.Side {
			last = c.At
		}
	}
	return slices.ContainsFunc(r.Ends, func(e End) bool {
		return e.Session == chat.ID && e.Why == "stopped" && r.heededAt(e) >= last-1e6
	})
}

// goalEnded reports whether the model may have ended the goal of the
// conversation: by saying so, or as the judge of its progress.
func (r *Runner) goalEnded(chat *Chat, at int64) bool {
	return slices.ContainsFunc(r.W.Provider.Calls, func(c *Call) bool {
		return c.At >= at && (c.Session == chat.ID && c.Did == "goal" || c.Did == "judge")
	})
}

// Change is one request that gives a conversation another goal or model.
type Change struct {
	Ref, Kind, To string
	Asked, Heard  int64 // Heard is 0 until the answer has reached the client
	Taken         bool
}

// settledChange returns the change that must be in force at the end: the last
// one, if its client heard that it is done and no other was on its way meanwhile.
func (r *Runner) settledChange(ref, kind string) *Change {
	var last *Change
	for _, x := range r.W.Changes {
		if x.Ref != ref || x.Kind != kind {
			continue
		}
		if last != nil && (last.Heard == 0 || !last.Taken || last.Heard >= x.Asked) {
			return nil
		}
		last = x
	}
	if last == nil || last.Heard == 0 || !last.Taken {
		return nil
	}
	return last
}

func goalOf(p *PaneState) string {
	if p.Goal == nil {
		return ""
	}
	return p.Goal.Objective + " | " + p.Goal.Status
}

// control presses something that belongs to the conversation on the screen,
// and returns what was on it if the press may have been taken.
func (r *Runner) control(c *Client, action map[string]any) *ViewState {
	if c == nil {
		return nil
	}
	v := c.Look()
	if v == nil || v.Open == nil {
		return nil
	}
	if taken, why := r.act(c, action); !taken && why != "pending" {
		return nil
	}
	return v
}

// organize changes how the list shows a conversation.
func (r *Runner) organize(c *Client, s Step, action map[string]any) {
	if chat := r.Chats[s.Chat]; chat != nil && chat.ID != "" {
		action["session"] = r.refOf(chat)
		r.act(c, action)
	}
}

// steers notes that a waiting message no longer waits for its turn, so it has
// no place among the queued ones.
func (r *Runner) steers(marker string) {
	for _, x := range r.Sent {
		if x.Marker == marker {
			x.Mode = "steer"
		}
	}
}

// toward returns what the model does when its script is over and a goal still
// stands: a few more rounds, then it calls the goal reached. It reads the
// request, because the goal can be gone or another one by now.
func toward(heard []chatMessage) (directive, bool) {
	goal, reminders := "", 0
	for _, m := range heard {
		if m.Role == "user" {
			text := m.text()
			if i := strings.LastIndex(text, goalMark); i >= 0 {
				if one, _, _ := strings.Cut(text[i+len(goalMark):], "]"); one != goal {
					goal, reminders = one, 0
				}
				reminders++
			}
		}
		for _, call := range m.ToolCalls {
			if call.Function.Name == "update_goal" {
				goal, reminders = "", 0
			}
		}
	}
	if goal == "" {
		return directive{}, false
	}
	var n int
	fmt.Sscan(goal, &n)
	return directive{verb: "goal", n: n}, reminders > n
}
