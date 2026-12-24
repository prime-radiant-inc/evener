package globals

import (
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

// Config selects what to rewrite and where to put the result.
type Config struct {
	// Dir is the workspace directory that Root is relative to.
	Dir string
	// Root is the package pattern of the program, such as "./cmd/evener".
	Root string
	// Tags are the build tags, and BuildFlags further go list flags. They
	// must match the later go build.
	Tags       []string
	BuildFlags []string
	// Env adds to the environment of the go command. CGO_ENABLED is always 0.
	Env          []string
	GOOS, GOARCH string // default linux/amd64

	// Overlay is an overlay to build on: sources are read through it, and the
	// result contains its entries unless they were rewritten in turn.
	Overlay map[string]string
	// OutDir receives the rewritten files, CacheDir the reusable analysis.
	OutDir, CacheDir string
	// ModDir is where go build looks for dependencies that need rewriting, in
	// place of the module cache. It holds only empty directories. Builds that
	// share it share compiled packages, so it has a fixed place by default.
	ModDir string

	// Include lists the import path patterns whose variables become per-node,
	// in addition to the packages of the workspace: "net/http", "log/...".
	Include []string
	// Vars names further single variables, "import/path.Name", in packages that
	// otherwise keep one copy of everything, each with the reason. Variables
	// whose initialisers use them become per-node too. The default is
	// LibraryVars.
	Vars map[string]string
	// Exclude removes packages from that set; default the simulator itself.
	Exclude []string
	// Overrides settles individual variables, named "import/path.Name".
	Overrides map[string]Override

	// Simrt is the import path of the runtime support package, whose function
	// Node returns the number of the node that the current goroutine belongs
	// to; default "simrt". Packages that it imports cannot be rewritten.
	Simrt string
	// StubSimrt adds a stand-in implementation of Simrt to the overlay as a
	// standard-library package, for use without the simulator's kernel.
	StubSimrt bool

	// Survey only reports.
	Survey bool

	// Jobs bounds parallel analysis; default GOMAXPROCS.
	Jobs int
}

// Override is a manual decision for one variable.
type Override struct {
	Shared bool   `json:"shared"`
	Reason string `json:"reason"`
}

// Stats says where the time went.
type Stats struct {
	Metadata, Analyse, Classify, Rewrite, Total time.Duration
	Packages                                    int // in the build
	Checked                                     int // type-checked from source in this run
	Imported                                    int // loaded from cached export data
	Written                                     int // files whose rewritten contents changed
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

func matchAny(patterns []string, p string) bool {
	for _, pat := range patterns {
		if base, ok := strings.CutSuffix(pat, "/..."); ok {
			if p == base || strings.HasPrefix(p, base+"/") {
				return true
			}
			continue
		}
		if ok, err := path.Match(pat, p); err == nil && ok {
			return true
		}
	}
	return false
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
