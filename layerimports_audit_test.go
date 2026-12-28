package evener_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// evenerModulePrefix is the import-path prefix shared by every package in the
// Evener workspace. Layer prefixes are relative to it.
const evenerModulePrefix = "primeradiant.com/evener/"

// layerPrefixes orders repo-relative import-path prefixes from lowest to
// highest. A leaf package, meaning none of its Imports, TestImports or
// XTestImports starts with evenerModulePrefix, belongs to layer 0 even when a
// prefix in a higher layer matches it. Every other package belongs to the
// highest layer whose prefix matches on a path boundary, and to the top layer
// when no prefix matches.
var layerPrefixes = [][]string{
	{"execsupport", "envvars", "identifier", "invariant", "buildinfo", "gittest", "auth", "fuzz", "llm/apilog", "llm/effort", "llm/registry", "internal/shorthash", "internal/bundled", "internal/testwait", "internal/testfs", "agent/internal/lineend", "agent/internal/frontmatter", "agent/internal/toolname", "agent/internal/cappedoutput", "agent/internal/tool/wirenames", "agent/internal/tool/repair"},
	{"llm"},
	{"appwire"},
	{"internal/acpinstall", "internal/acpprofile", "rendezvous", "internal/acpdiag", "internal/schedule", "internal/appitempaging", "internal/commitprovenance", "agent/sandbox", "agent/mcpauth", "agent/execenv", "agent/task", "agent/schema"},
	{"agent/events", "agent/transcript", "agent/diagnostic"},
	{"agent/internal/tool", "agent/argrepair"},
	{"internal/apptranscript", "agent/skill", "agent/mcpconfig", "agent/plugin", "internal/plugins"},
	{"internal/transcriptindex", "internal/appoverlay"},
	{"agent"},
}

// packageLayer returns the layer index of an Evener package import path; a
// package absent from nonLeaf is a leaf and belongs to layer 0.
func packageLayer(importPath string, nonLeaf map[string]bool) int {
	if !nonLeaf[importPath] {
		return 0
	}
	rel := strings.TrimPrefix(importPath, evenerModulePrefix)
	layer := len(layerPrefixes)
	longest := -1
	for i, prefixes := range layerPrefixes {
		for _, prefix := range prefixes {
			matches := rel == prefix || strings.HasPrefix(rel, prefix+"/")
			if matches && len(prefix) > longest {
				longest = len(prefix)
				layer = i
			}
		}
	}
	return layer
}

// layerImportEdge is a direct import from an Evener package to an Evener
// package in a higher layer.
type layerImportEdge struct {
	from string
	to   string
}

type listedPackage struct {
	ImportPath   string
	Imports      []string
	TestImports  []string
	XTestImports []string
}

// workspaceModuleDirs returns the absolute directory of every module named by
// a use directive in go.work.
func workspaceModuleDirs(t *testing.T, root string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "go.work"))
	if err != nil {
		t.Fatalf("read go.work: %v", err)
	}
	var dirs []string
	inUse := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := raw
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case inUse:
			if line == ")" {
				inUse = false
				continue
			}
			dirs = append(dirs, line)
		case strings.HasPrefix(line, "use ("):
			inUse = true
		case strings.HasPrefix(line, "use "):
			dirs = append(dirs, strings.TrimSpace(strings.TrimPrefix(line, "use ")))
		}
	}
	if len(dirs) == 0 {
		t.Fatal("go.work names no module directories")
	}
	for i, dir := range dirs {
		dirs[i] = filepath.Join(root, filepath.FromSlash(dir))
	}
	return dirs
}

// listModulePackages runs go list in dir for goos and returns every package
// it reports, including packages with errors.
func listModulePackages(t *testing.T, root, dir, goos string) []listedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "-e", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GOWORK="+filepath.Join(root, "go.work"),
		"GOFLAGS=",
		"GOPROXY=off",
		"GOOS="+goos,
		"CGO_ENABLED=0",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list in %s: %v\n%s", dir, err, stderr.String())
	}
	var pkgs []listedPackage
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				return pkgs
			}
			t.Fatalf("decode go list output for %s: %v", dir, err)
		}
		pkgs = append(pkgs, pkg)
	}
}

// scanUpwardLayerImports returns every upward Evener-to-Evener import in the
// workspace, split into production edges and test edges. Production edges
// come from Imports; test edges come from TestImports and XTestImports. The
// scan covers both platforms the repository ships on, so the result does not
// depend on the host.
func scanUpwardLayerImports(t *testing.T, root string) (production, testEdges []layerImportEdge) {
	t.Helper()
	var listings []listedPackage
	for _, goos := range []string{"linux", "darwin"} {
		for _, dir := range workspaceModuleDirs(t, root) {
			listings = append(listings, listModulePackages(t, root, dir, goos)...)
		}
	}
	nonLeaf := map[string]bool{}
	for _, pkg := range listings {
		if hasEvenerImport(pkg) {
			nonLeaf[pkg.ImportPath] = true
		}
	}
	productionSet := map[layerImportEdge]bool{}
	testSet := map[layerImportEdge]bool{}
	for _, pkg := range listings {
		if !strings.HasPrefix(pkg.ImportPath, evenerModulePrefix) {
			continue
		}
		fromLayer := packageLayer(pkg.ImportPath, nonLeaf)
		for _, imported := range pkg.Imports {
			recordIfUpward(productionSet, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.TestImports {
			recordIfUpward(testSet, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.XTestImports {
			recordIfUpward(testSet, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
	}
	return sortedLayerImportEdges(productionSet), sortedLayerImportEdges(testSet)
}

// hasEvenerImport reports whether any direct import of pkg, production or
// test, is an Evener package.
func hasEvenerImport(pkg listedPackage) bool {
	for _, imports := range [][]string{pkg.Imports, pkg.TestImports, pkg.XTestImports} {
		for _, imported := range imports {
			if strings.HasPrefix(imported, evenerModulePrefix) {
				return true
			}
		}
	}
	return false
}

func recordIfUpward(set map[layerImportEdge]bool, nonLeaf map[string]bool, from, to string, fromLayer int) {
	if !strings.HasPrefix(to, evenerModulePrefix) {
		return
	}
	if packageLayer(to, nonLeaf) > fromLayer {
		set[layerImportEdge{from: from, to: to}] = true
	}
}

func sortLayerImportEdges(edges []layerImportEdge) {
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].from != edges[j].from {
			return edges[i].from < edges[j].from
		}
		return edges[i].to < edges[j].to
	})
}

func sortedLayerImportEdges(set map[layerImportEdge]bool) []layerImportEdge {
	edges := make([]layerImportEdge, 0, len(set))
	for edge := range set {
		edges = append(edges, edge)
	}
	sortLayerImportEdges(edges)
	return edges
}

// TestLayerImportsMatchBaseline enforces that every import between Evener
// packages goes to the same or a lower layer, except for the edges recorded
// in layerImportBaseline. The baseline may only shrink.
func TestLayerImportsMatchBaseline(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	production, testEdges := scanUpwardLayerImports(t, root)
	checkLayerImportsAgainstBaseline(t, "production", production, layerImportBaseline.production)
	checkLayerImportsAgainstBaseline(t, "test", testEdges, layerImportBaseline.test)
}

func checkLayerImportsAgainstBaseline(t *testing.T, kind string, actual, baseline []layerImportEdge) {
	t.Helper()
	baselineSet := make(map[layerImportEdge]bool, len(baseline))
	for _, edge := range baseline {
		if baselineSet[edge] {
			t.Errorf("%s baseline repeats edge %s -> %s", kind, edge.from, edge.to)
		}
		baselineSet[edge] = true
	}
	actualSet := make(map[layerImportEdge]bool, len(actual))
	for _, edge := range actual {
		actualSet[edge] = true
	}
	var added, removed []layerImportEdge
	for _, edge := range actual {
		if !baselineSet[edge] {
			added = append(added, edge)
		}
	}
	for _, edge := range baseline {
		if !actualSet[edge] {
			removed = append(removed, edge)
		}
	}
	sortLayerImportEdges(added)
	sortLayerImportEdges(removed)
	if len(added) > 0 {
		t.Errorf("%s upward imports not in baseline:\n%s", kind, formatEdgeTable(added))
	}
	if len(removed) > 0 {
		t.Errorf("%s baseline edges no longer present; remove them from the baseline:\n%s", kind, formatEdgeTable(removed))
	}
}

func formatEdgeTable(edges []layerImportEdge) string {
	var b strings.Builder
	for _, edge := range edges {
		fmt.Fprintf(&b, "\t{%q, %q},\n", edge.from, edge.to)
	}
	return b.String()
}
