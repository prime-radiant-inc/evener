package cilanes

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// The catalog names ci.yml's jobs and matrix cells by hand, so this pins
// them: each catalog job exists and reads its own name from the skip
// output, each matrix lane is a cell of that job's matrix under the key the
// exclude output uses, and each cell of a catalogued job is catalogued. A
// cell the catalog missed would be skipped with the rest of its job, never
// having been planned.
func TestCatalogMatchesTheWorkflow(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			If       string `yaml:"if"`
			Strategy struct {
				Matrix map[string]any `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, l := range reach.Catalog {
		job, ok := workflow.Jobs[l.Job]
		if !ok {
			t.Errorf("%s: no such job in ci.yml", l.ID())
			continue
		}
		// A lane that reads every file runs for every change.
		if l.WholeTree {
			continue
		}
		if !strings.Contains(job.If, "outputs.skip") || !strings.Contains(job.If, "'"+l.Job+"'") {
			t.Errorf("%s: if %q does not read its own name from the skip output", l.ID(), job.If)
		}
		if l.Cell == "" {
			continue
		}
		key := matrixKeys[l.Job]
		values, _ := job.Strategy.Matrix[key].([]any)
		if !slices.ContainsFunc(values, func(v any) bool { return v == l.Cell }) {
			t.Errorf("%s: matrix %s = %v lacks the cell", l.ID(), key, values)
		}
		exclude, _ := job.Strategy.Matrix["exclude"].(string)
		if !strings.Contains(exclude, "outputs.exclude_"+strings.ReplaceAll(l.Job, "-", "_")) {
			t.Errorf("%s: matrix exclude %q does not read the job's exclude output", l.ID(), exclude)
		}
	}
	for name, job := range workflow.Jobs {
		// A job catalogued as one lane (web-browser) runs or skips whole.
		if _, perCell := matrixKeys[name]; !perCell {
			continue
		}
		for key, values := range job.Strategy.Matrix {
			cells, ok := values.([]any)
			if !ok {
				continue
			}
			if key != matrixKeys[name] {
				t.Errorf("%s: matrix key %q is not the catalog's %q", name, key, matrixKeys[name])
				continue
			}
			for _, cell := range cells {
				if !slices.ContainsFunc(reach.Catalog, func(l reach.Lane) bool { return l.Job == name && l.Cell == cell }) {
					t.Errorf("%s: matrix cell %v is not in the catalog", name, cell)
				}
			}
		}
	}
}

// The agent sandbox's tests of a real bwrap run in a step of a tests cell that
// tests other packages.
func TestTheCellThatRunsTheRealBwrapStepTestsTheSandbox(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				If  string            `yaml:"if"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	cell := ""
	for _, step := range workflow.Jobs["tests-parts"].Steps {
		if step.Env["EVENER_TEST_BWRAP_PROBE_REQUIRED"] != "" {
			if match := regexp.MustCompile(`^matrix\.scope == '([\w-]+)'$`).FindStringSubmatch(step.If); match != nil {
				cell = match[1]
			}
		}
	}
	if cell == "" {
		t.Fatal("no step of one tests cell requires a real bwrap")
	}
	lane := slices.IndexFunc(reach.Catalog, func(l reach.Lane) bool { return l.ID() == "tests-parts/"+cell })
	if lane < 0 || !reach.Catalog[lane].RunsPackage("agent/sandbox", "agent") {
		t.Errorf("a change to the sandbox skips %s, which runs its tests", cell)
	}
}
