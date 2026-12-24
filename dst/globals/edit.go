package globals

import (
	"fmt"
	"sort"
	"strings"
)

// edit replaces data[pos:end] with text.
type edit struct {
	pos, end int
	text     string
}

type editor struct {
	data  []byte
	edits []edit
}

// replace replaces data[pos:end], keeping the number of lines: every newline
// that disappears with the old text is put back after the new text.
func (e *editor) replace(pos, end int, text string) {
	missing := strings.Count(string(e.data[pos:end]), "\n") - strings.Count(text, "\n")
	if missing > 0 {
		text += strings.Repeat("\n", missing)
	}
	e.edits = append(e.edits, edit{pos, end, text})
}

// replaceAfter is replace with the kept newlines before the new text, for text
// that must not end a line.
func (e *editor) replaceAfter(pos, end int, text string) {
	n := strings.Count(string(e.data[pos:end]), "\n") - strings.Count(text, "\n")
	e.edits = append(e.edits, edit{pos, end, strings.Repeat("\n", max(n, 0)) + text})
}

func (e *editor) insert(pos int, text string) { e.edits = append(e.edits, edit{pos, pos, text}) }

func (e *editor) apply() ([]byte, error) {
	sort.SliceStable(e.edits, func(i, j int) bool { return e.edits[i].pos < e.edits[j].pos })
	var out []byte
	last := 0
	for _, ed := range e.edits {
		if ed.pos < last {
			return nil, fmt.Errorf("overlapping edits at offset %d", ed.pos)
		}
		out = append(out, e.data[last:ed.pos]...)
		out = append(out, ed.text...)
		last = ed.end
	}
	return append(out, e.data[last:]...), nil
}

// rewriteUnit produces the rewritten files of one package: a map from file
// index to contents, and the generated file, if any.
func (l *loader) rewriteUnit(u *unit, c *classification, slot int) (map[int][]byte, []byte, error) {
	f := u.facts
	editors := map[int]*editor{}
	open := func(file int) (*editor, error) {
		if e := editors[file]; e != nil {
			return e, nil
		}
		data, err := l.read(u.files[file])
		if err != nil {
			return nil, err
		}
		e := &editor{data: data}
		editors[file] = e
		return e, nil
	}
	tail := map[int]map[string]bool{} // file -> declarations to append
	addTail := func(file int, text string) {
		if tail[file] == nil {
			tail[file] = map[string]bool{}
		}
		tail[file][text] = true
	}

	for _, v := range f.DotVars {
		if _, ok := c.perNode[v]; ok {
			return nil, nil, fmt.Errorf("uses %s through a dot import, which is not supported", v)
		}
	}

	// Constant expressions that would stop being constant.
	type span struct{ pos, end int }
	replaced := map[int][]span{}
	for _, k := range f.Consts {
		per := false
		for _, v := range k.Vars {
			if _, ok := c.perNode[v]; ok {
				per = true
			}
		}
		if !per {
			continue
		}
		inner := false
		for _, s := range replaced[k.File] {
			inner = inner || (k.Pos >= s.pos && k.End <= s.end)
		}
		if inner {
			continue
		}
		e, err := open(k.File)
		if err != nil {
			return nil, nil, err
		}
		e.replace(k.Pos, k.End, k.Text)
		replaced[k.File] = append(replaced[k.File], span{k.Pos, k.End})
		if k.Keep != "" {
			addTail(k.File, "var _ = "+k.Keep+accessorName)
		}
	}

	// Uses. Inserting the accessor before the identifier gives the same
	// addressable operand, so every form of use keeps its meaning.
	for _, s := range f.Sites {
		if _, ok := c.perNode[s.Var]; !ok {
			continue
		}
		skip := false
		for _, r := range replaced[s.File] {
			skip = skip || (s.Off >= r.pos && s.Off < r.end)
		}
		if skip {
			continue
		}
		e, err := open(s.File)
		if err != nil {
			return nil, nil, err
		}
		e.insert(s.Off, accessorName+"().")
	}

	if slot < 0 {
		return finish(editors, tail, nil)
	}

	for _, o := range f.Offers {
		if _, ok := c.perNode[o.Var]; !ok {
			continue
		}
		e, err := open(o.File)
		if err != nil {
			return nil, nil, err
		}
		e.insert(o.Off+len("//"), " ") // no longer a directive
	}

	per := func(name string) bool {
		_, ok := c.perNode[u.path+"."+name]
		return ok
	}
	blankRuns := map[[2]int]bool{}
	for i := range f.Inits {
		in := &f.Inits[i]
		if _, ok := c.blank[in]; ok {
			blankRuns[[2]int{in.File, in.RhsOff}] = true
		}
	}

	isBytes := map[string]bool{}
	for i := range f.Vars {
		isBytes[f.Vars[i].Name] = f.Vars[i].IsBytes
	}

	// Declarations. fnOf maps an initialiser to its generated function.
	fnOf := map[[2]int]string{}
	counter := 0
	for _, d := range f.Decls {
		affected := false
		specPer := make([]bool, len(d.Specs))
		for i, s := range d.Specs {
			for _, n := range s.Names {
				if n != "_" && per(n) {
					specPer[i] = true
				}
			}
			for _, v := range s.Values {
				if blankRuns[[2]int{d.File, v.Pos}] {
					specPer[i] = true
				}
			}
			affected = affected || specPer[i]
		}
		if !affected {
			continue
		}
		e, err := open(d.File)
		if err != nil {
			return nil, nil, err
		}
		if d.Lparen >= 0 {
			e.replace(d.TokPos, d.Lparen+1, "")
			e.replace(d.Rparen, d.Rparen+1, "")
		}
		for i := range d.Specs {
			s := &d.Specs[i]
			start := d.TokPos
			if d.Lparen >= 0 {
				start = s.Pos
			}
			if !specPer[i] {
				if d.Lparen >= 0 {
					e.insert(s.Pos, "var ")
				}
				continue
			}
			if err := rewriteSpec(e, d, s, start, isBytes[s.Names[0]], fnOf, &counter); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", u.files[d.File], err)
			}
		}
	}

	// init functions that belong to the node.
	var initCalls []string
	for i, fn := range f.InitFuncs {
		if _, ok := c.inits[fn.ID]; !ok {
			continue
		}
		e, err := open(fn.File)
		if err != nil {
			return nil, nil, err
		}
		name := fmt.Sprintf("simInitFunc_%d", i)
		e.replace(fn.NameOff, fn.NameOff+len("init"), name)
		initCalls = append(initCalls, name)
	}

	gen, err := generateFile(u, f, c, slot, fnOf, initCalls)
	if err != nil {
		return nil, nil, err
	}
	return finish(editors, tail, gen)
}

func finish(editors map[int]*editor, tail map[int]map[string]bool, gen []byte) (map[int][]byte, []byte, error) {
	out := map[int][]byte{}
	for file, e := range editors {
		data, err := e.apply()
		if err != nil {
			return nil, nil, err
		}
		for _, t := range sortedKeys(tail[file]) {
			data = append(data, "\n"+t+"\n"...)
		}
		out[file] = data
	}
	return out, gen, nil
}

// rewriteSpec turns one variable specification into the functions that
// initialise its variables for the current node, on the same lines. The type
// expression stays in place in a blank declaration, which keeps the file's
// imports in use. bytes says that the first variable is a []byte.
func rewriteSpec(e *editor, d declFact, s *specFact, start int, bytes bool, fnOf map[[2]int]string, counter *int) error {
	allBlank := true
	for _, n := range s.Names {
		allBlank = allBlank && n == "_"
	}
	if s.Embed {
		// The compiler only fills package-level variables: keep the original
		// under another name and copy it for each node.
		name := s.Names[0]
		if d.Lparen >= 0 {
			e.insert(s.Pos, "var ")
		}
		e.insert(s.NamePos[0], "simEmbed_")
		fn := "simInit_" + name
		copied := "simEmbed_" + name
		if bytes {
			copied = "append([]byte(nil), " + copied + "...)"
		}
		e.insert(s.End, fmt.Sprintf("; func %s() { %s().%s = %s }", fn, accessorName, name, copied))
		fnOf[[2]int{d.File, s.NamePos[0]}] = fn
		return nil
	}
	if allBlank {
		fn := fmt.Sprintf("simInitBlank_%d", *counter)
		*counter++
		if d.Lparen >= 0 {
			e.insert(s.Pos, "func "+fn+"() { var ")
		} else {
			e.insert(start, "func "+fn+"() { ")
		}
		e.insert(s.End, " }")
		for _, v := range s.Values {
			fnOf[[2]int{d.File, v.Pos}] = fn // one function runs them all
		}
		return nil
	}
	target := func(name string) string {
		if name == "_" {
			return "_"
		}
		return accessorName + "()." + name
	}
	prefix := ""
	from := start
	if s.TypePos >= 0 {
		e.replaceAfter(start, s.TypePos, "var _ ")
		from = s.TypeEnd
		prefix = "; "
	}
	if len(s.Values) == 0 {
		return nil
	}
	if len(s.Values) == 1 {
		fn := "simInit_" + s.Names[0]
		if len(s.Names) > 1 {
			fn = fmt.Sprintf("simInitMulti_%d", *counter)
			*counter++
		}
		var lhs []string
		for _, n := range s.Names {
			lhs = append(lhs, target(n))
		}
		e.replace(from, s.Values[0].Pos, fmt.Sprintf("%sfunc %s() { %s = ", prefix, fn, strings.Join(lhs, ", ")))
		e.insert(s.Values[0].End, " }")
		fnOf[[2]int{d.File, s.Values[0].Pos}] = fn
		return nil
	}
	for i, v := range s.Values {
		name := s.Names[i]
		fn := "simInit_" + name
		if name == "_" {
			fn = fmt.Sprintf("simInitBlank_%d", *counter)
			*counter++
		}
		e.replace(from, v.Pos, fmt.Sprintf("%sfunc %s() { %s = ", prefix, fn, target(name)))
		e.insert(v.End, " }")
		fnOf[[2]int{d.File, v.Pos}] = fn
		from, prefix = v.End, "; "
	}
	return nil
}

func generateFile(u *unit, f *pkgFacts, c *classification, slot int, fnOf map[[2]int]string, initCalls []string) ([]byte, error) {
	var vars []*varFact
	pkgs := map[string]string{}
	for i := range f.Vars {
		v := &f.Vars[i]
		if _, ok := c.perNode[u.path+"."+v.Name]; !ok {
			continue
		}
		if v.Opaque != "" {
			return nil, fmt.Errorf("%s.%s: cannot name its type: %s", u.path, v.Name, v.Opaque)
		}
		vars = append(vars, v)
		for _, p := range v.TypePkgs {
			pkgs[p] = ""
		}
	}
	sort.Slice(vars, func(i, j int) bool { return vars[i].Name < vars[j].Name })
	b := &strings.Builder{}
	fmt.Fprintf(b, "// Code generated by dstglobals. DO NOT EDIT.\n\npackage %s\n\nimport (\n\t\"unsafe\"\n\n\t%q\n", u.name, registryPath)
	importOf := map[string]string{} // package path -> path as this package imports it
	for ip, d := range u.imports {
		importOf[d.path] = ip
	}
	for i, p := range sortedKeys(pkgs) {
		pkgs[p] = fmt.Sprintf("simpkg%d", i)
		ip := p
		if s, ok := importOf[p]; ok {
			ip = s
		}
		fmt.Fprintf(b, "\t%s %q\n", pkgs[p], ip)
	}
	b.WriteString(")\n\n")
	fmt.Fprintf(b, "// %s is one node's copy of this package's variables.\ntype %s struct {\n", structName, structName)
	source := func(v *varFact) string {
		src := v.Type
		for p, name := range pkgs {
			src = strings.ReplaceAll(src, "«"+p+"»", name)
		}
		return src
	}
	for _, v := range vars {
		fmt.Fprintf(b, "\t%s %s\n", v.Name, source(v))
	}
	fmt.Fprintf(b, "}\n\n// %s returns the current node's variables.\nfunc %s() *%s { return (*%s)(%s.Get(%d)) }\n\n",
		accessorName, accessorName, structName, structName, registryPath, slot)
	fmt.Fprintf(b, "// %s gives the current node fresh variables and runs their initialisers\n// in the order of the language specification, then the package's init functions.\nfunc %s() {\n", initName, initName)
	fmt.Fprintf(b, "\t%s.Set(%d, unsafe.Pointer(new(%s)))\n", registryPath, slot, structName)
	called := map[string]bool{}
	call := func(fn string) {
		if fn != "" && !called[fn] {
			called[fn] = true
			fmt.Fprintf(b, "\t%s()\n", fn)
		}
	}
	for _, d := range f.Decls {
		for i := range d.Specs {
			if s := &d.Specs[i]; s.Embed {
				call(fnOf[[2]int{d.File, s.NamePos[0]}])
			}
		}
	}
	for i := range f.Inits {
		call(fnOf[[2]int{f.Inits[i].File, f.Inits[i].RhsOff}])
	}
	for _, n := range initCalls {
		call(n)
	}
	fmt.Fprintf(b, "}\n\nfunc init() {\n\t%s.Register(%s)\n\t%s()\n", registryPath, initName, initName)
	b.WriteString("}\n")
	return []byte(b.String()), nil
}

// registrySource is the generated standard-library package that holds every
// node's variables and knows every rewritten package's initialiser. Being a
// leaf below all of them, it can reach packages that the program's main package
// may not import.
func registrySource(simrt string) []byte {
	return fmt.Appendf(nil, `// Code generated by dstglobals. DO NOT EDIT.

// Package %[1]s holds the package-level variables of every node.
package %[1]s

import (
	simrt %[2]q
	"unsafe"
)

const maxNodes = 1 << 20

// table is one node's variables, one struct per rewritten package.
type table [%[3]d]unsafe.Pointer

var (
	tables [maxNodes]*table
	inits  []func()
)

func init() { tables[0] = new(table) }

// Get returns the current node's variables of one package.
func Get(slot int) unsafe.Pointer { return tables[simrt.Node()][slot] }

// Set stores the current node's variables of one package.
func Set(slot int, p unsafe.Pointer) { tables[simrt.Node()][slot] = p }

// Register adds a package's initialiser. Packages register from their init
// functions, so the list is in this binary's initialisation order:
// dependencies first.
func Register(f func()) { inits = append(inits, f) }

// InitAll gives the current node fresh package-level variables, as a new
// process would have them.
func InitAll() {
	tables[simrt.Node()] = new(table)
	for _, f := range inits {
		f()
	}
}

// Drop forgets the variables of a node that has ended.
func Drop(node int) { tables[node] = nil }
`, registryPath, simrt, maxSlots)
}

func rootSource(pkgName string) []byte {
	return fmt.Appendf(nil, `// Code generated by dstglobals. DO NOT EDIT.

package %[1]s

import %[2]q

// %[3]s gives the current node fresh package-level variables, as a new
// process would have them.
func %[3]s() { %[2]s.InitAll() }

var _ = %[3]s
`, pkgName, registryPath, rootFuncName)
}
