//go:build dst

package sim

import (
	"fmt"
	"os"
	"path/filepath"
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
	left, again := map[*kernel.Proc]bool{}, map[*kernel.Proc]bool{}
	r.died, r.signed, r.trying = map[*kernel.Proc]int64{}, map[*kernel.Proc]bool{}, map[*kernel.Proc]int64{}
	r.W.asleep = func(thread string, since int64) bool {
		id := thread[strings.LastIndex(thread, ":")+1:]
		for _, c := range r.chats() {
			if c.ID == id && c.Host == "" && c.Gone == "" && c.Daemon != nil {
				// A program that nobody could find was started in vain, and
				// whoever starts one after the other has not forgotten anybody.
				paused := again[c.Daemon] && r.W.Now().Microseconds()-r.died[c.Daemon] < (revivePause+5*time.Second).Microseconds()
				return c.Daemon.Exited && r.signed[c.Daemon] && r.died[c.Daemon] < since && !paused
			}
		}
		return false
	}
	r.W.K.OnLife = func(p *kernel.Proc, what kernel.Life) {
		if what == kernel.Spawned && serves(p) {
			if c := r.meant(p); c != nil {
				r.checkHeld(c)
				again[p] = c.fell != 0
				c.runsIn(p)
			}
		}
		if what == kernel.Spawned && len(p.Argv) > 1 && p.Argv[1] == "launch-check" {
			r.trying[p] = r.W.Now().Microseconds()
		}
		if what == kernel.Spawned && r.is(p, Step{When: &When{On: "hub"}}) {
			r.hubBorn = r.W.Now().Microseconds()
		}
		switch what {
		case kernel.Dying:
			left[p] = r.signedIn(p)
		case kernel.Dead:
			r.died[p] = r.W.Now().Microseconds()
			for _, c := range r.chats() {
				switch {
				case c.Daemon != p:
				case p.WaitStatus != 0 && (left[p] || r.signedIn(p)):
					c.fell = r.W.Now()
					c.falls++
				case r.signed[p]: // it ended in order
					c.fell = 0
				case c.fell != 0: // started in vain
					c.fell = r.W.Now()
				}
			}
		}
		r.turns = append(r.turns, turn{p, what, r.W.Now()})
	}
}

// signedIn reports whether the file is there by which a hub finds a daemon. A
// daemon that ends in order takes it away.
func (r *Runner) signedIn(p *kernel.Proc) bool {
	_, err := os.Stat(filepath.Join(p.On.Root, "home/.local/state/evener/run", fmt.Sprint(p.Pid)+".json"))
	return err == nil
}

// reviveTries is how many programs a crashed session gets that come up and die
// before they finish anything, and revivePause how long a hub waits at most
// before it starts the next one.
const (
	reviveTries = 7
	revivePause = 30 * time.Second
)

// forsaken returns the messages that a conversation has accepted and not
// finished, whose program crashed: only the hub can start it again. What
// waits because a person stopped, ended, archived or cleared the conversation
// is not among them.
func (r *Runner) forsaken(c *Chat) []*Submission {
	hub := r.W.Hub
	if c.Host == farHost {
		hub = r.W.Far.Hub()
	}
	if c.fell == 0 || c.falls > reviveTries || c.ID == "" || c.Gone != "" || !c.Daemon.Exited || hub == nil || hub.Exited || r.parked(c) {
		return nil
	}
	if d := r.W.decided("archived", c.ID); (d == nil || d.Value == "true") &&
		slices.ContainsFunc(r.W.Decided, func(d *Decision) bool { return d.What == "archived" && d.Of == c.ID && d.Value == "true" }) {
		return nil
	}
	var out []*Submission
	waits := r.accepted()
	for _, s := range r.Sent {
		if s.Chat == c.Slot && s.Taken && s.Withdrawn == "" && waits[s.Marker] && s.At-5e6 > r.leftAt(c) && !r.clearedSince(c, s.At) {
			out = append(out, s)
		}
	}
	return out
}

// restarting reports whether a hub may still be waiting before it starts a
// crashed session again. It keeps that to itself.
func (r *Runner) restarting() bool {
	return slices.ContainsFunc(r.chats(), func(c *Chat) bool {
		return c.fell != 0 && r.W.Now()-c.fell < revivePause+5*time.Second && len(r.forsaken(c)) > 0
	})
}

// checkRestarts looks for sessions that crashed with messages to run and were
// not started again, though all is well and nobody wanted them to stop.
func (r *Runner) checkRestarts() {
	for _, c := range r.chats() {
		for _, s := range r.forsaken(c) {
			r.W.fault("stuck", fmt.Sprintf("message %s of %s waits in chat %d, whose program crashed, and nothing starts it again", s.Marker, s.Client, c.Slot))
		}
	}
}

// checkHeld looks at a conversation whose program crashed when a new one is
// started for it. Once a Stop has found no program there, the hub starts none
// before somebody asks for something else. Only a new hub does not know of it.
// A Stop that comes while the hub is starting the program goes to that one, as
// soon as the client asks again.
func (r *Runner) checkHeld(c *Chat) {
	if c.fell == 0 || c.Host != "" || c.ID == "" {
		return
	}
	var stop *errand
	for _, e := range r.W.errands {
		if e.stop && e.done >= c.fell.Microseconds() && strings.HasSuffix(e.thread, c.ID) {
			stop = e
		}
	}
	if stop == nil || r.hubBorn > stop.asked || r.startingAt(stop.done) {
		return
	}
	since := stop.asked - 120e6 // what was asked for before the Stop may still be under way
	for _, e := range r.W.errands {
		if !e.stop && strings.HasSuffix(e.thread, c.ID) && (e.asked > stop.asked || e.done > stop.asked || e.done == 0 && e.asked > since) {
			return
		}
	}
	if slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Chat == c.Slot && s.At > stop.asked }) {
		return
	}
	r.W.fault("unheeded", fmt.Sprintf("chat %d is started again, though somebody pressed Stop after its program had crashed and nobody has asked for anything since", c.Slot))
}

// startingAt reports whether a hub was starting some daemon at a moment, as
// near as that can be told from outside.
func (r *Runner) startingAt(at int64) bool {
	for p, from := range r.trying {
		if end, over := r.died[p]; from < at+2e4 && (!over || end > at-5e5) {
			return true
		}
	}
	return false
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
