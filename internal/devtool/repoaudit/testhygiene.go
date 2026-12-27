package repoaudit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"

	"primeradiant.com/evener/internal/knobtable"
)

// testHygieneCounts holds how many sites of each load-sensitive test pattern a
// tree's test files contain. Each pattern is a shape past flakes shared, and
// each is held at its pin by a testHygieneRule below.
type testHygieneCounts struct {
	realSleep int
	fuzzHome  int
	errorText int
}

// countTestHygieneSites parses every test file git inventories under root
// and counts the sites of every pattern. The inventory is git's, so an
// ignored tree such as a reference checkout holds none of the repository's
// tests; testdata is left out too, as its files are fixtures rather than
// tests the build runs. Files are counted per directory with that
// directory's test functions indexed, so a bubble or fuzz target named by a
// helper in a sibling test file resolves to its body.
func countTestHygieneSites(root string) (testHygieneCounts, error) {
	rels, err := knobtable.RepoFiles(root, "*.go")
	if err != nil {
		return testHygieneCounts{}, err
	}
	pathsByDir := map[string][]string{}
	for _, rel := range rels {
		if !strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "/testdata/") {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		dir := filepath.Dir(path)
		pathsByDir[dir] = append(pathsByDir[dir], path)
	}
	var counts testHygieneCounts
	for _, paths := range pathsByDir {
		if err := counts.addTree(paths); err != nil {
			return testHygieneCounts{}, err
		}
	}
	return counts, nil
}

// testFiles is one directory's parsed test files with the functions they
// declare, indexed by name.
type testFiles struct {
	files []*ast.File
	funcs map[string]declaredFunc
}

// declaredFunc is a function one of a directory's test files declares, with
// the file that declares it: a body reached by name is read with that file's
// imports, not the caller's.
type declaredFunc struct {
	decl *ast.FuncDecl
	file *ast.File
}

// parseTestFiles parses the given files, which must share one directory, and
// indexes the functions they declare.
func parseTestFiles(paths []string) (testFiles, error) {
	// One file set for the directory: a bubble resolved from a sibling file is
	// matched to its sites by position, which must be unique across the files.
	fset := token.NewFileSet()
	tf := testFiles{funcs: map[string]declaredFunc{}}
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return testFiles{}, fmt.Errorf("parse %s: %w", path, err)
		}
		tf.files = append(tf.files, file)
		for _, decl := range file.Decls {
			// Methods are left out: a bare name passed to a bubble or a fuzz
			// target is a plain function, and a method of the same name would
			// resolve to the wrong body.
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				tf.funcs[fn.Name.Name] = declaredFunc{decl: fn, file: file}
			}
		}
	}
	return tf, nil
}

// addTree counts the sites in one directory's test files.
func (c *testHygieneCounts) addTree(paths []string) error {
	tf, err := parseTestFiles(paths)
	if err != nil {
		return err
	}
	// Bubbles are resolved per directory, so the positions they cover are
	// collected across all of its files before any file is counted.
	inBubble := map[token.Pos]bool{}
	for _, file := range tf.files {
		for _, bubble := range synctestBubbles(file, tf.funcs) {
			bubbleTimeAlias, _ := importedAs(bubble.file, "time")
			for _, site := range realSleepSites(bubble.body, bubbleTimeAlias) {
				inBubble[site] = true
			}
		}
	}
	for _, file := range tf.files {
		c.add(file, tf.funcs, inBubble)
	}
	return nil
}

// add counts the sites in one parsed test file; funcs are the functions its
// own package's test files declare, which a bubble or fuzz target may name
// instead of inlining its body.
func (c *testHygieneCounts) add(file *ast.File, funcs map[string]declaredFunc, inBubble map[token.Pos]bool) {
	timeAlias, _ := importedAs(file, "time")
	for _, site := range realSleepSites(file, timeAlias) {
		if !inBubble[site] {
			c.realSleep++
		}
	}
	for _, body := range fuzzTargetBodies(file, funcs) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Setenv" &&
				len(call.Args) > 0 && isStringLiteral(call.Args[0], "HOME") {
				c.fuzzHome++
			}
			return true
		})
	}
	stringsAlias, _ := importedAs(file, "strings")
	literalNames := boundNames(file, isStringLiteralText)
	captures := captureNames(file)
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if len(n.Args) > 1 && isStringFunction(n, stringsAlias) && matchesErrorText(n.Args[0], captures) &&
				isErrorTextMatch(n.Args[1], literalNames) {
				c.errorText++
			}
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				break
			}
			literal, text := n.X, n.Y
			if !isNonEmptyStringLiteral(literal) {
				literal, text = n.Y, n.X
			}
			if isNonEmptyStringLiteral(literal) && matchesErrorText(text, captures) {
				c.errorText++
			}
		}
		return true
	})
}

// realSleepSites returns the position of every wall-clock wait in n: a
// time.Sleep call, or a bare receive from time.After, which is the same wait
// in its other spelling. A receive inside a select is one arm of a deadline,
// not a wait, and stays out.
func realSleepSites(n ast.Node, timeAlias string) []token.Pos {
	// A select arm is an expression statement in the AST too, the same shape as
	// a bare receive; its communications are marked here so they stay out.
	arms := map[ast.Stmt]bool{}
	var sites []token.Pos
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CommClause:
			if n.Comm != nil {
				arms[n.Comm] = true
			}
		case *ast.CallExpr:
			if isPackageCall(n, timeAlias, "Sleep") {
				sites = append(sites, n.Pos())
			}
		case *ast.ExprStmt:
			if arms[n] {
				break
			}
			recv, ok := n.X.(*ast.UnaryExpr)
			if !ok || recv.Op != token.ARROW {
				break
			}
			if call, ok := recv.X.(*ast.CallExpr); ok && isPackageCall(call, timeAlias, "After") {
				sites = append(sites, call.Pos())
			}
		}
		return true
	})
	return sites
}

// calledBody is a function body a call passes as an argument, with the file
// that declares it.
type calledBody struct {
	body ast.Node
	file *ast.File
}

// passedBodies returns the bodies passed as arguments to each call in file
// whose callee satisfies match: an inlined function literal, or the plain
// function a bare name refers to among the directory's test files. A name
// declared elsewhere cannot be resolved and yields no body.
func passedBodies(file *ast.File, funcs map[string]declaredFunc, match func(*ast.SelectorExpr) bool) []calledBody {
	var bodies []calledBody
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !match(sel) {
			return true
		}
		for _, arg := range call.Args {
			switch arg := arg.(type) {
			case *ast.FuncLit:
				bodies = append(bodies, calledBody{body: arg.Body, file: file})
			case *ast.Ident:
				if fn, ok := funcs[arg.Name]; ok {
					bodies = append(bodies, calledBody{body: fn.decl.Body, file: fn.file})
				}
			}
		}
		return true
	})
	return bodies
}

// synctestBubbles returns the bodies that testing/synctest runs on its
// virtual clock: those passed to synctest.Test.
func synctestBubbles(file *ast.File, funcs map[string]declaredFunc) []calledBody {
	alias, ok := importedAs(file, "testing/synctest")
	if !ok {
		return nil
	}
	return passedBodies(file, funcs, func(sel *ast.SelectorExpr) bool {
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == alias && sel.Sel.Name == "Test"
	})
}

// fuzzTargetBodies returns the bodies a testing.F runs once per fuzz
// iteration: those passed to Fuzz.
func fuzzTargetBodies(file *ast.File, funcs map[string]declaredFunc) []ast.Node {
	var bodies []ast.Node
	for _, passed := range passedBodies(file, funcs, func(sel *ast.SelectorExpr) bool {
		return sel.Sel.Name == "Fuzz"
	}) {
		bodies = append(bodies, passed.body)
	}
	return bodies
}

// matchesErrorText reports whether e reads an error's prose or a command's
// captured output: a zero-argument Error() call, or a name the file assigns
// from a command capture's first result. A field that merely holds output
// data, such as a preserved fixture payload, is not a command's capture.
func matchesErrorText(e ast.Expr, captureNames map[string]bool) bool {
	found := false
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(n.Args) == 0 {
				found = true
			}
		case *ast.SelectorExpr:
			// Only the receiver is read: a field spelled like a capture's
			// name is not that capture.
			ast.Inspect(n.X, visit)
			return false
		case *ast.Ident:
			if captureNames[n.Name] {
				found = true
			}
		}
		return !found
	}
	ast.Inspect(e, visit)
	return found
}

// isCommandCapture reports whether e is an Output or CombinedOutput call,
// the two ways a test takes a command's text.
func isCommandCapture(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Output" || sel.Sel.Name == "CombinedOutput")
}

// importedAs returns the name the file's code uses for the package imported
// from path, and whether the file imports it at all. An aliased import hides
// the package from a check that matches on the default name.
func importedAs(file *ast.File, path string) (name string, ok bool) {
	for _, imp := range file.Imports {
		if strings.Trim(imp.Path.Value, `"`) != path {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name, true
		}
		return path[strings.LastIndex(path, "/")+1:], true
	}
	return "", false
}

// isPackageCall reports whether call invokes pkg.name through the local
// package name pkg.
func isPackageCall(call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg && sel.Sel.Name == name
}

var errorTextFunctions = map[string]bool{"Contains": true, "EqualFold": true, "HasPrefix": true, "HasSuffix": true}

func isStringFunction(call *ast.CallExpr, stringsAlias string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && errorTextFunctions[sel.Sel.Name] && isPackageCall(call, stringsAlias, sel.Sel.Name)
}

// isErrorTextMatch reports whether e is the phrase an assertion looks for: a
// string literal other than "", or a name the file binds to such a literal,
// the usual spelling of a phrase reused across a test. A name bound to a
// value built at runtime, such as a generated token, is not a phrase.
func isErrorTextMatch(e ast.Expr, literalNames map[string]bool) bool {
	if isNonEmptyStringLiteral(e) {
		return true
	}
	ident, ok := e.(*ast.Ident)
	return ok && literalNames[ident.Name]
}

// captureNames returns every name file assigns from the first of a
// command capture's two results, the shape exec.Cmd's Output and
// CombinedOutput are used in (`out, err := cmd.Output()`). A method named
// Output that returns one value is not a command's captured text.
func captureNames(file *ast.File) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 2 || len(assign.Rhs) != 1 || !isCommandCapture(assign.Rhs[0]) {
			return true
		}
		if ident, ok := assign.Lhs[0].(*ast.Ident); ok {
			names[ident.Name] = true
		}
		return true
	})
	return names
}

// boundNames returns every name file assigns or declares with a value that
// match accepts, paired with its value as Go pairs them. The names are
// file-wide rather than scope-wide, so a name bound to such a value anywhere
// in the file counts at every use of that name in it.
func boundNames(file *ast.File, match func(ast.Expr) bool) map[string]bool {
	names := map[string]bool{}
	bind := func(name, value ast.Expr) {
		ident, ok := name.(*ast.Ident)
		if ok && match(value) {
			names[ident.Name] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
				for i, lhs := range n.Lhs {
					if i < len(n.Rhs) {
						bind(lhs, n.Rhs[i])
					}
				}
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if i < len(n.Values) {
					bind(ast.Expr(name), n.Values[i])
				}
			}
		}
		return true
	})
	return names
}

// isStringLiteralText reports whether e is a string literal other than "",
// or a concatenation of such literals.
func isStringLiteralText(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BasicLit:
		return isNonEmptyStringLiteral(e)
	case *ast.BinaryExpr:
		return e.Op == token.ADD && isStringLiteralText(e.X) && isStringLiteralText(e.Y)
	}
	return false
}

// isNonEmptyStringLiteral reports whether e is a string literal other than
// "": comparing error or output text with "" asserts that nothing was
// produced, which is not a match against copy.
func isNonEmptyStringLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING || lit.Value == `""` {
		return false
	}
	return true
}

// isStringLiteral reports whether e is the string literal value.
func isStringLiteral(e ast.Expr, value string) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	unquoted, err := strconv.Unquote(lit.Value)
	return err == nil && unquoted == value
}

// testHygieneRule ratchets one pattern: the sites it counts, the exact number
// the repository's test files are pinned to, and what a site that cannot move
// should become. The count matters in both directions, as in
// recursiveDeleteAllowedLines: a new site fails until the pin is raised with
// its reason in the commit, and a removed site leaves slack that would admit a
// new one for free, so the pin comes down with it. A pin is a repository-wide
// total rather than a per-file count because these populations move with the
// test files themselves: the cleanup that splits and folds tests would
// otherwise carry a baseline edit for every file it touched.
type testHygieneRule struct {
	what   string
	pinned int
	advice string
	count  func(testHygieneCounts) int
}

// report records a finding when found has moved off the pin.
func (r testHygieneRule) report(a *audit, found int) {
	switch {
	case found > r.pinned:
		a.Errorf("%d %s, %d pinned. %s A site that cannot move is pinned by raising the count in "+
			"internal/devtool/repoaudit/testhygiene.go, with the reason in the commit.", found, r.what, r.pinned, r.advice)
	case found < r.pinned:
		a.Errorf("%d %s, %d pinned. Lower the pin in internal/devtool/repoaudit/testhygiene.go to the new count, "+
			"so the slack cannot admit a new site without review.", found, r.what, r.pinned)
	}
}

// testHygieneRatchets counts the repository's test files once and holds every
// rule to its pin.
func testHygieneRatchets(a *audit) {
	counts, err := countTestHygieneSites(".")
	if err != nil {
		a.Fatalf("count test hygiene sites: %v", err)
	}
	for _, rule := range testHygieneRules {
		rule.report(a, rule.count(counts))
	}
}

// realSleepRatchet holds the wall-clock waits in tests that run on the real
// clock. Such a wait makes the outcome depend on machine load: the wait is
// long enough for the code under test, or the test fails (#166, #9063).
// testing/synctest runs a wait on a virtual clock that costs nothing. A
// bubble's body may be inlined or named, and a name resolves to the function
// the same package's test files declare; a helper a bubble body calls is a
// call the count cannot follow, so a real wait in it is counted like any other.
var realSleepRatchet = testHygieneRule{
	what:   "waits on the wall clock in tests outside a synctest bubble",
	pinned: 226,
	advice: "Run the wait on testing/synctest's virtual clock, in a synctest.Test body, or wait on the event the code under test produces.",
	count:  func(c testHygieneCounts) int { return c.realSleep },
}

// fuzzHomeRatchet holds the fuzz target bodies that point HOME at a directory
// of their own. A fuzz target body runs once per seed and iteration, so each
// one forks a config home that the next iteration removes while a child go
// command started from it may still be writing (#1527, #1531). HOME is set
// once per test binary, or once per fuzz run outside the target body.
var fuzzHomeRatchet = testHygieneRule{
	what:   "HOME forks inside fuzz target bodies",
	pinned: 2,
	advice: "Set HOME once per test binary or per fuzz run, outside the target body, through the package's shared isolate helper.",
	count:  func(c testHygieneCounts) int { return c.fuzzHome },
}

// errorTextRatchet holds the assertions that match a string literal against
// an error's prose or a command's captured output (the bytes its Output or
// CombinedOutput call returned): strings.Contains, HasPrefix,
// HasSuffix or EqualFold with the literal as the match argument, or a
// comparison of it with a string literal. The match argument may also be a
// name the same file binds to a string literal. A value built at runtime, a
// table-driven field or a constant from another file is not resolved, so an
// assertion over those stays out of the count.
// The phrase is not a contract:
// the next rewording breaks the test while the behavior holds, and a test
// written against the message stops checking the behavior (docs/developing-evener/
// testing.md, "Copy Is Not a Test Oracle"; #6550).
var errorTextRatchet = testHygieneRule{
	what:   "hardcoded-string matches over error text or captured output in tests",
	pinned: 1125,
	advice: "Assert a structured identity instead: errors.Is or errors.As against the sentinel or typed error, or the status code or field the message carries.",
	count:  func(c testHygieneCounts) int { return c.errorText },
}

// testHygieneRules are the ratchets, in the order the run reports them.
var testHygieneRules = []testHygieneRule{realSleepRatchet, fuzzHomeRatchet, errorTextRatchet}
