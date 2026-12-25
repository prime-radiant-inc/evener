package reach

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"iter"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
)

// Workspace is the Go side of the repository: the go.work modules and, for
// each package, the packages and paths it depends on.
type Workspace struct {
	// used are the go.work module directories, "." for the root, longest
	// first so the first prefix match is the innermost module.
	used []string
	// foreign hold a go.mod that go.work does not use: fixtures, or tools
	// outside the workspace.
	foreign  map[string]bool
	packages map[string]*goPackage
	// wholeTreeTesters are packages whose tests read the whole repository:
	// they list its tracked files, or walk from its root. No name says which
	// files they read, so every change reaches them.
	wholeTreeTesters map[string]bool
	// goNamedByTypeScript are the ends of the paths of the Go files that
	// TypeScript-tree code names, such as tests that read Go source to pin its
	// constants.
	goNamedByTypeScript []string
	// namedByTypeScript are the files and directories of read trees, and the
	// directories a glob for those or for Go files searches, that
	// TypeScript-tree code names.
	namedByTypeScript map[string]bool
	// linked are the paths the tree's symbolic links lead to, and its links
	// and submodules themselves. A link gives its target a second path the
	// other rules do not know, and a submodule's files are not in the tree.
	linked map[string]bool

	// embeds are the //go:embed patterns of every package.
	embeds []embedPattern
	// builders index the packages by what their build names, and testers by
	// what only their tests name.
	builders, testers dependents
	catalog           []Lane
	// placed holds the answers LanesReading has worked out by path, and
	// lanesOf those lanesWhere has.
	placed, lanesOf map[string][]bool
}

// goFileLiteral matches a quoted string naming a Go file, optionally as a
// Vite ?raw import.
var goFileLiteral = regexp.MustCompile("[\"'`]([^\"'`\\s]+\\.go)(?:\\?raw)?[\"'`]")

// typeScriptSourceExts are the file extensions of TypeScript-tree source.
var typeScriptSourceExts = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"}

// readTreeLiteral matches a quoted string that holds the path of a read tree
// or ends in a document, whatever comes before that path: TypeScript builds
// such paths from template strings and climbs of any depth.
var readTreeLiteral = regexp.MustCompile("[\"'`](?:[^\"'`\\s]*?/)??((?:" + strings.Join(readTrees, "|") + ")/[^\"'`\\s?]*|[^\"'`\\s/]+\\.md)(?:\\?[a-z]+)?[\"'`]")

// readTreeJoin matches a call that joins a read tree's bare name into a path.
// Alone, a name such as "docs" is a common word.
var readTreeJoin = regexp.MustCompile("(?:join|resolve|URL)\\((?:[^()]|\\([^()]*\\))*?[\"'`](" + strings.Join(readTrees, "|") + ")[\"'`]")

// readsFiles matches TypeScript source that can read a file it does not
// import, and globsFiles source that can read those a pattern matches.
var (
	readsFiles = regexp.MustCompile("[\"'`](?:node:)?(?:fs|child_process|glob)(?:/promises)?[\"'`]|import\\.meta\\.glob")
	globsFiles = regexp.MustCompile(`\bglob|ls-files`)
)

// goEnding is how the path of a Go file ends that source names. The rest may
// be in other strings that are joined to this one, or be put into a template,
// so a bare "x.go" names every file of that name.
func goEnding(name string) string {
	ending := name[strings.LastIndex(name, "}")+1:]
	if ending == name || strings.HasPrefix(ending, "/") {
		return path.Clean("/" + ending)
	}
	return ending
}

// findAll returns what the pattern captures in the texts that hold one of the
// parts. Looking for a plain string first spares the pattern most of the source,
// and with it most of the time the source takes. A quoted path holds no line
// break, so a file's lines are texts of their own.
func findAll(pattern *regexp.Regexp, texts iter.Seq[[]byte], parts ...string) (found []string) {
	for text := range texts {
		if slices.ContainsFunc(parts, func(part string) bool { return bytes.Contains(text, []byte(part)) }) {
			for _, m := range pattern.FindAllSubmatch(text, -1) {
				found = append(found, string(m[1]))
			}
		}
	}
	return found
}

// readTypeScript finds the Go files and the read-tree paths TypeScript-tree
// source names. A path that breaks off at the read tree itself ("docs/" or
// `docs/${name}`) names all of it in source that reads files, one that breaks
// off in a file's name (`docs/on-${name}.md`) names its directory, and a glob
// names the directory it searches in source that globs them.
func readTypeScript(data []byte) (sourceFacts, error) {
	var facts sourceFacts
	goFiles := findAll(goFileLiteral, bytes.Lines(data), ".go")
	inTrees := findAll(readTreeLiteral, bytes.Lines(data), append([]string{".md"}, readTrees...)...)
	var quoted []string
	for _, tree := range readTrees {
		quoted = append(quoted, tree+`"`, tree+"'", tree+"`")
	}
	names := findAll(readTreeJoin, slices.Values([][]byte{data}), quoted...)
	if len(goFiles)+len(names)+len(inTrees) == 0 {
		return facts, nil
	}
	for _, named := range goFiles {
		if strings.Contains(named, "*") {
			names = append(names, named)
		} else {
			facts.GoEndings = append(facts.GoEndings, goEnding(named))
		}
	}
	reads := readsFiles.Match(data)
	for _, named := range inTrees {
		named, _, inTemplate := strings.Cut(named, "${")
		if inTemplate && !strings.HasSuffix(named, "/") {
			named = path.Dir(named)
		}
		if reads || !slices.Contains(readTrees, path.Clean(named)) {
			names = append(names, named)
		}
	}
	if reads && globsFiles.Match(data) {
		for i, name := range names {
			names[i] = globDir(name)
		}
	}
	facts.Names = names
	return facts, nil
}

// readNamedByTypeScript records what a TypeScript tree's source names,
// resolved from the naming file's directory, from its tree (where the tree's
// tests run), and from the repository root.
func (ws *Workspace) readNamedByTypeScript(t *Tree) error {
	var sources []string
	for _, file := range t.paths {
		if holding(typeScriptTrees, file) != "" && slices.Contains(typeScriptSourceExts, path.Ext(file)) {
			sources = append(sources, file)
		}
	}
	facts, err := t.facts(readTypeScript, sources)
	if err != nil {
		return err
	}
	for _, file := range sources {
		ws.goNamedByTypeScript = append(ws.goNamedByTypeScript, facts[file].GoEndings...)
		for _, name := range facts[file].Names {
			for _, base := range []string{path.Dir(file), holding(typeScriptTrees, file), "."} {
				if named := path.Join(base, name); !strings.HasPrefix(named, "../") {
					ws.namedByTypeScript[named] = true
				}
			}
		}
	}
	slices.Sort(ws.goNamedByTypeScript)
	ws.goNamedByTypeScript = slices.Compact(ws.goNamedByTypeScript)
	return nil
}

// goPackage is one package directory's dependencies, split as go test
// splits them: what the package builds from, which its importers build from
// too, and what only its own tests add.
type goPackage struct {
	dir         string
	build, test dependencies
}

// embedPattern is a //go:embed pattern in the package in dir, or in its tests alone.
type embedPattern struct {
	dir, pattern string
	inTests      bool
}

// takesIn reports whether the pattern matches file or a directory holding it,
// which is how go build picks what it embeds, Go source included.
func (e embedPattern) takesIn(file string) bool {
	for p := file; p != e.dir && AtOrUnder(p, e.dir); p = path.Dir(p) {
		if matched, err := path.Match(path.Join(e.dir, e.pattern), p); matched && err == nil {
			return true
		}
	}
	return false
}

// dependencies are the package directories a set of Go files imports and
// every path they name: a test that builds ./cmd/evener depends on that
// command as surely as an import would, and one that reads a frontend file
// by path depends on that file.
type dependencies struct {
	paths map[string]bool
	// trees are directories named with a trailing /..., which cover every
	// package below them.
	trees map[string]bool
}

// dependents are package directories by a path, or by a /... tree, that they
// depend on.
type dependents struct{ byPath, byTree map[string][]string }

func (d *dependents) add(dir string, on dependencies) {
	for p := range on.paths {
		d.byPath[p] = append(d.byPath[p], dir)
	}
	for tree := range on.trees {
		d.byTree[tree] = append(d.byTree[tree], dir)
	}
}

// ofPackage are the packages that import the package in dir, or name it or a
// /... tree holding it.
func (d dependents) ofPackage(dir string) []string {
	found := slices.Clone(d.byPath[dir])
	for p := dir; ; p = path.Dir(p) {
		found = append(found, d.byTree[p]...)
		if p == "." {
			return found
		}
	}
}

// Load reads go.work, the go.mod of each module it uses, and every
// Go file in the tree that is a workspace package's own source. catalog lists
// the lanes to answer for.
func Load(t *Tree, catalog []Lane) (*Workspace, error) {
	workData, err := t.ReadFile("go.work")
	if err != nil {
		return nil, err
	}
	work, err := modfile.ParseWork("go.work", workData, nil)
	if err != nil {
		return nil, err
	}
	ws := &Workspace{
		foreign:           map[string]bool{},
		packages:          map[string]*goPackage{},
		wholeTreeTesters:  map[string]bool{},
		namedByTypeScript: map[string]bool{},
		linked:            map[string]bool{},
		builders:          dependents{map[string][]string{}, map[string][]string{}},
		testers:           dependents{map[string][]string{}, map[string][]string{}},
		catalog:           catalog,
		placed:            map[string][]bool{},
		lanesOf:           map[string][]bool{},
	}
	if err := ws.readLinks(t); err != nil {
		return nil, err
	}
	if err := ws.readNamedByTypeScript(t); err != nil {
		return nil, err
	}
	modulePaths := map[string]string{}
	for _, use := range work.Use {
		dir := path.Clean(use.Path)
		data, err := t.ReadFile(path.Join(dir, "go.mod"))
		if err != nil {
			return nil, err
		}
		modulePaths[dir] = modfile.ModulePath(data)
		ws.used = append(ws.used, dir)
	}
	slices.SortFunc(ws.used, func(a, b string) int { return len(b) - len(a) })
	for _, file := range t.paths {
		if path.Base(file) == "go.mod" {
			if dir := path.Dir(file); !slices.Contains(ws.used, dir) {
				ws.foreign[dir] = true
			}
		}
	}

	var files []string
	for _, file := range t.paths {
		dir, ok := ws.packageSource(file)
		if !ok {
			continue
		}
		files = append(files, file)
		if ws.packages[dir] == nil {
			ws.packages[dir] = &goPackage{dir: dir}
		}
	}
	factsOf, err := t.facts(readGo, files)
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		facts := factsOf[file]
		pkg := ws.packages[path.Dir(file)]
		deps := &pkg.build
		if strings.HasSuffix(file, "_test.go") {
			deps = &pkg.test
			if readsWholeTree(pkg.dir, facts) {
				ws.wholeTreeTesters[pkg.dir] = true
			}
		}
		deps.add(facts, pkg.dir, ws.moduleOf(pkg.dir), modulePaths)
		for _, pattern := range facts.Embeds {
			ws.embeds = append(ws.embeds, embedPattern{pkg.dir, pattern, strings.HasSuffix(file, "_test.go")})
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(ws.packages)) {
		ws.builders.add(dir, ws.packages[dir].build)
		ws.testers.add(dir, ws.packages[dir].test)
	}
	return ws, nil
}

// moduleOf is the innermost workspace module holding dir, or "" when no
// workspace module does.
func (ws *Workspace) moduleOf(dir string) string {
	for _, m := range ws.used {
		if AtOrUnder(dir, m) {
			return m
		}
	}
	return ""
}

// packageSource reports the package directory of a Go file that is a
// workspace package's own source, as the go command sees it: inside a
// workspace module, with no go.mod of another module, testdata directory,
// or directory the go command ignores (a leading "_" or ".") between the
// module and the file. Other Go files are data or fixtures.
func (ws *Workspace) packageSource(file string) (string, bool) {
	if !strings.HasSuffix(file, ".go") {
		return "", false
	}
	dir := path.Dir(file)
	moduleDir := ws.moduleOf(dir)
	if moduleDir == "" {
		return "", false
	}
	for d := dir; d != moduleDir; d = path.Dir(d) {
		base := path.Base(d)
		if ws.foreign[d] || base == "testdata" || strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
			return "", false
		}
	}
	return dir, true
}

func (ws *Workspace) readLinks(t *Tree) error {
	for _, file := range t.paths {
		mode := t.files[file].mode
		if !leadsElsewhere(mode) {
			continue
		}
		ws.linked[file] = true
		if mode == linkMode {
			target, err := t.ReadFile(file)
			if err != nil {
				return err
			}
			ws.linked[path.Join(path.Dir(file), string(target))] = true
		}
	}
	return nil
}

// isLinked reports whether a link leads to file or to a directory holding
// it.
func (ws *Workspace) isLinked(file string) bool {
	for p := file; ; p = path.Dir(p) {
		if ws.linked[p] {
			return true
		}
		if p == "." {
			return false
		}
	}
}

// importDir is the directory of an import path in one of the workspace's
// modules, whose paths modulePaths holds by directory. The package need not
// exist: what imports it depends on its being there.
func importDir(imported string, modulePaths map[string]string) (string, bool) {
	dir, longest := "", ""
	for moduleDir, modulePath := range modulePaths {
		if len(modulePath) > len(longest) && AtOrUnder(imported, modulePath) {
			dir, longest = path.Join(moduleDir, strings.TrimPrefix(imported, modulePath)), modulePath
		}
	}
	return dir, longest != ""
}

// add resolves what one file of the package in dir imports and names.
func (d *dependencies) add(facts sourceFacts, dir, moduleDir string, modulePaths map[string]string) {
	if d.paths == nil {
		d.paths, d.trees = map[string]bool{}, map[string]bool{}
	}
	for _, imp := range facts.Imports {
		if imported, ok := importDir(imp, modulePaths); ok {
			d.paths[imported] = true
		}
	}
	for _, name := range facts.Names {
		if named, ok := importDir(name, modulePaths); ok {
			if tree, ok := strings.CutSuffix(named, "/..."); ok {
				d.trees[tree] = true
			} else {
				d.paths[named] = true
			}
			continue
		}
		name = globDir(name)
		for _, candidate := range pathCandidates(name, dir, moduleDir) {
			if tree, ok := strings.CutSuffix(candidate, "/..."); ok {
				d.trees[tree] = true
				continue
			}
			// A read tree's bare name is a common word, and means the
			// directory only in a file that can get to the root it is in.
			if candidate == path.Clean(strings.TrimPrefix(name, "/")) && slices.Contains(readTrees, candidate) && !namesRoot(dir, facts) {
				continue
			}
			d.paths[candidate] = true
			// A named Go file stands for its package, except at the
			// repository root, where "main.go" resolves from any
			// package's literal and names the root package by accident.
			if parent := path.Dir(candidate); strings.HasSuffix(candidate, ".go") && parent != "." {
				d.paths[parent] = true
			}
		}
	}
}

// readGo collects a Go file's imports and the paths it names: each
// string literal, the literal arguments of a Join call joined into one path
// (filepath.Join(root, "cmd", "evener-hub", "frontend") names the frontend,
// while its "frontend" alone names nothing), and its //go:embed patterns.
func readGo(data []byte) (sourceFacts, error) {
	var facts sourceFacts
	f, err := parser.ParseFile(token.NewFileSet(), "", data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return facts, err
	}
	name := func(s string) {
		facts.ListsFiles = facts.ListsFiles || s == "ls-files"
		facts.AsksTopLevel = facts.AsksTopLevel || strings.Contains(s, "--show-toplevel")
		if couldNamePath(s) {
			facts.Names = append(facts.Names, s)
		}
	}
	for _, spec := range f.Imports {
		if imp, err := strconv.Unquote(spec.Path.Value); err == nil {
			facts.Imports = append(facts.Imports, imp)
		}
	}
	joined := map[*ast.BasicLit]bool{}
	// No lane runs a benchmark, so what one walks is read by none.
	var benchmarkEnd token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.FuncDecl:
			if strings.HasPrefix(n.Name.Name, "Benchmark") {
				benchmarkEnd = n.End()
			}
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Join":
					for _, run := range joinedLiteralRuns(n.Args, joined) {
						name(run)
					}
				case "Walk", "WalkDir":
					facts.Walks = facts.Walks || n.Pos() >= benchmarkEnd
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && !joined[n] {
				if s, err := strconv.Unquote(n.Value); err == nil {
					name(s)
				}
			}
		}
		return true
	})
	for _, group := range f.Comments {
		for _, comment := range group.List {
			directive, ok := ast.ParseDirective(comment.Slash, comment.Text)
			if !ok || directive.Tool != "go" || directive.Name != "embed" {
				continue
			}
			patterns, err := directive.ParseArgs()
			if err != nil {
				return facts, err
			}
			for _, pattern := range patterns {
				facts.Embeds = append(facts.Embeds, strings.TrimPrefix(pattern.Arg, "all:"))
			}
		}
	}
	slices.Sort(facts.Names)
	facts.Names = slices.Compact(facts.Names)
	return facts, nil
}

// joinedLiteralRuns joins each run of consecutive string literal arguments
// with "/", marking the literals it consumed.
func joinedLiteralRuns(args []ast.Expr, joined map[*ast.BasicLit]bool) []string {
	var runs []string
	var run []string
	flush := func() {
		if len(run) > 0 {
			runs = append(runs, strings.Join(run, "/"))
		}
		run = nil
	}
	for _, arg := range args {
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			flush()
			continue
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			flush()
			continue
		}
		joined[lit] = true
		run = append(run, s)
	}
	flush()
	return runs
}

// globDir is the directory a glob pattern searches, or name itself when it is
// not a pattern in a named directory.
func globDir(name string) string {
	if i := strings.IndexAny(name, "*?["); i >= 0 {
		if slash := strings.LastIndex(name[:i], "/"); slash > 0 {
			return name[:slash]
		}
	}
	return name
}

// readsWholeTree reports whether a test file may read the whole repository:
// it names the repository root and lists or walks a directory. Naming the
// root alone says only where the paths the test names start, and those names
// already show what it reads; a listing or walk in a file that never names
// the root reads a temporary tree, not this repository. Production code that
// lists files lists the user's repository, so only tests count.
//
// The rule is per file and does not follow what a walk starts from, so a file
// that names the root and walks some other directory counts too, which runs
// more lanes rather than fewer. A test that names the root in one file and
// walks it from a helper in another is not seen.
func readsWholeTree(dir string, facts sourceFacts) bool {
	return (facts.Walks || facts.ListsFiles) && namesRoot(dir, facts)
}

// namesRoot reports whether a file can name the repository root: it is in
// the root package, where go test runs at the root; it names a chain of ".."
// that climbs from its package directory to the root; or it asks git for the
// top level of the checkout.
func namesRoot(dir string, facts sourceFacts) bool {
	if dir == "." || facts.AsksTopLevel {
		return true
	}
	return slices.ContainsFunc(facts.Names, func(s string) bool {
		if strings.Trim(strings.ReplaceAll(s, "..", ""), "/") != "" {
			return false
		}
		return path.Join(dir, s) == "."
	})
}

// couldNamePath reports whether a string could name a repository path.
func couldNamePath(s string) bool {
	return strings.TrimPrefix(s, "/") != "" && !strings.ContainsAny(s, " \t\n\x00")
}

// pathCandidates are the repository paths a string could name when a
// package in pkgDir uses it: relative to the repository root, where root
// package tests and repository-root helpers run; to the module root; and to
// the package directory, where go test runs. A leading "/" is dropped, since
// root+"/frontend" is the common spelling. The repository root itself names
// every path, and "." or ".." in a package's source is almost always
// something else, so a candidate that resolves to the root is dropped.
func pathCandidates(s, pkgDir, moduleDir string) []string {
	s = strings.TrimPrefix(s, "/")
	var out []string
	for _, base := range []string{".", moduleDir, pkgDir} {
		candidate := path.Join(base, s)
		if candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") || slices.Contains(out, candidate) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// affected returns the packages whose build a change reaches, and those
// whose tests it reaches. buildSeeds are packages whose build changed; a
// changed build reaches every package that depends on it, through imports and
// named paths. testSeeds are packages whose tests alone changed. A package's
// tests are reached when its build is, when they change, or when they depend
// on a reached package's build.
func (ws *Workspace) affected(buildSeeds, testSeeds []string) (built, tested map[string]bool) {
	built = map[string]bool{}
	for queue := slices.Clone(buildSeeds); len(queue) > 0; queue = queue[1:] {
		if dir := queue[0]; !built[dir] {
			built[dir] = true
			queue = append(queue, ws.builders.ofPackage(dir)...)
		}
	}
	tested = maps.Clone(built)
	for _, dir := range testSeeds {
		tested[dir] = true
	}
	for dir := range built {
		for _, tester := range ws.testers.ofPackage(dir) {
			tested[tester] = true
		}
	}
	return built, tested
}
