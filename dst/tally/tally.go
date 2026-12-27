// Package tally adds up what very many simulator runs found. A tally says which
// seeds have run, what they cost, how often each fault and each kind of work
// occurred, and which seeds failed in which way. It stays small enough to be
// sent from every machine that takes part and to be merged with the others.
package tally

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// Tally is what a file holds.
type Tally struct {
	Parts []*Part `json:"parts"`
}

// Kind is what has to be the same for two seeds to mean the same.
type Kind struct {
	Commit   string `json:"commit"`             // of the program
	Variant  string `json:"variant,omitempty"`  // what else its build was told: a patch that was taken out, by its hash, marks or tags
	Code     string `json:"client_code"`        // that the clients ran, by its hash: it is read from the checkout when they start
	Clients  string `json:"clients"`            // as the plans were drawn for them
	Features string `json:"features,omitempty"` // exactly these, if any are named
	With     string `json:"with,omitempty"`     // these besides those that the seed chose
	Lag      int    `json:"lag"`                // -1 is what the seed says
	Twice    bool   `json:"twice,omitempty"`
	Memory   int    `json:"memory_mb"` // that a run could take
}

func (k Kind) String() string {
	s := k.Commit
	if k.Variant != "" {
		s += " (built with -undo, -marks or -tags: " + cut(k.Variant, 12) + ")"
	}
	s += ", clients " + k.Clients
	if k.Code != "" {
		sum := sha256.Sum256([]byte(k.Code))
		s += " (code " + hex.EncodeToString(sum[:4]) + ")"
	}
	return s
}

// Part adds up runs of one kind.
type Part struct {
	Kind
	Done      Ranges           `json:"done"`
	Runs      uint64           `json:"runs"`
	Failed    uint64           `json:"failed"`
	Full      uint64           `json:"full"` // ended because they took too much memory
	CPU       float64          `json:"cpu_s"`
	ClientCPU float64          `json:"client_cpu_s"`
	Simulated float64          `json:"simulated_s"`
	Events    uint64           `json:"events"`
	Switches  uint64           `json:"switches"`
	Devices   map[string]int64 `json:"devices"`  // kinds of clients
	Mixes     map[string]*Mix  `json:"mixes"`    // runs by the kinds of clients that took part, such as "ios+web"
	Features  map[string]int64 `json:"features"` // runs that had them
	Steps     map[string]int64 `json:"steps"`    // what users and faults did; 0 if such a step was only tried
	Known     map[string]int64 `json:"known"`    // runs that met a known case
	Failures  []*Failure       `json:"failures"`
}

// Mix adds up the runs in which the same kinds of clients took part.
type Mix struct {
	Runs   uint64  `json:"runs"`
	Failed uint64  `json:"failed"`
	CPU    float64 `json:"cpu_s"` // with that of the clients
}

func (p *Part) mix(name string, m Mix) {
	x := p.Mixes[name]
	if x == nil {
		x = &Mix{}
		p.Mixes[name] = x
	}
	x.Runs += m.Runs
	x.Failed += m.Failed
	x.CPU += m.CPU
}

// Failure is a way to fail. Two problems are the same one if they differ only
// in numbers, names and texts of the plan.
type Failure struct {
	Kind    string `json:"kind"`
	What    string `json:"what"`
	Example string `json:"example"` // of the first of the seeds
	Seeds   Ranges `json:"seeds"`
}

// Run is one run. Problem is empty in one that did not fail.
type Run struct {
	Seed           uint64
	CPU, ClientCPU float64 // seconds
	Simulated      float64
	Events         uint64
	Switches       uint64
	Full           bool
	Devices, Uses  []string
	Known          []string
	Steps          map[string]int
	Problems       []Problem
}

// Problem is one thing that was wrong.
type Problem struct{ Kind, Detail string }

// Part returns the part for runs of kind k.
func (t *Tally) Part(k Kind) *Part {
	for _, p := range t.Parts {
		if p.Kind == k {
			return p
		}
	}
	p := &Part{Kind: k, Devices: map[string]int64{}, Mixes: map[string]*Mix{}, Features: map[string]int64{}, Steps: map[string]int64{}, Known: map[string]int64{}}
	t.Parts = append(t.Parts, p)
	return p
}

// Add counts a run.
func (p *Part) Add(r Run) {
	p.Done.Add(r.Seed)
	p.Runs++
	mix := Mix{Runs: 1, CPU: r.CPU + r.ClientCPU}
	if len(r.Problems) > 0 {
		p.Failed++
		mix.Failed = 1
	}
	p.mix(strings.Join(slices.Compact(slices.Sorted(slices.Values(r.Devices))), "+"), mix)
	if r.Full {
		p.Full++
	}
	p.CPU += r.CPU
	p.ClientCPU += r.ClientCPU
	p.Simulated += r.Simulated
	p.Events += r.Events
	p.Switches += r.Switches
	for _, x := range r.Devices {
		p.Devices[x]++
	}
	for _, x := range r.Uses {
		p.Features[x]++
	}
	for _, x := range slices.Compact(slices.Sorted(slices.Values(r.Known))) {
		p.Known[x]++
	}
	for x, n := range r.Steps {
		p.Steps[x] += int64(n)
	}
	for _, x := range r.Problems {
		f := &Failure{Kind: x.Kind, What: Gist(x.Detail), Example: cut(x.Detail, 400)}
		if seen := slices.ContainsFunc(p.Failures, func(o *Failure) bool { return o.Kind == f.Kind && o.What == f.What && o.Seeds.Has(r.Seed) }); !seen {
			f.Seeds.Add(r.Seed)
			p.fail(f)
		}
	}
}

func (p *Part) fail(f *Failure) {
	for _, x := range p.Failures {
		if x.Kind != f.Kind || x.What != f.What {
			continue
		}
		if f.Seeds.First(1)[0] < x.Seeds.First(1)[0] {
			x.Example = f.Example
		}
		for _, r := range f.Seeds.r {
			x.Seeds.add(r)
		}
		return
	}
	p.Failures = append(p.Failures, f)
}

var (
	quoted = regexp.MustCompile(`"[^"\n]*"`)
	word   = regexp.MustCompile(`^"[a-z]+"$`) // names a part of the screen or a reason
	names  = regexp.MustCompile(`[\w.+-]*\d[\w.+-]*`)
	paths  = regexp.MustCompile(`[^\s"]*/[^\s"]*`)
)

// Gist is what remains of a problem without the numbers, names and texts that
// belong to one run.
func Gist(detail string) string {
	line, _, _ := strings.Cut(detail, "\n")
	line = quoted.ReplaceAllStringFunc(line, func(s string) string {
		if word.MatchString(s) {
			return s
		}
		return `""`
	})
	line = paths.ReplaceAllStringFunc(line, func(s string) string { return names.ReplaceAllString(s, "*") })
	return cut(names.ReplaceAllString(line, "#"), 160)
}

func cut(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

// doubled returns the seeds that both have counted.
func (t *Tally) doubled(o *Tally) (both Ranges) {
	for _, q := range o.Parts {
		i := slices.IndexFunc(t.Parts, func(p *Part) bool { return p.Kind == q.Kind })
		if i < 0 {
			continue
		}
		alone := q.Done.Without(t.Parts[i].Done)
		for _, x := range q.Done.Without(alone).r {
			both.add(x)
		}
	}
	return both
}

// Merge adds everything of o, which must not have counted a seed of t.
func (t *Tally) Merge(o *Tally) error {
	if both := t.doubled(o); both.Len() > 0 {
		return fmt.Errorf("both have counted seeds %s", both)
	}
	for _, q := range o.Parts {
		p := t.Part(q.Kind)
		for _, r := range q.Done.r {
			p.Done.add(r)
		}
		p.Runs += q.Runs
		p.Failed += q.Failed
		p.Full += q.Full
		p.CPU += q.CPU
		p.ClientCPU += q.ClientCPU
		p.Simulated += q.Simulated
		p.Events += q.Events
		p.Switches += q.Switches
		for _, x := range []struct{ to, from map[string]int64 }{{p.Devices, q.Devices}, {p.Features, q.Features}, {p.Steps, q.Steps}, {p.Known, q.Known}} {
			for name, n := range x.from {
				x.to[name] += n
			}
		}
		for name, m := range q.Mixes {
			p.mix(name, *m)
		}
		for _, f := range q.Failures {
			p.fail(f)
		}
	}
	return nil
}

// Read reads a tally. A file that does not exist is an empty one.
func Read(file string) (*Tally, error) {
	t := &Tally{}
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	whole := &Tally{} // Merge refuses two parts with the same seeds, and gives each part its maps
	for _, p := range t.Parts {
		if p == nil || p.Runs != p.Done.Len() || slices.ContainsFunc(p.Failures, func(f *Failure) bool { return f == nil || f.Seeds.Len() == 0 }) {
			return nil, fmt.Errorf("%s: the counts do not fit the seeds", file)
		}
		if err := whole.Merge(&Tally{Parts: []*Part{p}}); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return whole, nil
}

// Write replaces the file at once, so that it always holds a whole tally.
func (t *Tally) Write(file string) error {
	for _, p := range t.Parts {
		slices.SortFunc(p.Failures, func(a, b *Failure) int {
			return cmp.Or(cmp.Compare(b.Seeds.Len(), a.Seeds.Len()), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.What, b.What))
		})
	}
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return err
	}
	return fsatomic.WriteWithoutSync(file, append(b, '\n'), 0o644)
}

// kinds counts the runs that had each kind of problem. A run that failed in two
// ways of one kind is one run.
func (p *Part) kinds() map[string]uint64 {
	seeds, n := map[string]*Ranges{}, map[string]uint64{}
	for _, f := range p.Failures {
		if seeds[f.Kind] == nil {
			seeds[f.Kind] = &Ranges{}
		}
		for _, x := range f.Seeds.r {
			seeds[f.Kind].add(x)
		}
		n[f.Kind] = seeds[f.Kind].Len()
	}
	return n
}

// Print writes the tally for people.
func (t *Tally) Print(w io.Writer) {
	for _, p := range t.Parts {
		n := float64(max(p.Runs, 1))
		_, _ = fmt.Fprintf(w, "%s: %d runs, %d failed, %d of them out of memory\n", p.Kind, p.Runs, p.Failed, p.Full)
		_, _ = fmt.Fprintf(w, "  %.1f processor hours, %.2f s a run (clients %.2f); %.0f h simulated\n",
			(p.CPU+p.ClientCPU)/3600, (p.CPU+p.ClientCPU)/n, p.ClientCPU/n, p.Simulated/3600)
		_, _ = fmt.Fprintf(w, "  seeds %s\n", cut(p.Done.String(), 200))
		for _, x := range []struct {
			name string
			m    map[string]int64
		}{{"devices", p.Devices}, {"features", p.Features}, {"steps", p.Steps}, {"known", p.Known}} {
			_, _ = fmt.Fprintf(w, "  %s:", x.name)
			for _, k := range slices.SortedFunc(maps.Keys(x.m), func(a, b string) int { return cmp.Or(cmp.Compare(x.m[b], x.m[a]), cmp.Compare(a, b)) }) {
				_, _ = fmt.Fprintf(w, " %s %d,", strings.TrimSpace(k), x.m[k])
			}
			_, _ = fmt.Fprintln(w)
		}
		for _, name := range slices.Sorted(maps.Keys(p.Mixes)) {
			m := p.Mixes[name]
			_, _ = fmt.Fprintf(w, "  with %s: %d runs, %d failed, %.1f processor hours\n", name, m.Runs, m.Failed, m.CPU/3600)
		}
		kinds := p.kinds()
		for _, k := range slices.SortedFunc(maps.Keys(kinds), func(a, b string) int { return cmp.Or(cmp.Compare(kinds[b], kinds[a]), cmp.Compare(a, b)) }) {
			_, _ = fmt.Fprintf(w, "  %s in %d runs\n", k, kinds[k])
		}
		for _, f := range p.Failures {
			_, _ = fmt.Fprintf(w, "  %6d %s: %s\n         seeds %s\n", f.Seeds.Len(), f.Kind, f.What, cut(strings.Trim(fmt.Sprint(f.Seeds.First(8)), "[]"), 100))
		}
	}
}
