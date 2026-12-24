package gate

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	jobs map[string]map[string]any
	// readers holds lanesReading for each of the tree's paths.
	readers [][]bool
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
	a := &analysis{tree: t, jobs: jobs}
	for _, file := range t.paths {
		a.readers = append(a.readers, ws.lanesReading(file))
	}
	return a, nil
}

// inputs lists the files the result of catalog[lane] can depend on.
func (a *analysis) inputs(lane int) []string {
	var files []string
	for i, file := range a.tree.paths {
		if a.readers[i][lane] {
			files = append(files, file)
		}
	}
	return files
}

// keys maps each lane's id to its key: a digest of everything the lane's
// result can depend on. Two trees that give a lane one key give it one
// result, on any machine. It covers the rules that chose the inputs
// (engineVersion), the lane, its job as ci.yml defines it, and each input's
// path, mode and content.
func (a *analysis) keys() (map[string]string, error) {
	keys := make(map[string]string, len(catalog))
	for i, l := range catalog {
		definition, err := json.Marshal(a.jobs[l.job])
		if err != nil {
			return nil, fmt.Errorf("job %s: %w", l.job, err)
		}
		h := sha256.New()
		// Fields end in a NUL, which no path, id or JSON text holds, so
		// two different inputs never write the same bytes.
		field := func(values ...string) {
			for _, value := range values {
				_, _ = h.Write(append([]byte(value), 0))
			}
		}
		field(engineVersion(), l.id(), string(definition))
		for _, file := range a.inputs(i) {
			field(a.tree.files[file].mode, a.tree.files[file].blob, file)
		}
		keys[l.id()] = hex.EncodeToString(h.Sum(nil))
	}
	return keys, nil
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
		names = map[string]string{}
		for axis, values := range axes {
			cells, _ := values.([]any)
			for _, value := range cells {
				cell := fmt.Sprint(value)
				names[cell] = strings.ReplaceAll(cmp.Or(name, id+" ("+cell+")"), "${{ matrix."+axis+" }}", cell)
			}
		}
		if _, ok := axes["include"]; ok || len(axes) != 1 || len(names) == 0 {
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
func (a *analysis) laneNames() (map[string]string, error) {
	names := map[string]string{}
	add := func(name, id string) error {
		if other, taken := names[name]; taken {
			return fmt.Errorf("%s: %s and %s are both named %q", workflowFile, other, id, name)
		}
		names[name] = id
		return nil
	}
	for _, l := range catalog {
		job, ok := a.jobs[l.job]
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
	for id, job := range a.jobs {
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
