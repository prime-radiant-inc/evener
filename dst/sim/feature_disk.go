//go:build dst

package sim

import (
	"slices"
	"syscall"

	"primeradiant.com/evener/dst/kernel"
)

// daemonFiles and hubFiles are parts of the paths of what these save.
var (
	daemonFiles = []string{
		"transcript.jsonl$", "mutations/", ".meta.json", "jobs.jsonl", "delegates.jsonl", ".log.jsonl", "tasks/",
		".jsonl.index-", ".boot-generation", ".attention",
	}
	hubFiles   = []string{"creations/", ".meta.json", ".jsonl.index-", "index.db", "/run/", "hostops/"}
	savedFiles = slices.Concat(daemonFiles, hubFiles)
)

// news stands in the line of a transcript that tells a conversation or a helper
// what became of work that it ordered. Whoever has the news writes it, also into
// the transcript of a helper that is not there at that moment.
const news = `"attention_id":"`

// lineKinds are the kinds of lines in the files that a daemon writes line by
// line. A plan names one where the point is what the daemon wants to keep, and
// not how many writes came before.
var lineKinds = map[string][]string{
	"transcript.jsonl$": {"USER_INPUT", "STEERING", "ASSISTANT", "COMMUNICATE", "TOOL_RESULTS", "TURN_COMPLETION", "TURN_REOPEN", "NOTICE", "SUMMARY", "CHECKPOINT", "ATTENTION_RESOLUTION"},
	"jobs.jsonl":        {"job_started", "job_finished", "job_notification_pending", "job_notification_delivered", "watch_registered", "watch_send_pending", "watch_send_delivered", "watch_cleared"},
	"delegates.jsonl": {"delegate_created", "delegate_run_started", "delegate_terminal_prepared", "delegate_run_finished", "delegate_delivery_acknowledged", "delegate_attention_queued", "delegate_attention_resolved",
		"delegate_attention_held", "delegate_update_posted", "delegate_subtree_stop_requested", "delegate_subtree_stop_completed"},
}

// lineOf picks a kind of line in file, or "" where lines have none.
func (g *generator) lineOf(file string) string {
	kinds := lineKinds[file]
	if len(kinds) == 0 {
		return ""
	}
	return `"kind":"` + kinds[g.r.n(len(kinds))] + `"`
}

// fileOf picks a kind of file that a program writes, often one of the two that
// hold what people and models said.
func (g *generator) fileOf(on string) string {
	switch {
	case on == "hub":
		return hubFiles[g.r.n(len(hubFiles))]
	case g.r.one(35):
		return daemonFiles[g.r.n(2)]
	default:
		return daemonFiles[g.r.n(len(daemonFiles))]
	}
}

// unsaved has one save fail, and for a while what follows it on the same file.
func (g *generator) unsaved() Step {
	on := g.r.pick("daemon", "daemon", "daemon", "hub")
	s := Step{Do: "fail", On: on, Chat: g.target(), Text: g.fileOf(on), N: g.r.in(1, 12),
		Mode: g.r.pick("io", "io", "space"), For: int64(g.r.pickInt(0, 0, 20, 300, 5000))}
	if on == "daemon" && g.r.one(50) {
		if s.Line = g.lineOf(s.Text); s.Line != "" {
			s.N = 1 + g.r.weighted([]int{60, 25, 15})
		}
	}
	return s
}

var _ = Register(&Feature{
	Name: "disk",
	Fault: []Move{
		{40, func(g *generator, _ int) (Step, bool) {
			// Half of the crashes aim at one kind of file, so rare ones get their share.
			on := g.r.pick("daemon", "daemon", "hub")
			return Step{Do: "crash", On: on, Chat: g.target(), Text: g.fileOf(on), N: g.r.in(1, 8),
				Mode: g.r.pick("before", "during", "during", "after"), For: g.hold()}, true
		}},
		{30, func(g *generator, _ int) (Step, bool) { return g.unsaved(), true }},
		{30, func(g *generator, _ int) (Step, bool) {
			s := Step{Do: "badfile", Text: savedFiles[g.r.n(len(savedFiles))], Mode: g.r.pick("read", "write", "sync", "replace"), For: g.hold()}
			if g.r.one(40) { // from the next save on
				s.Chat, s.Text, s.When = g.target(), g.fileOf("daemon"), g.brink(g.r.pick("said", "said", "called", "helper", "exit"))
				s.When.For = int64(g.r.in(0, 5))
			}
			if s.Mode == "sync" && g.r.one(60) {
				s.N = g.r.in(5, 1000)
			}
			return s, true
		}},
		{20, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "slowfile", Text: savedFiles[g.r.n(len(savedFiles))], Mode: g.r.pick("read", "read", "write", "sync"), N: g.r.in(5, g.r.pickInt(50, 1000)), For: g.hold()}, true
		}},
		{15, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "outage", On: "provider", For: g.hold()}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"badfile": func(r *Runner, _ *Client, s Step) {
			r.badFiles("bad file", s, &kernel.BadFiles{Match: s.Text, Op: s.Mode, Errno: syscall.EIO, After: ms2(s.N)})
		},
		"slowfile": func(r *Runner, _ *Client, s Step) {
			r.badFiles("slow file", s, &kernel.BadFiles{Match: s.Text, Op: s.Mode, After: ms2(s.N)})
		},
		"outage": func(r *Runner, _ *Client, s Step) {
			p := r.W.Provider
			p.Down = true
			r.lasts("outage", "outage", s.For, strikes(&p.Missed, r.due(s, "nobody asked the model")), func() { p.Down = false })
		},
	},
})

// badFiles has files fail or be slow for a while, on the machine of the
// conversation that the step names, or else on the first.
func (r *Runner) badFiles(what string, s Step, b *kernel.BadFiles) {
	b.Begin = r.due(s, "nobody used such a file")
	m := r.W.K.First()
	if c := r.Chats[s.Chat]; c != nil && c.Host == farHost {
		m = r.W.Far.Machine
	}
	r.later(what, s.For, m.AddBad(b))
}
