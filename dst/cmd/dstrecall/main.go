// Command dstrecall measures how many past bugs the simulator finds. Each case
// is a directory with undo.patch, which takes one past fix out of the current
// code again. The simulator gets the resulting program, a list of seeds and a
// time limit, and nothing else. A case counts as found when a seed breaks a
// rule with the fix undone and the same seed breaks none without it.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	cases, only, clean, out, clients string
	seed                             uint64
	n, jobs                          int
	limit                            time.Duration
	aggregate                        bool
}

// finding is what one seed reported.
type finding struct {
	Plan struct {
		Seed uint64 `json:"seed"`
	} `json:"plan"`
	Problems []struct {
		Kind string `json:"kind"`
		What string `json:"detail"`
	} `json:"problems"`
	Died string `json:"died"`
}

type verdict struct {
	Case     string   `json:"case"`
	Found    bool     `json:"found"`
	Seed     uint64   `json:"seed,omitempty"`
	Kinds    []string `json:"kinds,omitempty"`
	First    string   `json:"first,omitempty"`
	Seeds    int      `json:"seeds"`
	Seconds  float64  `json:"seconds"`
	BuildErr string   `json:"build_error,omitempty"`
}

func main() {
	var o options
	flag.StringVar(&o.cases, "cases", "", "directory with one folder per past bug")
	flag.StringVar(&o.only, "only", "", "comma-separated names of the cases to run")
	flag.StringVar(&o.clean, "clean", "", "simulator binary of the current code")
	flag.StringVar(&o.out, "out", "", "directory for binaries and results")
	flag.StringVar(&o.clients, "clients", "web", "client kinds that may take part")
	flag.Uint64Var(&o.seed, "seed", 1, "first seed")
	flag.IntVar(&o.n, "n", 200, "how many seeds")
	flag.IntVar(&o.jobs, "j", 1, "runs at the same time")
	flag.DurationVar(&o.limit, "limit", 2*time.Minute, "simulation time per case")
	flag.BoolVar(&o.aggregate, "aggregate", false, "print only totals, never a case")
	flag.Parse()
	if err := o.run(); err != nil {
		fmt.Fprintln(os.Stderr, "dstrecall:", err)
		os.Exit(1)
	}
}

func (o *options) run() error {
	entries, err := os.ReadDir(o.cases)
	if err != nil {
		return err
	}
	var all []verdict
	for _, e := range entries {
		dir := filepath.Join(o.cases, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
			continue
		}
		if o.only != "" && !slices.Contains(strings.Split(o.only, ","), e.Name()) {
			continue
		}
		v := o.try(e.Name(), filepath.Join(dir, "undo.patch"))
		all = append(all, v)
		if !o.aggregate {
			b, _ := json.Marshal(v)
			fmt.Println(string(b))
		}
	}
	found, broken := 0, 0
	for _, v := range all {
		if v.Found {
			found++
		}
		if v.BuildErr != "" {
			broken++
		}
	}
	fmt.Printf("%d of %d found; %d did not build\n", found, len(all), broken)
	b, err := json.MarshalIndent(all, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(o.out, "verdicts.json"), b, 0o600)
}

var goFile = regexp.MustCompile(`(?m)^(?:\+\+\+ b|--- a)/\S+\.go$`)

func (o *options) try(name, patch string) verdict {
	v := verdict{Case: name}
	dir := filepath.Join(o.out, name)
	fail := func(err error, out []byte) verdict {
		v.BuildErr = fmt.Sprintf("%v: %.600s", err, out)
		return v
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err, nil)
	}
	text, err := os.ReadFile(patch)
	if err != nil {
		return fail(err, nil)
	}
	work, _ := filepath.Abs(filepath.Join(dir, "work"))
	bin := o.clean
	args := []string{"run", "./dst/cmd/dstbuild", "-undo", patch, "-work", work}
	if goFile.Match(text) {
		bin, _ = filepath.Abs(filepath.Join(dir, "dst"))
		args = append(args, "-o", bin, "./cmd/evener")
	}
	if out, err := exec.CommandContext(context.Background(), "go", args...).CombinedOutput(); err != nil {
		return fail(err, out)
	}
	env := os.Environ()
	if _, err := os.Stat(filepath.Join(work, "src")); err == nil {
		env = append(env, "EVENER_SRC="+filepath.Join(work, "src"), "DST_REBUILD=1",
			"DST_WEB_DIST="+filepath.Join(work, "web"), "DST_EXPO_DIST="+filepath.Join(work, "expo"))
	}
	start := time.Now()
	const batch = 40
	for from := o.seed; from < o.seed+uint64(o.n) && time.Since(start) < o.limit; from += batch {
		n := min(batch, int(o.seed)+o.n-int(from))
		got, err := o.seeds(bin, env, dir, from, n, o.limit-time.Since(start))
		if err != nil {
			return fail(err, nil)
		}
		v.Seeds += len(got)
		slices.SortFunc(got, func(a, b finding) int { return int(a.Plan.Seed) - int(b.Plan.Seed) })
		for _, f := range got {
			if len(f.Problems) == 0 && f.Died == "" {
				continue
			}
			base, err := o.seeds(o.clean, os.Environ(), filepath.Join(o.out, "clean"), f.Plan.Seed, 1, time.Minute)
			if err != nil || len(base) != 1 || len(base[0].Problems) > 0 || base[0].Died != "" {
				continue
			}
			v.Found, v.Seed = true, f.Plan.Seed
			for _, p := range f.Problems {
				if !slices.Contains(v.Kinds, p.Kind) {
					v.Kinds = append(v.Kinds, p.Kind)
				}
			}
			if len(f.Problems) > 0 {
				v.First = f.Problems[0].Kind + ": " + f.Problems[0].What
			} else {
				v.First = f.Died
			}
			break
		}
		env = append(env, "DST_REBUILD=")
		if v.Found {
			break
		}
	}
	v.Seconds = time.Since(start).Seconds()
	return v
}

func (o *options) seeds(bin string, env []string, dir string, from uint64, n int, limit time.Duration) ([]finding, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "results.jsonl")
	_ = os.Remove(file)
	cmd := exec.CommandContext(context.Background(), bin, "-seed", strconv.FormatUint(from, 10), "-n", strconv.Itoa(n), "-j", strconv.Itoa(o.jobs), "-q",
		"-clients", o.clients, "-results", file, "-limit", limit.String())
	cmd.Env = env
	out, failed := cmd.CombinedOutput()
	if exit := new(exec.ExitError); failed != nil && !errors.As(failed, &exit) {
		return nil, fmt.Errorf("%w: %.300s", failed, out)
	}
	f, err := os.Open(file)
	if err != nil {
		// Problems found also end the simulator with an error, but it writes them down first.
		return nil, fmt.Errorf("the simulator wrote no results (%w): %.300s", errors.Join(failed, err), out)
	}
	defer func() { _ = f.Close() }()
	var list []finding
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<26)
	for sc.Scan() {
		var x finding
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			return nil, err
		}
		list = append(list, x)
	}
	return list, sc.Err()
}
