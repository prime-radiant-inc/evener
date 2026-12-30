package agenttest

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/llm"
)

// Tests that assert on what a session sent to its provider rely on the
// adapters recording every request, in order, and handing out copies.
func TestAdaptersRecordEveryRequestInOrder(t *testing.T) {
	ctx := context.Background()
	requests := []llm.Request{
		{Model: "first", PromptCacheKey: "one", Messages: []llm.Message{llm.User("a")}},
		{Model: "second", PromptCacheKey: "two", Messages: []llm.Message{llm.User("b")}},
	}
	respond := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("reply")} }

	fake := &FakeAdapter{Provider: "fake"}
	fake.SetSteps([]func(llm.Request) llm.Response{respond})
	tracking := &ModelTrackingAdapter{Provider: "tracked", Respond: func(r llm.Request) (llm.Response, error) { return respond(r), nil }}
	scripted := &ScriptedAdapter{Provider: "scripted", Responder: respond}

	adapters := map[string]struct {
		complete func(llm.Request) (llm.Response, error)
		stream   func(llm.Request) (llm.Stream, error)
		recorded func() []llm.Request
		provider string
	}{
		"FakeAdapter": {
			func(r llm.Request) (llm.Response, error) { return fake.Complete(ctx, r) },
			func(r llm.Request) (llm.Stream, error) { return fake.Stream(ctx, r) },
			fake.Requests, "fake",
		},
		"ModelTrackingAdapter": {
			func(r llm.Request) (llm.Response, error) { return tracking.Complete(ctx, r) },
			func(r llm.Request) (llm.Stream, error) { return tracking.Stream(ctx, r) },
			tracking.Requests, "tracked",
		},
		"ScriptedAdapter": {
			func(r llm.Request) (llm.Response, error) { return scripted.Complete(ctx, r) },
			func(r llm.Request) (llm.Stream, error) { return scripted.Stream(ctx, r) },
			scripted.Requests, "scripted",
		},
	}
	for name, a := range adapters {
		t.Run(name, func(t *testing.T) {
			for i, req := range requests {
				resp, err := a.complete(req)
				if err != nil || resp.Provider != a.provider || resp.Model != req.Model {
					t.Fatalf("response %d = %+v, %v; want provider %q and model %q stamped", i, resp, err, a.provider, req.Model)
				}
			}
			recorded := a.recorded()
			if len(recorded) != len(requests) {
				t.Fatalf("recorded %d requests, want %d", len(recorded), len(requests))
			}
			for i, got := range recorded {
				if !reflect.DeepEqual(got, requests[i]) {
					t.Fatalf("recorded request %d = %+v, want %+v", i, got, requests[i])
				}
			}
			recorded[0].Model = "mutated"
			if again := a.recorded(); again[0].Model != requests[0].Model {
				t.Fatalf("Requests exposed its backing slice: %q", again[0].Model)
			}
			if _, err := a.stream(requests[0]); !errors.Is(err, llm.ErrStreamUnsupported) {
				t.Fatalf("Stream error = %v, want ErrStreamUnsupported", err)
			}
		})
	}

	if got := tracking.Models(); !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("ModelTrackingAdapter.Models = %v, want call order", got)
	}
}

// A fault-injection test only proves recovery if the injected fault reaches the
// caller instead of the scripted reply.
func TestScriptedAdapterFaultReplacesTheReply(t *testing.T) {
	replies := 0
	fault := errors.New("injected fault")
	adapter := &ScriptedAdapter{
		Provider:  "scripted",
		Responder: func(llm.Request) llm.Response { replies++; return llm.Response{Message: llm.Assistant("reply")} },
	}
	if _, err := adapter.Complete(context.Background(), llm.Request{Model: "m"}); err != nil || replies != 1 {
		t.Fatalf("ordinary call: err=%v replies=%d", err, replies)
	}

	adapter.FaultResponder = func(llm.Request) error { return fault }
	if _, err := adapter.Complete(context.Background(), llm.Request{Model: "m"}); !errors.Is(err, fault) {
		t.Fatalf("faulted call error = %v, want the injected fault", err)
	}
	if replies != 1 {
		t.Fatalf("the responder ran %d times, want it skipped by the fault", replies)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("recorded %d requests, want the faulted one too", got)
	}
}

func TestModelTrackingAdapterReturnsTheResponseError(t *testing.T) {
	fault := errors.New("response fault")
	adapter := &ModelTrackingAdapter{Provider: "tracked", Respond: func(llm.Request) (llm.Response, error) {
		return llm.Response{}, fault
	}}
	if _, err := adapter.Complete(context.Background(), llm.Request{Model: "m"}); !errors.Is(err, fault) {
		t.Fatalf("Complete error = %v, want the response fault", err)
	}
}

func TestFakeAdapterPlannerAndScriptExhaustion(t *testing.T) {
	adapter := &FakeAdapter{Provider: "fake"}
	adapter.SetSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("scripted")} },
	})
	first, err := adapter.Complete(context.Background(), llm.Request{Model: "m"})
	if err != nil || first.Text() != "scripted" {
		t.Fatalf("first response = %q, %v", first.Text(), err)
	}
	second, err := adapter.Complete(context.Background(), llm.Request{Model: "m"})
	if err != nil || second.Provider != "fake" || second.Model != "m" || second.Message.Role != llm.RoleAssistant {
		t.Fatalf("an exhausted script must still answer as the provider: %+v, %v", second, err)
	}

	if _, err := adapter.PlanResponsesContinuation(llm.Request{}); err == nil {
		t.Fatal("a missing planner must fail, not plan silently")
	}
	planFault := errors.New("planner fault")
	adapter.PlanResponsesContinuationFunc = func(llm.Request) (llm.ResponsesContinuationPlan, error) {
		return llm.ResponsesContinuationPlan{ContinuationStorageAllowed: true}, planFault
	}
	if _, err := adapter.PlanResponsesContinuation(llm.Request{}); !errors.Is(err, planFault) {
		t.Fatalf("planner error = %v, want the planner's", err)
	}
	adapter.PlanResponsesContinuationFunc = func(llm.Request) (llm.ResponsesContinuationPlan, error) {
		return llm.ResponsesContinuationPlan{ContinuationStorageAllowed: true}, nil
	}
	if plan, err := adapter.PlanResponsesContinuation(llm.Request{}); err != nil || !plan.ContinuationStorageAllowed {
		t.Fatalf("plan = %+v, %v, want the planner's plan", plan, err)
	}
}
