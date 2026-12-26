package globals

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
)

// pkgFacts is everything the whole-program phases need to know about one
// package. It is a pure function of the package's sources and of the API of
// its imports, so it is cached under their hash; no syntax tree or type
// information is needed after it exists.
//
// Variables are named "import/path.Name", functions by types.Func.FullName and
// init functions "import/path.init#N".
type pkgFacts struct {
	Vars      []varFact
	Inits     []initFact // initialisers of package-level variables, in Go's initialisation order
	InitFuncs []initFuncFact
	Funcs     []funcFact
	Uses      []useFact  // uses of package-level variables that are not plain reads
	Flows     []flowFact // parameters and results whose referenced memory is not only read
	Decls     []declFact
	Sites     []siteFact
	Consts    []constFact
	StdUses   []stdUseFact
	AsmRefs   []string   // names referenced from the package's assembly
	Linknames []string   // variables or functions that //go:linkname directives connect, with their package
	Offers    []siteFact // directives that only allow other packages to connect
	DotVars   []string   // variables reached through a dot import
	HasSimG   string     // a declaration that collides with a generated name
}

type varFact struct {
	Name     string
	File     int
	Line     int
	Type     string // source form; other packages appear as «path»
	TypePkgs []string
	Opaque   string // non-empty when the type cannot be written in this package
	Short    string // type as shown in the report
	Embed    bool
	HasInit  bool
	Value    absValue
	ValueWhy string
	IsBytes  bool // a []byte, which go:embed variables must copy

	Followable bool // see followable
}

type initFact struct {
	Vars   []string // names on the left-hand side; "_" for blank
	File   int
	Line   int
	RhsOff int // offset of the initialiser expression, which identifies its declaration
	Refs   refSet
}

type initFuncFact struct {
	File    int
	Line    int
	NameOff int
	ID      string
}

// refSet is what evaluating a piece of code can touch directly.
type refSet struct {
	Vars   []string
	Funcs  []string
	Impure []string // reasons why the result may differ between processes
}

type funcFact struct {
	ID   string
	Body bool
	Refs refSet
}

type useKind uint8

const (
	useRead   useKind = iota
	useCond           // a read as long as the listed flows only read
	useEscape         // a reference to the contents reaches code that is not followed
	useContent
	useAddr
	useAssign
)

func (k useKind) String() string {
	return [...]string{"read", "conditional read", "reference escapes", "contents mutated", "address taken", "assigned"}[k]
}

type useFact struct {
	Var    string
	Kind   useKind
	Why    string
	Pos    string // file:line, relative to the package directory
	In     string // enclosing function
	InInit string // set when the use is directly inside this package's init function
	Deps   []string
}

type flowFact struct {
	Node string
	Bad  string
	Deps []string
}

type valueSpan struct{ Pos, End int }

type specFact struct {
	Pos, End         int
	Names            []string
	NamePos          []int
	TypePos, TypeEnd int // -1 without a type
	Values           []valueSpan
	Embed            bool
}

type declFact struct {
	File           int
	TokPos         int
	Lparen, Rparen int // -1 outside a group
	Specs          []specFact
}

type siteFact struct {
	File int
	Off  int
	Var  string
}

// constFact is a constant expression, such as len of an array variable, that
// stops being constant once the variable is reached through a call.
type constFact struct {
	File     int
	Pos, End int
	Text     string
	Vars     []string
	Keep     string // qualified variable that keeps the file's import in use
}

type stdUseFact struct {
	Name string
	Pos  string
	In   string
}

type extractor struct {
	l    *loader
	u    *unit
	pkg  *types.Package
	fset *token.FileSet
	info *types.Info
	out  *pkgFacts

	initExpr map[*types.Var]ast.Expr // initialisers of the package's own variables
	literals map[*types.Var]bool     // local variables that only ever hold function literals
	fileIdx  int
	fileBase int
	fn       *funcCtx
}

type funcCtx struct {
	id      string
	isInit  bool
	sig     *types.Signature
	decl    *ast.FuncDecl
	uses    map[*types.Var][]inspector.Cursor
	memo    map[*types.Var]*flow
	results map[*types.Var]bool
}

func extractFacts(l *loader, u *unit, pkg *types.Package, fset *token.FileSet, files []*ast.File, info *types.Info) (*pkgFacts, error) {
	x := &extractor{l: l, u: u, pkg: pkg, fset: fset, info: info, out: &pkgFacts{}, initExpr: map[*types.Var]ast.Expr{}}
	for _, init := range info.InitOrder {
		if len(init.Lhs) == 1 {
			x.initExpr[init.Lhs[0]] = init.Rhs
		}
	}
	if u.rewrite {
		for _, n := range []string{accessorName, structName} {
			if o := pkg.Scope().Lookup(n); o != nil {
				x.out.HasSimG = n
			}
		}
	}
	x.findLiterals(files)
	initCount := 0
	for i, f := range files {
		x.fileIdx = i
		x.fileBase = fset.File(f.FileStart).Base()
		x.directives(f)
		in := inspector.New([]*ast.File{f})
		fileCur, _ := in.Root().FirstChild()
		for d := range fileCur.Children() {
			switch decl := d.Node().(type) {
			case *ast.FuncDecl:
				x.funcDecl(d, decl, &initCount)
			case *ast.GenDecl:
				x.genDecl(d, decl)
			}
		}
	}
	x.initOrder(files)
	if err := x.asmRefs(); err != nil {
		return nil, err
	}
	return x.out, nil
}

func (x *extractor) off(p token.Pos) int { return int(p) - x.fileBase }

func (x *extractor) posString(p token.Pos) string {
	pos := x.fset.PositionFor(p, false)
	return fmt.Sprintf("%s:%d", filepath.Base(pos.Filename), pos.Line)
}

func varID(v *types.Var) string { return v.Pkg().Path() + "." + v.Name() }

// globalVar returns the package-level variable that id uses, or nil.
func (x *extractor) globalVar(id *ast.Ident) *types.Var {
	v, ok := x.info.Uses[id].(*types.Var)
	if !ok || !isGlobal(v) {
		return nil
	}
	return v
}

func isGlobal(v *types.Var) bool {
	return !v.IsField() && v.Pkg() != nil && v.Pkg().Scope().Lookup(v.Name()) == v
}

// tracked reports whether a variable's package is being rewritten.
func (x *extractor) tracked(v *types.Var) bool {
	u := x.l.byPath[v.Pkg().Path()]
	return u != nil && u.rewrite
}

var linknameRE = regexp.MustCompile(`^//go:linkname\s+(\S+)(?:\s+(\S+))?`)

func (x *extractor) directives(f *ast.File) {
	for _, g := range f.Comments {
		for _, c := range g.List {
			if m := linknameRE.FindStringSubmatch(c.Text); m != nil {
				if m[2] == "" {
					x.out.Offers = append(x.out.Offers, siteFact{x.fileIdx, x.off(c.Pos()), x.u.path + "." + m[1]})
				} else {
					x.out.Linknames = append(x.out.Linknames, x.u.path+"."+m[1], m[2])
				}
			}
		}
	}
}

var asmSymRE = regexp.MustCompile(`·([\pL_][\pL\pN_]*)\b`)

func (x *extractor) asmRefs() error {
	seen := map[string]bool{}
	for _, f := range x.u.asm {
		data, err := x.l.read(f)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		for _, m := range asmSymRE.FindAllSubmatch(data, -1) {
			seen[string(m[1])] = true
		}
	}
	x.out.AsmRefs = sortedKeys(seen)
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (x *extractor) funcDecl(cur inspector.Cursor, decl *ast.FuncDecl, initCount *int) {
	obj, _ := x.info.Defs[decl.Name].(*types.Func)
	if obj == nil {
		return
	}
	fn := &funcCtx{
		id:   obj.FullName(),
		sig:  obj.Signature(),
		decl: decl,
		uses: map[*types.Var][]inspector.Cursor{},
		memo: map[*types.Var]*flow{},
	}
	if decl.Recv == nil && decl.Name.Name == "init" {
		fn.isInit = true
		fn.id = fmt.Sprintf("%s.init#%d", x.u.path, *initCount)
		*initCount++
		x.out.InitFuncs = append(x.out.InitFuncs, initFuncFact{
			File:    x.fileIdx,
			Line:    x.fset.PositionFor(decl.Pos(), false).Line,
			NameOff: x.off(decl.Name.Pos()),
			ID:      fn.id,
		})
	}
	fact := funcFact{ID: fn.id, Body: decl.Body != nil}
	if decl.Body != nil {
		x.fn = fn
		x.collect(cur)
		fact.Refs = x.refs(cur, false)
		x.paramFlows(fn)
		x.fn = nil
	}
	x.out.Funcs = append(x.out.Funcs, fact)
}

// collect records every identifier under cur: variable sites and uses, function
// values, results of calls, and constant expressions over variables.
func (x *extractor) collect(cur inspector.Cursor) {
	fn := x.fn
	if fn != nil {
		for c := range cur.Preorder((*ast.Ident)(nil)) {
			id := c.Node().(*ast.Ident)
			if v, ok := x.info.Uses[id].(*types.Var); ok && !v.IsField() && !isGlobal(v) {
				fn.uses[v] = append(fn.uses[v], c)
			}
		}
		fn.results = map[*types.Var]bool{}
		for v := range fn.sig.Results().Variables() {
			fn.results[v] = true
		}
	}
	for c := range cur.Preorder((*ast.Ident)(nil), (*ast.CallExpr)(nil)) {
		switch n := c.Node().(type) {
		case *ast.Ident:
			switch obj := x.info.Uses[n].(type) {
			case *types.Var:
				if isGlobal(obj) {
					x.varSite(c, n, obj)
				}
			case *types.Func:
				x.funcSite(c, n, obj)
			}
		case *ast.CallExpr:
			x.constCall(c, n)
		}
	}
}

func (x *extractor) inFunc() string {
	if x.fn == nil {
		return ""
	}
	return strings.TrimPrefix(x.fn.id, x.u.path+".")
}

func (x *extractor) varSite(c inspector.Cursor, id *ast.Ident, v *types.Var) {
	if name := v.Pkg().Path() + "." + v.Name(); watchedStd[name] != "" && !x.u.std() {
		x.out.StdUses = append(x.out.StdUses, stdUseFact{name, x.posString(id.Pos()), x.inFunc()})
	}
	if !x.tracked(v) {
		return
	}
	ref := varID(v)
	x.out.Sites = append(x.out.Sites, siteFact{x.fileIdx, x.off(id.Pos()), ref})
	if v.Pkg() != x.pkg {
		if k, _ := c.ParentEdge(); k != edge.SelectorExpr_Sel {
			x.out.DotVars = append(x.out.DotVars, ref)
		}
	}
	expr := c
	if k, _ := c.ParentEdge(); k == edge.SelectorExpr_Sel {
		expr = c.Parent()
	}
	f := x.climb(expr, v.Type(), step{global: true})
	if f.kind == useRead {
		return
	}
	if f.kind > useEscape && !f.direct {
		f = bad(useEscape, f.kind.String()+": "+f.why)
	}
	use := useFact{Var: ref, Kind: f.kind, Why: f.why, Pos: x.posString(id.Pos()), In: x.inFunc(), Deps: f.deps}
	if x.fn != nil && x.fn.isInit && v.Pkg() == x.pkg {
		use.InInit = x.fn.id
	}
	x.out.Uses = append(x.out.Uses, use)
}

// funcSite records where a function is used as a value, which hides its call
// sites, and what happens to the results of direct calls.
func (x *extractor) funcSite(c inspector.Cursor, id *ast.Ident, f *types.Func) {
	f = f.Origin()
	if f.Pkg() == nil {
		return
	}
	name := f.FullName()
	if watchedStd[name] != "" && !x.u.std() {
		x.out.StdUses = append(x.out.StdUses, stdUseFact{name, x.posString(id.Pos()), x.inFunc()})
	}
	u := x.l.byPath[f.Pkg().Path()]
	if u == nil || !u.scan || f.Signature().Recv() != nil {
		return
	}
	hasRef := false
	for r := range f.Signature().Results().Variables() {
		if !immutable(r.Type(), true) {
			hasRef = true
		}
	}
	if !hasRef {
		return
	}
	expr := c
	if k, _ := c.ParentEdge(); k == edge.SelectorExpr_Sel {
		expr = c.Parent()
	}
	for {
		k, _ := expr.ParentEdge()
		if k == edge.ParenExpr_X || k == edge.IndexExpr_X || k == edge.IndexListExpr_X {
			expr = expr.Parent()
			continue
		}
		if k != edge.CallExpr_Fun {
			x.addFlow(retNode(name), &flow{kind: useEscape, why: "function used as a value at " + x.posString(id.Pos())})
			return
		}
		break
	}
	call := expr.Parent()
	res := x.climb(call, x.info.TypeOf(call.Node().(*ast.CallExpr)), step{})
	x.addFlow(retNode(name), res)
}

func (x *extractor) addFlow(node string, f *flow) {
	switch f.kind {
	case useRead:
	case useCond:
		x.out.Flows = append(x.out.Flows, flowFact{Node: node, Deps: f.deps})
	default:
		x.out.Flows = append(x.out.Flows, flowFact{Node: node, Bad: f.kind.String() + ": " + f.why})
	}
}

func (x *extractor) constCall(c inspector.Cursor, call *ast.CallExpr) {
	tv, ok := x.info.Types[call]
	if !ok || tv.Value == nil {
		return
	}
	var refs []string
	keep := ""
	for ic := range c.Preorder((*ast.Ident)(nil)) {
		v := x.globalVar(ic.Node().(*ast.Ident))
		if v == nil || !x.tracked(v) {
			continue
		}
		refs = append(refs, varID(v))
		if sel, ok := ic.Parent().Node().(*ast.SelectorExpr); ok && v.Pkg() != x.pkg {
			keep = sel.X.(*ast.Ident).Name + "."
		}
	}
	if refs == nil {
		return
	}
	x.out.Consts = append(x.out.Consts, constFact{
		File: x.fileIdx, Pos: x.off(call.Pos()), End: x.off(call.End()),
		Text: fmt.Sprintf("%s(%s)", types.TypeString(tv.Type, nil), tv.Value.ExactString()),
		Vars: refs, Keep: keep,
	})
}

func (x *extractor) paramFlows(fn *funcCtx) {
	add := func(i int, v *types.Var) {
		if v.Name() == "" || v.Name() == "_" || immutable(v.Type(), false) {
			return
		}
		x.addFlow(paramNode(fn.id, i), x.localFlow(v))
	}
	if r := fn.sig.Recv(); r != nil {
		add(-1, r)
	}
	for i := range fn.sig.Params().Len() {
		add(i, fn.sig.Params().At(i))
	}
}

func paramNode(fn string, i int) string {
	if i < 0 {
		return fn + "#recv"
	}
	return fmt.Sprintf("%s#%d", fn, i)
}

func retNode(fn string) string { return fn + "#ret" }

func (x *extractor) genDecl(cur inspector.Cursor, decl *ast.GenDecl) {
	x.collect(cur)
	if decl.Tok != token.VAR || !x.u.rewrite {
		return
	}
	d := declFact{File: x.fileIdx, TokPos: x.off(decl.TokPos), Lparen: -1, Rparen: -1}
	if decl.Lparen.IsValid() {
		d.Lparen, d.Rparen = x.off(decl.Lparen), x.off(decl.Rparen)
	}
	for _, s := range decl.Specs {
		spec := s.(*ast.ValueSpec)
		sf := specFact{Pos: x.off(spec.Pos()), End: x.off(spec.End()), TypePos: -1, TypeEnd: -1}
		if spec.Type != nil {
			sf.TypePos, sf.TypeEnd = x.off(spec.Type.Pos()), x.off(spec.Type.End())
		}
		for _, v := range spec.Values {
			sf.Values = append(sf.Values, valueSpan{x.off(v.Pos()), x.off(v.End())})
		}
		sf.Embed = hasEmbed(spec.Doc) || (!decl.Lparen.IsValid() && hasEmbed(decl.Doc))
		for i, name := range spec.Names {
			sf.Names = append(sf.Names, name.Name)
			sf.NamePos = append(sf.NamePos, x.off(name.Pos()))
			if name.Name == "_" {
				continue
			}
			v := x.info.Defs[name].(*types.Var)
			vf := varFact{
				Name:    name.Name,
				File:    x.fileIdx,
				Line:    x.fset.PositionFor(name.Pos(), false).Line,
				Embed:   sf.Embed,
				HasInit: len(spec.Values) > 0,
				Short:   types.TypeString(v.Type(), types.RelativeTo(x.pkg)),

				Followable: followable(v.Type()),
			}
			if s, ok := v.Type().Underlying().(*types.Slice); ok && types.Identical(s.Elem(), types.Typ[types.Byte]) {
				vf.IsBytes = true
			}
			vf.Type, vf.TypePkgs, vf.Opaque = x.typeSource(v.Type())
			switch {
			case sf.Embed:
				vf.Value, vf.ValueWhy = absFresh, "embedded file"
			case len(spec.Values) == 0:
				vf.Value, vf.ValueWhy = absConst, "zero value"
			case len(spec.Values) == len(spec.Names):
				vf.Value, vf.ValueWhy = x.absEval(spec.Values[i], v.Type())
			default:
				vf.Value, vf.ValueWhy = absByType(v.Type())
			}
			x.out.Vars = append(x.out.Vars, vf)
		}
		d.Specs = append(d.Specs, sf)
	}
	x.out.Decls = append(x.out.Decls, d)
}

func hasEmbed(g *ast.CommentGroup) bool {
	if g == nil {
		return false
	}
	for _, c := range g.List {
		if strings.HasPrefix(c.Text, "//go:embed") {
			return true
		}
	}
	return false
}

// initOrder records the package's variable initialisers in the order in which
// a new process runs them.
func (x *extractor) initOrder(files []*ast.File) {
	if !x.u.rewrite {
		return
	}
	in := inspector.New(files)
	fileOf := map[string]int{}
	for i, f := range x.u.files {
		fileOf[f] = i
	}
	for _, init := range x.info.InitOrder {
		pos := x.fset.PositionFor(init.Rhs.Pos(), false)
		f := initFact{
			File:   fileOf[pos.Filename],
			Line:   pos.Line,
			RhsOff: int(init.Rhs.Pos()) - x.fset.File(init.Rhs.Pos()).Base(),
		}
		for _, v := range init.Lhs {
			f.Vars = append(f.Vars, v.Name())
		}
		if cur, ok := in.Root().FindNode(init.Rhs); ok {
			f.Refs = x.refs(cur, true)
		} else {
			f.Refs.Impure = []string{"initialiser not found"}
		}
		x.out.Inits = append(x.out.Inits, f)
	}
}
