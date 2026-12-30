package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
)

func TestDefCommunicate_DefaultSchema_NoDecisionField(t *testing.T) {
	t.Parallel()
	// Default communicate schema should NOT include the decision field.
	// Decision is only needed for orchestration (toil) and gives the model
	// an escape hatch to rationalize giving up in standalone mode.
	td := tool.DefCommunicate()
	props, _ := td.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)

	if _, exists := outProps["decision"]; exists {
		t.Fatal("default communicate schema should not have decision field")
	}

	// output.required should not include "decision"
	required, _ := output["required"].([]string)
	for _, r := range required {
		if r == "decision" {
			t.Fatal("default communicate output.required should not include decision")
		}
	}
}

func TestWithAllowedDecisions_RegistryPreservesDecisionSchema(t *testing.T) {
	t.Parallel()
	// Regression: registerCommunicateTool must pick up the profile's
	// communicate definition (with the decision field injected by
	// WithAllowedDecisions) via its reg.Get guard, rather than overwriting it
	// with the plain DefCommunicateNamed base definition.
	p := WithAllowedDecisions(NewOpenAIProfile("gpt-5.2"), []string{"approved", "rejected"})
	reg, err := newProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}

	// Call the real production function. If its reg.Get guard is removed, it
	// will overwrite the profile's decision-bearing definition with the plain
	// base, and the assertion below will fail.
	deps := &toolDeps{
		emit:                   func(events.EventData) {},
		deliverCommunicate:     func(events.CommunicateData) error { return nil },
		abort:                  func(context.Context) error { return nil },
		drainSteering:          func() []steeringMessage { return nil },
		prependSteering:        func([]steeringMessage) {},
		resultToolName:         func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool { return true },
	}
	_ = registerCommunicateTool(reg, deps)

	final := reg.Get("communicate")
	if final == nil {
		t.Fatal("communicate not found in registry after registerCommunicateTool")
	}
	props, _ := final.Definition.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, exists := outProps["decision"]; !exists {
		t.Fatal("decision field lost by registerCommunicateTool — guard (reg.Get check) missing from production code")
	}
}
