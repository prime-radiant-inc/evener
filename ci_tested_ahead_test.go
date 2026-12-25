package evener_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A run on ahead/* speaks for a merge group only if it leaves out nothing a
// change could break. The changes job alone can name lanes to skip, and the
// required checks fail on a skip it did not name, so it must run on pull
// requests only.
func TestAheadRunsLetNoLaneBeSkipped(t *testing.T) {
	jobs := readWorkflow(t, ".github/workflows/ci.yml").Jobs
	if got, want := jobs["changes"].If, "github.event_name == 'pull_request'"; got != want {
		t.Errorf("changes if = %q, want %q", got, want)
	}
}

// Of the dispatched runs that passed, only one on an ahead/* branch and of
// exactly its tree proves a merge group.
func TestMergeGroupIsProvenOnlyByAnAheadRunOfItsTree(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	const tree, url = "1111111111111111111111111111111111111111", "https://example.test/runs/1"
	steps := readWorkflow(t, ".github/workflows/ci.yml").Jobs["tested-ahead"].Steps
	if len(steps) != 1 {
		t.Fatalf("tested-ahead has %d steps, want 1", len(steps))
	}
	proven := func(t *testing.T, change map[string]string) bool {
		t.Helper()
		run := map[string]any{"html_url": url, "head_branch": "ahead/12"}
		for field, value := range change {
			run[field] = value
		}
		run["head_commit"] = map[string]string{"tree_id": tree}
		if other, ok := change["tree_id"]; ok {
			run["head_commit"] = map[string]string{"tree_id": other}
		}
		data, err := json.Marshal(map[string]any{"workflow_runs": []any{run}})
		if err != nil {
			t.Fatal(err)
		}
		shim := t.TempDir()
		if err := os.WriteFile(filepath.Join(shim, "gh"), []byte("#!/bin/sh\nprintf '%s' \"$RUNS\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", steps[0].Run)
		cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNS="+string(data),
			"TREE="+tree, "GITHUB_REPOSITORY=o/r", "GITHUB_STEP_SUMMARY="+filepath.Join(shim, "summary"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the step failed: %v\n%s", err, out)
		}
		summary, err := os.ReadFile(filepath.Join(shim, "summary"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(summary), url)
	}

	if !proven(t, nil) {
		t.Error("an ahead run of the same tree does not prove the merge group")
	}
	for field, value := range map[string]string{
		"head_branch": "someone/ahead/12",
		"tree_id":     "2222222222222222222222222222222222222222",
	} {
		if proven(t, map[string]string{field: value}) {
			t.Errorf("a run with %s = %q proves the merge group", field, value)
		}
	}
}

// A pull request that cannot be merged onto the queue's end takes no place from
// one that can, and the branch of a merged pull request goes away.
func TestAheadTestsTheFirstTwoPullRequestsThatMerge(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	steps := readWorkflow(t, ".github/workflows/ahead.yml").Jobs["dispatch"].Steps
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "gh"), []byte(`#!/bin/sh
case "$*" in
*heads/gh-readonly-queue/main*) ;;
*git/ref/heads/main*) echo end ;;
*search/issues*) echo 1 2 3 4 5 ;;
"pr view 1 "*) ;;
"pr view 9 --json state "*) echo MERGED ;;
"pr view "*"--json state "*) echo OPEN ;;
"pr view "*) echo head ;;
*/merges*base=ahead/2*) exit 1 ;;
*/merges*) echo tree ;;
*event=workflow_dispatch*) echo '{"workflow_runs": []}' ;;
*heads/ahead/\ *) printf 'refs/heads/ahead/%s\n' 3 9 ;;
*/dispatches*) echo "test $4" >>"$CALLS" ;;
*DELETE*) echo "delete $4" >>"$CALLS" ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(shim, "calls")
	cmd := exec.Command("bash", "-e", "-c", steps[0].Run)
	cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"), "CALLS="+calls, "APPROVED=", "GITHUB_REPOSITORY=o/r")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the step failed: %v\n%s", err, out)
	}
	got, _ := os.ReadFile(calls)
	if want := "test ref=ahead/3\ntest ref=ahead/4\ndelete repos/o/r/git/refs/heads/ahead/9\n"; string(got) != want {
		t.Errorf("calls:\n%swant:\n%s", got, want)
	}
}
