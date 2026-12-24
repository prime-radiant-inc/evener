//go:build dst

package sim

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/pprof"
	"simglobals"
	"simrt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

var programs map[string]kernel.Program

type options struct {
	root       string
	echo       bool
	keep       bool
	show, cost bool
	dump       string
	profile    string
	steps      string
	film       string
}

// Main is the simulator's command line. evener is the program under test.
func Main(evener func()) {
	debug.SetGCPercent(-1)
	var o options
	seed := flag.Uint64("seed", 1, "first seed")
	runs := flag.Int("n", 1, "how many seeds to run")
	jobs := flag.Int("j", 1, "runs at the same time")
	quiet := flag.Bool("q", false, "print only runs with problems")
	shrink := flag.Bool("shrink", false, "cut each failing plan down to the steps that matter")
	planFile := flag.String("plan", "", "run this plan instead of a seed's")
	results := flag.String("results", "", "append one JSON line per run to this file")
	flag.StringVar(&o.root, "root", "/dev/shm/evener-dst", "directory for results; the disks of the runs live in RAM")
	flag.BoolVar(&o.echo, "v", false, "print every event")
	flag.BoolVar(&o.keep, "keep", false, "copy the disk of the run to <root>/kept")
	flag.BoolVar(&o.cost, "cost", false, "print what the client hosts spend their time on")
	flag.BoolVar(&o.show, "show", false, "print the plan and what every client shows at the end")
	clients := flag.String("clients", "web", "client kinds that may take part")
	use := flag.String("features", "", "use exactly these features in generated plans, for work on one of them")
	hostDir := flag.String("hosts", "dst/clients", "directory of the client hosts")
	flag.StringVar(&o.dump, "dump", "", "at the end, print the goroutines of processes whose label starts with this")
	flag.StringVar(&o.profile, "cpuprofile", "", "write a CPU profile of the simulator")
	flag.StringVar(&o.steps, "steps", "", "write the scheduler's decisions to this file")
	flag.StringVar(&o.film, "film", "", "record what every client shows to this file")
	limit := flag.Duration("limit", 0, "start no more runs after this long")
	flag.Parse()
	if *use != "" {
		only = strings.Split(*use, ",")
	}

	kinds := Kinds(strings.Split(*clients, ","))
	kernel.InitImage = func(p *kernel.Proc) {
		simglobals.InitAll()
		os.Args = p.Argv
	}
	kernel.DropImage = func(image int32) { simglobals.Drop(int(image)) }
	programs = map[string]kernel.Program{
		"evener": func(*kernel.Proc) int { evener(); return 0 },
	}
	_ = time.Now().Local().String()

	var plan *Plan
	if *planFile != "" {
		b, err := os.ReadFile(*planFile)
		if err != nil {
			fatal(err)
		}
		plan = &Plan{}
		if err := json.Unmarshal(b, plan); err != nil {
			fatal(err)
		}
	}
	s := &supervisor{kinds: kinds, hostDir: *hostDir}
	if err := s.open(min(*jobs, max(*runs, 1)), o); err != nil {
		fatal(err)
	}
	defer s.close()
	var log *os.File
	if *results != "" {
		var err error
		if log, err = os.OpenFile(*results, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			fatal(err)
		}
		defer log.Close()
	}
	next := 0
	bad := 0
	began := simrt.RealNow()
	var failed []*Result
	err := s.run(func() (Plan, bool) {
		if next >= *runs || *limit > 0 && simrt.RealNow()-began > int64(*limit) {
			return Plan{}, false
		}
		next++
		if plan != nil {
			return *plan, true
		}
		return Generate(*seed+uint64(next-1), kinds), true
	}, func(_ int, r *Result) {
		if len(r.Problems) > 0 || r.Died != "" {
			bad++
			failed = append(failed, r)
		}
		if !*quiet || len(r.Problems) > 0 || r.Died != "" {
			r.print()
		}
		if log != nil {
			b, _ := json.Marshal(r)
			_, _ = log.Write(append(b, '\n'))
		}
	})
	if err != nil {
		fatal(err)
	}
	fmt.Printf("%d runs, %d with problems\n", next, bad)
	if *shrink {
		for _, r := range failed {
			small, err := s.shrink(r, func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
			if err != nil {
				fatal(err)
			}
			small.print()
			b, _ := json.Marshal(small.Plan)
			fmt.Printf("plan %s\n", b)
		}
	}
}

// Result is what a run leaves behind.
type Result struct {
	Plan      Plan      `json:"plan"`
	Events    uint64    `json:"events"`
	Trace     string    `json:"trace"` // hash of every event in order
	Sched     string    `json:"sched"` // hash of every scheduling decision
	Switches  uint64    `json:"switches"`
	Simulated float64   `json:"simulated_s"`
	RealMS    float64   `json:"real_ms"`
	ClientMS  float64   `json:"client_ms"`
	Problems  []Problem `json:"problems,omitempty"`
	Known     []Problem `json:"known,omitempty"`
	Died      string    `json:"died,omitempty"` // the simulator itself failed
	Refusals  []Refusal `json:"refusals,omitempty"`
	Logged    []string  `json:"logged,omitempty"`
}

func (r *Result) print() {
	if r.Died != "" {
		fmt.Printf("seed %d: the simulator failed: %s\n", r.Plan.Seed, r.Died)
		return
	}
	fmt.Printf("seed %d: %d events %s, %d switches %s, %.0f s simulated in %.0f ms (clients %.0f ms), %d problems\n",
		r.Plan.Seed, r.Events, r.Trace, r.Switches, r.Sched, r.Simulated, r.RealMS, r.ClientMS, len(r.Problems))
	for _, x := range r.Problems {
		fmt.Printf("  %.3fs %s: %.1500s\n", float64(x.At)/1e6, x.Kind, x.Detail)
	}
	for _, x := range r.Known {
		fmt.Printf("  %.3fs known %s: %.1500s\n", float64(x.At)/1e6, x.Kind, x.Detail)
	}
}

// child carries out one plan in a freshly forked simulator.
func child(p Plan, root string, o options, hosts map[string]*Host) (out *Result) {
	defer func() {
		if x := recover(); x != nil {
			dead, ok := x.(hostDead)
			if !ok {
				panic(x)
			}
			out = &Result{Plan: p, Died: dead.Error()}
		}
	}()
	began := simrt.RealNow()
	if o.profile != "" {
		f, err := os.Create(o.profile)
		if err != nil {
			fatal(err)
		}
		_ = pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}
	simrt.Enable(Epoch.UnixNano())
	kernel.Install()
	if o.steps != "" {
		buf := make([]uint64, 1<<22)
		simrt.Log(buf)
		defer writeSteps(o.steps, buf)
	}
	r, err := Execute(p, Config{Seed: p.Seed, Root: root, Echo: o.echo, Keep: o.keep, Film: o.film != ""}, hosts)
	if err != nil {
		return &Result{Plan: p, Died: err.Error()}
	}
	w := r.W
	if o.echo {
		for _, path := range slices.Sorted(maps.Keys(w.K.Outside)) {
			fmt.Println("outside:", path, w.K.Outside[path])
		}
	}
	if o.dump != "" {
		for _, p := range w.K.Procs() {
			if strings.HasPrefix(p.Label, o.dump) {
				fmt.Printf("== %s\n%s\n", p.Label, p.Stacks())
			}
		}
	}
	if o.show {
		r.print()
	}
	steps, hash, _ := simrt.State()
	out = &Result{Plan: p, Events: uint64(w.K.Trace.Count), Trace: fmt.Sprintf("%016x", w.K.Trace.Hash), Sched: fmt.Sprintf("%016x", hash),
		Switches: steps, Simulated: w.Now().Seconds(), Problems: w.Problems, Known: w.Known, Refusals: w.Refusals, Logged: w.logged()}
	if r.Film != nil {
		if err := r.Film.write(o.film, r, out.Trace); err != nil {
			out.Died = err.Error()
		}
	}
	w.Close()
	for _, h := range hosts {
		out.ClientMS += float64(h.Time) / 1e6
		if o.cost {
			for _, op := range slices.Sorted(maps.Keys(h.Cost)) {
				x := h.Cost[op]
				fmt.Printf("  %-6s %-22s %6d calls %8.1f ms\n", h.Kind, op, x[0], float64(x[1])/1e6)
			}
		}
	}
	out.RealMS = float64(simrt.RealNow()-began) / 1e6
	return out
}

func writeSteps(file string, buf []uint64) {
	var b strings.Builder
	for _, x := range buf {
		if x == 0 {
			break
		}
		pc := x & (1<<44 - 1)
		fmt.Fprintf(&b, "%d of %d %s\n", x>>44&1023, x>>54, simrt.LogName(uintptr(pc)))
	}
	_ = os.WriteFile(file, []byte(b.String()), 0o644)
}

// Execute runs a plan from an empty disk to a checked end.
func Execute(p Plan, c Config, hosts map[string]*Host) (*Runner, error) {
	w, err := NewWorld(c, programs, p.Yield)
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		h.Time, h.N, h.Cost = 0, 0, map[string][2]int64{}
		if _, err := h.call(map[string]any{"op": "reset", "seed": p.Seed}); err != nil {
			return nil, err
		}
	}
	w.Provider.Think = p.Think
	r := &Runner{W: w, Plan: p}
	if c.Film {
		r.Film = newFilm(p)
	}
	if err := r.Begin(hosts); err != nil {
		return nil, err
	}
	if !w.stopped() {
		r.Play()
	}
	if !w.stopped() {
		r.Settle()
	}
	if !w.stopped() {
		r.Check()
	}
	return r, nil
}

func (r *Runner) print() {
	b, _ := json.MarshalIndent(r.Plan, "", " ")
	fmt.Printf("plan: %s\n", b)
	for _, s := range r.Sent {
		b, _ := json.Marshal(s)
		fmt.Printf("sent: %s\n", b)
	}
	for _, slot := range slices.Sorted(maps.Keys(r.Chats)) {
		c := r.Chats[slot]
		fmt.Printf("chat %d %s %s\n", c.Slot, c.ID, c.File)
	}
	for _, c := range r.W.Provider.Calls {
		b, _ := json.Marshal(c)
		fmt.Printf("call: %s\n", b)
	}
	for _, c := range r.W.Clients {
		fmt.Printf("%s shows: %s\n", c.ID, c.View())
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "dst:", err)
	os.Exit(1)
}

func hostCommand(dir, kind string) []string {
	return []string{"/bin/sh", filepath.Join(dir, kind, "run.sh")}
}
