package hubtool

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

func TestManagerDelegateHubOnlyDescriptionsCoachHubCreation(t *testing.T) {
	t.Parallel()
	base := tool.DefDelegate()
	owned := base.Parameters["properties"].(map[string]any)
	const marker = "__owned_only__"
	owned["prompt"].(map[string]any)["description"] = marker
	owned["reasoning_effort"].(map[string]any)["description"] = marker
	def := DelegateDefinition(base, false)
	props := def.Parameters["properties"].(map[string]any)
	for _, key := range []string{"prompt", "reasoning_effort"} {
		text := props[key].(map[string]any)["description"].(string)
		if text == "" || strings.Contains(text, marker) || owned[key].(map[string]any)["description"] != marker {
			t.Errorf("hub-only %s kept the owned-delegate instructions: %q", key, text)
		}
	}
	prompt := props["prompt"].(map[string]any)["description"].(string)
	for _, field := range []string{"task_list", "fork_context", "isolation"} {
		if props[field] != nil || strings.Contains(prompt, field) {
			t.Errorf("hub-only schema advertises the refused argument %s", field)
		}
	}
}

func TestManagerDelegateEffortDescriptionStatesHubDefault(t *testing.T) {
	t.Parallel()
	base := tool.DefDelegate()
	effort := base.Parameters["properties"].(map[string]any)["reasoning_effort"].(map[string]any)
	const owned = "__owned_effort__"
	effort["description"] = owned
	def := DelegateDefinition(base, true)
	hubBranch := hubBranchArgumentNames(tool.WithIntentParameter(def).Parameters)
	description := hubBranch["reasoning_effort"].(map[string]any)["description"].(string)
	if !strings.Contains(description, owned) || description == owned || effort["description"] != owned {
		t.Fatalf("branch effort guidance = %q, owned = %q", description, owned)
	}
	creation, err := DecodeCreation(map[string]any{
		"prompt": "worker task",
		"hub":    map[string]any{"cwd": "/tmp", "model": "openai/gpt-5.2", "watch": map[string]any{"completion": true}},
	})
	if err != nil || creation.Start.ReasoningEffort != "" {
		t.Fatalf("omitted effort overrides the launch default: %+v, err = %v", creation, err)
	}
}

func TestManagerCreationPartialIdentityStopsBeforeWatch(t *testing.T) {
	t.Parallel()
	partial := appwire.ThreadStartPartialErrorData{CreatedRef: "local:worker", CreatedInstanceID: "instance"}
	out, proceed := CreationResult(appwire.SessionOperationResponse{}, appwire.WireError{Code: appwire.CodeConflict, Message: "launch interrupted", Data: partial})
	if proceed || out.Created.Status != "created" || out.Created.Ref != partial.CreatedRef || out.Created.InstanceID != partial.CreatedInstanceID || out.Created.Error == "" {
		t.Fatalf("partial creation = %+v, proceed = %t", out, proceed)
	}
	if out.Watch.Status != "notAttached" || out.Input.Status != "notSubmitted" {
		t.Fatalf("stages after partial creation = %+v", out)
	}
}

func TestManagerCreationMissingIdentityStopsBeforeInput(t *testing.T) {
	t.Parallel()
	resp := appwire.SessionOperationResponse{Create: &appwire.ThreadStartResponse{}}
	resp.Create.Thread.Evener.Ref = "local:worker"
	if out, proceed := CreationResult(resp, nil); proceed || out.Created.Status != "unknown" || out.Created.Error == "" {
		t.Fatalf("missing instance = %+v, proceed = %t", out, proceed)
	}
	resp.Create.Thread.Evener.InstanceID = "instance"
	out, proceed := CreationResult(resp, nil)
	if !proceed || out.RecordWatch(map[string]any{}, nil) || out.Watch.Status != "failed" || out.Input.Status != "notSubmitted" {
		t.Fatalf("missing watch identity = %+v, proceed = %t", out, proceed)
	}
}
