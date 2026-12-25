//go:build dst

package sim

import (
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// lives names the points in the life of a process at which a step can happen.
var lives = map[string]kernel.Life{
	"spawned": kernel.Spawned, "listens": kernel.Listens, "called": kernel.Called, "dying": kernel.Dying, "dead": kernel.Dead,
}

// turn is one process coming to one of these points.
type turn struct {
	p    *kernel.Proc
	what kernel.Life
	at   time.Duration
}

// watchLives follows the processes of the installation, and learns which
// daemon belongs to which conversation before it has saved anything.
func (r *Runner) watchLives() {
	r.W.K.OnLife = func(p *kernel.Proc, what kernel.Life) {
		if what == kernel.Spawned && serves(p) {
			if c := r.meant(p); c != nil {
				c.runsIn(p)
			}
		}
		r.turns = append(r.turns, turn{p, what, r.W.Now()})
	}
}

func serves(p *kernel.Proc) bool { return len(p.Argv) > 1 && p.Argv[1] == "serve" }

// meant finds the conversation that a new daemon was started for: the one it
// is told to resume, or else the first that has none yet.
func (r *Runner) meant(p *kernel.Proc) *Chat {
	id := ""
	if i := slices.Index(p.Argv, "--resume"); i > 0 && i+1 < len(p.Argv) {
		id = p.Argv[i+1]
	}
	for _, c := range r.chats() {
		if c.ID == id && (id != "" || c.Daemon == nil || c.Daemon.Exited) {
			return c
		}
	}
	return nil
}

// is reports whether a process is the one that a step waits for.
func (r *Runner) is(p *kernel.Proc, s Step) bool {
	far := r.W.Far != nil && p.On == r.W.Far.Machine
	switch s.When.On {
	case "hub", farHost:
		return far == (s.When.On == farHost) && len(p.Argv) == 2 && base(p.Exe) == "evener" && p.Argv[1] == "hub"
	case "daemon":
		if c := r.Chats[s.Chat]; c != nil && c.ID != "" {
			return c.Daemon == p
		}
		// Nobody can tell yet for which of several new conversations it is.
		return serves(p) && !slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.Daemon == p && c.ID != "" })
	}
	return base(p.Exe) == s.When.On
}

// turned waits until a process comes to the point of its life that the step is
// meant for. If the step before brought it there, that counts.
func (r *Runner) turned(s Step, limit time.Duration) bool {
	var at time.Duration
	met := r.W.Run(limit, func() bool {
		n := 0
		for _, t := range r.turns {
			if t.what == lives[s.When.At] && r.is(t.p, s) {
				if n++; n == s.When.Op {
					at = t.at
					return true
				}
			}
		}
		return false
	})
	r.W.K.Trace.Note("plan", "turn", strings.Join([]string{s.When.On, s.When.At, map[bool]string{true: "came", false: "never came"}[met]}, " "))
	if met {
		r.W.Run(at+ms2(int(s.When.For))-r.W.Now(), nil)
	}
	return met
}
