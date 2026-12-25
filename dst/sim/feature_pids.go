//go:build dst

package sim

// pids: the machine has few process ids, so the one of a process that has gone
// soon belongs to another. Whoever remembers a process by its number alone
// takes that one for it.
var _ = Register(&Feature{
	Name: "pids",
	Setup: func(r *Runner) error {
		for _, m := range r.W.K.Machines() {
			m.Pids = 20
		}
		return nil
	},
})
