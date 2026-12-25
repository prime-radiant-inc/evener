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

// fileOf picks a kind of file that a program writes.
func (g *generator) fileOf(on string) string {
	if on == "hub" {
		return hubFiles[g.r.n(len(hubFiles))]
	}
	return daemonFiles[g.r.n(len(daemonFiles))]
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
		{40, func(g *generator, _ int) (Step, bool) {
			s := Step{Do: "badfile", Text: savedFiles[g.r.n(len(savedFiles))], Mode: g.r.pick("read", "write", "sync", "replace"), For: g.hold()}
			if g.r.one(40) { // from the next save on
				s.Chat, s.Text, s.When = g.target(), daemonFiles[g.r.n(len(daemonFiles))], g.brink(g.r.pick("said", "said", "called", "helper", "exit"))
				s.When.For = int64(g.r.in(0, 5))
			}
			return s, true
		}},
		{15, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "outage", On: "provider", For: g.hold()}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"badfile": func(r *Runner, _ *Client, s Step) {
			d := &r.W.K.Disk
			b := kernel.BadFiles{Match: s.Text, Op: s.Mode, Errno: syscall.EIO}
			d.Bad = append(d.Bad, b)
			r.later("bad file", s.For, func() {
				if i := slices.Index(d.Bad, b); i >= 0 {
					d.Bad = slices.Delete(d.Bad, i, i+1)
				}
			})
		},
		"outage": func(r *Runner, _ *Client, s Step) {
			r.W.Provider.Down = true
			r.later("outage", s.For, func() { r.W.Provider.Down = false })
		},
	},
})
