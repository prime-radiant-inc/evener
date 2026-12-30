package hubtool

import (
	"encoding/json"
	"reflect"
	"strings"

	"primeradiant.com/evener/appwire"
)

// StopSchema adds the Manager stop modes to a clone of the ordinary job_stop schema.
func StopSchema(base map[string]any) map[string]any {
	props := base["properties"].(map[string]any)
	modes := []managerActionSchema{
		{"interrupt", appwire.TurnInterruptParams{}},
		{"delegate", appwire.DelegateStopParams{}},
		{"owned_delegate", appwire.SessionOwnedDelegateStopParams{}},
		{"job", appwire.SessionJobStopParams{}},
		{"shutdown", appwire.ThreadShutdownParams{}},
		{"force_stop", appwire.ThreadForceStopParams{}},
	}
	names := make([]string, 0, len(modes))
	branches := make([]any, 0, len(modes))
	for _, mode := range modes {
		names = append(names, mode.name)
		branches = append(branches, map[string]any{"type": "object", "properties": map[string]any{
			"mode":      map[string]any{"type": "string", "const": mode.name},
			"arguments": ParametersSchema(reflect.TypeOf(mode.params)),
		}, "required": []string{"mode", "arguments"}})
	}
	props["hub"] = map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"mode":      map[string]any{"type": "string", "enum": names},
		"arguments": map[string]any{"type": "object"},
	}, "required": []string{"mode", "arguments"}, "oneOf": branches}
	base["anyOf"] = []any{
		map[string]any{"type": "object", "required": []string{"job_id"}, "not": map[string]any{"type": "object", "required": []string{"hub"}}},
		map[string]any{"type": "object", "required": []string{"hub"}, "not": map[string]any{"type": "object", "required": []string{"job_id"}}},
	}
	delete(base, "required")
	return base
}

// DecodeStop builds a typed Manager stop request for a source-qualified session.
func DecodeStop(args map[string]any) (appwire.SessionStopRequest, error) {
	var request appwire.SessionStopRequest
	for key := range args {
		if key != "hub" && key != "intent" {
			return request, appwire.InvalidParams("Manager stop cannot combine ordinary job arguments")
		}
	}
	raw, err := json.Marshal(args["hub"])
	if err != nil {
		return request, err
	}
	type stopArguments struct {
		Mode      string          `json:"mode"`
		Arguments json.RawMessage `json:"arguments"`
	}
	hub, err := DecodeArguments[stopArguments](raw)
	if err != nil {
		return request, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(hub.Arguments, &fields); err != nil || fields == nil {
		return request, appwire.InvalidParams("typed stop arguments required")
	}
	if _, exists := fields["threadId"]; exists {
		return request, appwire.InvalidParams("a canonical ref is required")
	}
	request.Mode = hub.Mode
	switch hub.Mode {
	case "interrupt":
		request.Interrupt, err = DecodeArguments[appwire.TurnInterruptParams](hub.Arguments)
	case "delegate":
		request.Delegate, err = DecodeArguments[appwire.DelegateStopParams](hub.Arguments)
	case "owned_delegate":
		request.OwnedDelegate, err = DecodeArguments[appwire.SessionOwnedDelegateStopParams](hub.Arguments)
	case "job":
		request.Job, err = DecodeArguments[appwire.SessionJobStopParams](hub.Arguments)
	case "shutdown":
		request.Shutdown, err = DecodeArguments[appwire.ThreadShutdownParams](hub.Arguments)
	case "force_stop":
		request.ForceStop, err = DecodeArguments[appwire.ThreadForceStopParams](hub.Arguments)
	default:
		return request, appwire.InvalidParams("unknown Manager stop mode")
	}
	if err != nil {
		return request, err
	}
	var ref string
	switch hub.Mode {
	case "interrupt":
		ref = request.Interrupt.Ref
	case "delegate":
		ref = request.Delegate.Ref
	case "owned_delegate":
		ref = request.OwnedDelegate.Ref
	case "job":
		ref = request.Job.Ref
	case "shutdown":
		ref = request.Shutdown.Ref
	case "force_stop":
		ref = request.ForceStop.Ref
	}
	if _, err := appwire.ParseRef(strings.TrimSpace(ref)); err != nil {
		return request, appwire.InvalidParams(err.Error())
	}
	return request, request.Validate()
}
