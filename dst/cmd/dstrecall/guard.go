package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// What became of a plan when the repair that it guards was undone.
const (
	reports     = "reports it"
	notNoticed  = "reached, not noticed"
	neverCame   = "never reached"
	unmarked    = "not noticed, and nothing is marked that could tell whether it was reached"
	notDone     = "a step of the plan was not carried out"
	notCompiled = "did not build"
	cutOff      = "shows nothing, because the simulator broke the run off"
)

// guard undoes, for every plan that names a patch, the repair which the plan
// guards, and says whether the plan notices. A plan that stays silent then
// would stay silent as well when the defect came back.
func (o *options) guard() error {
	files, err := filepath.Glob(filepath.Join(o.plans, "*.json"))
	if err != nil {
		return err
	}
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = strings.TrimSuffix(filepath.Base(file), ".json")
	}
	if names, err = o.chosen(names); err != nil {
		return err
	}
	byPatch, without, absent := map[string][]string{}, 0, 0
	for _, name := range names {
		file := filepath.Join(o.plans, name+".json")
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var p struct {
			Undo    string
			Clients []struct{ Kind string }
		}
		if err := json.Unmarshal(b, &p); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if p.Undo == "" {
			without++
			continue
		}
		if p.Undo != filepath.Base(p.Undo) || strings.HasPrefix(p.Undo, ".") {
			return fmt.Errorf("%s: undo is the name of a patch or of a case, not %q", file, p.Undo)
		}
		if slices.ContainsFunc(p.Clients, func(c struct{ Kind string }) bool {
			return !slices.Contains(strings.Split(o.clients, ","), c.Kind)
		}) {
			absent++
			continue
		}
		byPatch[p.Undo] = append(byPatch[p.Undo], file)
	}
	silent, unknown, all := 0, 0, 0
	for _, patch := range slices.Sorted(maps.Keys(byPatch)) {
		plans := byPatch[patch]
		name, isPatch := strings.CutSuffix(patch, ".patch")
		file := filepath.Join(o.cases, patch, "undo.patch")
		if isPatch {
			file = filepath.Join(o.plans, "undo", patch)
		}
		p := o.build(name, file)
		became := map[string]string{}
		if p.err == "" {
			if became, err = o.replay(p, plans); err != nil {
				return err
			}
		}
		if p.bin != o.clean {
			_ = os.Remove(p.bin)
		}
		_ = os.RemoveAll(filepath.Join(p.dir, "work", "ios"))
		for _, note := range p.notes {
			fmt.Printf("%s: %s\n", patch, note)
		}
		for _, plan := range plans {
			name := strings.TrimSuffix(filepath.Base(plan), ".json")
			what := became[name]
			if p.err != "" {
				what = notCompiled + ": " + p.err
			}
			all++
			if strings.HasPrefix(what, cutOff) || strings.HasPrefix(what, notCompiled) {
				unknown++
			} else if what != reports {
				silent++
			}
			fmt.Printf("%s: %s\n", name, what)
		}
	}
	fmt.Printf("%d of %d plans report it when their repair is undone; %d plans name no patch, %d have a client that -clients leaves out\n", all-silent-unknown, all, without, absent)
	if all == 0 {
		return errors.New("no plan was tried")
	}
	if silent+unknown > 0 {
		return fmt.Errorf("%d plans no longer guard their repair, and for %d nothing is known", silent, unknown)
	}
	return nil
}

// replay runs the plans on the program and says what became of each.
func (o *options) replay(p program, plans []string) (map[string]string, error) {
	dir := filepath.Join(p.dir, "plans")
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o700)); err != nil {
		return nil, err
	}
	for _, plan := range plans {
		b, err := os.ReadFile(plan)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(plan)), b, 0o600); err != nil {
			return nil, err
		}
	}
	got, _, err := o.simulate(p.bin, p.env, p.dir, "-plan", dir)
	if err != nil {
		return nil, err
	}
	if len(got) != len(plans) {
		return nil, fmt.Errorf("%s: %d results for %d plans", p.name, len(got), len(plans))
	}
	became := map[string]string{}
	for _, f := range got {
		name, _ := f.Plan["name"].(string)
		guards, _ := f.Plan["guards"].(string)
		is, err := regexp.Compile(guards)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		became[name] = f.became(is, len(p.places) > 0)
	}
	return became, nil
}

func (f finding) became(guards *regexp.Regexp, marked bool) string {
	if why := f.cut(); why != "" {
		return cutOff + ": " + why
	}
	undone, matched := false, false
	for _, x := range f.Problems {
		matches := guards.MatchString(x.Kind + ": " + x.What)
		if x.Kind == "spin" && guards.String() != "" && matches { // it ended the run, and is the defect
			return reports
		}
		// Without one of its steps, or without its checks, the run was another one than the plan is kept for.
		if slices.Contains([]string{"missed", "start", "spin"}, x.Kind) {
			undone = true
		} else if matches {
			matched = true
		}
	}
	switch {
	case undone:
		return notDone
	case matched:
		return reports
	case len(f.Hits) > 0:
		return notNoticed
	case marked:
		return neverCame
	default:
		return unmarked
	}
}
