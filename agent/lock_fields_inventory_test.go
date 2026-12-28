package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestLockFieldsAreInventoriedAndClassified pins every sync.Mutex and
// sync.RWMutex struct field in the agent module's production code. Every lock
// field must have exactly one entry, in classifiedLockFields or in
// unclassifiedLockFields, and the counts of both lists are fixed.
func TestLockFieldsAreInventoriedAndClassified(t *testing.T) {
	t.Parallel()

	found := scanAgentLockFields(t)
	if len(found) == 0 {
		t.Fatal("scan found no lock fields in the agent module; it has stopped checking anything")
	}

	accounted := make(map[lockFieldKey]lockFieldClass, len(found))
	for key, class := range classifiedLockFields {
		accounted[key] = class
	}

	unclassified := make(map[lockFieldKey]bool, len(unclassifiedLockFields))
	for _, key := range unclassifiedLockFields {
		if unclassified[key] {
			t.Errorf("unclassifiedLockFields lists %s more than once", key)
		}
		unclassified[key] = true
		if class, ok := classifiedLockFields[key]; ok {
			t.Errorf("%s is both classified as %s and listed as unclassified", key, class)
		}
		accounted[key] = lockFieldClass("unclassified")
	}

	for _, key := range sortedLockFieldKeys(classifiedLockFields) {
		if !found[key] {
			t.Errorf("classifiedLockFields names %s, which is not a lock field in the agent module any more: remove the stale entry", key)
		}
	}
	for _, key := range sortedLockFieldKeys(unclassified) {
		if !found[key] {
			t.Errorf("unclassifiedLockFields names %s, which is not a lock field in the agent module any more: remove the stale entry", key)
		}
	}
	for _, key := range sortedLockFieldKeys(found) {
		if _, ok := accounted[key]; !ok {
			t.Errorf("lock field %s has no inventory entry: add it to classifiedLockFields with its rule class, or to unclassifiedLockFields and raise the pin", key)
		}
	}

	if got := len(classifiedLockFields); got != classifiedLockCountPin {
		t.Errorf("classified lock field count is %d, want pinned %d", got, classifiedLockCountPin)
	}
	if got := len(unclassified); got != unclassifiedLockCountPin {
		if got > unclassifiedLockCountPin {
			t.Errorf("unclassified lock field count grew from pinned %d to %d: classify the new lock instead of pinning it", unclassifiedLockCountPin, got)
		} else {
			t.Errorf("unclassified lock field count dropped from pinned %d to %d: lower the pin in the same change", unclassifiedLockCountPin, got)
		}
	}
}

type lockFieldKey struct {
	PackagePath string
	OwnerType   string
	FieldName   string
}

func (k lockFieldKey) String() string {
	return k.PackagePath + "." + k.OwnerType + "." + k.FieldName
}

type listedPackage struct {
	ImportPath     string
	Dir            string
	GoFiles        []string
	IgnoredGoFiles []string
}

// scanAgentLockFields lists every production Go file in the agent module,
// including files excluded by build constraints, and returns every struct
// field whose type is sync.Mutex or sync.RWMutex, including embedded fields
// and pointers to those types.
func scanAgentLockFields(t *testing.T) map[lockFieldKey]bool {
	t.Helper()

	cmd := exec.Command("go", "list", "-json", "-e", "./...")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -json -e ./...: %v\n%s", err, out)
	}

	found := map[lockFieldKey]bool{}
	seenFiles := map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg listedPackage
		if err := dec.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		if pkg.Dir == "" {
			continue
		}
		files := make([]string, 0, len(pkg.GoFiles)+len(pkg.IgnoredGoFiles))
		files = append(files, pkg.GoFiles...)
		files = append(files, pkg.IgnoredGoFiles...)
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(pkg.Dir, name)
			if seenFiles[path] {
				continue
			}
			seenFiles[path] = true
			scanLockFieldsInFile(t, pkg.ImportPath, path, found)
		}
	}
	return found
}

// scanLockFieldsInFile parses one production file and adds every lock field
// declared by a struct type in it. Named type declarations use the type name;
// an anonymous struct held in a package variable uses the variable name.
func scanLockFieldsInFile(t *testing.T, pkgPath, path string, found map[lockFieldKey]bool) {
	t.Helper()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	syncNames, dotSync := syncImportNames(file)
	if len(syncNames) == 0 && !dotSync {
		return
	}
	owners := structOwnerNames(file, fset, path)
	ast.Inspect(file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok || st.Fields == nil {
			return true
		}
		owner := owners[st]
		for _, field := range st.Fields.List {
			lockName := syncLockTypeName(field.Type, syncNames, dotSync)
			if lockName == "" {
				continue
			}
			if len(field.Names) == 0 {
				found[lockFieldKey{PackagePath: pkgPath, OwnerType: owner, FieldName: lockName}] = true
				continue
			}
			for _, name := range field.Names {
				found[lockFieldKey{PackagePath: pkgPath, OwnerType: owner, FieldName: name.Name}] = true
			}
		}
		return true
	})
}

// syncImportNames resolves the local names a file gives the "sync" import,
// matching the import path rather than the identifier "sync". dotSync reports
// a dot import, whose exported names are used unqualified.
func syncImportNames(file *ast.File) (map[string]bool, bool) {
	names := map[string]bool{}
	dot := false
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != "sync" {
			continue
		}
		if imp.Name == nil {
			names["sync"] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
		case ".":
			dot = true
		default:
			names[imp.Name.Name] = true
		}
	}
	return names, dot
}

// syncLockTypeName returns "Mutex" or "RWMutex" when expr names one of the
// sync mutex types through the file's sync import, and "" otherwise.
func syncLockTypeName(expr ast.Expr, syncNames map[string]bool, dotSync bool) string {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.SelectorExpr:
			ident, ok := e.X.(*ast.Ident)
			if !ok || !syncNames[ident.Name] {
				return ""
			}
			if e.Sel.Name == "Mutex" || e.Sel.Name == "RWMutex" {
				return e.Sel.Name
			}
			return ""
		case *ast.Ident:
			if dotSync && (e.Name == "Mutex" || e.Name == "RWMutex") {
				return e.Name
			}
			return ""
		default:
			return ""
		}
	}
}

// structOwnerNames maps each struct type in file to the name reported as its
// owner. Named types use the type name, a package variable whose value is an
// anonymous struct uses the variable name, and any other anonymous struct is
// named by file and line.
func structOwnerNames(file *ast.File, fset *token.FileSet, path string) map[*ast.StructType]string {
	owners := map[*ast.StructType]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if st, ok := s.Type.(*ast.StructType); ok {
					owners[st] = s.Name.Name
				}
			case *ast.ValueSpec:
				if gen.Tok != token.VAR || len(s.Names) == 0 {
					continue
				}
				if st, ok := s.Type.(*ast.StructType); ok {
					owners[st] = s.Names[0].Name
					continue
				}
				if len(s.Values) == len(s.Names) {
					if st := compositeStructType(s.Values[0]); st != nil {
						owners[st] = s.Names[0].Name
					}
				}
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		if _, ok := owners[st]; !ok {
			owners[st] = fmt.Sprintf("<anonymous@%s:%d>", filepath.Base(path), fset.Position(st.Pos()).Line)
		}
		return true
	})
	return owners
}

// compositeStructType returns the struct type of an anonymous struct composite
// literal, unwrapping parentheses and address-of operators, or nil.
func compositeStructType(expr ast.Expr) *ast.StructType {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.UnaryExpr:
			expr = e.X
		case *ast.CompositeLit:
			if st, ok := e.Type.(*ast.StructType); ok {
				return st
			}
			return nil
		default:
			return nil
		}
	}
}

func sortedLockFieldKeys[V any](m map[lockFieldKey]V) []lockFieldKey {
	keys := make([]lockFieldKey, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].PackagePath != keys[j].PackagePath {
			return keys[i].PackagePath < keys[j].PackagePath
		}
		if keys[i].OwnerType != keys[j].OwnerType {
			return keys[i].OwnerType < keys[j].OwnerType
		}
		return keys[i].FieldName < keys[j].FieldName
	})
	return keys
}
