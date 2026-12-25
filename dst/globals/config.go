package globals

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

// Config selects what to rewrite and where to put the result.
type Config struct {
	// Dir is the workspace directory that Root is relative to.
	Dir string
	// Root is the package pattern of the program, such as "./cmd/evener".
	Root string
	// Tags are the build tags. They must match the later go build.
	Tags []string
	// Env adds to the environment of the go command. CGO_ENABLED is always 0.
	Env []string

	// Overlay is an overlay to build on: sources are read through it, and the
	// result contains its entries unless they were rewritten in turn.
	Overlay map[string]string
	// OutDir receives the rewritten files, CacheDir the reusable analysis.
	OutDir, CacheDir string
	// ModDir is where go build looks for dependencies that need rewriting, in
	// place of the module cache. It holds only empty directories. Builds that
	// share it share compiled packages, so it has a fixed place by default.
	ModDir string

	// Vars names further single variables, "import/path.Name", in packages
	// outside the workspace, which otherwise keep one copy of everything, each
	// with the reason. Variables whose initialisers use them become per-node
	// too. The default is LibraryVars.
	Vars map[string]string

	// StubSimrt adds a stand-in implementation of simrt to the overlay as a
	// standard-library package, for use without the simulator's kernel.
	StubSimrt bool
}

const (
	// simrtPath is the import path of the runtime support package, whose
	// function Node returns the number of the node that the current goroutine
	// belongs to. Packages that it imports cannot be rewritten.
	simrtPath = "simrt"
	// simulatorPath holds the simulator itself, whose variables stay shared.
	simulatorPath = "primeradiant.com/evener/dst"
	// The simulator runs on this platform only.
	goos, goarch = "linux", "amd64"
)

// Stats says how much a rewrite had to do again.
type Stats struct {
	Checked int // packages type-checked from source in this run
	Written int // files whose rewritten contents changed
}

// Report lists every decision.
type Report struct {
	Vars     []VarDecision
	Inits    []InitDecision
	StdUses  []StdUse
	Packages []PackageReport
	Warnings []string
	Stats    Stats `json:"-"`
}

// VarDecision is the decision for one package-level variable.
type VarDecision struct {
	Package string
	Name    string
	Pos     string
	Type    string
	PerNode bool
	Reason  string
}

// InitDecision is the decision for one init function, or for one variable
// initialiser with effects outside the analysed code.
type InitDecision struct {
	Package  string
	Pos      string
	What     string // "init function" or the initialised variables
	PerNode  bool   // runs again for every node start
	Reason   string
	External []string // library functions it reaches that are not known to be pure
}

// StdUse is a use of standard-library state that belongs to the process.
type StdUse struct {
	Name     string
	Category string
	Package  string
	Pos      string
	In       string
	PerNode  bool // the state is a variable that this rewrite made per-node
}

// PackageReport is one rewritten package.
type PackageReport struct {
	Path    string
	Slot    int // -1 when the package has no per-node variables
	PerNode int
	Shared  int
	Files   int // rewritten source files
}

// Count returns the number of per-node and shared variables.
func (r *Report) Count() (perNode, shared int) {
	for _, v := range r.Vars {
		if v.PerNode {
			perNode++
		} else {
			shared++
		}
	}
	return perNode, shared
}

func isSimulator(p string) bool {
	return p == simulatorPath || strings.HasPrefix(p, simulatorPath+"/")
}

// WriteText writes the report for people.
func (r *Report) WriteText(w io.Writer) error {
	b := &strings.Builder{}
	per, sh := r.Count()
	fmt.Fprintf(b, "%d variables: %d per-node, %d shared\n", per+sh, per, sh)
	for _, warn := range r.Warnings {
		fmt.Fprintf(b, "WARNING: %s\n", warn)
	}
	section := func(title string) { fmt.Fprintf(b, "\n== %s ==\n", title) }
	section("Per-node variables")
	for _, v := range r.Vars {
		if v.PerNode {
			fmt.Fprintf(b, "%s.%s (%s) %s\n    %s\n", v.Package, v.Name, v.Pos, v.Type, v.Reason)
		}
	}
	section("Shared variables")
	for _, v := range r.Vars {
		if !v.PerNode {
			fmt.Fprintf(b, "%s.%s (%s) %s\n    %s\n", v.Package, v.Name, v.Pos, v.Type, v.Reason)
		}
	}
	section("init functions, and initialisers that reach library state")
	for _, d := range r.Inits {
		mode := "runs once"
		if d.PerNode {
			mode = "runs for every node"
		}
		fmt.Fprintf(b, "%s %s (%s): %s\n    %s\n", d.Package, d.What, d.Pos, mode, d.Reason)
		for _, e := range d.External {
			fmt.Fprintf(b, "    reaches %s\n", e)
		}
	}
	section("Uses of process-wide standard-library state")
	byName := map[string][]StdUse{}
	for _, u := range r.StdUses {
		byName[u.Category+"\x00"+u.Name] = append(byName[u.Category+"\x00"+u.Name], u)
	}
	keys := make([]string, 0, len(byName))
	for k := range byName {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		uses := byName[k]
		cat, name, _ := strings.Cut(k, "\x00")
		note := ""
		if uses[0].PerNode {
			note = ", rewritten to per-node state"
		}
		fmt.Fprintf(b, "%s (%s%s): %d\n", name, cat, note, len(uses))
		for _, u := range uses {
			fmt.Fprintf(b, "    %s %s in %s\n", u.Package, u.Pos, u.In)
		}
	}
	section("Packages")
	for _, p := range r.Packages {
		fmt.Fprintf(b, "%4d %s: %d per-node, %d shared, %d files rewritten\n", p.Slot, p.Path, p.PerNode, p.Shared, p.Files)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
