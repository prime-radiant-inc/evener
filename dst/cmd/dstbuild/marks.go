package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/dst/hits"
)

// marks are the places of the changed program that count how often they run.
type marks []string

func (m *marks) add(place string) int {
	*m = append(*m, place)
	return len(*m) - 1
}

func (m *marks) write(work string) error {
	if len(*m) > hits.Most {
		return fmt.Errorf("%d places to mark, more than %d", len(*m), hits.Most)
	}
	b, err := json.Marshal(append([]string{}, *m...))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(work, "marks.json"), b, 0o644)
}

// change is one difference between two versions of a file: the lines from
// first to last are new, and removed stood in front of the line first. Without
// new lines, last is first-1.
type change struct {
	first, last    int
	removed, added string
}

// silent reports whether only comments or empty lines differ.
func (c change) silent() bool {
	for line := range strings.Lines(c.removed + c.added) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "* ") && !strings.HasPrefix(line, "/*") && line != "*" && line != "*/" {
			return false
		}
	}
	return true
}

var hunk = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

func changes(before, after string) ([]change, error) {
	out, err := exec.CommandContext(context.Background(), "diff", "-U0", before, after).Output()
	if exit := new(exec.ExitError); err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, err
	}
	var list []change
	for line := range strings.Lines(string(out)) {
		if m := hunk.FindStringSubmatch(line); m != nil {
			first, _ := strconv.Atoi(m[1])
			n := 1
			if m[2] != "" {
				n, _ = strconv.Atoi(m[2])
			}
			if n == 0 {
				first++ // it names the line in front
			}
			list = append(list, change{first: first, last: first + n - 1})
		} else if len(list) > 0 && line[0] == '-' {
			list[len(list)-1].removed += line[1:]
		} else if len(list) > 0 && line[0] == '+' {
			list[len(list)-1].added += line[1:]
		}
	}
	return slices.DeleteFunc(list, change.silent), nil
}

// markClients does the same to TypeScript files of the client programs.
// before and after have the same keys, the names in the repository.
func (m *marks) markClients(before, after map[string]string) error {
	type edit struct {
		First int `json:"first"`
		Last  int `json:"last"`
	}
	type file struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		Changes []edit `json:"changes"`
	}
	var files []file
	for _, name := range slices.Sorted(maps.Keys(after)) {
		list, err := changes(before[name], after[name])
		if err != nil {
			return err
		}
		f := file{Name: name, Path: after[name]}
		for _, c := range list {
			f.Changes = append(f.Changes, edit{c.first, c.last})
		}
		if len(list) > 0 {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil
	}
	b, err := json.Marshal(map[string]any{"first": len(*m), "files": files})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), "node", "dst/clients/lib/marks.mjs")
	cmd.Stdin, cmd.Stderr = bytes.NewReader(b), os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("marks in the clients: %w", err)
	}
	var places []string
	if err := json.Unmarshal(out, &places); err != nil {
		return err
	}
	*m = append(*m, places...)
	return nil
}

type insertion struct {
	at   int
	text string
}

// markGo puts counters into a Go file at what has changed. They stand on the
// lines of the code they count, so that no line gets another number.
func (m *marks) markGo(name, before, after string) error {
	list, err := changes(before, after)
	if err != nil || len(list) == 0 {
		return err
	}
	src, err := os.ReadFile(after)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, after, src, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	g := goMarker{marks: m, name: name, file: file, fset: fset}
	for _, c := range list {
		g.mark(c)
	}
	if len(g.put) == 0 {
		return nil
	}
	g.insert(file.Name.End(), `; import dsthits "primeradiant.com/evener/dst/hits"`)
	slices.SortStableFunc(g.put, func(a, b insertion) int { return cmp.Compare(a.at, b.at) })
	var out bytes.Buffer
	from := 0
	for _, x := range g.put {
		out.Write(src[from:x.at])
		out.WriteString(x.text)
		from = x.at
	}
	out.Write(src[from:])
	return os.WriteFile(after, out.Bytes(), 0o644)
}

type goMarker struct {
	*marks
	name string
	file *ast.File
	fset *token.FileSet
	put  []insertion
}

func (g *goMarker) line(p token.Pos) int { return g.fset.Position(p).Line }

func (g *goMarker) insert(at token.Pos, text string) {
	g.put = append(g.put, insertion{g.fset.Position(at).Offset, text})
}

// count puts a counter in front of whatever stands at a position.
func (g *goMarker) count(at token.Pos, line int, what string) {
	g.insert(at, fmt.Sprintf("dsthits.At(%d); ", g.add(strings.TrimSpace(fmt.Sprintf("%s:%d %s", g.name, line, what)))))
}

// block is a list of statements and the position behind its last one.
type block struct {
	from, end token.Pos
	list      []ast.Stmt
}

func (g *goMarker) blocks() []block {
	var out []block
	ast.Inspect(g.file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BlockStmt:
			if len(n.List) == 0 || !isClause(n.List[0]) {
				out = append(out, block{n.Lbrace, n.Rbrace, n.List})
			}
		case *ast.CaseClause:
			out = append(out, block{n.Colon, n.End(), n.Body})
		case *ast.CommClause:
			out = append(out, block{n.Colon, n.End(), n.Body})
		}
		return true
	})
	return out
}

func isClause(s ast.Stmt) bool {
	switch s.(type) {
	case *ast.CaseClause, *ast.CommClause:
		return true
	}
	return false
}

func (g *goMarker) mark(c change) {
	changed := func(p token.Pos) bool { return c.first <= g.line(p) && g.line(p) <= c.last }
	found := false
	blocks := g.blocks()
	for _, b := range blocks {
		for _, s := range b.list {
			if changed(s.Pos()) {
				found = true
				g.count(s.Pos(), g.line(s.Pos()), "")
			}
		}
	}
	ast.Inspect(g.file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.IfStmt:
			if e, ok := n.Else.(*ast.IfStmt); ok && e.Init == nil && changed(e.Pos()) {
				found = true
				g.insert(e.Cond.Pos(), fmt.Sprintf("dsthits.Yes(%d) && (", g.add(fmt.Sprintf("%s:%d", g.name, g.line(e.Pos())))))
				g.insert(e.Cond.End(), ")")
			}
			if c.first <= g.line(n.Cond.End()) && g.line(n.Cond.Pos()) <= c.last {
				g.count(n.Body.Lbrace+1, g.line(n.Pos()), "holds")
			}
		case *ast.ForStmt:
			if changed(n.Pos()) {
				g.count(n.Body.Lbrace+1, g.line(n.Pos()), "goes round")
			}
		case *ast.RangeStmt:
			if changed(n.Pos()) {
				g.count(n.Body.Lbrace+1, g.line(n.Pos()), "goes round")
			}
		case *ast.CaseClause:
			if changed(n.Pos()) {
				found = true
				g.count(n.Colon+1, g.line(n.Pos()), "chosen")
			}
		}
		return true
	})
	if found {
		return
	}
	// The change is inside a statement, or something is only gone: the
	// innermost list of statements around it says when the program came by.
	var around *block
	for i, b := range blocks {
		if g.line(b.from) < c.first && c.last < g.line(b.end) && (around == nil || b.from > around.from) {
			around = &blocks[i]
		}
	}
	if around == nil {
		return
	}
	what, at := "here something is gone", around.end
	if c.last >= c.first {
		what = "around it"
	}
	for _, s := range around.list {
		if g.line(s.End()) >= c.first {
			at = s.Pos()
			break
		}
	}
	g.count(at, c.first, what)
	for i, cond := range conditions(c.removed) {
		g.insert(at, fmt.Sprintf("if %s { dsthits.At(%d) }; ", cond, g.add(fmt.Sprintf("%s:%d condition %d of what is gone holds", g.name, c.first, i+1))))
	}
}

// leaves reports whether a statement may keep those after it from running.
func leaves(s ast.Stmt) (found bool) {
	ast.Inspect(s, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt, *ast.BranchStmt:
			found = true
		case *ast.CallExpr:
			f, ok := n.Fun.(*ast.Ident)
			found = found || ok && f.Name == "panic"
		}
		return !found
	})
	return found
}

// conditions returns the conditions of the if statements that a removed piece
// consists of, if asking them again has no effect.
func conditions(removed string) []string {
	const head = "package p\nfunc _() {\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", head+removed+"\n}", parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range f.Decls[0].(*ast.FuncDecl).Body.List {
		s, ok := s.(*ast.IfStmt)
		if !ok || s.Init != nil {
			return out // what follows may use what this one declares
		}
		pure := true
		ast.Inspect(s.Cond, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr, *ast.FuncLit:
				pure = false
			case *ast.UnaryExpr:
				pure = pure && n.Op != token.ARROW
			}
			return pure
		})
		if pure {
			from, to := fset.Position(s.Cond.Pos()).Offset, fset.Position(s.Cond.End()).Offset
			out = append(out, strings.Join(strings.Fields((head + removed)[from:to]), " "))
		}
		if leaves(s) {
			return out // the next one was only asked if this one did not hold, and may rely on that
		}
	}
	return out
}
