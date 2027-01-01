// Command testowners reports the local production dependencies of Go test files.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	tags := flag.String("tags", "", "comma-separated Go build tags")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: testowners [-tags tags] directory")
		fmt.Fprintln(os.Stderr, "Print a JSON inventory of direct Go files and test ownership candidates.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	records, err := inventory(flag.Arg(0), *tags)
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(records)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "testowners:", err)
		os.Exit(1)
	}
}

type record struct {
	File       string            `json:"file"`
	Package    string            `json:"package"`
	Kind       string            `json:"kind"`
	External   bool              `json:"external,omitempty"`
	Build      []string          `json:"build,omitempty"`
	Imports    []string          `json:"imports,omitempty"`
	Direct     map[string]string `json:"direct,omitempty"`
	ViaHelpers map[string]string `json:"via_helpers,omitempty"`
	Helpers    []string          `json:"helpers,omitempty"`
	Scope      string            `json:"scope,omitempty"`
}

type source struct {
	file     *ast.File
	info     *types.Info
	external bool
}

func load(dir, tags string) (map[string]source, map[token.Pos]bool, error) {
	flags := []string{"-mod=readonly"}
	if tags != "" {
		flags = append(flags, "-tags="+tags)
	}
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir, Tests: true, BuildFlags: flags,
		Mode: packages.LoadSyntax | packages.NeedForTest,
	}, ".")
	if err != nil {
		return nil, nil, err
	}
	var tested string
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return nil, nil, p.Errors[0]
		}
		if p.ForTest != "" {
			tested = p.ForTest
		}
	}
	files := make(map[string]source)
	runners := make(map[token.Pos]bool)
	for _, p := range pkgs {
		if p.Name == "main" && p.PkgPath == tested+".test" {
			// Go's generated test main selects runnable functions, including
			// benchmarks, fuzz targets and examples with expected output.
			for _, obj := range p.TypesInfo.Uses {
				runners[obj.Pos()] = true
			}
			continue
		}
		for i, file := range p.Syntax {
			name := filepath.Base(p.CompiledGoFiles[i])
			// Prefer the in-package test variant over the ordinary package.
			if _, found := files[name]; !found || p.ForTest != "" {
				files[name] = source{file, p.TypesInfo, p.ForTest != "" && p.PkgPath != p.ForTest}
			}
		}
		for _, path := range p.GoFiles {
			if _, found := files[filepath.Base(path)]; !found {
				return nil, nil, fmt.Errorf("cannot resolve generated source for %s", path)
			}
		}
	}
	return files, runners, nil
}

func (s source) kind(name string, runners map[token.Pos]bool) string {
	if s.info == nil {
		return "excluded"
	}
	if !strings.HasSuffix(name, "_test.go") {
		return "production"
	}
	for _, decl := range s.file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && runners[fn.Name.Pos()] {
			return "test"
		}
	}
	return "helper"
}

func inventory(dir, tags string) ([]record, error) {
	files, runners, err := load(dir, tags)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var records []record
	index := make(map[token.Pos]*declaration)
	roots := make(map[string][]*declaration)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		src, active := files[name]
		if !active {
			src.file, err = parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.ImportsOnly|parser.ParseComments)
			if err != nil {
				return nil, err
			}
		} else if decls := src.declarations(name, index); len(decls) > 0 {
			roots[name] = decls
		}
		r := record{File: name, Package: src.file.Name.Name, Kind: src.kind(name, runners), External: src.external}
		for _, group := range src.file.Comments {
			if group.Pos() > src.file.Package {
				break
			}
			for _, c := range group.List {
				if constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text) {
					r.Build = append(r.Build, c.Text)
				}
			}
		}
		for _, imp := range src.file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, err
			}
			r.Imports = append(r.Imports, path)
		}
		slices.Sort(r.Imports)
		records = append(records, r)
	}
	for i := range records {
		r := &records[i]
		if r.Kind == "test" || r.Kind == "helper" {
			r.dependencies(roots[r.File], index)
		}
	}
	return records, nil
}

type declaration struct {
	file string
	uses []types.Object
}

// Index by declaration position so selectors on instantiated generic types
// resolve to their source too.
func (s source) declarations(name string, index map[token.Pos]*declaration) []*declaration {
	testFile := strings.HasSuffix(name, "_test.go")
	add := func(node ast.Node) *declaration {
		d := &declaration{file: name}
		for n := range ast.Preorder(node) {
			id, ok := n.(*ast.Ident)
			if !ok {
				continue
			}
			if obj := s.info.Defs[id]; obj != nil {
				index[obj.Pos()] = d
			}
			if !testFile {
				continue
			}
			if obj := s.info.Uses[id]; obj != nil {
				d.uses = append(d.uses, obj)
			}
		}
		return d
	}
	if !testFile {
		// Traversal stops at the production file, so all its definitions share one leaf.
		add(s.file)
		return nil
	}
	var decls []*declaration
	for _, decl := range s.file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok {
			decls = append(decls, add(decl))
			continue
		}
		var previous []types.Object
		for _, spec := range group.Specs {
			d := add(spec)
			// An omitted const initializer repeats both the expression list and its type.
			if group.Tok == token.CONST && len(spec.(*ast.ValueSpec).Values) == 0 {
				d.uses = previous
			}
			previous = d.uses
			decls = append(decls, d)
		}
	}
	return decls
}

func (r *record) dependencies(pending []*declaration, index map[token.Pos]*declaration) {
	r.Direct = make(map[string]string)
	r.ViaHelpers = make(map[string]string)
	helpers := make(map[string]bool)
	production := make(map[string]bool)
	seen := make(map[*declaration]bool)
	for len(pending) > 0 {
		d := pending[0]
		pending = pending[1:]
		if seen[d] {
			continue
		}
		seen[d] = true
		for _, obj := range d.uses {
			target := index[obj.Pos()]
			if target == nil || target == d {
				continue
			}
			if strings.HasSuffix(target.file, "_test.go") {
				if target.file != r.File {
					helpers[target.file] = true
				}
				pending = append(pending, target)
				continue
			}
			production[target.file] = true
			deps := r.Direct
			if d.file != r.File {
				deps = r.ViaHelpers
			}
			if !obj.Exported() {
				deps[target.file] = "private"
			} else if deps[target.file] == "" {
				deps[target.file] = "exported"
			}
		}
	}
	r.Helpers = slices.Sorted(maps.Keys(helpers))
	switch len(production) {
	case 0:
		r.Scope = "no-local-production"
	case 1:
		r.Scope = "single-file-candidate"
	default:
		r.Scope = "multiple-files"
	}
}
