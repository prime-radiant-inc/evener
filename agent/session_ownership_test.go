package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// TestSessionOwnershipFields verifies that every top-level field of Session has
// one owner from the closed owner set, and that the field table names no stale
// field.
func TestSessionOwnershipFields(t *testing.T) {
	t.Parallel()
	fields := sessionStructFieldNames(t)
	var missing []string
	for name := range fields {
		if _, ok := sessionFieldOwners[name]; !ok {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("Session field %q has no owner in sessionFieldOwners", name)
	}
	var stale []string
	for name := range sessionFieldOwners {
		if !fields[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		t.Errorf("sessionFieldOwners names Session field %q, which Session does not declare", name)
	}
	var owners []string
	for _, owner := range sessionFieldOwners {
		if !sessionOwners[owner] {
			owners = append(owners, owner)
		}
	}
	sort.Strings(owners)
	for _, owner := range owners {
		t.Errorf("sessionFieldOwners uses owner %q, which is not in the closed owner set", owner)
	}
}

// TestSessionOwnershipLockRules verifies that every lock rule names a
// well-formed lock present in Session or an explicitly named nested type, and
// that every test it cites is declared in an agent test file.
func TestSessionOwnershipLockRules(t *testing.T) {
	t.Parallel()
	declared := declaredTestFuncs(t)
	seen := map[string]bool{}
	for _, rule := range sessionLockRules {
		if rule.id == "" {
			t.Error("sessionLockRules contains a rule with an empty id")
			continue
		}
		if seen[rule.id] {
			t.Errorf("sessionLockRules contains duplicate rule id %q", rule.id)
		}
		seen[rule.id] = true
		switch rule.kind {
		case sessionRuleOrder, sessionRuleExclusion, sessionRuleMode, sessionRuleInstance:
		default:
			t.Errorf("lock rule %q has unknown kind %q", rule.id, rule.kind)
		}
		switch {
		case strings.TrimSpace(rule.invariant) == "":
			t.Errorf("lock rule %q has no invariant restatement", rule.id)
		case strings.ContainsAny(rule.invariant, "\r\n"):
			t.Errorf("lock rule %q invariant must be one line", rule.id)
		}
		if len(rule.locks) == 0 {
			t.Errorf("lock rule %q names no locks", rule.id)
		}
		for _, lock := range rule.locks {
			owner, field, ok := splitLockRef(lock)
			if !ok {
				t.Errorf("lock rule %q has malformed lock reference %q, want Owner.field", rule.id, lock)
				continue
			}
			typ, ok := sessionLockOwnerTypes[owner]
			if !ok {
				t.Errorf("lock rule %q names lock %q, whose owner type %q is not named in sessionLockOwnerTypes", rule.id, lock, owner)
				continue
			}
			fieldType, ok := structFieldType(typ, field)
			if !ok {
				t.Errorf("lock rule %q names lock %q, which does not exist on %s", rule.id, lock, owner)
				continue
			}
			if !isLockFieldType(fieldType) {
				t.Errorf("lock rule %q names %q, whose type %s is not a mutex or sync.Once", rule.id, lock, fieldType)
			}
		}
		for _, name := range rule.tests {
			if name == "" {
				t.Errorf("lock rule %q lists an empty test name", rule.id)
				continue
			}
			if !declared[name] {
				t.Errorf("lock rule %q lists test %q, which no agent test file declares", rule.id, name)
			}
		}
	}
}

// sessionStructFieldNames parses Session from session.go in the package
// directory and returns every top-level field name, including embedded fields.
func sessionStructFieldNames(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "session.go", nil, 0)
	if err != nil {
		t.Fatalf("parse session.go: %v", err)
	}
	var fields *ast.FieldList
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "Session" {
				continue
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("Session is declared as %T, want struct", typeSpec.Type)
			}
			fields = structType.Fields
		}
	}
	if fields == nil {
		t.Fatal("session.go does not declare a Session struct")
	}
	names := map[string]bool{}
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			name := embeddedFieldName(field.Type)
			if name == "" {
				t.Fatalf("cannot determine embedded field name at %s", fset.Position(field.Pos()))
			}
			names[name] = true
			continue
		}
		for _, ident := range field.Names {
			names[ident.Name] = true
		}
	}
	return names
}

func embeddedFieldName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
			continue
		case *ast.ParenExpr:
			expr = e.X
			continue
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		default:
			return ""
		}
	}
}

// declaredTestFuncs returns every Test function declared in an agent test file.
func declaredTestFuncs(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	fset := token.NewFileSet()
	names := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !isTestFuncDecl(fn) {
				continue
			}
			names[fn.Name.Name] = true
		}
	}
	return names
}

func isTestFuncDecl(fn *ast.FuncDecl) bool {
	if fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
		return false
	}
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	param := fn.Type.Params.List[0]
	if len(param.Names) > 1 {
		return false
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) != 0 {
		return false
	}
	star, ok := param.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && sel.Sel.Name == "T"
}

func splitLockRef(ref string) (owner, field string, ok bool) {
	idx := strings.LastIndex(ref, ".")
	if idx <= 0 || idx == len(ref)-1 {
		return "", "", false
	}
	return ref[:idx], ref[idx+1:], true
}

func structFieldType(typ reflect.Type, name string) (reflect.Type, bool) {
	for field := range typ.Fields() {
		if field.Name == name {
			return field.Type, true
		}
	}
	return nil, false
}

func isLockFieldType(typ reflect.Type) bool {
	return typ == reflect.TypeFor[sync.Mutex]() ||
		typ == reflect.TypeFor[sync.RWMutex]() ||
		typ == reflect.TypeFor[sync.Once]()
}
