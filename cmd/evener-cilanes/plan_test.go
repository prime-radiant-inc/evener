package cilanes

import (
	"maps"
	"strings"
	"testing"
)

// A lane that reads the whole repository runs for every change, so its job is
// never among those that a pull request skips.
func TestOutputsNameSkippedJobsAndExcludedCells(t *testing.T) {
	leaf := "package leaf\n\nconst More = 1\n"
	got := outputsOf(t, nil, map[string]*string{"agent/leaf/leaf.go": &leaf})
	want := map[string]string{
		"skip":                       `["web-unit","web-browser","native","api-package","race-root-parts","hub-integration"]`,
		"exclude_tests_parts":        `[{"scope":"root-hub-1"},{"scope":"root-hub-2"},{"scope":"root-cli"},{"scope":"root-repo"},{"scope":"root-index"},{"scope":"root-internal"},{"scope":"root-rest"}]`,
		"exclude_race_root_parts":    `[]`,
		"exclude_race_module_shards": `[{"scope":"nonagent"}]`,
		"exclude_fuzz_parts":         `[]`,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("outputs = %q\nwant %q", got, want)
	}
}

// A change to the toolchain, one to the programs that place the files, and one
// that names no path run everything.
func TestOutputsForAFullRunSkipNothing(t *testing.T) {
	more := "package gate\n"
	for name, edits := range map[string]map[string]*string{
		"the make targets":       {"Makefile": &more},
		"the pull request plan":  {"cmd/evener-cilanes/plan.go": &more},
		"the shadow gate":        {"cmd/evener-gate/shadow.go": &more},
		"no changed path at all": nil,
	} {
		t.Run(name, func(t *testing.T) {
			got := outputsOf(t, nil, edits)
			want := map[string]string{
				"skip":                       `[]`,
				"exclude_tests_parts":        `[]`,
				"exclude_race_root_parts":    `[]`,
				"exclude_race_module_shards": `[]`,
				"exclude_fuzz_parts":         `[]`,
			}
			if !maps.Equal(got, want) {
				t.Fatalf("outputs = %q\nwant %q", got, want)
			}
		})
	}
}

func parseOutputs(t *testing.T, text string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for line := range strings.Lines(text) {
		name, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok {
			t.Fatalf("output line %q is not name=value", line)
		}
		got[name] = value
	}
	return got
}
