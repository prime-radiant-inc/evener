package cilanes

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// plan is the set of lanes a change runs. A lane runs unless the plan can
// show that nothing it builds or tests depends on the change.
type plan struct {
	// why maps each lane that runs to a changed path that runs it.
	why map[string]string
}

func (p plan) runs(id string) bool {
	_, ok := p.why[id]
	return ok
}

// planChange decides which lanes a change to repo's HEAD runs: each that reads a
// changed path. With no changed path to go by, every lane runs.
func planChange(repo string, changed []reach.Change) (plan, error) {
	p := plan{why: map[string]string{}}
	everyLane := func(why string) plan {
		for _, l := range reach.Catalog {
			p.why[l.ID()] = why
		}
		return p
	}
	if len(changed) == 0 {
		return everyLane("(no changed paths)"), nil
	}
	// Reading the workspace is most of the plan's time, and a path that steers
	// every lane leaves nothing to look for in it.
	if i := slices.IndexFunc(changed, func(c reach.Change) bool { return reach.SteersEveryLane(c.Path) }); i >= 0 {
		return everyLane(changed[i].Path), nil
	}
	tree, err := reach.ReadTree(repo, "HEAD")
	if err != nil {
		return plan{}, err
	}
	ws, err := reach.Load(tree, reach.Catalog)
	if err != nil {
		return plan{}, err
	}
	for _, c := range changed {
		for lane, reads := range ws.LanesReading(c) {
			if id := reach.Catalog[lane].ID(); reads && !p.runs(id) {
				p.why[id] = c.Path
			}
		}
	}
	return p, nil
}

// matrixKeys names the matrix variable in ci.yml of each job whose cells are
// lanes of their own.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
	"fuzz-parts":         "part",
}

// writeOutputs writes the plan as GitHub step outputs. skip lists the jobs
// none of whose lanes run; a job that runs some of its matrix cells is not
// in skip, and its exclude_<job> output lists the cells it skips, as
// matrix.exclude entries.
func (p plan) writeOutputs(w io.Writer) error {
	skip := []string{}
	cellsRun := map[string]int{}
	excluded := map[string][]map[string]string{}
	for _, l := range reach.Catalog {
		if p.runs(l.ID()) {
			cellsRun[l.Job]++
		} else if l.Cell != "" {
			excluded[l.Job] = append(excluded[l.Job], map[string]string{matrixKeys[l.Job]: l.Cell})
		}
	}
	for _, l := range reach.Catalog {
		if cellsRun[l.Job] == 0 && !slices.Contains(skip, l.Job) {
			skip = append(skip, l.Job)
		}
	}
	// json.Marshal cannot fail on string slices and string maps.
	var out strings.Builder
	line := func(name string, value any) {
		data, _ := json.Marshal(value)
		out.WriteString(name + "=" + string(data) + "\n")
	}
	line("skip", skip)
	for _, job := range slices.Sorted(maps.Keys(matrixKeys)) {
		cells := excluded[job]
		if cellsRun[job] == 0 || cells == nil {
			cells = []map[string]string{}
		}
		line("exclude_"+strings.ReplaceAll(job, "-", "_"), cells)
	}
	_, err := io.WriteString(w, out.String())
	return err
}

// writeReport lists each lane with its verdict and, for a lane that runs,
// the changed path that runs it.
func (p plan) writeReport(w io.Writer) error {
	for _, l := range reach.Catalog {
		verdict := "skip"
		if p.runs(l.ID()) {
			verdict = "run "
		}
		if _, err := fmt.Fprintf(w, "%s %-28s %s\n", verdict, l.ID(), p.why[l.ID()]); err != nil {
			return err
		}
	}
	return nil
}
