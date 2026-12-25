//go:build dst

package sim

import (
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/dst/kernel"
)

// mixed: programs of different versions work together, and are updated in the
// middle of their work. A hub that was replaced finds daemons that go on
// running as they were, apps update themselves long before anybody updates the
// hub or long after, and the second machine may never be updated.
var _ = Register(&Feature{
	Name: "mixed",
	Settings: func(g *generator) string {
		r := g.r
		older := func(on string, lacks []string) {
			if len(lacks) > 0 {
				g.p.Steps = append(g.p.Steps, Step{Do: "version", On: on, Text: strings.Join(lacks, " ")})
			}
		}
		history := g.history()
		var hub []string
		if r.one(75) {
			hub = history[r.n(len(history)):]
			if r.one(30) { // the last version but one
				hub = history[len(history)-r.in(1, 3):]
			}
			older("hub", hub)
		}
		if slices.Contains(g.p.Uses, "machine") && r.one(70) {
			older(farHost, history[r.n(len(history)-len(hub)+1):])
		}
		switch spoke := slices.Index(history, protocol); {
		case slices.Contains(hub, protocol) && r.one(90): // it turns newer apps away, so most people have waited with theirs
			older("app", history[r.n(spoke+1):])
		case r.one(35):
			older("app", history[r.n(len(history)):])
		}
		return ""
	},
	Fault: []Move{
		{90, func(g *generator, _ int) (Step, bool) {
			s := Step{Do: "upgrade", On: "hub", Mode: g.r.pick("kill", "term", "restart"), For: int64(g.r.in(100, 4000))}
			for _, v := range g.p.Steps { // not every update leads to the last version
				if lacks := strings.Fields(v.Text); v.Do == "version" && v.On == "hub" && len(lacks) > 1 && g.r.one(25) {
					s.Text = strings.Join(lacks[g.r.in(1, len(lacks)-1):], " ")
				}
			}
			return s, true
		}},
		{35, func(g *generator, c int) (Step, bool) {
			return Step{Do: "upgrade", On: g.p.Clients[c].ID, For: g.hold()}, g.p.Clients[c].Kind != "web"
		}},
		// A page is as old as the hub that it was loaded from. Somebody loads one again after an update, and the others stay open.
		{120, func(g *generator, c int) (Step, bool) {
			updated := slices.ContainsFunc(g.p.Steps, func(s Step) bool { return s.Do == "upgrade" && s.On == "hub" })
			return Step{Do: "reload", On: g.p.Clients[c].ID, Mode: "close", For: int64(g.r.in(200, 3000))}, updated && g.p.Clients[c].Kind == "web"
		}},
		{20, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "upgrade", On: farHost, Mode: g.r.pick("kill", "term"), For: g.hold()}, slices.Contains(g.p.Uses, "machine")
		}},
	},
	Setup: func(r *Runner) error {
		v := &versions{r: r, installed: map[string][]string{}, running: map[*kernel.Proc][]string{}, busy: map[*kernel.Proc]map[string]*standing{}, declined: map[string]bool{}}
		for _, s := range r.Plan.Steps {
			if s.Do == "version" {
				v.installed[s.On] = strings.Fields(s.Text)
			}
		}
		r.versions = v
		r.W.K.OnImage, r.W.K.Edit, r.W.K.Net.Pass = v.started, v.edit, v.pass
		r.W.Asks, r.W.Says = v.ask, v.say
		for _, p := range r.W.K.Procs() { // the second machine is up already
			v.started(p)
		}
		if far := r.W.Far; far != nil {
			r.W.K.First().Build, far.Build = "1f3a5c7e9b20", "8d6b4a2c0e13"
		}
		return nil
	},
	Settle: settleVersions,
	Do: map[string]func(r *Runner, c *Client, s Step){
		"version": func(*Runner, *Client, Step) {}, // so from the start
		"upgrade": upgrade,
	},
})

// history puts the novelties into the order in which this run's versions
// learned them. A version lacks those from some place on.
func (g *generator) history() []string {
	left := slices.Sorted(maps.Keys(novelties))
	var out []string
	if !g.r.one(35) { // most updates leave the number of the protocol alone
		left = slices.DeleteFunc(left, func(n string) bool { return n == protocol })
	}
	for len(left) > 0 {
		i := g.r.n(len(left))
		if needs := novelties[left[i]].needs; needs != "" && !slices.Contains(out, needs) {
			continue
		}
		out = append(out, left[i])
		left = slices.Delete(left, i, i+1)
	}
	return out
}

// upgrade installs a newer version and starts it. Daemons go on as they are.
func upgrade(r *Runner, c *Client, s Step) {
	if r.versions == nil {
		return
	}
	had, refused := r.versions.installed[s.On], r.versions.farOlder()
	r.versions.installed[s.On] = slices.DeleteFunc(strings.Fields(s.Text), func(n string) bool { return !slices.Contains(had, n) })
	r.disturb("upgrade")
	switch {
	case c != nil:
		r.Do(Step{Do: "reload", On: s.On, Mode: "close", For: s.For})
	case s.On == farHost && r.W.Far != nil:
		stopFarHub(r, nil, s)
		if refused && !slices.Contains(r.versions.installed[farHost], protocol) { // the hub has given up on it, until somebody presses Connect
			r.later("connect", s.For+3000, func() { r.call(appwire.MethodEvenerHostAttach, map[string]any{"host": farHost}, nil) })
		}
	case s.On != "hub":
	case s.Mode == "restart":
		r.Do(Step{Do: "restart", On: "hub"})
	case s.Mode == "term":
		r.stopHub(s, func(p *kernel.Proc) { r.W.K.Signal(p, syscall.SIGTERM) })
	default:
		r.stopHub(s, func(p *kernel.Proc) { r.W.K.Kill(p, "replaced by another version") })
	}
}

// updateFar updates the second machine if the hub refuses it for its age.
func (r *Runner) updateFar() {
	w, v := r.W, r.versions
	if v == nil || w.Far == nil || !v.farOlder() {
		return
	}
	upgrade(r, nil, Step{Do: "upgrade", On: farHost, Mode: "term"})
	if !w.Run(3*time.Minute, w.Far.attached) {
		w.fault("unreachable", "the hub does not attach to the other machine though that was updated and somebody pressed Connect")
	}
}

// settleVersions updates what the programs themselves tell people to update,
// and stops the daemons that a hub cannot speak with, as it asks for.
func settleVersions(r *Runner) {
	w, v := r.W, r.versions
	old := func(p *kernel.Proc) bool { return slices.Contains(v.running[p], protocol) }
	if old(w.Hub) && slices.ContainsFunc(w.Clients, func(c *Client) bool { return c.Running() && !old(c.Proc) }) {
		upgrade(r, nil, Step{Do: "upgrade", On: "hub"})
		w.Run(10*time.Second, nil)
	}
	if old(w.Hub) {
		return
	}
	r.updateFar()
	v.installed["app"] = slices.DeleteFunc(slices.Clone(v.installed["app"]), func(n string) bool { return n == protocol })
	for _, p := range w.K.Procs() {
		if old(p) && slices.Contains(p.Argv, "serve") {
			w.K.Kill(p, "force stop")
		}
	}
	// Apps of different versions may show different things, so when one has been updated, the others are at last.
	some := slices.ContainsFunc(w.Clients, func(c *Client) bool { _, own := v.installed[c.ID]; return own })
	if some {
		v.installed["app"] = nil
	}
	for _, c := range w.Clients {
		if c.Running() && (old(c.Proc) || some && len(v.running[c.Proc]) > 0) { // a web page asks to be loaded again, an app to be updated
			c.Stop(false)
			delete(v.installed, c.ID)
			_ = c.Start()
		}
	}
	w.Run(5*time.Second, nil)
}
