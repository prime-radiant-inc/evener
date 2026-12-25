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

var _ = Register(&Feature{
	Name: "disk",
	Fault: []Move{
		{40, func(g *generator, _ int) (Step, bool) {
			// Half of the crashes aim at one kind of file, so rare ones get their share.
			on := g.r.pick("daemon", "daemon", "hub")
			return Step{Do: "crash", On: on, Chat: g.target(), Text: g.fileOf(on), N: g.r.in(1, 8),
				Mode: g.r.pick("before", "during", "during", "after"), For: g.hold()}, true
		}},
		{30, func(g *generator, _ int) (Step, bool) { // one save, and what follows it on the same file
			on := g.r.pick("daemon", "daemon", "daemon", "hub")
			return Step{Do: "fail", On: on, Chat: g.target(), Text: g.fileOf(on), N: g.r.in(1, 12),
				Mode: g.r.pick("io", "io", "space"), For: int64(g.r.pickInt(0, 0, 20, 300, 5000))}, true
		}},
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
			r.badFiles("bad file", s, kernel.BadFiles{Match: s.Text, Op: s.Mode, Errno: syscall.EIO, After: ms2(s.N)})
		},
		"slowfile": func(r *Runner, _ *Client, s Step) {
			r.badFiles("slow file", s, kernel.BadFiles{Match: s.Text, Op: s.Mode, After: ms2(s.N)})
		},
		"outage": func(r *Runner, _ *Client, s Step) {
			r.W.Provider.Down = true
			r.later("outage", s.For, func() { r.W.Provider.Down = false })
		},
	},
})

// badFiles has files fail or be slow for a while.
func (r *Runner) badFiles(what string, s Step, b kernel.BadFiles) {
	d := &r.W.K.Disk
	d.Bad = append(d.Bad, b)
	r.later(what, s.For, func() {
		if i := slices.Index(d.Bad, b); i >= 0 {
			d.Bad = slices.Delete(d.Bad, i, i+1)
		}
	})
}
