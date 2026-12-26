//go:build dst

package sim

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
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
	"[crew %[1]d1 2 0 %[2]d][follow 0 0 50][meddle 1 1][say]",
	"[jobs 2 %[2]d][hush]",
	"[crew %[1]d1 2 0 %[2]d][hush]",
	"[tell][jobs 1 %[2]d][run 20][hush]",
	"[jobs 3 %[2]d][run %[3]d][say]",
}

// unready are those of them whose commands and helpers end while the helper
// cannot hear of it: it is busy, or its turn is over.
var unready = []int{1, 3, 4, 5, 11, 12, 13, 14, 14, 14}

// brief writes the task of a helper.
func brief(number, kind, ms int) string {
	return fmt.Sprintf("d%[1]d "+works[kind%len(works)], number, ms, 2*ms)
}

// hire numbers up to four new helpers for a kind of work. With those that they
// start themselves, a plan has about twelve: a run with many more needs more
// memory than there is.
func (g *generator) hire(kind int) (first, n int) {
	n = g.r.in(1, 4)
	each := 1 + 2*strings.Count(works[kind], "[crew ")
	for n > 1 && g.staff+n*each > 12 {
		n--
	}
	first = 1000 + g.helpers + 1
	g.helpers += n
	g.staff += n * each
	return first, n
}

// treeWork has a few new helpers start, now and then with a copy of the
// conversation so far.
func treeWork(g *generator) string {
	kind := g.r.n(len(works))
	first, n := g.hire(kind)
	work := fmt.Sprintf("%s %d %d %d %d", g.r.pick("crew", "crew", "crew", "heirs"), first, n, kind, g.r.in(20, 6000))
	if g.r.one(25) {
		work += fmt.Sprintf(" %d", g.r.in(1, 3))
	} else if g.spare() {
		work += fmt.Sprintf(" %d", onSpare)
	}
	return work
}

// onSpare says that every other helper works on the second account.
const onSpare = 4

const tree = "tree"

// reportForm is the title of the form that some helpers have to report in.
const reportForm = "form-of-the-report"

// crew starts n helpers from number first on, of one kind. They may begin with
// a copy of the conversation, and more may be asked of them than the task: to
// work through a list, to report in a form, to have no helpers, to use another
// account.
func (t *Round) crew(d directive, copied bool) {
	kind, ms := d.arg(0), d.arg(1)
	for i := range max(d.m, 1) {
		args := map[string]any{"intent": "Helping", "prompt": brief(d.n+i, kind, share(ms, i)), "name": fmt.Sprintf("helper-%d", d.n+i)}
		if copied {
			args["fork_context"] = true
		}
		switch d.arg(2) {
		case 1:
			args["task_list"] = []any{map[string]any{"title": "first of " + t.ID(i), "prompt": "do it"}, map[string]any{"title": "second of " + t.ID(i), "prompt": "do it too"}}
		case 2:
			args["result_schema"] = map[string]any{"title": reportForm, "type": "object", "properties": map[string]any{"result": map[string]any{"type": "string"}}}
		case 3:
			args["delegation_allowance"] = 0
		case onSpare:
			if i%2 == 0 {
				args["model"] = spareAccount + "/sim-1"
			}
		}
		t.Tool("delegate", args)
	}
}

// unfinished has a few new helpers start whose commands and helpers end after
// their own turn, so that they are told something later.
func unfinished(g *generator) string {
	kind := g.r.pickInt(unready...)
	first, n := g.hire(kind)
	return fmt.Sprintf("crew %d %d %d %d", first, n, kind, g.r.in(100, 5000))
}

// owing is a time in which helpers are still to be told something.
func owing(g *generator) *When {
	w := &When{On: "daemon", Owed: g.r.pickInt(1, 1, 1, 2), For: int64(g.r.n(g.r.pickInt(1, 3, 300))), Limit: 12000}
	if g.r.one(50) {
		w.Op, w.After, w.For = g.r.in(1, 6), g.r.one(70), int64(g.r.in(1, 300))
	}
	return w
}

// Helpers that have helpers, and all of them with commands that outlive the
// turn: every piece of work reports to the one that ordered it.
var _ = Register(&Feature{
	Name:         tree,
	Share:        3,
	Setup:        func(r *Runner) error { return r.addSpare("") },
	ScriptWeight: 90,
	Script: func(g *generator) string {
		if g.helpers > 0 && g.r.one(45) || g.staff > 10 {
			switch g.r.n(4) {
			case 0:
				return "look"
			case 1:
				return g.r.pick("stopwork", "hush", fmt.Sprintf("meddle %d %d", g.r.n(4), g.r.n(6)))
			}
			return fmt.Sprintf("follow %d %d %d", g.r.n(4), g.r.n(len(works)), g.r.in(20, 3000))
		}
		return treeWork(g)
	},
	User: []Move{
		{40, func(g *generator, c int) (Step, bool) { // one part of what the model does with a helper stands still
			chat, r := g.open[c], g.r
			g.marker++
			g.last, g.lastBy = chat, c
			next := fmt.Sprintf("[meddle %d %d]", r.n(4), r.n(6))
			if r.one(60) { // the helpers are at their work when it goes on
				next = fmt.Sprintf("[run %d] %s", r.in(5, 1500), r.pick("[stopwork]", "[stopwork]", fmt.Sprintf("[follow %d 0 50]", r.n(4)), next))
			}
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "send", On: g.p.Clients[c].ID, Chat: chat,
				Text: fmt.Sprintf("m%d [%s] %s [look] [say]", g.marker, treeWork(g), next)})
			s := Step{Do: r.pick("hold", "stop", "send", "send"), On: g.p.Clients[c].ID, Chat: chat, When: g.brink(r.pick("called", "helper"))}
			if s.Do == "send" { // or the person has it do something else with that helper just then, not after it
				g.marker++
				s.Mode = "steer"
				s.Text = fmt.Sprintf("m%d [%s] [say]", g.marker, r.pick("stopwork", "stopwork", fmt.Sprintf("meddle %d %d", r.n(4), r.n(6)), fmt.Sprintf("follow %d 0 50", r.n(4))))
			}
			return s, true
		}},
		{40, func(g *generator, c int) (Step, bool) { // one part of what hands on the news of helpers and commands falls behind the others
			r := g.r
			chat := g.work(c, unfinished(g))
			s := Step{Do: "pause", Chat: chat, When: &When{On: "daemon", From: r.pick("helper", "helper", "exit"), File: r.pick("transcript.jsonl$", "transcript.jsonl$", "delegates.jsonl", "jobs.jsonl"),
				Op: r.in(1, 8), After: r.one(60), For: int64(r.in(20, 1500)), Limit: 9000}}
			if r.one(30) {
				s.When.File, s.When.Line, s.When.Op = "transcript.jsonl$", news, r.in(1, 3)
			}
			if r.one(40) {
				g.add(s)
				more := *s.When
				more.Op, more.For = r.in(1, 4), int64(r.in(20, 1500))
				s.When = &more
			}
			return s, true
		}},
	},
	Fault: []Move{
		{40, loseAccount},
		{60, func(g *generator, c int) (Step, bool) { // helpers wait for news when everything dies, and somebody goes on
			chat := g.work(c, unfinished(g))
			g.add(Step{Do: "kill", On: "daemon", Chat: chat, When: owing(g)})
			if g.r.one(50) { // it takes long to bring a helper back
				g.add(Step{Do: "slowfile", Text: "transcript.jsonl$", Mode: "read", N: g.r.in(20, 600), For: int64(g.r.in(4000, 40000))})
			}
			g.at += g.pause()
			if g.r.one(50) {
				return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}, true
			}
			// More work for a helper that has to be brought back for it, which
			// may take a while, and there is news for its own helpers.
			g.marker++
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [follow %d %d %d] [say]", g.marker, g.r.n(3), g.r.n(len(works)), g.r.in(20, 3000))})
			w := &When{On: "daemon", File: "delegates.jsonl", Op: g.r.in(1, 12), After: true, Locks: g.r.in(1, 1<<g.r.in(1, 9)), For: int64(g.r.in(500, 12000)), Limit: 12000}
			if g.r.one(40) { // and the one who writes them down is slower than the one who brings the helper back
				w = &When{On: "daemon", File: "transcript.jsonl$", Line: news, Op: g.r.in(1, 4), For: int64(g.r.in(100, 4000)), Limit: 12000}
			}
			return Step{Do: "pause", Chat: chat, When: w}, true
		}},
	},
	Model: map[string]func(t *Round, d directive){
		"crew":  func(t *Round, d directive) { t.crew(d, false) },
		"heirs": func(t *Round, d directive) { t.crew(d, true) },
		"hush": func(t *Round, _ directive) { // waits for its work without a word to the one that called it
			t.Tool("communicate", map[string]any{"content": t.Mark + " waiting", "next": "log_quietly_and_end_turn"})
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
