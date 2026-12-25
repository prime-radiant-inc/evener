//go:build dst

package sim

import (
	"slices"

	"primeradiant.com/evener/dst/kernel"
)

// power: the machine loses its power and starts again. Every process ends at
// once, nobody is told, and the disk holds only what was synced and a part of
// the rest. With mode "lazy" the file system is one like XFS. See Kernel.Volatile.
var _ = Register(&Feature{
	Name: "power",
	Fault: []Move{
		{60, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "power", For: g.hold(), Mode: g.r.pick("", "lazy")}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"power": func(r *Runner, _ *Client, s Step) {
			w := r.W
			for _, c := range w.Clients {
				r.links[c.ID].Down = true
			}
			w.Off = true
			r.cuts = append(r.cuts, cut{"", w.Now().Microseconds()})
			w.K.First().PowerOff(s.Mode == "lazy", func(p *kernel.Proc) bool {
				return p.Label == "provider" || slices.ContainsFunc(w.Clients, func(c *Client) bool { return c.Proc == p })
			})
			r.files.startOver(w.K.First())
			r.later("power", s.For, func() {
				w.Off = false
				w.K.First().PowerOn()
				for _, c := range w.Clients {
					r.links[c.ID].Heal()
				}
				r.startHub()
			})
		},
	},
})

func (p Plan) uses(feature string) bool { return slices.Contains(p.Uses, feature) }
