package testredundancy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestMutateIgnoresChildOutputInDiagnostics(t *testing.T) {
	r, dir := fixtureRunner(t)
	src := `package calc
import "testing"

func TestSignFixture(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		t.Run("zero", func(t *testing.T) {
			if Sign(0) != 0 {
				t.Fatalf("child process output:\n--- FAIL: TestSignFixtureChild (0.00s)\n--- FAIL: TestSignFixtureChild/zero (0.00s)\n--- FAIL: TestFixtureBeta (0.00s)")
			}
		})
	})
}

func TestOuter(t *testing.T) {
	if Sign(0) != 0 {
		t.Fatalf("child process output:\n--- FAIL: TestSignFixture/input (0.00s)\n--- FAIL: TestFixtureBeta (0.00s)")
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "child_output_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-q", "-m", "fixture")

	results, err := r.Mutate(t.Context(), []Mutation{{
		Name: "child output", File: "calc.go", Old: "return 0", New: "return 2",
		Run: "^(TestSignFixture|TestOuter)$",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Outcome != OutcomeCaught {
		t.Fatalf("mutation results = %+v, want one caught mutation", results)
	}
	want := []string{"TestSignFixture", "TestSignFixture/input", "TestSignFixture/input/zero", "TestOuter"}
	if got := results[0].Failed; !slices.Equal(got, want) {
		t.Errorf("failing tests = %v, want %v", got, want)
	}

	calcPath := filepath.Join(dir, "calc.go")
	calc, err := os.ReadFile(calcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(calcPath, []byte(strings.Replace(string(calc), "return 0", "return 2", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	rest, err := r.ProfileRest(t.Context(), []string{"TestSignZero"})
	if err != nil {
		t.Fatal(err)
	}
	wantProfile := []string{"TestSignFixture", "TestOuter"}
	if !slices.Equal(rest.Failed, wantProfile) {
		t.Errorf("profiled failing tests = %v, want only top-level tests %v", rest.Failed, wantProfile)
	}
}

func TestMutationFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want []string
	}{
		{name: "empty"},
		{
			name: "nested subtests",
			out: "--- FAIL: TestSignZero (0.00s)\n" +
				"--- FAIL: TestSign (0.00s)\n" +
				"    --- FAIL: TestSign/input (0.00s)\n" +
				"        --- FAIL: TestSign/input/zero (0.00s)\n" +
				"FAIL\n",
			want: []string{"TestSignZero", "TestSign", "TestSign/input", "TestSign/input/zero"},
		},
		{
			name: "quoted child output",
			out: "    --- FAIL: TestBefore (0.00s)\n" +
				"--- FAIL: TestSign (0.00s)\r\n" +
				"    --- FAIL: TestSign/input (0.00s)\r\n" +
				"        sign_test.go:10: child process output:\n" +
				"            --- FAIL: TestSignChild (0.00s)\n" +
				"            --- FAIL: TestSignChild/zero (0.00s)\n" +
				"\t--- FAIL: TestFixtureBeta (0.00s)\n" +
				"        --- FAIL: TestSign (0.00s)\n" +
				"        --- FAIL: TestSign/input/zero (0.00s)\n" +
				"--- FAIL: TestOther (0.00s)\n" +
				"    --- FAIL: TestSign/input (0.00s)\n" +
				"\t--- FAIL: TestOther/child (0.00s)",
			want: []string{"TestSign", "TestSign/input", "TestSign/input/zero", "TestOther", "TestOther/child"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mutationFailures([]byte(tc.out)); !slices.Equal(got, tc.want) {
				t.Errorf("mutationFailures() = %v, want %v", got, tc.want)
			}
		})
	}
}
