package evener_test

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ceilingTestFunc matches a top-level Go test definition: "func Name(t *testing.T)".
var ceilingTestFunc = regexp.MustCompile(`^func (\w+)\(t \*testing\.T\)`)

// ceilingMap reads testing-budget.json's perTestCeiling as test name -> ceiling
// seconds.
func ceilingMap(t *testing.T) map[string]float64 {
	t.Helper()
	raw, err := os.ReadFile("testing-budget.json")
	if err != nil {
		t.Fatalf("read testing-budget.json: %v", err)
	}
	var budget struct {
		Ceilings map[string]float64 `json:"perTestCeiling"` //nolint:tagliatelle // testing-budget.json's key, camelCase beside perTestCeilingSeconds
	}
	if err := json.Unmarshal(raw, &budget); err != nil {
		t.Fatalf("parse testing-budget.json: %v", err)
	}
	return budget.Ceilings
}

// ceilingMapNames reads testing-budget.json's per-test ceiling names.
func ceilingMapNames(t *testing.T) []string {
	t.Helper()
	ceilings := ceilingMap(t)
	names := make([]string, 0, len(ceilings))
	for name := range ceilings {
		names = append(names, name)
	}
	if len(names) == 0 {
		t.Fatal("testing-budget.json's perTestCeiling names no tests to check")
	}
	slices.Sort(names)
	return names
}

// ceilingDeclarations runs the audit's real git grep over the tracked *_test.go
// files and returns, per class-member name, the set of files defining it.
//
// The audit forces git's output shape on the command line: a developer's
// grep.column setting would turn "<file>:<line>:<content>" into
// "<file>:<line>:<column>:<content>", and color.grep=always wraps the line in
// ANSI escapes (color.ui=false does not override the more specific color.grep),
// so either way every declaration would look missing. --no-color and the -c
// overrides outrank a config file, and -n pins line numbers on regardless of
// grep.lineNumber. extraEnv is the test seam that proves that override.
func ceilingDeclarations(t *testing.T, names, extraEnv []string) map[string]map[string]bool {
	t.Helper()
	var alternates []string
	for _, name := range names {
		alternates = append(alternates, regexp.QuoteMeta(name))
	}
	pattern := `^func (` + strings.Join(alternates, "|") + `)\(t \*testing\.T\)`
	cmd := exec.Command("git",
		"-c", "grep.column=false",
		"-c", "grep.break=false",
		"-c", "grep.heading=false",
		"grep", "--no-color", "-n", "-E", pattern, "--", "*_test.go")
	cmd.Env = append([]string{"LC_ALL=C"}, append(os.Environ(), extraEnv...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git grep for the class-map test names: %v", err)
	}

	defined := map[string]map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		// git grep -n prints "<file>:<line>:<content>"; the content can itself
		// hold colons, so split off only the first two fields and key the
		// definition by FILE, not by line number (two files can share a line).
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		file, decl := parts[0], parts[2]
		m := ceilingTestFunc.FindStringSubmatch(decl)
		if m == nil {
			continue
		}
		if defined[m[1]] == nil {
			defined[m[1]] = map[string]bool{}
		}
		defined[m[1]][file] = true
	}
	return defined
}

// TestTimingBudgetCeilingNamesMatchTheTree pins testing-budget.json's
// perTestCeiling against the tree it classifies (#4601). The map is
// hand-edited and membership is by bare test name, so two silent failure modes
// are possible and both are caught here:
//
//   - a name that is a typo or a stale rename matches no test, so that test
//     quietly falls back to the warn-only flat ceiling and its enforcement is
//     lost with no signal;
//   - a name defined in more than one package would classify tests in a package
//     the class never meant, enforcing the wrong number against them.
//
// git grep is a real external tool, not a faked one: it pins each name to the
// single *_test.go that defines it.
func TestTimingBudgetClassMapNamesMatchTheTree(t *testing.T) {
	names := ceilingMapNames(t)
	defined := ceilingDeclarations(t, names, nil)
	for _, name := range names {
		files := defined[name]
		switch {
		case len(files) == 0:
			t.Errorf("testing-budget.json's perTestCeiling names %s, which no *_test.go defines; "+
				"a renamed or typo'd name silently drops that test's enforcement to the warn-only flat ceiling", name)
		case len(files) > 1:
			paths := slices.Collect(maps.Keys(files))
			t.Errorf("testing-budget.json's perTestCeiling names %s, defined in %d files (%s); "+
				"membership is by bare name, so this classifies every package's test of that name", name, len(files), strings.Join(paths, ", "))
		}
	}
}

// TestTimingBudgetCeilingAuditIgnoresGrepFormattingConfig pins RoboRev's
// findings on PR #4610: the audit must not read a developer's grep output
// formatting. With grep.column=true a plain `git grep -n` prints
// "<file>:<line>:<column>:<content>"; with color.grep=always it wraps the line
// in ANSI escapes (color.ui=false does not override the more specific
// color.grep). Either makes the file:line:content parser reject the line and
// report every ceiling name as missing, reddening a valid checkout. The audit
// disables both on the command line, which outranks a config file, so it finds
// the same declarations with the settings on as off.
func TestTimingBudgetClassMapAuditIgnoresGrepFormattingConfig(t *testing.T) {
	names := ceilingMapNames(t)
	want := ceilingDeclarations(t, names, nil)
	if len(want) != len(names) {
		t.Fatalf("fixture check: the audit found %d of %d ceiling names with no formatting config", len(want), len(names))
	}
	first := names[0]
	if len(want[first]) != 1 {
		t.Fatalf("fixture check: %s should be defined in exactly one file, got %v", first, want[first])
	}

	cases := map[string]string{
		"column":         "[grep]\n\tcolumn = true\n",
		"color.grep":     "[color]\n\tgrep = always\n",
		"column + color": "[grep]\n\tcolumn = true\n[color]\n\tgrep = always\n",
	}
	for name, cfgBody := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "gitconfig")
			writeAuditScriptFixture(t, cfg, cfgBody)
			got := ceilingDeclarations(t, names, []string{"GIT_CONFIG_GLOBAL=" + cfg, "GIT_CONFIG_NOSYSTEM=1"})
			if len(got) != len(want) {
				t.Fatalf("with %s set the audit found %d of %d names; it is reading git's formatted output", name, len(got), len(want))
			}
			if len(got[first]) != 1 {
				t.Fatalf("with %s set, %s resolved to %v, want exactly one file", name, first, got[first])
			}
		})
	}
}

// TestTimingBudgetRunnerBoundTestsStayUnnamed pins the 2026-10-14 ruling (issue
// #4615): four groups of tests whose wall time tracks how busy the runner is, not
// the code, were removed from the ceiling map so they fall back to the flat
// warn-only perTestCeilingSeconds. The kept names are asserted too, so this fails
// on an emptied or renamed map and not only on a re-added runner-bound test.
func TestTimingBudgetRunnerBoundTestsStayUnnamed(t *testing.T) {
	ceilings := ceilingMap(t)
	for _, tc := range []struct {
		name   string
		wantIn bool
	}{
		// Runner-bound: removed by #4615, must stay unnamed.
		{name: "TestCrossCompileWindows"},
		{name: "TestServeDevUsageAndUnknownSubcommand"},
		{name: "TestInstallHomeGeneratedHome"},
		{name: "TestInstallFailsWhenABinaryCopyFails"},
		{name: "TestAppendEntryByEntryMatchesTheReference"},
		{name: "TestChangedSinceReturnsWhatLaterEntriesChanged"},
		{name: "TestCorruptSidecarRebuilds"},
		{name: "TestItemTurnsFromEntriesAvoidsFileScanAndDecode"},
		{name: "TestModuleRunnerRunsSelectedModulesWithPrivateHomes"},
		{name: "TestModuleRunnerRefusesAZeroTestRun"},
		{name: "TestModuleRunnerPropagatesAModuleFailure"},
		{name: "TestModuleRunnerHonorsWaveOverrides"},
		{name: "TestModuleRunnerEnumerationHonorsTheCallersBuildFlags"},
		{name: "TestModuleRunnerCapturesTheTimingRowsItAlreadyRan"},
		// Tests whose wall time tracks the runner's load, moved off kept classes.
		{name: "TestLoadSessionJobActivityTree_TuesdayFullyFoldsAndFullyPaginates"},
		{name: "TestE2E_RetireOverlappedByAnotherOwnershipAction"},
		// Kept: one representative per former class, so an emptied map fails.
		{name: "TestDelegateUpdateArrivingMidTurnIsNotRerunWhenTheMarkerCannotBeWritten", wantIn: true},
		{name: "TestHostDeployFilesystemSafety", wantIn: true},
		{name: "TestSessionActivityReportCaptureBudgetPreservesPageContinuation", wantIn: true},
		{name: "TestDaemonRetirementProcessDirectPositiveExits", wantIn: true},
		{name: "TestMemoryEvalIsolation", wantIn: true},
		{name: "TestGitCloneSurvivesAHookThatOrphansAPipeHolder", wantIn: true},
		{name: "TestE2E_StopIsOfferedWheneverTheWireSaysActive", wantIn: true},
	} {
		_, ok := ceilings[tc.name]
		switch {
		case ok && !tc.wantIn:
			t.Errorf("testing-budget.json's perTestCeiling still names the runner-bound test %q; "+
				"the 2026-10-14 ruling (#4615) removed it so it stays on the flat warn-only ceiling", tc.name)
		case !ok && tc.wantIn:
			t.Errorf("testing-budget.json's perTestCeiling no longer names the kept test %q", tc.name)
		}
	}
}
