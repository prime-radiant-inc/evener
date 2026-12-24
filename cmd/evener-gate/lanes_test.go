package gate

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// matrixKeys names the matrix variable of each job the catalog lists by cell.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
}

type workflowJob struct {
	If              string   `yaml:"if"`
	Needs           []string `yaml:"needs"`
	ContinueOnError bool     `yaml:"continue-on-error"`
	Steps           []struct {
		ContinueOnError bool `yaml:"continue-on-error"`
	} `yaml:"steps"`
}

func readRealWorkflow(t *testing.T) (map[string]workflowJob, map[string]map[string]any) {
	t.Helper()
	data, err := os.ReadFile("../../" + workflowFile)
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	jobs, err := readWorkflowJobs(memoryTree(map[string]string{workflowFile: string(data)}))
	if err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs, jobs
}

// requiredChecks are the jobs the main branch requires.
var requiredChecks = []string{"static", "web", "race-root", "race-modules", "tests", "fuzz"}

// The catalog names ci.yml's jobs and matrix cells by hand, so this pins them:
// each lane is a job or a cell of one, each cell of a job listed by cell is a
// lane, and so is every job a required check needs. One the catalog missed
// would never be recorded.
func TestCatalogMatchesTheWorkflow(t *testing.T) {
	workflow, jobs := readRealWorkflow(t)
	byJob := map[string][]string{}
	for _, l := range catalog {
		byJob[l.job] = append(byJob[l.job], l.cell)
	}
	for job, cells := range byJob {
		if _, ok := jobs[job]; !ok {
			t.Errorf("%s: no such job in ci.yml", job)
			continue
		}
		names, err := displayNames(job, jobs[job])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(cells)
		if got := slices.Sorted(maps.Keys(names)); cells[0] != "" && !slices.Equal(got, cells) {
			t.Errorf("%s has the cells %q, and the catalog %q", job, got, cells)
		}
	}
	for _, check := range requiredChecks {
		for _, need := range append(workflow[check].Needs, check) {
			// The aggregates and the pull request plan test nothing themselves.
			if byJob[need] == nil && need != "changes" && (need != check || len(workflow[check].Needs) < 2) {
				t.Errorf("%s needs %s, which is no lane", check, need)
			}
		}
	}
}

// The shadow gate decides nothing: no job waits for one of its jobs, none of
// its steps can fail its job, and neither job keeps a cancelled run, and so the
// newer run of the same pull request, waiting.
func TestTheShadowGateCannotReachAnotherJob(t *testing.T) {
	const judge, record = "gate-shadow-judge", "gate-shadow-record"
	workflow, _ := readRealWorkflow(t)
	for name, job := range workflow {
		if name == record {
			continue
		}
		if slices.Contains(job.Needs, judge) || slices.Contains(job.Needs, record) {
			t.Errorf("%s waits for the shadow gate", name)
		}
	}
	for _, name := range []string{judge, record} {
		job, ok := workflow[name]
		if !ok || !job.ContinueOnError || len(job.Steps) == 0 {
			t.Errorf("%s = %+v", name, job)
		}
		for i, step := range job.Steps {
			if !step.ContinueOnError {
				t.Errorf("%s: step %d can fail the job", name, i)
			}
		}
		if strings.Contains(job.If, "always()") {
			t.Errorf("%s runs in a cancelled run", name)
		}
	}
	if needs := workflow[judge].Needs; len(needs) != 0 {
		t.Errorf("%s waits for %q", judge, needs)
	}
	for _, l := range catalog {
		if !slices.Contains(workflow[record].Needs, l.job) {
			t.Errorf("%s does not wait for %s", record, l.job)
		}
	}
}

// Proofs are credited by the display name GitHub gives a job, so every lane
// of the real workflow must have one the engine can work out, and no other
// job may share it.
func TestEveryLaneHasADisplayNameOfItsOwn(t *testing.T) {
	_, jobs := readRealWorkflow(t)
	names, err := (&analysis{jobs: jobs}).laneNames()
	if err != nil {
		t.Fatal(err)
	}
	named := slices.Collect(maps.Values(names))
	for _, id := range allLaneIDs() {
		if !slices.Contains(named, id) {
			t.Errorf("%s has no display name", id)
		}
	}
}
