// Package tasktool owns the task_list tool's argument contract and result
// text: placeholder normalization, field validation, the typed decode that
// the native handler and the ACP surface share, and the plain-text rendering
// of a list or a mutation acknowledgement. It holds no store, session or
// registry; its callers apply mutations, steer and publish.
package tasktool

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// NormalizeEffort maps the "inherit" sentinel to "" (no override: the task
// runs at the session's configured effort). The sentinel exists because OpenAI
// strict mode force-requires every schema property, so a model there cannot
// simply omit reasoning_effort the way the non-strict (Anthropic) path can.
func NormalizeEffort(effort string) string {
	if strings.EqualFold(strings.TrimSpace(effort), "inherit") {
		return ""
	}
	return llm.NormalizeReasoningEffort(effort)
}

func ValidateEffort(effort string) (string, error) {
	normalized := NormalizeEffort(effort)
	if err := llm.ValidateReasoningEffort(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// Decode converts a presence-based task_list call into typed inputs: whichever
// array is present is the operation, both can appear in one call. It is the
// shared decode for the native handler and the ACP surface.
// When withReasoningEffort is false the per-task reasoning_effort override is
// not read, because a surface session gets effort from Evener's provider
// profiles instead.
// Decoding is strict — a wrong-typed field is an error naming the entry, and
// an update entry that sets none of status/notes/depends_on/reasoning_effort
// is rejected rather than silently no-opping. No fmt.Sprint coercion: the
// old handler's fmt.Sprint(m["status"]) turned a missing status into the
// literal string "<nil>" and broke the schema-documented optional status.
//
// Retired keys (action/tasks/updates) are rejected here too, not only in
// toolexec.PrepareToolCall's guard: a direct handler caller (tests, internal callers)
// bypasses prevalidation, and silently treating an action-shaped call as a
// view would let the caller believe its mutations applied.
//
// Item-field validation deliberately runs again here as a standalone handler
// safety invariant for direct/internal callers that bypass registry
// PreValidate. The preparation and decode paths both call the single
// validateTaskListItemFields validator, so their allowlists and targeted
// diagnostics remain one shared contract rather than duplicated behavior.
//
// Placeholder update fields follow the one rule in NormalizeArgs. Dispatch
// already ran it as the tool's NormalizeArgs; it is idempotent, so decoding
// runs it again and a direct caller gets the same reading.
func Decode(args map[string]any, withReasoningEffort bool) (adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, err error) {
	for _, retired := range []string{"action", "tasks", "updates"} {
		if _, supplied := args[retired]; supplied {
			return nil, nil, fmt.Errorf("task_list no longer takes %s; use add and/or update, or a bare call to view", retired)
		}
	}
	args, err = NormalizeArgs(args)
	if err != nil {
		return nil, nil, err
	}
	rawAdds, _ := args["add"].([]any)
	adds = make([]taskpkg.TaskInput, 0, len(rawAdds))
	for i, r := range rawAdds {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("add entry %d must be an object with type, description, and prompt", i)
		}
		if err := validateTaskListItemFields("add", i, m); err != nil {
			return nil, nil, err
		}
		var input taskpkg.TaskInput
		if t, ok := m["type"].(string); ok && t != "" {
			input.Type = taskpkg.TaskType(t)
		} else {
			input.Type = taskpkg.TaskTypeImplement
		}
		description, ok := m["description"].(string)
		if !ok || strings.TrimSpace(description) == "" {
			if title, ok := m["title"].(string); ok && strings.TrimSpace(title) != "" {
				description = title
			}
		}
		if strings.TrimSpace(description) == "" {
			return nil, nil, fmt.Errorf("add entry %d requires the field named description as a string; valid add shape: {type, description, prompt}", i)
		}
		input.Description = strings.TrimSpace(description)
		prompt, ok := m["prompt"].(string)
		if !ok {
			return nil, nil, fmt.Errorf("add entry %d requires a string prompt", i)
		}
		input.Prompt = prompt
		if depsRaw, has := m["depends_on"]; has {
			arr, ok := depsRaw.([]any)
			if !ok {
				return nil, nil, fmt.Errorf("add entry %d depends_on must be an array of task IDs", i)
			}
			depIDs, err := decodeIDList(arr)
			if errors.Is(err, errZeroTaskID) {
				return nil, nil, fmt.Errorf("add entry %d depends_on: %w, and a new task has no dependencies to clear", i, err)
			}
			if err != nil {
				return nil, nil, fmt.Errorf("add entry %d depends_on: %w", i, err)
			}
			input.DependsOn = depIDs
		}
		if withReasoningEffort {
			if re, ok := m["reasoning_effort"].(string); ok {
				input.ReasoningEffort, err = ValidateEffort(re)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		adds = append(adds, input)
	}
	rawUpdates, _ := args["update"].([]any)
	updates = make([]taskpkg.TaskUpdate, 0, len(rawUpdates))
	for i, r := range rawUpdates {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("update entry %d must be an object with id", i)
		}
		if err := validateTaskListItemFields("update", i, m); err != nil {
			return nil, nil, err
		}
		id, ok := taskIDValue(m["id"])
		if !ok {
			return nil, nil, fmt.Errorf("update entry %d requires a positive integer id", i)
		}
		u := taskpkg.TaskUpdate{ID: id}
		if s, ok := m["status"].(string); ok {
			u.Status = taskpkg.TaskStatus(s)
		}
		if n, ok := m["notes"].(string); ok {
			u.Notes = n
		}
		if depsRaw, has := m["depends_on"]; has {
			arr, ok := depsRaw.([]any)
			if !ok {
				return nil, nil, fmt.Errorf("update entry %d depends_on must be an array of task IDs", i)
			}
			if len(arr) == 1 && arr[0] == float64(clearDependsOnID) {
				u.DependsOn = &[]int{}
			} else {
				depIDs, err := decodeIDList(arr)
				if errors.Is(err, errZeroTaskID) {
					return nil, nil, fmt.Errorf("update entry %d depends_on: %w; [0] on its own clears the dependencies", i, err)
				}
				if err != nil {
					return nil, nil, fmt.Errorf("update entry %d depends_on: %w", i, err)
				}
				u.DependsOn = &depIDs
			}
		}
		if withReasoningEffort {
			if re, ok := m["reasoning_effort"].(string); ok {
				u.ReasoningEffort, err = ValidateEffort(re)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		if u.Status == "" && u.Notes == "" && u.DependsOn == nil && u.ReasoningEffort == "" {
			// The advice names only the fields the calling surface reads:
			// the ACP worker's task_list decodes with withReasoningEffort off,
			// and telling that caller to try reasoning_effort can never satisfy
			// the check.
			advice := "Include a status, real notes, or new depends_on IDs (depends_on: [0] clears dependencies)"
			if withReasoningEffort {
				advice = "Include a status, real notes, new depends_on IDs, depends_on: [0] to clear dependencies, or reasoning_effort"
			}
			return nil, nil, fmt.Errorf("update entry for task %d changes nothing (placeholder values are ignored). %s", u.ID, advice)
		}
		updates = append(updates, u)
	}
	return adds, updates, nil
}

// taskListUpdateFields is every field an update entry may carry; each one but
// id has a row in updatePlaceholders.
var taskListUpdateFields = []string{"id", "status", "notes", "depends_on", "reasoning_effort"}

func validateTaskListItemFields(kind string, index int, item map[string]any) error {
	allowed := map[string]bool{}
	switch kind {
	case "add":
		for _, field := range []string{"type", "description", "title", "prompt", "depends_on", "reasoning_effort"} {
			allowed[field] = true
		}
	case "update":
		for _, field := range taskListUpdateFields {
			allowed[field] = true
		}
	}
	if _, hasBrief := item["brief"]; hasBrief {
		if kind == "add" {
			return fmt.Errorf("add entry %d has invalid field %q; use the required field named %q instead; valid add shape: {type, description, prompt}", index, "brief", "description")
		}
		return fmt.Errorf("update entry %d has invalid field %q; valid update shape: {id, status, notes, depends_on, reasoning_effort}", index, "brief")
	}
	unknown := make([]string, 0, len(item))
	for field := range item {
		if !allowed[field] {
			unknown = append(unknown, field)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		quoted := make([]string, len(unknown))
		for i, field := range unknown {
			quoted[i] = strconv.Quote(field)
		}
		return fmt.Errorf("%s entry %d has unknown fields %s", kind, index, strings.Join(quoted, ", "))
	}
	return nil
}

// ValidateArgs is task_list's PreValidate: it rejects unknown fields and an add
// entry without a description or title before the call reaches the handler.
func ValidateArgs(args map[string]any) error {
	for _, kind := range []string{"add", "update"} {
		raw, supplied := args[kind]
		if !supplied {
			continue
		}
		items, ok := raw.([]any)
		if !ok {
			continue // The JSON schema reports an array type mismatch.
		}
		for i, rawItem := range items {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue // The JSON schema reports an object type mismatch.
			}
			if err := validateTaskListItemFields(kind, i, item); err != nil {
				return err
			}
			if kind == "add" {
				desc, okDesc := item["description"].(string)
				hasNonBlankDesc := okDesc && strings.TrimSpace(desc) != ""
				title, okTitle := item["title"].(string)
				hasNonBlankTitle := okTitle && strings.TrimSpace(title) != ""
				if !hasNonBlankDesc && !hasNonBlankTitle {
					return fmt.Errorf("add entry %d requires the field named description; valid add shape: {type, description, prompt}", i)
				}
			}
		}
	}
	return nil
}

// clearDependsOnID, alone in an update's depends_on, clears the task's
// dependencies. Task IDs start at 1, so it never names a real task.
const clearDependsOnID = 0

// errZeroTaskID rejects 0 inside an ID list; each caller says what [0] means
// for its operation.
var errZeroTaskID = errors.New("0 is not a task ID")

// decodeIDList converts a JSON array of numbers into []int.
func decodeIDList(raw []any) ([]int, error) {
	ids := make([]int, 0, len(raw))
	for _, d := range raw {
		if d == float64(clearDependsOnID) {
			return nil, errZeroTaskID
		}
		id, ok := taskIDValue(d)
		if !ok {
			return nil, errors.New("each element must be a task ID: a positive integer below 2^53")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// maxTaskID bounds task ids below 2^53, so every accepted id is exact in
// float64 and dispatch (float64) and the fingerprint (int64) accept the same
// set: JSON 2^53+1 decodes to float64 2^53, which must not be accepted. A
// fractional id close enough to the bound rounds to an integer in float64
// before it gets here; parsing JSON numbers exactly to catch that is not
// worth it for ids this large.
const maxTaskID = 1<<53 - 1

// taskIDValue reads a task id: an integer from 1 to maxTaskID. It takes the
// number types NormalizeArgs may see: float64 from dispatch's decoder, and
// int64 or (past int64) json.Number from the failure fingerprint's canonical
// view.
func taskIDValue(v any) (int, bool) {
	var id int64
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || n < 1 || n > maxTaskID {
			return 0, false
		}
		id = int64(n)
	case int64:
		id = n
	case json.Number:
		parsed, err := n.Int64()
		if err != nil {
			return 0, false
		}
		id = parsed
	default:
		return 0, false
	}
	if id < 1 || id > maxTaskID {
		return 0, false
	}
	return int(id), true
}

// updatePlaceholders is the one table of placeholder values for an update
// entry's optional fields: values whose effect is identical to omitting the
// field. A null value is a placeholder for every field (NormalizeArgs checks
// it once); each predicate judges the rest. For notes and depends_on the
// table defines "no change" (#3879); for status and reasoning_effort it
// mirrors how the store already applies them. Some models fill every
// optional field on every call, so these are dropped before validation.
// depends_on [0] clears the dependencies and reasoning_effort "none" or
// "null" turn thinking off, so neither is here.
var updatePlaceholders = map[string]func(any) bool{
	// The store applies only a non-empty status.
	"status": func(v any) bool { return v == "" },
	// The store skips an empty note; "null" text is filler (#3879).
	"notes": func(v any) bool {
		text, isString := v.(string)
		trimmed := strings.TrimSpace(text)
		return isString && (trimmed == "" || strings.EqualFold(trimmed, "null"))
	},
	// Only [0] clears.
	"depends_on": func(v any) bool {
		list, isList := v.([]any)
		return isList && len(list) == 0
	},
	// NormalizeEffort turns "", whitespace and "inherit" into "", which
	// the store reads as no change.
	"reasoning_effort": func(v any) bool {
		effort, isString := v.(string)
		return isString && NormalizeEffort(effort) == ""
	},
}

// NormalizeArgs is task_list's NormalizeArgs. It drops each update field
// whose value is a placeholder (updatePlaceholders). An entry left with only
// a valid id changed nothing: beside other work it is dropped, so the rest of
// the call still applies. When nothing else is left, the bare entries stay, so
// decoding rejects the call in the tool, where the failure breaker records it
// under this normalized form. Dispatch, the fingerprint and decoding all run
// it, which keeps the placeholder rule in one place. It never fails.
func NormalizeArgs(args map[string]any) (map[string]any, error) {
	var cleanedAdds []any
	if rawAdds, hasAdd := args["add"].([]any); hasAdd && len(rawAdds) > 0 {
		for i, raw := range rawAdds {
			entry, isObject := raw.(map[string]any)
			if !isObject {
				continue
			}
			clean := maps.Clone(entry)
			modified := false

			// Alias title to description if description is absent or empty.
			title, hasTitle := clean["title"]
			desc, hasDesc := clean["description"]
			if hasTitle {
				if isBlankString(title) {
					delete(clean, "title")
					modified = true
				} else if !hasDesc || isBlankString(desc) {
					clean["description"] = title
					delete(clean, "title")
					modified = true
				} else {
					delete(clean, "title")
					modified = true
				}
			}

			// Default type to "implement" if absent or empty.
			t, hasType := clean["type"]
			if !hasType || t == nil || t == "" {
				clean["type"] = string(taskpkg.TaskTypeImplement)
				modified = true
			}

			if modified {
				if cleanedAdds == nil {
					cleanedAdds = append([]any(nil), rawAdds...)
				}
				cleanedAdds[i] = clean
			}
		}
	}

	rawUpdates, isList := args["update"].([]any)
	if !isList || len(rawUpdates) == 0 {
		if cleanedAdds != nil {
			normalized := maps.Clone(args)
			normalized["add"] = cleanedAdds
			return normalized, nil
		}
		return args, nil
	}
	cleanedUpdates := make([]any, 0, len(rawUpdates))
	kept := make([]any, 0, len(rawUpdates))
	for _, raw := range rawUpdates {
		entry, isObject := raw.(map[string]any)
		if !isObject {
			cleanedUpdates = append(cleanedUpdates, raw)
			kept = append(kept, raw)
			continue
		}
		cleaned := maps.Clone(entry)
		for field, isPlaceholder := range updatePlaceholders {
			if value, has := cleaned[field]; has && (value == nil || isPlaceholder(value)) {
				delete(cleaned, field)
			}
		}
		cleanedUpdates = append(cleanedUpdates, cleaned)
		// Only an entry left with a well-formed id may be dropped; a
		// malformed one stays so validation rejects the whole call.
		if _, validID := taskIDValue(cleaned["id"]); validID && len(cleaned) == 1 && len(entry) > 1 {
			continue
		}
		kept = append(kept, cleaned)
	}
	// A present add counts as other work unless it is an empty list, so an
	// add of the wrong type still reaches validation.
	rawAdd, hasAdd := args["add"]
	addList, addIsList := rawAdd.([]any)
	otherWork := len(kept) > 0 || (hasAdd && (!addIsList || len(addList) > 0))
	normalized := maps.Clone(args)
	if cleanedAdds != nil {
		normalized["add"] = cleanedAdds
	}
	switch {
	case !otherWork:
		normalized["update"] = cleanedUpdates
	case len(kept) == 0:
		delete(normalized, "update")
	default:
		normalized["update"] = kept
	}
	return normalized, nil
}

func isBlankString(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	return strings.TrimSpace(s) == ""
}
