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
// XTestImports names another Evener package (its own path is ignored), belongs
// to layer 0 even when a prefix in a higher layer matches it. Every other
// package takes the layer of its longest matching prefix on a path boundary;
// an unmatched package takes the top layer, and a package no scan lists also
// takes the top layer.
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

// layerImportBaseline lists every upward layer import in test code that the
// repository has. Production upward imports are forbidden and have no
// baseline. The test fails when an upward test edge is missing from this
// table, so the table shrinks with the code, and when an upward test edge
// appears that the table does not list.
var layerImportBaseline = []layerImportEdge{
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appprojector"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appserver"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/credentials"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/loopbackguard"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/server"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent/provider"},
	{"primeradiant.com/evener/agent/internal/tool", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/mcpauth", "primeradiant.com/evener/internal/launchconfig"},
	{"primeradiant.com/evener/agent/mcpconfig", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/plugin", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/schema", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/skill", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/internal/acpinstall", "primeradiant.com/evener/internal/acpclient"},
	{"primeradiant.com/evener/internal/apptranscript", "primeradiant.com/evener/internal/transcriptindex"},
	{"primeradiant.com/evener/llm/registry", "primeradiant.com/evener/llm/internal/transporttest"},
}

// packageLayer returns the layer index of an Evener package import path. A
// listed leaf package belongs to layer 0. A package no scan lists takes the
// top layer, as does a non-leaf package whose path matches no prefix.
func packageLayer(importPath string, listed, nonLeaf map[string]bool) int {
	if !listed[importPath] {
		return len(layerPrefixes)
	}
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
	Error        *listedPackageError
}

// listedPackageError is the package-level load error go list reports when it
// cannot read or parse a package's own source.
type listedPackageError struct {
	Err string
}

// layerImportListing is one go list pass over the workspace: a shipped platform
// with optional build tags.
type layerImportListing struct {
	goos   string
	goarch string
	tags   string
}

// layerImportListings covers both shipped platforms with and without the
// repository's tagged trees. The architecture pairs are the ones
// .goreleaser.yml builds.
var layerImportListings = []layerImportListing{
	{goos: "linux", goarch: "amd64"},
	{goos: "darwin", goarch: "arm64"},
	{goos: "linux", goarch: "amd64", tags: "evenerfuzz,eval"},
	{goos: "darwin", goarch: "arm64", tags: "evenerfuzz,eval"},
}

// callerGoEnv returns the named Go environment value under the caller's
// environment, without the listing overrides.
func callerGoEnv(t *testing.T, root, name string) string {
	t.Helper()
	cmd := exec.Command("go", "env", name)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go env %s: %v\n%s", name, err, stderr.String())
	}
	value := strings.TrimSpace(string(output))
	if value == "" {
		t.Fatalf("go env %s returned no value", name)
	}
	return value
}

// listWorkspacePackages runs go list for listing from the workspace root and
// returns every package it reports.
func listWorkspacePackages(t *testing.T, root string, listing layerImportListing, gomodcache, gocache string) []listedPackage {
	t.Helper()
	args := []string{"list", "-e", "-json=ImportPath,Imports,TestImports,XTestImports,Error"}
	if listing.tags != "" {
		args = append(args, "-tags="+listing.tags)
	}
	args = append(args, "work")
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GOWORK="+filepath.Join(root, "go.work"),
		"GOENV=off",
		"GOMODCACHE="+gomodcache,
		"GOCACHE="+gocache,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOFLAGS=",
		"GOPRIVATE=",
		"GONOPROXY=",
		"GONOSUMDB=",
		"GOOS="+listing.goos,
		"GOARCH="+listing.goarch,
		"CGO_ENABLED=0",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list work (GOOS=%s GOARCH=%s tags=%q): %v\n%s", listing.goos, listing.goarch, listing.tags, err, stderr.String())
	}
	var pkgs []listedPackage
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				return pkgs
			}
			t.Fatalf("decode go list output: %v", err)
		}
		pkgs = append(pkgs, pkg)
	}
}

// scanUpwardLayerImports returns every upward Evener-to-Evener import in the
// workspace, split into production edges and test edges. Production edges
// come from Imports; test edges come from TestImports and XTestImports. The
// scan covers both shipped platforms and both build tags, so the result does
// not depend on the host or on the caller's Go environment. The listings reuse
// the caller's module and build caches and ignore the caller's flags. A
// missing external dependency appears in DepsErrors while the package's own
// imports remain complete, so the audit records those imports and continues.
// A package Error means the workspace source itself could not be read or
// parsed, so the audit fails naming the package.
func scanUpwardLayerImports(t *testing.T, root string) (production, testEdges []layerImportEdge) {
	t.Helper()
	gomodcache := callerGoEnv(t, root, "GOMODCACHE")
	gocache := callerGoEnv(t, root, "GOCACHE")
	var listings []listedPackage
	listed := map[string]bool{}
	nonLeaf := map[string]bool{}
	for _, listing := range layerImportListings {
		for _, pkg := range listWorkspacePackages(t, root, listing, gomodcache, gocache) {
			if !strings.HasPrefix(pkg.ImportPath, evenerModulePrefix) {
				continue
			}
			if pkg.Error != nil {
				t.Fatalf("go list reported an error in %s (GOOS=%s GOARCH=%s tags=%q): %s", pkg.ImportPath, listing.goos, listing.goarch, listing.tags, pkg.Error.Err)
			}
			listings = append(listings, pkg)
			listed[pkg.ImportPath] = true
			if hasEvenerImport(pkg) {
				nonLeaf[pkg.ImportPath] = true
			}
		}
	}
	layers := make(map[string]int, len(listed))
	for path := range listed {
		layers[path] = packageLayer(path, listed, nonLeaf)
	}
	productionSet := map[layerImportEdge]bool{}
	testSet := map[layerImportEdge]bool{}
	for _, pkg := range listings {
		fromLayer := layers[pkg.ImportPath]
		for _, imported := range pkg.Imports {
			recordIfUpward(productionSet, layers, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.TestImports {
			recordIfUpward(testSet, layers, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.XTestImports {
			recordIfUpward(testSet, layers, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
	}
	return sortedLayerImportEdges(productionSet), sortedLayerImportEdges(testSet)
}

// hasEvenerImport reports whether any direct import of pkg, production or
// test, names another Evener package; an import of pkg's own path is ignored.
func hasEvenerImport(pkg listedPackage) bool {
	for _, imports := range [][]string{pkg.Imports, pkg.TestImports, pkg.XTestImports} {
		for _, imported := range imports {
			if isCrossEvenerImport(pkg.ImportPath, imported) {
				return true
			}
		}
	}
	return false
}

// isCrossEvenerImport reports whether imported names another Evener package,
// excluding an import of the importing package's own path.
func isCrossEvenerImport(from, imported string) bool {
	return imported != from && strings.HasPrefix(imported, evenerModulePrefix)
}

func recordIfUpward(set map[layerImportEdge]bool, layers map[string]int, listed, nonLeaf map[string]bool, from, to string, fromLayer int) {
	if !isCrossEvenerImport(from, to) {
		return
	}
	toLayer, ok := layers[to]
	if !ok {
		toLayer = packageLayer(to, listed, nonLeaf)
		layers[to] = toLayer
	}
	if toLayer > fromLayer {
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

// TestLayerImportsMatchBaseline enforces that production imports between
// Evener packages always go to the same or a lower layer; production upward
// imports are forbidden and have no baseline. Test imports may be upward only
// for the edges recorded in layerImportBaseline, which may only shrink.
func TestLayerImportsMatchBaseline(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	production, testEdges := scanUpwardLayerImports(t, root)
	if len(production) > 0 {
		t.Errorf("production upward imports are forbidden:\n%s", formatEdgeTable(production))
	}
	checkLayerImportsAgainstBaseline(t, testEdges, layerImportBaseline)
}

func checkLayerImportsAgainstBaseline(t *testing.T, actual, baseline []layerImportEdge) {
	t.Helper()
	unmatched := make(map[layerImportEdge]bool, len(baseline))
	for _, edge := range baseline {
		if unmatched[edge] {
			t.Errorf("test baseline repeats edge %s -> %s", edge.from, edge.to)
		}
		unmatched[edge] = true
	}
	var added []layerImportEdge
	for _, edge := range actual {
		if unmatched[edge] {
			delete(unmatched, edge)
			continue
		}
		added = append(added, edge)
	}
	removed := make([]layerImportEdge, 0, len(unmatched))
	for edge := range unmatched {
		removed = append(removed, edge)
	}
	sortLayerImportEdges(removed)
	if len(added) > 0 {
		t.Errorf("test upward imports not in baseline:\n%s", formatEdgeTable(added))
	}
	if len(removed) > 0 {
		t.Errorf("test baseline edges no longer present; remove them from the baseline:\n%s", formatEdgeTable(removed))
	}
}

func formatEdgeTable(edges []layerImportEdge) string {
	var b strings.Builder
	for _, edge := range edges {
		fmt.Fprintf(&b, "\t{%q, %q},\n", edge.from, edge.to)
	}
	return b.String()
}
