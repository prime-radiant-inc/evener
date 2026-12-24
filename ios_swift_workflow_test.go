package evener_test

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	iosSwiftWorkflowPath = ".github/workflows/ios-swift.yml"
	iosTreeRestore       = "./.github/actions/ios-build-tree/restore"
	iosTreeSave          = "./.github/actions/ios-build-tree/save"
)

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
	cmd.Stdin = strings.NewReader(strings.Join(changed, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci-lanes.py: %v", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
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
		{"one path among many", []string{"README.md", "ios/fastlane/Fastfile", "ios/README.md"}, []string{"distribution"}},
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

// A lane wrongly skipped on a pull request still runs in the merge group,
// because a merge group runs every lane unless the candidate affects none.
func TestIOSMergeGroupsSkipAllLanesOrNone(t *testing.T) {
	for _, step := range readWorkflow(t, iosSwiftWorkflowPath).Jobs["changes"].Steps {
		if step.ID != "lanes" {
			continue
		}
		if got, want := step.Env["SKIP"], "${{ github.event_name == 'merge_group' && 'all' || 'each' }}"; got != want {
			t.Errorf("SKIP = %q, want %q", got, want)
		}
		if !strings.Contains(step.Run, `ci-lanes.py --skip "$SKIP"`) {
			t.Errorf("the lanes step does not pass SKIP on:\n%s", step.Run)
		}
		return
	}
	t.Fatal("the changes job has no lanes step")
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

	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	verdict := func(changes, skip string, results map[string]string) string {
		needs := map[string]any{"changes": map[string]any{"result": changes, "outputs": map[string]string{"skip": skip}}}
		for lane, result := range results {
			needs[lane] = map[string]any{"result": result}
		}
		data, err := json.Marshal(needs)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(jq, "-r", workflow.Env["REQUIRE_LANES"])
		cmd.Stdin = strings.NewReader(string(data))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("jq: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	for _, c := range []struct {
		name, changes, skip, kit, archive, want string
	}{
		{"both pass", "success", "[]", "success", "success", "true"},
		{"the change skips one", "success", `["archive"]`, "success", "skipped", "true"},
		{"one fails", "success", `["archive"]`, "failure", "skipped", "false"},
		{"one is skipped unnamed", "success", `["kit"]`, "skipped", "skipped", "false"},
		{"one is cancelled", "success", "[]", "cancelled", "success", "false"},
		{"changes names none", "success", "", "success", "skipped", "false"},
		{"changes fails", "failure", `["archive"]`, "success", "skipped", "false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := verdict(c.changes, c.skip, map[string]string{"kit": c.kit, "archive": c.archive}); got != c.want {
				t.Errorf("verdict = %s, want %s", got, c.want)
			}
		})
	}
}

// Both halves of the kit get one pattern, one to select by and one to skip
// by, so together they run every test. Runs the shipped step and script with
// a stub swift, and reads what each half would have asked for.
func TestIOSKitHalvesAreComplements(t *testing.T) {
	kit := readCacheWorkflow(t, iosSwiftWorkflowPath)["kit"]
	parts, _ := kit.Strategy.Matrix["part"].([]any)
	if len(parts) != 2 {
		t.Fatalf("kit parts = %v, want two", parts)
	}
	var run string
	for _, step := range kit.Steps {
		if strings.Contains(step.Run, "test-kit.sh") {
			run = step.Run
		}
	}
	script, err := filepath.Abs("ios/scripts/test-kit.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	scripts := filepath.Join(dir, "ios", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	shipped, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "test-kit.sh"), shipped, 0o755); err != nil {
		t.Fatal(err)
	}
	asked := filepath.Join(dir, "asked")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$ASKED\"\n"
	if err := os.WriteFile(filepath.Join(dir, "swift"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	patterns := map[string]string{}
	for _, part := range parts {
		name, _ := part.(string)
		cmd := exec.Command("bash", "-c", strings.ReplaceAll(run, "${{ matrix.part }}", name))
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "ASKED="+asked)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("kit part %s: %v\n%s", name, err, out)
		}
		data, err := os.ReadFile(asked)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(strings.TrimSpace(string(data)), "\n")
		for i, arg := range args[:len(args)-1] {
			if arg == "--filter" || arg == "--skip" {
				if patterns[arg] != "" {
					t.Errorf("part %s passes a second %s", name, arg)
				}
				patterns[arg] = args[i+1]
			}
		}
	}
	if patterns["--filter"] == "" || patterns["--filter"] != patterns["--skip"] {
		t.Errorf("the halves select by %q and skip by %q, want one pattern", patterns["--filter"], patterns["--skip"])
	}
}

// Only a build from scratch may be saved, or an error in one tree would ride
// into every later one; a push to main always is one. A kind has one saver,
// whose delete covers that kind and no other.
func TestIOSBuildTreesAreSavedFromScratch(t *testing.T) {
	workflow := readWorkflow(t, iosSwiftWorkflowPath)
	if got, want := workflow.Env["FROM_SCRATCH"], "${{ github.event_name == 'push' || inputs.from-scratch == true }}"; got != want {
		t.Errorf("FROM_SCRATCH = %q, want %q", got, want)
	}
	restored := map[string]int{}
	saved := map[string]int{}
	for name, job := range readCacheWorkflow(t, iosSwiftWorkflowPath) {
		kind := ""
		for _, step := range job.Steps {
			switch step.Uses {
			case iosTreeRestore:
				kind = step.With["kind"]
				restored[kind]++
				if got := step.With["from-scratch"]; got != "${{ env.FROM_SCRATCH }}" {
					t.Errorf("%s: from-scratch = %q", name, got)
				}
			case iosTreeSave:
				saved[kind]++
				if !strings.HasPrefix(step.If, "env.FROM_SCRATCH == 'true'") {
					t.Errorf("%s: save if = %q, want it held to a build from scratch", name, step.If)
				}
				if job.Permissions["actions"] != "write" {
					t.Errorf("%s: deletes a superseded tree without actions: write", name)
				}
			}
		}
	}
	for kind := range restored {
		if saved[kind] != 1 {
			t.Errorf("%d jobs save %q, want 1", saved[kind], kind)
		}
		for other := range restored {
			if other != kind && strings.HasPrefix(other, kind+"-") {
				t.Errorf("deleting %q would delete %q", kind, other)
			}
		}
	}

	var deletes string
	for _, step := range readActionSteps(t, ".github/actions/ios-build-tree/save/action.yml") {
		switch {
		case strings.Contains(step.Run, "gh cache delete"):
			deletes = step.Run
		case strings.HasPrefix(step.Uses, "actions/cache/save@") && deletes == "":
			t.Error("the save comes before the delete, so two generations sit in the budget")
		}
	}
	sha, older := strings.Repeat("a", 40), strings.Repeat("b", 40)
	entries := strings.Join([]string{
		"1 ios-deriveddata-kit-1-xcode-27C1-" + older,
		"2 ios-deriveddata-kit-2-xcode-27C1-" + sha,
		"3 ios-deriveddata-archive-1-xcode-27C1-" + older,
		"4 go-tests-root-ubuntu24-amd64-go1.27.4-" + older,
	}, "\n")
	vars := map[string]string{
		"GITHUB_REF":                   "refs/heads/main",
		"IOS_BUILD_TREE_DELETE_PREFIX": "ios-deriveddata-kit-",
		"IOS_BUILD_TREE_KEY":           "ios-deriveddata-kit-2-xcode-27C1-" + sha,
		"GH_STUB_ENTRIES":              entries,
	}
	if _, calls := runCacheDeleteScript(t, deletes, vars); !slices.Equal(deletedIDs(calls), []string{"1"}) {
		t.Errorf("deleted %v, want the older kit tree alone", deletedIDs(calls))
	}
	vars["GH_STUB_LIST_FAILS"] = "true"
	if _, calls := runCacheDeleteScript(t, deletes, vars); len(deletedIDs(calls)) != 0 {
		t.Errorf("deleted %v without a listing", deletedIDs(calls))
	}
}

// What a build tool sees after restore: the recorded time on everything that
// is as it was, and the checkout's own later time on everything else.
func TestIOSBuildTreeRestoresTimesOfUnchangedSources(t *testing.T) {
	record := filepath.Join(t.TempDir(), "sources.json")
	command := func(mode, root string) {
		t.Helper()
		if out, err := exec.Command("ios/scripts/build-tree.py", mode, record, root).CombinedOutput(); err != nil {
			t.Fatalf("build-tree.py %s: %v\n%s", mode, err, out)
		}
	}
	// checkout writes the files and dates the whole tree.
	checkout := func(files map[string]string, at time.Time) string {
		t.Helper()
		root := t.TempDir()
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("same.swift", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.Type()&fs.ModeSymlink != 0 {
				return err
			}
			return os.Chtimes(path, at, at)
		})
		if err != nil {
			t.Fatal(err)
		}
		return root
	}

	// A fraction of a second must survive: the tools compare it.
	built := time.Unix(1_700_000_000, 123_456_000)
	later := built.Add(48 * time.Hour)
	command("record", checkout(map[string]string{
		"same.swift":         "1",
		"changed.swift":      "1",
		"kept/same.swift":    "1",
		"grown/same.swift":   "1",
		"shrunk/same.swift":  "1",
		"shrunk/gone.swift":  "1",
		"build/output.o":     "1",
		"kept/.build/output": "1",
	}, built))
	root := checkout(map[string]string{
		"same.swift":         "1",
		"changed.swift":      "2",
		"kept/same.swift":    "1",
		"grown/same.swift":   "1",
		"grown/new.swift":    "1",
		"shrunk/same.swift":  "1",
		"build/output.o":     "1",
		"kept/.build/output": "1",
	}, later)
	command("restore", root)
	for path, want := range map[string]time.Time{
		"same.swift":         built,
		"kept":               built,
		"kept/same.swift":    built,
		"grown/same.swift":   built,
		"shrunk/same.swift":  built,
		"changed.swift":      later,
		"grown":              later,
		"grown/new.swift":    later,
		"shrunk":             later,
		"build/output.o":     later,
		"kept/.build/output": later,
	} {
		info, err := os.Stat(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(want) {
			t.Errorf("%s is dated %v, want %v", path, info.ModTime(), want)
		}
	}
}
