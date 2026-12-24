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
		name, branch, queueBase string
		want                    []string
	}{
		{"pull request", "merge", "", []string{"distribution"}},
		{"merge group that affects some lanes", "queue", base, nil},
		{"merge group that affects none", "queue-docs", base, all},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			repo, output := filepath.Join(dir, "repo"), filepath.Join(dir, "output")
			gittest.Run(t, dir, "clone", "-q", "--depth=2", "--branch", c.branch, "file://"+origin, repo)
			cmd := exec.Command("bash", "-e", "-c", step.Run)
			cmd.Dir = repo
			cmd.Env = append(gittest.Env(), "QUEUE_BASE="+c.queueBase, "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)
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
	if got, want := jobs["kit"].Steps[0].With["sparse-checkout"], "${{ needs.changes.outputs.kit-reads }}"; got != want {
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
	if len(qualification.Steps) != 1 || qualification.Steps[0].Env["RESULTS"] != "${{ toJSON(needs) }}" {
		t.Fatalf("qualification's steps = %+v, want one that reads every lane's result", qualification.Steps)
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
