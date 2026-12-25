//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

var taskTitle = regexp.MustCompile(`T-[md][0-9]+\.[0-9]+\.[0-9]+#[0-9]+`)

// Tasks: the model writes tasks and finishes some. A task that a saved tool
// result reports as added must be in the saved list for good.
var _ = Register(&Feature{
	Name:         "tasks",
	ScriptWeight: 60,
	Script: func(g *generator) string {
		if g.r.one(60) {
			return fmt.Sprintf("tasks %d", g.r.in(1, 4))
		}
		return fmt.Sprintf("done %d", g.r.in(1, 4))
	},
	Model: map[string]func(t *Round, d directive){
		"tasks": func(t *Round, d directive) {
			var add []any
			for i := range max(d.n, 1) {
				add = append(add, map[string]any{"description": "T-" + t.ID(i), "prompt": "do " + t.ID(i)})
			}
			t.Tool("task_list", map[string]any{"intent": "Planning", "add": add})
		},
		"done": func(t *Round, d directive) {
			t.Tool("task_list", map[string]any{"intent": "Finishing", "update": []any{map[string]any{"id": max(d.n, 1), "status": "done"}}})
		},
	},
	Check: func(r *Runner, e *Evidence) {
		for _, c := range r.chats() {
			// Helpers work on a list of their own or on that of their parent.
			files, saved := savedBy(c), map[string]bool{}
			for _, file := range slices.Concat(files["tasks"], files["helper tasks"]) {
				if !r.isSpoiled(file) {
					b, _ := os.ReadFile(file)
					r.checkTasks(b, r.W.K.Short(file))
					for _, title := range taskTitle.FindAllString(string(b), -1) {
						saved[title] = true
					}
				}
			}
			if slices.ContainsFunc(r.spoils, func(s spoiled) bool { return s.chat == c && strings.HasSuffix(s.kind, "tasks") }) {
				continue // some of them are lost with the file
			}
			for _, file := range slices.Concat(files["record"], files["helper record"]) {
				rec, _ := ReadRecord(file)
				if rec == nil {
					continue
				}
				if file == c.File {
					rec = e.Records[c.Slot]
				}
				for _, x := range rec.entries() {
					if x.Old { // a copy begins with an empty list
						continue
					}
					for _, call := range x.Calls {
						for _, title := range taskTitle.FindAllString(call.State, -1) {
							if !saved[title] {
								saved[title] = true
								what := fmt.Sprintf("task %s was reported as added in chat %d, but is not in the saved list", title, c.Slot)
								if source := c.From; source != nil && slices.ContainsFunc(savedBy(source)["tasks"], func(f string) bool {
									b, _ := os.ReadFile(f)
									return strings.Contains(string(b), title)
								}) {
									r.W.known("a copy has no tasks", what)
								} else {
									r.W.fault("lost", what)
								}
							}
						}
					}
				}
			}
		}
	},
})

// checkTasks looks at one saved list. Every task has a number of its own.
func (r *Runner) checkTasks(text []byte, file string) {
	var tasks []struct {
		ID int `json:"id"`
	}
	if json.Unmarshal(text, &tasks) != nil {
		r.W.fault("rewritten", "the task list "+file+" is damaged")
	}
	seen := map[int]bool{}
	for _, t := range tasks {
		if seen[t.ID] {
			r.W.fault("repeated", fmt.Sprintf("task number %d is in %s twice", t.ID, file))
		}
		seen[t.ID] = true
	}
}
