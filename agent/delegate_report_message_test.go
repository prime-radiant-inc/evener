package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func assertDelegateReportMessage(t *testing.T, finish delegateFinish, want string, output any) {
	t.Helper()
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil {
		t.Fatal(err)
	}
	if message != want {
		t.Errorf("packet message = %q, want accepted report %q", message, want)
	}
	if output == nil {
		if len(finish.packet.StructuredResult) != 0 {
			t.Errorf("unexpected structured result: %s", finish.packet.StructuredResult)
		}
		return
	}
	var got, expected any
	if err := json.Unmarshal(finish.packet.StructuredResult, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mustMarshalJSON(t, output), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("structured result = %#v, want %#v", got, expected)
	}
}

func TestDelegateReportMessageSurvivesDeliveryRecovery(t *testing.T) {
	const report = "Importer findings\nparser.go:42 rejects missing seconds\nExporter unchecked"
	output := communicateDefaultEnvelope("Parser summary", map[string]any{"line": 42})
	output["artifacts"] = []string{"parser.go"}
	for _, inline := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner after reopen", true: "synchronous"}[inline], func(t *testing.T) {
			c, path := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerIdle(t, c, "dlg_target", "")
			lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", inline)
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "report", communicateArgsFor(nil, report, output))
			reply, _ := sess.communicatedReply()
			finish := buildDelegateFinish(sess, reply, nil)
			plans, err := c.FinishGeneration(lease, finish)
			if err != nil {
				t.Fatal(err)
			}
			if !inline {
				c = reopenDelegateController(t, c, path)
				plans.deliveries = c.ReplayDeliveries()
			}
			pending := c.durable["dlg_target"].PendingDeliveries
			if c.durable["dlg_target"].Generation != 1 || len(pending) != 1 || pending[0].Generation != 1 || pending[0].DeliveryID != "dlg_target/delivery/1" {
				t.Fatalf("generation or delivery changed: %#v", c.durable["dlg_target"])
			}
			if len(plans.deliveries) != 1 || plans.deliveries[0].deliveryID != pending[0].DeliveryID || plans.deliveries[0].delegateID != "dlg_target" {
				t.Fatalf("delivery plans = %#v", plans.deliveries)
			}
			plan := plans.deliveries[0]
			assertDelegateReportMessage(t, delegateFinish{packet: &pending[0].Packet}, report, output)
			ownerPath := transcriptPath(c.stateDir, "root-session")
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
			receiver := coldDelegateDeliveryReceiver{stateDir: c.stateDir, transcriptRef: "local:root-session", now: c.now}
			if _, err := deliverDelegatePacket(plan, receiver); err != nil {
				t.Fatal(err)
			}
			if inline {
				resolution := <-waiter.resolution
				if resolution.packet == nil || resolution.commit == nil || resolution.fallback {
					t.Fatalf("inline resolution = %#v", resolution)
				}
				assertDelegateReportMessage(t, delegateFinish{packet: resolution.packet}, report, output)
				var result sendMessageResult
				completeDelegateSendResult(&result, *resolution.packet)
				if result.Output != report || result.Action != "completed" {
					t.Fatalf("inline result = %#v", result)
				}
				var gotOutput, wantOutput any
				if err := json.Unmarshal(mustMarshalJSON(t, result.StructuredResult), &gotOutput); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(mustMarshalJSON(t, output), &wantOutput); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotOutput, wantOutput) {
					t.Fatalf("inline structured result = %#v, want %#v", gotOutput, wantOutput)
				}
				if _, err := resolution.commit.Complete(true); err != nil {
					t.Fatal(err)
				}
			}
			// An acknowledged plan must not append another report, even after restart.
			if _, err := deliverDelegatePacket(plan, receiver); err != nil {
				t.Fatal(err)
			}
			c = reopenDelegateController(t, c, path)
			if len(c.ReplayDeliveries()) != 0 || c.durable["dlg_target"].Generation != 1 || countDelegateRunFinished(t, c, "dlg_target") != 1 {
				t.Fatal("acknowledged generation replayed or changed")
			}
			owner, entries, err := transcript.OpenWriterForSession(ownerPath, "root-session")
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			wantEntries := 1
			if inline {
				wantEntries = 0
			}
			if len(entries) != wantEntries {
				t.Fatalf("owner transcript entries = %d, want %d", len(entries), wantEntries)
			}
			fold, err := attentionfold.Read(ownerPath, "root-session")
			if err != nil {
				t.Fatal(err)
			}
			if inline {
				if len(fold.Content) != 0 {
					t.Fatalf("inline delivery also notified owner: %#v", fold.Content)
				}
				return
			}
			if len(fold.Content) != 1 {
				t.Fatalf("owner report count = %d", len(fold.Content))
			}
			content := fold.Content[delegateAttentionID("dlg_target/delivery/1")].Text()
			_, body, ok := strings.Cut(content, ">")
			if !ok {
				t.Fatal("notification has no body")
			}
			body, ok = strings.CutSuffix(body, "</delegate-notification>")
			if !ok {
				t.Fatal("notification has no closing tag")
			}
			var delivered delegatestore.TerminalPacket
			if err := json.Unmarshal([]byte(body), &delivered); err != nil {
				t.Fatal(err)
			}
			assertDelegateReportMessage(t, delegateFinish{packet: &delivered}, report, output)
		})
	}
}

func TestDelegateReportMessagePreservesAcceptedCommunicate(t *testing.T) {
	const report = "Importer rejects missing seconds.\nparser.go:42 requires seconds.\nExporter remains unchecked."
	output := map[string]any{"message": "Parser findings", "data": map[string]any{"line": 42}, "artifacts": []string{"parser.go"}}
	for _, method := range []bool{false, true} {
		t.Run(map[bool]string{false: "function", true: "method"}[method], func(t *testing.T) {
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "winner", communicateArgsFor(nil, "  "+report+"  ", output))
			loser := execCommunicateCall(t, sess, "loser", communicateArgsFor(nil, "Losing report", communicateDefaultEnvelope("Losing summary", map[string]any{"lost": true})))
			if loser["accepted"] != false {
				t.Fatalf("loser accepted: %#v", loser)
			}
			reply, accepted := sess.communicatedReply()
			if !accepted {
				t.Fatal("report not accepted")
			}
			var finish delegateFinish
			if method {
				finish = (&subagent{sess: sess}).buildDelegateFinish(reply, nil, nil)
			} else {
				finish = buildDelegateFinish(sess, reply, nil)
			}
			assertDelegateReportMessage(t, finish, report, output)
			if finish.outcome != delegatestore.OutcomeCompleted {
				t.Fatalf("outcome = %s", finish.outcome)
			}
		})
	}
}

func TestDelegateReportMessageShapes(t *testing.T) {
	for _, tc := range []struct {
		name, message, want string
		schema              map[string]any
		output              any
		present, valid      bool
	}{
		{name: "message only", message: "Human only", want: "Human only", output: communicateDefaultEnvelope("", nil)},
		{name: "fallback", want: "Fallback summary", output: communicateDefaultEnvelope("Fallback summary", nil), present: true, valid: true},
		{name: "custom message", message: "Human custom", want: "Human custom", schema: map[string]any{"type": "object"}, output: map[string]any{"message": "Machine custom", "count": 2}, present: true, valid: true},
		{name: "null", message: "Human null", want: "Human null", schema: map[string]any{"type": "null"}, output: json.RawMessage(`null`), present: true, valid: true},
		{name: "invalid", message: "Human invalid", want: "Human invalid", schema: map[string]any{"type": "object", "required": []string{"required_key"}}, output: map[string]any{"message": "Machine invalid"}, present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlerSchema := tc.schema
			if tc.name == "invalid" {
				// Admit the object through the real handler, then exercise the
				// completion boundary's stricter descriptor validation separately.
				handlerSchema = map[string]any{"type": "object"}
			}
			sess := newCompetingCommunicateSession(t, handlerSchema)
			execCommunicateCall(t, sess, "shape", communicateArgsFor(tc.schema, tc.message, tc.output))
			descriptor := delegatestore.Descriptor{}
			if tc.schema != nil {
				descriptor.ResultSchema = mustMarshalJSON(t, tc.schema)
			}
			reply, _ := sess.communicatedReply()
			finish := (&subagent{sess: sess, stableDescriptor: &descriptor}).buildDelegateFinish(reply, nil, nil)
			var expected any
			if tc.present {
				expected = tc.output
			}
			assertDelegateReportMessage(t, finish, tc.want, expected)
			packet := finish.packet
			if !tc.present {
				if packet.StructuredResultValid != nil || packet.StructuredResultSource != "" || packet.StructuredResultReason != "" {
					t.Fatalf("unexpected structured metadata: %#v", packet)
				}
			} else {
				source := delegatestore.StructuredResultSourceDefaultEnvelope
				if tc.schema != nil {
					source = delegatestore.StructuredResultSourceSchema
				}
				if packet.StructuredResultSource != source || packet.StructuredResultValid == nil || *packet.StructuredResultValid != tc.valid {
					t.Fatalf("structured metadata: %#v", packet)
				}
				reason := ""
				if !tc.valid {
					reason = "schema_validation_failed"
				}
				if packet.StructuredResultReason != reason {
					t.Fatalf("reason = %q, want %q", packet.StructuredResultReason, reason)
				}
			}
		})
	}
}

func TestDelegateReportMessageNonReportOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome delegatestore.OutcomeStatus
	}{
		{"error", errors.New("run failure"), delegatestore.OutcomeFailed},
		{"cancel", context.Canceled, delegatestore.OutcomeCancelled},
		{"exhaustion", &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 3}, delegatestore.OutcomeExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "report", communicateArgsFor(nil, "Earlier human report", communicateDefaultEnvelope("Earlier summary", nil)))
			for _, finish := range []delegateFinish{buildDelegateFinish(sess, "Run diagnostic", tc.err), (&subagent{sess: sess}).buildDelegateFinish("Run diagnostic", tc.err, nil)} {
				assertDelegateReportMessage(t, finish, "Run diagnostic", nil)
				if finish.outcome != tc.outcome {
					t.Fatalf("outcome = %s, want %s", finish.outcome, tc.outcome)
				}
			}
		})
	}
	assertDelegateReportMessage(t, buildDelegateFinish(nil, "No session diagnostic", nil), "No session diagnostic", nil)
	inputs := delegateTerminalRunInputs{result: "Existing evidence", communicated: true, structuredResult: "value", structuredResultPresent: true}
	before := inputs
	inputs.captureCommunicateReport(nil)
	if !reflect.DeepEqual(inputs, before) {
		t.Fatal("nil session changed run evidence")
	}
}

func TestDelegateReportMessageReusedRuntime(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	output := communicateDefaultEnvelope("First summary", map[string]any{"generation": 1})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return communicateWithStructured("First human report", output) },
	})
	// Exhaust the input and its one delegate nudge's bare-text retries without
	// reporting, then fail the following generation at the provider boundary.
	for range 2 * (turn.MaxBareTextRetries + 1) {
		fixture.adapter.appendSteps(func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("Unreported generation")}
		})
	}
	providerErr := llm.ErrorFromHTTPStatus("openai", 401, "fixture failure", nil, nil)
	fixture.client.Register(&failingRequestAdapter{fakeAdapter: fixture.adapter, failAt: fixture.adapter.scriptLen(), err: providerErr})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	runtime := sub.sess
	reply, _ := runtime.communicatedReply()
	assertDelegateReportMessage(t, sub.buildDelegateFinish(reply, nil, nil), "First human report", output)
	for index, input := range []string{"Next generation without report", "Next generation with provider error"} {
		sendAndAcknowledge(t, root, fixture.delegateID, input)
		waitForStableSupervisionRun(t, root, fixture.childID)
		current := root.subagents.get(fixture.childID)
		if current.sess != runtime {
			t.Fatal("runtime was not reused")
		}
		if runtime.communicated() {
			t.Fatal("new generation inherited a report")
		}
		current.mu.Lock()
		result, runErr := current.result, current.err
		current.mu.Unlock()
		wantErr := errBareTextWithoutResultTool
		if index == 1 {
			wantErr = providerErr
		}
		if !errors.Is(runErr, wantErr) {
			t.Fatalf("generation %d error = %v, want %v", index+2, runErr, wantErr)
		}
		finish := current.buildDelegateFinish(result, runErr, nil)
		if finish.outcome != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %s, want failed", finish.outcome)
		}
		if string(finish.packet.Message) == `"First human report"` || len(finish.packet.StructuredResult) != 0 {
			t.Fatalf("inherited packet: %#v", finish.packet)
		}
	}
}

// A parent may bind a child to its next run while a turn of the child's last run
// still reports, plans requests or saves its config. Nothing orders the two, so
// under the race detector each pair fails if they share an unguarded field.
func TestDelegateReportBindingMayChangeDuringAChildTurn(t *testing.T) {
	// Not parallel: the detector blames a race on whichever tests are running.
	for name, turn := range map[string]func(*Session){
		"activity report":    func(s *Session) { s.noteParentJobActivity(jobPhaseToolRunning) },
		"intent report":      func(s *Session) { s.noteParentJobIntent("reading files") },
		"human partner test": func(s *Session) { s.isInteractiveRoot(); s.hasHumanPartnerToAsk() },
		"continuation plan":  func(s *Session) { model.SelectContinuationAnchor(s.configSnapshot().SystemPromptAsUser, nil) },
		"config snapshot":    func(s *Session) { _ = s.cfg.toSnapshot() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWedgedDelegateFixture(t, "dlg_rebound")
			bind := func() { bindDelegateActivityToOwner(f.child, f.root.delegateController, f.lease, f.root) }
			bind()
			start := make(chan struct{})
			var both sync.WaitGroup
			both.Go(func() { <-start; turn(f.child) })
			both.Go(func() { <-start; bind() })
			close(start)
			both.Wait()
		})
	}
}

// A report whose binding was read just before the child was bound to its next run
// still names the old run, so it cannot change what the new run shows. Not
// parallel: the fixture shortens the close budget of the whole process.
func TestDelegateReportFromAnEarlierBindingLeavesTheNewRunAlone(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_rebound")
	c := f.root.delegateController
	bindDelegateActivityToOwner(f.child, c, f.lease, f.root)
	f.child.noteParentJobIntent("first run")
	c.mu.Lock()
	if got := c.durable[f.delegateID].LatestIntent; got != "first run" {
		c.mu.Unlock()
		t.Fatalf("intent while the run is current = %q, want the reported one", got)
	}
	next := delegateLease{delegateID: f.delegateID, generation: f.lease.generation + 1}
	aggregate, live := c.durable[f.delegateID], c.live[f.delegateID]
	aggregate.Generation, aggregate.Phase = next.generation, delegatestore.PhaseRunning
	live.binding = readyDelegateBinding(next, f.child)
	c.mu.Unlock()

	f.child.noteParentJobIntent("late from the first run")
	c.mu.Lock()
	got := c.durable[f.delegateID].LatestIntent
	c.mu.Unlock()
	if got != "first run" {
		t.Fatalf("intent after a late report = %q, want it unchanged", got)
	}
	bindDelegateActivityToOwner(f.child, c, next, f.root)
	f.child.noteParentJobIntent("second run")
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.durable[f.delegateID].LatestIntent; got != "second run" {
		t.Fatalf("intent after the new binding = %q, want the new run's report", got)
	}
}

const (
	delegateReportWholeTestMaxChars = 50_000
	delegateReportWithinBudgetChars = 49_400
	delegateReportOverBudgetChars   = 50_400
	reportHeadMarker                = "REPORT_HEAD_MARKER_UNIQUE"
	reportTailMarker                = "REPORT_TAIL_MARKER_UNIQUE"
)

var retainedArtifactRefPattern = regexp.MustCompile(`artifact:[0-9a-f]{32}`)

// reportWithMarkers builds a report of exactly size characters with unique
// head and tail sentinels, so a delivery test can tell a whole report from a
// cut one without reading product copy.
func reportWithMarkers(size int) string {
	fill := size - len(reportHeadMarker) - len(reportTailMarker) - 1
	if fill < 0 {
		panic("report size too small")
	}
	return reportHeadMarker + strings.Repeat("r", fill) + "\n" + reportTailMarker
}

// runLargeDelegateReportDelivery drives the report's real delivery path: a root
// starts a background delegate with the real delegate tool, then sends it a
// second message with a positive wait through the real delegate_send tool. The
// first generation's small report is released only after the send has begun
// waiting, so it is held for the parent's turn and carried ahead of the report.
func runLargeDelegateReportDelivery(t *testing.T, report string) (*Session, string) {
	t.Helper()
	releaseFirstReport := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstReport) }) }
	t.Cleanup(release)

	adapter := newMessagingAdapter("Do the first part.")
	adapter.script("root",
		func(llm.Request) llm.Response { return delegateToolResponse("create", "Do the first part.") },
		func(req llm.Request) llm.Response {
			id := deferredHeadDelegateID.FindString(deferredHeadToolResults(req.Messages))
			return delegateSendResponse("send", id, "Do the second part.", 60_000)
		})
	adapter.script("Do the first part.",
		func(llm.Request) llm.Response {
			<-releaseFirstReport
			return agenttest.ToolCallResponse(communicateCall("child_first", "first generation report"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("child_second", report))
		})

	var sess *Session
	firstReportDeferred := make(chan struct{})
	var deferredOnce sync.Once
	sess = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, deferred bool) {
			if s == sess && deferred {
				deferredOnce.Do(func() { close(firstReportDeferred) })
			}
		}
		cfg.testOnly.delegateSendBeforePositiveWaitAdmission = func() {
			release()
			select {
			case <-firstReportDeferred:
			case <-time.After(10 * time.Second):
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.requestsFor("root")
	if len(requests) == 0 {
		t.Fatal("the parent made no model requests")
	}
	sendResult := lastToolResultText(requests[len(requests)-1].Messages)
	if sendResult == "" {
		t.Fatal("the parent never received the delegate_send reply")
	}
	return sess, sendResult
}

// The report's real delivery path is the delegate_send tool result. A report
// whose complete formatted result fits the documented budget must arrive
// whole: both sentinels present, no retained-artifact capability, and the
// earlier report still ahead of it.
func TestDelegateReportArrivesWholeWithinDeliveryBudget(t *testing.T) {
	t.Parallel()
	report := reportWithMarkers(delegateReportWithinBudgetChars)
	_, sendResult := runLargeDelegateReportDelivery(t, report)
	if delivered := utf8.RuneCountInString(sendResult); delivered > delegateReportWholeTestMaxChars {
		t.Fatalf("fixture delivery is %d characters, over the %d budget; resize the report so this case proves a within-budget delivery", delivered, delegateReportWholeTestMaxChars)
	}
	for _, marker := range []string{reportHeadMarker, reportTailMarker} {
		if !strings.Contains(sendResult, marker) {
			t.Fatalf("delegate_send result lost %s (delivered %d characters)", marker, len(sendResult))
		}
	}
	if ref := retainedArtifactRefPattern.FindString(sendResult); ref != "" {
		t.Fatalf("within-budget report was cut and retained at %s", ref)
	}
	earlierAt := strings.Index(sendResult, "first generation report")
	reportAt := strings.Index(sendResult, report)
	if earlierAt < 0 || reportAt < 0 || earlierAt > reportAt {
		t.Fatalf("delegate_send result did not carry the earlier report ahead of the report (earlier=%d report=%d)", earlierAt, reportAt)
	}
	if !strings.Contains(sendResult, report) {
		t.Fatalf("delegate_send result did not carry the report exactly")
	}
}

// Past the budget, the retained-artifact route must stay recoverable: the
// delivered text is the truncated tail of the complete reply, the artifact
// holds the complete reply, and the lost head and earlier report are findable
// through the real read_transcript search.
func TestDelegateReportPastDeliveryBudgetCarriesRetainedArtifact(t *testing.T) {
	t.Parallel()
	report := reportWithMarkers(delegateReportOverBudgetChars)
	root, sendResult := runLargeDelegateReportDelivery(t, report)
	ref := retainedArtifactRefPattern.FindString(sendResult)
	if ref == "" {
		t.Fatalf("over-budget report carried no retained-artifact capability:\n%.400s", sendResult)
	}
	if strings.Contains(sendResult, reportHeadMarker) {
		t.Fatalf("fixture delivered the report head, so this case did not exercise the cut")
	}
	if !strings.Contains(sendResult, reportTailMarker) {
		t.Fatalf("truncated result lost the report tail; the existing TruncTail shape did not hold")
	}
	complete := retainedArtifactText(t, root, ref)
	if kept := retainedSuffixLength(complete, sendResult); kept != delegateReportWholeTestMaxChars {
		t.Fatalf("truncation kept %d characters, want the documented %d", kept, delegateReportWholeTestMaxChars)
	}
	requireArtifactSearch(t, root, ref, reportHeadMarker)
	requireArtifactSearch(t, root, ref, "first generation report")
}

// retainedArtifactText reads the complete formatted reply the retained-artifact
// capability holds.
func retainedArtifactText(t *testing.T, root *Session, ref string) string {
	t.Helper()
	file, err := root.artifactStore.Open(ref)
	if err != nil {
		t.Fatalf("open retained artifact: %v", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read retained artifact: %v", err)
	}
	return string(data)
}

// retainedSuffixLength returns the longest suffix of complete that appears in
// delivered. With TruncTail that is exactly the delivered character budget.
func retainedSuffixLength(complete, delivered string) int {
	runes := []rune(complete)
	low, high, best := 1, len(runes), 0
	for low <= high {
		mid := (low + high) / 2
		if strings.Contains(delivered, string(runes[len(runes)-mid:])) {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best
}

// requireArtifactSearch proves pattern survives in the retained artifact, so
// the delivered result's lost text is recoverable through the real
// read_transcript route.
func requireArtifactSearch(t *testing.T, root *Session, ref, pattern string) {
	t.Helper()
	var search retainedoutput.SearchEnvelope
	readBoundTranscript(t, root.transcriptSources(), map[string]any{
		"transcript_ref": ref,
		"output_match":   pattern,
	}, &search)
	if len(search.Matches) != 1 || !search.SearchComplete {
		t.Fatalf("artifact search %q = %#v, want one match and a complete search", pattern, search)
	}
}
