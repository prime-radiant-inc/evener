//go:build dst

package sim

import "slices"

// power: the machine loses its power and starts again. Every process ends at
// once, nobody is told, and the disk holds only what was synced and a part of
// the rest. With mode "lazy" the disk keeps only what fsync promises. See Machine.Volatile.
var _ = Register(&Feature{
	Name: "power",
	Fault: []Move{
		{60, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "power", For: g.hold(), Mode: g.r.pick("", "lazy")}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"power": func(r *Runner, _ *Client, s Step) {
			if r.W.Off {
				return // there is no power to lose
			}
			r.step.did(true)
			r.switchOff(s.Mode == "lazy")
			r.later("power", s.For, r.switchOn)
		},
	},
})

func (p Plan) uses(feature string) bool { return slices.Contains(p.Uses, feature) }
