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
			rec := e.Records[c.Slot]
			if rec == nil || c.ID == "" {
				continue
			}
			file := strings.Replace(strings.TrimSuffix(c.File, ".transcript.jsonl"), "/sessions/", "/tasks/", 1) + ".json"
			if r.isSpoiled(file) {
				continue
			}
			b, _ := os.ReadFile(file)
			var saved []string
			if len(b) > 0 && !json.Valid(b) {
				r.W.fault("rewritten", fmt.Sprintf("the task list of chat %d is damaged", c.Slot))
			}
			saved = taskTitle.FindAllString(string(b), -1)
			for _, x := range rec.Entries {
				for _, call := range x.Calls {
					if !call.Result {
						continue
					}
					for _, title := range taskTitle.FindAllString(call.Text, -1) {
						if !slices.Contains(saved, title) {
							r.W.fault("lost", fmt.Sprintf("task %s was reported as added in chat %d, but is not in the saved list", title, c.Slot))
						}
					}
				}
			}
		}
	},
})
