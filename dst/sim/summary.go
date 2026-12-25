//go:build dst

package sim

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"simrt"
	"slices"
	"time"

	"primeradiant.com/evener/dst/tally"
)

// summary adds up the runs of this program in a file.
type summary struct {
	file  string
	t     *tally.Tally
	part  *tally.Part
	saved int64
}

// between is how much work an interruption can cost.
const between = 20 * time.Second

func openSummary(file string, kind tally.Kind) (*summary, error) {
	if kind.Commit == "" {
		return nil, errors.New("-sum has to know the commit: build the simulator in a git checkout, without -buildvcs=false")
	}
	t, err := tally.Read(file)
	if err != nil {
		return nil, err
	}
	return &summary{file: file, t: t, part: t.Part(kind), saved: simrt.RealNow()}, nil
}

func (s *summary) add(r *Result) error {
	run := tally.Run{Seed: r.Plan.Seed, CPU: r.CPUMS / 1e3, Simulated: r.Simulated, Events: r.Events, Switches: r.Switches, Full: r.Full, Uses: r.Plan.Uses, Steps: r.Did}
	for _, p := range r.Phases {
		run.ClientCPU += p.ClientMS / 1e3
	}
	for _, c := range r.Plan.Clients {
		run.Devices = append(run.Devices, c.Kind)
	}
	for _, x := range r.Known {
		run.Known = append(run.Known, x.Kind)
	}
	for _, x := range r.Problems {
		run.Problems = append(run.Problems, tally.Problem{Kind: x.Kind, Detail: x.Detail})
	}
	if r.Died != "" {
		run.Problems = append(run.Problems, tally.Problem{Kind: "died", Detail: r.Died})
	}
	s.part.Add(run)
	if now := simrt.RealNow(); now-s.saved > int64(between) {
		s.saved = now
		return s.t.Write(s.file)
	}
	return nil
}

// addCost adds what another run of the same plan cost.
func (r *Result) addCost(o *Result) {
	r.CPUMS += o.CPUMS
	for _, p := range o.Phases {
		if i := slices.IndexFunc(r.Phases, func(q Phase) bool { return q.Name == p.Name }); i >= 0 {
			r.Phases[i].CPUMS += p.CPUMS
			r.Phases[i].ClientMS += p.ClientMS
		} else {
			r.Phases = append(r.Phases, p)
		}
	}
}

// merge adds up the tallies in files.
func merge(into string, files []string) error {
	if into == "" {
		return errors.New("-sum says where the merged tally goes")
	}
	all := &tally.Tally{}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			return err
		}
		t, err := tally.Read(f)
		if err != nil {
			return err
		}
		if err := all.Merge(t); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	all.Print(os.Stdout)
	return all.Write(into)
}

// cutShard cuts the range of seeds down to one of n parts.
func cutShard(shard string, seed *uint64, runs *int) error {
	var i, n int
	if _, err := fmt.Sscanf(shard, "%d/%d", &i, &n); err != nil || i < 1 || i > n {
		return fmt.Errorf("-shard %s: want I/N with I from 1 to N", shard)
	}
	from, to := *runs*(i-1)/n, *runs*i/n
	*seed, *runs = *seed+uint64(from), to-from
	return nil
}

// commit names the state of the checkout that this program was built from.
func commit() string {
	info, _ := debug.ReadBuildInfo()
	rev, changed := "", ""
	if info != nil {
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision":
				rev = s.Value
			case s.Key == "vcs.modified" && s.Value == "true":
				changed = " with changes"
			}
		}
	}
	return rev + changed
}
