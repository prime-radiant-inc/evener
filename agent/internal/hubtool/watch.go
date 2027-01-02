package hubtool

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

var hubObservationEvents = [...]string{"status", "question", "approval", "communicate"}

// WatchDefinition adds the target and roster branches to job_watch.
func WatchDefinition(def llm.ToolDefinition) llm.ToolDefinition {
	params := tool.CloneSchemaMap(def.Parameters)
	target := hubWatchSelectorSchema(map[string]any{"ref": map[string]any{"type": "string"}}, []string{"ref"})
	params["properties"].(map[string]any)["hub"] = map[string]any{
		"type": "object",
		"oneOf": []any{
			target,
			map[string]any{"type": "object", "additionalProperties": false,
				"properties": map[string]any{"scope": map[string]any{"type": "string", "const": "top_level"}},
				"required":   []string{"scope"}},
		},
	}
	def.Description += " In a Manager session, operation=create and hub={ref,events,completion} watches one local or remote session; a hub create selects its target and events inside `hub`, not with a top-level trigger. A hub create takes the ordinary `note` payload (it comes back with every fire) and `every` where the hub object selects exactly one event kind (each Nth matching observation fires); ordinary arguments a session watch cannot express are refused naming the argument. hub={scope:\"top_level\"} watches the top-level roster in your Manager scope with fixed events: new, needs_you, error, disappeared; events and completion cannot be selected for this scope. Re-register the same roster watch (hub={\"scope\":\"top_level\"} with the same note) after resync for a fresh snapshot. Completion fires when the watched turn is accepted as ended, including targets that do not offer an end reason, such as delegates and headless sessions. Active or question-pending watches retain their turn across reconnect; fresh idle watches catch up only with the latest recorded work. Connection loss suspends, target replacement ends a target watch, and Manager runtime restart requires re-registration."
	def.Parameters = params
	return def
}

func hubWatchSelectorSchema(extraProperties map[string]any, required []string) map[string]any {
	properties := map[string]any{
		"events":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": slices.Clone(hubObservationEvents[:])}},
		"completion": map[string]any{"type": "boolean"},
	}
	maps.Copy(properties, extraProperties)
	nonEmptyEvents := map[string]any{"type": "object", "required": []string{"events"}, "properties": map[string]any{"events": map[string]any{"type": "array", "minItems": 1}}}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"anyOf": []any{
			nonEmptyEvents,
			map[string]any{
				"type":       "object",
				"required":   []string{"completion"},
				"properties": map[string]any{"completion": map[string]any{"type": "boolean", "const": true}},
				"not":        tool.CloneSchemaMap(nonEmptyEvents),
			},
		},
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// ValidateWatchSelectors checks a single target's events before launch or registration.
func ValidateWatchSelectors(selectors []string, completion bool, every int) error {
	// every counts observations of one selected kind, the ordinary path's
	// single-kind rule applied to the hub vocabulary; it is checked first so
	// a watch that names neither events nor completion is refused for the
	// argument it got wrong.
	if every > 0 && len(selectors) != 1 {
		return errors.New(`invalid_request: every requires the hub object's events to name exactly one kind (e.g. hub={"ref":"local:...","events":["communicate"]} with every 3)`)
	}
	if len(selectors) == 0 && !completion {
		return errors.New("invalid_request: watch needs events or completion")
	}
	for _, event := range selectors {
		if !slices.Contains(hubObservationEvents[:], event) {
			return fmt.Errorf("invalid_request: unsupported hub observation %q", event)
		}
	}
	return nil
}
