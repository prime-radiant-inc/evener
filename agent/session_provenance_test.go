package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provenance"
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
		if state := s.ConversationProvenance(); !state.Authoritative || len(s.conversation.PreparedInputs) != 1 {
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
	original := slices.Clone(s.conversation.Inputs)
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
	coverage := slices.Clone(s.conversation.PreparedInputs)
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

func testProvenance(watchID, generation string) *provenance.Causal {
	return provenance.WithWatch(nil, watchID, generation, "wd_"+watchID, "session_parent", "caller")
}

func TestEmitAttachesActiveProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_1", stream: newEventStream(1)}
	s.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))

	s.emit(events.CommunicateData{Message: "ack", EndTurn: false})

	ev := <-s.Events()
	if !provenance.ContainsWatch(ev.Provenance, "watch_A", "wg_1") {
		t.Fatalf("event provenance = %+v, want watch_A/wg_1", ev.Provenance)
	}
}

func TestActiveProvenanceResetsForExternalInput(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))
	s.replaceActiveProvenance(nil)

	if provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatal("external top-level input must replace active provenance with empty")
	}
}

func TestFinishProcessingAtBoundaryClearsActiveProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	s.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))

	s.finishProcessingAtBoundary(context.Background(), SessionIdle)

	if provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatal("processing boundary must clear active provenance")
	}
}

func TestFinishProcessingAtBoundaryCapturesCompletedProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	s.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))
	s.unionActiveProvenance(testProvenance("watch_B", "wg_1"))

	s.finishProcessingAtBoundary(context.Background(), SessionIdle)

	got := s.completedCausalProvenance()
	if !provenance.ContainsWatch(got, "watch_A", "wg_1") || !provenance.ContainsWatch(got, "watch_B", "wg_1") {
		t.Fatalf("completed provenance = %+v, want watch_A and watch_B", got)
	}
}

func TestProcessInputErrorClearsActiveProvenance(t *testing.T) {
	t.Parallel()
	s := newProvenanceErrorSession(t, errors.New("llm failed"))

	_, err := s.processInputWithProvenance(context.Background(), "trigger failure", nil, testProvenance("watch_A", "wg_1"))
	if err == nil {
		t.Fatal("processInputWithProvenance succeeded, want LLM error")
	}
	if provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("active provenance after failed turn = %+v, want cleared", s.activeCausalProvenance())
	}
}

func TestNonRetryableModelErrorClearsActiveProvenanceAtIdleBoundary(t *testing.T) {
	t.Parallel()
	s := newProvenanceErrorSession(t, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil))

	_, err := s.processInputWithProvenance(context.Background(), "trigger auth failure", nil, testProvenance("watch_A", "wg_1"))
	if err == nil {
		t.Fatal("processInputWithProvenance succeeded, want provider error")
	}
	if provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("active provenance after failed turn = %+v, want cleared", s.activeCausalProvenance())
	}
	if !provenance.ContainsWatch(s.completedCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("completed provenance after failed turn = %+v, want watch_A/wg_1", s.completedCausalProvenance())
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("state after non-retryable provider error = %q, want %q", got, SessionIdle)
	}
}

func newProvenanceErrorSession(t *testing.T, modelErr error) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, modelErr
		},
	}))
	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestReplaceActiveProvenanceClearsCompletedProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	s.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))
	s.finishProcessingAtBoundary(context.Background(), SessionIdle)

	s.replaceActiveProvenance(testProvenance("watch_B", "wg_1"))

	if provenance.ContainsWatch(s.completedCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("completed provenance survived new input: %+v", s.completedCausalProvenance())
	}
}

// TestAcceptSteeringCarrierInputClearsCompletedProvenance pins issue #185 item
// 2: the steering carrier is the only accept*Input that did not reset
// provenance at its start. Without the reset the previous turn's completed
// provenance survives into the carrier turn, where subagent.followUpProvenance
// (which unions completedCausalProvenance) can read the stale lineage.
func TestAcceptSteeringCarrierInputClearsCompletedProvenance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	defer sess.Close()

	// A previous turn finished with completed provenance watch_A/wg_1.
	sess.replaceActiveProvenance(testProvenance("watch_A", "wg_1"))
	sess.finishActiveProvenance()
	if !provenance.ContainsWatch(sess.completedCausalProvenance(), "watch_A", "wg_1") {
		t.Fatal("test setup: completed provenance not seeded")
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "carrier-prov-1",
		Input:            clientMutationInput("focus on the tests", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	ctx := tripwireCtx(t)
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "carrier-prov-1", StableTurnID: turnID, SteeringCarrier: true}); err != nil {
		t.Fatalf("acceptSteeringCarrierInput: %v", err)
	}
	if provenance.ContainsWatch(sess.completedCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("completed provenance survived carrier start: %+v", sess.completedCausalProvenance())
	}
}

func TestDrainSteeringForTurnUnionsMessageProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.inbox.ReplaceSteering([]steeringMessage{{Text: "from A", Provenance: testProvenance("watch_A", "wg_1")}, {Text: "from B", Provenance: testProvenance("watch_B", "wg_1")}})

	got := s.drainSteeringForTurn()
	if len(got) != 2 {
		t.Fatalf("drained = %d, want 2", len(got))
	}
	active := s.activeCausalProvenance()
	if !provenance.ContainsWatch(active, "watch_A", "wg_1") || !provenance.ContainsWatch(active, "watch_B", "wg_1") {
		t.Fatalf("active provenance = %+v, want union of A and B", active)
	}
}

func TestPrependSteeringPreservesProvenanceForDeferredImages(t *testing.T) {
	t.Parallel()
	s := &Session{}
	p := testProvenance("watch_A", "wg_1")
	s.prependSteering([]steeringMessage{{Text: "image reminder", Provenance: p}})

	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if !provenance.ContainsWatch(got[0].Provenance, "watch_A", "wg_1") {
		t.Fatalf("deferred provenance = %+v, want watch_A/wg_1", got[0].Provenance)
	}
	if !provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("active provenance = %+v, want watch_A/wg_1", s.activeCausalProvenance())
	}
}

func TestCommunicateInboxDrainUnionsProvenance(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_1", profile: NewOpenAIProfile("gpt-5.2"), stream: newEventStream(4)}
	deps := newToolDeps(s)
	s.inbox.ReplaceSteering([]steeringMessage{{Text: "observer steering", Provenance: testProvenance("watch_A", "wg_1")}})

	drained := deps.drainSteering()
	if len(drained) != 1 || !strings.Contains(drained[0].Text, "observer steering") {
		t.Fatalf("drained = %+v, want observer steering", drained)
	}
	if !provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("communicate inbox drain did not union provenance: %+v", s.activeCausalProvenance())
	}
}

func TestAcceptNotificationInputAdoptsNotificationProvenance(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stream.queue = make(chan events.SessionEvent, 4)
	// The notification turn rebuilds the delivered notification from the durable
	// record (filterDeliverableJobNotifications), so the adopted provenance is the
	// record's notification provenance. Persist a terminal record whose pending
	// event carries watch_A/wg_1 and enqueue the wake token for it.
	appendPendingJobNotificationRecordWithProvenance(t, s.jobManager, s.ID(), "job_A", testProvenance("watch_A", "wg_1"))
	s.enqueueJobNotification(delivery.JobNotification{
		JobID:      "job_A",
		JobType:    string(jobstore.JobShell),
		Status:     string(jobstore.StatusCompleted),
		Provenance: testProvenance("watch_A", "wg_1"),
	})

	if proceed := s.acceptNotificationInput(context.Background(), ""); !proceed {
		t.Fatal("notification input should proceed")
	}
	if !provenance.ContainsWatch(s.activeCausalProvenance(), "watch_A", "wg_1") {
		t.Fatalf("active provenance = %+v, want notification provenance", s.activeCausalProvenance())
	}
	boundary := <-s.Events()
	if boundary.Kind != events.EventTurnStarted {
		t.Fatalf("first event = %s, want TURN_STARTED", boundary.Kind)
	}
	if !provenance.ContainsWatch(boundary.Provenance, "watch_A", "wg_1") {
		t.Fatalf("boundary event provenance = %+v, want watch_A/wg_1", boundary.Provenance)
	}
	ev := <-s.Events()
	if ev.Kind != events.EventSteeringInjected {
		t.Fatalf("second event = %s, want STEERING_INJECTED", ev.Kind)
	}
	if !provenance.ContainsWatch(ev.Provenance, "watch_A", "wg_1") {
		t.Fatalf("steering event provenance = %+v, want watch_A/wg_1", ev.Provenance)
	}
}

func TestAcceptNotificationInputAdoptsCallerWatchSendStateProvenance(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stream.queue = make(chan events.SessionEvent, 8)
	cfg, _, _ := installCallerSendWatchWithCurrentFrame(t, s.jobManager, "frame-v2")
	beforeSeq := cfg.nextUpdateSeq

	if proceed := s.acceptNotificationInput(context.Background(), ""); !proceed {
		t.Fatal("notification input should proceed")
	}
	if !provenance.ContainsWatch(s.activeCausalProvenance(), cfg.watchID, cfg.generation) {
		t.Fatalf("active provenance = %+v, want caller watch-send state provenance", s.activeCausalProvenance())
	}
	boundary := <-s.Events()
	if boundary.Kind != events.EventTurnStarted {
		t.Fatalf("first event = %s, want TURN_STARTED", boundary.Kind)
	}
	if !provenance.ContainsWatch(boundary.Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("boundary event provenance = %+v, want %s/%s", boundary.Provenance, cfg.watchID, cfg.generation)
	}
	ev := <-s.Events()
	if ev.Kind != events.EventSteeringInjected {
		t.Fatalf("second event = %s, want STEERING_INJECTED", ev.Kind)
	}
	if !provenance.ContainsWatch(ev.Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("steering event provenance = %+v, want %s/%s", ev.Provenance, cfg.watchID, cfg.generation)
	}

	// The helper's watch listens for communicate events; the acknowledgement
	// must be one to be the watch's own echo. Under the breaker policy the echo
	// is delivered (not suppressed) and classified self-influenced — it re-fires
	// exactly once.
	s.emit(events.CommunicateData{Message: "watch-send acknowledgement", EndTurn: false})
	if cfg.nextUpdateSeq != beforeSeq+1 {
		t.Fatalf("nextUpdateSeq = %d after acknowledgement, want %d (self-echo delivered + classified self-influenced, re-fires once)", cfg.nextUpdateSeq, beforeSeq+1)
	}
}

func TestAcceptNotificationInputAdoptsRestoredCallerWatchSendProvenance(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stream.queue = make(chan events.SessionEvent, 8)
	p := testProvenance("watch_restore", "wg_restore")
	key := jobstore.WatchSendKey{
		VisibleSessionID:        s.ID(),
		WatchID:                 "watch_restore",
		WatchTarget:             "job_restore",
		ResolvedWatchedIdentity: "job_restore",
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         "wg_restore",
	}
	cfg := &watchConfig{
		watchID:    "watch_restore",
		target:     "job_restore",
		send:       &watch.Send{To: watch.Caller},
		generation: "wg_restore",
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			key: {
				Key:           key,
				DeliveryID:    "delivery_restore",
				UpdateSeq:     1,
				Frame:         "restored frame",
				TriggerReason: "output_match: ready",
				Provenance:    p,
			},
		},
		pendingOrder: []jobstore.WatchSendKey{key},
	}
	s.jobManager.watches.MarkDetached(cfg)

	if proceed := s.acceptNotificationInput(context.Background(), ""); !proceed {
		t.Fatal("notification input should proceed for restored caller watch send")
	}
	if !provenance.ContainsWatch(s.activeCausalProvenance(), "watch_restore", "wg_restore") {
		t.Fatalf("active provenance = %+v, want restored watch-send state provenance", s.activeCausalProvenance())
	}
	boundary := <-s.Events()
	if boundary.Kind != events.EventTurnStarted {
		t.Fatalf("first event = %s, want TURN_STARTED", boundary.Kind)
	}
	if !provenance.ContainsWatch(boundary.Provenance, "watch_restore", "wg_restore") {
		t.Fatalf("boundary event provenance = %+v, want restored watch provenance", boundary.Provenance)
	}
	ev := <-s.Events()
	if ev.Kind != events.EventSteeringInjected {
		t.Fatalf("second event = %s, want STEERING_INJECTED", ev.Kind)
	}
	if !provenance.ContainsWatch(ev.Provenance, "watch_restore", "wg_restore") {
		t.Fatalf("steering event provenance = %+v, want restored watch provenance", ev.Provenance)
	}
}

func TestDrainAsSteerCreatesExternalSteering(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	if err := s.DrainAsSteerWithInput(context.Background(), "human queued text", nil); err != nil {
		t.Fatalf("DrainAsSteerWithInput: %v", err)
	}
	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if got[0].Provenance != nil {
		t.Fatalf("human queue steering provenance = %+v, want nil", got[0].Provenance)
	}
}

// sendEventContext adopts the provenance it is handed instead of copying it
// (#6413/#6619). Every caller that holds a stamp something else can read or
// mutate therefore passes provenance.Clone of it, and five emits under that
// rule hold the copy that keeps a live envelope from sharing storage with a
// descriptor, a jobstore event, or a recorded transcript turn. These tests own
// those five sites one apiece: each asserts the delivered envelope's stamp is a
// different pointer from the record the emit path was handed, and that mutating
// the delivered stamp leaves the record untouched. Deleting the site's Clone
// makes its own test fail and no other.

// storedProvenance is the shared-record stamp the emit paths below are handed:
// the kind of value a descriptor, a jobstore event or a recorded turn keeps
// holding after the emit returns.
func storedProvenance() *provenance.Causal {
	return provenance.WithWatch(nil, "watch_stored", "gen_stored", "delivery_stored", "session_parent", "caller")
}

// requireIndependentStamp fails unless delivered is a different pointer from
// held with the same content, and mutating delivered leaves held unchanged.
// held is the shared record's own stamp; delivered is the one the live envelope
// carries. It mutates delivered, so it must be the last check on that stamp.
func requireIndependentStamp(t *testing.T, delivered, held *provenance.Causal) {
	t.Helper()
	if held == nil || delivered == nil {
		t.Fatalf("stamp fixture lost its provenance: delivered=%#v held=%#v", delivered, held)
	}
	if len(held.WatchKeys) == 0 || len(held.Chain) == 0 {
		t.Fatalf("stamp fixture holds nothing to mutate: %#v", held)
	}
	if delivered == held {
		t.Fatal("the delivered envelope shares its provenance pointer with the record the emit path was handed; " +
			"a consumer that rewrites the envelope would rewrite the record")
	}
	if !reflect.DeepEqual(delivered, held) {
		t.Fatalf("delivered provenance = %#v, want a copy of %#v", delivered, held)
	}
	heldWatchID := held.WatchKeys[0].WatchID
	heldDeliveryID := held.Chain[0].DeliveryID
	delivered.WatchKeys[0].WatchID = heldWatchID + "_mutated"
	delivered.Chain[0].DeliveryID = heldDeliveryID + "_mutated"
	if held.WatchKeys[0].WatchID != heldWatchID || held.Chain[0].DeliveryID != heldDeliveryID {
		t.Fatalf("mutating the delivered stamp rewrote the record's: %#v", held)
	}
}

// takeEventOfKind drains the session's already-buffered stream and returns the
// first event of kind, skipping the activity invalidations an emit may also
// publish. Every emit these tests exercise is synchronous into a buffered
// channel, so nothing here waits.
func takeEventOfKind(t *testing.T, s *Session, kind events.EventKind) events.SessionEvent {
	t.Helper()
	for {
		select {
		case ev := <-s.Events():
			if ev.Kind == kind {
				return ev
			}
		default:
			t.Fatalf("the session's stream carried no %s event", kind)
			return events.SessionEvent{}
		}
	}
}

// takeOnlyEvent returns the single event a stream carries and fails when a
// second one followed it, so a fixture cannot quietly deliver more than the
// shape it claims.
func takeOnlyEvent(t *testing.T, s *Session, want events.EventKind) events.SessionEvent {
	t.Helper()
	ev := takeEventOfKind(t, s, want)
	select {
	case extra := <-s.Events():
		t.Fatalf("the stream carried a second event %q beyond %q", extra.Kind, want)
	default:
	}
	return ev
}

// delegateProvenanceEmitFixture is a two-level delegate tree whose grandchild
// row is owned by the live root runtime and has the middle subagent's live
// runtime as an ancestor: the shape where emitDelegateUpdate hands one
// descriptor provenance to two sessions' streams.
type delegateProvenanceEmitFixture struct {
	middle *Session
	root   *Session
	stored *provenance.Causal
}

func newDelegateProvenanceEmitFixture() delegateProvenanceEmitFixture {
	stored := storedProvenance()
	middle := &Session{id: "session-middle", stream: newEventStream(4)}
	root := &Session{id: "session-root", stream: newEventStream(4)}
	row := delegateSnapshot{
		id:        "dlg_grandchild",
		parentID:  "dlg_parent",
		lifecycle: delegateLifecycleIdle,
		phase:     delegatestore.PhaseClosed,
		resumable: true,
		revision:  3,
		descriptor: delegatestore.Descriptor{
			OwnerSessionID:   "session-root",
			ParentDelegateID: "dlg_parent",
			ChildSessionID:   "session-grandchild",
			Task:             "inspect the emit path's provenance",
			Provenance:       stored,
		},
	}
	controller := &delegateTreeController{
		rootSessionID: "session-root",
		rootRuntime:   root,
		durable: delegatestore.State{
			"dlg_parent": {
				DelegateID: "dlg_parent",
				Descriptor: delegatestore.Descriptor{OwnerSessionID: "session-root", ChildSessionID: "session-middle"},
			},
			"dlg_grandchild": {DelegateID: "dlg_grandchild", Descriptor: row.descriptor},
		},
		live: map[string]*delegateLiveState{"dlg_parent": {runtime: middle}},
	}
	emitter := &Session{id: "session-root", stream: newEventStream(8), delegateController: controller}
	emitter.emitDelegateUpdate(delegateUpdatePlan{rows: []delegateSnapshot{row}})
	return delegateProvenanceEmitFixture{middle: middle, root: root, stored: stored}
}

// A grandchild row has a live ancestor subagent, and that ancestor's runtime is
// not the row's owner: delegate_bootstrap's ancestor loop hands it the
// descriptor's stamp, so it must take its own copy.
func TestDelegateUpdateWithALiveAncestorCopiesTheDescriptorProvenance(t *testing.T) {
	t.Parallel()
	fixture := newDelegateProvenanceEmitFixture()
	ev := takeOnlyEvent(t, fixture.middle, events.EventDelegateUpdated)
	requireIndependentStamp(t, ev.Provenance, fixture.stored)
}

// The row's owner runtime is the other delegate_bootstrap emit: the root thread
// carries the same descriptor stamp, and it must not share storage with the
// descriptor either.
func TestDelegateUpdateWithALiveOwnerCopiesTheDescriptorProvenance(t *testing.T) {
	t.Parallel()
	fixture := newDelegateProvenanceEmitFixture()
	ev := takeOnlyEvent(t, fixture.root, events.EventDelegateUpdated)
	requireIndependentStamp(t, ev.Provenance, fixture.stored)
}

// emitJobStarted announces a job with the jobstore event's provenance. That
// event outlives the announcement, so the envelope must carry its own copy.
func TestEmitJobStartedCopiesTheJobstoreProvenance(t *testing.T) {
	t.Parallel()
	session := &Session{id: "session_job_started_emit", stream: newEventStream(4)}
	jm := &jobManager{emit: session.emitWithJobTreeRevision}
	stored := storedProvenance()
	jm.emitJobStarted(jobstore.Event{
		Kind:       jobstore.EventJobStarted,
		JobID:      "job_emit_started",
		Type:       jobstore.JobShell,
		Provenance: stored,
	}, nil)
	ev := takeEventOfKind(t, session, events.EventJobStarted)
	requireIndependentStamp(t, ev.Provenance, stored)
}

// emitJobFinished is the same contract at the job's other boundary, over the
// finished event's own provenance.
func TestEmitJobFinishedCopiesTheJobstoreProvenance(t *testing.T) {
	t.Parallel()
	session := &Session{id: "session_job_finished_emit", stream: newEventStream(4)}
	jm := &jobManager{emit: session.emitWithJobTreeRevision}
	stored := storedProvenance()
	jm.emitJobFinished(jobstore.Event{
		Kind:       jobstore.EventJobFinished,
		JobID:      "job_emit_finished",
		Type:       jobstore.JobShell,
		Status:     jobstore.StatusCompleted,
		Provenance: stored,
	}, nil)
	ev := takeEventOfKind(t, session, events.EventJobFinished)
	requireIndependentStamp(t, ev.Provenance, stored)
}

// deliverCommunicate records its COMMUNICATE turn with the session's active
// causal provenance and then announces the same message live. The recorded turn
// retains that stamp for the life of the record, so the live envelope must carry
// its own copy: the recorded turn here is the one the transcript hook captured,
// which is the value the durable entry holds.
func TestDeliverCommunicateCopiesTheRecordedTurnProvenance(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.replaceActiveProvenance(storedProvenance())
	var recorded *provenance.Causal
	s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		if rec.Turn.Kind == schema.TurnCommunicate {
			recorded = rec.Turn.Causal
		}
	})
	if err := s.deliverCommunicate(events.CommunicateData{CallID: "comm_provenance", Message: "result", EndTurn: true}); err != nil {
		t.Fatalf("deliverCommunicate: %v", err)
	}
	if recorded == nil {
		t.Fatal("the recorded communicate turn retained no causal provenance")
	}
	ev := takeEventOfKind(t, s, events.EventCommunicate)
	requireIndependentStamp(t, ev.Provenance, recorded)
}

var errInjectedTranscriptWrite = errors.New("injected transcript write failure")
var errInjectedAttentionReadback = errors.New("injected attention readback failure")

func TestDelegateAttention_AppendIsIdempotentByIdentityAndContent(t *testing.T) {
	sess := newDelegateAttentionTestSession(t)
	if appended, err := sess.appendDelegateNotificationDurably("attention-1", "first"); err != nil || !appended {
		t.Fatalf("first append = %t, %v", appended, err)
	}
	if appended, err := sess.appendDelegateNotificationDurably("attention-1", "first"); err != nil || appended {
		t.Fatalf("duplicate append = %t, %v", appended, err)
	}
	fold, err := attentionfold.Read(transcriptPath(sess.stateDir, sess.id), sess.id)
	if err != nil {
		t.Fatalf("read attention fold: %v", err)
	}
	if len(fold.Order) != 1 || fold.Order[0] != "attention-1" || fold.Content["attention-1"].Text() != "first" {
		t.Fatalf("attention fold = %#v", fold)
	}
}

func TestDelegateAttention_ConflictingIdentityIsCorruption(t *testing.T) {
	sess := newDelegateAttentionTestSession(t)
	if _, err := sess.appendDelegateNotificationDurably("attention-1", "first"); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := sess.appendDelegateNotificationDurably("attention-1", "different"); err == nil {
		t.Fatal("conflicting attention content was accepted")
	}
}

func TestDelegateAttention_FsyncReadbackAmbiguityRetainsAndRepairsExactResidentTurn(t *testing.T) {
	sess := newDelegateAttentionTestSession(t)
	reads := 0
	sess.cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
		reads++
		if reads == 2 {
			return attentionfold.Fold{}, errInjectedAttentionReadback
		}
		return attentionfold.Read(path, sessionID)
	}
	if appended, err := sess.appendDelegateNotificationDurably("attention-ambiguous", "durable attention"); appended || !errors.Is(err, errInjectedAttentionReadback) {
		t.Fatalf("ambiguous attention append = appended:%t err:%v", appended, err)
	}
	durable, err := attentionfold.Read(transcriptPath(sess.stateDir, sess.id), sess.id)
	if err != nil {
		t.Fatalf("read durable attention: %v", err)
	}
	want := durable.Turns["attention-ambiguous"]
	if want.AttentionID == "" {
		t.Fatal("fsynced attention turn is absent from durable fold")
	}
	sess.mu.Lock()
	resident := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(resident) != 1 || !reflect.DeepEqual(resident[0], want) {
		t.Fatalf("resident attention after ambiguous readback = %#v, want exact durable turn %#v", resident, want)
	}

	sess.mu.Lock()
	sess.history = nil
	sess.mu.Unlock()
	sess.cfg.testOnly.delegateAttentionReadFold = nil
	if appended, err := sess.appendDelegateNotificationDurably("attention-ambiguous", "durable attention"); err != nil || appended {
		t.Fatalf("retry existing attention = appended:%t err:%v", appended, err)
	}
	sess.mu.Lock()
	resident = append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(resident) != 1 || !reflect.DeepEqual(resident[0], want) {
		t.Fatalf("repaired resident attention = %#v, want exact durable turn %#v", resident, want)
	}
}

func TestDelegateAttention_ClosedWriterNoOpDoesNotPublishResidentTurn(t *testing.T) {
	sess := newDelegateAttentionTestSession(t)
	sess.mu.Lock()
	writer := sess.transcript
	sess.mu.Unlock()
	if err := writer.Close(); err != nil {
		t.Fatalf("close transcript writer: %v", err)
	}
	if appended, err := sess.appendDelegateNotificationDurably("attention-not-written", "must stay invisible"); appended || err == nil {
		t.Fatalf("closed-writer attention append = appended:%t err:%v", appended, err)
	}
	fold, err := attentionfold.Read(transcriptPath(sess.stateDir, sess.id), sess.id)
	if err != nil {
		t.Fatalf("read closed-writer attention fold: %v", err)
	}
	if _, exists := fold.Content["attention-not-written"]; exists {
		t.Fatal("closed writer durably appended attention")
	}
	sess.mu.Lock()
	resident := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	for _, turn := range resident {
		if turn.AttentionID == "attention-not-written" {
			t.Fatalf("closed-writer attention became model-visible: %#v", turn)
		}
	}
}

func newDelegateAttentionTestSession(t *testing.T) *Session {
	t.Helper()
	stateDir := t.TempDir()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	const sessionID = "attention-session"
	writer, err := transcript.NewWriter(transcriptPath(stateDir, sessionID), transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	sess := &Session{id: sessionID, stateDir: stateDir}
	sess.attachTranscript(writer, nil)
	return sess
}

type transcriptWriteFailFS struct {
	afero.Fs
	fail bool
}

func (fs *transcriptWriteFailFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &transcriptWriteFailFile{File: file, fs: fs}, nil
}

type transcriptWriteFailFile struct {
	afero.File
	fs *transcriptWriteFailFS
}

func (file *transcriptWriteFailFile) Write(p []byte) (int, error) {
	if file.fs.fail {
		return 0, errInjectedTranscriptWrite
	}
	return file.File.Write(p)
}

func TestSession_AssistantTranscriptFailureStopsBeforeToolDispatch(t *testing.T) {
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	const transcriptPath = "/session.jsonl"
	writer, err := transcript.NewWriterWithFS(fs, transcriptPath, transcript.Header{SessionID: "persist-failure"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	adapter := &fakeAdapter{name: "openai"}
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			fs.fail = true
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "must_not_run",
				Name:      "my_tool",
				Arguments: json.RawMessage(`{}`),
				Type:      "function",
			})
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.transcript = writer

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range sess.Events() {
		}
	}()
	defer func() {
		sess.Close()
		<-eventsDone
	}()

	var toolRuns int
	sess.registerTool("my_tool", "must not run after persistence failure", map[string]any{
		"type":                 "object",
		"additionalProperties": false,
	}, func(context.Context, any) (any, error) {
		toolRuns++
		return "ran", nil
	})

	output, err := sess.ProcessInput(context.Background(), "trigger persistence failure", nil)
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Fatalf("ProcessInput error = %v, want injected transcript write failure", err)
	}
	if output != "" {
		t.Fatalf("ProcessInput output = %q, want empty", output)
	}
	if toolRuns != 0 {
		t.Fatalf("tool executed %d time(s), want 0", toolRuns)
	}
	if _, ok := findToolCallInHistory(sess.history, "must_not_run"); ok {
		t.Fatal("failed assistant turn entered live history")
	}
	if _, ok := findToolResultInHistory(sess.history, "must_not_run"); ok {
		t.Fatal("tool result entered live history after assistant persistence failure")
	}

	data, readErr := afero.ReadFile(fs, transcriptPath)
	if readErr != nil {
		t.Fatalf("read transcript: %v", readErr)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
	// header, the ENVIRONMENT turn maybeAppendEnvironmentContext injects before
	// every user turn, then the user input itself.
	if len(lines) != 3 {
		t.Fatalf("transcript lines = %d, want header plus environment context plus user input", len(lines))
	}
	envEntry, decodeErr := transcript.DecodeEntry(lines[1])
	if decodeErr != nil {
		t.Fatalf("decode persisted environment context: %v", decodeErr)
	}
	if envEntry.Turn.Kind != schema.TurnEnvironment {
		t.Fatalf("persisted turn kind = %s, want %s", envEntry.Turn.Kind, schema.TurnEnvironment)
	}
	entry, decodeErr := transcript.DecodeEntry(lines[2])
	if decodeErr != nil {
		t.Fatalf("decode persisted user input: %v", decodeErr)
	}
	if entry.Turn.Kind != schema.TurnUserInput {
		t.Fatalf("persisted turn kind = %s, want %s", entry.Turn.Kind, schema.TurnUserInput)
	}
}

// A failed transcript append warns the client exactly once, whichever path
// wrote the turn. The durable and assistant paths also return the failure.
func TestSession_TranscriptAppendFailureEmitsOneWarning(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		returnsErr bool
		run        func(*Session) error
	}{
		{"user input", false, func(s *Session) error {
			s.appendTurn(schema.TurnUserInput, llm.User("append"))
			return nil
		}},
		{"durable steering", true, func(s *Session) error {
			return s.appendSteeringTurnDurablyForOwner("durable", "", "turn_owner")
		}},
		{"assistant response", true, func(s *Session) error {
			return s.appendAssistantTurn(llm.Response{Message: llm.Assistant("assistant")}, ModelAttemptMetadata{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
			writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{})
			if err != nil {
				t.Fatalf("NewWriterWithFS: %v", err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			fs.fail = true
			s := &Session{transcript: writer, stream: newEventStream(8), clock: agenttest.NewFakeClock()}
			s.recorder.Attach()

			err = tc.run(s)
			if tc.returnsErr && !errors.Is(err, errInjectedTranscriptWrite) {
				t.Fatalf("append error = %v, want injected transcript write failure", err)
			}
			warnings := 0
			for done := false; !done; {
				select {
				case ev := <-s.Events():
					if ev.Kind == events.EventWarning {
						warnings++
					}
				default:
					done = true
				}
			}
			if warnings != 1 {
				t.Fatalf("warning events = %d, want 1", warnings)
			}
		})
	}
}

func TestSession_AssistantTurnPersistsNormalizedFinishReason(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return llm.Response{
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "record_call",
						Name:      "record_marker",
						Arguments: json.RawMessage(`{}`),
						Type:      "function",
					},
				}}},
				Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls, Raw: "tool_use"},
			}
		},
		func(llm.Request) llm.Response {
			return llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind:  llm.ContentText,
						Phase: "final_answer",
					}},
				},
				Finish: llm.FinishReason{Reason: llm.FinishReasonStop},
			}
		},
		func(llm.Request) llm.Response {
			return wrapCommunicateResponse(llm.Response{
				Message: llm.Assistant("done"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
			})
		},
		func(llm.Request) llm.Response {
			return wrapCommunicateResponse(llm.Response{
				Message: llm.Assistant("again"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
			})
		},
	)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withStateDir(stateDir))
	drainEvents(sess)
	sess.registerTool("record_marker", "record a marker", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return "ok", nil
	})

	if out, err := sess.ProcessInput(context.Background(), "first", nil); err != nil || out != "done" {
		t.Fatalf("first ProcessInput = %q, %v; want %q, nil", out, err, "done")
	}
	if _, err := os.Stat(schema.SessionAPILogPath(stateDir, sess.ID())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("API log stat = %v, want not-exist with API logging off", err)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var assistantReasons []string
	foundPhased := false
	for _, entry := range data.Entries {
		if entry.Turn.Kind != schema.TurnAssistant {
			continue
		}
		assistantReasons = append(assistantReasons, entry.Turn.ResponseFinishReason)
		for _, part := range entry.Turn.Message.Content {
			if part.Phase == "final_answer" && entry.Turn.ResponseFinishReason == llm.FinishReasonStop {
				foundPhased = true
			}
		}
	}
	if want := []string{llm.FinishReasonToolCalls, llm.FinishReasonStop, llm.FinishReasonStop}; !reflect.DeepEqual(assistantReasons, want) {
		t.Fatalf("persisted assistant finish reasons = %q, want %q", assistantReasons, want)
	}
	if !foundPhased {
		t.Fatal("phased empty assistant turn lost its finish reason in the persisted transcript")
	}

	if out, err := sess.ProcessInput(context.Background(), "second", nil); err != nil || out != "again" {
		t.Fatalf("second ProcessInput = %q, %v; want %q, nil", out, err, "again")
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("model requests = %d, want 4", len(requests))
	}
	assistantMessages := 0
	phaseReplayed := false
	for _, message := range requests[3].Messages {
		if message.Role == llm.RoleAssistant {
			assistantMessages++
			for _, part := range message.Content {
				if part.Phase == "final_answer" {
					phaseReplayed = true
				}
			}
		}
	}
	if assistantMessages != 3 {
		t.Fatalf("second input request carries %d assistant messages, want the 3 visible assistant turns", assistantMessages)
	}
	if !phaseReplayed {
		t.Fatal("phased empty assistant turn missing from replayed request")
	}
}

func TestSession_EmptyResponseExhaustionPersistsFinalFinishReason(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	emptyWithFinish := func(reason string) func(llm.Request) llm.Response {
		return func(llm.Request) llm.Response {
			return llm.Response{
				Message: llm.Message{Role: llm.RoleAssistant},
				Finish:  llm.FinishReason{Reason: reason},
			}
		}
	}
	steps := make([]func(llm.Request) llm.Response, turn.MaxEmptyRetries+1)
	for i := range turn.MaxEmptyRetries {
		steps[i] = emptyWithFinish(llm.FinishReasonStop)
	}
	steps[turn.MaxEmptyRetries] = emptyWithFinish(llm.FinishReasonLength)
	adapter := newFakeAdapter("openai", steps...)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withStateDir(stateDir))
	drainEvents(sess)

	if _, err := sess.ProcessInput(context.Background(), "first", nil); !errors.Is(err, errEmptyResponseExhausted) {
		t.Fatalf("ProcessInput error = %v, want empty-response exhaustion", err)
	}
	if _, err := os.Stat(schema.SessionAPILogPath(stateDir, sess.ID())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("API log stat = %v, want not-exist with API logging off", err)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var failureReasons []string
	for _, entry := range data.Entries {
		switch entry.Turn.Kind {
		case schema.TurnAssistant:
			t.Fatalf("empty no-phase reply entered transcript as an assistant turn: %+v", entry.Turn)
		case schema.TurnFailure:
			failureReasons = append(failureReasons, entry.Turn.ResponseFinishReason)
		}
	}
	if want := []string{llm.FinishReasonLength}; !reflect.DeepEqual(failureReasons, want) {
		t.Fatalf("persisted failure finish reasons = %q, want %q", failureReasons, want)
	}

	adapter.appendSteps(func(llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Assistant("recovered"),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
		})
	})
	if out, err := sess.ProcessInput(context.Background(), "second", nil); err != nil || out != "recovered" {
		t.Fatalf("second ProcessInput = %q, %v; want %q, nil", out, err, "recovered")
	}
	requests := adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("model requests = %d, want 5", len(requests))
	}
	systemMessages := 0
	for _, message := range requests[4].Messages {
		if message.Role == llm.RoleAssistant {
			t.Fatalf("skipped empty reply replayed into a later request: %+v", message)
		}
		if message.Role == llm.RoleSystem {
			systemMessages++
		}
	}
	if systemMessages != 1 {
		t.Fatalf("second input request carries %d system messages, want only the system prompt", systemMessages)
	}
}

func TestDelegateSession_AssistantTurnPersistsNormalizedFinishReason(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		resp := agenttest.CommunicateResponse(true, "delegate report")
		resp.Finish = llm.FinishReason{Reason: llm.FinishReasonStop}
		return resp
	})
	client := llm.NewClient()
	client.Register(adapter)
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.parentSessionID = "parent-session"
	cfg.spawn.depth = 1
	cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	sess := newSession(t, withClient(client), withStateDir(stateDir), withConfig(cfg))
	drainEvents(sess)
	if out, err := sess.ProcessInput(context.Background(), "do the assigned task", nil); err != nil || out != "delegate report" {
		t.Fatalf("delegate ProcessInput = %q, %v; want %q, nil", out, err, "delegate report")
	}
	if _, err := os.Stat(schema.SessionAPILogPath(stateDir, sess.ID())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("API log stat = %v, want not-exist with API logging off", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var assistantReasons []string
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			assistantReasons = append(assistantReasons, entry.Turn.ResponseFinishReason)
		}
	}
	if want := []string{llm.FinishReasonStop}; !reflect.DeepEqual(assistantReasons, want) {
		t.Fatalf("delegate persisted assistant finish reasons = %q, want %q", assistantReasons, want)
	}
}

// pairLogRetentionForms is the fixture's pair count. Each pair's persisted
// form is pairLogRetentionFormBytes of text, so a form-retaining pair log
// holds pairLogRetentionForms × pairLogRetentionFormBytes across the
// fixture; a metadata-only log holds a few dozen bytes per pair instead.
const (
	pairLogRetentionForms     = 32
	pairLogRetentionFormBytes = 4 << 20
	pairLogRetentionCeiling   = 16 << 20 // four forms; the form-retaining log measures near 32
)

// settledHeapAlloc returns the process heap after a full collection, with
// the collector run twice so finalizers and sweep debt cannot inflate the
// reading.
func settledHeapAlloc(t *testing.T) uint64 {
	t.Helper()
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func TestPairLogDoesNotRetainPersistedForms(t *testing.T) {
	// Serial: process-global heap statistics.
	stateDir := t.TempDir()
	sess := newSession(t, withDir(stateDir), withConfig(SessionConfig{
		StateDir:      stateDir,
		AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"),
	}))

	baseline := settledHeapAlloc(t)
	for i := range pairLogRetentionForms {
		func() {
			live := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("live-%02d", i)))
			persisted := schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat(
				fmt.Sprintf("private-evidence-%02d-", i), pairLogRetentionFormBytes/22)))
			sess.recordTurn(live, persisted)
		}()
	}
	// Signed: the settled heap can legitimately land below the baseline when
	// unrelated allocations from earlier tests settle between the readings; a
	// negative delta is less retention, which passes the ceiling. A uint64
	// delta would wrap that to near 2^64 and trip the ceiling spuriously.
	retained := int64(settledHeapAlloc(t)) - int64(baseline)
	t.Logf("retained heap across %d %d-byte pairs: %d bytes (ceiling %d)",
		pairLogRetentionForms, pairLogRetentionFormBytes, retained, pairLogRetentionCeiling)
	if retained >= pairLogRetentionCeiling {
		t.Fatalf("retained heap %d bytes exceeds the %d-byte ceiling: the pair log is retaining persisted forms",
			retained, pairLogRetentionCeiling)
	}
}

// A long session is mostly superseded entries, and a restore holds them all
// until it finishes.
func TestRestoreScanKeepsSupersededEntriesSmall(t *testing.T) {
	// Serial: process-global heap statistics.
	const rounds = 2000
	path := filepath.Join(t.TempDir(), "restore.jsonl")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "restore", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	writer.SyncInterval = time.Hour
	record := func(turn schema.Turn) {
		t.Helper()
		turn.TurnID, turn.Model, turn.ResultToolName = "turn_1", "model", "finish"
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range rounds {
		id := fmt.Sprintf("call_%d", i)
		assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: "shell", Arguments: json.RawMessage(`{"command":"ls"}`)}},
		}})
		assistant.RoundID, assistant.AttemptGroupID = id, id
		assistant.ResponseID, assistant.ResponseIDHash, assistant.ResponseModel, assistant.ResponseProvider = id, id, "model", "provider"
		assistant.ConversationProvenance = &schema.ConversationOutputProvenance{Version: 1, InstanceID: "restore", RequestID: id, FrontierID: "frontier"}
		record(assistant)
		record(schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "shell", IsError: i%2 == 0, Content: strings.Repeat("x", 500)}},
		}}))
	}
	record(schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	before := settledHeapAlloc(t)
	failures := transcript.NewFailureCounter(0)
	resumed, entries, _, err := transcript.OpenWriterForRestore(path, "restore", conversation.ReleaseSupersededEntry("finish", failures))
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if entries.Len() != 2*rounds+1 || failures.Count() != rounds/2 {
		t.Fatalf("restored %d entries and %d failures, want %d and %d", entries.Len(), failures.Count(), 2*rounds+1, rounds/2)
	}
	// Everything the scan keeps counts, its ranges and failure counter included.
	// The difference is signed: garbage from earlier tests can go meanwhile.
	perEntry := (int64(settledHeapAlloc(t)) - int64(before)) / int64(entries.Len())
	runtime.KeepAlive(entries)
	runtime.KeepAlive(failures)
	if perEntry > 700 {
		t.Errorf("a superseded entry keeps %d bytes, want at most 700", perEntry)
	}
}
