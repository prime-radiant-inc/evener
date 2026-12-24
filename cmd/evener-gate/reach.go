package gate

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// lanesReading reports, for each lane of the catalog in order, whether the
// lane's result can depend on file. It decides what a lane's key covers
// (keys.go).
//
// A path that steers every lane, that a symbolic link leads to, or that no
// rule below places, is read by every lane. The rest are placed by what they
// are:
//
//   - A workspace package's Go source is read by the Go source lanes, and by
//     every lane that runs or builds a package depending on it.
//   - A path in a TypeScript tree is read by the TypeScript lanes.
//   - A path in a TypeScript tree or a read tree is read by every lane that
//     runs or builds a package whose source names it, or a directory in the
//     tree holding it, with that package's own dependents.
//   - A path that a //go:embed pattern takes in is part of its package's build,
//     whatever else it is.
//   - A path TypeScript source names, or one in a directory it names, is read
//     by the TypeScript lanes.
//
// A whole-tree lane, and a lane that runs a package whose tests read the
// whole repository, reads every file.
func (ws *workspace) lanesReading(file string) []bool {
	tree := treeOf(file)
	pkgDir, isPackageSource := ws.packageSource(file)
	if steersEveryLane(file) || ws.isLinked(file) || (strings.HasSuffix(file, ".go") && !isPackageSource) || (tree == "" && !isPackageSource) {
		return ws.lanesWhere("every", func(lane) bool { return true }, nil, nil)
	}
	typeScript := typeScriptTreeOf(file) != ""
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
	for p := file; tree != "" && atOrUnder(p, tree); p = path.Dir(p) {
		buildSeeds = append(buildSeeds, ws.builders.byPath[p]...)
		testSeeds = append(testSeeds, ws.testers.byPath[p]...)
	}
	for _, e := range ws.embeds {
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
	class := fmt.Sprint(isPackageSource, typeScript, buildSeeds, testSeeds)
	return ws.lanesWhere(class, func(l lane) bool {
		return l.wholeTree || (l.goSource && isPackageSource) || (l.typeScript && typeScript)
	}, buildSeeds, testSeeds)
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
			lanes[i] = lanes[i] || l.runsPackage != nil && l.runsPackage(dir, ws.moduleOf(dir))
		}
	}
	ws.lanesOf[class] = lanes
	return lanes
}

func steersEveryLane(file string) bool {
	if slices.Contains(everyLaneBaseNames, path.Base(file)) {
		return true
	}
	return slices.ContainsFunc(everyLanePaths, func(p string) bool { return atOrUnder(file, p) })
}

func typeScriptTreeOf(file string) string { return holding(typeScriptTrees, file) }

// treeOf is the TypeScript or read tree holding file, or "". A document at the
// repository root is a tree of its own.
func treeOf(file string) string {
	if path.Dir(file) == "." && path.Ext(file) == ".md" {
		return file
	}
	return cmp.Or(typeScriptTreeOf(file), holding(readTrees, file))
}

func holding(trees []string, file string) string {
	if i := slices.IndexFunc(trees, func(tree string) bool { return atOrUnder(file, tree) }); i >= 0 {
		return trees[i]
	}
	return ""
}
