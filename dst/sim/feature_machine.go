//go:build dst

package sim

import (
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// Sessions on another machine: the hub reaches the hub of a second machine
// through ssh, and people use the sessions there like their own.
var _ = Register(&Feature{
	Name:   "machine",
	Setup:  setupFar,
	Ready:  readyFar,
	Settle: settleFar,
	Begin: func(g *generator, s *Step) int64 {
		if !g.r.one(75) {
			return 0
		}
		s.Host = farHost
		if g.r.one(20) {
			return 0
		}
		return int64(g.r.in(800, 3000) + 12*g.p.Slow) // it takes several round trips
	},
	Fault: []Move{
		{25, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "cut", On: "ssh", Mode: g.r.pick("reset", "silent"), For: g.hold()}, true
		}},
		{25, func(g *generator, _ int) (Step, bool) { return Step{Do: "stall", On: "ssh", For: g.away()}, true }},
		{10, func(*generator, int) (Step, bool) { return Step{Do: "vanish", On: "ssh"}, true }},
		{20, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "far-hub", Mode: g.r.pick("kill", "kill", "term"), For: g.hold()}, true
		}},
		{15, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "far-hub", Mode: g.r.pick("before", "during", "after"), N: g.r.in(1, 60), For: g.hold()}, true
		}},
		{15, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "reboot", Mode: g.r.pick("", "lazy"), For: int64(g.r.in(3000, 90000))}, true
		}},
		{25, func(g *generator, c int) (Step, bool) { // the hub dies while the other one is busy with its request
			if g.open[c] == 0 {
				return Step{}, false
			}
			g.send(c, g.open[c], g.r.pick("", "", "queue", "steer"))
			w := &When{On: farHost, Op: g.r.in(1, 8), After: g.r.one(50), For: int64(g.r.in(1, 900)), Limit: 1500}
			return Step{Do: "kill", On: "hub", For: g.hold(), When: w}, true
		}},
		{35, func(g *generator, c int) (Step, bool) { // the channel ends while a message is on its way
			far := func(s Step) bool { return s.Do == "start" && s.Host == farHost && s.Chat == g.open[c] }
			if slices.ContainsFunc(g.p.Steps, far) {
				g.send(c, g.open[c], g.r.pick("", "", "queue", "steer"))
			} else {
				at := g.at
				g.start(c)
				g.at = at
			}
			s := Step{Do: "cut", On: "ssh", Chat: g.open[c], Mode: g.r.pick("reset", "reset", "silent"), For: g.hold()}
			if g.r.one(30) { // anywhere between the two hubs
				g.at += int64(g.r.in(0, 30+4*g.p.Slow))
			} else {
				s.When = &When{On: g.r.pick(farHost, farHost, "daemon", "hub"), Op: g.r.in(1, 8), After: g.r.one(50), For: int64(g.r.in(1, 900)), Limit: 1500}
			}
			return s, true
		}},
		{20, func(g *generator, c int) (Step, bool) { // the answer to a start is lost, and the person presses Start again
			if g.chats >= 4 {
				return Step{}, false
			}
			g.start(c)
			start := len(g.p.Steps) - 1
			if s := &g.p.Steps[start]; s.Do != "start" {
				return Step{}, false // the conversation was there before
			}
			g.p.Steps[start].Host = farHost
			at, id := g.p.Steps[start].At, g.p.Clients[c].ID
			cut := Step{At: at, Do: "cut", On: "ssh", Mode: "silent", For: int64(g.r.in(1, 200))}
			cut.When = &When{On: g.r.pick(farHost, farHost, "hub"), Op: g.r.in(1, 40), After: g.r.one(50), For: int64(g.r.in(1, 900)), Limit: 1500}
			away := g.r.span(2_000, 60_000)
			g.p.Steps = append(g.p.Steps, cut, Step{At: at + 1, Do: g.r.pick("stall", "cut"), On: "ssh", For: away})
			if last := &g.p.Steps[len(g.p.Steps)-1]; last.Do == "cut" {
				last.Mode = "reset"
			}
			g.at = max(g.at, at+2)
			for range g.r.in(0, 2) {
				g.at += g.r.span(100, int(away))
				g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "press", On: id})
			}
			g.at += g.r.span(100, int(away))
			return Step{Do: "press", On: id}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){"far-hub": stopFarHub, "reboot": reboot, "press": pressStart},
})

// away is how long the other machine cannot be reached, in ms: often longer
// than ssh waits for a sign of life.
func (g *generator) away() int64 {
	if g.r.one(50) {
		return g.hold()
	}
	return int64(g.r.in(40000, 180000))
}

func setupFar(r *Runner) error {
	w := r.W
	if err := w.AddFar(); err != nil {
		return err
	}
	n, slow := w.K.Net, ms2(r.Plan.Slow)
	ssh := n.NewLink("ssh", 200*time.Microsecond+slow/2, 3*time.Millisecond+slow)
	ssh.Forgets = 15 * time.Minute // sshd asks for no sign of life
	r.links["ssh"], n.Between = ssh, ssh
	r.links["far-daemons"] = n.NewLink("far-daemons", 20*time.Microsecond, 400*time.Microsecond)
	near := n.LinkOf
	n.LinkOf = func(from, to *kernel.Proc) *kernel.Link {
		switch {
		case from.On != to.On:
			return ssh
		case !w.remote(from):
			return near(from, to)
		case to.Label == farHost+":provider":
			return r.links["model"]
		case from.Label == farHost+":hub":
			return r.links["far-daemons"]
		}
		return nil
	}
	w.Far.Volatile()
	if err := w.Far.Boot(); err != nil {
		return err
	}
	if !w.Run(30*time.Second, func() bool { return w.Far.Listening(w.HubPort) }) {
		w.fault("start", "the hub of the other machine did not start within 30 s")
	}
	return nil
}

func readyFar(r *Runner) {
	if w := r.W; !w.stopped() && !r.versions.farOlder() && !w.Run(time.Minute, w.Far.attached) {
		w.fault("unreachable", "the hub did not attach to the other machine within a minute of its start")
	}
	r.disturb(detached) // the clients learn a moment later that it is over
	watchLink(r)
}

const detached = "detached"

// watchLink counts the times without a channel to the other machine among the
// troubles: what a person asks of it then may be turned down.
func watchLink(r *Runner) {
	var out *trouble
	var look func()
	look = func() {
		if up := r.W.Far.attached(); up && out != nil {
			out.to, out = r.W.Now(), nil
		} else if !up && out == nil {
			out = r.disturb(detached)
			out.to = lasting
		}
		r.W.After(500*time.Millisecond, look)
	}
	look()
}

// apart reports whether a request for a conversation of the other machine was
// made while the machines had no channel, or just after. The person could not
// see then what others did.
func (r *Runner) apart(x Refusal) bool {
	asked := time.Duration(x.Asked) * time.Microsecond
	return strings.HasPrefix(x.Thread, farHost+":") && slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		return t.what == detached && t.from < asked && asked-5*time.Second < t.to
	})
}

// backWithin is how long a hub may take to attach again once nothing is in the
// way: ssh notices a dead connection after a minute, and the longest pause
// between two attempts is half a minute.
const backWithin = 3 * time.Minute

func settleFar(r *Runner) {
	w := r.W
	if !w.Run(30*time.Second, func() bool { return w.Far.Listening(w.HubPort) }) {
		w.fault("start", "the hub of the other machine did not come back within 30 s")
		return
	}
	r.updateFar()
	from := w.Now()
	if !w.Run(backWithin, w.Far.attached) {
		w.fault("unreachable", fmt.Sprintf("%v after everything was repaired the hub has not attached to the other machine again", backWithin))
	}
	w.K.Trace.Note("checker", "attached", (w.Now() - from).String())
	w.Run(5*time.Second, nil)
}

// stopFarHub ends the other machine's hub some way. Its service manager starts
// it again later.
func stopFarHub(r *Runner, _ *Client, s Step) {
	f := r.W.Far
	p := f.Hub()
	if p == nil {
		return
	}
	r.disturb(s.Do)
	p.Then(func() {
		if !f.Off {
			r.disturb("death")
			r.later("start far hub", s.For, func() { _ = f.StartHub() })
		}
	})
	switch s.Mode {
	case "kill":
		r.W.K.Kill(p, "killed by the plan")
	case "term":
		r.W.K.Signal(p, syscall.SIGTERM)
	default:
		r.arm(p, s, map[string]kernel.CrashPoint{"during": kernel.During, "after": kernel.After}[s.Mode])
	}
}

// reboot takes the power from the other machine for a while. Its services come
// back a moment after it.
func reboot(r *Runner, _ *Client, s Step) {
	w, f := r.W, r.W.Far
	if f.Off {
		return
	}
	w.Provider.active -= w.Provider.away
	w.Provider.away = 0
	r.cuts = append(r.cuts, cut{farHost, w.Now().Microseconds()})
	f.PowerOff(s.Mode == "lazy", nil)
	r.files.startOver(f.Machine)
	r.later("reboot", s.For, func() {
		f.PowerOn()
		if err := f.Boot(); err != nil {
			w.fault("harness", "the other machine does not boot: "+err.Error())
		}
	})
}

// pressStart presses Start once more in a form that still holds its text.
func pressStart(r *Runner, c *Client, _ Step) {
	if c != nil && c.Running() {
		r.pressAgain(c, true, "")
	}
}
