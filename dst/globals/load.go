package globals

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// unit is one package of the build, with everything the later phases need.
type unit struct {
	path    string
	name    string
	dir     string
	goVer   string
	files   []string // absolute original paths, in the order the compiler sees them
	asm     []string
	imports map[string]*unit  // source import path -> package
	deps    []*unit           // direct imports, sorted by path
	inRepo  bool              // belongs to a module of this workspace
	mod     *module           // when it lies in the module cache
	extra   []string          // files besides files that its build needs, such as embedded ones
	rewrite bool              // its variables are candidates for per-node storage
	only    map[string]string // when not nil, the only candidates, with the reason
	scan    bool              // needs facts: rewritten, or imports a rewritten package
	fixed   string            // non-empty for immutable sources: replaces file contents in the key

	key     string
	flags   string // hash of the rewrite and scan flags of the unit and all its dependencies
	apiHash string
	facts   *pkgFacts
}

// module is a dependency in the module cache. The go command accepts no overlay
// for files there, so when one of its packages has to change, the build takes
// the whole module from another directory, dir: a replace directive points
// there, and the overlay fills it.
type module struct {
	path, version string
	dir           string
	goMod         string // the go.mod file in the module cache
}

// loader resolves package metadata and types, reusing cached results whose
// inputs did not change.
type loader struct {
	cfg      *Config
	units    []*unit // dependencies first
	byPath   map[string]*unit
	replace  map[string]string // input overlay
	cached   map[string]string // file under a module's dir -> file in the module cache
	mods     map[string]*module
	goroot   string
	goVer    string
	workFile string // go.work, or the go.mod of the main module without one
	toolHash string

	// typesMu serialises export-data imports, which mutate shared packages,
	// against type-checking, which only reads them. pkgsMu guards the map and
	// the counters in stats.
	typesMu sync.RWMutex
	pkgsMu  sync.Mutex
	pkgs    map[string]*types.Package

	stats *Stats
}

func hashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p)) + ":"))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:40]
}

// read returns the contents of an original path, through the input overlay.
func (l *loader) read(path string) ([]byte, error) {
	if to, ok := l.cached[path]; ok {
		return os.ReadFile(to)
	}
	if to, ok := l.replace[path]; ok {
		return os.ReadFile(to)
	}
	return os.ReadFile(path)
}

func (l *loader) loadMetadata() error {
	start := time.Now()
	flags := append([]string(nil), l.cfg.BuildFlags...)
	if len(l.cfg.Tags) > 0 {
		flags = append(flags, "-tags="+strings.Join(l.cfg.Tags, ","))
	}
	if len(l.replace) > 0 {
		name := filepath.Join(l.cfg.OutDir, "input-overlay.json")
		if err := writeOverlayJSON(name, l.replace); err != nil {
			return err
		}
		flags = append(flags, "-overlay="+name)
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports |
			packages.NeedDeps | packages.NeedModule | packages.NeedEmbedFiles,
		Dir:        l.cfg.Dir,
		Env:        l.env(),
		BuildFlags: flags,
	}
	roots, err := packages.Load(cfg, l.cfg.Root)
	if err != nil {
		return fmt.Errorf("load %s: %w", l.cfg.Root, err)
	}
	if len(roots) != 1 {
		return fmt.Errorf("load %s: matched %d packages, want 1", l.cfg.Root, len(roots))
	}
	l.byPath = map[string]*unit{}
	l.cached = map[string]string{}
	l.mods = map[string]*module{}
	var visit func(p *packages.Package) (*unit, error)
	visit = func(p *packages.Package) (*unit, error) {
		if u := l.byPath[p.PkgPath]; u != nil {
			return u, nil
		}
		for _, e := range p.Errors {
			return nil, fmt.Errorf("%s: %w", p.PkgPath, e)
		}
		u := &unit{path: p.PkgPath, name: p.Name, files: p.GoFiles, imports: map[string]*unit{}}
		l.byPath[p.PkgPath] = u
		if len(p.GoFiles) > 0 {
			u.dir = filepath.Dir(p.GoFiles[0])
		}
		for _, f := range p.OtherFiles {
			if strings.HasSuffix(f, ".s") {
				u.asm = append(u.asm, f)
			}
		}
		switch p.Module {
		case nil:
			u.goVer = ""
			u.fixed = l.fixedKey(u, "std "+l.goVer)
		default:
			u.goVer = p.Module.GoVersion
			u.inRepo = p.Module.Main
			version := p.Module.Version
			if r := p.Module.Replace; r != nil {
				version = r.Version // empty for a directory
			}
			if !p.Module.Main && version != "" {
				u.fixed = l.fixedKey(u, p.Module.Path+"@"+version)
				l.moveModule(u, p, version)
			}
		}
		paths := make([]string, 0, len(p.Imports))
		for ip := range p.Imports {
			paths = append(paths, ip)
		}
		slices.Sort(paths)
		seen := map[*unit]bool{}
		for _, ip := range paths {
			dep, err := visit(p.Imports[ip])
			if err != nil {
				return nil, err
			}
			u.imports[ip] = dep
			if !seen[dep] {
				seen[dep] = true
				u.deps = append(u.deps, dep)
			}
		}
		sort.Slice(u.deps, func(i, j int) bool { return u.deps[i].path < u.deps[j].path })
		l.units = append(l.units, u)
		return u, nil
	}
	if _, err := visit(roots[0]); err != nil {
		return err
	}
	l.stats.Metadata = time.Since(start)
	return nil
}

// moveModule gives a package from the module cache the paths that its files
// would have in a replaced module.
func (l *loader) moveModule(u *unit, p *packages.Package, version string) {
	m := l.mods[p.Module.Path]
	if m == nil {
		m = &module{path: p.Module.Path, version: p.Module.Version, goMod: p.Module.GoMod,
			dir: filepath.Join(l.cfg.ModDir, filepath.FromSlash(p.Module.Path)+"@"+version)}
		l.mods[p.Module.Path] = m
	}
	u.mod = m
	move := func(files []string) []string {
		out := make([]string, len(files))
		for i, f := range files {
			out[i] = filepath.Join(m.dir, strings.TrimPrefix(f, p.Module.Dir))
			l.cached[out[i]] = f
		}
		return out
	}
	u.files, u.asm = move(u.files), move(u.asm)
	u.extra = append(move(p.OtherFiles), move(p.EmbedFiles)...)
	if u.dir != "" {
		u.dir = filepath.Dir(u.files[0])
	}
}

// fixedKey returns a content stand-in for packages whose sources cannot change
// under a given version, or "" when the input overlay touches one of its files.
func (l *loader) fixedKey(u *unit, version string) string {
	if len(l.replace) > 0 {
		for _, f := range u.files {
			if _, ok := l.replace[f]; ok {
				return ""
			}
		}
	}
	return version + "\x00" + strings.Join(u.files, "\x00")
}

func (l *loader) env() []string {
	env := os.Environ()
	env = append(env, "CGO_ENABLED=0", "GOOS="+l.cfg.GOOS, "GOARCH="+l.cfg.GOARCH)
	return append(env, l.cfg.Env...)
}

type cachedUnit struct {
	API string
}

func (l *loader) cachePath(kind, key string) string {
	return filepath.Join(l.cfg.CacheDir, kind, key[:2], key)
}

func (l *loader) computeKey(u *unit, contents map[string][]byte) error {
	parts := []string{"unit", l.toolHash, l.goVer, l.cfg.GOOS, l.cfg.GOARCH, u.path, u.goVer, u.flags}
	if u.fixed != "" {
		parts = append(parts, u.fixed)
	} else {
		for _, f := range append(append([]string(nil), u.files...), u.asm...) {
			data, ok := contents[f]
			if !ok {
				var err error
				if data, err = l.read(f); err != nil {
					return err
				}
			}
			sum := sha256.Sum256(data)
			parts = append(parts, filepath.Base(f), string(sum[:]))
		}
	}
	for _, d := range u.deps {
		parts = append(parts, d.path, d.apiHash)
	}
	u.key = hashStrings(parts...)
	return nil
}

// analyse brings every unit's API hash, and the facts of every scanned unit, up
// to date. Units whose inputs are unchanged come from the cache.
func (l *loader) analyse() error {
	start := time.Now()
	l.pkgs = map[string]*types.Package{"unsafe": types.Unsafe}
	done := make(map[*unit]chan struct{}, len(l.units))
	for _, u := range l.units {
		done[u] = make(chan struct{})
	}
	jobs := l.cfg.Jobs
	if jobs <= 0 {
		jobs = runtime.GOMAXPROCS(0)
	}
	sem := make(chan struct{}, jobs)
	var g errgroup.Group
	var failed sync.Once
	abort := make(chan struct{})
	for _, u := range l.units {
		g.Go(func() (err error) {
			defer func() {
				if err != nil {
					failed.Do(func() { close(abort) })
				}
			}()
			for _, d := range u.deps {
				select {
				case <-done[d]:
				case <-abort:
					return nil
				}
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := l.analyseUnit(u); err != nil {
				return fmt.Errorf("%s: %w", u.path, err)
			}
			close(done[u])
			return nil
		})
	}
	err := g.Wait()
	l.stats.Analyse = time.Since(start)
	return err
}

func (l *loader) analyseUnit(u *unit) error {
	if u.path == "unsafe" {
		u.apiHash = "unsafe"
		return nil
	}
	contents := map[string][]byte{}
	if u.fixed == "" {
		for _, f := range u.files {
			data, err := l.read(f)
			if err != nil {
				return err
			}
			contents[f] = data
		}
	}
	if err := l.computeKey(u, contents); err != nil {
		return err
	}
	var rec cachedUnit
	if l.readCache("unit", u.key, &rec) {
		u.apiHash = rec.API
		if !u.scan {
			return nil
		}
		var pf pkgFacts
		if l.readCache("facts", u.key, &pf) {
			u.facts = &pf
			return nil
		}
	}
	return l.checkUnit(u, contents)
}

func (l *loader) checkUnit(u *unit, contents map[string][]byte) error {
	for _, d := range u.deps {
		if err := l.ensureTypes(d); err != nil {
			return err
		}
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, len(u.files))
	for i, name := range u.files {
		data, ok := contents[name]
		if !ok {
			var err error
			if data, err = l.read(name); err != nil {
				return err
			}
		}
		mode := parser.SkipObjectResolution
		if u.scan {
			mode |= parser.ParseComments
		}
		f, err := parser.ParseFile(fset, name, data, mode)
		if err != nil {
			return err
		}
		files[i] = f
	}
	var firstErr error
	conf := types.Config{
		IgnoreFuncBodies: !u.scan,
		FakeImportC:      true,
		Sizes:            types.SizesFor("gc", l.cfg.GOARCH),
		Importer:         importerFor{l, u},
		Error: func(err error) {
			if firstErr == nil {
				firstErr = err
			}
		},
	}
	if u.goVer != "" {
		conf.GoVersion = "go" + u.goVer
	}
	var info *types.Info
	if u.scan {
		info = &types.Info{
			Types:        map[ast.Expr]types.TypeAndValue{},
			Defs:         map[*ast.Ident]types.Object{},
			Uses:         map[*ast.Ident]types.Object{},
			Implicits:    map[ast.Node]types.Object{},
			Selections:   map[*ast.SelectorExpr]*types.Selection{},
			FileVersions: map[*ast.File]string{},
		}
	}
	l.typesMu.RLock()
	pkg, err := conf.Check(u.path, fset, files, info)
	if firstErr != nil {
		err = firstErr
	}
	var pf *pkgFacts
	if err == nil && u.scan {
		pf, err = extractFacts(l, u, pkg, fset, files, info)
	}
	var exp bytes.Buffer
	if err == nil {
		err = gcexportdata.Write(&exp, nil, pkg)
	}
	l.typesMu.RUnlock()
	if err != nil {
		return err
	}
	sum := sha256.Sum256(exp.Bytes())
	u.apiHash = hex.EncodeToString(sum[:])[:40]
	l.pkgsMu.Lock()
	l.pkgs[u.path] = pkg
	l.stats.Checked++
	l.pkgsMu.Unlock()
	if err := writeFile(l.cachePath("export", u.apiHash), exp.Bytes()); err != nil {
		return err
	}
	if pf != nil {
		u.facts = pf
		if err := l.writeCache("facts", u.key, pf); err != nil {
			return err
		}
	}
	return l.writeCache("unit", u.key, &cachedUnit{API: u.apiHash})
}

// ensureTypes makes the complete type information of a cached package
// available. Units are analysed dependencies first, so a package that was
// checked from source is already in the map when a dependant's export data,
// which refers to it by name, is read.
func (l *loader) ensureTypes(u *unit) error {
	if l.typesOf(u.path) != nil {
		return nil
	}
	l.typesMu.Lock()
	defer l.typesMu.Unlock()
	if l.typesOf(u.path) != nil {
		return nil
	}
	data, err := os.ReadFile(l.cachePath("export", u.apiHash))
	if err != nil {
		return fmt.Errorf("export data of %s: %w", u.path, err)
	}
	l.pkgsMu.Lock()
	defer l.pkgsMu.Unlock()
	l.stats.Imported++
	_, err = gcexportdata.Read(bytes.NewReader(data), token.NewFileSet(), l.pkgs, u.path)
	return err
}

// typesOf returns a package's types if they are loaded completely; reading
// another package's export data leaves partial packages behind.
func (l *loader) typesOf(path string) *types.Package {
	l.pkgsMu.Lock()
	defer l.pkgsMu.Unlock()
	if p := l.pkgs[path]; p != nil && p.Complete() {
		return p
	}
	return nil
}

type importerFor struct {
	l *loader
	u *unit
}

func (i importerFor) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	d := i.u.imports[path]
	if d == nil {
		return nil, fmt.Errorf("%s does not import %s", i.u.path, path)
	}
	p := i.l.typesOf(d.path)
	if p == nil {
		return nil, fmt.Errorf("no type information for %s", d.path)
	}
	return p, nil
}

func (l *loader) readCache(kind, key string, v any) bool {
	f, err := os.ReadFile(l.cachePath(kind, key))
	if err != nil {
		return false
	}
	return gob.NewDecoder(bytes.NewReader(f)).Decode(v) == nil
}

func (l *loader) writeCache(kind, key string, v any) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return err
	}
	return writeFile(l.cachePath(kind, key), buf.Bytes())
}

// writeFile creates or replaces a file, and its directory, so that a
// concurrent reader sees all of it or none. It leaves an identical file alone.
func writeFile(name string, data []byte) error {
	if old, err := os.ReadFile(name); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return fsatomic.WriteWithoutSync(name, data, 0o644)
}

type overlayJSON struct{ Replace map[string]string }

func writeOverlayJSON(name string, m map[string]string) error {
	data, err := json.MarshalIndent(overlayJSON{Replace: m}, "", "\t")
	if err != nil {
		return err
	}
	return writeFile(name, append(data, '\n'))
}
