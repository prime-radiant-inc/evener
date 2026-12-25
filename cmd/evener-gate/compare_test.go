package gate

import (
	"slices"
	"testing"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/gittest"
)

// git's own answer is read as it stands: identical commits, names a line could
// not hold, and modes on both sides.
func TestChangesAreReadFromGit(t *testing.T) {
	g := newLedger(t)
	base := g.resolve("HEAD")
	odd := "docs/a \"quoted\"\nname\té.md"
	middle := g.commit(map[string]*string{odd: new("odd\n"), "docs/" + base: new("named like a commit\n")})
	tip := g.commit(map[string]*string{odd: nil, "llm/llm.go": new("package llm\n\n// more\n")})
	gittest.Run(t, g.repo, "commit", "-q", "--allow-empty", "-m", "the same files")
	same := g.resolve("HEAD")

	if none, err := (store{g.repo}).changes(tip, nil); err != nil || len(none) != 0 {
		t.Errorf("no commits differ at %v, %v", none, err)
	}
	got, err := store{g.repo}.changes(tip, []string{base, middle, same, tip})
	if err != nil {
		t.Fatal(err)
	}
	const absent, file = "000000", "100644"
	more := reach.Change{Path: "llm/llm.go", Here: file, There: file}
	want := map[string][]reach.Change{
		base:   {{Path: "docs/" + base, Here: file, There: absent}, more},
		middle: {{Path: odd, Here: absent, There: file}, more},
		same:   nil,
		tip:    nil,
	}
	if len(got) != len(want) {
		t.Errorf("changes of %d commits, want %d", len(got), len(want))
	}
	for commit := range want {
		if !slices.Equal(got[commit], want[commit]) {
			t.Errorf("%s: %+v\nwant %+v", commit, got[commit], want[commit])
		}
	}
}
