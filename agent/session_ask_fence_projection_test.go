package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestAskFenceSnapshotMetadataUsesFullLiveArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		mutate              func(*schema.AskUserQuestion)
		multiple            bool
		complete, truncated bool
	}{
		{name: "complete", complete: true},
		{name: "description", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Description = "decision description" }},
		{name: "recommended", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Recommended = true }},
		{name: "multi_select", mutate: func(q *schema.AskUserQuestion) { q.MultiSelect = true }},
		{name: "why", mutate: func(q *schema.AskUserQuestion) { q.Why = "decision reason" }},
		{name: "if_unanswered", mutate: func(q *schema.AskUserQuestion) { q.IfUnanswered = "fallback" }},
		{name: "two_questions", multiple: true},
		{name: "question_cut", mutate: func(q *schema.AskUserQuestion) { q.Question = strings.Repeat("界", 201) }, truncated: true},
		{name: "label_cut", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Label = strings.Repeat("界", 81) }, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			armLiveAskExecution(s)
			s.SetBootGeneration("snapshot-boot")
			q := schema.AskUserQuestion{Question: "question", Options: []schema.AskUserOption{{Label: "one"}, {Label: "two"}}}
			if tc.mutate != nil {
				tc.mutate(&q)
			}
			questions := []schema.AskUserQuestion{q}
			if tc.multiple {
				questions = append(questions, q)
			}
			args, err := json.Marshal(struct {
				Questions []schema.AskUserQuestion `json:"questions"`
			}{questions})
			if err != nil {
				t.Fatal(err)
			}
			var input map[string]any
			if err := json.Unmarshal(args, &input); err != nil {
				t.Fatal(err)
			}
			// Input requires description even when empty, unlike persisted state.
			for i, rawQuestion := range input["questions"].([]any) {
				for j, option := range rawQuestion.(map[string]any)["options"].([]any) {
					option.(map[string]any)["description"] = questions[i].Options[j].Description
				}
			}
			res := s.reg.ExecuteCall(context.WithValue(tripwireCtx(t), ctxToolCallID, "displayed-call"), s.env, agenttest.AskUserCall("displayed-call", input))
			if res.IsError {
				t.Fatalf("fixture invalid %+v", res)
			}
			excerpt, state := s.PendingAskSnapshot()
			if excerpt == nil || excerpt.Complete == nil || excerpt.Truncated == nil || *excerpt.Complete != tc.complete || *excerpt.Truncated != tc.truncated || excerpt.TurnID != "turn-live" || excerpt.CallID != "displayed-call" || excerpt.Count != len(questions) || state.BootGeneration != "snapshot-boot" || state.CompositeTotal != 1 || state.CalllessCount != 0 {
				t.Fatalf("excerpt=%+v state=%+v", excerpt, state)
			}
			*excerpt.Complete = !*excerpt.Complete
			*excerpt.Truncated = !*excerpt.Truncated
			excerpt.Options[0] = "mutated"
			state.Calls[0].CallID = "mutated"
			again, calls := s.PendingAskSnapshot()
			if *again.Complete != tc.complete || *again.Truncated != tc.truncated || again.Options[0] == "mutated" || calls.Calls[0].CallID != "displayed-call" {
				t.Fatal("snapshot aliases session")
			}
		})
	}
}

func TestAskFenceSnapshotExhaustiveAndDisplayedLegacyHasNoBorrowedIdentity(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.SetBootGeneration("current")
	composites := appwire.MaxPendingAskComposites + 1
	s.mu.Lock()
	s.questions.Replace([]admission.AskQuestion{{Question: "first legacy"}})
	s.syncIdleBlockedLocked()
	for i := range composites {
		s.execution.turnID = fmt.Sprintf("turn-%d", i)
		s.questions.AppendCall([]admission.AskQuestion{{Question: "named"}}, []byte(`{"questions":[{"question":"named"}]}`), s.execution.turnID, fmt.Sprintf("call-%d", i))
		s.syncIdleBlockedLocked()
	}
	s.mu.Unlock()
	excerpt, state := s.PendingAskSnapshot()
	if excerpt.TurnID != "" || excerpt.CallID != "" || excerpt.Complete != nil || excerpt.Truncated != nil || excerpt.Count != composites+1 || state.CompositeTotal != composites || len(state.Calls) != composites || state.CalllessCount != 1 || state.CallsTruncated {
		t.Fatalf("owner clamped or borrowed displayed identity excerpt=%+v state=%+v", excerpt, state)
	}
	capture, err := captureAskFence(excerpt, state, &state.Revision, state.BootGeneration)
	if err != nil || len(capture.Resolution.Calls) != composites || capture.Resolution.LegacyCount != 1 {
		t.Fatalf("capture=%+v error=%v", capture, err)
	}
}

// Several calls in one execution share a turn link. The wire observation
// must identify each resolved call by the pair on its projected ask row.
func TestAskResolutionProjectsCallLevelEvidence(t *testing.T) {
	t.Parallel()
	s, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	ctx, first := seedAskFence(t, s, "current")
	appendFenceAsk(t, s, "ask2", first.Calls[0].TurnID)
	_, pair := s.PendingAskSnapshot()
	if len(pair.Calls) != 2 || pair.Calls[0].CallID != "ask1" || pair.Calls[1].CallID != "ask2" {
		t.Fatalf("pending calls = %+v", pair.Calls)
	}
	if pair.Calls[0].TurnID != pair.Calls[1].TurnID {
		t.Fatalf("calls are not siblings of one execution: %+v", pair.Calls)
	}
	adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done-sentinel") })
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "both-answer", Input: clientMutationInput("Postgres", nil, nil),
		ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ran=%v error=%v", ran, err)
	}
	turn := assertAskEvidence(t, s, "both-answer", pair.Calls, 0)
	if !reflect.DeepEqual(turn.AnswerToTurnIDs, []string{pair.Calls[0].TurnID}) {
		t.Fatalf("answer link = %v, want the single execution turn", turn.AnswerToTurnIDs)
	}

	items, _ := apptranscript.ProjectEntryParts(turn.TurnID, 0, turn, nil, nil, nil)
	if len(items) != 1 {
		t.Fatalf("answer projected %d items", len(items))
	}
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var projected struct {
		Observation map[string]json.RawMessage `json:"observation"`
	}
	if err := json.Unmarshal(raw, &projected); err != nil {
		t.Fatal(err)
	}
	encoded, ok := projected.Observation["resolvedAskCalls"]
	if !ok {
		t.Fatalf("answer observation carries no call-level resolution: %s", raw)
	}
	var got []appwire.PendingAskCall
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, pair.Calls) {
		t.Fatalf("resolvedAskCalls = %+v, want the admitted calls in order %+v", got, pair.Calls)
	}

	// Matching just the call ID would accept a row from the wrong turn.
	projectedAskCalls := map[appwire.PendingAskCall]bool{}
	for _, entry := range answerLinkRecords(t, s) {
		if entry.Kind != schema.TurnAssistant {
			continue
		}
		askItems, _ := apptranscript.ProjectEntryParts(entry.TurnID, 0, entry, nil, nil, nil)
		for _, item := range askItems {
			if item.ToolName == "ask_user" {
				projectedAskCalls[appwire.PendingAskCall{TurnID: item.TurnID, CallID: item.CallID}] = true
			}
		}
	}
	for _, call := range got {
		if !projectedAskCalls[call] {
			t.Fatalf("resolved call %+v matches no projected ask row (rows=%v)", call, projectedAskCalls)
		}
	}
}

func TestAskFenceInlineEvidenceRetainsCallsButExcludesActiveExecutionLink(t *testing.T) {
	t.Parallel()
	s := newDurableAdmissionAskSession(t, SessionConfig{})
	s.beginExecution("inline-self")
	s.mu.Lock()
	execution := s.execution.turnID
	s.mu.Unlock()
	appendFenceAsk(t, s, "same-execution-ask", execution)
	s.SetBootGeneration("current")
	_, pair := s.PendingAskSnapshot()
	_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "inline-answer", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
	if err != nil {
		t.Fatal(err)
	}
	appendFenceAsk(t, s, "same-execution-later", execution)
	if !s.injectDrainedSteering() {
		t.Fatal("no inline delivery")
	}
	turn := assertAskEvidence(t, s, "inline-answer", pair.Calls, 0)
	if len(turn.AnswerToTurnIDs) != 0 {
		t.Fatalf("active execution self-link=%v", turn.AnswerToTurnIDs)
	}
	items, _ := apptranscript.ProjectEntryParts(execution, 0, turn, nil, nil, nil)
	if len(items) != 1 || items[0].Observation != nil {
		t.Fatalf("empty answer links manufactured an observation edge: %+v", items)
	}
	s.completeExecution(schema.TurnCompleted)
	assertFenceSurvivor(t, s, "same-execution-later")
	assertFenceSurvivor(t, closeAndRestoreSession(t, s, s.stateDir), "same-execution-later")
}
