// Package appwiregen holds what the AppWire generators (internal/appwirets for
// TypeScript, internal/appwireswift for Swift, internal/appwireschema for the
// JSON description) share: facts that live only in Go source, such as field doc
// comments and typed string constants; the wire types no catalog entry names;
// how custom JSON encodings shape the wire; and the naming rule that turns a
// wire name into a type name.
package appwiregen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// modulePath is this module's import-path prefix. The catalog's wire types all
// live in this module (appwire, hubapi, events), so packageDir can turn a
// reflect.Type's PkgPath into a source directory.
const modulePath = "primeradiant.com/evener"

// StringConstant is one typed string constant declared in Go source.
type StringConstant struct {
	Value string
	// Doc is the constant's doc comment, one line per source line, or "".
	Doc string
}

// UntypedConstant is one untyped constant declared in Go source with a string
// or integer literal as its value.
type UntypedConstant struct {
	Name string
	// Value is a string constant's contents, or an integer constant's
	// decimal text with its sign.
	Value    string
	IsString bool
	// Doc is the constant's doc comment, one line per source line, or "".
	Doc string
}

// packageFacts is what one package's non-test source says about its types.
type packageFacts struct {
	// fieldDocs maps type name -> field Go name -> doc comment text.
	fieldDocs map[string]map[string]string
	// constants maps a named type to its typed string constants in
	// declaration order.
	constants map[string][]StringConstant
	// untyped is every untyped literal constant in declaration order.
	untyped []UntypedConstant
}

// parsedPackages caches source facts per package import path. A present key
// with a nil value is a package whose source was already looked for and is
// absent (or unreadable), so a miss is not re-parsed. Parsing is lazy and one
// package is read at most once per process, which keeps generation
// deterministic.
var parsedPackages = map[string]*packageFacts{}

func factsFor(pkgPath string) *packageFacts {
	facts, ok := parsedPackages[pkgPath]
	if !ok {
		facts = parsePackage(pkgPath)
		parsedPackages[pkgPath] = facts
	}
	return facts
}

// FieldDoc returns the doc comment text for a struct field, or "" when the
// field, type, or package has none. pkgPath, typeName, and fieldName come from
// reflection, so a type defined in a test's own package (pkgPath "main") has no
// source under the module and resolves to "" — undocumented test types must
// keep emitting byte-identically.
func FieldDoc(pkgPath, typeName, fieldName string) string {
	if pkgPath == "" || typeName == "" {
		return ""
	}
	facts := factsFor(pkgPath)
	if facts == nil {
		return ""
	}
	return facts.fieldDocs[typeName][fieldName]
}

// StringConstants returns the string constants pkgPath declares with the named
// type typeName, in declaration order. Only constants whose value is a string
// literal are returned; a constant computed from an expression is not a fact
// the source states directly.
func StringConstants(pkgPath, typeName string) []StringConstant {
	if pkgPath == "" || typeName == "" {
		return nil
	}
	facts := factsFor(pkgPath)
	if facts == nil {
		return nil
	}
	return facts.constants[typeName]
}

// UntypedConstants returns the untyped constants pkgPath declares with a
// string or integer literal value, exported or not, in declaration order
// (files in name order). A package whose source cannot be read has none.
func UntypedConstants(pkgPath string) []UntypedConstant {
	if pkgPath == "" {
		return nil
	}
	facts := factsFor(pkgPath)
	if facts == nil {
		return nil
	}
	return facts.untyped
}

// parsePackage parses every non-test .go file in pkgPath's directory. A
// package that cannot be located or read yields nil rather than an error: a
// missing comment is not a codegen failure.
func parsePackage(pkgPath string) *packageFacts {
	dir, ok := packageDir(pkgPath)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	facts := &packageFacts{
		fieldDocs: map[string]map[string]string{},
		constants: map[string][]StringConstant{},
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if err != nil {
			continue
		}
		collectStructFieldDocs(file, facts.fieldDocs)
		collectStringConstants(file, facts.constants)
		collectUntypedConstants(file, &facts.untyped)
	}
	return facts
}

// collectUntypedConstants appends every constant in file declared with no
// type and a string or integer literal value (a negative integer included).
// A spec with no value repeats an earlier spec's expression, and a computed
// value is not a fact the source states directly, so neither is collected.
func collectUntypedConstants(file *ast.File, result *[]UntypedConstant) {
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || valueSpec.Type != nil {
				continue
			}
			docGroup := valueSpec.Doc
			if docGroup == nil && !genDecl.Lparen.IsValid() {
				// A lone `const X = ...` carries its comment on the declaration.
				docGroup = genDecl.Doc
			}
			doc := ""
			if docGroup != nil {
				doc = CommentText(docGroup)
			}
			for i, name := range valueSpec.Names {
				if name.Name == "_" || i >= len(valueSpec.Values) {
					continue
				}
				value, isString, ok := literalValue(valueSpec.Values[i])
				if !ok {
					continue
				}
				*result = append(*result, UntypedConstant{Name: name.Name, Value: value, IsString: isString, Doc: doc})
			}
		}
	}
}

// literalValue reads a string literal, an integer literal, or a negated
// integer literal.
func literalValue(expr ast.Expr) (value string, isString, ok bool) {
	sign := ""
	if unary, isUnary := expr.(*ast.UnaryExpr); isUnary && unary.Op == token.SUB {
		sign = "-"
		expr = unary.X
	}
	lit, isLit := expr.(*ast.BasicLit)
	if !isLit {
		return "", false, false
	}
	switch {
	case lit.Kind == token.STRING && sign == "":
		unquoted, err := strconv.Unquote(lit.Value)
		return unquoted, true, err == nil
	case lit.Kind == token.INT:
		n, err := strconv.ParseInt(lit.Value, 0, 64)
		if err != nil {
			return "", false, false
		}
		return sign + strconv.FormatInt(n, 10), false, true
	}
	return "", false, false
}

// collectStructFieldDocs records field.Doc from every named struct type
// declaration in file. Embedded fields carry no names of their own, so their
// flattened fields take their comment from the embedded type's own declaration
// during the generators' recursion.
func collectStructFieldDocs(file *ast.File, result map[string]map[string]string) {
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok || structType.Fields == nil {
				continue
			}
			for _, field := range structType.Fields.List {
				if field.Doc == nil {
					continue
				}
				fields := result[typeSpec.Name.Name]
				if fields == nil {
					fields = map[string]string{}
					result[typeSpec.Name.Name] = fields
				}
				for _, name := range field.Names {
					fields[name.Name] = CommentText(field.Doc)
				}
			}
		}
	}
}

// collectStringConstants records every constant declared with an explicit
// named type (or inheriting one from an earlier spec in the same group) whose
// value is a string literal.
func collectStringConstants(file *ast.File, result map[string][]StringConstant) {
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		var groupType string
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if valueSpec.Type != nil {
				groupType = ""
				if ident, ok := valueSpec.Type.(*ast.Ident); ok {
					groupType = ident.Name
				}
			} else if len(valueSpec.Values) > 0 {
				// An untyped constant with its own value ends the run of
				// constants that inherit an earlier spec's type.
				groupType = ""
			}
			if groupType == "" {
				continue
			}
			doc := ""
			if valueSpec.Doc != nil {
				doc = CommentText(valueSpec.Doc)
			}
			for i, name := range valueSpec.Names {
				if name.Name == "_" || i >= len(valueSpec.Values) {
					continue
				}
				lit, ok := valueSpec.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				result[groupType] = append(result[groupType], StringConstant{Value: value, Doc: doc})
			}
		}
	}
}

// CommentText flattens a comment group to its text, one line per source line,
// dropping the "//" or "/* */" markers and the conventional leading space.
func CommentText(group *ast.CommentGroup) string {
	var lines []string
	for _, comment := range group.List {
		if text, ok := strings.CutPrefix(comment.Text, "//"); ok {
			lines = append(lines, strings.TrimPrefix(text, " "))
			continue
		}
		text := strings.TrimSuffix(strings.TrimPrefix(comment.Text, "/*"), "*/")
		for line := range strings.SplitSeq(text, "\n") {
			lines = append(lines, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*")))
		}
	}
	return strings.Join(lines, "\n")
}

// packageDir resolves a module import path to its source directory.
func packageDir(pkgPath string) (string, bool) {
	if pkgPath != modulePath && !strings.HasPrefix(pkgPath, modulePath+"/") {
		return "", false
	}
	root, ok := ModuleRoot()
	if !ok {
		return "", false
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(pkgPath, modulePath), "/")
	return filepath.Join(root, filepath.FromSlash(rel)), true
}

// ModuleRoot finds the directory of this module's go.mod. It walks up from the
// working directory first: that path is always real, whereas this file's own
// compiled-in path is module-relative under `-trimpath` (a build flag this
// repo's shard runner forwards), which would make a runtime.Caller-only
// resolver silently find no sources and strip every doc comment.
func ModuleRoot() (string, bool) {
	if wd, err := os.Getwd(); err == nil {
		if root, ok := FindModuleRoot(wd); ok {
			return root, true
		}
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return "", false
	}
	return FindModuleRoot(filepath.Dir(file))
}

// FindModuleRoot walks up from dir to the nearest directory whose go.mod
// declares this module, so a nested module on the way up (the repo has one
// under agent/) is skipped rather than mistaken for the root.
func FindModuleRoot(dir string) (string, bool) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil && declaresModule(data) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func declaresModule(goMod []byte) bool {
	for line := range strings.SplitSeq(string(goMod), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" && fields[1] == modulePath {
			return true
		}
	}
	return false
}

// DeriveName synthesizes a PascalCase type name from a wire name (e.g.
// "thread/started") and a suffix (e.g. "Payload"): "ThreadStartedPayload".
// Both "/" and "-" are word boundaries — "thread/reasoning-effort/set"
// segments the same way the catalog's own ThreadReasoningEffortSetParams
// does — since a "-" left in place would not be a valid identifier. Used when
// a catalog entry has no Go type of its own to name a generated type after.
func DeriveName(wireName, suffix string) string {
	var b strings.Builder
	for _, seg := range strings.FieldsFunc(wireName, func(r rune) bool { return r == '/' || r == '-' }) {
		b.WriteString(strings.ToUpper(seg[:1]))
		b.WriteString(seg[1:])
	}
	b.WriteString(suffix)
	return b.String()
}
