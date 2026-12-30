package model_test

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

// A session prices the row resolved by its own registry.
func TestSessionCostFor_ResolvesTheRowsCost(t *testing.T) {
	t.Parallel()
	sess := selectionSession(t, modelClient(t, nil), "openai/gpt-5.2")

	cost := sess.CostFor("anthropic/claude-opus-4-5")
	if cost == nil {
		t.Fatal("CostFor(anthropic/claude-opus-4-5) = nil, want the curated row's cost")
	}
	if cost.Input <= 0 || cost.Output <= 0 {
		t.Fatalf("CostFor = %+v, want positive input and output rates", cost)
	}

	res, err := sess.Client().Resolve("anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cost, res.Caps.Cost) {
		t.Fatalf("CostFor = %+v, want the resolved row's cost %+v", cost, res.Caps.Cost)
	}
}

// Both unresolved and unpriced references leave the dollar amount unset.
func TestSessionCostFor_UnpricedReferenceIsNil(t *testing.T) {
	t.Parallel()
	sess := selectionSession(t, modelClient(t, nil), "openai/gpt-5.2")

	for _, ref := range []string{
		"no-such-instance/whatever", // unknown instance: an error
		"",                          // empty reference: an error
		"anthropic/totally-unknown", // synthesized row, no cost
		"/claude-opus-4-5",          // a pre-registry meta with no instance
	} {
		if cost := sess.CostFor(ref); cost != nil {
			t.Errorf("CostFor(%q) = %+v, want nil", ref, cost)
		}
	}
}

func TestSession_ContextManager_AccumulatesUsage(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient(func(llm.Request) llm.Response {
		resp := agenttest.FinalResponse("ok")
		resp.Usage = llm.Usage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, ReasoningTokens: new(10)}
		return resp
	})
	sess := turnSession(t, client, "gpt-5.2", agent.SessionConfig{})
	if _, err := sess.ProcessInput(t.Context(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	usage := sess.CumulativeUsageSnapshot()
	if usage.InputTokens != 100 || usage.OutputTokens != 50 || usage.TotalTokens != 150 || usage.ReasoningTokens == nil || *usage.ReasoningTokens != 10 {
		t.Fatalf("cumulative usage = %+v, want 100 input, 50 output, 150 total and 10 reasoning tokens", usage)
	}
}
