package reach

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

const (
	linkMode      = "120000"
	submoduleMode = "160000"
)

func leadsElsewhere(mode string) bool { return mode == linkMode || mode == submoduleMode }

// A Change is a path at which another tree differs from the workspace's, and
// the file's git mode in each: 000000 where there is none.
type Change struct{ Path, Here, There string }

// LanesReading reports, for each lane of the catalog in order, whether the
// lane's result can depend on what is, or is not, at the path. A link or a
// submodule is read by every lane in whichever tree it is.
func (ws *Workspace) LanesReading(c Change) []bool {
	if leadsElsewhere(c.Here) || leadsElsewhere(c.There) {
		return slices.Repeat([]bool{true}, len(ws.catalog))
	}
	lanes, ok := ws.placed[c.Path]
	if !ok {
		lanes = ws.place(c.Path)
		ws.placed[c.Path] = lanes
	}
	return lanes
}

// place works out LanesReading for a file. The tree need not have it: a lane
// that lists a directory, matches a pattern or builds a package looks for files
// that are not there too.
//
// So one tree's rules say whether a result on another tree holds for it. A
// lane that runs on this tree looks at the paths it reads and at nothing else.
// Where the other tree is the same at every one of them, the lane does there
// what it does here, whatever else the other tree holds.
//
// A path that steers every lane, that a symbolic link leads to, that the go
// command compiles though it is no Go source, or that no rule below places, is
// read by every lane. The rest are placed by what they are:
//
//   - A workspace package's Go source is read by the Go source lanes, and by
//     every lane that runs or builds a package depending on it.
//   - A path in a TypeScript tree is read by the TypeScript lanes.
//   - A path in a TypeScript tree or a read tree is read by every lane that
//     runs or builds a package whose source names it, or a directory in the
//     tree holding it, with that package's own dependents.
//   - A path that a //go:embed pattern takes in is part of its package's build,
//     whatever else it is, and read by the Go source lanes.
//   - A path TypeScript source names, or one in a directory it names, is read
//     by the TypeScript lanes. A Go file is named by the end of its path, and so
//     more files may be than are meant.
//
// A whole-tree lane, and a lane that runs a package whose tests read the
// whole repository, reads every file.
func (ws *Workspace) place(file string) []bool {
	tree := treeOf(file)
	pkgDir, isPackageSource := ws.packageSource(file)
	if SteersEveryLane(file) || ws.isLinked(file) || ws.isCompiledIntoGo(file) || (strings.HasSuffix(file, ".go") && !isPackageSource) || (tree == "" && !isPackageSource) {
		return ws.lanesWhere("every", func(Lane) bool { return true }, nil, nil)
	}
	typeScript := holding(typeScriptTrees, file) != "" ||
		slices.ContainsFunc(ws.goNamedByTypeScript, func(ending string) bool { return strings.HasSuffix("/"+file, ending) })
	for p := file; !typeScript && p != "."; p = path.Dir(p) {
		typeScript = ws.namedByTypeScript[p]
	}
	var buildSeeds, testSeeds []string
	switch {
	case !isPackageSource:
	case strings.HasSuffix(file, "_test.go"):
		testSeeds = append(testSeeds, pkgDir)
	default:
		buildSeeds = append(buildSeeds, pkgDir)
	}
	for p := file; tree != "" && AtOrUnder(p, tree); p = path.Dir(p) {
		buildSeeds = append(buildSeeds, ws.builders.byPath[p]...)
		testSeeds = append(testSeeds, ws.testers.byPath[p]...)
	}
	// A package whose pattern matches nothing does not load, so to a lane that
	// loads every package an embedded file is as good as source.
	isSource := isPackageSource
	for _, e := range ws.embeds {
		isSource = isSource || e.takesIn(file)
		switch {
		case !e.takesIn(file):
		case e.inTests:
			testSeeds = append(testSeeds, e.dir)
		default:
			buildSeeds = append(buildSeeds, e.dir)
		}
	}
	// Files with the same seeds have the same readers, and most of a
	// package's files do.
	class := fmt.Sprint(isSource, typeScript, buildSeeds, testSeeds)
	return ws.lanesWhere(class, func(l Lane) bool {
		return l.WholeTree || (l.GoSource && isSource) || (l.TypeScript && typeScript)
	}, buildSeeds, testSeeds)
}

// compiledIntoGo are the kinds of file, besides Go source, that the go command
// compiles into the package they lie beside.
var compiledIntoGo = []string{
	".c", ".cc", ".cpp", ".cxx", ".f", ".F", ".for", ".f90", ".h", ".hh", ".hpp", ".hxx", ".m",
	".s", ".S", ".sx", ".swig", ".swigcxx", ".syso",
}

func (ws *Workspace) isCompiledIntoGo(file string) bool {
	return ws.packages[path.Dir(file)] != nil && slices.Contains(compiledIntoGo, path.Ext(file))
}

// lanesWhere reports which lanes match, or run or build a package that a
// change to the seeds reaches. class names the answer, which is worked out once.
func (ws *Workspace) lanesWhere(class string, matches func(Lane) bool, buildSeeds, testSeeds []string) []bool {
	if lanes, ok := ws.lanesOf[class]; ok {
		return lanes
	}
	built, tested := ws.affected(buildSeeds, slices.Concat(testSeeds, slices.Collect(maps.Keys(ws.wholeTreeTesters))))
	lanes := make([]bool, len(ws.catalog))
	for i, l := range ws.catalog {
		lanes[i] = matches(l) || slices.ContainsFunc(l.Builds, func(dir string) bool { return built[dir] })
		for dir := range tested {
			lanes[i] = lanes[i] || l.RunsPackage != nil && l.RunsPackage(dir, ws.moduleOf(dir))
		}
	}
	ws.lanesOf[class] = lanes
	return lanes
}

// treeOf is the TypeScript or read tree holding file, or "". A document at the
// repository root is a tree of its own.
func treeOf(file string) string {
	if path.Dir(file) == "." && path.Ext(file) == ".md" {
		return file
	}
	return cmp.Or(holding(typeScriptTrees, file), holding(readTrees, file))
}

// holding is the first of the paths that is file or a directory holding it, or
// "".
func holding(paths []string, file string) string {
	if i := slices.IndexFunc(paths, func(p string) bool { return AtOrUnder(file, p) }); i >= 0 {
		return paths[i]
	}
	return ""
}

// AtOrUnder reports whether p is dir or inside it.
func AtOrUnder(p, dir string) bool {
	return dir == "." || p == dir || strings.HasPrefix(p, dir+"/")
}
