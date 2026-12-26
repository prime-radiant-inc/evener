package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMarksStandWhereThePatchChanges checks that every kind of change gets a
// counter that runs with it, and that no line moves.
func TestMarksStandWhereThePatchChanges(t *testing.T) {
	needs(t, "diff")
	const before = `package p

func f(a, b bool) int {
	if a {
		return 1
	} else if b {
		return 2
	}
	if a && !b {
		return 3
	}
	if a == b {
		x++
	}
	if a != b {
		x--
	}
	x := g(
		1,
		2)
	return x
}
`
	for name, c := range map[string]struct {
		old, new string
		want     []string // each has to be in the marked file
	}{
		"a statement":            {"\treturn x\n", "\treturn x + 1\n", []string{"dsthits.At(0); return x + 1"}},
		"a condition":            {"if a && !b {", "if a {", []string{"dsthits.At(0); if a {", "{dsthits.At(1);"}},
		"an else branch":         {"else if b {", "else if !b {", []string{"else if dsthits.Yes(0) && (!b) {dsthits.At(1);"}},
		"inside a statement":     {"\t\t2)", "\t\t3)", []string{"dsthits.At(0); x := g("}},
		"something that is gone": {"\tif a && !b {\n\t\treturn 3\n\t}\n", "", []string{"dsthits.At(0); if a && !b { dsthits.At(1) }; if a == b {"}},
		"what was asked only if the first did not hold": {"\tif a && !b {\n\t\treturn 3\n\t}\n\tif a == b {\n\t\tx++\n\t}\n", "", []string{"dsthits.At(0); if a && !b { dsthits.At(1) }; if a != b {"}},
		"what was asked in any case":                    {"\tif a == b {\n\t\tx++\n\t}\n\tif a != b {\n\t\tx--\n\t}\n", "", []string{"if a == b { dsthits.At(1) }; if a != b { dsthits.At(2) }; x := g("}},
		"only a comment":                                {"\treturn x\n", "\t// Why.\n\treturn x\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			old, changed := filepath.Join(dir, "old.go"), filepath.Join(dir, "new.go")
			text := strings.Replace(before, c.old, c.new, 1)
			for file, text := range map[string]string{old: before, changed: text} {
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var m marks
			if err := m.markGo("new.go", old, changed); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(changed)
			if err != nil {
				t.Fatal(err)
			}
			got := string(b)
			if _, err := parser.ParseFile(token.NewFileSet(), "", got, 0); err != nil {
				t.Fatalf("%v in\n%s", err, got)
			}
			if strings.Count(got, "\n") != strings.Count(text, "\n") {
				t.Errorf("lines moved:\n%s", got)
			}
			if c.want == nil && got != text {
				t.Errorf("marked although nothing that runs has changed:\n%s", got)
			}
			if i := slices.IndexFunc(c.want, func(want string) bool { return !strings.Contains(got, want) }); i >= 0 {
				t.Errorf("no %q in\n%s", c.want[i], got)
			}
		})
	}
}
