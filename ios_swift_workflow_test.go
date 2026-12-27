package evener_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

const iosSwiftWorkflowPath = ".github/workflows/ios-swift.yml"

type iosLaneLists struct {
	EveryLane  []string            `json:"every_lane"`
	NoLane     []string            `json:"no_lane"`
	AppSources []string            `json:"app_sources"`
	Lanes      map[string][]string `json:"lanes"`
}

func readIOSLaneLists(t *testing.T) iosLaneLists {
	t.Helper()
	data, err := os.ReadFile("ios/ci-lanes.json")
	if err != nil {
		t.Fatal(err)
	}
	var lists iosLaneLists
	if err := json.Unmarshal(data, &lists); err != nil {
		t.Fatal(err)
	}
	if len(lists.Lanes) == 0 {
		t.Fatal("ios/ci-lanes.json lists no lanes")
	}
	return lists
}

// The path filter decides whether the workflow starts at all, so a path a lane
// reads and the filter leaves out is a change nothing checks. An entry whose
// path is gone covers nothing: what replaced it needs the entry.
func TestIOSLaneInputsStartTheWorkflow(t *testing.T) {
	workflow := readWorkflow(t, iosSwiftWorkflowPath)
	filter := workflow.On.PullRequest.Paths
	if !slices.Equal(filter, workflow.On.Push.Paths) {
		t.Errorf("push paths %v differ from pull_request paths %v", workflow.On.Push.Paths, filter)
	}
	lists := readIOSLaneLists(t)
	entries := slices.Concat(lists.EveryLane, lists.NoLane, lists.AppSources)
	for _, reads := range lists.Lanes {
		entries = append(entries, reads...)
	}
	for _, entry := range entries {
		if entry == "app_sources" {
			continue
		}
		info, err := os.Stat(entry)
		if err != nil || info.IsDir() != strings.HasSuffix(entry, "/") {
			t.Errorf("ios/ci-lanes.json names %s, which is not there as written", entry)
		}
		started := slices.ContainsFunc(filter, func(pattern string) bool {
			dir, tree := strings.CutSuffix(pattern, "**")
			return pattern == entry || tree && strings.HasPrefix(entry, dir)
		})
		if !started {
			t.Errorf("a lane reads %s, and no path filter starts the workflow for it", entry)
		}
	}
}

// skippedIOSLanes runs the shipped script over a change.
func skippedIOSLanes(t *testing.T, skip string, changed ...string) []string {
	t.Helper()
	cmd := exec.Command("ios/scripts/ci-lanes.py", "--skip", skip)
	var stdin strings.Builder
	for _, path := range changed {
		stdin.WriteString(path + "\x00")
	}
	cmd.Stdin = strings.NewReader(stdin.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci-lanes.py: %v", err)
	}
	return parseSkippedIOSLanes(t, string(out))
}

// parseSkippedIOSLanes reads the skip line of what ci-lanes.py prints.
func parseSkippedIOSLanes(t *testing.T, out string) []string {
	t.Helper()
	line, _, _ := strings.Cut(out, "\n")
	var skipped []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "skip=")), &skipped); err != nil {
		t.Fatalf("ci-lanes.py printed %q: %v", line, err)
	}
	slices.Sort(skipped)
	return skipped
}

func TestIOSLanesRunForWhatTheyRead(t *testing.T) {
	all := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	for _, c := range []struct {
		name    string
		changed []string
		run     []string
	}{
		{"kit source", []string{"ios/Packages/EvenerKit/Sources/EvenerCore/Board/Board.swift"}, []string{"archive", "kit", "pairing", "simulator"}},
		{"kit test", []string{"ios/Packages/EvenerKit/Tests/AppWireTests/New.swift"}, []string{"kit", "pairing"}},
		{"view", []string{"ios/Packages/EvenerUI/Sources/EvenerUI/New.swift"}, []string{"archive", "simulator"}},
		{"view test", []string{"ios/Packages/EvenerUI/Tests/EvenerViewTests/New.swift"}, []string{"simulator"}},
		{"recorded frames the kit tests read", []string{"appwire-client/typescript/fixtures/basic-turn.jsonl"}, []string{"kit"}},
		{"how a saved build is restored", []string{"ios/scripts/saved-build.sh"}, []string{"archive", "kit", "pairing", "simulator"}},
		{"project", []string{"ios/project.yml"}, []string{"archive", "distribution", "simulator"}},
		{"release notes", []string{"ios/TestFlight.txt", "ios/README.md"}, nil},
		{"hub source", []string{"cmd/evener-hub/main.go"}, nil},
		{"hub source beside a view", []string{"cmd/evener-hub/main.go", "ios/App/EvenerApp.swift"}, []string{"archive", "pairing", "simulator"}},
		{"hub source beside release notes", []string{"cmd/evener-hub/main.go", "ios/README.md"}, []string{"pairing"}},
		{"hub source the kit tests read", []string{"internal/apptranscript/apptranscript.go"}, []string{"kit", "pairing"}},
		{"one path among many", []string{"ios/TestFlight.txt", "ios/fastlane/Fastfile", "ios/README.md"}, []string{"distribution"}},
		{"nothing", nil, all},
		{"the workflow", []string{iosSwiftWorkflowPath}, all},
		{"a file no list holds", []string{"ios/NewDirectory/New.swift"}, all},
		{"a file no list holds beside one that some do", []string{"ios/README.md", "ios/New.swift"}, all},
	} {
		t.Run(c.name, func(t *testing.T) {
			var want []string
			for _, lane := range all {
				if !slices.Contains(c.run, lane) {
					want = append(want, lane)
				}
			}
			if got := skippedIOSLanes(t, "each", c.changed...); !slices.Equal(got, want) {
				t.Errorf("skipped %v, want %v", got, want)
			}
			if len(c.run) > 0 {
				want = nil
			}
			if got := skippedIOSLanes(t, "all", c.changed...); !slices.Equal(got, want) {
				t.Errorf("all or none: skipped %v, want %v", got, want)
			}
		})
	}
}

// Runs the shipped step in the checkouts it gets: a pull request's merge
// commit, and a merge group whose base is further back than the checkout goes.
// The change it computes has to hold every path, or a lane goes unrun.
func TestIOSChangesJobReadsTheWholeChange(t *testing.T) {
	var step githubActionStep
	for _, candidate := range readWorkflow(t, iosSwiftWorkflowPath).Jobs["changes"].Steps {
		if candidate.ID == "lanes" {
			step = candidate
		}
	}
	if want := "${{ github.event.merge_group.base_sha }}"; step.Env["QUEUE_BASE"] != want || len(step.Env) != 1 {
		t.Fatalf("the lanes step's env = %v, want QUEUE_BASE = %q alone", step.Env, want)
	}

	origin := t.TempDir()
	gittest.Run(t, origin, "init", "-q", "-b", "main")
	commit := func(paths ...string) string {
		t.Helper()
		for _, path := range paths {
			full := filepath.Join(origin, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, full, []byte(path), 0o644)
		}
		gittest.Run(t, origin, "add", "-A")
		gittest.Run(t, origin, "commit", "-q", "-m", "change")
		return gittest.Run(t, origin, "rev-parse", "HEAD")
	}
	for _, path := range []string{"ios/ci-lanes.json", "ios/scripts/ci-lanes.py"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(origin, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, full, data, 0o755)
	}
	base := commit("base.txt")
	view, fixture := "ios/App/A view.swift", "agent/testdata/toolwire/new.json"

	gittest.Run(t, origin, "checkout", "-q", "-b", "pr")
	commit("README.md", view)
	commit(fixture)
	gittest.Run(t, origin, "checkout", "-q", "main")
	// What main gained since is not part of the pull request.
	commit("ios/fastlane/Fastfile")
	gittest.Run(t, origin, "checkout", "-q", "-b", "merge")
	gittest.Run(t, origin, "merge", "-q", "--no-ff", "-m", "merge the pull request", "pr")

	gittest.Run(t, origin, "checkout", "-q", "-b", "queue", base)
	commit("README.md", view)
	commit(fixture)
	commit("docs/guide.md")
	gittest.Run(t, origin, "checkout", "-q", "-b", "queue-docs", base)
	commit("README.md")
	commit("docs/guide.md")

	all := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	for _, c := range []struct {
		name, event, branch, queueBase string
		want                           []string
	}{
		{"pull request", "pull_request", "merge", "", []string{"distribution"}},
		{"merge group that affects some lanes", "merge_group", "queue", base, nil},
		{"merge group that affects none", "merge_group", "queue-docs", base, all},
		{"push to main runs every lane", "push", "main", "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			repo, output := filepath.Join(dir, "repo"), filepath.Join(dir, "output")
			gittest.Run(t, dir, "clone", "-q", "--depth=2", "--branch", c.branch, "file://"+origin, repo)
			cmd := exec.Command("bash", "-e", "-c", step.Run)
			cmd.Dir = repo
			cmd.Env = append(gittest.Env(), "GITHUB_EVENT_NAME="+c.event, "QUEUE_BASE="+c.queueBase, "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the lanes step: %v\n%s", err, out)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if got := parseSkippedIOSLanes(t, string(data)); !slices.Equal(got, c.want) {
				t.Errorf("skipped %v, want %v", got, c.want)
			}
			if !strings.Contains(string(data), "\nkit-reads<<END\n") {
				t.Errorf("missing kit-reads output in:\n%s", data)
			}
		})
	}
}

// A lane that runs none of its checks succeeds. The kit's sparse checkout is
// what makes a test that reads an unlisted path fail.
func TestIOSLanesRunTheirChecks(t *testing.T) {
	jobs := readWorkflow(t, iosSwiftWorkflowPath).Jobs
	for lane, scripts := range map[string][]string{
		"distribution": {"scripts/test-ios-distribution.rb", "ios/scripts/build-design-boards.py --check"},
		"kit":          {"ios/scripts/test-kit.sh"},
		"pairing":      {"ios/scripts/test-live.sh"},
		"archive":      {"ios/scripts/archive-release.sh"},
		"simulator":    {"ios/scripts/test-ci-simulator.sh"},
	} {
		for _, script := range scripts {
			if !slices.ContainsFunc(jobs[lane].Steps, func(step githubActionStep) bool {
				return step.If == "" && strings.Contains(step.Run, script)
			}) {
				t.Errorf("no step of the %s lane always runs %s", lane, script)
			}
		}
	}
	if got, want := stepWithString(jobs["kit"].Steps[0], "sparse-checkout"), "${{ needs.changes.outputs.kit-reads }}"; got != want {
		t.Errorf("the kit lane checks out %v, want %s", got, want)
	}
}

// A lane outside the lists is never skipped and never reported, one the lists
// name and the workflow lacks is reported and never run, and one that
// qualification does not need can fail without failing the check.
func TestIOSQualificationCoversEveryLane(t *testing.T) {
	workflow := readWorkflow(t, iosSwiftWorkflowPath)
	lanes := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	jobs := slices.Sorted(maps.Keys(workflow.Jobs))
	if want := slices.Sorted(slices.Values(append([]string{"changes", "qualification"}, lanes...))); !slices.Equal(jobs, want) {
		t.Errorf("jobs = %v, want %v", jobs, want)
	}
	for _, lane := range lanes {
		if want := "${{ !cancelled() && !contains(fromJSON(needs.changes.outputs.skip || '[]'), '" + lane + "') }}"; workflow.Jobs[lane].If != want {
			t.Errorf("%s if = %q, want %q", lane, workflow.Jobs[lane].If, want)
		}
	}
	qualification := workflow.Jobs["qualification"]
	if qualification.If != "${{ always() }}" {
		t.Errorf("qualification if = %q, so a failed lane can leave it skipped, which passes", qualification.If)
	}
	var needs []string
	list, _ := qualification.Needs.([]any)
	for _, need := range list {
		name, _ := need.(string)
		needs = append(needs, name)
	}
	slices.Sort(needs)
	if want := slices.Sorted(slices.Values(append([]string{"changes"}, lanes...))); !slices.Equal(needs, want) {
		t.Errorf("qualification needs %v, want %v", needs, want)
	}
	if ci := readWorkflow(t, ".github/workflows/ci.yml"); workflow.Env["REQUIRE_LANES"] != ci.Env["REQUIRE_LANES"] {
		t.Error("REQUIRE_LANES differs from ci.yml's")
	}

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	if len(qualification.Steps) == 0 || qualification.Steps[0].Env["RESULTS"] != "${{ toJSON(needs) }}" {
		t.Fatalf("qualification's steps = %+v, want the first to read every lane's result", qualification.Steps)
	}
	passes := func(changes, skip string, results map[string]string) bool {
		needs := map[string]any{"changes": map[string]any{"result": changes, "outputs": map[string]string{"skip": skip}}}
		for lane, result := range results {
			needs[lane] = map[string]any{"result": result}
		}
		data, err := json.Marshal(needs)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", qualification.Steps[0].Run)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "RESULTS="+string(data), "REQUIRE_LANES="+workflow.Env["REQUIRE_LANES"])
		return cmd.Run() == nil
	}
	for _, c := range []struct {
		name, changes, skip, kit, archive string
		want                              bool
	}{
		{"both pass", "success", "[]", "success", "success", true},
		{"the change skips one", "success", `["archive"]`, "success", "skipped", true},
		{"one fails", "success", `["archive"]`, "failure", "skipped", false},
		{"one is skipped unnamed", "success", `["kit"]`, "skipped", "skipped", false},
		{"one is cancelled", "success", "[]", "cancelled", "success", false},
		{"changes names none", "success", "", "success", "skipped", false},
		{"changes fails", "failure", `["archive"]`, "success", "skipped", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := passes(c.changes, c.skip, map[string]string{"kit": c.kit, "archive": c.archive}); got != c.want {
				t.Errorf("qualification passes = %t, want %t", got, c.want)
			}
		})
	}
}

// Kit, archive and simulator are skipped as passed only if a push to main
// whose commit refs/heads/main holds passed all three on the same files. A
// pull request, merge group, other branch, or tag named main can upload an
// artifact under the same name and must never skip lanes. A push to main
// computes the key to record after all three pass and skips nothing itself.
func TestIOSLanesPassedOnTheSameFilesAreSkipped(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	jobs := readWorkflow(t, iosSwiftWorkflowPath).Jobs
	changesOutputs := jobs["changes"].Outputs
	if _, ok := changesOutputs["passed-run"]; ok {
		t.Errorf("changes still exposes passed-run output: %v", changesOutputs)
	}
	var passed githubActionStep
	for id, condition := range map[string]string{
		"lanes":  "github.event_name == 'pull_request' || github.event_name == 'merge_group' || github.event_name == 'push'",
		"passed": "steps.lanes.outputs.kit-reads",
	} {
		i := slices.IndexFunc(jobs["changes"].Steps, func(step githubActionStep) bool { return step.ID == id })
		if i < 0 || jobs["changes"].Steps[i].If != condition {
			t.Fatalf("changes' steps = %+v, want %s to run if %s", jobs["changes"].Steps, id, condition)
		}
		if id == "passed" {
			passed = jobs["changes"].Steps[i]
		}
	}
	if want := "${{ steps.lanes.outputs.kit-reads }}"; passed.Env["KIT_READS"] != want {
		t.Errorf("KIT_READS = %q, want %q", passed.Env["KIT_READS"], want)
	}
	record := jobs["qualification"].Steps[len(jobs["qualification"].Steps)-1]
	if want := "${{ github.event_name == 'push' && !cancelled() && needs.changes.outputs.key && needs.kit.result == 'success' && needs.archive.result == 'success' && needs.simulator.result == 'success' }}"; record.If != want {
		t.Errorf("the pass is recorded if %q, want %q", record.If, want)
	}
	if want := "${{ needs.changes.outputs.key }}"; stepWithString(record, "name") != want {
		t.Errorf("the pass is recorded as %v, want %s", stepWithString(record, "name"), want)
	}
	// The key holds all of ios/ and what the kit reads outside it.
	lists := readIOSLaneLists(t)
	for _, entry := range slices.Concat(lists.AppSources, lists.Lanes["archive"], lists.Lanes["simulator"]) {
		if entry != "app_sources" && !strings.HasPrefix(entry, "ios/") {
			t.Errorf("archive or simulator reads %s, which the key does not cover", entry)
		}
	}
	cmd := exec.Command("ios/scripts/ci-lanes.py", "--skip", "each")
	cmd.Stdin = strings.NewReader("ios/README.md\x00")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	_, kitReads, _ := strings.Cut(string(out), "kit-reads<<END\n")
	kitReads, _, _ = strings.Cut(kitReads, "\nEND\n")

	repo, bin := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(bin, "gh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
[ "$3" = --jq ]
case "$2" in
  */workflows/ios-swift.yml/runs\?*) answer='{"workflow_runs":[
    {"id":11,"event":"push","head_branch":"main","head_sha":"gone"},
    {"id":10,"event":"merge_group","head_branch":"gh-readonly-queue/main/pr-1","head_sha":"q1"},
    {"id":9,"event":"pull_request","head_branch":"main","head_sha":"c9"},
    {"id":8,"event":"push","head_branch":"other","head_sha":"c8"},
    {"id":4,"event":"push","head_branch":"main","head_sha":"tagged"},
    {"id":3,"event":"push","head_branch":"main","head_sha":"c3"},
    {"id":2,"event":"push","head_branch":"main","head_sha":"c2"},
    {"id":1,"event":"push","head_branch":"main","head_sha":"c1"}]}' ;;
  */compare/refs/heads/main...gone\?*) exit 1 ;;
  */compare/refs/heads/main...tagged\?*) answer='{"status":"diverged"}' ;;
  */compare/refs/heads/main...q1\?*|*/compare/refs/heads/main...c8\?*|*/compare/refs/heads/main...c9\?*) answer='{"status":"ahead"}' ;;
  */compare/refs/heads/main...c3\?*) answer='{"status":"identical"}' ;;
  */compare/refs/heads/main...c[12]\?*) answer='{"status":"behind"}' ;;
  */runs/*/artifacts\?name=*)
    run="${2#*/runs/}"; run="${run%%/*}"; name="${2#*=}"
    answer="$(jq --argjson run "$run" --arg name "$name" '{artifacts: [.artifacts[] | select(.run == $run and .name == $name)]}' <<<"$ANSWER")" ;;
  *) echo "unexpected call: $*" >&2; exit 1 ;;
esac
jq -r "$4" <<<"$answer"
`), 0o755)
	gittest.Run(t, repo, "init", "-q", "-b", "main")
	run := func(kitReads, skipIn, callerEvent, artifacts, attempt string) (key string, skipped []string, err error) {
		t.Helper()
		output := filepath.Join(t.TempDir(), "output")
		cmd := exec.Command("bash", "-e", "-c", passed.Run)
		cmd.Dir = repo
		cmd.Env = append(gittest.Env(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "SKIP="+skipIn,
			"GITHUB_EVENT_NAME="+callerEvent, "KIT_READS="+kitReads, `ANSWER={"artifacts":[`+artifacts+`]}`, "GITHUB_RUN_ATTEMPT="+attempt,
			"GITHUB_REPOSITORY=owner/repo", "GITHUB_OUTPUT="+output, "GITHUB_STEP_SUMMARY="+output+".md")
		log, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("the passed step: %v\n%s", err, log)
		}
		data, _ := os.ReadFile(output)
		first, rest, _ := strings.Cut(string(data), "\n")
		if strings.TrimSpace(rest) != "" {
			skipped = parseSkippedIOSLanes(t, strings.TrimSpace(rest))
		}
		return strings.TrimPrefix(first, "key="), skipped, err
	}
	change := func(path string) string {
		t.Helper()
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, full, []byte(path), 0o644)
		gittest.Run(t, repo, "add", "-A")
		gittest.Run(t, repo, "commit", "-q", "-m", "change")
		key, _, err := run(kitReads, `["distribution"]`, "pull_request", "", "1")
		if err != nil || key == "" {
			t.Fatalf("key = %q, %v", key, err)
		}
		return key
	}

	key := change("README.md")
	if got := change("cmd/evener-hub/main.go"); got != key {
		t.Error("a file that none of the lanes reads changes the key")
	}
	artifact := func(runID, name, expired string) string {
		return `{"id":` + runID + `,"run":` + runID + `,"name":"` + name + `","expired":` + expired + `}`
	}
	mainBehind := artifact("2", key, "false")
	mainIdentical := artifact("3", key, "false")
	prArtifact := artifact("9", key, "false")
	mgArtifact := artifact("10", key, "false")
	otherBranch := artifact("8", key, "false")
	tagNamedMain := artifact("4", key, "false")
	four := []string{"archive", "distribution", "kit", "simulator"}
	three := []string{"archive", "kit", "simulator"}
	for _, c := range []struct {
		name, skipIn, callerEvent, artifacts, attempt string
		want                                          []string
	}{
		{"nothing recorded", `["distribution"]`, "pull_request", "", "1", nil},
		{"a push to main behind tip", `["distribution"]`, "pull_request", mainBehind, "1", four},
		{"a push to main at tip", `["distribution"]`, "pull_request", mainIdentical, "1", four},
		{"merge group accepts verified main push", `[]`, "merge_group", mainBehind, "1", three},
		{"merge group rejects pull_request artifact", `[]`, "merge_group", prArtifact, "1", nil},
		{"pull_request rejects pull_request artifact", `["distribution"]`, "pull_request", prArtifact, "1", nil},
		{"merge group rejects unmerged merge_group artifact", `[]`, "merge_group", mgArtifact, "1", nil},
		{"rejects push to another branch", `["distribution"]`, "pull_request", otherBranch, "1", nil},
		{"rejects push of a tag named main", `[]`, "merge_group", tagNamedMain, "1", nil},
		{"skips tag named main to find verified main push behind it", `[]`, "merge_group", artifact("11", key, "false") + "," + tagNamedMain + "," + mainBehind, "1", three},
		{"an expired main artifact", `["distribution"]`, "pull_request", artifact("2", key, "true"), "1", nil},
		{"a pass on other files", `["distribution"]`, "pull_request", artifact("2", "ios-passed-0", "false"), "1", nil},
		{"all jobs run again", `["distribution"]`, "pull_request", mainBehind, "2", nil},
		{"push to main records key without skipping lanes", `[]`, "push", mainBehind, "1", nil},
	} {
		got, skipped, err := run(kitReads, c.skipIn, c.callerEvent, c.artifacts, c.attempt)
		if err != nil || got != key || !slices.Equal(skipped, c.want) {
			t.Errorf("%s: skipped %v with key %q, %v, want %v with key %q", c.name, skipped, got, err, c.want, key)
		}
	}
	if got, skipped, err := run("", `["distribution"]`, "pull_request", mainBehind, "1"); err == nil || got != "" || skipped != nil {
		t.Errorf("without the kit's list the step gives key %q and skips %v, %v", got, skipped, err)
	}
	for _, path := range []string{iosSwiftWorkflowPath, "agent/testdata/toolwire/new.json", "ios/App/New.swift", "ios/NewDirectory/New.swift"} {
		if before, after := key, change(path); after == before {
			t.Errorf("%s does not change the key", path)
		} else {
			key = after
		}
	}
}

// A lane may start from a saved build only if losing it costs time alone. Only
// a push to main may save one. A push and a dispatch start from none, so
// either shows what a saved build may have hidden.
func TestIOSSavedBuildsCannotFailALane(t *testing.T) {
	for lane, job := range readWorkflow(t, iosSwiftWorkflowPath).Jobs {
		if _, ok := job.Env["PASSED_RUN"]; ok {
			t.Errorf("%s: still carries PASSED_RUN in env %v", lane, job.Env)
		}
		for _, step := range job.Steps {
			var condition string
			switch {
			case strings.Contains(step.Run, "saved-build.sh restore"):
				condition = "github.event_name == 'pull_request' || github.event_name == 'merge_group'"
				if job.Permissions["actions"] != "read" || job.Permissions["contents"] != "read" {
					t.Errorf("%s: cannot ask GitHub for saved builds with permissions %v", lane, job.Permissions)
				}
			case strings.Contains(step.Run, "saved-build.sh pack"):
				condition = "env.SAVES == 'true'"
				saves := "${{ github.event_name == 'push' "
				if !strings.HasPrefix(job.Env["SAVES"], saves) {
					t.Errorf("%s: saves when %s", lane, job.Env["SAVES"])
				}
			case strings.Contains(stepWithString(step, "name"), "steps.pack."):
				condition = "steps.pack.outputs.name"
			default:
				continue
			}
			if step.If != condition || !step.ContinueOnError {
				t.Errorf("%s: %q runs if %q, continue-on-error %v, want it to run if %q and never fail the lane", lane, step.Name, step.If, step.ContinueOnError, condition)
			}
		}
	}
}

// savedBuildStubs answer for GitHub and Xcode. gh lists runs newest first by
// the branch and event asked for, and holds main's commits apart from the one a
// tag named main points to. xcodebuild notes what it found in the compile cache
// it was told to use and leaves $BUILD there. swift notes which build's tests it
// ran, go builds a hub that only says it is up.
var savedBuildStubs = map[string]string{
	"gh": `#!/usr/bin/env bash
set -euo pipefail
case "$2" in
  */workflows/ios-swift.yml/runs\?*) answer='{"workflow_runs":[
    {"id":11,"event":"push","head_branch":"main","head_sha":"gone"},
    {"id":9,"event":"pull_request","head_branch":"main","head_sha":"c9"},
    {"id":8,"event":"push","head_branch":"other","head_sha":"c8"},
    {"id":4,"event":"push","head_branch":"main","head_sha":"tagged"},
    {"id":3,"event":"push","head_branch":"main","head_sha":"c3"},
    {"id":2,"event":"push","head_branch":"main","head_sha":"c2"},
    {"id":1,"event":"push","head_branch":"main","head_sha":"c1"}]}' ;;
  */compare/refs/heads/main...gone\?*) exit 1 ;;
  */compare/refs/heads/main...tagged\?*) answer='{"status":"diverged"}' ;;
  */compare/refs/heads/main...c[89]\?*) answer='{"status":"ahead"}' ;;
  */compare/refs/heads/main...c3\?*) answer='{"status":"identical"}' ;;
  */compare/refs/heads/main...c[12]\?*) answer='{"status":"behind"}' ;;
  */runs/*/artifacts\?name=*)
    run="${2#*/runs/}"; id="${run%%/*}-${2#*=}"; answer='{"artifacts":[{"id":"gone","expired":true}]}'
    [ ! -e "$ARTIFACTS/$id.zip" ] || answer='{"artifacts":[{"id":"'"$id"'","expired":false}]}' ;;
  */artifacts/*/zip) id="${2%/zip}"; exec cat "$ARTIFACTS/${id##*/}.zip" ;;
  *) echo "unexpected call: $*" >&2; exit 1 ;;
esac
[ "$3" = --jq ]
jq -r "$4" <<<"$answer"
`,
	"xcodebuild": `#!/usr/bin/env bash
for arg; do
  case "$arg" in
    -version) printf 'Xcode 1\nBuild version 1A1\n' ;;
    COMPILATION_CACHE_ENABLE_CACHING=YES) caching=yes ;;
    COMPILATION_CACHE_CAS_PATH=*) cache="${arg#*=}" ;;
    build-for-testing) mkdir -p ios/build/DerivedData/Build/Products; touch ios/build/DerivedData/Build/Products/a.xctestrun ;;
    test-without-building) echo '✔ Test smoke() passed after 0.1 seconds.' ;;
  esac
done
[ -n "${caching:-}" ] && [ -n "${cache:-}" ] || exit 0
cat "$cache/compiled" >"$FOUND" 2>/dev/null
mkdir -p "$cache" && printf %s "$BUILD" >"$cache/compiled"
`,
	"xcrun": "#!/bin/sh\necho device\n",
	"swift": `#!/usr/bin/env bash
set -euo pipefail
command="$1"; shift
[ "${1:-}" != list ] || command=list
while [ $# -gt 0 ]; do
  case "$1" in
    --package-path) compiled="$2/.build/compiled"; shift ;;
    --skip-build) skip=yes ;;
  esac
  shift
done
[ -n "${skip:-}" ] || { mkdir -p "${compiled%/*}"; printf %s "$BUILD" >"$compiled"; }
[ "$command" != build ] || exit 0
[ "$BUILD" = broken ] || ! grep -q broken "$compiled" || exit 1
[ "$command" = list ] || cp "$compiled" "$FOUND"
`,
	"go": `#!/usr/bin/env bash
cat >"$3" <<'EOF'
#!/usr/bin/env bash
echo token >"$HOME/.local/state/evener/auth-token"
echo listening on 127.0.0.1:1
exec sleep 60
EOF
chmod +x "$3"
`,
}

// runSavedBuildLane runs a lane's shipped steps in a checkout and on a runner
// of their own: those that save a build when saveAs names the run to save as,
// and otherwise those that start from one. extraKitSource adds or changes a
// tracked file under EvenerKit before committing the checkout, and passedRun
// sets PASSED_RUN in the runner environment to prove restore ignores it. It
// returns what the build found in its compile cache, or which build's kit
// tests ran, and whether the restore failed.
func runSavedBuildLane(t *testing.T, lane, artifacts, saveAs, passedRun, build string, extraKitSource ...string) (found string, restored error) {
	t.Helper()
	root, bin, runner := t.TempDir(), t.TempDir(), t.TempDir()
	for _, name := range []string{"saved-build.sh", "archive-release.sh", "test-ci-simulator.sh", "test-kit.sh", "test-live.sh"} {
		copyRepositoryFile(t, ".", root, "ios/scripts/"+name, 0o755)
	}
	for _, name := range []string{"ios/Packages/EvenerKit/Package.swift", "scripts/lib/e2e-lib.sh"} {
		copyRepositoryFile(t, ".", root, name, 0o644)
	}
	for _, content := range extraKitSource {
		writeTestFile(t, filepath.Join(root, "ios", "Packages", "EvenerKit", "Sources", "Extra.swift"), []byte(content), 0o644)
	}
	writeTestFile(t, filepath.Join(root, "ios", "scripts", "check-distribution-bundles.sh"), []byte("#!/bin/sh\n"), 0o755)
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "checkout")
	for name, stub := range savedBuildStubs {
		writeTestFile(t, filepath.Join(bin, name), []byte(stub), 0o755)
	}
	output := filepath.Join(runner, "output")
	jobs := readWorkflow(t, iosSwiftWorkflowPath).Jobs
	job := jobs[lane]
	passed := passedRun
	if job.Env["PASSED_RUN"] != "" {
		passed = strings.ReplaceAll(job.Env["PASSED_RUN"], "${{ needs.changes.outputs.passed-run }}", jobs["changes"].Outputs["passed-run"])
		passed = strings.ReplaceAll(passed, "${{ steps.passed.outputs.run }}", passedRun)
	}
	expand := func(value string) string {
		packed, _ := os.ReadFile(output)
		name, _ := strings.CutPrefix(strings.TrimSpace(string(packed)), "name=")
		return strings.NewReplacer("${{ steps.pack.outputs.name }}", name,
			"${{ matrix.part }}", "session", "${{ matrix.tests }}", "-only-testing:Smoke").Replace(value)
	}
	execute := func(step githubActionStep) error {
		cmd := exec.Command("bash", "-e", "-c", expand(step.Run))
		cmd.Dir = root
		cmd.Env = append(gittest.Env(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GITHUB_ACTIONS="+os.Getenv("GITHUB_ACTIONS"),
			"SAVED_BUILD="+job.Env["SAVED_BUILD"], "PASSED_RUN="+passed,
			"ImageVersion=image", "GITHUB_REPOSITORY=owner/repo", "GITHUB_RUN_ID=1",
			"GITHUB_OUTPUT="+output, "ARTIFACTS="+artifacts, "BUILD="+build, "FOUND="+filepath.Join(runner, "found"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s: %v\n%s", step.Run, err, out)
		}
		return err
	}
	for _, step := range job.Steps {
		switch {
		case strings.Contains(step.Run, "saved-build.sh restore"):
			if saveAs == "" {
				restored = execute(step)
			}
		case strings.Contains(step.Run, "saved-build.sh pack"):
			if saveAs != "" {
				if err := execute(step); err != nil {
					t.Fatal(err)
				}
			}
		case strings.Contains(stepWithString(step, "name"), "steps.pack."):
			if saveAs != "" {
				zipArtifact(t, filepath.Join(root, stepWithString(step, "path")), filepath.Join(artifacts, saveAs+"-"+expand(stepWithString(step, "name"))+".zip"))
			}
		case strings.Contains(step.Run, "ios/scripts/"):
			if err := execute(step); err != nil {
				t.Fatal(err)
			}
		}
	}
	content, _ := os.ReadFile(filepath.Join(runner, "found"))
	return string(content), restored
}

// zipArtifact stores a file as upload-artifact does, which takes a name once in
// a run.
func zipArtifact(t *testing.T, path, zipPath string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(zipPath); err == nil {
		t.Fatalf("%s is saved twice", filepath.Base(zipPath))
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	entry, err := archive.Create(filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, zipPath, buffer.Bytes(), 0o644)
}

// The lane's own build on a pull request finds what its build on main compiled,
// and nothing that anyone else saved.
func TestIOSSavedBuildReachesTheNextBuild(t *testing.T) {
	for _, tool := range []string{"jq", "unzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	lanes := []string{"archive", "simulator"}
	artifacts := t.TempDir()
	for _, lane := range lanes {
		// Run 3 saved nothing.
		for run, build := range map[string]string{"9": "pull request", "8": "branch", "4": "tag", "2": "newest", "1": "older"} {
			if found, _ := runSavedBuildLane(t, lane, artifacts, run, "", lane+" "+build); found != "" {
				t.Errorf("a push started %s from %q, want a build from scratch", lane, found)
			}
		}
	}
	for _, lane := range lanes {
		if found, err := runSavedBuildLane(t, lane, artifacts, "", "", "next"); err != nil || found != lane+" newest" {
			t.Errorf("%s started from %q, %v, want the newest that a push to main saved", lane, found, err)
		}
		if found, err := runSavedBuildLane(t, lane, t.TempDir(), "", "", "next"); err != nil || found != "" {
			t.Errorf("with nothing saved %s started from %q, %v", lane, found, err)
		}
	}

	// The newest are cut short: nothing of them may be left to build on.
	saved, err := filepath.Glob(filepath.Join(artifacts, "2-*.zip"))
	if err != nil || len(saved) != len(lanes) {
		t.Fatalf("run 2 saved %v, %v, want one artifact for each lane", saved, err)
	}
	for _, path := range saved {
		whole, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, whole[:len(whole)/2], 0o644)
	}
	for _, lane := range lanes {
		if found, err := runSavedBuildLane(t, lane, artifacts, "", "", "next"); err == nil || found != "" {
			t.Errorf("with half an artifact %s started from %q, %v", lane, found, err)
		}
	}
}

// Pairing runs the kit's tests only when a push to main whose commit
// refs/heads/main holds compiled the exact same EvenerKit tree, rejecting
// pull_request, non-main branch, and tag-named-main runs, and otherwise
// compiles them itself.
func TestIOSPairingRunsThePassedKitTests(t *testing.T) {
	for _, tool := range []string{"jq", "unzip", "perl", "pgrep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}

	// Only untrusted runs saved a kit artifact (PR run 9, other-branch push 8,
	// tag-named-main push 4): even if PASSED_RUN points straight at them,
	// pairing must reject every one and compile from scratch.
	untrustedOnly := t.TempDir()
	for run, build := range map[string]string{"9": "pull-request", "8": "branch", "4": "tag"} {
		runSavedBuildLane(t, "kit", untrustedOnly, run, "", build)
	}
	t.Setenv("GITHUB_ACTIONS", "true")
	for _, passedRun := range []string{"", "9", "8", "4"} {
		if ran, err := runSavedBuildLane(t, "pairing", untrustedOnly, "", passedRun, "next"); err != nil || ran != "next" {
			t.Errorf("untrusted runs with PASSED_RUN=%q: pairing ran %q (%v), want fresh build %q", passedRun, ran, err, "next")
		}
	}

	// Verified main push runs (run 2 behind tip, run 1 older) alongside
	// untrusted runs (9, 8, 4): pairing takes the newest verified main push on
	// matching EvenerKit files and compiles from scratch when EvenerKit changes.
	artifacts := t.TempDir()
	for run, build := range map[string]string{"11": "gone", "9": "pull-request", "8": "branch", "4": "tag", "2": "main-newest", "1": "main-older"} {
		runSavedBuildLane(t, "kit", artifacts, run, "", build)
	}
	if ran, err := runSavedBuildLane(t, "pairing", artifacts, "", "9", "next"); err != nil || ran != "main-newest" {
		t.Errorf("matching EvenerKit tree: pairing ran %q (%v), want %q", ran, err, "main-newest")
	}
	if ran, err := runSavedBuildLane(t, "pairing", artifacts, "", "", "next", "public let changed = true\n"); err != nil || ran != "next" {
		t.Errorf("modified EvenerKit tree: pairing ran %q (%v), want fresh build %q", ran, err, "next")
	}

	// Run 3 (identical to refs/heads/main tip) saved a broken kit build that
	// fails to load: pairing falls back to compiling from scratch.
	brokenArtifacts := t.TempDir()
	runSavedBuildLane(t, "kit", brokenArtifacts, "3", "", "broken")
	if ran, _ := runSavedBuildLane(t, "pairing", brokenArtifacts, "", "", "next"); ran != "next" {
		t.Errorf("broken kit tests: pairing ran %q, want %q", ran, "next")
	}

	// Damaged zip on main run 3: restore fails without failing the lane, and
	// pairing compiles from scratch.
	damagedArtifacts := t.TempDir()
	runSavedBuildLane(t, "kit", damagedArtifacts, "3", "", "main-tip")
	saved, err := filepath.Glob(filepath.Join(damagedArtifacts, "3-*.zip"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("run 3 saved %v, %v, want one kit artifact", saved, err)
	}
	writeTestFile(t, saved[0], []byte("damaged"), 0o644)
	if ran, err := runSavedBuildLane(t, "pairing", damagedArtifacts, "", "", "next"); err == nil || ran != "next" {
		t.Errorf("damaged kit artifact: pairing ran %q, restore err %v, want fresh build %q after restore error", ran, err, "next")
	}

	// A developer's Mac (GITHUB_ACTIONS unset) never trusts a pre-existing .build.
	t.Setenv("GITHUB_ACTIONS", "")
	if ran, _ := runSavedBuildLane(t, "pairing", artifacts, "", "", "next"); ran != "next" {
		t.Errorf("developer Mac: pairing ran %q, want %q", ran, "next")
	}
}
