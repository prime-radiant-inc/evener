package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func newConversationInputSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
}

func TestConversationInputIDsIsolation(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("missing mutation returned IDs: %v", got)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "input-719", Input: []appwire.InputItem{{Type: "text", Text: "opaque-719"}},
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"client:input-719"}
	first := s.conversationInputIDs("input-719")
	second := s.conversationInputIDs("input-719")
	if !slices.Equal(first, want) || !slices.Equal(second, want) {
		t.Fatalf("admitted input IDs: %v, %v", first, second)
	}
	first[0] = "changed-831"
	if !slices.Equal(second, want) || !slices.Equal(s.conversationInputIDs("input-719"), want) || !slices.Equal(s.clientMutations.Snapshot().Journal["input-719"].ConversationInputIDs, want) {
		t.Fatal("caller mutation changed another read or the committed journal")
	}
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("missing journal record returned IDs: %v", got)
	}
}

func TestConversationInputIDsWithoutMutation(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("absent store returned IDs: %v", got)
	}
	first := s.conversationInputIDs("")
	second := s.conversationInputIDs("")
	if len(first) != 1 || len(second) != 1 || first[0] == "" || second[0] == "" || first[0] == second[0] {
		t.Fatalf("direct inputs lack distinct identities: %v, %v", first, second)
	}
}

func TestConversationProvenance_AdmissionAndQueueRetirementAreAuthoritative(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	sampler, ok := any(s).(interface {
		ConversationProvenance() *appwire.ConversationProvenanceState
	})
	if !ok {
		t.Fatal("runtime has no authoritative conversation provenance snapshot")
	}
	before := sampler.ConversationProvenance()
	response, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "waiting-input", Input: []appwire.InputItem{{Type: "text", Text: "held until selected"}}})
	if err != nil {
		t.Fatal(err)
	}
	admitted := sampler.ConversationProvenance()
	if !admitted.Authoritative || admitted.Version != 1 || admitted.Revision <= before.Revision || !slices.Contains(admitted.AdmittedInputs, "client:waiting-input") || admitted.ConsumedFrontierID != "" {
		t.Fatalf("admission confused with consumption: %+v", admitted)
	}
	_, err = s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel-input", Index: 0, ExpectedEntryID: response.Receipt.QueueEntryIDs[0]})
	if err != nil {
		t.Fatal(err)
	}
	retired := sampler.ConversationProvenance()
	if retired.Revision <= admitted.Revision || !slices.Contains(retired.RetiredInputs, "client:waiting-input") || !slices.Contains(retired.AdmittedInputs, "client:waiting-input") {
		t.Fatalf("explicit removal lost identity or retained impossible fence: %+v", retired)
	}
}

func TestConversationProvenance_LegacyPendingIdentityIsUnknown(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "old", Input: []appwire.InputItem{{Type: "text", Text: "old pending input"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record := snapshot.Journal["old"]
		record.ConversationInputIDs = nil
		snapshot.Journal["old"] = record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if state := s.ConversationProvenance(); state.Authoritative {
		t.Fatalf("historical accepted input without identity synthesized known-empty: %+v", state)
	}
}

// Stop can terminalize a start on either side of the canonical input append.
// Only the input that never reached that append may stop fencing old output.
func TestConversationProvenance_InterruptedStartEligibility(t *testing.T) {
	t.Parallel()
	for _, incorporated := range []bool{false, true} {
		for _, recovery := range []string{"live", "restore", "fold-restore"} {
			t.Run(fmt.Sprintf("incorporated=%t/%s", incorporated, recovery), func(t *testing.T) {
				t.Parallel()
				runInterruptedConversationStart(t, incorporated, recovery)
			})
		}
	}
}

func runInterruptedConversationStart(t *testing.T, incorporated bool, recovery string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "interrupted-conversation-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nRetain the input history.\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	response := func(llm.Request) llm.Response {
		call := communicateCall("conversation-result", "opaque-result-817")
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(response, 4)...))
	// Real completed inputs provide both an older reply and enough history for
	// the summary case, without constructing transcript or provenance state.
	for i := range 4 {
		if _, err := s.ProcessInput(ctx, fmt.Sprintf("opaque-prior-%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	oldOutput := interruptedConversationOutput(t, s)
	if !appwire.ConversationOutputEligible(s.ConversationProvenance(), oldOutput) {
		t.Fatal("original committed reply was not eligible before the new admission")
	}
	const stoppedText = "opaque-stopped-639"
	start := appwire.TurnStartParams{ClientMutationID: "stopped-start", Input: []appwire.InputItem{{Type: "text", Text: stoppedText}}}
	started, err := s.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatal(err)
	}
	accepted := s.clientMutations.Snapshot()
	if accepted.PendingExecutions[start.ClientMutationID].ExecutionState != "accepted" {
		t.Fatal("start was not durably accepted before stop")
	}
	ids := accepted.Journal[start.ClientMutationID].ConversationInputIDs
	if len(ids) != 1 {
		t.Fatalf("accepted input identities=%v", ids)
	}
	inputID := ids[0]
	if appwire.ConversationOutputEligible(s.ConversationProvenance(), oldOutput) {
		t.Fatal("accepted input did not fence the older reply")
	}
	var cancelAndWait func()
	if incorporated {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		entered := make(chan struct{})
		done := make(chan error, 1)
		s.client.Register(&conversationRetryAdapter{fakeAdapter: &fakeAdapter{name: "openai"}, complete: func(req llm.Request) (llm.Response, error) {
			if !agenttest.RequestContainsUserMarker(req, stoppedText) {
				t.Error("interrupted provider request never received the accepted input")
			}
			close(entered)
			<-runCtx.Done()
			return llm.Response{}, runCtx.Err()
		}})
		go func() {
			_, ran, runErr := s.ProcessClientMutationStart(runCtx, nil)
			if !ran {
				runErr = errors.Join(runErr, errors.New("accepted start did not run"))
			}
			done <- runErr
		}()
		<-entered
		cancelAndWait = func() {
			cancel()
			if runErr := <-done; !errors.Is(runErr, context.Canceled) {
				t.Errorf("interrupted runner error=%v", runErr)
			}
		}
	}
	interrupt := appwire.TurnInterruptParams{ClientMutationID: "stop-start"}
	stopped, err := s.InterruptClientMutation(ctx, interrupt, cancelAndWait)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Receipt.TurnID != started.Turn.ID {
		t.Fatal("stop did not target the accepted start")
	}
	checkInterruptedConversationStart(t, s, start, inputID, incorporated)

	if recovery == "fold-restore" {
		s.contextMgr.CheckpointThreshold = 2
		s.contextMgr.SummarizeThreshold = 0.5
		s.contextMgr.PreserveRecentTurns = 0
		forcePressureAbove(t, s, 0.92)
		var timings events.RoundTimings
		if _, err := s.prepareModelRequestWithError(ctx, 5, &timings); err != nil {
			t.Fatal(err)
		}
		foundSummary := false
		s.mu.Lock()
		history := slices.Clone(s.history)
		s.mu.Unlock()
		for _, turn := range history {
			foundSummary = foundSummary || turn.Kind == schema.TurnSummary
			if slices.Contains(turn.ConversationInputIDs, inputID) {
				t.Fatal("compaction retained the stopped input verbatim instead of testing folded coverage")
			}
		}
		if !foundSummary {
			t.Fatal("real history did not fold into a summary")
		}
	}
	if recovery != "live" {
		s.Close()
		meta, err := schema.LoadSessionMeta(dir, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		client := llm.NewClient()
		s, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		checkInterruptedConversationStart(t, s, start, inputID, incorporated)
	}
	// A reconnect rereads this authoritative projection. Interrupted input
	// already in canonical history must still disqualify the older reply.
	state := s.ConversationProvenance()
	if !state.Authoritative || !slices.Contains(state.AdmittedInputs, inputID) {
		t.Fatalf("stopped admission disappeared or became unknown: %+v", state)
	}
	if retired := slices.Contains(state.RetiredInputs, inputID); retired == incorporated {
		t.Errorf("interrupted input retirement=%t, incorporated=%t", retired, incorporated)
	}
	if eligible := appwire.ConversationOutputEligible(state, oldOutput); eligible == incorporated {
		t.Errorf("older reply eligibility=%t, incorporated=%t", eligible, incorporated)
	}
	const freshText = "opaque-fresh-928"
	requests := 0
	s.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requests++
		if !agenttest.RequestContainsUserMarker(req, freshText) || (!incorporated && agenttest.RequestContainsUserMarker(req, stoppedText)) {
			t.Error("fresh request lost its new input or replayed the never-incorporated stopped input")
		}
		return response(req)
	}))
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "fresh-start", Input: []appwire.InputItem{{Type: "text", Text: freshText}}}); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessClientMutationStart(ctx, nil); err != nil || !ran {
		t.Fatalf("fresh start ran=%t err=%v", ran, err)
	}
	if requests != 1 {
		t.Fatalf("fresh provider requests=%d", requests)
	}
	state = s.ConversationProvenance()
	output := interruptedConversationOutput(t, s)
	coverage, ok := appwire.ResolveConversationFrontier(state, output.FrontierID)
	if !ok || slices.Contains(coverage, inputID) != incorporated {
		t.Fatalf("fresh actual request coverage=%v, incorporated=%t", coverage, incorporated)
	}
	if !appwire.ConversationOutputEligible(state, output) {
		t.Errorf("fresh committed reply ineligible after stopped start: incorporated=%t state=%+v coverage=%v", incorporated, state, coverage)
	}
}

func checkInterruptedConversationStart(t *testing.T, s *Session, start appwire.TurnStartParams, inputID string, incorporated bool) {
	t.Helper()
	snapshot := s.clientMutations.Snapshot()
	record := snapshot.Journal[start.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "interrupted" || len(record.Payload) != 0 {
		t.Fatalf("stopped start did not terminalize interrupted: %+v", record)
	}
	if len(snapshot.PendingExecutions) != 0 || snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatal("stopped input retained executable work")
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || ran {
		t.Fatalf("stopped start replayed: ran=%t err=%v", ran, err)
	}
	canonical := 0
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if entry.Turn.OriginalOrdinal == nil && slices.Contains(entry.Turn.ConversationInputIDs, inputID) {
			canonical++
			if entry.Turn.Kind != schema.TurnUserInput || entry.Turn.ClientMutationID != start.ClientMutationID {
				t.Fatal("input identity appeared outside its canonical user record")
			}
		}
	}
	want := 0
	if incorporated {
		want = 1
	}
	if canonical != want {
		t.Fatalf("canonical stopped-input records=%d, want %d", canonical, want)
	}
	replayed, err := s.AcceptClientMutationStart(start)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Turn.ID != record.StableTurnID {
		t.Fatalf("accepted mutation receipt changed on replay: %+v err=%v", replayed, err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || ran {
		t.Fatalf("receipt replay resurrected stopped input: ran=%t err=%v", ran, err)
	}
	t.Logf("interrupted start: canonical records=%d, pending=0, receipt replay preserves stopped turn", canonical)
}

func interruptedConversationOutput(t *testing.T, s *Session) *appwire.ConversationOutputProvenance {
	t.Helper()
	var output *appwire.ConversationOutputProvenance
	for index, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn); ok {
			output = item.ConversationProvenance
		}
	}
	if output == nil {
		t.Fatal("no canonical reply provenance")
	}
	return output
}

func conversationLifecycleResponse(req llm.Request) llm.Response {
	return agenttest.ToolCallResponse(communicateCall("lifecycle-output", "opaque-result-483"))
}

func newConversationLifecycleSession(t *testing.T) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.LLMRetryPolicy = &llm.RetryPolicy{MaxRetries: 1}
	cfg.LLMSleep = func(context.Context, time.Duration) error { return nil }
	s := newScriptedSummaryCompactSession(t, "lifecycle-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nRetain the input history.\n[END SUMMARY]")}
	}, withConfig(cfg), withStateDir(t.TempDir()))
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(conversationLifecycleResponse, 4)...))
	for i := range 4 {
		sendOneUserInput(t, s, fmt.Sprintf("opaque-seed-%d", i))
	}
	s.contextMgr.PreserveRecentTurns = 0
	return s
}

func restoreConversationLifecycleSession(t *testing.T, s *Session) *Session {
	t.Helper()
	s.Close()
	meta := loadMetaForTest(t, s)
	restored := restoreConversationSession(t, s.stateDir, meta, llm.NewClient())
	t.Cleanup(restored.Close)
	return restored
}

func TestConversationProvenance_FailedSelectionLifecycle(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"skill", "command"} {
		for _, recovery := range []string{"live", "restore", "fold-restore"} {
			t.Run(kind+"/"+recovery, func(t *testing.T) {
				t.Parallel()
				s := newConversationLifecycleSession(t)
				old := interruptedConversationOutput(t, s)
				params := appwire.TurnSteerParams{ClientMutationID: "failed-selection", Input: []appwire.InputItem{{Type: "text", Text: "opaque-failed-729"}, {Type: kind, Name: "absent-selection"}}}
				accepted, err := s.AcceptClientMutationSteer(params)
				if err != nil {
					t.Fatal(err)
				}
				id := s.clientMutations.Snapshot().Journal[params.ClientMutationID].ConversationInputIDs[0]
				state := s.ConversationProvenance()
				if slices.Contains(state.RetiredInputs, id) || appwire.ConversationOutputEligible(state, old) {
					t.Fatal("accepted selection was retired or failed to fence old output")
				}
				messages := s.drainSteering()
				if len(messages) != 1 || s.consumeSteeringMessage(messages[0]) != steeringRetired {
					t.Fatal("real selected input did not fail preparation")
				}
				check := func() {
					t.Helper()
					journal := s.clientMutations.Snapshot()
					record := journal.Journal[params.ClientMutationID]
					if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "failed" || len(record.Payload) != 0 || len(journal.PendingExecutions) != 0 {
						t.Fatalf("selection did not terminalize: %+v", record)
					}
					canonical, failures := 0, 0
					for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
						if entry.Turn.OriginalOrdinal != nil {
							continue
						}
						if slices.Contains(entry.Turn.ConversationInputIDs, id) {
							canonical++
						}
						if entry.Turn.ClientMutationID == params.ClientMutationID && entry.Turn.Kind == schema.TurnFailure {
							failures++
						}
					}
					if canonical != 0 || failures != 1 {
						t.Fatalf("canonical input records=%d failure records=%d", canonical, failures)
					}
					replayed, replayErr := s.AcceptClientMutationSteer(params)
					want := accepted.Receipt
					want.Disposition = appwire.MutationDispositionReplayed
					want.ProjectionState = appwire.MutationProjectionReflected
					if replayErr != nil || !reflect.DeepEqual(want, replayed.Receipt) {
						t.Fatalf("receipt replay changed: %+v err=%v", replayed, replayErr)
					}
					t.Logf("%s failure: canonical input records=%d, failure records=%d, pending=%d, exact receipt replay preserved", kind, canonical, failures, len(journal.PendingExecutions))
				}
				check()
				if recovery == "fold-restore" {
					if err := s.Compact(context.Background()); err != nil {
						t.Fatal(err)
					}
					requireConversationSummary(t, s)
				}
				if recovery != "live" {
					s = restoreConversationLifecycleSession(t, s)
					check()
				}
				s.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
					if !agenttest.RequestContainsUserMarker(req, "opaque-fresh-382") || agenttest.RequestContainsUserMarker(req, "opaque-failed-729") {
						t.Error("fresh request omitted its input or consumed failed selection")
					}
					return conversationLifecycleResponse(req)
				}))
				sendOneUserInput(t, s, "opaque-fresh-382")
				state = s.ConversationProvenance()
				output := interruptedConversationOutput(t, s)
				if !slices.Contains(state.RetiredInputs, id) || !appwire.ConversationOutputEligible(state, output) {
					t.Errorf("fresh committed output ineligible after definitive selection failure: retired=%v authoritative=%t", state.RetiredInputs, state.Authoritative)
				}
			})
		}
	}
}

func requireConversationSummary(t *testing.T, s *Session) {
	t.Helper()
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if entry.Turn.Kind == schema.TurnSummary && entry.Turn.OriginalOrdinal == nil {
			return
		}
	}
	t.Fatal("real summarizer did not publish a summary")
}

func TestConversationProvenance_FoldDuringDispatchedRequest(t *testing.T) {
	for _, fold := range []string{"summary", "summary-tail", "checkpoint"} {
		for _, incorporate := range []bool{false, true} {
			for _, retry := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/incorporated=%t/retry=%t", fold, incorporate, retry), func(t *testing.T) {
					var summaryLog *bytes.Buffer
					if fold == "checkpoint" {
						summaryLog = captureSummaryLog(t)
					} else {
						t.Parallel()
					}
					s := newConversationLifecycleSession(t)
					if fold == "summary-tail" {
						s.contextMgr.PreserveRecentTurns = 6
					}
					if fold == "checkpoint" {
						s.client.Register(&conversationRetryAdapter{fakeAdapter: &fakeAdapter{name: "lifecycle-summary"}, complete: func(llm.Request) (llm.Response, error) {
							return llm.Response{}, llm.ErrorFromHTTPStatus("lifecycle-summary", 400, "opaque-summary-failure", nil, nil)
						}})
					}
					var frozen []string
					calls := 0
					compacting := false
					s.client.Register(&conversationRetryAdapter{fakeAdapter: &fakeAdapter{name: "openai"}, complete: func(req llm.Request) (llm.Response, error) {
						if compacting {
							return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "opaque-summary-fallback-failure", nil, nil)
						}
						calls++
						attempts := 1
						if retry {
							attempts = 2
						}
						if calls > attempts {
							if !agenttest.RequestContainsUserMarker(req, "opaque-later-682") {
								t.Fatal("pending correction did not reach subsequent request")
							}
							return conversationLifecycleResponse(req), nil
						}
						if !agenttest.RequestContainsUserMarker(req, "opaque-dispatched-471") || agenttest.RequestContainsUserMarker(req, "opaque-later-682") {
							t.Fatal("actual dispatched request input set changed")
						}
						if calls == 1 {
							frozen = slices.Clone(s.ConversationProvenance().AdmittedInputs)
							before := s.ConversationProvenance().Frontiers
							if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "later-correction", Input: []appwire.InputItem{{Type: "text", Text: "opaque-later-682"}}}); err != nil {
								t.Fatal(err)
							}
							if incorporate {
								messages := s.drainSteering()
								if len(messages) != 1 || s.consumeSteeringMessage(messages[0]) != steeringDelivered {
									t.Fatal("correction did not incorporate")
								}
							}
							compacting = true
							if err := s.Compact(context.Background()); err != nil {
								t.Fatal(err)
							}
							compacting = false
							if fold == "checkpoint" {
								if got := len(summaryFailureLogRecords(t, summaryLog.Bytes())); got != 1 {
									t.Fatalf("summary failure records = %d, want 1", got)
								}
								found := false
								for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
									found = found || (entry.Turn.Kind == schema.TurnCheckpoint && entry.Turn.ConversationCoverageRef != "")
								}
								if !found {
									t.Fatal("failed summarizer did not publish checkpoint coverage")
								}
							} else {
								requireConversationSummary(t, s)
							}
							copies, corrections := 0, 0
							for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
								if entry.Turn.OriginalOrdinal != nil {
									copies++
								} else if slices.Contains(entry.Turn.ConversationInputIDs, "client:later-correction") {
									corrections++
								}
							}
							if (incorporate && corrections != 1) || (!incorporate && corrections != 0) || (fold == "summary-tail" && copies == 0) {
								t.Fatalf("fold branch not exercised: correction records=%d retained copies=%d", corrections, copies)
							}
							after := s.ConversationProvenance().Frontiers
							if len(after) <= len(before) || after[len(after)-1].ID == before[len(before)-1].ID {
								t.Fatal("compaction did not advance canonical frontier during actual provider dispatch")
							}
							t.Logf("provider dispatched, compaction advanced frontier nodes %d -> %d, frozen inputs=%d incorporated correction=%t", len(before), len(after), len(frozen), incorporate)
							if retry {
								return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "retry", nil, nil)
							}
						}
						return agenttest.ToolCallResponse(communicateCall("dispatched-output", "opaque-output-571")), nil
					}})
					sendOneUserInput(t, s, "opaque-dispatched-471")
					wantCalls := 1
					if retry {
						wantCalls = 2
					}
					if !incorporate {
						wantCalls++
					}
					if calls != wantCalls {
						t.Fatalf("provider attempts=%d want=%d", calls, wantCalls)
					}
					var output *appwire.ConversationOutputProvenance
					for index, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
						if entry.Turn.Communicate != nil && entry.Turn.Communicate.CallID == "dispatched-output" {
							item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn)
							if ok {
								output = item.ConversationProvenance
							}
						}
					}
					if output == nil {
						t.Fatal("dispatched response never committed public output")
					}
					check := func() {
						t.Helper()
						state := s.ConversationProvenance()
						covered, ok := appwire.ResolveConversationFrontier(state, output.FrontierID)
						if !state.Authoritative || !ok || !slices.Equal(covered, frozen) {
							t.Errorf("published response lost frozen coverage: authoritative=%t resolved=%t got=%v want=%v", state.Authoritative, ok, covered, frozen)
						}
						if appwire.ConversationOutputEligible(state, output) {
							t.Error("old response inherited correction admitted after dispatch")
						}
						previous := ""
						for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
							if entry.Turn.OriginalOrdinal != nil {
								continue
							}
							if node := entry.Turn.ConversationFrontier; node != nil {
								if node.BaseID != previous {
									t.Errorf("canonical frontier base=%s want=%s", node.BaseID, previous)
								}
								previous = node.ID
							}
						}
					}
					check()
					for _, recovery := range []string{"live", "restore"} {
						if recovery == "restore" {
							s = restoreConversationLifecycleSession(t, s)
							check()
						}
						s.client.Register(newFakeAdapter("openai", conversationLifecycleResponse))
						sendOneUserInput(t, s, "opaque-next-593-"+recovery)
						state := s.ConversationProvenance()
						fresh := interruptedConversationOutput(t, s)
						coverage, ok := appwire.ResolveConversationFrontier(state, fresh.FrontierID)
						wantInputs := len(frozen) + 2
						if recovery == "restore" {
							wantInputs++
						}
						if !ok || len(coverage) != wantInputs || !slices.Contains(coverage, "client:later-correction") || !appwire.ConversationOutputEligible(state, fresh) {
							t.Errorf("subsequent response ineligible or lost correction: authoritative=%t coverage=%v", state.Authoritative, coverage)
						}
					}
				})
			}
		}
	}
}

func TestConversationProvenance_FailedIncorporatedInputRemainsRequired(t *testing.T) {
	t.Parallel()
	for _, recovery := range []string{"live", "restore", "fold-restore"} {
		t.Run(recovery, func(t *testing.T) {
			t.Parallel()
			s := newConversationLifecycleSession(t)
			old := interruptedConversationOutput(t, s)
			params := appwire.TurnStartParams{ClientMutationID: "failed-after-incorporation", Input: []appwire.InputItem{{Type: "text", Text: "opaque-incorporated-173"}}}
			if _, err := s.AcceptClientMutationStart(params); err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.client.Register(&conversationRetryAdapter{fakeAdapter: &fakeAdapter{name: "openai"}, complete: func(req llm.Request) (llm.Response, error) {
				calls++
				if !agenttest.RequestContainsUserMarker(req, "opaque-incorporated-173") {
					t.Error("failed provider request never consumed admitted input")
				}
				record := s.clientMutations.Snapshot().Journal[params.ClientMutationID]
				if record.ExecutionState != "incorporated" || slices.Contains(s.ConversationProvenance().RetiredInputs, record.ConversationInputIDs[0]) {
					t.Fatal("pending or retryable incorporated input was retired")
				}
				if calls == 1 {
					return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "opaque-retry", nil, nil)
				}
				return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "opaque-failure", nil, nil)
			}})
			if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); !ran || err == nil || calls != 2 {
				t.Fatalf("failed start ran=%t err=%v calls=%d", ran, err, calls)
			}
			check := func() {
				t.Helper()
				record := s.clientMutations.Snapshot().Journal[params.ClientMutationID]
				if record.ExecutionState != "failed" || record.OperationState != mutationstore.OperationTerminal {
					t.Fatalf("canonical input did not terminalize failed: %+v", record)
				}
				id := record.ConversationInputIDs[0]
				canonical := 0
				for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
					if entry.Turn.OriginalOrdinal == nil && slices.Contains(entry.Turn.ConversationInputIDs, id) {
						canonical++
					}
				}
				state := s.ConversationProvenance()
				if canonical != 1 || !state.Authoritative || slices.Contains(state.RetiredInputs, id) || appwire.ConversationOutputEligible(state, old) {
					t.Fatalf("incorporated failure stopped fencing old reply: canonical=%d state=%+v", canonical, state)
				}
				t.Logf("failed after provider dispatch: canonical input records=%d, retired=false", canonical)
			}
			check()
			if recovery == "fold-restore" {
				if err := s.Compact(context.Background()); err != nil {
					t.Fatal(err)
				}
				requireConversationSummary(t, s)
			}
			if recovery != "live" {
				s = restoreConversationLifecycleSession(t, s)
				check()
			}
			s.client.Register(newFakeAdapter("openai", conversationLifecycleResponse))
			sendOneUserInput(t, s, "opaque-recovery-184")
			if !appwire.ConversationOutputEligible(s.ConversationProvenance(), interruptedConversationOutput(t, s)) {
				t.Fatal("fresh response after canonical failure is ineligible")
			}
		})
	}
}

func TestConversationProvenance_UnsettledAndRejectedAdmission(t *testing.T) {
	t.Parallel()
	s := newConversationLifecycleSession(t)
	old := interruptedConversationOutput(t, s)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "pending-start", Input: []appwire.InputItem{{Type: "text", Text: "opaque-pending-715"}}}); err != nil {
		t.Fatal(err)
	}
	inspected := false
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "inflight-stop"}, func() {
		inspected = true
		refused := appwire.TurnSteerParams{ClientMutationID: "rejected-during-stop", Input: []appwire.InputItem{{Type: "text", Text: "opaque-refused-826"}}}
		if _, err := s.AcceptClientMutationSteer(refused); err == nil {
			t.Fatal("input accepted while interrupt fence was pending")
		}
		before := s.clientMutations.Snapshot()
		if before.Journal["inflight-stop"].OperationState != mutationstore.OperationInFlight || before.Journal[refused.ClientMutationID].OperationState != mutationstore.OperationRejected || before.Journal["pending-start"].ExecutionState != "accepted" {
			t.Fatal("real unsettled/rejected admission states not reached")
		}
		state := s.ConversationProvenance()
		if !state.Authoritative || slices.Contains(state.RetiredInputs, "client:pending-start") || slices.Contains(state.AdmittedInputs, "client:"+refused.ClientMutationID) || len(state.RetiredInputs) != 0 || appwire.ConversationOutputEligible(state, old) {
			t.Fatalf("unsettled input retired or rejected input reclassified: %+v", state)
		}
		if !reflect.DeepEqual(before, s.clientMutations.Snapshot()) {
			t.Fatal("provenance projection mutated the admission journal")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !inspected {
		t.Fatal("inflight interrupt boundary never executed")
	}
	if !slices.Contains(s.ConversationProvenance().RetiredInputs, "client:pending-start") {
		t.Fatal("settled interrupted start was not retired")
	}
}

// This catches publication-time sampling: an input admitted during Alpha's
// provider request must not be credited to Alpha's durable communicate output.
func TestConversationProvenance_RequestFrontierExcludesLaterAdmission(t *testing.T) {
	t.Run("accepted", func(t *testing.T) { runConversationRequestRace(t, false) })
	t.Run("incorporated-before-old-response", func(t *testing.T) { runConversationRequestRace(t, true) })
}

func runConversationRequestRace(t *testing.T, incorporate bool) {
	t.Parallel()
	const alpha = "opaque-input-alpha-719"
	const beta = "opaque-input-beta-831"
	stateDir := t.TempDir()
	var sess *Session
	requests := 0
	sess = newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(stateDir), withSteps(
		func(req llm.Request) llm.Response {
			requests++
			if !agenttest.RequestContainsUserMarker(req, alpha) || agenttest.RequestContainsUserMarker(req, beta) {
				t.Fatal("first provider request did not contain only the original input")
			}
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "beta-mutation", Input: []appwire.InputItem{{Type: "text", Text: beta}},
			}); err != nil {
				t.Fatalf("admit correction during first provider request: %v", err)
			}
			if pending, ok := projectedClientMutation(sess, "beta-mutation"); !ok || pending.ExecutionState != "accepted" {
				t.Fatalf("correction was not actually admitted: %#v, %v", pending, ok)
			}
			if incorporate {
				messages := sess.drainSteering()
				if len(messages) != 1 {
					t.Fatalf("real steering queue=%+v", messages)
				}
				sess.consumeSteeringMessage(messages[0])
				found := false
				for _, entry := range transcripttest.ReadPersistedEntries(t, stateDir, sess.ID()) {
					if entry.Turn.Kind == schema.TurnSteering && entry.Turn.ClientMutationID == "beta-mutation" {
						found = true
					}
				}
				if !found {
					t.Fatal("correction was not durably incorporated before old provider response")
				}
			}
			call := communicateCallArgs("alpha-output", map[string]any{"content": "opaque-output-alpha-719", "next": "send_and_continue"})
			return agenttest.ToolCallResponse(call)
		},
		func(req llm.Request) llm.Response {
			requests++
			if !agenttest.RequestContainsUserMarker(req, beta) {
				t.Fatal("second provider request did not consume the correction")
			}
			if _, ok := projectedClientMutation(sess, "beta-mutation"); ok {
				t.Fatal("correction remained pending after real steering append")
			}
			return agenttest.ToolCallResponse(communicateCall("beta-output", "opaque-output-beta-831"))
		},
	))
	sendOneUserInput(t, sess, alpha)
	if requests != 2 {
		t.Fatalf("provider requests = %d, want 2", requests)
	}
	entries := transcripttest.ReadPersistedEntries(t, stateDir, sess.ID())
	outputs := 0
	frontiers := map[string]map[string]bool{"": {}}
	var alphaID string
	var alphaRequest string
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnUserInput {
			if len(entry.Turn.ConversationInputIDs) != 1 {
				t.Fatal("direct input lacks exactly one stable identity")
			}
			alphaID = entry.Turn.ConversationInputIDs[0]
		}
		if node := entry.Turn.ConversationFrontier; node != nil {
			base, ok := frontiers[node.BaseID]
			if !ok {
				t.Fatal("frontier is not backward-resolvable")
			}
			set := maps.Clone(base)
			for _, id := range node.AddedInputs {
				set[id] = true
			}
			for _, id := range node.RemovedInputs {
				delete(set, id)
			}
			frontiers[node.ID] = set
		}
		if entry.Turn.Kind != schema.TurnCommunicate {
			continue
		}
		outputs++
		raw, err := json.Marshal(entry.Turn)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields["conversation_provenance"]) == 0 {
			t.Errorf("durably committed output %q has no originating request provenance after correction admission", entry.Turn.Communicate.CallID)
		}
		p := entry.Turn.ConversationProvenance
		if p == nil {
			continue
		}
		if p.Version != 1 || p.InstanceID != sess.ID() || p.RunGeneration == 0 || p.RequestID == "" {
			t.Fatalf("incomplete output identity: %+v", p)
		}
		coverage, ok := frontiers[p.FrontierID]
		if !ok || !coverage[alphaID] {
			t.Fatalf("output lost its original input: %+v", coverage)
		}
		if entry.Turn.Communicate.CallID == "alpha-output" {
			alphaRequest = p.RequestID
			if len(coverage) != 1 || coverage["client:beta-mutation"] {
				t.Fatalf("older output credited newer input: %+v", coverage)
			}
		} else if len(coverage) != 2 || !coverage["client:beta-mutation"] || p.RequestID == alphaRequest {
			t.Fatalf("new output does not identify its distinct actual request: %+v, %+v", p, coverage)
		}
	}
	if outputs != 2 {
		t.Fatalf("durable communicate outputs = %d, want 2", outputs)
	}
}

type conversationRetryAdapter struct {
	*fakeAdapter
	complete func(llm.Request) (llm.Response, error)
}

func (a *conversationRetryAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	return a.complete(req)
}

func TestConversationProvenance_RetryUsesActualRequest(t *testing.T) {
	t.Parallel()
	cfg := minimalTestSessionConfig(t)
	cfg.LLMRetryPolicy = &llm.RetryPolicy{MaxRetries: 1}
	cfg.LLMSleep = func(context.Context, time.Duration) error { return nil }
	s := newSession(t, withConfig(cfg), withStateDir(t.TempDir()))
	calls := 0
	s.client.Register(&conversationRetryAdapter{fakeAdapter: &fakeAdapter{name: "openai"}, complete: func(req llm.Request) (llm.Response, error) {
		calls++
		if !agenttest.RequestContainsUserMarker(req, "retry-original") || agenttest.RequestContainsUserMarker(req, "retry-newer") {
			t.Fatal("retry unexpectedly rebuilt its actual request")
		}
		if calls == 1 {
			if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "retry-newer", Input: []appwire.InputItem{{Type: "text", Text: "retry-newer"}}}); err != nil {
				t.Fatal(err)
			}
			messages := s.drainSteering()
			if len(messages) != 1 {
				t.Fatal("correction not admitted before retry")
			}
			s.consumeSteeringMessage(messages[0])
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "retry", nil, nil)
		}
		return agenttest.ToolCallResponse(communicateCall("retried-output", "retried result")), nil
	}})
	sendOneUserInput(t, s, "retry-original")
	if calls != 2 {
		t.Fatalf("actual provider attempts=%d, want 2", calls)
	}
	state := s.ConversationProvenance()
	outputs := 0
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if entry.Turn.Kind != schema.TurnCommunicate {
			continue
		}
		outputs++
		p := entry.Turn.ConversationProvenance
		if p == nil {
			t.Fatal("retry output missing provenance")
		}
		ids, ok := appwire.ResolveConversationFrontier(state, p.FrontierID)
		if !ok || len(ids) != 1 || slices.Contains(ids, "client:retry-newer") {
			t.Fatalf("retry credited newer incorporated input absent from its actual request: %v", ids)
		}
	}
	if outputs != 1 {
		t.Fatalf("durable retried outputs=%d, want 1", outputs)
	}
}

func TestConversationProvenance_IndependentStagingKeepsFirstAttemptCoverage(t *testing.T) {
	t.Parallel()
	const sessionID = "conversation-owner"
	var state conversationState
	state.beginRun()
	const seedID = "seed-frontier"
	seed := schema.Turn{
		Kind: schema.TurnAssistant,
		ConversationProvenance: &schema.ConversationOutputProvenance{
			Version: 1, InstanceID: sessionID, RunGeneration: 1, RequestID: "seed-request", FrontierID: seedID,
		},
		ConversationFrontier: &schema.ConversationFrontier{ID: seedID, AddedInputs: []string{"seed-input"}},
	}
	if replacement := state.noteTurn(seed, sessionID); replacement.retracted != "" {
		t.Fatalf("initial frontier unexpectedly replaced a retracted node: %+v", replacement)
	}
	if got := state.resolveFrontier(seedID); !slices.Equal(got, []string{"seed-input"}) {
		t.Fatalf("seed frontier resolved to %v", got)
	}

	// The first attempt stages its own turns, including a coverage reference
	// resolved from the canonical chain.
	state.stageInputs([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"first-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: seedID},
	}, nil)
	first := state.freezeRequest(sessionID)
	if !slices.Equal(first.inputs, []string{"first-input", "seed-input"}) {
		t.Fatalf("first staged request inputs = %v", first.inputs)
	}

	// A later admission and a fold while the attempt runs advance the
	// canonical frontier without changing what that attempt presented.
	state.noteTurn(schema.Turn{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}}, sessionID)
	beforeFold := state.inputsForTurns([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"first-input"}},
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: seedID},
	}, nil)
	foldNode, foldRef := state.foldTransition(beforeFold, []schema.Turn{{Kind: schema.TurnSummary}})
	if foldNode == nil || foldNode.BaseID != seedID || foldRef != foldNode.ID ||
		!slices.Equal(foldNode.AddedInputs, []string{"first-input", "later-input"}) || len(foldNode.RemovedInputs) != 0 {
		t.Fatalf("fold transition node=%+v ref=%q", foldNode, foldRef)
	}
	state.noteTurn(schema.Turn{Kind: schema.TurnSummary, ConversationCoverageRef: foldRef, ConversationFrontier: foldNode}, sessionID)
	if got := state.resolveFrontier(foldRef); !slices.Equal(got, []string{"first-input", "later-input", "seed-input"}) {
		t.Fatalf("fold frontier resolved to %v", got)
	}

	// The first attempt still resolves to its actual input IDs, not the later
	// input admitted while it ran.
	firstNode, firstOutput := state.outputForRequest(first)
	if firstNode == nil || firstNode.BaseID != foldRef || firstOutput.FrontierID != firstNode.ID ||
		len(firstNode.AddedInputs) != 0 || !slices.Equal(firstNode.RemovedInputs, []string{"later-input"}) {
		t.Fatalf("first attempt transition node=%+v output=%+v", firstNode, firstOutput)
	}
	state.noteTurn(schema.Turn{Kind: schema.TurnAssistant, ConversationProvenance: firstOutput, ConversationFrontier: firstNode}, sessionID)

	// A second request stages independently and cannot rewrite the first
	// attempt's frozen inputs or resolved coverage.
	state.beginRun()
	state.stageInputs([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: firstNode.ID},
	}, nil)
	second := state.freezeRequest(sessionID)
	if !slices.Equal(first.inputs, []string{"first-input", "seed-input"}) {
		t.Fatalf("staging later request changed first attempt inputs: %v", first.inputs)
	}
	if !slices.Equal(second.inputs, []string{"first-input", "later-input", "seed-input"}) {
		t.Fatalf("second staged request inputs = %v", second.inputs)
	}
	if second.provenance.RunGeneration <= first.provenance.RunGeneration || second.provenance.RequestID == first.provenance.RequestID {
		t.Fatalf("distinct requests shared provenance identity: first=%+v second=%+v", first.provenance, second.provenance)
	}
	snapshot := state.snapshotState(sessionID, mutationstore.Snapshot{})
	covered, ok := appwire.ResolveConversationFrontier(snapshot, firstOutput.FrontierID)
	if !ok || !slices.Equal(covered, first.inputs) {
		t.Fatalf("first attempt resolved coverage = %v, ok=%t, want %v", covered, ok, first.inputs)
	}
	if got := state.resolveFrontier(firstNode.ID); !slices.Equal(got, []string{"first-input", "seed-input"}) {
		t.Fatalf("first attempt frontier changed after independent staging: %v", got)
	}
}

func restoreConversationSession(t *testing.T, dir string, meta schema.SessionMeta, client *llm.Client) *Session {
	t.Helper()
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return restored
}

func TestConversationProvenance_RestoreContinuesCanonicalLineage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	response := func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("first-output", "first result"))
	}
	first := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(dir), withSteps(response))
	sendOneUserInput(t, first, "restore-original-713")
	entries := transcripttest.ReadPersistedEntries(t, dir, first.ID())
	var original *schema.ConversationOutputProvenance
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnCommunicate {
			original = entry.Turn.ConversationProvenance
		}
	}
	if original == nil {
		t.Fatal("original durable output has no provenance")
	}
	first.Close()
	meta := loadMetaForTest(t, first)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if !agenttest.RequestContainsUserMarker(req, "restore-original-713") || !agenttest.RequestContainsUserMarker(req, "restore-new-923") {
			t.Fatal("restore request lost input history")
		}
		return agenttest.ToolCallResponse(communicateCall("restored-output", "restored result"))
	}))
	restored := restoreConversationSession(t, dir, meta, client)
	defer restored.Close()
	sendOneUserInput(t, restored, "restore-new-923")
	entries = transcripttest.ReadPersistedEntries(t, dir, first.ID())
	found := false
	for _, entry := range entries {
		if p := entry.Turn.ConversationProvenance; entry.Turn.Kind == schema.TurnAssistant && p != nil && p.RequestID != original.RequestID {
			found = true
			if p.RunGeneration <= original.RunGeneration {
				t.Errorf("restore reused run generation: old=%d new=%d", original.RunGeneration, p.RunGeneration)
			}
			node := entry.Turn.ConversationFrontier
			if node == nil || node.BaseID != original.FrontierID || len(node.AddedInputs) != 1 {
				t.Errorf("restore rewrote cumulative frontier instead of extending canonical lineage: %+v", node)
			}
		}
	}
	if !found {
		t.Fatal("restored provider output was not durably committed")
	}
}

func TestConversationProvenance_InvalidRestoreIsUnknown(t *testing.T) {
	for _, node := range []*schema.ConversationFrontier{
		{ID: "f", BaseID: "missing"},
		{ID: "f", BaseID: "f"},
		{ID: "f", RemovedInputs: []string{"absent"}},
		{ID: "f", AddedInputs: []string{"a", "a"}},
	} {
		s := &Session{id: "owner"}
		s.restoreConversation(slices.All([]transcript.Entry{{Turn: schema.Turn{Kind: schema.TurnAssistant, ConversationFrontier: node, ConversationProvenance: &schema.ConversationOutputProvenance{Version: 1, InstanceID: "owner", RunGeneration: 1, RequestID: "req", FrontierID: "f"}}}}))
		if state := s.ConversationProvenance(); state.Authoritative {
			t.Errorf("corrupt canonical lineage restored as authoritative: %+v", node)
		}
	}
}

func TestConversationProvenance_EffectiveFoldCoverage(t *testing.T) {
	valid := schema.Turn{Kind: schema.TurnSummary, ConversationCoverageRef: "summary", ConversationFrontier: &schema.ConversationFrontier{ID: "summary", AddedInputs: []string{"input"}}}
	t.Run("superseded intermediate marker", func(t *testing.T) {
		s := &Session{id: "owner", history: []schema.Turn{valid}}
		s.restoreConversation(slices.All([]transcript.Entry{{Turn: schema.Turn{Kind: schema.TurnCheckpoint}}, {Turn: valid}}))
		s.stageConversationInputs(s.history)
		if state := s.ConversationProvenance(); !state.Authoritative || len(s.conversation.preparedInputs) != 1 {
			t.Fatalf("superseded checkpoint poisoned valid effective summary: %+v", state)
		}
	})
	for _, ref := range []string{"", "missing"} {
		t.Run("effective ref="+ref, func(t *testing.T) {
			s := &Session{id: "owner", history: []schema.Turn{{Kind: schema.TurnSummary, ConversationCoverageRef: ref}}}
			s.restoreConversation(slices.All([]transcript.Entry{{Turn: valid}}))
			s.stageConversationInputs(s.history)
			if state := s.ConversationProvenance(); state.Authoritative {
				t.Fatalf("effective summary with missing coverage synthesized known-empty: %+v", state)
			}
		})
	}
}

func TestConversationProvenance_RealFoldPreservesCoveredInputs(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "conversation-fold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nOriginal request remains relevant.\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	s.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("before-fold", "before fold"))
	}))
	sendOneUserInput(t, s, "original-fold-input-612")
	s.mu.Lock()
	original := slices.Clone(s.conversation.inputs)
	s.mu.Unlock()
	if len(original) != 1 {
		t.Fatalf("original consumed inputs = %v", original)
	}
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)
	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 2, &rt); err != nil {
		t.Fatal(err)
	}
	entries := transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID())
	marker := false
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnSummary {
			marker = true
		}
	}
	if !marker {
		t.Fatal("real summarizer did not commit a summary")
	}
	s.mu.Lock()
	coverage := slices.Clone(s.conversation.preparedInputs)
	s.mu.Unlock()
	if !slices.Equal(coverage, original) {
		t.Fatalf("actual post-fold request lost original input coverage: got=%v want=%v", coverage, original)
	}
}

func TestConversationProvenance_FoldThenRestorePreservesEligibility(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "conversation-restored-fold", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nFour original requests remain relevant.\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	response := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("fold-result", "result"))
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(response, 4)...))
	for i := range 4 {
		sendOneUserInput(t, s, fmt.Sprintf("actual-fold-input-%d", i))
	}
	original := s.ConversationProvenance().AdmittedInputs
	if len(original) != 4 {
		t.Fatalf("real admissions=%v", original)
	}
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	s.contextMgr.CheckpointThreshold = 2
	s.contextMgr.SummarizeThreshold = 0.5
	s.contextMgr.PreserveRecentTurns = 0
	forcePressureAbove(t, s, 0.92)
	var timings events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 5, &timings); err != nil {
		t.Fatal(err)
	}
	marker := false
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		marker = marker || entry.Turn.Kind == schema.TurnSummary
	}
	if !marker {
		t.Fatal("real admitted history was not summarized")
	}
	s.Close()
	meta := loadMetaForTest(t, s)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", response))
	restored := restoreConversationSession(t, dir, meta, client)
	defer restored.Close()
	sendOneUserInput(t, restored, "post-fold-restore-input")
	state := restored.ConversationProvenance()
	ids, ok := appwire.ResolveConversationFrontier(state, state.ConsumedFrontierID)
	if !ok || len(ids) != 5 {
		t.Fatalf("restored actual request lost summarized coverage: state=%+v ids=%v", state, ids)
	}
	for _, id := range original {
		if !slices.Contains(ids, id) {
			t.Fatalf("restored request lost original admission %s", id)
		}
	}
	var output *appwire.ConversationOutputProvenance
	for index, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn); ok {
			output = item.ConversationProvenance
		}
	}
	if !appwire.ConversationOutputEligible(state, output) {
		t.Fatal("restored committed communicate was not eligible after consuming all inputs")
	}
}
