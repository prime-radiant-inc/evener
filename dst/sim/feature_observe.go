//go:build dst

package sim

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// sights are what can be seen of a session from elsewhere, for a watch. With
// several kinds, or all of them, every single one is told.
var sights = [][]string{{"assistant.tool"}, {"communicate"}, {"job.notification"}, {"*"}, {"communicate", "job.notification"}}

// sight writes the arguments of a watch on a session that tells of every n-th
// thing of a kind.
func sight(t *Round, source string, kind, every int) map[string]any {
	kinds := sights[kind%len(sights)]
	args := map[string]any{"operation": "create", "source": source, "events": kinds, "note": "V-" + t.ID(0)}
	if len(kinds) == 1 && kinds[0] != "*" && every > 1 {
		args["every"] = every
	}
	return args
}

// lookouts are the tasks of helpers that watch while they work, for a helper
// number, a time in ms and a kind of sight: the one that called them, a command
// of their own, a helper of their own, themselves.
var lookouts = []string{
	"[load job_watch][oversee %[3]d 1][run %[2]d][say]",
	"[load job_watch][oversee %[3]d 2][jobs 2 %[2]d][x3 run 40][say]",
	"[load job_watch][ticks 4 %[2]d][spy 0][say]",
	"[load job_watch][ticks 3 %[2]d][spy 0][spy 1][run %[2]d][say]",
	"[load job_watch][crew %[1]d1 2 2 %[2]d][attend 0 %[3]d 1][x3 run 30][say]",
	"[load job_watch][attend 9 %[3]d 1][jobs 2 %[2]d][run 50][say]",
}

// watching has somebody watch while there is something to see.
func watching(g *generator) string {
	ms := g.r.in(20, 3000)
	busy := g.r.pick("many 3 60", "x4 run 20", "tell] [run 100] [tell", "jobs 3 400", "run 900")
	if g.r.one(50) { // helpers that watch
		first, n := g.hire(4)
		return fmt.Sprintf("posts %d %d %d %d %d] [%s", first, n, g.r.n(len(lookouts)), ms, g.r.n(len(sights)), busy)
	}
	watch := fmt.Sprintf("attend %d %d %d", g.r.n(4), g.r.n(len(sights)), g.r.in(1, 3))
	if g.r.one(40) {
		watch += fmt.Sprintf("] [attend %d %d 1", g.r.n(4), g.r.n(len(sights)))
	}
	kind := g.r.n(len(works))
	first, n := g.hire(kind)
	return fmt.Sprintf("load job_watch] [crew %d %d %d %d] [%s] [%s", first, n, kind, ms, watch, busy)
}

// observe: work is watched from elsewhere. A conversation watches its helpers
// and itself; helpers watch the one that called them, their own commands and
// their own helpers. Each message of a watch reaches the watcher once, whoever
// of the two is at work, at rest or gone.
var _ = Register(&Feature{
	Name:         "observe",
	ScriptWeight: 90,
	Script:       watching,
	Fault: []Move{
		{100, func(g *generator, c int) (Step, bool) { // one goroutine falls behind while it hands on what a watch saw
			r := g.r
			chat := g.work(c, watching(g))
			for range r.in(1, 5) {
				g.add(Step{Do: "pause", Chat: chat, When: &When{On: "daemon", Op: r.in(1, 25), File: r.pick("jobs.jsonl", "jobs.jsonl", "transcript.jsonl$", "delegates.jsonl"),
					After: r.one(60), For: int64(r.in(20, 1500)), Limit: 6000}})
			}
			return Step{Do: "open", On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
	},
	Model: map[string]func(t *Round, d directive){
		"posts": func(t *Round, d directive) { // n helpers from number first on that watch
			for i := range max(d.m, 1) {
				task := fmt.Sprintf("d%[1]d "+lookouts[(d.arg(0)+i)%len(lookouts)], d.n+i, max(d.arg(1)/(i+1), 20), d.arg(2))
				t.Tool("delegate", map[string]any{"intent": "Watching", "prompt": task, "name": fmt.Sprintf("helper-%d", d.n+i), "watch_parent": true})
			}
		},
		"oversee": func(t *Round, d directive) { t.Tool("job_watch", sight(t, "parent", d.n, d.m)) },
		"attend": func(t *Round, d directive) { // a helper, or itself if there is none of that number
			all := t.ids(helperID)
			source := "self"
			if d.n < 9 && len(all) > 0 {
				source = all[d.n%len(all)]
			}
			t.Tool("job_watch", sight(t, source, d.m, d.arg(0)))
		},
	},
})

// watchWord is a message of a watch as the session that watches for others has
// saved it.
type watchWord struct {
	Kind string `json:"kind"`
	Sent *struct {
		Key       watchKey `json:"key"`
		ID        string   `json:"delivery_id"`
		Seq       int      `json:"update_seq"`
		Session   string   `json:"receiver_session_id"`
		Helper    string   `json:"receiver_delegate_id"`
		Confirmed bool     `json:"stable_receiver"` // the watcher confirms it
	} `json:"watch_send"`
}

type watchKey struct {
	Session    string `json:"visible_session_id"`
	Watch      string `json:"watch_id"`
	Target     string `json:"watch_target"`
	Identity   string `json:"resolved_watched_identity"`
	To         string `json:"resolved_send_to"`
	Generation string `json:"watch_generation"`
}

// checkWatches looks at the messages of watches in one conversation and its
// helpers. A message counts as delivered once and is in the record of the
// watcher then, and none waits for ever. A later message of the same watch
// replaces one that still waits.
func (r *Runner) checkWatches(c *Chat, sessions map[string]*Record, names map[string]string, calm map[string]bool) {
	type word struct {
		id, to string
		seq    int
		told   bool
	}
	for _, session := range slices.Sorted(maps.Keys(sessions)) {
		last, order := map[watchKey]*word{}, []watchKey(nil)
		times := map[string]int{}
		jsonLines(filepath.Join(filepath.Dir(c.File), session, "jobs.jsonl"), func(x watchWord) {
			if x.Sent == nil || !x.Sent.Confirmed {
				return
			}
			w := last[x.Sent.Key]
			if w == nil {
				w = &word{seq: -1}
				last[x.Sent.Key], order = w, append(order, x.Sent.Key)
			}
			if x.Sent.Seq < w.seq {
				return
			}
			*w = word{id: fmt.Sprintf("watch:%s:%d", x.Sent.ID, x.Sent.Seq), seq: x.Sent.Seq, told: w.told && x.Sent.Seq == w.seq, to: x.Sent.Session}
			switch strings.TrimPrefix(x.Kind, "watch_send_") {
			case "delivered":
				w.told = true
				if times[w.id]++; times[w.id] == 2 {
					r.W.fault("repeated", fmt.Sprintf("message %s of a watch in %s was delivered to %s more than once", w.id, names[session], names[w.to]))
				}
				if rec := sessions[w.to]; rec != nil && rec.notices()[w.id] == 0 {
					r.W.fault("lost", fmt.Sprintf("message %s of a watch counts as delivered, but %s never got it", w.id, names[w.to]))
				}
			case "dropped", "evicted":
				w.told = true
			}
		})
		for _, k := range order {
			if w := last[k]; !w.told && calm[session] && (sessions[w.to] == nil || calm[w.to]) {
				r.W.fault("stuck", fmt.Sprintf("message %s of a watch in %s waits to be delivered to %s for ever", w.id, names[session], names[w.to]))
			}
		}
	}
}
