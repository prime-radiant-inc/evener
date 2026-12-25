package gate

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const workflowFile = ".github/workflows/ci.yml"

// analysis answers questions about the lanes of one tree.
type analysis struct {
	tree *tree
	ws   *workspace
	jobs map[string]map[string]any
	// lanes maps each display name of the lanes' jobs to the lane's id.
	lanes map[string]string
	// readers holds the answers readersOf has worked out, by path.
	readers map[string][]bool
}

// analyze reads the tree of rev in repo.
func analyze(repo, rev string) (*analysis, error) {
	t, err := readGitTree(repo, rev)
	if err != nil {
		return nil, err
	}
	return analyzeTree(t)
}

func analyzeTree(t *tree) (*analysis, error) {
	ws, err := loadWorkspace(t)
	if err != nil {
		return nil, err
	}
	jobs, err := readWorkflowJobs(t)
	if err != nil {
		return nil, err
	}
	lanes, err := laneNames(jobs)
	return &analysis{tree: t, ws: ws, jobs: jobs, lanes: lanes, readers: map[string][]bool{}}, err
}

// readWorkflowJobs reads the jobs of ci.yml by id, with YAML anchors
// resolved.
func readWorkflowJobs(t *tree) (map[string]map[string]any, error) {
	data, err := t.readFile(workflowFile)
	if err != nil {
		return nil, err
	}
	var workflow struct {
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		return nil, fmt.Errorf("%s: %w", workflowFile, err)
	}
	return workflow.Jobs, nil
}

// displayNames are the names GitHub gives the runs of the job with this id, by
// matrix cell, or by "" for a job without a matrix. A name this cannot work
// out is an error.
func displayNames(id string, job map[string]any) (map[string]string, error) {
	name, _ := job["name"].(string)
	strategy, _ := job["strategy"].(map[string]any)
	matrix, hasMatrix := strategy["matrix"]
	names := map[string]string{"": cmp.Or(name, id)}
	if hasMatrix {
		axes, _ := matrix.(map[string]any)
		axes = maps.Clone(axes)
		// An excluded cell has no run, and so proves nothing.
		delete(axes, "exclude")
		if _, ok := axes["include"]; ok || len(axes) == 0 || name == "" && len(axes) > 1 {
			return nil, fmt.Errorf("%s: cannot work out the cells of %s", workflowFile, id)
		}
		names = map[string]string{"": cmp.Or(name, id+" (${{ matrix."+slices.Min(slices.Collect(maps.Keys(axes)))+" }})")}
		for _, axis := range slices.Sorted(maps.Keys(axes)) {
			values, _ := axes[axis].([]any)
			split := map[string]string{}
			for cell, name := range names {
				for _, value := range values {
					value := fmt.Sprint(value)
					split[strings.TrimPrefix(cell+"-"+value, "-")] = strings.ReplaceAll(name, "${{ matrix."+axis+" }}", value)
				}
			}
			names = split
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("%s: cannot work out the cells of %s", workflowFile, id)
		}
	}
	for _, name := range names {
		if strings.Contains(name, "${{") {
			return nil, fmt.Errorf("%s: cannot work out the name of %s from %q", workflowFile, id, name)
		}
	}
	return names, nil
}

// laneNames maps each display name of the lanes' jobs to the lane's id. A
// lane has one name, or one for each cell of a matrix the catalog does not
// list. The jobs API reports a job by that name alone, so a name that two jobs
// share is an error: a result would be credited to a lane that did not earn
// it.
func laneNames(jobs map[string]map[string]any) (map[string]string, error) {
	names := map[string]string{}
	add := func(name, id string) error {
		if other, taken := names[name]; taken {
			return fmt.Errorf("%s: %s and %s are both named %q", workflowFile, other, id, name)
		}
		names[name] = id
		return nil
	}
	for _, l := range catalog {
		job, ok := jobs[l.job]
		if !ok {
			continue
		}
		cells, err := displayNames(l.job, job)
		if err != nil {
			return nil, err
		}
		for cell, name := range cells {
			if l.cell == "" || l.cell == cell {
				if err := add(name, l.id()); err != nil {
					return nil, err
				}
			}
		}
	}
	for id, job := range jobs {
		if slices.ContainsFunc(catalog, func(l lane) bool { return l.job == id }) {
			continue
		}
		name, _ := job["name"].(string)
		if err := add(cmp.Or(name, id), ""); err != nil {
			return nil, err
		}
	}
	return names, nil
}
