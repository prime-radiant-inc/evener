package globals

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// Names of the generated declarations. They must not occur in rewritten code.
const (
	accessorName  = "SimG"
	structName    = "SimGlobals"
	initName      = "simInitGlobals"
	generatedFile = "zz_simglobals.go"
	rootFile      = "zz_simglobals_root.go"
	rootFuncName  = "simInitAllGlobals"
	registryPath  = "simglobals" // generated standard-library package

	maxSlots = 1024 // rewritten packages in one program
)

// immutableNamed lists library types whose values cannot be changed after
// construction, or only through the methods in mutatingMethods. Text and HTML
// templates are included: executing one is safe, and HTML templates' internal
// escaping is idempotent.
var immutableNamed = map[string]bool{
	"regexp.Regexp":            true,
	"strings.Replacer":         true,
	"text/template.Template":   true,
	"html/template.Template":   true,
	"time.Location":            true,
	"time.Time":                true,
	"embed.FS":                 true,
	"net/netip.Addr":           true,
	"net/netip.Prefix":         true,
	"net/netip.AddrPort":       true,
	"reflect.Type":             true,
	"encoding/base64.Encoding": true,
	"encoding/base32.Encoding": true,
	"golang.org/x/mod/semver":  true,
	"unicode.RangeTable":       true,
}

// mutatingMethods are the methods of immutableNamed types that change the
// receiver.
var mutatingMethods = map[string]bool{
	"Longest": true, "New": true, "Parse": true, "ParseFS": true, "ParseFiles": true, "ParseGlob": true,
	"Funcs": true, "Option": true, "Delims": true, "AddParseTree": true, "UnmarshalText": true,
	"UnmarshalBinary": true, "UnmarshalJSON": true, "GobDecode": true,
}

func namedPath(t types.Type) string {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return ""
	}
	return n.Obj().Pkg().Path() + "." + n.Obj().Name()
}

// immutable reports whether a value of type t gives no access to memory that
// could be changed through it. Values of function type count as immutable, and
// so do interface values when ifaces is set: the caller must then have
// established that the variable's initialiser put nothing mutable behind them
// (see absEval).
func immutable(t types.Type, ifaces bool) bool {
	return immut(t, ifaces, nil)
}

func immut(t types.Type, ifaces bool, seen []types.Type) bool {
	t = types.Unalias(t)
	if immutableNamed[namedPath(t)] {
		return true
	}
	if slices.Contains(seen, t) {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.UnsafePointer
	case *types.Signature:
		return true
	case *types.Interface:
		return ifaces
	case *types.Pointer:
		return immutableNamed[namedPath(u.Elem())]
	case *types.Struct:
		seen = append(seen, t)
		for f := range u.Fields() {
			if !immut(f.Type(), ifaces, seen) {
				return false
			}
		}
		return true
	case *types.Array:
		return immut(u.Elem(), ifaces, seen)
	case *types.Tuple:
		for v := range u.Variables() {
			if !immut(v.Type(), ifaces, seen) {
				return false
			}
		}
		return true
	}
	return false
}

// followable reports whether all memory reachable from a value of type t is
// visible to the flow analysis: no functions, interfaces, channels or
// synchronisation state in it.
func followable(t types.Type) bool { return follow(t, nil) }

func follow(t types.Type, seen []types.Type) bool {
	t = types.Unalias(t)
	name := namedPath(t)
	if immutableNamed[name] {
		return true
	}
	if strings.HasPrefix(name, "sync.") || strings.HasPrefix(name, "sync/atomic.") {
		return false
	}
	if slices.Contains(seen, t) {
		return true
	}
	seen = append(seen, t)
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.UnsafePointer
	case *types.Pointer:
		return follow(u.Elem(), seen)
	case *types.Slice:
		return follow(u.Elem(), seen)
	case *types.Array:
		return follow(u.Elem(), seen)
	case *types.Map:
		return follow(u.Key(), seen) && follow(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if !follow(f.Type(), seen) {
				return false
			}
		}
		return true
	}
	return false
}

// absValue describes what a variable's initialiser put in it.
type absValue uint8

const (
	absUnknown absValue = iota // may hold hidden mutable state
	absFresh                   // memory made by the initialiser; every change to it goes through the variable
	absConst                   // nothing in it can change
)

func (a absValue) String() string { return [...]string{"unknown", "fresh", "constant"}[a] }

func absByType(t types.Type) (absValue, string) {
	if _, ok := t.Underlying().(*types.Signature); ok {
		return absUnknown, "a function value that may hold state"
	}
	if immutable(t, false) && followable(t) {
		return absConst, "immutable type"
	}
	if followable(t) {
		return absFresh, "plain data"
	}
	return absUnknown, "type " + types.TypeString(t, func(p *types.Package) string { return p.Name() }) + " may hold hidden state"
}

func worse(a absValue, aw string, b absValue, bw string) (absValue, string) {
	if b < a {
		return b, bw
	}
	return a, aw
}

// absEval classifies the value of initialiser e of a variable of type t.
func (x *extractor) absEval(e ast.Expr, t types.Type) (absValue, string) {
	e = ast.Unparen(e)
	if tv, ok := x.info.Types[e]; ok && (tv.Value != nil || tv.IsNil()) {
		return absConst, "constant"
	}
	et := x.info.TypeOf(e)
	switch e := e.(type) {
	case *ast.FuncLit:
		return absConst, "function"
	case *ast.Ident:
		return x.absObject(x.info.Uses[e], et)
	case *ast.SelectorExpr:
		if sel := x.info.Selections[e]; sel != nil {
			if sel.Kind() == types.MethodVal {
				if immutable(sel.Recv(), false) {
					return absConst, "method of an immutable value"
				}
				return absUnknown, "method value bound to " + sel.Recv().String()
			}
			if sel.Kind() == types.MethodExpr {
				return absConst, "function"
			}
			return absByType(et)
		}
		return x.absObject(x.info.Uses[e.Sel], et)
	case *ast.CompositeLit:
		return x.absComposite(e, et)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if lit, ok := ast.Unparen(e.X).(*ast.CompositeLit); ok {
				a, why := x.absComposite(lit, x.info.TypeOf(lit))
				if s, ok := x.info.TypeOf(lit).Underlying().(*types.Struct); ok && s.NumFields() == 0 {
					return absConst, "pointer to an empty struct"
				}
				return worse(absFresh, "pointer to a literal", a, why)
			}
			return absUnknown, "pointer to another variable"
		}
		return absByType(et)
	case *ast.CallExpr:
		if tv, ok := x.info.Types[e.Fun]; ok && tv.IsType() {
			if _, ok := et.Underlying().(*types.Slice); ok {
				if b, ok := x.info.TypeOf(e.Args[0]).Underlying().(*types.Basic); ok && b.Info()&types.IsString != 0 {
					return absFresh, "plain data"
				}
			}
			return x.absEval(e.Args[0], et)
		}
		if f := x.staticCallee(e); f != nil && f.Pkg() != nil {
			switch name := f.FullName(); name {
			case "errors.New":
				return absConst, "error value"
			case "fmt.Errorf":
				for _, a := range e.Args {
					if v, why := x.absEval(a, x.info.TypeOf(a)); v != absConst {
						return v, why
					}
				}
				return absConst, "error value"
			}
		}
		return absByType(et)
	}
	return absByType(et)
}

func (x *extractor) absObject(obj types.Object, t types.Type) (absValue, string) {
	switch obj := obj.(type) {
	case *types.Func:
		return absConst, "function"
	case *types.Var:
		if e := x.initExpr[obj]; e != nil {
			delete(x.initExpr, obj) // an initialiser cannot depend on itself, but a broken program might
			defer func() { x.initExpr[obj] = e }()
			return x.absEval(e, t)
		}
		if u := x.l.byPath[obj.Pkg().Path()]; u != nil && u.std() && types.Identical(t, types.Universe.Lookup("error").Type()) {
			return absConst, "error value"
		}
	}
	return absByType(t)
}

func (x *extractor) absComposite(lit *ast.CompositeLit, t types.Type) (absValue, string) {
	res, why := absConst, "literal without references"
	switch t.Underlying().(type) {
	case *types.Slice, *types.Map:
		res, why = absFresh, "literal"
	}
	if name := namedPath(t); strings.HasPrefix(name, "sync.") || strings.HasPrefix(name, "sync/atomic.") {
		return absUnknown, name
	}
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if _, isStruct := t.Underlying().(*types.Struct); !isStruct {
				a, w := x.absEval(kv.Key, x.info.TypeOf(kv.Key))
				res, why = worse(res, why, a, w)
			}
			el = kv.Value
		}
		var a absValue
		var w string
		if inner, ok := ast.Unparen(el).(*ast.CompositeLit); ok {
			it := x.info.TypeOf(inner)
			if p, ok := it.Underlying().(*types.Pointer); ok { // elided &T in a map or slice of pointers
				a, w = x.absComposite(inner, p.Elem())
				a, w = worse(absFresh, "pointer to a literal", a, w)
			} else {
				a, w = x.absComposite(inner, it)
			}
		} else {
			a, w = x.absEval(el, x.info.TypeOf(el))
		}
		// A mutable value behind an interface leaves the reach of the flow
		// analysis, which treats interface elements as finished values.
		if a == absFresh {
			if slot := elementSlot(t, el, lit, x.info); slot != nil && types.IsInterface(slot) {
				a, w = absUnknown, "mutable value behind an interface"
			}
		}
		res, why = worse(res, why, a, w)
	}
	return res, why
}

// elementSlot returns the declared type of the place el is stored in.
func elementSlot(t types.Type, el ast.Expr, lit *ast.CompositeLit, info *types.Info) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return u.Elem()
	case *types.Array:
		return u.Elem()
	case *types.Map:
		return u.Elem()
	case *types.Struct:
		for i, e := range lit.Elts {
			if e == el {
				return u.Field(i).Type()
			}
			if kv, ok := e.(*ast.KeyValueExpr); ok && kv.Value == el {
				if f, ok := info.Uses[kv.Key.(*ast.Ident)].(*types.Var); ok {
					return f.Type()
				}
			}
		}
	}
	return nil
}

// typeSource renders t as source for the package's generated file, writing
// packages as «path». It reports a type that the package cannot name.
func (x *extractor) typeSource(t types.Type) (src string, pkgs []string, opaque string) {
	seen := map[string]bool{}
	src = types.TypeString(t, func(p *types.Package) string {
		if p == x.pkg {
			return ""
		}
		seen[p.Path()] = true
		return "«" + p.Path() + "»"
	})
	for p := range seen {
		pkgs = append(pkgs, p)
	}
	slices.Sort(pkgs)
	return src, pkgs, x.unnameable(t, map[types.Type]bool{})
}

func (x *extractor) unnameable(t types.Type, seen map[types.Type]bool) string {
	if seen[t] {
		return ""
	}
	seen[t] = true
	obj := func(o *types.TypeName) string {
		if o.Pkg() == nil {
			return ""
		}
		if o.Pkg() != x.pkg && !o.Exported() {
			return "unexported type " + o.Pkg().Path() + "." + o.Name()
		}
		if o.Parent() != o.Pkg().Scope() {
			return "local type " + o.Name()
		}
		return ""
	}
	args := func(l *types.TypeList) string {
		for a := range l.Types() {
			if s := x.unnameable(a, seen); s != "" {
				return s
			}
		}
		return ""
	}
	switch t := t.(type) {
	case *types.Alias:
		if s := obj(t.Obj()); s != "" {
			return s
		}
		return args(t.TypeArgs())
	case *types.Named:
		if s := obj(t.Obj()); s != "" {
			return s
		}
		return args(t.TypeArgs())
	case *types.Basic:
		if x.pkg.Scope().Lookup(t.Name()) != nil {
			return "type " + t.Name() + " is redeclared in the package"
		}
	case *types.Pointer:
		return x.unnameable(t.Elem(), seen)
	case *types.Slice:
		return x.unnameable(t.Elem(), seen)
	case *types.Array:
		return x.unnameable(t.Elem(), seen)
	case *types.Chan:
		return x.unnameable(t.Elem(), seen)
	case *types.Map:
		if s := x.unnameable(t.Key(), seen); s != "" {
			return s
		}
		return x.unnameable(t.Elem(), seen)
	case *types.Signature:
		if s := x.unnameable(t.Params(), seen); s != "" {
			return s
		}
		return x.unnameable(t.Results(), seen)
	case *types.Tuple:
		for v := range t.Variables() {
			if s := x.unnameable(v.Type(), seen); s != "" {
				return s
			}
		}
	case *types.Struct:
		for f := range t.Fields() {
			if !f.Exported() && f.Pkg() != x.pkg {
				return "struct with unexported field " + f.Name() + " of " + f.Pkg().Path()
			}
			if s := x.unnameable(f.Type(), seen); s != "" {
				return s
			}
		}
	case *types.Interface:
		for m := range t.ExplicitMethods() {
			if !m.Exported() && m.Pkg() != x.pkg {
				return "interface with unexported method " + m.Name() + " of " + m.Pkg().Path()
			}
			if s := x.unnameable(m.Type(), seen); s != "" {
				return s
			}
		}
		for e := range t.EmbeddedTypes() {
			if s := x.unnameable(e, seen); s != "" {
				return s
			}
		}
	}
	return ""
}

func (u *unit) std() bool {
	first, _, _ := strings.Cut(u.path, "/")
	return !strings.Contains(first, ".") && !u.inRepo
}
