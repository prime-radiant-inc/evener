package hubtool

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"

	"primeradiant.com/evener/appwire"
)

type managerActionSchema struct {
	name   string
	params any
}

var managerControlActions = []managerActionSchema{
	{"approval", appwire.SandboxEscalationResolveParams{}},
	{"resume", appwire.ThreadResumeParams{}},
	{"fork", appwire.ThreadForkParams{}},
	{"clear", appwire.ThreadClearParams{}},
	{"model", appwire.ThreadModelSetParams{}},
	{"vision_model", appwire.ThreadVisionModelSetParams{}},
	{"reasoning_effort", appwire.ThreadReasoningEffortSetParams{}},
	{"compact", appwire.ThreadCompactStartParams{}},
	{"drain_queue", appwire.TurnDrainAsSteerParams{}},
	{"promote_queued", appwire.TurnPromoteQueuedAsSteerParams{}},
	{"cancel_queued", appwire.TurnCancelQueuedParams{}},
	{"rename", appwire.ThreadNameSetParams{}},
	{"goal", appwire.GoalSetParams{}},
	{"human_notes", appwire.NotesHumanSetParams{}},
	{"remove_url", appwire.UrlsRemoveParams{}},
	{"archive", appwire.ArchiveParams{}},
	{"delete", appwire.SessionDeleteParams{}},
	{"pin", appwire.SessionPinAssignParams{}},
	{"unpin", appwire.SessionPinUnpinParams{}},
	{"seen", appwire.SessionSeenSetParams{}},
}

// ParametersSchema derives only argument shape from existing typed wire
// parameters. Dispatch below still uses explicit concrete types, never reflection
// or a method name from a tool argument.
func ParametersSchema(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": ParametersSchema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": ParametersSchema(t.Elem())}
	case reflect.Struct:
		props := map[string]any{}
		required := []string{}
		for f := range t.Fields() {
			tag := strings.Split(f.Tag.Get("json"), ",")
			key := tag[0]
			if !f.IsExported() || key == "" || key == "-" || key == "managerProof" || key == "threadId" || key == "includeChildren" && t == reflect.TypeFor[appwire.SessionDeleteParams]() {
				continue
			}
			if key == "clientMutationId" && t == reflect.TypeFor[appwire.ThreadForkParams]() {
				// Optional and refused by hubs that do not announce it, which a
				// model has no way to know.
				continue
			}
			property := ParametersSchema(f.Type)
			if key == "kind" && t == reflect.TypeFor[appwire.ArchiveParams]() {
				property["const"] = "session"
			}
			props[key] = property
			if !strings.Contains(f.Tag.Get("json"), "omitempty") || key == "ref" && t == reflect.TypeFor[appwire.ThreadResumeParams]() {
				required = append(required, key)
			}
		}
		result := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
		if len(required) > 0 {
			result["required"] = required
		}
		return result
	}
	return map[string]any{"type": "object"}
}

func managerControlSchema() map[string]any {
	actions := make([]string, 0, len(managerControlActions))
	branches := make([]any, 0, len(managerControlActions))
	for _, a := range managerControlActions {
		actions = append(actions, a.name)
		branches = append(branches, map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "const": a.name}, "arguments": ParametersSchema(reflect.TypeOf(a.params))}, "required": []string{"action", "arguments"}})
	}
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"action":    map[string]any{"type": "string", "enum": actions},
		"arguments": map[string]any{"type": "object"},
	}, "required": []string{"action", "arguments"}, "oneOf": branches}
}

// DecodeArguments rejects fields outside the selected wire parameter type.
func DecodeArguments[T any](raw []byte) (*T, error) {
	var p T
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, appwire.InvalidParams(err.Error())
	}
	return &p, nil
}

// DecodeControl builds a typed request without supplying actor metadata.
func DecodeControl(args map[string]any) (appwire.SessionControlRequest, error) {
	for key := range args {
		if key != "action" && key != "arguments" && key != "intent" {
			return appwire.SessionControlRequest{}, appwire.InvalidParams("unsupported session_control argument")
		}
	}
	raw, err := json.Marshal(args["arguments"])
	if err != nil {
		return appwire.SessionControlRequest{}, err
	}
	return decodeManagerControl(args["action"], raw)
}

func decodeManagerControl(action any, raw []byte) (appwire.SessionControlRequest, error) {
	var r appwire.SessionControlRequest
	name, ok := action.(string)
	if !ok {
		return r, appwire.InvalidParams("session control action required")
	}
	r.Action = name
	// Internal actor proof and thread-id aliases are not tool arguments.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return r, appwire.InvalidParams(err.Error())
	}
	if fields == nil {
		return r, appwire.InvalidParams("typed session control arguments required")
	}
	if _, present := fields["managerProof"]; present {
		return r, appwire.InvalidParams("actor metadata is not a tool argument")
	}
	if _, present := fields["threadId"]; present {
		return r, appwire.InvalidParams("a canonical ref is required")
	}
	if value, present := fields["ref"]; present {
		var ref string
		if err := json.Unmarshal(value, &ref); err != nil {
			return r, appwire.InvalidParams(err.Error())
		}
		if _, err := appwire.ParseRef(ref); err != nil {
			return r, appwire.InvalidParams(err.Error())
		}
	}
	var err error
	switch name {
	case "approval":
		r.Approval, err = DecodeArguments[appwire.SandboxEscalationResolveParams](raw)
	case "resume":
		r.Resume, err = DecodeArguments[appwire.ThreadResumeParams](raw)
	case "fork":
		r.Fork, err = DecodeArguments[appwire.ThreadForkParams](raw)
	case "clear":
		r.Clear, err = DecodeArguments[appwire.ThreadClearParams](raw)
	case "model":
		r.Model, err = DecodeArguments[appwire.ThreadModelSetParams](raw)
	case "vision_model":
		r.VisionModel, err = DecodeArguments[appwire.ThreadVisionModelSetParams](raw)
	case "reasoning_effort":
		r.ReasoningEffort, err = DecodeArguments[appwire.ThreadReasoningEffortSetParams](raw)
	case "compact":
		r.Compact, err = DecodeArguments[appwire.ThreadCompactStartParams](raw)
	case "drain_queue":
		r.DrainQueue, err = DecodeArguments[appwire.TurnDrainAsSteerParams](raw)
	case "promote_queued":
		r.PromoteQueued, err = DecodeArguments[appwire.TurnPromoteQueuedAsSteerParams](raw)
	case "cancel_queued":
		r.CancelQueued, err = DecodeArguments[appwire.TurnCancelQueuedParams](raw)
	case "rename":
		r.Rename, err = DecodeArguments[appwire.ThreadNameSetParams](raw)
	case "goal":
		r.Goal, err = DecodeArguments[appwire.GoalSetParams](raw)
	case "human_notes":
		r.HumanNotes, err = DecodeArguments[appwire.NotesHumanSetParams](raw)
	case "remove_url":
		r.RemoveURL, err = DecodeArguments[appwire.UrlsRemoveParams](raw)
	case "archive":
		r.Archive, err = DecodeArguments[appwire.ArchiveParams](raw)
	case "delete":
		r.Delete, err = DecodeArguments[appwire.SessionDeleteParams](raw)
	case "pin":
		r.Pin, err = DecodeArguments[appwire.SessionPinAssignParams](raw)
	case "unpin":
		r.Unpin, err = DecodeArguments[appwire.SessionPinUnpinParams](raw)
	case "seen":
		r.Seen, err = DecodeArguments[appwire.SessionSeenSetParams](raw)
	default:
		return r, appwire.InvalidParams("unknown session control action")
	}
	if err != nil {
		return r, err
	}
	return r, r.Validate()
}
