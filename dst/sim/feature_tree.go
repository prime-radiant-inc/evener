//go:build dst

package sim

import (
	"fmt"
	"regexp"
	"slices"
)

var (
	helperID = regexp.MustCompile(`dlg_[0-9A-Za-z]+`)
	workID   = regexp.MustCompile(`dlg_[0-9A-Za-z]+|\bjob_[0-9A-Za-z]+_[0-9A-Za-z]+`)
)

// ids lists the names of one kind that a conversation has heard of.
func (t *Round) ids(kind *regexp.Regexp) []string {
	var out []string
	for _, m := range t.heard {
		for _, id := range kind.FindAllString(m.text(), -1) {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// works are the tasks of helpers, for a helper number and a time in ms. They
// work, report on the way, start commands and helpers of their own, and end
// while those still run.
var works = []string{
	"[run %[2]d][say]",
	"[jobs 2 %[2]d][say]",
	"[tell][run %[2]d][tell][say]",
	"[crew %[1]d1 2 0 %[2]d][say]",
	"[crew %[1]d1 2 1 %[2]d][say]",
	"[jobs 1 %[2]d][crew %[1]d1 1 2 %[2]d][run %[2]d][say]",
	"[say]",
	"[broken 1][run %[2]d][say 3 20]",
	"[jobs 1 %[2]d][look][stopwork][say]",
	"[x12 run 0][say]",
}

// brief writes the task of a helper.
func brief(number, kind, ms int) string {
	return fmt.Sprintf("d%[1]d "+works[kind%len(works)], number, ms)
}

// treeWork has a few new helpers start.
func treeWork(g *generator) string {
	n := g.r.in(1, 4)
	g.helpers += n
	return fmt.Sprintf("crew %d %d %d %d", 1000+g.helpers-n+1, n, g.r.n(len(works)), g.r.in(20, 6000))
}

// Helpers that have helpers, and all of them with commands that outlive the
// turn: every piece of work reports to the one that ordered it.
var _ = Register(&Feature{
	Name:         "tree",
	ScriptWeight: 90,
	Script: func(g *generator) string {
		if g.helpers > 0 && g.r.one(45) || g.helpers > 12 {
			switch g.r.n(4) {
			case 0:
				return "look"
			case 1:
				return g.r.pick("stopwork", fmt.Sprintf("meddle %d %d", g.r.n(4), g.r.n(6)))
			}
			return fmt.Sprintf("follow %d %d %d", g.r.n(4), g.r.n(len(works)), g.r.in(20, 3000))
		}
		return treeWork(g)
	},
	Model: map[string]func(t *Round, d directive){
		"crew": func(t *Round, d directive) { // n helpers from number first on, of one kind
			kind, ms := d.arg(0), d.arg(1)
			for i := range max(d.m, 1) {
				t.Tool("delegate", map[string]any{"intent": "Helping", "prompt": brief(d.n+i, kind, ms/(i+1)), "name": fmt.Sprintf("helper-%d", d.n+i)})
			}
		},
		"follow": func(t *Round, d directive) { // more work for one that exists
			all := t.ids(helperID)
			if len(all) == 0 {
				t.Text("nobody to ask")
				return
			}
			number := 9000000 + numberOf(t.Marker)*1000 + t.Call.Round*10 + t.Try
			t.Tool("delegate_send", map[string]any{"intent": "Asking for more", "to": all[d.n%len(all)], "content": brief(number, d.m, d.arg(0))})
		},
		"meddle": func(t *Round, d directive) { // several things at once for the same helper
			all := t.ids(helperID)
			if len(all) == 0 {
				t.Text("nobody to ask")
				return
			}
			to, number := all[d.n%len(all)], 9000000+numberOf(t.Marker)*1000+t.Call.Round*10+t.Try
			for i := range 3 {
				if d.m%3 == i {
					t.Tool("job_stop", map[string]any{"intent": "Stopping", "job_id": to})
				} else if i < 2 || d.m > 2 {
					t.Tool("delegate_send", map[string]any{"intent": "Asking for more", "to": to, "content": brief(number*10+i, 0, 200)})
				}
			}
		},
		"look": func(t *Round, d directive) {
			all := t.ids(workID)
			if len(all) == 0 {
				t.Tool("job_list", map[string]any{"intent": "Looking"})
				return
			}
			t.Tool("job_status", map[string]any{"intent": "Looking", "job_id": all[len(all)-1]})
		},
		"stopwork": func(t *Round, d directive) {
			all := t.ids(workID)
			if len(all) == 0 {
				t.Text("nothing to stop")
				return
			}
			t.Tool("job_stop", map[string]any{"intent": "Stopping", "job_id": all[len(all)-1]})
		},
	},
})
