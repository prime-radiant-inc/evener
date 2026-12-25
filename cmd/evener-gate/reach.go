package gate

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

// lanesReading reports, for each lane of the catalog in order, whether the
// lane's result can depend on what is, or is not, at file. The tree need not
// have the file: a lane that lists a directory, matches a pattern or builds a
// package looks for files that are not there too.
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
func (ws *workspace) lanesReading(file string) []bool {
	tree := treeOf(file)
	pkgDir, isPackageSource := ws.PackageSource(file)
	if steersEveryLane(file) || ws.isLinked(file) || ws.isCompiledIntoGo(file) || (strings.HasSuffix(file, ".go") && !isPackageSource) || (tree == "" && !isPackageSource) {
		return ws.lanesWhere("every", func(lane) bool { return true }, nil, nil)
	}
	typeScript := cilanes.TypeScriptTreeOf(file) != "" ||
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
	for p := file; tree != "" && cilanes.AtOrUnder(p, tree); p = path.Dir(p) {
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
	return ws.lanesWhere(class, func(l lane) bool {
		return l.wholeTree || (l.goSource && isSource) || (l.typeScript && typeScript)
	}, buildSeeds, testSeeds)
}

// compiledIntoGo are the kinds of file, besides Go source, that the go command
// compiles into the package they lie beside.
var compiledIntoGo = []string{
	".c", ".cc", ".cpp", ".cxx", ".f", ".F", ".for", ".f90", ".h", ".hh", ".hpp", ".hxx", ".m",
	".s", ".S", ".sx", ".swig", ".swigcxx", ".syso",
}

func (ws *workspace) isCompiledIntoGo(file string) bool {
	return ws.packages[path.Dir(file)] != nil && slices.Contains(compiledIntoGo, path.Ext(file))
}

// lanesWhere reports which lanes match, or run or build a package that a
// change to the seeds reaches. class names the answer, which is worked out once.
func (ws *workspace) lanesWhere(class string, matches func(lane) bool, buildSeeds, testSeeds []string) []bool {
	if lanes, ok := ws.lanesOf[class]; ok {
		return lanes
	}
	built, tested := ws.affected(buildSeeds, slices.Concat(testSeeds, slices.Collect(maps.Keys(ws.wholeTreeTesters))))
	lanes := make([]bool, len(catalog))
	for i, l := range catalog {
		lanes[i] = matches(l) || slices.ContainsFunc(l.builds, func(dir string) bool { return built[dir] })
		for dir := range tested {
			lanes[i] = lanes[i] || l.runsPackage != nil && l.runsPackage(dir, ws.ModuleOf(dir))
		}
	}
	ws.lanesOf[class] = lanes
	return lanes
}

func steersEveryLane(file string) bool {
	return cilanes.SteersEveryLane(file) || holding(gatePackages, file) != ""
}

// treeOf is the TypeScript or read tree holding file, or "". A document at the
// repository root is a tree of its own.
func treeOf(file string) string {
	if path.Dir(file) == "." && path.Ext(file) == ".md" {
		return file
	}
	return cmp.Or(cilanes.TypeScriptTreeOf(file), holding(readTrees, file))
}

func holding(trees []string, file string) string {
	if i := slices.IndexFunc(trees, func(tree string) bool { return cilanes.AtOrUnder(file, tree) }); i >= 0 {
		return trees[i]
	}
	return ""
}
