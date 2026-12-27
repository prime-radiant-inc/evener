package repoaudit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// testHygieneCounts holds how many sites of each load-sensitive test pattern a
// tree's test files contain. Each pattern is a shape past flakes shared, and
// each is held at its pin by a testHygieneRule below.
type testHygieneCounts struct {
	realSleep int
	fuzzHome  int
	errorText int
}

// countTestHygieneSites parses every test file under root and counts the
// sites of every pattern. testdata is pruned: its files are fixtures, not
// tests the build runs.
func countTestHygieneSites(root string) (testHygieneCounts, error) {
	var counts testHygieneCounts
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil // the root itself is never pruned; SkipDir here ends the walk
			}
			name := d.Name()
			if name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}
		counts.add(file)
		return nil
	})
	return counts, err
}

// add counts the sites in one parsed test file.
func (c *testHygieneCounts) add(file *ast.File) {
	timeAlias, _ := importedAs(file, "time")
	c.realSleep += realSleepsOutsideBubbles(file, timeAlias)
	for _, body := range fuzzTargetBodies(file) {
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
	stringsAlias, importsStrings := importedAs(file, "strings")
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if importsStrings && len(n.Args) > 0 && isStringFunction(n, stringsAlias) && matchesErrorText(n.Args[0]) {
				c.errorText++
			}
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				break
			}
			literal, text := n.X, n.Y
			if !isStringLiteralExpr(literal) {
				literal, text = n.Y, n.X
			}
			if isStringLiteralExpr(literal) && matchesErrorText(text) {
				c.errorText++
			}
		}
		return true
	})
}

// errorTextFunctions are the strings functions that match a hardcoded phrase
// against the text passed first; isStringFunction names one of them through
// the local strings package name.
// realSleepsOutsideBubbles counts, in file, the wall-clock waits that run on
// the real clock: every realSleepSites position outside the bodies
// testing/synctest runs on its virtual clock.
func realSleepsOutsideBubbles(file *ast.File, timeAlias string) int {
	inBubble := map[token.Pos]bool{}
	for _, bubble := range synctestBubbles(file) {
		for _, site := range realSleepSites(bubble.Body, timeAlias) {
			inBubble[site] = true
		}
	}
	outside := 0
	for _, site := range realSleepSites(file, timeAlias) {
		if !inBubble[site] {
			outside++
		}
	}
	return outside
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

// synctestBubbles returns the function literals that testing/synctest runs on
// its virtual clock: the bodies passed to synctest.Test and synctest.Run.
func synctestBubbles(file *ast.File) []*ast.FuncLit {
	alias, ok := importedAs(file, "testing/synctest")
	if !ok {
		return nil
	}
	var bubbles []*ast.FuncLit
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); !ok || id.Name != alias || (sel.Sel.Name != "Test" && sel.Sel.Name != "Run") {
			return true
		}
		for _, arg := range call.Args {
			if lit, ok := arg.(*ast.FuncLit); ok {
				bubbles = append(bubbles, lit)
			}
		}
		return true
	})
	return bubbles
}

// fuzzTargetBodies returns the function literals a testing.F runs once per
// fuzz iteration: the bodies passed to Fuzz.
func fuzzTargetBodies(file *ast.File) []*ast.FuncLit {
	var bodies []*ast.FuncLit
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Fuzz" {
			return true
		}
		for _, arg := range call.Args {
			if lit, ok := arg.(*ast.FuncLit); ok {
				bodies = append(bodies, lit)
			}
		}
		return true
	})
	return bodies
}

// matchesErrorText reports whether e reads an error's prose or a command's
// captured output: a zero-argument Error() call, or a field or method whose
// name ends in output (Output, CombinedOutput, output).
func matchesErrorText(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(n.Args) == 0 {
				found = true
			}
		case *ast.SelectorExpr:
			if strings.HasSuffix(strings.ToLower(n.Sel.Name), "output") {
				found = true
			}
		}
		return !found
	})
	return found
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
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == stringsAlias && errorTextFunctions[sel.Sel.Name]
}

// isStringLiteralExpr reports whether e is a string literal.
func isStringLiteralExpr(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING
}

// isStringLiteral reports whether e is the string literal value.
func isStringLiteral(e ast.Expr, value string) bool {
	if !isStringLiteralExpr(e) {
		return false
	}
	unquoted, err := strconv.Unquote(e.(*ast.BasicLit).Value)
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

// check counts the test files of the repository in the working directory
// against the pin.
func (r testHygieneRule) check(a *audit) {
	counts, err := countTestHygieneSites(".")
	if err != nil {
		a.Fatalf("count test hygiene sites: %v", err)
	}
	r.report(a, r.count(counts))
}

// realSleepRatchet holds the wall-clock waits in tests that run on the real
// clock. Such a wait makes the outcome depend on machine load: the wait is
// long enough for the code under test, or the test fails (#166, #9063).
// testing/synctest runs a wait on a virtual clock that costs nothing. The
// count cannot follow a call into a helper, so a real wait in a helper a
// bubble calls is counted like any other.
var realSleepRatchet = testHygieneRule{
	what:   "waits on the wall clock in tests outside a synctest bubble",
	pinned: 228,
	advice: "Run the wait on testing/synctest's virtual clock, in a synctest.Test or synctest.Run body, or wait on the event the code under test produces.",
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

// errorTextRatchet holds the assertions that match a hardcoded phrase against
// an error's prose or a command's captured output: strings.Contains, HasPrefix,
// HasSuffix or EqualFold over it, or a comparison of it with a string literal.
// The phrase is not a contract:
// the next rewording breaks the test while the behavior holds, and a test
// written against the message stops checking the behavior (docs/developing-evener/
// testing.md, "Copy Is Not a Test Oracle"; #6550).
var errorTextRatchet = testHygieneRule{
	what:   "hardcoded-string matches over error text or captured output in tests",
	pinned: 1897,
	advice: "Assert a structured identity instead: errors.Is or errors.As against the sentinel or typed error, or the status code or field the message carries.",
	count:  func(c testHygieneCounts) int { return c.errorText },
}
