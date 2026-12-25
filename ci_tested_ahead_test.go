package evener_test

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The changes job alone can name lanes to skip, and the required checks fail on
// a skip it did not name. It must not run in a dispatched run, whose pass
// speaks for a merge group only if every lane ran, nor on main, whose run after
// each merge finds what any skip let through.
func TestOnlyPullRequestsAndMergeGroupsSkipLanes(t *testing.T) {
	jobs := readWorkflow(t, ".github/workflows/ci.yml").Jobs
	if got, want := jobs["changes"].If, "github.event_name == 'pull_request' || github.event_name == 'merge_group'"; got != want {
		t.Errorf("changes if = %q, want %q", got, want)
	}
}

// A merge group skips its lanes, all of them, only for a dispatched run that
// passed within a day on an ahead/* branch and on exactly the group's tree. It
// waits for such a run under way, and for no other.
func TestMergeGroupSkipsItsLanesOnlyForAFullRunOfItsTree(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	const tree = "1111111111111111111111111111111111111111"
	workflow := readWorkflow(t, ".github/workflows/ci.yml")
	steps := workflow.Jobs["changes"].Steps
	ahead := steps[slices.IndexFunc(steps, func(step githubActionStep) bool { return step.ID == "ahead" })]
	if ahead.If != "github.event_name == 'merge_group'" || ahead.Env["TREE"] != "${{ github.event.merge_group.head_commit.tree_id }}" {
		t.Errorf("the step runs if %q for the tree %s", ahead.If, ahead.Env["TREE"])
	}
	ago := func(age time.Duration) string { return time.Now().Add(-age).UTC().Format(time.RFC3339) }
	unreadable := ""
	skips := func(change map[string]any, job, end string) (string, bool) {
		t.Helper()
		run := map[string]any{"html_url": "https://example.test/runs/1", "id": 9, "run_attempt": 1, "status": "completed", "conclusion": "success", "head_branch": "ahead/12", "created_at": ago(23 * time.Hour)}
		maps.Copy(run, change)
		run["head_commit"] = map[string]any{"tree_id": tree}
		if other, ok := change["tree_id"]; ok {
			run["head_commit"] = map[string]any{"tree_id": other}
		}
		list := func() string {
			data, err := json.Marshal(map[string]any{"workflow_runs": []any{run}})
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		runs := list()
		run["status"], run["conclusion"] = "completed", end
		shim := t.TempDir()
		// The first request fails, and the run ends during the second sleep. The
		// list of successes lags behind, or one of the two lists is unreadable in
		// the end.
		writeTestFile(t, filepath.Join(shim, "sleep"), []byte("#!/bin/sh\necho >>\"$SLEPT\"\n"), 0o755)
		writeTestFile(t, filepath.Join(shim, "gh"), []byte(`#!/bin/sh
sleeps=$(cat "$SLEPT" 2>/dev/null | wc -l)
case "$2" in
'repos/o/r/actions/workflows/ci.yml/runs?event=workflow_dispatch&per_page=100')
	[ "$sleeps" -gt 0 ] || exit 1
	calls=$(cat "$SLEPT.calls" 2>/dev/null | wc -l)
	echo >>"$SLEPT.calls"
	if [ "$UNREADABLE" = all ] && [ "$calls" -gt 0 ]; then echo '{"message": "error"}'; exit 1; fi
	if [ "$sleeps" -gt 1 ]; then printf '%s' "$ENDED"; else printf '%s' "$RUNS"; fi ;;
'repos/o/r/actions/workflows/ci.yml/runs?event=workflow_dispatch&per_page=100&status=success')
	if [ "$UNREADABLE" = successes ]; then echo '{"message": "error"}'; exit 1; fi
	printf '%s' "$RUNS" ;;
'repos/o/r/actions/runs/9/jobs?per_page=100') printf '{"jobs": [{"conclusion": "%s"}]}' "$JOB" ;;
*) exit 1 ;;
esac
`), 0o755)
		slept := filepath.Join(shim, "slept")
		cmd := exec.Command("bash", "-e", "-c", ahead.Run)
		cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNS="+runs, "ENDED="+list(), "SLEPT="+slept, "JOB="+job, "UNREADABLE="+unreadable, "TREE="+tree,
			"LANES="+ahead.Env["LANES"], "GITHUB_REPOSITORY=o/r", "GITHUB_OUTPUT="+filepath.Join(shim, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(shim, "summary"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the step failed: %v\n%s", err, out)
		}
		output, _ := os.ReadFile(filepath.Join(shim, "output"))
		_, skip, _ := strings.Cut(string(output), "skip=")
		sleeps, _ := os.ReadFile(slept)
		return strings.TrimSpace(skip), len(sleeps) > 1
	}

	for field, value := range map[string]any{
		"run_attempt": 2,
		"head_branch": "someone/ahead/12",
		"created_at":  ago(25 * time.Hour),
		"tree_id":     "2222222222222222222222222222222222222222",
	} {
		if got, _ := skips(map[string]any{field: value}, "success", "success"); got != "" {
			t.Errorf("a run with %s = %v makes the group skip %s", field, value, got)
		}
		if got, waited := skips(map[string]any{field: value, "status": "in_progress", "conclusion": nil}, "success", "success"); got != "" || waited {
			t.Errorf("a run under way with %s = %v: waited %t, skips %s", field, value, waited, got)
		}
	}

	skip, waited := skips(nil, "success", "success")
	if waited {
		t.Error("the group waits although a run has passed")
	}
	for _, end := range []string{"success", "failure", "cancelled"} {
		want := ""
		if end == "success" {
			want = skip
		}
		if got, waited := skips(map[string]any{"status": "in_progress", "conclusion": nil}, "success", end); got != want || !waited {
			t.Errorf("a run under way that ends in %s: waited %t, skips %q, want %q", end, waited, got, want)
		}
	}
	if got, waited := skips(map[string]any{"status": "in_progress", "conclusion": nil}, "failure", "failure"); got != "" || waited {
		t.Errorf("a run under way with a failed job: waited %t, skips %q", waited, got)
	}
	for _, unreadable = range []string{"all", "successes"} {
		if got, _ := skips(nil, "success", "success"); got != skip {
			t.Errorf("with the list of %s runs unreadable, a passed run makes the group skip %q, want %q", unreadable, got, skip)
		}
	}
	needed := map[string]bool{}
	for _, check := range []string{"static", "web", "race-root", "race-modules", "tests", "fuzz"} {
		results := map[string]any{}
		for _, need := range workflow.Jobs[check].Needs.([]any) {
			lane := need.(string)
			results[lane] = map[string]any{"result": "skipped"}
			if lane != "changes" && lane != "timing-budget" {
				needed[lane] = true
			}
		}
		results["changes"] = map[string]any{"result": "success", "outputs": map[string]string{"skip": skip}}
		data, err := json.Marshal(results)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", workflow.Jobs[check].Steps[0].Run)
		cmd.Env = append(os.Environ(), "RESULTS="+string(data), "REQUIRE_LANES="+workflow.Env["REQUIRE_LANES"], "GITHUB_EVENT_NAME=merge_group")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s fails a proven merge group: %v\n%s", check, err, out)
		}
	}
	var lanes []string
	if err := json.Unmarshal([]byte(skip), &lanes); err != nil {
		t.Fatalf("a full run of the group's tree gives skip = %q: %v", skip, err)
	}
	slices.Sort(lanes)
	if want := slices.Sorted(maps.Keys(needed)); !slices.Equal(lanes, want) {
		t.Errorf("a proven merge group skips %v, want every lane %v", lanes, want)
	}
	for _, lane := range lanes {
		if want := "${{ !cancelled() && !contains(fromJSON(needs.changes.outputs.skip || '[]'), '" + lane + "') }}"; workflow.Jobs[lane].If != want {
			t.Errorf("%s if = %q, want %q", lane, workflow.Jobs[lane].If, want)
		}
		// The dependency review's dispatch step does more than its merge group.
		for _, step := range workflow.Jobs[lane].Steps {
			if (strings.Contains(step.If, "workflow_dispatch") || strings.Contains(step.If, "merge_group")) && step.ID != "dispatch" {
				t.Errorf("%s: step %q may do less in the run that counts: if %q", lane, step.Name, step.If)
			}
		}
	}
}

// A pull request that cannot be merged onto the queue's end takes no place from
// one that can, a run under way on an old end is cancelled unless its files are
// a queued group's or still to be tested, and the branch of a merged pull request goes away.
func TestAheadTestsTheFirstTwoPullRequestsThatMerge(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	steps := readWorkflow(t, ".github/workflows/ahead.yml").Jobs["dispatch"].Steps
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "gh"), []byte(`#!/bin/sh
case "$*" in
*heads/gh-readonly-queue/main*) echo refs/heads/gh-readonly-queue/main/pr-7-tip end ;;
*git/commits/end*) echo group ;;
*git/ref/heads/main*) echo tip ;;
*search/issues*) echo 1 2 3 4 5 ;;
"pr view 1 "*) ;;
"pr view 9 --json state "*) echo MERGED ;;
"pr view "*"--json state "*) echo OPEN ;;
"pr view "*) echo head ;;
*/merges*base=ahead/2*) exit 1 ;;
*/merges*) echo tree ;;
*event=workflow_dispatch*branch=*) echo '{"workflow_runs": []}' ;;
*event=workflow_dispatch*) echo '{"workflow_runs": [
	{"id": 51, "head_branch": "ahead/3", "status": "in_progress", "head_sha": "moved", "head_commit": {"tree_id": "other"}},
	{"id": 52, "head_branch": "ahead/4", "status": "queued", "head_sha": "moved", "head_commit": {"tree_id": "other"}},
	{"id": 53, "head_branch": "ahead/5", "status": "in_progress", "head_sha": "current", "head_commit": {"tree_id": "other"}},
	{"id": 54, "head_branch": "ahead/6", "status": "completed", "head_sha": "moved", "head_commit": {"tree_id": "other"}},
	{"id": 55, "head_branch": "someone/ahead/7", "status": "in_progress", "head_sha": "moved", "head_commit": {"tree_id": "other"}},
	{"id": 56, "head_branch": "ahead/8", "status": "in_progress", "head_sha": "unknown", "head_commit": {"tree_id": "other"}},
	{"id": 57, "head_branch": "ahead/3", "status": "in_progress", "head_sha": "moved", "head_commit": {"tree_id": "tree"}},
	{"id": 58, "head_branch": "ahead/7", "status": "in_progress", "head_sha": "moved", "head_commit": {"tree_id": "group"}}]}' ;;
*commits/moved*parents\[0\]*) echo old ;;
*commits/current*parents\[0\]*) echo end ;;
*commits/*) exit 1 ;;
*/cancel*) echo "cancel $4" >>"$CALLS"; exit 1 ;;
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
	if want := "test ref=ahead/3\ntest ref=ahead/4\ncancel repos/o/r/actions/runs/51/cancel\ncancel repos/o/r/actions/runs/52/cancel\ndelete repos/o/r/git/refs/heads/ahead/9\n"; string(got) != want {
		t.Errorf("calls:\n%swant:\n%s", got, want)
	}
}
