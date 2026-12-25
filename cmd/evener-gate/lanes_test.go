package gate

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// matrixKeys names the matrix variable of each job the catalog lists by cell.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
	"fuzz-parts":         "part",
}

type workflowJob struct {
	If              string   `yaml:"if"`
	Needs           []string `yaml:"needs"`
	ContinueOnError bool     `yaml:"continue-on-error"`
	Steps           []struct {
		ContinueOnError bool `yaml:"continue-on-error"`
		With            struct {
			Name          string `yaml:"name"`
			RetentionDays int    `yaml:"retention-days"`
		} `yaml:"with"`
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
	jobs, err := readWorkflowJobs(data)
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
		byJob[l.Job] = append(byJob[l.Job], l.Cell)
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

// contexts matches what a step takes from outside its tree.
var contexts = regexp.MustCompile(`\b(?:github|inputs|vars|secrets|needs)\.[\w.]+`)

// neutral contexts name the run or the tree, or let a step in.
var neutral = []string{"github.sha", "github.run_id", "github.run_attempt", "github.repository", "github.token"}

// harmless steps use the event and decide no result: they print, or keep a
// cache.
var harmless = []string{"Record pull request candidate identity", "actions/cache/save@v6"}

// A pass stands for another run's when every run asks the lane the same. One
// whose job looks at the event, the pull request or an input asks each its own.
func TestALaneThatLooksOutsideTheTreeIsNeverReused(t *testing.T) {
	_, jobs := readRealWorkflow(t)
	for _, l := range catalog {
		var outside []string
		steps, _ := jobs[l.Job]["steps"].([]any)
		for _, value := range steps {
			step, _ := value.(map[string]any)
			// Main's push runs reuse nothing, so what only they do is owed to
			// nobody.
			if when := fmt.Sprint(step["if"]); strings.Contains(when, "github.event_name == 'push' && ") && !strings.Contains(when, "||") {
				continue
			}
			if slices.Contains(harmless, fmt.Sprint(cmp.Or(step["name"], step["uses"]))) {
				continue
			}
			for _, context := range contexts.FindAllString(fmt.Sprint(step), -1) {
				if !slices.Contains(neutral, context) {
					outside = append(outside, context)
				}
			}
		}
		if condition := fmt.Sprint(jobs[l.Job]["if"]); strings.Contains(condition, "event_name") && condition != outsideMergeGroups {
			t.Errorf("%s runs if %s, which the verdict does not know", l.ID(), condition)
		}
		if len(steps) == 0 || (len(outside) == 0) == slices.Contains(neverReused, l.Job) {
			t.Errorf("%s: never reused %t, and its %d steps look at %q", l.ID(), slices.Contains(neverReused, l.Job), len(steps), outside)
		}
	}
}

// The shadow gate decides nothing: no job waits for one of its jobs, none of
// its steps can fail its job, and neither job keeps a cancelled run, and so the
// newer run of the same pull request, waiting.
func TestTheShadowGateCannotReachAnotherJob(t *testing.T) {
	workflow, _ := readRealWorkflow(t)
	for name, job := range workflow {
		if name == recordJob {
			continue
		}
		if slices.Contains(job.Needs, judgeJob) || slices.Contains(job.Needs, recordJob) {
			t.Errorf("%s waits for the shadow gate", name)
		}
	}
	for _, name := range []string{judgeJob, recordJob} {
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
	if needs := workflow[judgeJob].Needs; len(needs) != 0 {
		t.Errorf("%s waits for %q", judgeJob, needs)
	}
	for _, l := range catalog {
		if !slices.Contains(workflow[recordJob].Needs, l.Job) {
			t.Errorf("%s does not wait for %s", recordJob, l.Job)
		}
	}
}

// When main is quiet no run writes an index anew, and the failures in the last
// one last no longer than it does.
func TestTheIndexIsKeptAsLongAsItKeepsAFailure(t *testing.T) {
	workflow, _ := readRealWorkflow(t)
	var kept []time.Duration
	for _, step := range workflow[recordJob].Steps {
		if step.With.Name == indexArtifact {
			kept = append(kept, time.Duration(step.With.RetentionDays)*24*time.Hour)
		}
	}
	if len(kept) != 1 || kept[0] < failureLifetime {
		t.Errorf("GitHub keeps the index for %v, and it keeps a failure for %v", kept, failureLifetime)
	}
}

// Results are credited by the display name GitHub gives a job, so every lane
// of the real workflow must have one the engine can work out, and no other
// job may share it.
func TestEveryLaneHasADisplayNameOfItsOwn(t *testing.T) {
	_, jobs := readRealWorkflow(t)
	names, err := laneNames(jobs)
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

func allLaneIDs() []string {
	var ids []string
	for _, l := range catalog {
		ids = append(ids, l.ID())
	}
	return ids
}

// The gate binary runs the web unit checks, and the tests of every lane that
// splits them, whichever package those are of.
func TestTheGateBinaryIsReadByTheLanesItRuns(t *testing.T) {
	var without []string
	for i, reads := range newLedger(t).analyze("HEAD").ws.LanesReading(reach.Change{Path: "internal/gatekit/gatekit.go"}) {
		if !reads {
			without = append(without, catalog[i].ID())
		}
	}
	if want := []string{"web-browser", "native", "api-package", "hub-integration"}; !slices.Equal(without, want) {
		t.Errorf("%q do not read a package of the binary, want %q", without, want)
	}
}
