//go:build dst

package sim

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// overlook: a person looks at the lists of commands and helpers of a
// conversation, also of one that nothing runs for. However often and whenever
// somebody looked before, the lists hold what is saved: every command and
// every helper once, each at an end if it has one.
var _ = Register(&Feature{
	Name: "overlook",
	User: []Move{
		{45, func(g *generator, c int) (Step, bool) {
			s := Step{Do: "overlook", Chat: g.open[c]}
			if g.r.one(40) {
				s.When = &When{On: "daemon", Op: g.r.in(1, 12), File: g.r.pick("jobs.jsonl", "delegates.jsonl"), After: g.r.one(50), For: int64(g.r.in(10, 1000)), Limit: 6000}
			}
			return s, true
		}},
	},
	Fault: []Move{
		{30, func(g *generator, c int) (Step, bool) { // the daemon dies while it writes about work, and somebody looks before and after it goes on
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			g.marker++
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [%s] [say]", g.marker, r.pick(treeWork(g), fmt.Sprintf("jobs %d %d", r.in(1, 4), r.in(20, 2000))))})
			g.add(Step{Do: "crash", On: "daemon", Chat: chat, Text: r.pick("jobs.jsonl", "delegates.jsonl"), N: r.in(1, 8), Mode: r.pick("before", "during", "during", "after")})
			g.at += int64(r.in(100, 5000))
			g.add(Step{Do: "overlook", Chat: chat})
			g.at += g.pause()
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()})
			g.at += int64(r.in(100, 5000))
			return Step{Do: "overlook", Chat: chat}, true
		}},
		{30, func(g *generator, c int) (Step, bool) { // the disk takes long over what is saved about work and then refuses it, and somebody looks meanwhile
			chat, r := g.open[c], g.r
			if chat == 0 {
				return Step{}, false
			}
			g.marker++
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [%s] [say]", g.marker, r.pick(treeWork(g), fmt.Sprintf("jobs %d %d", r.in(1, 4), r.in(20, 2000))))})
			takes := r.in(50, 2000) // the next one succeeds, or fails too
			g.add(Step{Do: "badfile", Text: r.pick("jobs.jsonl", "delegates.jsonl"), Mode: "sync", N: takes, For: int64(r.in(20, r.pickInt(takes, 4000)))})
			for range r.in(1, 4) {
				g.at += int64(r.in(10, 1000))
				g.add(Step{Do: "overlook", Chat: chat})
			}
			g.at += g.pause()
			g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()})
			return Step{Do: "overlook", Chat: chat}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"overlook": func(r *Runner, _ *Client, s Step) {
			if c := r.Chats[s.Chat]; c != nil && c.ID != "" {
				r.call("evener/thread/jobs/list", map[string]any{"ref": r.refOf(c), "scope": "session"}, r.step.heard())
				r.call("evener/thread/delegates/list", map[string]any{"ref": r.refOf(c), "scope": "subtree"}, r.step.heard())
				r.call("evener/jobs/list", map[string]any{"ref": r.refOf(c)}, r.step.heard())
			}
		},
	},
	Check: func(r *Runner, _ *Evidence) {
		for _, c := range r.chats() {
			if c.ID != "" && c.File != "" && c.Gone == "" && c.Host == "" {
				r.checkLists(c)
			}
		}
	},
})

type listed struct {
	Page struct {
		Next     string `json:"nextCursor"`
		Complete bool   `json:"complete"`
		Issues   []struct {
			Code string `json:"code"`
		} `json:"issues"`
	} `json:"page"`
	Jobs []struct {
		ID       string `json:"jobId"`
		Terminal bool   `json:"terminal"`
	} `json:"jobs"`
	Helpers []struct {
		ID       string `json:"delegateId"`
		Terminal bool   `json:"terminal"`
	} `json:"delegates"`
}

// unlisted reports whether a file is damaged from which a conversation lists its
// work.
func (r *Runner) unlisted(c *Chat) bool {
	return slices.ContainsFunc(r.spoils, func(s spoiled) bool {
		return s.chat == c && slices.Contains([]string{"jobs", "helper jobs", "helpers", "record", "helper record"}, s.kind)
	})
}

// checkLists compares the lists of a conversation's work with what is saved.
func (r *Runner) checkLists(c *Chat) {
	list := func(what, scope string) (shown map[string]bool, ok bool) {
		shown = map[string]bool{}
		cursor := ""
		for range 50 {
			params := map[string]any{"ref": r.refOf(c), "scope": scope, "limit": 100}
			if cursor != "" {
				params["cursor"] = cursor
			}
			var x listed
			if !r.ask("evener/thread/"+what+"/list", params, &x) {
				r.W.fault("refused", fmt.Sprintf("the hub does not list the %s of chat %d", what, c.Slot))
				return nil, false
			}
			add := func(id string, ended bool) {
				if _, twice := shown[id]; twice {
					r.W.fault("repeated", fmt.Sprintf("%s is twice in the list of the %s of chat %d", id, what, c.Slot))
				}
				shown[id] = ended
			}
			for _, j := range x.Jobs {
				add(j.ID, j.Terminal)
			}
			for _, h := range x.Helpers {
				add(h.ID, h.Terminal)
			}
			for _, i := range x.Page.Issues {
				if !r.unlisted(c) { // a list has to say so when the disk has lost a part of it
					r.W.fault("incomplete", fmt.Sprintf("the list of the %s of chat %d leaves something out: %s", what, c.Slot, i.Code))
				}
			}
			if cursor = x.Page.Next; cursor == "" {
				return shown, true
			}
		}
		return shown, true
	}
	compare := func(what, scope string, saved map[string]bool) { // whether each has ended
		shown, ok := list(what, scope)
		if !ok {
			return
		}
		for _, id := range slices.Sorted(maps.Keys(saved)) {
			if ended, there := shown[id]; !there {
				r.W.fault("disagree", fmt.Sprintf("%s is saved, but not in the list of the %s of chat %d", id, what, c.Slot))
			} else if ended != saved[id] {
				r.W.fault("disagree", fmt.Sprintf("%s in the list of the %s of chat %d: ended %v, but saved as %v", id, what, c.Slot, ended, saved[id]))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(shown)) {
			if _, there := saved[id]; !there {
				r.W.fault("disagree", fmt.Sprintf("%s is in the list of the %s of chat %d, but not saved", id, what, c.Slot))
			}
		}
	}
	helpers := readHelpers(c.file("delegates.jsonl"))
	atWork := map[string]bool{}
	own, below, all := map[string]bool{}, map[string]bool{}, map[string]bool{}
	read := func(session string) {
		for id, w := range readJobs(filepath.Join(filepath.Dir(c.File), session, "jobs.jsonl")) {
			if w.owner != session { // a copy that a helper sent up
				continue
			}
			all[id] = w.ended > 0
			if w.background {
				below[id] = w.ended > 0
				if session == c.ID {
					own[id] = w.ended > 0
				}
			}
		}
	}
	read(c.ID)
	for id, h := range helpers {
		atWork[id] = !h.open
		read(h.session)
	}
	if r.unlisted(c) {
		return
	}
	compare("jobs", "session", own)
	compare("jobs", "subtree", below)
	compare("delegates", "subtree", atWork)
	// The tree of all work leaves out what is old, but invents nothing.
	var tree any
	if !r.ask("evener/jobs/list", map[string]any{"ref": r.refOf(c)}, &tree) {
		r.W.fault("refused", fmt.Sprintf("the hub does not show the tree of the work of chat %d", c.Slot))
		return
	}
	shown := map[string]bool{}
	var walk func(x any)
	walk = func(x any) {
		switch x := x.(type) {
		case []any:
			for _, y := range x {
				walk(y)
			}
		case map[string]any:
			if id, _ := x["jobId"].(string); strings.HasPrefix(id, "job_") {
				shown[id], _ = x["terminal"].(bool)
			}
			for _, k := range slices.Sorted(maps.Keys(x)) {
				walk(x[k])
			}
		}
	}
	walk(tree)
	for _, id := range slices.Sorted(maps.Keys(shown)) {
		if ended, there := all[id]; !there {
			r.W.fault("disagree", fmt.Sprintf("%s is in the tree of the work of chat %d, but not saved", id, c.Slot))
		} else if ended != shown[id] {
			r.W.fault("disagree", fmt.Sprintf("%s in the tree of the work of chat %d: ended %v, but saved as %v", id, c.Slot, shown[id], ended))
		}
	}
}
