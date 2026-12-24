package globals

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
)

//go:embed *.go internal/simrtstub/simrt.go
var ownSources embed.FS

// afterAnalysis are the sources that only use the facts about a package.
var afterAnalysis = []string{"classify.go", "config.go", "doc.go", "edit.go", "libraries.go", "rewrite.go"}

// toolHash identifies this version of the analysis in cache keys.
func toolHash() (string, error) {
	var parts []string
	entries, err := ownSources.ReadDir(".")
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), "_test.go") || slices.Contains(afterAnalysis, e.Name()) {
			continue
		}
		data, err := ownSources.ReadFile(e.Name())
		if err != nil {
			return "", err
		}
		parts = append(parts, e.Name(), string(data))
	}
	return hashStrings(parts...), nil
}

// Rewrite makes the package-level variables of a program per-node. It returns
// the overlay for go build: original path -> replacement path.
func Rewrite(cfg Config) (overlay map[string]string, report Report, err error) {
	start := time.Now()
	if cfg.Simrt == "" {
		cfg.Simrt = "simrt"
	}
	if cfg.Vars == nil {
		cfg.Vars = LibraryVars()
	}
	if cfg.Exclude == nil {
		cfg.Exclude = []string{"primeradiant.com/evener/dst/..."}
	}
	cfg.GOOS = cmp.Or(cfg.GOOS, "linux")
	cfg.GOARCH = cmp.Or(cfg.GOARCH, "amd64")
	if cfg.ModDir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, report, err
		}
		cfg.ModDir = filepath.Join(cache, "dstglobals", "mod")
	}
	for _, d := range []*string{&cfg.Dir, &cfg.OutDir, &cfg.CacheDir, &cfg.ModDir} {
		if *d == "" {
			return nil, report, errors.New("Config needs Dir, OutDir and CacheDir")
		}
		if *d, err = filepath.Abs(*d); err != nil {
			return nil, report, err
		}
	}
	l := &loader{cfg: &cfg, replace: maps.Clone(cfg.Overlay), stats: &report.Stats}
	if l.toolHash, err = toolHash(); err != nil {
		return nil, report, err
	}
	if err := l.goEnv(); err != nil {
		return nil, report, err
	}
	if err := l.addSupport(); err != nil {
		return nil, report, err
	}
	if err := l.loadMetadata(); err != nil {
		return nil, report, err
	}
	if err := l.selectUnits(); err != nil {
		return nil, report, err
	}
	if err := l.analyse(); err != nil {
		return nil, report, err
	}

	t := time.Now()
	c, err := classify(l.units, cfg.Overrides)
	if err != nil {
		return nil, report, err
	}
	report.Stats.Classify = time.Since(t)

	if !cfg.Survey {
		t = time.Now()
		overlay, err = l.write(c, &report)
		if err != nil {
			return nil, report, err
		}
		report.Stats.Rewrite = time.Since(t)
	}
	l.report(c, &report)
	report.Stats.Packages = len(l.units)
	report.Stats.Total = time.Since(start)
	return overlay, report, nil
}

func (l *loader) goEnv() error {
	cmd := exec.CommandContext(context.Background(), "go", "env", "GOROOT", "GOVERSION", "GOMOD", "GOWORK")
	cmd.Dir = l.cfg.Dir
	cmd.Env = l.env()
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go env: %w", err)
	}
	f := strings.Split(string(out), "\n")
	if len(f) < 4 {
		return fmt.Errorf("go env: unexpected output %q", out)
	}
	l.goroot, l.goVer, l.workFile = f[0], f[1], f[2]
	if f[3] != "" && f[3] != "off" {
		l.workFile = f[3]
	}
	return nil
}

// addSupport adds the packages that rewritten code imports to the overlay, as
// parts of the standard library. They are in place before the program is
// loaded, so the simulator's own sources can import them too.
func (l *loader) addSupport() error {
	if l.replace == nil {
		l.replace = map[string]string{}
	}
	add := func(path string, data []byte) error {
		name := path[strings.LastIndex(path, "/")+1:] + ".go"
		to := filepath.Join(l.cfg.OutDir, "std", filepath.FromSlash(path), name)
		l.replace[filepath.Join(l.goroot, "src", filepath.FromSlash(path), name)] = to
		return writeFile(to, data)
	}
	if l.cfg.StubSimrt {
		data, err := ownSources.ReadFile("internal/simrtstub/simrt.go")
		if err != nil {
			return err
		}
		if err := add(l.cfg.Simrt, data); err != nil {
			return err
		}
	}
	return add(registryPath, registrySource(l.cfg.Simrt))
}

// selectUnits decides which packages get per-node variables and which are
// analysed at all: those, and every package that can refer to their variables.
func (l *loader) selectUnits() error {
	vars := map[string]map[string]string{}
	for _, v := range sortedKeys(l.cfg.Vars) {
		i := strings.LastIndex(v, ".")
		if i <= strings.LastIndex(v, "/") {
			return fmt.Errorf("variable %q: want import/path.Name", v)
		}
		if vars[v[:i]] == nil {
			vars[v[:i]] = map[string]string{}
		}
		vars[v[:i]][v[i+1:]] = l.cfg.Vars[v]
	}
	for _, u := range l.units {
		if len(u.files) == 0 || u.path == l.cfg.Simrt || u.path == registryPath {
			continue
		}
		u.rewrite = (u.inRepo || matchAny(l.cfg.Include, u.path)) && !matchAny(l.cfg.Exclude, u.path)
		if !u.rewrite && vars[u.path] != nil {
			u.rewrite, u.only = true, vars[u.path]
		}
		u.scan = u.rewrite
		for _, d := range u.deps {
			u.scan = u.scan || d.rewrite
		}
		if u.scan && !u.rewrite && u.mod != nil && !matchAny(l.cfg.Exclude, u.path) {
			// None of its variables are selected, but one whose initialiser
			// uses a per-node variable becomes per-node too.
			u.rewrite, u.only = true, map[string]string{}
		}
		// The facts about a package depend on which variables count as
		// tracked and which functions can be followed, here and below.
		parts := []string{fmt.Sprint(u.rewrite, u.scan)}
		for _, d := range u.deps {
			parts = append(parts, d.flags)
		}
		u.flags = hashStrings(parts...)
	}
	return nil
}

// write rewrites every package that declares or uses a per-node variable.
func (l *loader) write(c *classification, report *Report) (map[string]string, error) {
	overlay := map[string]string{}
	maps.Copy(overlay, l.replace)
	emit := func(original, name string, data []byte) error {
		to := filepath.Join(l.cfg.OutDir, name)
		if old, err := os.ReadFile(to); err != nil || !bytes.Equal(old, data) {
			if err := writeFile(to, data); err != nil {
				return err
			}
			report.Stats.Written++
		}
		overlay[original] = to
		return nil
	}

	// Every candidate package has a slot, used or not, so that a variable
	// becoming per-node in one package leaves the others' text alone.
	candidates := []*unit{}
	for _, u := range l.units {
		if u.rewrite {
			candidates = append(candidates, u)
		}
	}
	slices.SortFunc(candidates, func(a, b *unit) int { return cmp.Compare(a.path, b.path) })
	if len(candidates) > maxSlots {
		return nil, fmt.Errorf("%d packages to rewrite, at most %d are supported", len(candidates), maxSlots)
	}
	slots := map[*unit]int{}
	for i, u := range candidates {
		slots[u] = i
	}

	moved := map[*module]bool{}
	for _, u := range l.units {
		if u.facts == nil {
			continue
		}
		slot := -1
		pr := PackageReport{Path: u.path, Slot: -1}
		for i := range u.facts.Vars {
			if _, ok := c.perNode[u.path+"."+u.facts.Vars[i].Name]; ok {
				pr.PerNode++
			} else if u.only == nil {
				pr.Shared++
			}
		}
		runs := false
		for i := range u.facts.Inits {
			_, ok := c.blank[&u.facts.Inits[i]]
			runs = runs || ok
		}
		for _, f := range u.facts.InitFuncs {
			_, ok := c.inits[f.ID]
			runs = runs || ok
		}
		if u.rewrite && (pr.PerNode > 0 || runs) {
			slot = slots[u]
			pr.Slot = slot
		}
		files, gen, err := l.rewriteUnit(u, c, slot)
		if err != nil {
			return nil, fmt.Errorf("rewrite %s: %w", u.path, err)
		}
		pr.Files = len(files)
		if u.mod != nil && (len(files) > 0 || gen != nil) {
			moved[u.mod] = true
		}
		for i, data := range files {
			if err := emit(u.files[i], outName(u, u.files[i]), data); err != nil {
				return nil, err
			}
		}
		if gen != nil {
			if err := emit(filepath.Join(u.dir, generatedFile), outName(u, generatedFile), gen); err != nil {
				return nil, err
			}
		}
		if u.rewrite || pr.Files > 0 {
			report.Packages = append(report.Packages, pr)
		}
	}

	if err := l.moveModules(moved, overlay); err != nil {
		return nil, err
	}

	root := l.units[len(l.units)-1]
	if err := emit(filepath.Join(root.dir, rootFile), outName(root, rootFile), rootSource(root.name)); err != nil {
		return nil, err
	}
	slices.SortFunc(report.Packages, func(a, b PackageReport) int { return cmp.Compare(a.Path, b.Path) })
	return overlay, nil
}

// moveModules makes the build take the given modules from their own
// directories, where the overlay supplies all files that the build needs.
func (l *loader) moveModules(moved map[*module]bool, overlay map[string]string) error {
	if len(moved) == 0 {
		return nil
	}
	for _, u := range l.units {
		if !moved[u.mod] {
			continue
		}
		// The go command runs the assembler in the package's directory.
		if err := os.MkdirAll(u.dir, 0o755); err != nil {
			return err
		}
		for _, f := range slices.Concat(u.files, u.extra) {
			if _, ok := overlay[f]; !ok {
				overlay[f] = l.cached[f]
			}
		}
	}
	data, err := l.read(l.workFile)
	if err != nil {
		return err
	}
	mods := slices.SortedFunc(maps.Keys(moved), func(a, b *module) int { return cmp.Compare(a.path, b.path) })
	if filepath.Base(l.workFile) == "go.work" {
		f, err := modfile.ParseWork(l.workFile, data, nil)
		if err != nil {
			return err
		}
		for _, m := range mods {
			if err := f.AddReplace(m.path, m.version, m.dir, ""); err != nil {
				return err
			}
		}
		data = modfile.Format(f.Syntax)
	} else {
		f, err := modfile.Parse(l.workFile, data, nil)
		if err != nil {
			return err
		}
		for _, m := range mods {
			if err := f.AddReplace(m.path, m.version, m.dir, ""); err != nil {
				return err
			}
		}
		data = modfile.Format(f.Syntax)
	}
	for _, m := range mods {
		overlay[filepath.Join(m.dir, "go.mod")] = m.goMod
	}
	to := filepath.Join(l.cfg.OutDir, filepath.Base(l.workFile))
	overlay[l.workFile] = to
	return writeFile(to, data)
}

func (l *loader) report(c *classification, r *Report) {
	r.Warnings = []string{}
	funcs := map[string]*funcFact{}
	for _, u := range l.units {
		if u.facts != nil {
			for i := range u.facts.Funcs {
				funcs[u.facts.Funcs[i].ID] = &u.facts.Funcs[i]
			}
		}
	}
	rel := func(u *unit, file, line int) string {
		return fmt.Sprintf("%s:%d", filepath.Base(u.files[file]), line)
	}
	for _, u := range l.units {
		if u.facts == nil {
			continue
		}
		for _, s := range u.facts.StdUses {
			_, per := c.perNode[s.Name]
			r.StdUses = append(r.StdUses, StdUse{Name: s.Name, Category: watchedStd[s.Name], Package: u.path, Pos: s.Pos, In: s.In, PerNode: per})
		}
		if !u.rewrite {
			continue
		}
		for i := range u.facts.Vars {
			v := &u.facts.Vars[i]
			id := u.path + "." + v.Name
			d := VarDecision{Package: u.path, Name: v.Name, Pos: rel(u, v.File, v.Line), Type: v.Short}
			if why := c.pinned[id]; why != "" && (u.only == nil || u.only[v.Name] != "") {
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s stays shared because it is %s, but it should not be: %s", id, c.shared[id], why))
			}
			if why, ok := c.perNode[id]; ok {
				d.PerNode, d.Reason = true, why
			} else if u.only != nil {
				continue // not a candidate
			} else {
				d.Reason = c.shared[id]
			}
			r.Vars = append(r.Vars, d)
		}
		for _, f := range u.facts.InitFuncs {
			d := InitDecision{Package: u.path, Pos: rel(u, f.File, f.Line), What: "init function"}
			d.Reason, d.PerNode = c.inits[f.ID]
			if ff := funcs[f.ID]; ff != nil {
				d.External = externalEffects(ff.Refs, funcs)
			}
			if !d.PerNode {
				if u.only != nil {
					continue
				}
				d.Reason = "touches no per-node variable"
			}
			r.Inits = append(r.Inits, d)
		}
		for i := range u.facts.Inits {
			in := &u.facts.Inits[i]
			ext := externalEffects(in.Refs, funcs)
			if len(ext) == 0 {
				continue
			}
			d := InitDecision{Package: u.path, Pos: rel(u, in.File, in.Line), What: "initialiser of " + strings.Join(in.Vars, ", "), External: ext}
			for _, v := range in.Vars {
				if why, ok := c.perNode[u.path+"."+v]; ok {
					d.PerNode, d.Reason = true, why
				}
			}
			if why, ok := c.blank[in]; ok {
				d.PerNode, d.Reason = true, why
			}
			if !d.PerNode {
				if u.only != nil {
					continue
				}
				d.Reason = "touches no per-node variable"
			}
			r.Inits = append(r.Inits, d)
		}
	}
	slices.Sort(r.Warnings)
}

func outName(u *unit, file string) string {
	return filepath.Join(filepath.FromSlash(u.path), filepath.Base(file))
}
