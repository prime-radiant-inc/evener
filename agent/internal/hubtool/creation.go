package hubtool

import (
	"encoding/json"
	"errors"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

// Creation describes a top-level session, the watch it needs and its opening input.
type Creation struct {
	Start  appwire.ThreadStartParams
	watch  appwire.SessionWatchRequest
	Prompt string
}

// DecodeCreation validates all arguments before the Manager can launch a session.
func DecodeCreation(args map[string]any) (Creation, error) {
	for key := range args {
		if key != "prompt" && key != "hub" && key != "intent" && key != "reasoning_effort" {
			return Creation{}, appwire.InvalidParams("hub creation cannot combine owned delegate arguments")
		}
	}
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return Creation{}, appwire.InvalidParams("prompt is required")
	}
	// The schema enum-constrains the effort; an empty value keeps the hub's
	// launch default.
	effort, _ := args["reasoning_effort"].(string)
	raw, err := json.Marshal(args["hub"])
	if err != nil {
		return Creation{}, err
	}
	type target struct {
		Host  string                      `json:"host"`
		CWD   string                      `json:"cwd"`
		Model string                      `json:"model"`
		Watch appwire.SessionWatchRequest `json:"watch"`
	}
	hub, err := DecodeArguments[target](raw)
	if err != nil || hub.CWD == "" || hub.Model == "" {
		return Creation{}, appwire.InvalidParams("hub creation requires cwd, model and watch")
	}
	// The hub owns the reachable roster: a named host is forwarded as the start
	// source and routeThreadStart resolves or refuses it authoritatively. An
	// absent host keeps the historical local default.
	sourceID := strings.TrimSpace(hub.Host)
	if sourceID == "" {
		sourceID = "local"
	}
	if err := ValidateWatchSelectors(hub.Watch.Events, hub.Watch.Completion, 0); err != nil {
		return Creation{}, appwire.InvalidParams("invalid hub watch selectors")
	}
	return Creation{
		Start: appwire.ThreadStartParams{
			Harness: "evener", Source: sourceID, CWD: hub.CWD, Model: hub.Model, ReasoningEffort: effort,
		},
		watch:  hub.Watch,
		Prompt: prompt,
	}, nil
}

// WatchRequest targets the session identified by the creation response.
func (c Creation) WatchRequest(ref string) map[string]any {
	c.watch.Ref = ref
	return map[string]any{"operation": "create", "hub": c.watch}
}

type managerCreateStage struct {
	Status     string `json:"status"`
	Ref        string `json:"ref,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Error      string `json:"error,omitempty"`
}

type managerWatchStage struct {
	Status  string `json:"status"`
	WatchID string `json:"watch_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

type managerInputStage struct {
	Status           string                      `json:"status"`
	Disposition      appwire.MutationDisposition `json:"disposition,omitempty"`
	Error            string                      `json:"error,omitempty"`
	ClientMutationID string                      `json:"clientMutationId,omitempty"`
}

// CreateOutcome reports each stage separately so later failures retain the created identity.
type CreateOutcome struct {
	Created managerCreateStage `json:"created"`
	Watch   managerWatchStage  `json:"watch"`
	Input   managerInputStage  `json:"input"`
}

// CreationResult reports whether the Manager may attach a watch. Even a partial
// failure with a created ref must stop here.
func CreationResult(created appwire.SessionOperationResponse, err error) (CreateOutcome, bool) {
	out := CreateOutcome{
		Created: managerCreateStage{Status: "unknown"},
		Watch:   managerWatchStage{Status: "notAttached"},
		Input:   managerInputStage{Status: "notSubmitted"},
	}
	if err != nil {
		out.Created.Error = err.Error()
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			var partial appwire.ThreadStartPartialErrorData
			if body, marshalErr := json.Marshal(wire.Data); marshalErr == nil && json.Unmarshal(body, &partial) == nil {
				out.Created.Ref, out.Created.InstanceID = partial.CreatedRef, partial.CreatedInstanceID
				if partial.CreatedRef != "" {
					out.Created.Status = "created"
				} else if partial.MutationOutcome == appwire.MutationOutcomeNotAccepted {
					out.Created.Status = "notAccepted"
				}
			}
		}
		return out, false
	}
	if created.Create == nil || created.Create.Thread.Evener.Ref == "" || created.Create.Thread.Evener.InstanceID == "" {
		out.Created.Error = "creation returned no authoritative identity"
		return out, false
	}
	out.Created = managerCreateStage{Status: "created", Ref: created.Create.Thread.Evener.Ref, InstanceID: created.Create.Thread.Evener.InstanceID}
	return out, true
}

// RecordWatch permits input only after the watch has a durable identity.
func (out *CreateOutcome) RecordWatch(watch any, err error) bool {
	if err != nil {
		out.Watch.Status = "failed"
		out.Watch.Error = err.Error()
		return false
	}
	out.Watch.Status = "attached"
	if result, ok := watch.(tool.StateResult); ok {
		watch = result.State
	}
	if encoded, marshalErr := json.Marshal(watch); marshalErr == nil {
		var registered struct {
			WatchID string `json:"watch_id"`
		}
		if json.Unmarshal(encoded, &registered) == nil {
			out.Watch.WatchID = registered.WatchID
		}
	}
	if out.Watch.WatchID == "" {
		out.Watch = managerWatchStage{Status: "failed", Error: "watch returned no durable identity"}
		return false
	}
	return true
}

// InputRequest binds the opening prompt to the created instance and mutation ID.
func (out *CreateOutcome) InputRequest(prompt, id string, err error) *appwire.TurnStartParams {
	if err != nil {
		out.Input.Error = err.Error()
		return nil
	}
	out.Input.ClientMutationID = id
	return &appwire.TurnStartParams{
		Ref: out.Created.Ref, ExpectedInstanceID: out.Created.InstanceID, ClientMutationID: id,
		Input: []appwire.InputItem{{Type: "text", Text: prompt}},
	}
}

// RecordInput keeps the submitted mutation ID even when acceptance is uncertain.
func (out *CreateOutcome) RecordInput(input appwire.SessionOperationResponse, err error) {
	if err != nil {
		out.Input.Status, out.Input.Error = "unknown", err.Error()
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			var detail appwire.ErrorData
			if raw, marshalErr := json.Marshal(wire.Data); marshalErr == nil && json.Unmarshal(raw, &detail) == nil && detail.MutationOutcome == appwire.MutationOutcomeNotAccepted {
				out.Input.Status = "notAccepted"
			}
		}
		return
	}
	if input.Start == nil {
		out.Input.Status, out.Input.Error = "unknown", "input returned no receipt"
		return
	}
	out.Input.Status, out.Input.Disposition = "submitted", input.Start.Receipt.Disposition
}
