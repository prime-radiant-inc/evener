//go:build dst

package sim

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// halt: a person stops one command or one helper of a conversation, often when
// it is about to end by itself. That one ends, once; the others go on.
var _ = Register(&Feature{
	Name:         "halt",
	ScriptWeight: 90,
	Script: func(g *generator) string {
		if g.r.one(50) {
			return fmt.Sprintf("jobs %d %d", g.r.in(1, 4), g.r.in(200, 20000))
		}
		return treeWork(g)
	},
	User: []Move{
		{35, func(g *generator, c int) (Step, bool) {
			s := Step{Do: "stop-job", On: g.p.Clients[c].ID, Chat: g.open[c], N: g.r.n(4)}
			if g.r.one(40) {
				s.When = g.brink("exit")
			}
			return s, true
		}},
		{35, func(g *generator, c int) (Step, bool) {
			s := Step{Do: "stop-helper", On: g.p.Clients[c].ID, Chat: g.open[c], N: g.r.n(4)}
			if g.r.one(40) {
				s.When = g.brink("helper")
			}
			return s, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"stop-job": func(r *Runner, c *Client, s Step) {
			chat := r.Chats[r.onScreen(c, s.Chat)]
			if chat == nil || chat.File == "" {
				return
			}
			jobs := readJobs(chat.file("jobs.jsonl"))
			if id := pickWork(jobs, s.N, func(w *work) bool { return w.background && w.ended == 0 }); id != "" {
				r.wish(c, s, map[string]any{"job": id}, "evener/jobs/stop", map[string]any{"mode": "job", "job": map[string]any{"ref": r.refOf(chat), "jobId": id}})
			}
		},
		"stop-helper": func(r *Runner, c *Client, s Step) {
			chat := r.Chats[r.onScreen(c, s.Chat)]
			if chat == nil || chat.File == "" {
				return
			}
			helpers := readHelpers(chat.file("delegates.jsonl"))
			if id := pickWork(helpers, s.N, func(h *helper) bool { return h.open }); id != "" {
				r.wish(c, s, map[string]any{"helper": cmp.Or(chat.Host, "local") + ":" + helpers[id].session}, "evener/delegate/stop", map[string]any{"ref": nil, "delegateId": id})
			}
		},
	},
	Check: func(r *Runner, _ *Evidence) {
		ran := map[string]*Execution{}
		for _, x := range r.W.Ran {
			ran[x.Mark] = x
		}
		for _, c := range r.chats() {
			if c.File == "" || c.Gone == "deleted" {
				continue
			}
			jobs, helpers := readJobs(c.file("jobs.jsonl")), readHelpers(c.file("delegates.jsonl"))
			for _, d := range r.W.Decided {
				if d.What != "halted" || d.At == 0 {
					continue
				}
				if w := jobs[d.Of]; w != nil {
					if w.ended == 0 && c.Daemon != nil && !c.Daemon.Exited {
						r.W.fault("unheeded", fmt.Sprintf("%s of chat %d was stopped by %s at %v and still counts as running", d.Of, c.Slot, d.Client, d.At))
					}
					if x := ran[w.mark]; x != nil && x.Ended && time.Duration(x.Until)*time.Microsecond > d.At+5*time.Second {
						r.W.fault("unheeded", fmt.Sprintf("%s of chat %d was stopped by %s at %v, but its command went on to the end", d.Of, c.Slot, d.Client, d.At))
					}
				}
				if h := helpers[d.Of]; h != nil && h.open && c.Daemon != nil && !c.Daemon.Exited {
					r.W.fault("unheeded", fmt.Sprintf("helper %s of chat %d was stopped by %s at %v and is still at work", h.name, c.Slot, d.Client, d.At))
				}
			}
		}
	},
})

// file is a file that a conversation keeps besides its record.
func (c *Chat) file(name string) string {
	return filepath.Join(strings.TrimSuffix(c.File, ".transcript.jsonl"), name)
}

// pickWork chooses some work that goes on, or else any.
func pickWork[T any](all map[string]T, n int, goesOn func(x T) bool) string {
	ids := slices.Sorted(maps.Keys(all))
	if now := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !goesOn(all[id]) }); len(now) > 0 {
		ids = now
	}
	if len(ids) == 0 {
		return ""
	}
	return ids[n%len(ids)]
}
