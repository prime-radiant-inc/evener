//go:build dst

package sim

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// shrink cuts a failing plan down while it keeps failing in the same way:
// first the steps, then the clients, then the details of what is left.
func (s *supervisor) shrink(r *Result, want *regexp.Regexp, say func(string, ...any)) (*Result, error) {
	kind := r.signature(want)
	if kind == "" {
		say("%s: no problem of it is wanted, so the plan stays as it is", r.Plan.title())
		return r, nil
	}
	best := r
	// try runs the candidates side by side and keeps the first that still fails.
	try := func(cs []Plan) (bool, error) {
		cs = slices.DeleteFunc(cs, func(p Plan) bool { return p.check() != nil }) // nobody could replay it
		for len(cs) > 0 {
			n := min(len(cs), len(s.workers))
			rs, err := s.all(cs[:n])
			if err != nil {
				return false, err
			}
			for _, x := range rs {
				if x.Died == "" && x.signature(want) == kind {
					best = x
					return true, nil
				}
			}
			cs = cs[n:]
		}
		return false, nil
	}
	for size := max(len(best.Plan.Steps)/2, 1); ; {
		var cs []Plan
		for at := 0; at < len(best.Plan.Steps); at += size {
			c := best.Plan
			c.Steps = slices.Delete(slices.Clone(c.Steps), at, min(at+size, len(c.Steps)))
			if len(c.Steps) > 0 {
				cs = append(cs, c)
			}
		}
		ok, err := try(cs)
		if err != nil {
			return nil, err
		}
		if ok {
			b, _ := json.Marshal(best.Plan)
			say("  %d steps still give %s: %s", len(best.Plan.Steps), kind, b)
			size = min(size, max(len(best.Plan.Steps)/2, 1))
			continue
		}
		if size == 1 {
			break
		}
		size /= 2
	}
	for again := true; again; {
		var err error
		if again, err = try(simpler(best.Plan)); err != nil {
			return nil, err
		}
	}
	return best, nil
}

// signature is what a shrunk plan must keep: how a problem reads without what
// differs from run to run. It is the first one that makes the plan fail, or the first that matches want.
func (r *Result) signature(want *regexp.Regexp) string {
	for _, p := range r.Problems {
		if want == nil && (p.Kind == "missed" || !r.Plan.fails(p)) {
			continue // a plan is not cut down to a step that finds nobody, or to what does not make it fail
		}
		if what := template(p.Detail); want == nil {
			return p.Kind + ": " + what[:min(len(what), 60)]
		} else if m := want.FindString(p.Kind + ": " + p.Detail); m != "" {
			return "a match of " + want.String()
		}
	}
	return ""
}

// simpler lists plans that are one small simplification away.
func simpler(p Plan) []Plan {
	var out []Plan
	add := func(f func(*Plan) bool) {
		c := p
		c.Steps = slices.Clone(p.Steps)
		c.Clients = slices.Clone(p.Clients)
		if f(&c) {
			out = append(out, c)
		}
	}
	add(func(c *Plan) bool { ok := c.Yield != 0; c.Yield = 0; return ok })
	add(func(c *Plan) bool { ok := c.Lag != 0; c.Lag = 0; return ok })
	add(func(c *Plan) bool { ok := c.Slow != 0; c.Slow = 0; return ok })
	add(func(c *Plan) bool { ok := c.Think != 0; c.Think = 0; return ok })
	for i, x := range p.Clients {
		if !slices.ContainsFunc(p.Steps, func(s Step) bool { return s.On == x.ID }) && len(p.Clients) > 1 {
			add(func(c *Plan) bool { c.Clients = slices.Delete(c.Clients, i, i+1); return true })
		}
		if x.Profile != "" {
			add(func(c *Plan) bool { c.Clients[i].Profile = ""; return true })
		}
		if i > 0 && x.Kind == p.Clients[0].Kind { // one client may do
			add(func(c *Plan) bool {
				for j := range c.Steps {
					if c.Steps[j].On == x.ID {
						c.Steps[j].On = p.Clients[0].ID
					}
				}
				c.Clients = slices.Delete(c.Clients, i, i+1)
				return true
			})
		}
	}
	for i, s := range p.Steps {
		if parts := strings.Split(s.Text, " ["); len(parts) > 2 {
			for j := 1; j < len(parts); j++ {
				add(func(c *Plan) bool {
					c.Steps[i].Text = strings.Join(slices.Delete(slices.Clone(parts), j, j+1), " [")
					return true
				})
			}
		}
		if s.When != nil {
			add(func(c *Plan) bool { c.Steps[i].When = nil; return true })
			add(func(c *Plan) bool {
				w := *c.Steps[i].When
				ok := w.Locks > 0
				w.Locks, w.Any, c.Steps[i].When = 0, false, &w
				return ok
			})
		}
		if names := strings.Fields(s.Text); (s.Do == "version" || s.Do == "upgrade") && len(names) > 1 {
			half := len(names) / 2
			for _, few := range [][]string{names[:half], names[half:]} {
				add(func(c *Plan) bool { c.Steps[i].Text = strings.Join(few, " "); return true })
			}
			for j := range names {
				add(func(c *Plan) bool {
					c.Steps[i].Text = strings.Join(slices.Delete(slices.Clone(names), j, j+1), " ")
					return true
				})
			}
		}
		if s.Mode == "steer" {
			add(func(c *Plan) bool { c.Steps[i].Mode = ""; return true })
		}
	}
	return out
}
