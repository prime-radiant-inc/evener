package globals

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
)

// flow is what happens to the memory behind one expression. The kinds are
// ordered: a larger kind is a stronger objection to sharing.
type flow struct {
	kind   useKind
	why    string
	deps   []string // flow nodes that must only read, for useCond
	direct bool     // the objection is to the variable's own storage, not to memory it refers to
}

var readOnly = &flow{}

func bad(kind useKind, why string) *flow { return &flow{kind: kind, why: why} }

func join(a, b *flow) *flow {
	switch {
	case a.kind > useCond || b.kind > useCond:
		if b.kind > a.kind {
			return b
		}
		return a
	case len(a.deps) == 0:
		return b
	case len(b.deps) == 0:
		return a
	}
	deps := append(append([]string(nil), a.deps...), b.deps...)
	return &flow{kind: useCond, deps: deps}
}

// step is the state of a walk from a use of a variable up through the
// expressions around it.
type step struct {
	global bool // the expression so far denotes the package-level variable's own storage
	inside bool // the path went through a field, element or pointer, so interfaces hold finished values
	deref  bool // the path went through a pointer, map or slice, so assignments reach shared memory
}

// climb follows the value of the expression at cur, of type t, to the places
// where it ends up, and reports the strongest objection it meets.
func (x *extractor) climb(cur inspector.Cursor, t types.Type, st step) *flow {
	// owned reports whether storing to the current expression changes tracked
	// memory, as opposed to a local copy of it.
	owned := func() bool { return st.global || st.deref }
	bad := func(kind useKind, why string) *flow { return &flow{kind: kind, why: why, direct: st.global} }
	first := true
	for {
		parent := cur.Parent()
		k, idx := cur.ParentEdge()
		pn := parent.Node()

		// Uses that write to the expression or take its address.
		switch k {
		case edge.AssignStmt_Lhs, edge.IncDecStmt_X, edge.RangeStmt_Key, edge.RangeStmt_Value:
			if first && st.global {
				return bad(useAssign, x.at(pn))
			}
			if owned() {
				return bad(useContent, x.at(pn))
			}
			return readOnly
		case edge.UnaryExpr_X:
			switch pn.(*ast.UnaryExpr).Op {
			case token.AND:
				if _, isLit := cur.Node().(*ast.CompositeLit); isLit {
					cur, first = parent, false
					continue
				}
				return bad(useAddr, x.at(pn))
			case token.ARROW:
				return bad(useContent, "channel receive at "+x.at(pn))
			}
			return readOnly
		case edge.SendStmt_Chan:
			return bad(useContent, "channel send at "+x.at(pn))
		case edge.ParenExpr_X:
			cur = parent
			continue
		case edge.SelectorExpr_Sel:
			cur = parent
			continue
		case edge.SelectorExpr_X:
			sel := x.info.Selections[pn.(*ast.SelectorExpr)]
			if sel == nil {
				return bad(useEscape, x.at(pn))
			}
			_, isPtr := t.Underlying().(*types.Pointer)
			if sel.Kind() == types.FieldVal {
				st.inside = true
				st.deref = st.deref || isPtr || sel.Indirect()
				t, cur, first = sel.Type(), parent, false
				continue
			}
			return x.methodUse(parent, sel, t, st, isPtr)
		case edge.SliceExpr_X:
			if _, isArray := t.Underlying().(*types.Array); isArray {
				if st.global {
					return bad(useAddr, "by slicing the array at "+x.at(pn))
				}
				st.deref = true
			}
			t, cur, first = x.info.TypeOf(pn.(ast.Expr)), parent, false
			st.inside = true
			continue
		case edge.IndexExpr_X:
			if _, isFunc := t.Underlying().(*types.Signature); isFunc {
				cur = parent
				continue
			}
			switch t.Underlying().(type) {
			case *types.Array:
			case *types.Basic:
				return readOnly
			default:
				st.deref = true
			}
			t, cur, first = elemType(t), parent, false
			st.inside = true
			if t == nil {
				return bad(useEscape, x.at(pn))
			}
			continue
		case edge.StarExpr_X:
			st.deref, st.inside = true, true
			t, cur, first = x.info.TypeOf(pn.(ast.Expr)), parent, false
			continue
		}

		// A plain read of something that cannot be changed through the copy.
		if immutable(t, st.inside) {
			return readOnly
		}

		// The value, with its references, goes somewhere.
		switch k {
		case edge.BinaryExpr_X, edge.BinaryExpr_Y, edge.SwitchStmt_Tag, edge.CaseClause_List, edge.ExprStmt_X,
			edge.IfStmt_Cond, edge.ForStmt_Cond:
			return readOnly
		case edge.TypeAssertExpr_X:
			pt := x.info.TypeOf(pn.(ast.Expr))
			if tup, ok := pt.(*types.Tuple); ok {
				pt = tup.At(0).Type()
			}
			if pn.(*ast.TypeAssertExpr).Type == nil {
				return bad(useEscape, "type switch at "+x.at(pn))
			}
			t, cur, first = pt, parent, false
			st.inside = false
			continue
		case edge.RangeStmt_X:
			rs := pn.(*ast.RangeStmt)
			res := readOnly
			key, elem := rangeTypes(t)
			if key == nil && elem == nil {
				return bad(useEscape, "range over "+t.String())
			}
			if rs.Key != nil && key != nil {
				res = join(res, x.storeInto(rs.Key, key, true, pn))
			}
			if rs.Value != nil && elem != nil {
				res = join(res, x.storeInto(rs.Value, elem, true, pn))
			}
			return res
		case edge.AssignStmt_Rhs:
			as := pn.(*ast.AssignStmt)
			if len(as.Lhs) == len(as.Rhs) {
				return x.storeInto(as.Lhs[idx], t, st.inside, pn)
			}
			return x.storeTuple(as.Lhs, t, pn)
		case edge.ValueSpec_Values:
			if x.fn == nil {
				return bad(useEscape, "stored in another variable at "+x.at(pn))
			}
			vs := pn.(*ast.ValueSpec)
			var lhs []ast.Expr
			for _, n := range vs.Names {
				lhs = append(lhs, n)
			}
			if len(vs.Names) == len(vs.Values) {
				return x.storeInto(lhs[idx], t, st.inside, pn)
			}
			return x.storeTuple(lhs, t, pn)
		case edge.ReturnStmt_Results:
			return x.returned(parent, pn)
		case edge.CallExpr_Fun:
			return readOnly
		case edge.CallExpr_Args:
			call := pn.(*ast.CallExpr)
			if tv, ok := x.info.Types[call.Fun]; ok && tv.IsType() { // conversion
				t, cur, first = tv.Type, parent, false
				st.inside, st.global = false, false
				continue
			}
			f, next := x.argument(call, idx, t, st)
			if next == nil {
				return f
			}
			t, cur, first = next, parent, false
			st = step{deref: true}
			continue
		}
		return bad(useEscape, x.at(pn))
	}
}

func (x *extractor) at(n ast.Node) string { return x.posString(n.Pos()) }

func elemType(t types.Type) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return u.Elem()
	case *types.Array:
		return u.Elem()
	case *types.Map:
		return u.Elem()
	case *types.Pointer:
		if a, ok := u.Elem().Underlying().(*types.Array); ok {
			return a.Elem()
		}
	}
	return nil
}

func rangeTypes(t types.Type) (key, elem types.Type) {
	if m, ok := t.Underlying().(*types.Map); ok {
		return m.Key(), m.Elem()
	}
	if e := elemType(t); e != nil {
		return types.Typ[types.Int], e
	}
	return nil, nil
}

// storeInto follows a value of type t that is stored in lhs. inside says that
// the value was an element of tracked memory rather than all of it.
func (x *extractor) storeInto(lhs ast.Expr, t types.Type, inside bool, at ast.Node) *flow {
	if immutable(t, inside) {
		return readOnly
	}
	id, ok := ast.Unparen(lhs).(*ast.Ident)
	if !ok {
		return bad(useEscape, "stored at "+x.at(at))
	}
	if id.Name == "_" {
		return readOnly
	}
	v, _ := x.info.Defs[id].(*types.Var)
	if v == nil {
		v, _ = x.info.Uses[id].(*types.Var)
	}
	if v == nil || isGlobal(v) || x.fn == nil {
		return bad(useEscape, "stored at "+x.at(at))
	}
	return x.localFlow(v)
}

func (x *extractor) storeTuple(lhs []ast.Expr, t types.Type, at ast.Node) *flow {
	tup, ok := t.(*types.Tuple)
	if !ok { // v, ok := m[k]
		return x.storeInto(lhs[0], t, true, at)
	}
	res := readOnly
	for i, l := range lhs {
		res = join(res, x.storeInto(l, tup.At(i).Type(), false, at))
	}
	return res
}

// localFlow joins what happens to every use of a local variable or parameter.
func (x *extractor) localFlow(v *types.Var) *flow {
	if f := x.fn.memo[v]; f != nil {
		return f
	}
	x.fn.memo[v] = readOnly // a cycle adds no objection of its own
	res := readOnly
	if x.fn.results[v] {
		res = x.returnFlow()
	}
	for _, c := range x.fn.uses[v] {
		res = join(res, x.climb(c, v.Type(), step{}))
	}
	x.fn.memo[v] = res
	return res
}

func (x *extractor) returnFlow() *flow {
	if x.fn == nil || x.fn.sig.Recv() != nil || x.fn.isInit {
		return bad(useEscape, "returned from "+x.inFunc())
	}
	return &flow{kind: useCond, deps: []string{retNode(x.fn.id)}}
}

func (x *extractor) returned(ret inspector.Cursor, at ast.Node) *flow {
	for c := range ret.Enclosing((*ast.FuncLit)(nil), (*ast.FuncDecl)(nil)) {
		if _, ok := c.Node().(*ast.FuncLit); ok {
			return bad(useEscape, "returned from a function literal at "+x.at(at))
		}
		break
	}
	return x.returnFlow()
}

// methodUse handles e.M where M is a method.
func (x *extractor) methodUse(selCur inspector.Cursor, sel *types.Selection, t types.Type, st step, isPtr bool) *flow {
	f := sel.Obj().(*types.Func)
	at := x.at(selCur.Node())
	recvT := t
	if p, ok := t.Underlying().(*types.Pointer); ok {
		recvT = p.Elem()
	}
	if immutableNamed[namedPath(recvT)] || immutableNamed[namedPath(t)] {
		if mutatingMethods[f.Name()] {
			return bad(useContent, "calls "+f.Name()+" at "+at)
		}
		return readOnly
	}
	if types.IsInterface(t) {
		if st.inside {
			return readOnly // absEval keeps mutable values out of interface elements
		}
		return bad(useEscape, "interface method "+f.Name()+" called at "+at)
	}
	sig := f.Signature()
	recv := sig.Recv()
	if recv == nil {
		return bad(useEscape, at)
	}
	_, ptrRecv := recv.Type().Underlying().(*types.Pointer)
	if types.IsInterface(recv.Type()) {
		return bad(useEscape, "interface method "+f.Name()+" called at "+at)
	}
	if ptrRecv && !isPtr && !sel.Indirect() {
		if st.global || st.deref || !immutable(t, st.inside) {
			return &flow{kind: useAddr, why: "by calling pointer method " + f.Name() + " at " + at, direct: st.global}
		}
		return readOnly // a method on a local copy without references
	}
	if !ptrRecv && immutable(recv.Type(), st.inside) {
		return readOnly
	}
	if u := x.l.byPath[f.Pkg().Path()]; u != nil && u.scan {
		if k, _ := selCur.ParentEdge(); k != edge.CallExpr_Fun {
			return bad(useEscape, "method value "+f.Name()+" at "+at)
		}
		res := &flow{kind: useCond, deps: []string{paramNode(f.Origin().FullName(), -1)}}
		return res
	}
	return bad(useEscape, "method "+f.FullName()+" called at "+at)
}

// argument handles a tracked value passed as argument i of a call. When next is
// not nil the call's result may alias the value and has that type.
func (x *extractor) argument(call *ast.CallExpr, i int, t types.Type, st step) (res *flow, next types.Type) {
	at := x.at(call)
	fun := ast.Unparen(call.Fun)
	if tv, ok := x.info.Types[fun]; ok && tv.IsBuiltin() {
		name := ""
		switch f := fun.(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			name = f.Sel.Name
		}
		switch name {
		case "len", "cap", "print", "println", "min", "max":
			return readOnly, nil
		case "copy":
			if i == 1 {
				if e := elemType(t); e != nil && immutable(e, true) {
					return readOnly, nil
				}
				return bad(useEscape, "copied at "+at), nil
			}
		case "append":
			if i > 0 {
				if call.Ellipsis.IsValid() {
					if e := elemType(t); e != nil && immutable(e, true) {
						return readOnly, nil
					}
				}
				return nil, x.info.TypeOf(call)
			}
		case "panic":
			return bad(useEscape, "panics with it at "+at), nil
		}
		return bad(useContent, name+" at "+at), nil
	}
	f := x.staticCallee(call)
	if f == nil || f.Pkg() == nil {
		return bad(useEscape, "passed to a dynamic call at "+at), nil
	}
	name := f.FullName()
	switch readOnlyFunc(f) {
	case argFresh:
		return readOnly, nil
	case argShallow:
		if e := elemType(t); e != nil && immutable(e, true) {
			return readOnly, nil
		}
		return bad(useEscape, "elements copied by "+name+" at "+at), nil
	case argAlias:
		if rt := x.info.TypeOf(call); !immutable(rt, false) {
			if _, ok := rt.(*types.Tuple); !ok {
				return nil, rt
			}
			return bad(useEscape, "passed to "+name+" at "+at), nil
		}
		return readOnly, nil
	}
	u := x.l.byPath[f.Pkg().Path()]
	if u == nil || !u.scan {
		return bad(useEscape, "passed to "+name+" at "+at), nil
	}
	n := f.Signature().Params().Len()
	if f.Signature().Variadic() && i >= n-1 {
		i = n - 1
	}
	return &flow{kind: useCond, deps: []string{paramNode(name, i)}}, nil
}

// staticCallee returns the function or concrete method a call invokes, or nil
// for calls through interfaces and function values.
func (x *extractor) staticCallee(call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(f.X)
	}
	switch f := fun.(type) {
	case *ast.Ident:
		fn, _ := x.info.Uses[f].(*types.Func)
		if fn != nil {
			return fn.Origin()
		}
	case *ast.SelectorExpr:
		fn, _ := x.info.Uses[f.Sel].(*types.Func)
		if fn == nil {
			return nil
		}
		if r := fn.Signature().Recv(); r != nil && types.IsInterface(r.Type()) {
			return nil
		}
		if sel := x.info.Selections[f]; sel != nil && types.IsInterface(sel.Recv()) {
			return nil
		}
		return fn.Origin()
	}
	return nil
}

// refs collects what evaluating the code at cur touches. With lazy set, cur is
// a variable's initialiser, and function values that it only stores are not
// evaluated: their bodies run later, in whichever process calls them.
func (x *extractor) refs(cur inspector.Cursor, lazy bool) refSet {
	vars, funcs, impure := map[string]bool{}, map[string]bool{}, map[string]bool{}
	called := func(c inspector.Cursor) bool {
		if !lazy {
			return true
		}
		for c.Index() != cur.Index() {
			k, _ := c.ParentEdge()
			p := c.Parent()
			if call, ok := p.Node().(*ast.CallExpr); ok {
				if tv := x.info.Types[call.Fun]; !tv.IsType() || k == edge.CallExpr_Fun {
					return true
				}
			}
			c = p
		}
		return false
	}
	types_ := []ast.Node{(*ast.Ident)(nil), (*ast.CallExpr)(nil), (*ast.FuncLit)(nil), (*ast.GoStmt)(nil),
		(*ast.SendStmt)(nil), (*ast.SelectStmt)(nil), (*ast.UnaryExpr)(nil)}
	cur.Inspect(types_, func(c inspector.Cursor) bool {
		switch n := c.Node().(type) {
		case *ast.FuncLit:
			return called(c)
		case *ast.GoStmt:
			impure["starts a goroutine"] = true
		case *ast.SendStmt, *ast.SelectStmt:
			impure["uses a channel"] = true
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				impure["uses a channel"] = true
			}
		case *ast.CallExpr:
			if tv := x.info.Types[n.Fun]; tv.IsType() || tv.IsBuiltin() {
				return true
			}
			if f, ok := n.Fun.(*ast.Ident); ok && f.Name == "__ccgo_fp" {
				return false // code translated from C takes a function's address, without calling it
			}
			if _, ok := ast.Unparen(n.Fun).(*ast.FuncLit); ok {
				return true
			}
			if x.staticCallee(n) == nil && !pureDynamic(x, n) {
				impure["dynamic call at "+x.at(n)] = true
			}
		case *ast.Ident:
			switch obj := x.info.Uses[n].(type) {
			case *types.Var:
				if !isGlobal(obj) {
					return true
				}
				if x.tracked(obj) {
					vars[varID(obj)] = true
				} else if !pureVar(obj) {
					impure["reads "+varID(obj)] = true
				}
			case *types.Func:
				if obj.Pkg() == nil || !called(c) {
					return true
				}
				obj = obj.Origin()
				if r := obj.Signature().Recv(); r != nil && types.IsInterface(r.Type()) {
					return true // the call itself is classified above
				}
				if pureFunc(obj) {
					return true
				}
				if u := x.l.byPath[obj.Pkg().Path()]; u != nil && u.scan {
					funcs[obj.FullName()] = true
				} else {
					impure["calls "+obj.FullName()] = true
				}
			}
		}
		return true
	})
	return refSet{Vars: sortedKeys(vars), Funcs: sortedKeys(funcs), Impure: sortedKeys(impure)}
}

// findLiterals finds the local variables whose every value is a function
// literal. A call through one runs code that is in sight.
func (x *extractor) findLiterals(files []*ast.File) {
	x.literals = map[*types.Var]bool{}
	local := func(e ast.Expr) *types.Var {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return nil
		}
		v, _ := x.info.ObjectOf(id).(*types.Var)
		if v == nil || isGlobal(v) {
			return nil
		}
		if _, ok := v.Type().Underlying().(*types.Signature); !ok {
			return nil
		}
		return v
	}
	other := map[*types.Var]bool{}
	assign := func(lhs, rhs []ast.Expr) {
		for i, e := range lhs {
			v := local(e)
			if v == nil {
				continue
			}
			if len(rhs) != len(lhs) {
				other[v] = true
			} else if _, ok := ast.Unparen(rhs[i]).(*ast.FuncLit); !ok {
				other[v] = true
			}
			x.literals[v] = true
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				assign(n.Lhs, n.Rhs)
			case *ast.RangeStmt:
				assign([]ast.Expr{n.Key, n.Value}, nil)
			case *ast.ValueSpec:
				if len(n.Values) > 0 {
					names := make([]ast.Expr, len(n.Names))
					for i := range n.Names {
						names[i] = n.Names[i]
					}
					assign(names, n.Values)
				}
			case *ast.UnaryExpr:
				if v := local(n.X); n.Op == token.AND && v != nil {
					other[v] = true
				}
			case *ast.FuncType:
				for _, list := range []*ast.FieldList{n.Params, n.Results} {
					if list == nil {
						continue
					}
					for _, field := range list.List {
						for _, name := range field.Names {
							if v := local(name); v != nil {
								other[v] = true
							}
						}
					}
				}
			}
			return true
		})
	}
	for v := range other {
		delete(x.literals, v)
	}
}

// pureDynamic recognises calls of local function literals, whose code counts
// where it stands, and interface calls that every implementation answers from
// its own value.
func pureDynamic(x *extractor, call *ast.CallExpr) bool {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		v, _ := x.info.Uses[id].(*types.Var)
		return v != nil && x.literals[v]
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if f, ok := x.info.Uses[sel.Sel].(*types.Func); ok && f.Pkg() == nil && f.Name() == "Error" {
		return true
	}
	return namedPath(x.info.TypeOf(sel.X)) == "reflect.Type"
}
