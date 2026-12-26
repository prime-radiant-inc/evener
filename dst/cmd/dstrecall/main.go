// Command dstrecall measures how many past bugs the simulator finds. Each case
// is a directory with undo.patch, which takes one past fix out of the current
// code again. The simulator gets the resulting program, a list of seeds and a
// time limit, and nothing else. A case counts as found when a seed breaks a
// rule with the fix undone, and the current code breaks none with the same
// seed nor with the same plan under other interleavings: any change to the
// code shifts the timing, so one clean run would not show that the current
// code is free of the same problem.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type options struct {
	cases, only, clean, out, clients, features string
	plans                                      string
	seed                                       uint64
	n, jobs                                    int
	limit                                      time.Duration
	aggregate, count                           bool
}

// finding is what one seed reported.
type finding struct {
	Plan     map[string]any `json:"plan"`
	Problems []struct {
		Kind string `json:"kind"`
		What string `json:"detail"`
	} `json:"problems"`
	Died string      `json:"died"`
	Hits map[int]int `json:"hits"`
	seed uint64      // of the plan, whose numbers stay as they are written
}

func readFinding(line []byte) (f finding, err error) {
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if err := d.Decode(&f); err != nil {
		return f, err
	}
	n, _ := f.Plan["seed"].(json.Number)
	if f.seed, err = strconv.ParseUint(n.String(), 10, 64); err != nil {
		return f, fmt.Errorf("the seed of a plan: %w", err)
	}
	return f, nil
}

// cut says why the simulator itself broke the run off or could not do all of
// it: too much memory, something that the simulated machine lacks, a failure of
// its own. Such a run shows nothing about the program, whatever else it
// reported. An endless loop ends a run too, but is the program's.
func (f finding) cut() string {
	if f.Died != "" {
		return f.Died
	}
	for _, p := range f.Problems {
		if p.Kind == "harness" {
			return p.Kind + ": " + p.What
		}
	}
	return ""
}

// broken reports whether the program broke a rule in a run that counts.
func (f finding) broken() bool { return f.cut() == "" && len(f.Problems) > 0 }

type verdict struct {
	Case     string   `json:"case"`
	Found    bool     `json:"found"`
	Seed     uint64   `json:"seed,omitempty"`
	Kinds    []string `json:"kinds,omitempty"`
	First    string   `json:"first,omitempty"`
	Hits     int      `json:"hits,omitempty"` // with -count, how many seeds find it
	Seeds    int      `json:"seeds"`
	Doubtful int      `json:"doubtful,omitempty"` // failures that the current code shows too
	AlsoNow  []uint64 `json:"doubtful_seeds,omitempty"`
	CutOff   int      `json:"cut_off,omitempty"` // seeds that show nothing, because the simulator broke off that run, or one that was to confirm it
	CutFirst string   `json:"cut_first,omitempty"`
	Seconds  float64  `json:"seconds"`
	BuildErr string   `json:"build_error,omitempty"`
	Marks    []mark   `json:"marks,omitempty"` // what the patch changes, and whether it ran at all
	Notes    []string `json:"notes,omitempty"` // in what the case differs from one that is measured in full
}

// mark is a place that the undone fix changes. A missed case whose places
// never ran is one that the simulator does not get to; when they ran, it got
// there and did not notice, or something else had to happen as well.
type mark struct {
	Place string `json:"place"`
	Runs  int    `json:"runs"`           // how many seeds came by
	Times int    `json:"times"`          // and how often in all of them
	Seed  uint64 `json:"seed,omitempty"` // the first of them
}

// ran reports whether any marked place ran.
func (v verdict) ran() bool {
	return slices.ContainsFunc(v.Marks, func(m mark) bool { return m.Runs > 0 })
}

func main() {
	var o options
	flag.StringVar(&o.cases, "cases", "dst/recall", "directory with one folder per past bug")
	flag.StringVar(&o.plans, "plans", "", "instead of searching, undo what each plan in this directory guards and see whether the plan reports it")
	flag.StringVar(&o.only, "only", "", "comma-separated names of the cases, or of the plans, to run")
	flag.StringVar(&o.clean, "clean", "", "simulator binary of the current code")
	flag.StringVar(&o.out, "out", "", "directory for binaries and results")
	flag.StringVar(&o.clients, "clients", "web", "client kinds that may take part")
	flag.StringVar(&o.features, "features", "", "use exactly these features in the plans, to measure one area")
	flag.BoolVar(&o.count, "count", false, "go through all seeds and count those that find the case")
	flag.Uint64Var(&o.seed, "seed", 1, "first seed")
	flag.IntVar(&o.n, "n", 200, "how many seeds")
	flag.IntVar(&o.jobs, "j", 1, "runs at the same time")
	flag.DurationVar(&o.limit, "limit", 10*time.Minute, "processor time to search with per case")
	flag.BoolVar(&o.aggregate, "aggregate", false, "print only totals, never a case")
	flag.Parse()
	run := o.run
	if o.plans != "" {
		run = o.guard
	}
	err := o.check()
	if err == nil {
		err = run()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dstrecall:", err)
		os.Exit(1)
	}
}

// check refuses what would search nothing, or do nothing without saying so.
func (o *options) check() error {
	var err error
	if flag.NArg() > 0 {
		err = fmt.Errorf("unknown argument %s", flag.Arg(0))
	}
	if o.clean == "" || o.out == "" {
		err = errors.New("-clean and -out are needed")
	}
	if o.n < 1 || o.jobs < 1 || o.limit <= 0 {
		err = errors.New("-n, -j and -limit are above 0")
	}
	if o.plans != "" {
		flag.Visit(func(f *flag.Flag) {
			if slices.Contains([]string{"features", "count", "seed", "n", "limit", "aggregate"}, f.Name) {
				err = fmt.Errorf("-%s and -plans do not go together", f.Name)
			}
		})
	}
	return err
}

// chosen returns those of the names that -only asks for, or all.
func (o *options) chosen(names []string) ([]string, error) {
	if o.only == "" {
		return names, nil
	}
	only := strings.Split(o.only, ",")
	for _, name := range only {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("there is no %q", name)
		}
	}
	return slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(only, name) }), nil
}

func (o *options) run() error {
	entries, err := os.ReadDir(o.cases)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(o.cases, e.Name(), "undo.patch")); err != nil {
			if e.IsDir() {
				fmt.Fprintln(os.Stderr, "dstrecall: this is no case:", err)
			}
			continue
		}
		names = append(names, e.Name())
	}
	if names, err = o.chosen(names); err != nil {
		return err
	}
	if len(names) == 0 {
		return errors.New("there is no such case")
	}
	built := make(chan program) // one case is built while another is searched
	go func() {
		defer close(built)
		for _, name := range names {
			built <- o.build(name, filepath.Join(o.cases, name, "undo.patch"))
		}
	}()
	var all []verdict
	for p := range built {
		v := verdict{Case: p.name, BuildErr: p.err}
		if p.err == "" {
			v = o.search(p)
		}
		_ = os.Remove(filepath.Join(o.out, p.name, "dst"))
		_ = os.RemoveAll(filepath.Join(o.out, p.name, "work", "ios")) // half a gigabyte
		all = append(all, v)
		if !o.aggregate {
			b, _ := json.Marshal(v)
			fmt.Println(string(b))
		}
	}
	found, broken, missed, never, cut, open, noted := 0, 0, 0, 0, 0, 0, 0
	for _, v := range all {
		cut += v.CutOff
		if len(v.Notes) > 0 {
			noted++
		}
		if v.CutOff > 0 && !v.Found {
			open++
		}
		if !v.Found && len(v.Marks) > 0 {
			missed++
			if !v.ran() {
				never++
			}
		}
		if v.Found {
			found++
		}
		if v.BuildErr != "" {
			broken++
		}
	}
	fmt.Printf("%d of %d found; %d did not build\n", found, len(all), broken)
	if missed > 0 {
		fmt.Printf("of %d missed ones with marks, %d never ran what was undone\n", missed, never)
	}
	if noted > 0 {
		fmt.Printf("%d were searched without their marks or without a part of their patch, as their notes say\n", noted)
	}
	if cut > 0 {
		fmt.Printf("%d seeds show nothing, because the simulator broke a run off; %d of the cases not found have such seeds\n", cut, open)
	}
	b, err := json.MarshalIndent(all, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.out, "verdicts.json"), b, 0o600); err != nil {
		return err
	}
	if broken > 0 { // what never ran is neither found nor missed
		return fmt.Errorf("%d of %d cases did not run, so this measures nothing for them", broken, len(all))
	}
	return nil
}

var changed = regexp.MustCompile(`(?m)^(?:\+\+\+ b|--- a)/(\S+)`)

// clientTree holds what only the client hosts bundle, but for Go files.
var clientTree = regexp.MustCompile(`^(?:cmd/evener-hub/frontend|appwire-client/typescript|ios)/`)

// touches tells what a patch changes: the program, with all that it embeds, the
// iPhone's code, or code of another client.
func touches(patch []byte) (program, ios, others bool) {
	for _, m := range changed.FindAllSubmatch(patch, -1) {
		name := string(m[1])
		switch {
		case strings.HasSuffix(name, ".go") || !clientTree.MatchString(name):
			program = true
		case strings.HasPrefix(name, "ios/"):
			ios = true
		default:
			others = true
		}
	}
	return program, ios, others
}

// program is the current code with one fix taken out.
type program struct {
	name, dir, bin, err string
	env                 []string
	places              []string // what is marked in it
	notes               []string // what it lacks
}

func (o *options) build(name, patch string) program {
	p := program{name: name, dir: filepath.Join(o.out, name), bin: o.clean, env: os.Environ()}
	fail := func(err error, out []byte) program {
		p.err = fmt.Sprintf("%v: %.600s", err, out)
		return p
	}
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return fail(err, nil)
	}
	text, err := os.ReadFile(patch)
	if err != nil {
		return fail(err, nil)
	}
	work, _ := filepath.Abs(filepath.Join(p.dir, "work"))
	args := []string{"run", "./dst/cmd/dstbuild", "-undo", patch, "-work", work}
	ofProgram, ofPhone, ofOthers := touches(text)
	if ofProgram {
		p.bin, _ = filepath.Abs(filepath.Join(p.dir, "dst"))
		args = append(args, "-o", p.bin, "./cmd/evener")
	}
	marked := slices.Insert(slices.Clone(args), 2, "-marks")
	if said, unmarked := exec.CommandContext(context.Background(), "go", marked...).CombinedOutput(); unmarked == nil {
		b, err := os.ReadFile(filepath.Join(work, "marks.json"))
		if err != nil {
			return fail(err, nil)
		}
		if err := json.Unmarshal(b, &p.places); err != nil {
			return fail(err, nil)
		}
	} else if out, err := exec.CommandContext(context.Background(), "go", args...).CombinedOutput(); err != nil {
		return fail(err, out)
	} else {
		p.notes = append(p.notes, fmt.Sprintf("nothing is marked, because the build with marks failed: %v: %.600s", unmarked, said))
	}
	if _, err := os.Stat(filepath.Join(work, "src")); err == nil {
		p.env = append(p.env, "EVENER_SRC="+filepath.Join(work, "src"),
			"DST_WEB_DIST="+filepath.Join(work, "web"))
		if ofPhone {
			if !slices.Contains(strings.Split(o.clients, ","), "ios") {
				if !ofProgram && !ofOthers {
					return fail(errors.New("the patch changes only iPhone code, and -clients leaves the iPhone out"), nil)
				}
				p.notes = append(p.notes, "the iPhone's part of the patch is not undone, because -clients leaves the iPhone out")
				return p
			}
			host := filepath.Join(work, "ios")
			if out, err := exec.CommandContext(context.Background(), "dst/clients/ios/build.sh", "--source", filepath.Join(work, "src"), "--out", host).CombinedOutput(); err != nil {
				return fail(err, out[max(0, len(out)-2000):])
			}
			p.env = append(p.env, "EVENER_IOS_HOST_BUILD="+host)
		}
	}
	return p
}

func (o *options) search(p program) verdict {
	v := verdict{Case: p.name, Notes: p.notes}
	for _, place := range p.places {
		v.Marks = append(v.Marks, mark{Place: place})
	}
	fail := func(err error) verdict {
		v.BuildErr = err.Error()
		return v
	}
	var spent time.Duration
	const batch = 16
	for done := 0; done < o.n && spent < o.limit; done += batch {
		n := min(batch, o.n-done)
		got, cost, err := o.simulate(p.bin, p.env, p.dir, "-seed", strconv.FormatUint(o.seed+uint64(done), 10), "-n", strconv.Itoa(n), "-features", o.features)
		if err == nil && len(got) != n {
			err = fmt.Errorf("%d results for %d seeds", len(got), n)
		}
		if err != nil {
			return fail(err)
		}
		spent += cost
		v.Seeds += len(got)
		slices.SortFunc(got, func(a, b finding) int { return cmp.Compare(a.seed, b.seed) })
		for _, f := range got {
			for i, n := range f.Hits {
				m := &v.Marks[i]
				if m.Runs == 0 {
					m.Seed = f.seed
				}
				m.Runs++
				m.Times += n
			}
			cut := f.cut()
			if f.broken() {
				fails, why, err := o.cleanFails(f)
				if err != nil {
					return fail(err)
				}
				if fails {
					v.Doubtful++
					v.AlsoNow = append(v.AlsoNow, f.seed)
					continue
				}
				cut = why
			}
			if cut != "" {
				if v.CutOff++; v.CutOff == 1 {
					v.CutFirst = fmt.Sprintf("seed %d: %s", f.seed, cut)
				}
			}
			if cut != "" || !f.broken() {
				continue
			}
			v.Hits++
			if v.Found {
				continue
			}
			v.Found, v.Seed = true, f.seed
			for _, p := range f.Problems {
				if !slices.Contains(v.Kinds, p.Kind) {
					v.Kinds = append(v.Kinds, p.Kind)
				}
			}
			v.First = f.Problems[0].Kind + ": " + f.Problems[0].What
			if !o.count {
				break
			}
		}
		if v.Found && !o.count {
			break
		}
	}
	v.Seconds = spent.Seconds()
	return v
}

const interleavings = 8

// cleanFails reports whether the current code fails the plan of f too, with its
// own seed or with others. When it does not, but the simulator broke off one of
// the runs, cut says why: then nobody knows.
func (o *options) cleanFails(f finding) (fails bool, cut string, err error) {
	dir := filepath.Join(o.out, "clean")
	plans := filepath.Join(dir, "plans")
	if err := errors.Join(os.RemoveAll(plans), os.MkdirAll(plans, 0o700)); err != nil {
		return false, "", err
	}
	for i := range uint64(interleavings) {
		plan := maps.Clone(f.Plan)
		plan["seed"] = f.seed + i<<32
		b, err := json.Marshal(plan)
		if err != nil {
			return false, "", err
		}
		if err := os.WriteFile(filepath.Join(plans, fmt.Sprintf("%d.json", i)), b, 0o600); err != nil {
			return false, "", err
		}
	}
	got, _, err := o.simulate(o.clean, os.Environ(), dir, "-plan", plans)
	if err == nil && len(got) != interleavings {
		err = fmt.Errorf("%d results for %d runs of the current code", len(got), interleavings)
	}
	for _, x := range got {
		cut = cmp.Or(cut, x.cut())
	}
	return slices.ContainsFunc(got, finding.broken), cut, err
}

// simulate returns what the runs reported and the processor time they took.
func (o *options) simulate(bin string, env []string, dir string, what ...string) ([]finding, time.Duration, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, 0, err
	}
	file := filepath.Join(dir, "results.jsonl")
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, 0, err
	}
	cmd := exec.CommandContext(context.Background(), bin, append(what, "-j", strconv.Itoa(o.jobs), "-q", "-clients", o.clients, "-results", file)...)
	cmd.Env = env
	out, failed := cmd.CombinedOutput()
	if exit := new(exec.ExitError); failed != nil && (!errors.As(failed, &exit) || exit.ExitCode() != 1) { // 1 says that a run had a problem
		return nil, 0, fmt.Errorf("%w: %.300s", failed, out)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, 0, fmt.Errorf("the simulator wrote no results (%w): %.300s", err, out)
	}
	defer func() { _ = f.Close() }()
	var list []finding
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<26)
	for sc.Scan() {
		x, err := readFinding(sc.Bytes())
		if err != nil {
			return nil, 0, err
		}
		list = append(list, x)
	}
	return list, cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime(), sc.Err()
}
