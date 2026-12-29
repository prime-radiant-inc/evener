package testredundancy

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/gittest"
)

func TestMutateRecordsFailingSubtests(t *testing.T) {
	r, dir := fixtureRunner(t)
	src := `package calc

import "testing"

func TestSubtests(t *testing.T) {
	t.Run("changed", func(t *testing.T) {
		t.Run("nested", func(t *testing.T) {
			if Sign(0) != 0 {
				t.Fatal("changed sign")
			}
		})
	})
	t.Run("unchanged", func(t *testing.T) {})
}

func TestTopLevel(t *testing.T) {
	if Sign(0) != 0 {
		t.Fatal("changed sign")
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "subtests_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-q", "-m", "fixture")

	results, err := r.Mutate(t.Context(), []Mutation{{
		Name: "subtests", File: "calc.go", Old: "return 0", New: "return 2",
		Run: "^(TestSubtests|TestTopLevel)$",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Outcome != OutcomeCaught {
		t.Fatalf("mutation results = %+v, want one caught mutation", results)
	}
	want := []string{"TestSubtests", "TestSubtests/changed", "TestSubtests/changed/nested", "TestTopLevel"}
	if got := results[0].Failed; !slices.Equal(got, want) {
		t.Errorf("failing tests = %v, want %v", got, want)
	}
}
