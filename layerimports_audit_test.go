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

	"golang.org/x/mod/modfile"
)

// evenerModulePrefix is the import-path prefix shared by every package in the
// Evener workspace. Layer prefixes are relative to it.
const evenerModulePrefix = "primeradiant.com/evener/"

// layerPrefixes orders repo-relative import-path prefixes from lowest to
// highest. A leaf package, meaning none of its Imports, TestImports or
// XTestImports names another Evener package (its own path is ignored), belongs
// to layer 0 even when a prefix in a higher layer matches it. Every other
// package belongs to the highest layer whose prefix matches on a path
// boundary, and to the top layer when no prefix matches.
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
}

// workspaceModuleDirs returns the absolute directory of every module named by
// a use directive in go.work.
func workspaceModuleDirs(t *testing.T, root string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "go.work"))
	if err != nil {
		t.Fatalf("read go.work: %v", err)
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		t.Fatalf("parse go.work: %v", err)
	}
	if len(work.Use) == 0 {
		t.Fatal("go.work names no module directories")
	}
	dirs := make([]string, 0, len(work.Use))
	for _, use := range work.Use {
		dirs = append(dirs, filepath.Join(root, filepath.FromSlash(use.Path)))
	}
	return dirs
}

// layerImportListing is one go list pass over a module: a shipped platform
// with optional build tags. The first listing is strict so a load error fails
// the audit; the others only add edges.
type layerImportListing struct {
	goos   string
	goarch string
	tags   string
	strict bool
}

// layerImportListings covers both shipped platforms with and without the
// repository's tagged trees. The architecture pairs are the ones
// .goreleaser.yml builds.
var layerImportListings = []layerImportListing{
	{goos: "linux", goarch: "amd64", strict: true},
	{goos: "darwin", goarch: "arm64"},
	{goos: "linux", goarch: "amd64", tags: "evenerfuzz,eval"},
	{goos: "darwin", goarch: "arm64", tags: "evenerfuzz,eval"},
}

// listModulePackages runs go list in dir for listing and returns every package
// it reports.
func listModulePackages(t *testing.T, root, dir string, listing layerImportListing) []listedPackage {
	t.Helper()
	args := []string{"list", "-json"}
	if !listing.strict {
		args = append(args, "-e")
	}
	if listing.tags != "" {
		args = append(args, "-tags="+listing.tags)
	}
	args = append(args, "./...")
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GOWORK="+filepath.Join(root, "go.work"),
		"GOENV=off",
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
		t.Fatalf("go list in %s (GOOS=%s GOARCH=%s tags=%q): %v\n%s", dir, listing.goos, listing.goarch, listing.tags, err, stderr.String())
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
// scan covers both shipped platforms and both build tags, so the result does
// not depend on the host or on the caller's Go environment.
func scanUpwardLayerImports(t *testing.T, root string) (production, testEdges []layerImportEdge) {
	t.Helper()
	dirs := workspaceModuleDirs(t, root)
	var listings []listedPackage
	for _, listing := range layerImportListings {
		for _, dir := range dirs {
			listings = append(listings, listModulePackages(t, root, dir, listing)...)
		}
	}
	listed := map[string]bool{}
	nonLeaf := map[string]bool{}
	for _, pkg := range listings {
		if !strings.HasPrefix(pkg.ImportPath, evenerModulePrefix) {
			continue
		}
		listed[pkg.ImportPath] = true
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
		fromLayer := packageLayer(pkg.ImportPath, listed, nonLeaf)
		for _, imported := range pkg.Imports {
			recordIfUpward(productionSet, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.TestImports {
			recordIfUpward(testSet, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
		}
		for _, imported := range pkg.XTestImports {
			recordIfUpward(testSet, listed, nonLeaf, pkg.ImportPath, imported, fromLayer)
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

func recordIfUpward(set map[layerImportEdge]bool, listed, nonLeaf map[string]bool, from, to string, fromLayer int) {
	if !isCrossEvenerImport(from, to) {
		return
	}
	if packageLayer(to, listed, nonLeaf) > fromLayer {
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
	baselineSet := make(map[layerImportEdge]bool, len(baseline))
	for _, edge := range baseline {
		if baselineSet[edge] {
			t.Errorf("test baseline repeats edge %s -> %s", edge.from, edge.to)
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
