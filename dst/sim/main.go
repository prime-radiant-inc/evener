//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"runtime/pprof"
	"simglobals"
	"simrt"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/dst/hits"
	"primeradiant.com/evener/dst/kernel"
	"primeradiant.com/evener/dst/tally"
)

var programs map[string]kernel.Program

type options struct {
	Root    string
	Echo    bool
	Keep    bool
	Show    bool
	Cost    bool
	Dump    string
	Profile string
	Heap    string
	Steps   string
	Film    string
	Memory  int
}

// Main is the simulator's command line. evener is the program under test.
func Main(evener func()) {
	debug.SetGCPercent(-1)
	kernel.InitImage = func(p *kernel.Proc) {
		simglobals.InitAll()
		os.Args = p.Argv
		if p.On.Build != "" {
			buildinfo.GitSHA = p.On.Build
		}
	}
	kernel.DropImage = func(image int32) { simglobals.Drop(int(image)) }
	programs = map[string]kernel.Program{
		"evener": func(*kernel.Proc) int { evener(); return 0 },
	}
	_ = time.Now().Local().String()
	if os.Getenv(nurseryEnv) != "" {
		nursery(os.Args[1:])
	}
	// Only a run and the program that forks it must do without. This one keeps
	// nothing of a run but its result, and starts very many.
	debug.SetGCPercent(100)

	var o options
	seed := flag.Uint64("seed", 1, "first seed")
	runs := flag.Int("n", 1, "how many seeds to run")
	jobs := flag.Int("j", 1, "runs at the same time")
	lag := flag.Int("lag", -1, "how often a goroutine gets no processor for a while, in 1/1000000, instead of what the seed or the plan says")
	quiet := flag.Bool("q", false, "print only runs with problems")
	shrink := flag.Bool("shrink", false, "cut each failing plan down to the steps that matter")
	want := flag.String("want", "", "with -shrink: keep a problem that matches this regular expression, not the first one")
	planFile := flag.String("plan", "", "run this plan, or every plan in this directory, instead of a seed's")
	missed := flag.String("missed", "", "let a plan pass that only missed its moment, and name it in a line that begins with this")
	results := flag.String("results", "", "append one JSON line per run to this file")
	flag.StringVar(&o.Root, "root", "/dev/shm/evener-dst", "directory for results; the disks of the runs live in RAM")
	flag.BoolVar(&o.Echo, "v", false, "print every event")
	flag.BoolVar(&o.Keep, "keep", false, "copy the disk of the run to <root>/kept")
	flag.BoolVar(&o.Cost, "cost", false, "print what the client hosts spend their time on")
	flag.BoolVar(&o.Show, "show", false, "print the plan and what every client shows at the end")
	clients := flag.String("clients", "web", "client kinds that may take part (with -plan, those of the plans)")
	use := flag.String("features", "", "use exactly these features in generated plans, for work on one of them")
	also := flag.String("with", "", "use these features in every generated plan, beside those of the seed")
	hostDir := flag.String("hosts", "dst/clients", "directory of the client hosts")
	flag.StringVar(&o.Dump, "dump", "", "at the end, print the goroutines of processes whose label starts with this")
	flag.StringVar(&o.Profile, "cpuprofile", "", "write a CPU profile of the run to this file, or of every run into this directory")
	flag.StringVar(&o.Heap, "heapprofile", "", "write what the simulator holds at the end of a run")
	flag.StringVar(&o.Steps, "steps", "", "write the scheduler's decisions to this file")
	flag.StringVar(&o.Film, "film", "", "record what every client shows to this file")
	sweep := flag.Bool("sweep", false, "take each plan once for every write its first crash or failure can come at: the first, the second and so on until there is none")
	twice := flag.Bool("twice", false, "run every plan twice, at other memory addresses, and report a difference as a problem")
	most, badMemory := strconv.Atoi(cmp.Or(os.Getenv("DST_MEMORY"), "6000"))
	flag.IntVar(&o.Memory, "memory", most, "end a run that takes more than this many MB; the variable DST_MEMORY sets it too")
	shift := flag.Int("shift", 0, "waste this many bytes of memory first; with -steps, this shows where runs of -twice part")
	limit := flag.Duration("limit", 0, "start no more runs after this long")
	sumFile := flag.String("sum", "", "add the runs up in this file, and leave out the seeds that it has already")
	shard := flag.String("shard", "", "with I/N, run only the I-th of N equal parts of the seeds")
	var seeds tally.Ranges
	flag.TextVar(&seeds, "seeds", tally.Ranges{}, "run these seeds, such as 1-250,300, instead of those that -seed and -n name")
	draw := flag.Bool("draw", false, "print the generated plans of the seeds, one JSON line each, and run nothing")
	flag.Parse()
	if flag.NArg() > 0 {
		fatal(fmt.Errorf("unknown argument %s", flag.Arg(0)))
	}
	if err := useUndone(); err != nil {
		fatal(err)
	}
	if badMemory != nil {
		fatal(fmt.Errorf("DST_MEMORY: %w", badMemory))
	}
	for _, x := range [][]string{ // each of them would do nothing beside the first
		{"plan", "seed", "seeds", "shard", "features", "with", "draw", "sum"},
		{"seeds", "seed", "n"},
		{"sweep", "twice", "sum"},
		{"draw", "j", "q", "v", "keep", "cost", "show", "dump", "film", "steps", "cpuprofile", "heapprofile", "shrink", "sweep", "twice", "memory", "shift", "limit", "results", "missed"},
		// What is written down for one run, or changes it, must not count for the others.
		{"sum", "shift", "cpuprofile", "heapprofile"},
	} {
		for _, other := range x[1:] {
			if given(x[0]) && given(other) {
				fatal(fmt.Errorf("-%s and -%s do not go together", x[0], other))
			}
		}
	}
	if *want != "" && !*shrink {
		fatal(errors.New("-want says what -shrink keeps, and there is no -shrink"))
	}
	wanted, err := regexp.Compile(*want)
	if err != nil {
		fatal(fmt.Errorf("-want: %w", err))
	}
	if *want == "" {
		wanted = nil
	}
	if *missed != "" && *planFile == "" {
		fatal(errors.New("-missed is about plans that guard against something, and there is no -plan"))
	}
	if *runs < 1 || *jobs < 1 || *jobs > mostJobs || o.Memory < 1 {
		fatal(fmt.Errorf("-n, -j and -memory are at least 1, and -j is at most %d", mostJobs))
	}
	if *limit < 0 || *shift < 0 || *shift > mostShift || *lag > mostLag || given("lag") && *lag < 0 {
		fatal(errors.New("-limit, -shift or -lag is out of range"))
	}
	if *seed+uint64(*runs-1) < *seed {
		fatal(fmt.Errorf("there are no %d seeds from %d on", *runs, *seed))
	}
	if !given("seeds") {
		seeds = tally.Span(*seed, uint64(*runs))
	}
	if *shard != "" {
		i, n, err := parseShard(*shard)
		if err != nil {
			fatal(err)
		}
		seeds = seeds.Shard(i, n)
	}
	if *use != "" {
		only = strings.Split(*use, ",")
	}

	if *also != "" {
		with = strings.Split(*also, ",")
	}
	if err := knownFeatures(slices.Concat(only, with)); err != nil {
		fatal(err)
	}

	kinds := Kinds(strings.Split(*clients, ","))
	if err := kinds.known(); err != nil {
		fatal(err)
	}
	var plans []Plan
	if *planFile != "" {
		var err error
		if plans, err = readPlans(*planFile); err != nil {
			fatal(err)
		}
		if given("clients") {
			if plans, err = kinds.playable(*planFile, plans); err != nil {
				fatal(err)
			}
		} else {
			kinds = nil
			for _, p := range plans {
				for _, c := range p.Clients {
					if !slices.Contains(kinds, c.Kind) {
						kinds = append(kinds, c.Kind)
					}
				}
			}
		}
	}
	generate := func(seed uint64) Plan {
		p := Generate(seed, kinds)
		if *lag >= 0 {
			p.Lag = *lag
		}
		if err := p.check(); err != nil {
			fatal(fmt.Errorf("%s: %w", p.title(), err))
		}
		return p
	}
	if *draw {
		for i := range seeds.Len() {
			b, err := json.Marshal(generate(seeds.At(i)))
			if err == nil {
				_, err = fmt.Println(string(b))
			}
			if err != nil {
				fatal(err)
			}
		}
		return
	}
	s := &supervisor{kinds: kinds, hostDir: *hostDir, twice: *twice, shift: *shift}
	var sum *summary
	if *sumFile != "" {
		code, err := s.clientCode()
		if err != nil {
			fatal(err)
		}
		if sum, err = openSummary(*sumFile, tally.Kind{Commit: commit(), Variant: variant, Code: code, Clients: *clients, Features: *use, With: *also, Lag: *lag, Twice: *twice, Memory: o.Memory}); err != nil {
			fatal(err)
		}
	}
	if sum != nil {
		seeds = seeds.Without(sum.part.Done)
	}
	left := seeds.Len()
	if plans != nil {
		if *runs > math.MaxInt/len(plans) {
			fatal(fmt.Errorf("-n %d is too much for %d plans", *runs, len(plans)))
		}
		left = uint64(*runs * len(plans))
	}
	if left == 0 && sum == nil && *shard == "" {
		fatal(errors.New("there is nothing to run"))
	}
	if *twice && *shrink {
		fatal(errors.New("-shrink looks at one run of a plan, which shows nothing of what -twice finds"))
	}
	if one := oneRun(o); one != "" && (left > 1 || *twice || *sweep || *shrink) {
		fatal(fmt.Errorf("%s keeps what one run leaves, and there are more", one))
	}
	if *sweep {
		for _, p := range plans {
			if p.lonely() == nil {
				fatal(fmt.Errorf("%s: -sweep moves a crash, a failure or a when from write to write, and there is none", p.title()))
			}
		}
	}
	if *sweep {
		*jobs = 1 // each run decides whether there is another one of its plan
	}
	if err := s.open(int(min(uint64(*jobs), max(left, 1))), o); err != nil {
		fatal(err)
	}
	defer s.close()
	var log *os.File
	if *results != "" {
		var err error
		if log, err = os.OpenFile(*results, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			fatal(err)
		}
	}
	ran := uint64(0)
	total, bad, mute := 0, 0, 0
	began := simrt.RealNow()
	var failed []*Result
	var late []string          // plans that -missed lets pass
	first := map[int]*Result{} // with -twice: runs whose other half is still to come
	var again, swept *Plan
	reached := true  // the last run of a sweep came to its fault
	var cut []string // the sweeps that did not come to their end
	err = s.run(func() (Plan, bool) {
		if again != nil {
			p := *again
			again = nil
			return p, true
		}
		if *limit > 0 && simrt.RealNow()-began > int64(*limit) {
			if swept != nil && reached {
				cut = append(cut, fmt.Sprintf("the sweep of %s went no further than write %d when the time was over", swept.title(), swept.write()))
			}
			return Plan{}, false
		}
		if swept != nil && reached {
			p, _ := swept.atWrite(swept.write() + 1)
			swept = &p
			return p, true
		}
		swept = nil
		if ran >= left {
			return Plan{}, false
		}
		p := Plan{}
		if plans != nil {
			if p = plans[ran%uint64(len(plans))]; *lag >= 0 {
				p.Lag = *lag
			}
		} else {
			p = generate(seeds.At(ran))
		}
		ran++
		if *twice {
			again = &p
		}
		if *sweep {
			if first, ok := p.atWrite(1); ok {
				p, swept, reached = first, &first, true
			}
		}
		return p, true
	}, func(n int, r *Result) error {
		if *twice {
			x := first[n/2]
			if x == nil {
				first[n/2] = r
				return nil
			}
			delete(first, n/2)
			r.addCost(x)
			if same := x.Trace == r.Trace && x.Sched == r.Sched && x.Died == r.Died; !same && !(x.Full && r.Full) {
				r.Problems = append(r.Problems, Problem{Kind: "harness", Detail: fmt.Sprintf("not repeatable: %d events %s and %d events %s", x.Events, x.Trace, r.Events, r.Trace)})
			}
		}
		reached = r.Swept
		broken := r.Died != "" || slices.ContainsFunc(r.Problems, func(x Problem) bool { return aborts(x.Kind) })
		if *sweep && !reached && broken && r.Plan.write() > 0 {
			cut = append(cut, fmt.Sprintf("the sweep of %s broke off at write %d; whether there are more is not known", r.Plan.title(), r.Plan.write()))
		}
		past := *sweep && !r.Swept && !broken && r.Plan.write() > 1 // the write before was the last
		if past {
			r.Problems = slices.DeleteFunc(r.Problems, func(x Problem) bool { return x.Moved })
		}
		total++
		if *missed != "" && r.missed() {
			late = append(late, r.Plan.title())
		} else if r.bad() {
			bad++
			if *shrink {
				failed = append(failed, r)
			}
		}
		mute += btoi(r.Died == "" && r.Answered == 0)
		if !*quiet || len(r.Problems) > 0 || r.Died != "" {
			if *sweep {
				if n := r.Plan.write(); past {
					fmt.Printf("past the last write, %d, ", n-1)
				} else if n > 0 {
					fmt.Printf("at write %d, ", n)
				} else {
					fmt.Print("nothing to sweep, ")
				}
			}
			r.print()
		}
		if log != nil {
			b, err := json.Marshal(r)
			if err == nil {
				_, err = log.Write(append(b, '\n'))
			}
			if err != nil {
				return fmt.Errorf("write down a result: %w", err)
			}
		}
		if sum != nil {
			return sum.add(r)
		}
		return nil
	})
	if log != nil {
		err = errors.Join(err, log.Close())
	}
	if sum != nil {
		err = errors.Join(err, sum.t.Write(sum.file))
	}
	if err != nil {
		s.close()
		fatal(err)
	}
	fmt.Printf("%d runs, %d with problems, %d without an answer", total, bad, mute)
	if len(late) > 0 {
		fmt.Printf(", %d missed their moment", len(late))
	}
	if ran < left {
		fmt.Printf(", %d not begun when the time was over", left-ran)
	}
	fmt.Println()
	for _, x := range cut {
		fmt.Println(x)
	}
	for _, name := range late {
		fmt.Printf("%s%s missed its moment, so this run says nothing about its defect. It needs a new seed: see \"A plan that missed its moment\" in dst/README.md\n", *missed, name)
	}
	if sum != nil {
		sum.t.Print(os.Stdout)
	}
	s.twice = false
	if *shrink {
		for _, r := range failed {
			small, err := s.shrink(r, wanted, func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
			if err != nil {
				s.close()
				fatal(err)
			}
			small.print()
			b, _ := json.Marshal(small.Plan)
			fmt.Printf("plan %s\n", b)
		}
	}
	if bad > 0 {
		s.close()
		os.Exit(1)
	}
}

// A run at the same time as others has a process and client hosts of its own,
// and what -shift wastes is wasted in each.
const mostJobs, mostShift = 256, 1 << 30

func given(name string) (is bool) {
	flag.Visit(func(f *flag.Flag) { is = is || f.Name == name })
	return is
}

// oneRun names an option that is about a single run, if one is given.
func oneRun(o options) string {
	for name, is := range map[string]bool{"-keep": o.Keep, "-film": o.Film != "", "-steps": o.Steps != "", "-heapprofile": o.Heap != ""} {
		if is {
			return name
		}
	}
	if st, err := os.Stat(o.Profile); o.Profile != "" && (err != nil || !st.IsDir()) {
		return "-cpuprofile with a file"
	}
	return ""
}

// readPlans reads a plan, or every plan in a directory in the order of their names.
func readPlans(name string) ([]Plan, error) {
	files := []string{name}
	if st, err := os.Stat(name); err != nil {
		return nil, err
	} else if st.IsDir() {
		if files, err = filepath.Glob(filepath.Join(name, "*.json")); err != nil {
			return nil, err
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("%s holds no plans", name)
		}
	}
	plans := []Plan{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		p, err := readPlan(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		p.Name = strings.TrimSuffix(filepath.Base(f), ".json")
		plans = append(plans, p)
	}
	return plans, nil
}

// playable returns the plans whose clients are all of these kinds, and says how
// many it leaves out of a directory. What is asked for by name must not be.
func (k Kinds) playable(name string, plans []Plan) ([]Plan, error) {
	var can []Plan
	lack := map[string]int{}
	for _, p := range plans {
		missing := map[string]bool{}
		for _, c := range p.Clients {
			missing[c.Kind] = !slices.Contains(k, c.Kind)
		}
		maps.DeleteFunc(missing, func(_ string, is bool) bool { return !is })
		if len(missing) == 0 {
			can = append(can, p)
		}
		for kind := range missing {
			lack[kind]++
		}
	}
	why := []string{}
	for _, kind := range slices.Sorted(maps.Keys(lack)) {
		why = append(why, fmt.Sprintf("%d have a client of the kind %s", lack[kind], kind))
	}
	reason := fmt.Sprintf("-clients is %s, and %s", strings.Join(k, ","), strings.Join(why, ", "))
	if len(can) == 0 {
		return nil, fmt.Errorf("%s: no plan can run: %s", name, reason)
	}
	if out := len(plans) - len(can); out > 0 {
		fmt.Printf("%d of %d plans left out: %s\n", out, len(plans), reason)
	}
	return can, nil
}

// Result is what a run leaves behind.
type Result struct {
	Plan      Plan           `json:"plan"`
	Events    uint64         `json:"events"`
	Trace     string         `json:"trace"` // hash of every event in order
	Sched     string         `json:"sched"` // hash of every scheduling decision
	Switches  uint64         `json:"switches"`
	Simulated float64        `json:"simulated_s"`
	RealMS    float64        `json:"real_ms"`
	ClientMS  float64        `json:"client_ms"`
	CPUMS     float64        `json:"cpu_ms"`           // processor time of the simulator
	Phases    []Phase        `json:"phases,omitempty"` // and where it and that of the client hosts went
	Problems  []Problem      `json:"problems,omitempty"`
	Known     []Problem      `json:"known,omitempty"`
	Asides    []Problem      `json:"asides,omitempty"`
	Full      bool           `json:"full,omitempty"` // it took too much memory; where that ends a run depends on the machine
	Died      string         `json:"died,omitempty"` // the simulator itself failed
	Refusals  []Refusal      `json:"refusals,omitempty"`
	Logged    []string       `json:"logged,omitempty"`
	Asked     map[string]int `json:"asked,omitempty"`
	Swept     bool           `json:"swept,omitempty"` // the step that -sweep moves came to its write
	Answered  int            `json:"answered"`        // answers that the model gave to the end; none means that the plan tried nothing
	Did       map[string]int `json:"did,omitempty"`   // how often the plan carried out what, to which kind of client or process
	Hits      map[int]int    `json:"hits,omitempty"`  // how often the places ran that dstbuild -marks has marked
}

// bad reports whether the run failed: a plan that guards against something
// fails only when that has come back, or when the plan was not carried out to its
// checks.
func (r *Result) bad() bool {
	return r.Died != "" || slices.ContainsFunc(r.Problems, r.Plan.fails)
}

// fails reports whether a problem makes the plan fail, see bad.
func (p Plan) fails(x Problem) bool {
	return p.Guards == "" || x.Kind == "missed" || aborts(x.Kind) || regexp.MustCompile(p.Guards).MatchString(x.Kind+": "+x.Detail)
}

// missed reports whether nothing else is wrong with the run than that a step of
// the plan was not carried out or came to nothing. Any change to the program can
// do that to a plan, because it moves the times of everything after it.
func (r *Result) missed() bool {
	return r.Died == "" && len(r.Problems) > 0 && !slices.ContainsFunc(r.Problems, func(x Problem) bool { return x.Kind != "missed" })
}

func (r *Result) print() {
	if r.Died != "" {
		fmt.Printf("%s: the simulator failed: %s\n", r.Plan.title(), r.Died)
		return
	}
	fmt.Printf("%s: %d events %s, %d switches %s, %.0f s simulated in %.0f ms (clients %.0f ms), %d problems\n",
		r.Plan.title(), r.Events, r.Trace, r.Switches, r.Sched, r.Simulated, r.RealMS, r.ClientMS, len(r.Problems))
	for _, x := range r.Problems {
		fmt.Printf("  %.3fs %s: %.1500s\n", float64(x.At)/1e6, x.Kind, x.Detail)
	}
	for _, x := range r.Known {
		fmt.Printf("  %.3fs known %s: %.1500s\n", float64(x.At)/1e6, x.Kind, x.Detail)
	}
	if len(r.Asides) == 0 || len(r.Problems) == 0 {
		return
	}
	fmt.Printf("  beside that, %d steps or clicks of this drawn plan came to nothing:\n", len(r.Asides))
	for _, x := range r.Asides {
		fmt.Printf("    %.3fs %.1500s\n", float64(x.At)/1e6, x.Detail)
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
	if o.Profile != "" {
		name := o.Profile
		if st, err := os.Stat(name); err == nil && st.IsDir() {
			name = filepath.Join(name, fmt.Sprintf("%d.pprof", p.Seed))
		}
		f, err := os.Create(name)
		if err != nil {
			fatal(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			fatal(err)
		}
		defer pprof.StopCPUProfile()
	}
	simrt.Enable(Epoch.UnixNano())
	kernel.Install()
	if o.Steps != "" {
		buf := make([]uint64, 1<<22)
		simrt.Log(buf)
		defer writeSteps(o.Steps, buf)
	}
	r, err := Execute(p, Config{Seed: p.Seed, Root: root, Echo: o.Echo, Keep: o.Keep, Film: o.Film != "", Memory: o.Memory}, hosts)
	if err != nil {
		return &Result{Plan: p, Died: err.Error()}
	}
	w := r.W
	if o.Echo {
		for _, path := range slices.Sorted(maps.Keys(w.K.Outside)) {
			fmt.Println("outside:", path, w.K.Outside[path])
		}
	}
	if o.Dump != "" {
		none := true
		for _, p := range w.K.Procs() {
			if strings.HasPrefix(p.Label, o.Dump) {
				fmt.Printf("== %s\n%s\n", p.Label, p.Stacks())
				none = false
			}
		}
		if none {
			fmt.Printf("== no process is called %s\n", o.Dump)
		}
	}
	if o.Show {
		r.print()
	}
	steps, hash, _ := simrt.State()
	out = &Result{Plan: p, Events: uint64(w.K.Trace.Count), Trace: fmt.Sprintf("%016x", w.K.Trace.Hash), Sched: fmt.Sprintf("%016x", hash),
		Switches: steps, Simulated: w.Now().Seconds(), Problems: w.Problems, Known: w.Known, Asides: w.Asides, Refusals: w.Refusals, Logged: w.logged(), Asked: w.Asked, Swept: r.swept(), Did: r.did(), Hits: hits.All(), Phases: r.Phases, Full: w.full}
	// What the run was after comes first, and then the steps that came to nothing.
	slices.SortStableFunc(out.Problems, func(a, b Problem) int { return btoi(a.Kind == "missed") - btoi(b.Kind == "missed") })
	for _, c := range w.Provider.Calls {
		out.Answered += btoi(c.Done && !c.Side)
	}
	if r.Film != nil {
		if err := r.Film.write(o.Film, r, out.Trace); err != nil {
			out.Died = err.Error()
		}
	}
	if o.Heap != "" {
		f, err := os.Create(o.Heap)
		if err != nil {
			fatal(err)
		}
		if err := errors.Join(pprof.Lookup("heap").WriteTo(f, 0), f.Close()); err != nil {
			fatal(err)
		}
	}
	w.Close()
	for _, h := range hosts {
		if err := out.addHits(h); err != nil {
			out.Died = err.Error()
		}
		out.ClientMS += float64(h.Time) / 1e6
		if o.Cost {
			for _, op := range slices.Sorted(maps.Keys(h.Cost)) {
				x := h.Cost[op]
				fmt.Printf("  %-6s %-22s %6d calls %8.1f ms\n", h.Kind, op, x[0], float64(x[1])/1e6)
			}
		}
	}
	out.RealMS = float64(simrt.RealNow()-began) / 1e6
	return out
}

// addHits adds what the client programs of a host counted.
func (r *Result) addHits(h *Host) error {
	if h.Kind == "ios" {
		return nil // its program has no marks
	}
	reply, err := h.call(map[string]any{"op": "hits"})
	if err != nil {
		return err
	}
	var more map[int]int
	if err := json.Unmarshal(reply.Result, &more); err != nil {
		return fmt.Errorf("%s client host: %w", h.Kind, err)
	}
	if r.Hits == nil && len(more) > 0 {
		r.Hits = map[int]int{}
	}
	for place, n := range more {
		r.Hits[place] += n
	}
	return nil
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
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		fatal(err)
	}
}

// Execute runs a plan from an empty disk to a checked end.
func Execute(p Plan, c Config, hosts map[string]*Host) (*Runner, error) {
	p.Uses = p.needs()
	w, err := NewWorld(c, programs, p.Yield)
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		// As a string: a JSON number holds only 53 bits of it.
		if answer, err := h.call(map[string]any{"op": "reset", "seed": strconv.FormatUint(p.Seed, 10)}); err != nil {
			return nil, err
		} else if !answer.OK {
			return nil, fmt.Errorf("reset the %s client host: %s", h.Kind, answer.Error)
		}
	}
	w.Provider.Think = p.Think
	if p.uses("power") {
		w.K.First().Volatile()
	}
	r := &Runner{W: w, Plan: p}
	if c.Film {
		r.Film = newFilm(p)
	}
	defer r.phase("", hosts)
	r.phase("start", hosts)
	if err := r.Begin(hosts); err != nil {
		return nil, err
	}
	for _, x := range []struct {
		name string
		do   func()
	}{{"plan", r.Play}, {"settle", r.Settle}, {"check", r.Check}} {
		if !w.stopped() {
			r.phase(x.name, hosts)
			x.do()
		}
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
	os.Exit(2) // 1 says that a run had a problem
}

func hostCommand(dir, kind string) []string {
	return []string{"/bin/sh", filepath.Join(dir, kind, "run.sh")}
}
