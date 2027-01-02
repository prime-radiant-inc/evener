package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func assertStableStopDurableCompletionState(t *testing.T, controller *delegateTreeController, delegateID string, wantStoppedOutcome bool) {
	t.Helper()
	controller.mu.Lock()
	aggregate := controller.durable[delegateID]
	stop := controller.stop
	controller.mu.Unlock()
	completed := stop == nil && aggregate != nil && aggregate.PendingStopSeq == 0 && !aggregate.CurrentRunOpen
	if wantStoppedOutcome {
		completed = completed && aggregate.LatestOutcome != nil && aggregate.LatestOutcome.Status == delegatestore.OutcomeStopped
	}
	if !completed {
		t.Fatalf("durable stable stop completion = stop:%#v aggregate:%#v", stop, aggregate)
	}
	events, err := controller.store.Load()
	if err != nil {
		t.Fatalf("load durable stable stop completion: %v", err)
	}
	for _, event := range events {
		if event.DelegateID == delegateID && event.SubtreeStopCompleted != nil {
			return
		}
	}
	t.Fatal("stable stop returned completed without a durable stop_completed event")
}

func writeStableOnceBlockingStopPlugin(t *testing.T, marker string) string {
	t.Helper()
	pluginDir := makePluginDir(t, "task7-generic-stop")
	hooksDir := filepath.Join(pluginDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	command := "if [ -f " + shellquote.Literal(marker) + " ]; then printf '{}'; else : > " + shellquote.Literal(marker) + "; printf '%s' '{\"decision\":\"block\",\"reason\":\"continue after generic Stop\"}'; fi"
	payload := map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{
		"matcher": "*",
		"hooks":   []any{map[string]any{"type": "command", "command": command}},
	}}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return pluginDir
}

func runDelegateInlinePacket(t *testing.T, finish delegateFinish) sendMessageResult {
	t.Helper()
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)
	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue inline", 60_000)
	}()
	<-entered
	lease := delegateLease{delegateID: fixture.delegateID, generation: 1}
	var plans delegateMutationPlans
	var err error
	if finish.outcome == delegatestore.OutcomeCompleted {
		var continued bool
		continued, plans, err = root.delegateController.prepareSettlementForTest(lease, finish.packet)
		if err != nil || continued {
			t.Fatalf("BeginRunFinalization inline = continued:%t err:%v", continued, err)
		}
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatalf("execute settlement plans: %v", err)
		}
	}
	plans, err = root.delegateController.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("FinishGeneration inline: %v", err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute finish plans: %v", err)
	}
	outcome := <-outcomes
	close(release)
	if outcome.result.Err != nil || outcome.commit == nil {
		t.Fatalf("inline outcome = %#v", outcome)
	}
	abortUnpersistedDelegateOutcome(t, outcome)
	return outcome.result
}

func abortUnpersistedDelegateOutcome(t *testing.T, outcome delegateSendOutcome) {
	t.Helper()
	if outcome.commit == nil {
		t.Fatal("terminal inline delegate outcome has no delivery commit")
	}
	if _, err := outcome.commit.Complete(false); err != nil {
		t.Fatalf("abort unpersisted inline delegate outcome: %v", err)
	}
}

func TestDelegateResourceRuntime_TerminalOutcomeSnapshotDoesNotAliasResumability(t *testing.T) {
	t.Parallel()
	resumable := true
	aggregate := &delegatestore.Aggregate{
		DelegateID: "dlg_target",
		Phase:      delegatestore.PhaseIdle,
		Resumable:  true,
		LatestOutcome: &delegatestore.Outcome{
			Status:    delegatestore.OutcomeExhausted,
			Resumable: &resumable,
		},
	}
	snapshot := captureDelegateSnapshot(aggregate)
	*aggregate.LatestOutcome.Resumable = false
	if snapshot.lastOutcome == nil || snapshot.lastOutcome.Resumable == nil || !*snapshot.lastOutcome.Resumable {
		t.Fatalf("captured outcome changed through aggregate alias: %#v", snapshot.lastOutcome)
	}
}

func TestDelegateResourceRuntime_TerminalPacketUsesProductionActivityBoundary(t *testing.T) {
	endedAt := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	activityAt := endedAt.Add(-45 * time.Second)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, controller, "dlg_target", "")
	controller.live["dlg_target"].activityAt = activityAt
	sess := &Session{
		clock:              agenttest.NewFakeClockAt(endedAt),
		delegateController: controller,
	}
	controller.live["dlg_target"].runtime = sess
	descriptor := delegatestore.Descriptor{Task: "capture production activity"}
	sub := &subagent{
		id:               "child-session",
		sess:             sess,
		startedAt:        endedAt.Add(-time.Minute),
		stableDescriptor: &descriptor,
	}
	metadata := decodeDelegatePacketMetadata(t, *sub.buildDelegateFinish("failed", errors.New("failed"), nil).packet)
	if got := metadata["latest_activity_at"]; got != activityAt.Format(time.RFC3339Nano) {
		t.Fatalf("production latest_activity_at = %#v, want %q", got, activityAt.Format(time.RFC3339Nano))
	}
}

func TestDelegateResourceRuntime_StructuredResultExplicitNullIsPresent(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort:              func(context.Context) error { return nil },
		drainSteering:      func() []steeringMessage { return nil },
		prependSteering:    func([]steeringMessage) {},
		resultToolName:     func() string { return "communicate" },
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := toolpkg.NewRegistry()
	def := toolpkg.DefCommunicateNamed("communicate")
	parameters := toolpkg.CloneSchemaMap(def.Parameters)
	properties := parameters["properties"].(map[string]any)
	properties["output"] = map[string]any{"type": "null"}
	def.Parameters = parameters
	if err := reg.Register(toolpkg.RegisteredTool{
		Definition: def,
		Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return nil, nil },
	}); err != nil {
		t.Fatalf("register custom communicate schema: %v", err)
	}
	_ = registerCommunicateTool(reg, deps)
	if _, err := reg.Get("communicate").Exec(context.Background(), nil, map[string]any{
		"content": "explicit null", "next": "send_and_end_turn", "output": nil,
	}); err != nil {
		t.Fatalf("communicate explicit null: %v", err)
	}
	if !bytes.Equal(captured.(json.RawMessage), json.RawMessage(`null`)) {
		t.Fatalf("captured explicit null = %#v", captured)
	}
	sess := &Session{comm: communicateResult{phase: commBoundarySettled}}
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		session:                 sess,
		result:                  "explicit null",
		communicated:            true,
		structuredResult:        captured,
		structuredResultPresent: true,
		descriptor: delegatestore.Descriptor{
			ResultSchema: json.RawMessage(`{"type":"null"}`),
		},
	})
	packet := finish.packet
	if packet == nil || !bytes.Equal(packet.StructuredResult, json.RawMessage(`null`)) {
		t.Fatalf("structured result = %s, want present explicit null", packetStructuredResult(packet))
	}
	if packet.StructuredResultValid == nil || !*packet.StructuredResultValid || packet.StructuredResultReason != "" {
		t.Fatalf("explicit-null validation = valid:%v reason:%q", packet.StructuredResultValid, packet.StructuredResultReason)
	}
}

func TestDelegateResourceRuntime_ToolRoundExhaustionIsTypedAndResumable(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		runErr: &budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 17, Resumable: true},
	})
	settleDelegateTerminalRun(t, c, delegateLease{delegateID: "dlg_target", generation: 1}, finish)
	aggregate := c.durable["dlg_target"]
	assertDelegateExhaustionJSON(t, aggregate.LatestOutcome, string(exhaustedBudgetToolRounds), 17, true)
	if !aggregate.Resumable || aggregate.Phase != delegatestore.PhaseIdle || aggregate.NotResumableReason != "" {
		t.Fatalf("tool-round exhaustion lifecycle = phase:%s resumable:%t reason:%q", aggregate.Phase, aggregate.Resumable, aggregate.NotResumableReason)
	}
	assertDelegatePacketExhaustionMetadata(t, aggregate.PendingDeliveries[0].Packet, string(exhaustedBudgetToolRounds), 17, true)
}

func TestDelegateResourceRuntime_TurnExhaustionClosesResumabilityAtomically(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		runErr: &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false},
	})
	settleDelegateTerminalRun(t, c, delegateLease{delegateID: "dlg_target", generation: 1}, finish)
	aggregate := c.durable["dlg_target"]
	if aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || aggregate.NotResumableReason != "turn_budget_exhausted" {
		t.Fatalf("turn exhaustion lifecycle = phase:%s resumable:%t reason:%q", aggregate.Phase, aggregate.Resumable, aggregate.NotResumableReason)
	}
	assertDelegateExhaustionJSON(t, aggregate.LatestOutcome, string(exhaustedBudgetTurns), 23, false)
	assertDelegatePacketExhaustionMetadata(t, aggregate.PendingDeliveries[0].Packet, string(exhaustedBudgetTurns), 23, false)
	assertLastDelegateBatchKinds(t, path, delegatestore.EventDelegateTerminalPrepared, delegatestore.EventDelegateRunFinished, delegatestore.EventDelegateResumabilityClosed)
}

func TestDelegateResourceRuntime_TerminalPacketPreservesTaskModelEffortTimingUsageAndWorktree(t *testing.T) {
	t.Parallel()
	startedAt := time.Date(2026, 8, 14, 8, 0, 0, 0, time.UTC)
	endedAt := startedAt.Add(90 * time.Second)
	activityAt := endedAt.Add(-2 * time.Second)
	sess := &Session{comm: communicateResult{phase: commBoundarySettled}}
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		session:      sess,
		result:       "complete",
		communicated: true,
		descriptor: delegatestore.Descriptor{
			Task:              "verify the runtime",
			Description:       "runtime verifier",
			AgentType:         "reviewer",
			RequestedModel:    "fast",
			ResolvedProfileID: "openai",
			ResolvedModel:     "gpt-5.6",
			Config:            schema.ConfigSnapshot{ReasoningEffort: "high"},
		},
		startedAt:        startedAt,
		endedAt:          endedAt,
		latestActivityAt: activityAt,
		usage: schema.CumulativeUsage{
			InputTokens:     101,
			OutputTokens:    29,
			CacheReadTokens: 7,
			TotalTokens:     130,
		},
		worktree: &delegateWorktreeReport{
			Path:    "/repo/.worktrees/dlg_target",
			Branch:  "delegate/dlg_target",
			HeadSHA: "abc123",
			Ahead:   4,
			Dirty:   true,
		},
	})
	finish.packet.Warnings = []string{"worktree validation retained"}
	packet := finish.packet
	if packet == nil {
		t.Fatal("terminal packet is nil")
	}
	if !reflect.DeepEqual(packet.Warnings, []string{"worktree validation retained"}) {
		t.Fatalf("terminal warnings = %#v", packet.Warnings)
	}
	metadata := decodeDelegatePacketMetadata(t, *packet)
	wantScalars := map[string]any{
		"task":                "verify the runtime",
		"description":         "runtime verifier",
		"agent_type":          "reviewer",
		"requested_model":     "fast",
		"resolved_profile_id": "openai",
		"resolved_model":      "gpt-5.6",
		"reasoning_effort":    "high",
		"run_started_at":      startedAt.Format(time.RFC3339Nano),
		"run_ended_at":        endedAt.Format(time.RFC3339Nano),
		"latest_activity_at":  activityAt.Format(time.RFC3339Nano),
	}
	for key, want := range wantScalars {
		if got := metadata[key]; got != want {
			t.Fatalf("metadata[%q] = %#v, want %#v", key, got, want)
		}
	}
	usage, ok := metadata["cumulative_usage"].(map[string]any)
	if !ok || usage["input_tokens"] != float64(101) || usage["output_tokens"] != float64(29) || usage["cache_read_tokens"] != float64(7) || usage["total_tokens"] != float64(130) {
		t.Fatalf("cumulative usage metadata = %#v", metadata["cumulative_usage"])
	}
	worktree, ok := metadata["worktree"].(map[string]any)
	if !ok || worktree["path"] != "/repo/.worktrees/dlg_target" || worktree["branch"] != "delegate/dlg_target" || worktree["head_sha"] != "abc123" || worktree["ahead"] != float64(4) || worktree["dirty"] != true {
		t.Fatalf("worktree metadata = %#v", metadata["worktree"])
	}
}

// TestDelegateResourceRuntime_CancelledRunCapturesScratchPath proves kata tpb0's
// scratch-path evidence requirement: a run that ends via ctx.Canceled (an
// external stop, not a completion) still carries its absolute scratch
// directory into the terminal packet metadata, the same way worktree evidence
// already does regardless of outcome.
func TestDelegateResourceRuntime_CancelledRunCapturesScratchPath(t *testing.T) {
	t.Parallel()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		runErr:      context.Canceled,
		descriptor:  delegatestore.Descriptor{Task: "rebuild the search index"},
		scratchPath: "/abs/scratch/dlg_target",
	})
	if finish.outcome != delegatestore.OutcomeCancelled || finish.reason != "cancelled" {
		t.Fatalf("cancelled run finish = outcome:%q reason:%q, want cancelled/cancelled", finish.outcome, finish.reason)
	}
	if finish.packet == nil {
		t.Fatal("cancelled run terminal packet is nil")
	}
	metadata := decodeDelegatePacketMetadata(t, *finish.packet)
	if got := metadata["scratch_path"]; got != "/abs/scratch/dlg_target" {
		t.Fatalf("cancelled run metadata[scratch_path] = %#v, want the run's scratch dir", got)
	}
}

// stoppedDelegateStartCommit builds the started-commit shape of issue #184: a
// delegate whose durable lastOutcome records an external stop, about to have a
// self-reported "cancelled" terminal packet applied over it.
func stoppedDelegateStartCommit(delegateID string) delegateStartCommit {
	return delegateStartCommit{
		lease: delegateLease{delegateID: delegateID, generation: 2},
		plan: delegateUpdatePlan{rows: []delegateSnapshot{{
			id:         delegateID,
			generation: 1,
			resumable:  true,
			lastOutcome: &delegatestore.Outcome{
				Status: delegatestore.OutcomeStopped,
				Reason: "stopped_by_parent",
			},
		}}},
	}
}

// selfReportedCancelledPacket is the run loop's own terminal packet from an
// external stop: self-reported as "cancelled" (ctx.Canceled), preserved
// verbatim as evidence per PR #128.
func selfReportedCancelledPacket(t *testing.T) delegatestore.TerminalPacket {
	t.Helper()
	rawMetadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeCancelled,
		Reason:  "cancelled",
	})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	rawMessage, err := json.Marshal("partial output gathered before cancellation")
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	return delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketTerminalError,
		Message:  rawMessage,
		Metadata: rawMetadata,
	}
}

// TestDelegateResourceRuntime_StoppedSendSurvivesPacketClobber reproduces
// issue #184 at the delivery-plan site: delegateFailedSendResult
// correctly seeds Status from the durable lastOutcome ("stopped"), but the
// delivery-matching loop then calls populateDelegateSendResult, which
// derives Status from the delegate's self-reported terminal packet
// ("cancelled"). The durable outcome must win for Status the same way it
// already does for Reason.
func TestDelegateResourceRuntime_StoppedSendSurvivesPacketClobber(t *testing.T) {
	t.Parallel()
	const delegateID = "dlg_target"
	started := stoppedDelegateStartCommit(delegateID)
	plans := delegateMutationPlans{
		deliveries: []delegateDeliveryPlan{{
			delegateID: delegateID,
			deliveryID: delegatetree.DeliveryID(delegateID, started.lease.generation),
			packet:     selfReportedCancelledPacket(t),
		}},
	}

	result := delegateFailedSendResult(started, plans, errors.New("construction_failed"))

	if result.Status != jobstore.StatusStopped {
		t.Fatalf("delegate_send status = %q, want %q (durable stop outcome must survive the packet-derived clobber); reason = %q",
			result.Status, jobstore.StatusStopped, result.Reason)
	}
	if result.Reason != "stopped_by_parent" {
		t.Fatalf("delegate_send reason = %q, want %q", result.Reason, "stopped_by_parent")
	}
}

// TestDelegateResourceRuntime_StoppedSendSurvivesInlineResolutionClobber covers
// the second clobber site from issue #184: stableSendFailureOutcomeAfterDispatch
// applies the inline waiter's resolution packet via
// populateDelegateSendResult after the durable outcome already set
// Status/Reason, so the durable "stopped" status must survive that overwrite
// too.
func TestDelegateResourceRuntime_StoppedSendSurvivesInlineResolutionClobber(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	owner := &Session{delegateController: c, delegateRootSessionID: "root-session"}
	started := stoppedDelegateStartCommit("dlg_target")

	packet := selfReportedCancelledPacket(t)
	waiter := &delegateInlineWaiter{resolution: make(chan delegateInlineResolution, 1)}
	waiter.resolution <- delegateInlineResolution{packet: &packet, commit: &delegateToolResultCommit{}}

	outcome := (delegateRuntime{owner: owner}).stableSendFailureOutcomeAfterDispatch(
		context.Background(), started, waiter, 0, delegateMutationPlans{}, errors.New("construction_failed"), nil)

	if outcome.result.Status != jobstore.StatusStopped {
		t.Fatalf("delegate_send status = %q, want %q (durable stop outcome must survive the inline-resolution clobber); reason = %q",
			outcome.result.Status, jobstore.StatusStopped, outcome.result.Reason)
	}
	if outcome.result.Reason != "stopped_by_parent" {
		t.Fatalf("delegate_send reason = %q, want %q", outcome.result.Reason, "stopped_by_parent")
	}
}

func TestDelegateResourceRuntime_StaleGenerationCannotPublishPacket(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	packet := delegateControllerReportedPacket("stale result")
	finish := delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionReported,
		packet:      &packet,
	}
	if plans, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 0}, finish); err != nil || len(plans.deliveries) != 0 || len(plans.updates) != 0 {
		t.Fatalf("stale finish = plans:%#v err:%v", plans, err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Generation != 1 || aggregate.PreparedTerminal != nil || aggregate.LatestOutcome != nil || len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("stale generation published terminal state: %#v", aggregate)
	}
}

func settleDelegateTerminalRun(t *testing.T, c *delegateTreeController, lease delegateLease, finish delegateFinish) {
	t.Helper()
	if _, err := c.FinishGeneration(lease, finish); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
}

func packetStructuredResult(packet *delegatestore.TerminalPacket) string {
	if packet == nil {
		return "<nil packet>"
	}
	return string(packet.StructuredResult)
}

func decodeDelegatePacketMetadata(t *testing.T, packet delegatestore.TerminalPacket) map[string]any {
	t.Helper()
	if len(packet.Metadata) == 0 {
		t.Fatal("terminal packet metadata is absent")
	}
	var metadata map[string]any
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("decode terminal metadata: %v", err)
	}
	return metadata
}

func assertDelegateExhaustionJSON(t *testing.T, outcome *delegatestore.Outcome, budget string, limit int, resumable bool) {
	t.Helper()
	if outcome == nil || outcome.Status != delegatestore.OutcomeExhausted {
		t.Fatalf("latest outcome = %#v, want exhausted", outcome)
	}
	if outcome.Reason != map[bool]string{true: "tool_round_budget_exhausted", false: "turn_budget_exhausted"}[resumable] {
		t.Fatalf("outcome reason = %q", outcome.Reason)
	}
	raw, err := json.Marshal(outcome)
	if err != nil {
		t.Fatal(err)
	}
	var projected map[string]any
	if err := json.Unmarshal(raw, &projected); err != nil {
		t.Fatal(err)
	}
	if projected["exhaustion_budget"] != budget || projected["exhaustion_limit"] != float64(limit) || projected["resumable"] != resumable {
		t.Fatalf("typed exhaustion outcome = %s", raw)
	}
}

func assertDelegatePacketExhaustionMetadata(t *testing.T, packet delegatestore.TerminalPacket, budget string, limit int, resumable bool) {
	t.Helper()
	metadata := decodeDelegatePacketMetadata(t, packet)
	if metadata["exhaustion_budget"] != budget || metadata["exhaustion_limit"] != float64(limit) || metadata["resumable"] != resumable {
		t.Fatalf("typed packet exhaustion metadata = %#v", metadata)
	}
}

func assertLastDelegateBatchKinds(t *testing.T, path string, want ...delegatestore.EventKind) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if len(lines) < 2 {
		t.Fatalf("delegate log lines = %d", len(lines))
	}
	var record struct {
		Events []struct {
			Kind delegatestore.EventKind `json:"kind"`
		} `json:"events"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &record); err != nil {
		t.Fatalf("decode final delegate batch: %v", err)
	}
	got := make([]delegatestore.EventKind, len(record.Events))
	for i := range record.Events {
		got[i] = record.Events[i].Kind
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("final delegate batch kinds = %v, want %v", got, want)
	}
}

func TestDelegateTools_CreateSendStopStatusUseDelegateID(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for _, tc := range []struct {
		name      string
		parameter string
	}{
		{name: "delegate_send", parameter: "to"},
		{name: "job_stop", parameter: "job_id"},
		{name: "job_status", parameter: "job_id"},
	} {
		registered := s.reg.Get(tc.name)
		if registered == nil {
			t.Fatalf("registered %s tool is absent", tc.name)
		}
		properties, ok := registered.Definition.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("registered %s properties = %T", tc.name, registered.Definition.Parameters["properties"])
		}
		if _, ok := properties[tc.parameter]; !ok {
			t.Errorf("registered %s omits stable identifier parameter %q: %#v", tc.name, tc.parameter, properties)
		}
		if tc.parameter == "job_id" {
			if _, legacy := properties["target"]; legacy {
				t.Errorf("registered %s still exposes the old target name", tc.name)
			}
		}
	}
	create := s.reg.Get("delegate")
	properties := create.Definition.Parameters["properties"].(map[string]any)
	if _, exists := properties["max_wait_ms"]; exists {
		t.Fatal("delegate creation exposes max_wait_ms")
	}
	wire, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID: "dlg_stable", ChildSessionID: "ses_child", Type: "delegate", Status: "running", TranscriptRef: "local:ses_child",
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(wire), &result); err != nil {
		t.Fatal(err)
	}
	if result["delegate_id"] != "dlg_stable" {
		t.Fatalf("delegate result identity = %#v", result)
	}
	for _, legacy := range []string{"job_id", "started_job_id", "latest_job_id", "activation_job_id"} {
		if _, exists := result[legacy]; exists {
			t.Fatalf("delegate result retains activation alias %q: %#v", legacy, result)
		}
	}
}

func TestDelegatePublicMetadataUsesProviderWireToolNames(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("google", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	client.Register(adapter)
	profile := withTestSessionNamer(client, newGeminiProfile("gemini-test"))
	workspace := t.TempDir()
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// 1. Check delegate call result
	call := sess.reg.ExecuteCall(context.Background(), sess.currentEnv(), llm.ToolCallData{
		ID:   "call-delegate",
		Name: "delegate",
		Arguments: json.RawMessage(`{
			"prompt": "inspect",
			"agent_type": "explorer"
		}`),
	})
	if call.IsError {
		t.Fatalf("delegate call error: %s", call.Output)
	}
	var createRes delegateCreateResult
	if err := json.Unmarshal(toolResultJSON(call), &createRes); err != nil {
		t.Fatalf("unmarshal create result: %v", err)
	}
	if !slices.Contains(createRes.Tools, "run_shell_command") || !slices.Contains(createRes.Tools, "grep_search") {
		t.Errorf("delegate create Tools = %v, want wire names run_shell_command and grep_search", createRes.Tools)
	}
	if slices.Contains(createRes.Tools, "shell") || slices.Contains(createRes.Tools, "grep") {
		t.Errorf("delegate create Tools = %v, must not contain canonical shell or grep", createRes.Tools)
	}

	// 2. Check job_status result
	statusCall := sess.reg.ExecuteCall(context.Background(), sess.currentEnv(), llm.ToolCallData{
		ID:        "call-status",
		Name:      "job_status",
		Arguments: json.RawMessage(`{"job_id": "` + createRes.DelegateID + `"}`),
	})
	if statusCall.IsError {
		t.Fatalf("job_status call error: %s", statusCall.Output)
	}
	var statusRes delegateStatusResult
	if err := json.Unmarshal(toolResultJSON(statusCall), &statusRes); err != nil {
		t.Fatalf("unmarshal status result: %v", err)
	}
	if !slices.Contains(statusRes.Tools, "run_shell_command") || !slices.Contains(statusRes.Tools, "grep_search") {
		t.Errorf("job_status Tools = %v, want wire names run_shell_command and grep_search", statusRes.Tools)
	}
	if slices.Contains(statusRes.Tools, "shell") || slices.Contains(statusRes.Tools, "grep") {
		t.Errorf("job_status Tools = %v, must not contain canonical shell or grep", statusRes.Tools)
	}

	// 3. Check delegate_send completion result mapping (line 491)
	metaBytes, _ := json.Marshal(delegateTerminalPacketMetadata{
		Tools: []string{"shell", "grep", "read_file"},
	})
	var sendRes sendMessageResult
	populateDelegateSendResult(&sendRes, delegatestore.TerminalPacket{
		Metadata: metaBytes,
	}, sess.toolNameMap())
	if !slices.Contains(sendRes.Tools, "run_shell_command") || !slices.Contains(sendRes.Tools, "grep_search") {
		t.Errorf("populateDelegateSendResult Tools = %v, want wire names run_shell_command and grep_search", sendRes.Tools)
	}
	if slices.Contains(sendRes.Tools, "shell") || slices.Contains(sendRes.Tools, "grep") {
		t.Errorf("populateDelegateSendResult Tools = %v, must not contain canonical shell or grep", sendRes.Tools)
	}

	// 4. Check delegate_send recovery/failure result mapping (line 609)
	failedRes := delegateFailedSendResult(delegateStartCommit{
		descriptor: delegatestore.Descriptor{
			ToolNameCeiling: []string{"shell", "grep", "read_file"},
		},
	}, delegateMutationPlans{}, nil, sess.toolNameMap())
	if !slices.Contains(failedRes.Tools, "run_shell_command") || !slices.Contains(failedRes.Tools, "grep_search") {
		t.Errorf("delegateFailedSendResult Tools = %v, want wire names run_shell_command and grep_search", failedRes.Tools)
	}
	if slices.Contains(failedRes.Tools, "shell") || slices.Contains(failedRes.Tools, "grep") {
		t.Errorf("delegateFailedSendResult Tools = %v, must not contain canonical shell or grep", failedRes.Tools)
	}

	// 5. Check job_list result
	listCall := sess.reg.ExecuteCall(context.Background(), sess.currentEnv(), llm.ToolCallData{
		ID:        "call-list",
		Name:      "job_list",
		Arguments: json.RawMessage(`{}`),
	})
	if listCall.IsError {
		t.Fatalf("job_list call error: %s", listCall.Output)
	}
	var listRes struct {
		Items []jobListEntry `json:"items"`
	}
	if err := json.Unmarshal(toolResultJSON(listCall), &listRes); err != nil {
		t.Fatalf("unmarshal job_list result: %v", err)
	}
	for _, item := range listRes.Items {
		if item.AgentType == "explorer" {
			if !slices.Contains(item.Tools, "run_shell_command") || !slices.Contains(item.Tools, "grep_search") {
				t.Errorf("job_list item Tools = %v, want wire names run_shell_command and grep_search", item.Tools)
			}
			if slices.Contains(item.Tools, "shell") || slices.Contains(item.Tools, "grep") {
				t.Errorf("job_list item Tools = %v, must not contain canonical shell or grep", item.Tools)
			}
		}
	}
}

func TestDelegateTools_StatusReadsMetadataWithoutPacketOrAck(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	id := "dlg_status_metadata"
	seedStableToolDelegate(t, s, id, "", time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(delegatestore.Event{
		Kind:             delegatestore.EventDelegateAttentionChanged,
		DelegateID:       id,
		AttentionChanged: &delegatestore.DelegateAttentionChanged{NeedsAttention: true},
	})
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable delegate attention: %v", err)
	}
	before, err := s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	beforeAggregate := delegateAggregateSnapshot(t, s.delegateController, id)
	if len(beforeAggregate.PendingDeliveries) != 1 {
		t.Fatalf("pending deliveries before status = %d, want 1", len(beforeAggregate.PendingDeliveries))
	}

	value, err := jobStatusTool(s, map[string]any{"job_id": id}, 1<<20)
	if err != nil {
		t.Fatalf("job_status stable delegate: %v", err)
	}
	state := stableToolStateMap(t, value)
	if state["id"] != id || state["type"] != "delegate" || state["status"] != "idle" || state["needs_attention"] != true {
		t.Fatalf("stable status metadata = %#v", state)
	}
	encoded := string(handlerJSON(t, value))
	if strings.Contains(encoded, "packet-only-secret") || strings.Contains(encoded, "structured_result") {
		t.Fatalf("metadata-only status leaked terminal packet: %s", encoded)
	}
	afterAggregate := delegateAggregateSnapshot(t, s.delegateController, id)
	if len(afterAggregate.PendingDeliveries) != 1 || afterAggregate.PendingDeliveries[0].DeliveryID != beforeAggregate.PendingDeliveries[0].DeliveryID {
		t.Fatalf("status acknowledged terminal delivery: before=%#v after=%#v", beforeAggregate.PendingDeliveries, afterAggregate.PendingDeliveries)
	}
	after, err := s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("metadata-only status mutated the delegate journal")
	}
}

func TestDelegateTools_StatusAndListProjectPublicLifecycle(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	settlingID := "dlg_public_settling"
	seedStableToolRunningDelegate(t, s, settlingID, "", time.Unix(10, 0).UTC())
	lease := delegateLease{delegateID: settlingID, generation: 1}
	claim, continueRun, err := s.delegateController.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", claim, continueRun, err)
	}
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"done"`)}
	if _, err := s.delegateController.CompleteSettlement(claim, &packet); err != nil {
		t.Fatalf("CompleteSettlement: %v", err)
	}

	closedID := "dlg_public_closed"
	seedStableToolDelegate(t, s, closedID, "", time.Unix(20, 0).UTC(), time.Unix(21, 0).UTC())
	if _, err := s.delegateController.CloseResumability(rootDelegateActor(s.ID()), closedID, "test closed"); err != nil {
		t.Fatalf("CloseResumability: %v", err)
	}

	for _, tc := range []struct {
		id         string
		wantStatus string
	}{
		{id: settlingID, wantStatus: "running"},
		{id: closedID, wantStatus: "idle"},
	} {
		value, err := jobStatusTool(s, map[string]any{"job_id": tc.id}, 1<<20)
		if err != nil {
			t.Fatalf("job_status(%s): %v", tc.id, err)
		}
		if got := stableToolStateMap(t, value)["status"]; got != tc.wantStatus {
			t.Errorf("job_status(%s) status = %q, want public lifecycle %q", tc.id, got, tc.wantStatus)
		}
	}

	wantDetailed := map[string]struct {
		lifecycle string
		phase     string
	}{
		settlingID: {lifecycle: "running", phase: "settling"},
		closedID:   {lifecycle: "idle", phase: "closed"},
	}
	for _, info := range s.DetailedStatus().Delegates {
		want, ok := wantDetailed[info.DelegateID]
		if !ok {
			continue
		}
		if info.Lifecycle != want.lifecycle || info.Status != want.lifecycle || info.Phase != want.phase {
			t.Errorf("DetailedStatus(%s) lifecycle/status/phase = %q/%q/%q, want %q/%q/%q", info.DelegateID, info.Lifecycle, info.Status, info.Phase, want.lifecycle, want.lifecycle, want.phase)
		}
		event := delegateUpdatedDataFromStatus(info)
		if event.Lifecycle != want.lifecycle || event.Status != want.lifecycle || event.Phase != want.phase {
			t.Errorf("DELEGATE_UPDATED(%s) lifecycle/status/phase = %q/%q/%q, want %q/%q/%q", info.DelegateID, event.Lifecycle, event.Status, event.Phase, want.lifecycle, want.lifecycle, want.phase)
		}
		delete(wantDetailed, info.DelegateID)
	}
	if len(wantDetailed) != 0 {
		t.Fatalf("DetailedStatus omitted stable delegates: %v", wantDetailed)
	}

	listed := stableToolListResult(t, s, map[string]any{"type": []any{"delegate"}})
	want := map[string]string{settlingID: "running", closedID: "idle"}
	for _, item := range listed.Items {
		if wantStatus, ok := want[item.ID]; ok {
			if item.Status != wantStatus {
				t.Errorf("job_list(%s) status = %q, want public lifecycle %q", item.ID, item.Status, wantStatus)
			}
			delete(want, item.ID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("job_list omitted stable delegates: %v", want)
	}

	for _, internalPhase := range []string{"settling", "stopping", "closed"} {
		call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "list-" + internalPhase,
			Name:      "job_list",
			Arguments: json.RawMessage(`{"status":["` + internalPhase + `"]}`),
		})
		if !call.IsError {
			t.Errorf("job_list accepted internal delegate phase %q as a public status", internalPhase)
		}
	}
}

func TestDelegateTools_StatusRejectsActivationAlias(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	started := time.Unix(10, 0).UTC()
	if err := s.jobManager.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, JobID: "job_legacy_activation", Type: jobstore.JobType(jobstore.DelegateResourceType),
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobStatusTool(s, map[string]any{"job_id": "job_legacy_activation"}, 1<<20); err == nil || !strings.Contains(err.Error(), "legacy_delegate_activation") {
		t.Fatalf("job_status legacy activation error = %v, want typed fail-closed rejection", err)
	}
}

func TestDelegateTools_StopIgnoresIncludeChildrenAndRemainsRecursive(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	c := s.delegateController
	seedStableToolRunningDelegate(t, s, "dlg_stop_parent", "", time.Unix(10, 0).UTC())
	seedStableToolRunningDelegate(t, s, "dlg_stop_child", "dlg_stop_parent", time.Unix(11, 0).UTC())
	var parentCancelled atomic.Int32
	var childCancelled atomic.Int32
	c.mu.Lock()
	c.live["dlg_stop_parent"].binding.cancel = func() { parentCancelled.Add(1) }
	c.live["dlg_stop_child"].binding.cancel = func() { childCancelled.Add(1) }
	c.mu.Unlock()

	value, err := jobStopTool(context.Background(), s, map[string]any{
		"job_id":           "dlg_stop_parent",
		"include_children": false,
	}, 1<<20)
	if err != nil {
		t.Fatalf("job_stop stable delegate: %v", err)
	}
	state := stableToolStateMap(t, value)
	if state["id"] != "dlg_stop_parent" || state["type"] != "delegate" {
		t.Fatalf("stable stop result = %#v", state)
	}
	if parentCancelled.Load() != 1 || childCancelled.Load() != 1 {
		t.Fatalf("recursive cancellation = parent:%d child:%d", parentCancelled.Load(), childCancelled.Load())
	}
	c.mu.Lock()
	stop := c.stop
	_, childCovered := stop.members["dlg_stop_child"]
	c.mu.Unlock()
	if !childCovered {
		t.Fatal("include_children=false excluded stable descendant from stop")
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_stop_child", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish stopped child: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_stop_parent", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish stopped parent: %v", err)
	}
	<-stop.done
}

func TestDelegateTools_SendResultOmitsWaitIgnoredReason(t *testing.T) {
	t.Parallel()
	var res sendMessageResult
	reflectfill.Fill(t, reflect.ValueOf(&res).Elem(), "sendMessageResult")
	value, err := marshalDelegateSendResult(res, 0)
	if err != nil {
		t.Fatal(err)
	}
	state := stableToolStateMap(t, value)
	if _, exists := state["wait_ignored_reason"]; exists {
		t.Fatalf("delegate_send state unexpectedly emitted wait_ignored_reason: %#v", state)
	}
}

func TestDelegateTools_LiveSteerRejectsIgnoredWait(t *testing.T) {
	s := newSession(t)
	delegateID := "dlg_live_wait"
	seedStableToolRunningDelegate(t, s, delegateID, "", time.Unix(10, 0).UTC())
	runtime := attachDelegateSteerRuntime(t, s.delegateController, delegateID, afero.NewMemMapFs())
	t.Cleanup(func() {
		s.delegateController.mu.Lock()
		live := s.delegateController.live[delegateID]
		if live != nil && live.runtime == runtime {
			live.runtime = nil
			if live.binding != nil {
				live.binding.Detach(runtime)
			}
		}
		s.delegateController.mu.Unlock()
	})

	_, err := delegateSendTool(context.Background(), s, map[string]any{"to": "dlg_live_wait", "content": "steer now", "max_wait_ms": 1000}, 10_000)
	busy := busyErrorOf(t, err)
	if busy.Reason != delegateBusyConcurrentSend {
		t.Fatalf("live steer with positive max_wait_ms reason = %q, want %q", busy.Reason, delegateBusyConcurrentSend)
	}
}

func busyErrorOf(t *testing.T, err error) delegateBusyError {
	t.Helper()
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("error = %v, want target busy", err)
	}
	busy, ok := errors.AsType[delegateBusyError](err)
	if !ok {
		t.Fatalf("target busy error %v carries no reason", err)
	}
	return busy
}

// Every reachable refusal says why, so the model can choose between waiting
// and changing course.
func TestDelegateSendTargetBusyCarriesReason(t *testing.T) {
	t.Parallel()

	t.Run("finalizing carries a retry-after", func(t *testing.T) {
		t.Parallel()
		held := holdDelegateFinalizing(t)
		defer held.release()
		ceiling := 50 * time.Millisecond
		updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateFinalizationWaitCeiling = &ceiling })
		outcome := (delegateRuntime{owner: held.s}).send(context.Background(), held.delegateID, "ping", 60_000)
		busy := busyErrorOf(t, outcome.result.Err)
		if busy.Reason != delegateBusyFinalizing {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyFinalizing)
		}
		if busy.Guidance() != delegateBusyRetryShortly || busy.RetryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.Guidance(), busy.RetryAfter)
		}
	})

	t.Run("concurrent send", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		actor := rootDelegateActor(c.rootSessionID)
		first, err := c.ReserveStart(actor, "dlg_target")
		if err != nil {
			t.Fatalf("first ReserveStart: %v", err)
		}
		defer func() { _ = c.AbortStart(first) }()
		_, err = c.ReserveStart(actor, "dlg_target")
		if busy := busyErrorOf(t, err); busy.Reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyConcurrentSend)
		}
	})

	t.Run("busy child the controller cannot see", func(t *testing.T) {
		t.Parallel()
		held := holdDelegateReleasedByTheController(t)
		defer held.release()
		held.child.mu.Lock()
		held.child.driving = true
		held.child.mu.Unlock()
		defer func() {
			held.child.mu.Lock()
			held.child.driving = false
			held.child.mu.Unlock()
		}()
		outcome := (delegateRuntime{owner: held.s}).send(context.Background(), held.delegateID, "ping", 0)
		if busy := busyErrorOf(t, outcome.result.Err); busy.Reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyConcurrentSend)
		}
	})

	t.Run("stopping", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.durable["dlg_target"].PendingStopSeq = 1
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		if busy := busyErrorOf(t, err); busy.Reason != delegateBusyStopping {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyStopping)
		}
	})

	t.Run("reclaiming is a delayed retry, not a wait for notification", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.reclaiming["dlg_target"] = 1
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.Reason != delegateBusyReclaiming {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyReclaiming)
		}
		if busy.Guidance() != delegateBusyRetryShortly || busy.RetryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.Guidance(), busy.RetryAfter)
		}
	})

	t.Run("not resumable is permanent", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.durable["dlg_target"].Resumable = false
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.Reason != delegateBusyNotResumable {
			t.Fatalf("reason = %q, want %q", busy.Reason, delegateBusyNotResumable)
		}
		if busy.Guidance() != delegateBusyDoNotRetry || busy.RetryAfter != 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want no retry", busy.Guidance(), busy.RetryAfter)
		}
	})

	t.Run("running delegate is a delayed retry", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerRunning(t, c, "dlg_target", "")
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.Reason != delegateBusyConcurrentSend || busy.Guidance() != delegateBusyRetryShortly || busy.RetryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want concurrent_send delayed retry", busy.Reason, busy.Guidance(), busy.RetryAfter)
		}
	})

	t.Run("lane handoff is a delayed retry", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		if c.laneHandoffs == nil {
			c.laneHandoffs = map[string]struct{}{}
		}
		c.laneHandoffs["dlg_target"] = struct{}{}
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.Reason != delegateBusyLaneHandoff || busy.Guidance() != delegateBusyRetryShortly || busy.RetryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want lane_handoff delayed retry", busy.Reason, busy.Guidance(), busy.RetryAfter)
		}
	})

	t.Run("closing", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.Reason != delegateBusyClosing || busy.Guidance() != delegateBusyDoNotRetry {
			t.Fatalf("reason = %q guidance = %v, want closing with no retry", busy.Reason, busy.Guidance())
		}
	})
}

func TestWithBusyReasonTypesOnlyUntypedBusy(t *testing.T) {
	t.Parallel()
	if busy := busyErrorOf(t, withBusyReason(errDelegateTargetBusy)); busy.Reason != delegateBusyConcurrentSend {
		t.Fatalf("untyped busy reason = %q, want %q", busy.Reason, delegateBusyConcurrentSend)
	}
	stopping := busyBecause(delegateBusyStopping)
	if busy := busyErrorOf(t, withBusyReason(stopping)); busy.Reason != delegateBusyStopping {
		t.Fatalf("typed busy reason = %q, want it kept", busy.Reason)
	}
	other := errors.New("boom")
	if got := withBusyReason(other); !errors.Is(got, other) {
		t.Fatalf("non-busy error = %v, want it unchanged", got)
	}
}

// Only a finalizing delegate is guaranteed to notify the parent when the
// refusal clears; every other reason is a delayed retry.
func TestDelegateBusyGuidanceMatchesWhatHappensNext(t *testing.T) {
	t.Parallel()
	for _, reason := range []delegateBusyReason{delegateBusyStopping, delegateBusyConcurrentSend, delegateBusyReclaiming, delegateBusyLaneHandoff} {
		busy := busyErrorOf(t, busyBecause(reason))
		if busy.Guidance() != delegateBusyRetryShortly || busy.RetryAfter <= 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want a delayed retry", reason, busy.Guidance(), busy.RetryAfter)
		}
	}
	finalizing := busyErrorOf(t, finalizationOutwaited())
	if finalizing.Guidance() != delegateBusyRetryShortly || finalizing.RetryAfter <= 0 {
		t.Fatalf("finalizing guidance = %v retryAfter = %v, want a delayed retry", finalizing.Guidance(), finalizing.RetryAfter)
	}
	for _, reason := range []delegateBusyReason{delegateBusyClosing, delegateBusyNotResumable} {
		busy := busyErrorOf(t, busyBecause(reason))
		if busy.Guidance() != delegateBusyDoNotRetry || busy.RetryAfter != 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want no retry", reason, busy.Guidance(), busy.RetryAfter)
		}
	}
}

// delegate_send reaches only a session's own delegates. Naming the parent with
// to="caller" gets an invalid_request error that points at communicate, and
// nothing reaches the parent. A root session gets the same error.
func TestDelegateSendRejectsTheCallerRoute(t *testing.T) {
	t.Parallel()
	const wantOutput = `invalid_request: delegate_send reaches only your own delegates; to message your parent, call communicate with next="send_and_continue"`

	t.Run("delegate", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerRunning(t, c, "dlg_parent", "")
		seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
		parentFS := afero.NewMemMapFs()
		attachDelegateSteerRuntime(t, c, "dlg_parent", parentFS)
		child := attachDelegateSteerRuntime(t, c, "dlg_child", afero.NewMemMapFs())
		child.id = "child-dlg_child"
		child.stateDir = t.TempDir()
		child.delegateController = c
		child.delegateRootSessionID = "root-session"
		child.owningDelegateID = "dlg_child"
		child.reg = toolpkg.NewRegistry()
		if err := registerDelegateTool(child.reg, child); err != nil {
			t.Fatalf("register stable delegate tool: %v", err)
		}
		ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{delegateID: "dlg_child", generation: 1})
		call := executeCallerSend(ctx, t, child)
		if !call.IsError || call.Output != wantOutput {
			t.Fatalf("caller send = error:%v output:%q, want error %q", call.IsError, call.Output, wantOutput)
		}
		if entries := decodeTranscriptEntries(t, parentFS, "/dlg_parent.jsonl"); len(entries) != 0 {
			t.Fatalf("parent transcript = %#v, want nothing delivered", entries)
		}
		c.mu.Lock()
		steers := len(c.live["dlg_parent"].pendingSteers)
		c.mu.Unlock()
		if steers != 0 {
			t.Fatalf("parent pending steers = %d, want none", steers)
		}
	})

	t.Run("root", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		writer, err := transcript.NewWriterWithFS(afero.NewMemMapFs(), "/root.jsonl", transcript.Header{SessionID: "root-session"})
		if err != nil {
			t.Fatalf("create root transcript: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		root := &Session{
			id:                    "root-session",
			stateDir:              t.TempDir(),
			delegateController:    c,
			delegateRootSessionID: "root-session",
			reg:                   toolpkg.NewRegistry(),
		}
		root.attachTranscript(writer, nil)
		c.rootRuntime = root
		if err := registerDelegateTool(root.reg, root); err != nil {
			t.Fatalf("register root stable delegate tool: %v", err)
		}
		call := executeCallerSend(context.Background(), t, root)
		if !call.IsError || call.Output != wantOutput {
			t.Fatalf("root caller send = error:%v output:%q, want error %q", call.IsError, call.Output, wantOutput)
		}
		if queue := root.SteeringQueueSnapshot(); len(queue) != 0 {
			t.Fatalf("root steering queue = %#v, want nothing queued", queue)
		}
	})
}

func executeCallerSend(ctx context.Context, t *testing.T, s *Session) toolpkg.ExecResult {
	t.Helper()
	args, err := json.Marshal(map[string]any{"to": watch.Caller, "content": "need the schema"})
	if err != nil {
		t.Fatal(err)
	}
	return s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{ID: "caller-send", Name: "delegate_send", Arguments: args})
}

func TestDelegateTools_ListUnifiesShellAndDelegateCandidates(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	seedStableToolDelegate(t, s, "dlg_list", "", time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	seedStableToolShell(t, s.jobManager, "job_shell", time.Unix(30, 0).UTC(), jobstore.StatusRunning)

	result := stableToolListResult(t, s, map[string]any{})
	if got, want := stableToolItemIDs(result.Items), []string{"job_shell", "dlg_list"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unified list IDs = %v, want %v; result=%#v", got, want, result)
	}
	if result.Items[0].Type != "shell" || result.Items[1].Type != "delegate" {
		t.Fatalf("unified list types = %#v", result.Items)
	}
}

func TestDelegateTools_ListPreservesTypeStatusAndVisibilityFilters(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	seedStableToolDelegate(t, s, "dlg_direct_idle", "", time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	seedStableToolRunningDelegate(t, s, "dlg_direct_running", "", time.Unix(30, 0).UTC())
	seedStableToolDelegate(t, s, "dlg_descendant", "dlg_direct_idle", time.Unix(40, 0).UTC(), time.Unix(50, 0).UTC())
	seedStableToolShell(t, s.jobManager, "job_visible", time.Unix(60, 0).UTC(), jobstore.StatusRunning)

	filtered := stableToolListResult(t, s, map[string]any{
		"type":   []any{"delegate"},
		"status": []any{"idle"},
	})
	if got := stableToolItemIDs(filtered.Items); !reflect.DeepEqual(got, []string{"dlg_direct_idle"}) {
		t.Fatalf("direct filtered items = %v", got)
	}
	all := stableToolListResult(t, s, map[string]any{
		"type":                []any{"delegate"},
		"include_descendants": true,
	})
	if got, want := stableToolItemIDs(all.Items), []string{"dlg_descendant", "dlg_direct_running", "dlg_direct_idle"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("descendant-visible items = %v, want %v", got, want)
	}
	if _, err := s.delegateController.FinishGeneration(delegateLease{delegateID: "dlg_direct_running", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish running filter fixture: %v", err)
	}
}

func TestDelegateTools_ListOwnerWinsDedupeAndSortsBeforePaging(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "owner copy wins")
	result := stableToolListResult(t, tree.root, map[string]any{
		"type":                []any{"shell"},
		"include_descendants": true,
		"limit":               1,
	})
	if result.Total != 1 || len(result.Items) != 1 {
		t.Fatalf("deduped page = %#v", result)
	}
	item := result.Items[0]
	if item.ID != rec.JobID || item.OwnerSessionID != tree.child.ID() || item.Depth != 1 {
		t.Fatalf("owner-authoritative item = %#v, want child-owned depth-1 %s", item, rec.JobID)
	}
}

func TestDelegateTools_ListPreservesOffsetLimitCountTotal(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	seedStableToolDelegate(t, s, "dlg_page_1", "", time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	seedStableToolDelegate(t, s, "dlg_page_2", "", time.Unix(30, 0).UTC(), time.Unix(40, 0).UTC())
	seedStableToolShell(t, s.jobManager, "job_page_1", time.Unix(50, 0).UTC(), jobstore.StatusRunning)
	seedStableToolShell(t, s.jobManager, "job_page_2", time.Unix(60, 0).UTC(), jobstore.StatusRunning)

	result := stableToolListResult(t, s, map[string]any{"offset": 1, "limit": 2})
	if result.Offset != 1 || result.Count != 2 || result.Total != 4 {
		t.Fatalf("paging metadata = offset:%d count:%d total:%d", result.Offset, result.Count, result.Total)
	}
	if got, want := stableToolItemIDs(result.Items), []string{"job_page_1", "dlg_page_2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("paged IDs = %v, want %v", got, want)
	}
}

func TestDelegateTools_ListPreservesTurnSlotsAllowanceAndWatchDiagnostics(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		StateDir:                   t.TempDir(),
		MaxConcurrentDelegateTurns: 7,
	}))
	s.driveCounter = supervision.NewTreeCounter(3)
	t.Cleanup(func() {
		s.delegateController.mu.Lock()
		s.delegateController.releaseCapacityLocked(delegateTurnCapacity)
		s.delegateController.mu.Unlock()
	})
	s.delegateController.mu.Lock()
	reserved := s.delegateController.reserveCapacityLocked(delegateTurnCapacity)
	s.delegateController.mu.Unlock()
	if !reserved {
		t.Fatal("reserve diagnostic slots")
	}
	slot, ok := s.reserveDriveSlot()
	if !ok {
		t.Fatal("reserve diagnostic slots")
	}
	t.Cleanup(slot.Release)
	s.mu.Lock()
	s.delegationAllowance = 4
	s.mu.Unlock()
	if _, err := jobWatchTool(s, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"assistant.tool"},
	}, 1<<20); err != nil {
		t.Fatalf("install watch: %v", err)
	}

	result := stableToolListResult(t, s, map[string]any{})
	if result.TurnSlots == nil || result.TurnSlots.Jobs != 1 || result.TurnSlots.Drives != 1 || result.TurnSlots.Cap != 7 {
		t.Fatalf("turn slots = %#v", result.TurnSlots)
	}
	if result.DelegationAllowance != 4 || len(result.Watches) != 1 {
		t.Fatalf("allowance/watch diagnostics = allowance:%d watches:%#v", result.DelegationAllowance, result.Watches)
	}
}

type stableToolListWire struct {
	Items []struct {
		ID             string `json:"id"`
		Type           string `json:"type"`
		Status         string `json:"status"`
		OwnerSessionID string `json:"owner_session_id"`
		Depth          int    `json:"depth"`
	} `json:"items"`
	Count               int                `json:"count"`
	Offset              int                `json:"offset"`
	Total               int                `json:"total"`
	TurnSlots           *turnSlotOccupancy `json:"turn_slots"`
	DelegationAllowance int                `json:"delegation_allowance"`
	Watches             []watch.Summary    `json:"watches"`
}

func stableToolListResult(t *testing.T, s *Session, args map[string]any) stableToolListWire {
	t.Helper()
	value, err := jobListTool(s, args, 1<<20)
	if err != nil {
		t.Fatalf("job_list: %v", err)
	}
	var result stableToolListWire
	if err := json.Unmarshal(handlerJSON(t, value), &result); err != nil {
		t.Fatalf("decode job_list state: %v", err)
	}
	return result
}

func stableToolItemIDs(items []struct {
	ID             string `json:"id"`
	Type           string `json:"type"`
	Status         string `json:"status"`
	OwnerSessionID string `json:"owner_session_id"`
	Depth          int    `json:"depth"`
}) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func stableToolStateMap(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(toolpkg.StateResult)
	if !ok {
		t.Fatalf("tool result = %T, want tool.StateResult", value)
	}
	raw, err := json.Marshal(result.State)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func seedStableToolDelegate(t *testing.T, s *Session, id, parentID string, startedAt, endedAt time.Time) {
	t.Helper()
	descriptor := stableToolDescriptor(s, id, parentID)
	packet := delegatestore.TerminalPacket{
		Kind:             delegatestore.PacketReported,
		Message:          json.RawMessage(`"packet-only-secret"`),
		StructuredResult: json.RawMessage(`null`),
	}
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, startedAt),
		delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 1}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", endedAt, delegatetree.DeliveryID(id, 1), &packet),
	)
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable delegate %s: %v", id, err)
	}
}

func seedStableToolRunningDelegate(t *testing.T, s *Session, id, parentID string, startedAt time.Time) {
	t.Helper()
	descriptor := stableToolDescriptor(s, id, parentID)
	c := s.delegateController
	c.mu.Lock()
	_, err := c.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, startedAt),
	)
	if err == nil {
		c.live[id] = &delegateLiveState{binding: readyDelegateBinding(delegateLease{delegateID: id, generation: 1}, nil)}
	}
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed running stable delegate %s: %v", id, err)
	}
	t.Cleanup(func() {
		c.mu.Lock()
		aggregate := c.durable[id]
		open := aggregate != nil && aggregate.CurrentRunOpen
		c.mu.Unlock()
		if open {
			_, _ = c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{})
		}
	})
}

func stableToolDescriptor(s *Session, id, parentID string) delegatestore.Descriptor {
	ownerSessionID := s.ID()
	if parentID != "" {
		ownerSessionID = "child-" + parentID
	}
	return delegatestore.Descriptor{
		ChildSessionID: "child-" + id, TranscriptRef: "local:child-" + id,
		ParentDelegateID: parentID, OwnerSessionID: ownerSessionID, VisibleSessionID: s.ID(),
		Task: "task " + id, Description: "description " + id, AgentType: "general",
		ResolvedModel: "gpt-5.2", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
}

func seedStableToolShell(t *testing.T, jm *jobManager, id string, startedAt time.Time, status jobstore.Status) {
	t.Helper()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: startedAt, JobID: id, Type: jobstore.JobShell,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, Command: "echo stable", Description: "stable shell", StartedAt: &startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if status != jobstore.StatusRunning {
		endedAt := startedAt.Add(time.Second)
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobFinished, TS: endedAt, JobID: id, Status: status, EndedAt: &endedAt,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A delegate_send reply carrying an earlier result its caller was holding
// keeps the newest result in its own fields and adds the earlier one, in the
// same shape, under earlier_results; its text shows the earlier one first
// (#3906).
func TestDelegateTools_SendReplyCarriesEarlierResults(t *testing.T) {
	t.Parallel()
	valid := false
	value, err := marshalDelegateSendResult(sendMessageResult{
		DelegateID: "dlg_held", Type: "delegate", Status: jobstore.StatusCompleted, Action: "completed",
		TranscriptRef: "local:child", Output: "SECOND",
		Earlier: []delegatestore.TerminalPacket{{
			Kind:                   delegatestore.PacketReported,
			Message:                json.RawMessage(`"FIRST"`),
			StructuredResult:       json.RawMessage(`{"ok":false}`),
			StructuredResultValid:  &valid,
			StructuredResultReason: "schema mismatch",
			Warnings:               []string{"w1"},
		}},
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	state := stableToolStateMap(t, value)
	earlier, ok := state["earlier_results"].([]any)
	if !ok || len(earlier) != 1 || state["output"] != "SECOND" {
		t.Fatalf("delegate_send state = %#v, want SECOND in its own fields and one earlier result", state)
	}
	first, _ := earlier[0].(map[string]any)
	if first["output"] != "FIRST" || first["delegate_id"] != "dlg_held" || first["transcript_ref"] != "local:child" ||
		first["structured_result_valid"] != false || first["structured_result_reason"] != "schema mismatch" ||
		!reflect.DeepEqual(first["structured_result"], map[string]any{"ok": false}) || !reflect.DeepEqual(first["warnings"], []any{"w1"}) {
		t.Fatalf("earlier result = %#v, want FIRST with its ref, structured result and warnings", earlier[0])
	}
	text := value.(toolpkg.StateResult).Output
	if !strings.HasPrefix(text, "earlier result 1 of 1, not delivered before:\nFIRST\n") || !strings.Contains(text, "\nlatest result:\nSECOND\n") {
		t.Fatalf("delegate_send text = %q, want the numbered earlier result, then the latest", text)
	}
}

// An update a delegate_send reply carries ahead of the newest result reads
// as an update: its message is the output and nothing claims it finished.
func TestDelegateSendEarlierUpdateRendersAsAnUpdate(t *testing.T) {
	t.Parallel()
	out := delegateSendResultFrom(sendMessageResult{
		DelegateID: "dlg_1",
		Type:       jobstore.DelegateResourceType,
		Earlier:    []delegatestore.TerminalPacket{{Kind: delegatestore.PacketUpdate, Message: json.RawMessage(`"which table?"`)}},
	})
	if len(out.EarlierResults) != 1 {
		t.Fatalf("earlier results = %#v, want one", out.EarlierResults)
	}
	earlier := out.EarlierResults[0]
	if earlier.Action != "update" || earlier.Output == nil || *earlier.Output != "which table?" || earlier.Status != "" || earlier.DelegateID != "dlg_1" {
		t.Fatalf("earlier update = %#v, want action update, the message as output and no status", earlier)
	}
}

// Several earlier results in a reply are numbered oldest first, ahead of the
// labelled latest result.
func TestDelegateTools_SendReplyNumbersSeveralEarlierResults(t *testing.T) {
	t.Parallel()
	packet := func(message string) delegatestore.TerminalPacket {
		return delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"` + message + `"`)}
	}
	value, err := marshalDelegateSendResult(sendMessageResult{
		DelegateID: "dlg_held", Type: "delegate", Status: jobstore.StatusCompleted, Action: "completed",
		Output: "THIRD", Earlier: []delegatestore.TerminalPacket{packet("FIRST"), packet("SECOND")},
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	assertOrdered(t, "delegate_send text", value.(toolpkg.StateResult).Output,
		"earlier result 1 of 2", "FIRST", "earlier result 2 of 2", "SECOND", "latest result:", "THIRD")
}

func TestDelegateReadOnly_HistoricalSendRendersWithoutLiveAlias(t *testing.T) {
	line := renderedToolCardLine(t, "job_send_message", `{"target":"job_historical_activation","message":"what happened?"}`)
	if !strings.Contains(line, "job_historical_activation `what happened?`") {
		t.Fatalf("historical send card = %q", line)
	}
}

func TestDelegateReadOnly_ActivityPreservesTimingUsageQuietWorktreeAndDiagnostics(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	descriptor := stableReadonlyDescriptor(s, "dlg_rich")
	descriptor.Task = "inspect retained evidence"
	descriptor.Description = "keep all terminal fields"
	descriptor.AgentType = "explorer"
	descriptor.RequestedModel = "frontier"
	descriptor.ResolvedProfileID = "openai"
	descriptor.ResolvedModel = "gpt-5.2"
	descriptor.Config.ReasoningEffort = "high"
	descriptor.DelegationAllowance = 3
	descriptor.ParentWatchGranted = true
	descriptor.ResultSchema = json.RawMessage(`{"type":"string"}`)
	startedAt := time.Unix(10, 0).UTC()
	latestAt := time.Unix(14, 0).UTC()
	endedAt := time.Unix(18, 0).UTC()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result:                  "complete",
		communicated:            true,
		structuredResult:        nil,
		structuredResultPresent: true,
		descriptor:              descriptor,
		startedAt:               startedAt,
		latestActivityAt:        latestAt,
		endedAt:                 endedAt,
		usage: schema.CumulativeUsage{
			InputTokens: 7, OutputTokens: 11, CacheReadTokens: 3, TotalTokens: 21,
		},
		worktree: &delegateWorktreeReport{
			Path: "/tmp/delegate-rich", Branch: "delegate-rich", HeadSHA: "abc123", Ahead: 2, Dirty: true,
		},
	})
	finish.packet.Warnings = []string{"cleanup retained one diagnostic"}
	seedStableReadonlyFinish(t, s, "dlg_rich", descriptor, startedAt, finish, true)

	tree, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("JobActivityTree: %v", err)
	}
	row := stableReadonlyActivityRow(t, tree, "dlg_rich")
	for key, want := range map[string]any{
		"type":                   "delegate",
		"status":                 "idle",
		"outcome":                "completed",
		"task":                   "inspect retained evidence",
		"description":            "keep all terminal fields",
		"agentType":              "explorer",
		"requestedModel":         "frontier",
		"resolvedProfileId":      "openai",
		"resolvedModel":          "gpt-5.2",
		"reasoningEffort":        "high",
		"runStartedAt":           startedAt.Format(time.RFC3339Nano),
		"runEndedAt":             endedAt.Format(time.RFC3339Nano),
		"latestActivityAt":       endedAt.Format(time.RFC3339Nano),
		"durationMs":             float64(8000),
		"structuredResultValid":  false,
		"structuredResultReason": "schema_validation_failed",
		"delegationAllowance":    float64(3),
		"parentWatchGranted":     true,
	} {
		if got := row[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v; row=%#v", key, got, want, row)
		}
	}
	if got, present := row["structuredResult"]; !present || got != nil {
		t.Fatalf("explicit-null structured result = (%#v, %v), want present null", got, present)
	}
	if row["message"] != "complete" {
		t.Fatalf("message = %#v", row["message"])
	}
	warnings, _ := row["warnings"].([]any)
	if len(warnings) != 1 || warnings[0] != "cleanup retained one diagnostic" {
		t.Fatalf("warnings = %#v", row["warnings"])
	}
	usage, _ := row["usage"].(map[string]any)
	if usage["inputTokens"] != float64(7) || usage["outputTokens"] != float64(11) || usage["cacheReadTokens"] != float64(3) || usage["totalTokens"] != float64(21) {
		t.Fatalf("usage = %#v", usage)
	}
	worktree, _ := row["worktree"].(map[string]any)
	if worktree["path"] != "/tmp/delegate-rich" || worktree["branch"] != "delegate-rich" || worktree["headSha"] != "abc123" || worktree["ahead"] != float64(2) || worktree["dirty"] != true {
		t.Fatalf("worktree = %#v", worktree)
	}
}

func TestDelegateReadOnly_OneSampledClockDrivesQuietRunningAndDuration(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	seedStableToolRunningDelegate(t, s, "dlg_clock_a", "", time.Unix(100, 0).UTC())
	seedStableToolRunningDelegate(t, s, "dlg_clock_b", "", time.Unix(200, 0).UTC())
	now := time.Unix(1000, 0).UTC()
	counting := &stableReadonlyCountingClock{Clock: s.sclock(), now: now}
	s.clock = counting

	tree, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("JobActivityTree: %v", err)
	}
	if got := counting.calls.Load(); got != 1 {
		t.Fatalf("projection sampled clock %d times, want exactly 1", got)
	}
	for _, tc := range []struct {
		id      string
		started time.Time
	}{
		{id: "dlg_clock_a", started: time.Unix(100, 0).UTC()},
		{id: "dlg_clock_b", started: time.Unix(200, 0).UTC()},
	} {
		row := stableReadonlyActivityRow(t, tree, tc.id)
		want := float64(now.Sub(tc.started).Milliseconds())
		if row["runningForMs"] != want || row["quietForMs"] != want {
			t.Errorf("%s timing = running:%#v quiet:%#v, want %v from one sampled instant", tc.id, row["runningForMs"], row["quietForMs"], want)
		}
		if _, exists := row["durationMs"]; exists {
			t.Errorf("%s running row unexpectedly has durationMs: %#v", tc.id, row)
		}
	}
}

func TestDelegateReadOnly_ColdAndLiveProjectionMatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	descriptor := stableReadonlyDescriptor(s, "dlg_parity")
	startedAt := time.Unix(100, 0).UTC()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result: "done", communicated: true, descriptor: descriptor,
		startedAt: startedAt, latestActivityAt: startedAt.Add(time.Second), endedAt: startedAt.Add(2 * time.Second),
	})
	seedStableReadonlyFinish(t, s, "dlg_parity", descriptor, startedAt, finish, true)

	live, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("live JobActivityTree: %v", err)
	}
	cold, err := LoadSessionJobActivityTree(context.Background(), stateDir, s.ID(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("cold LoadSessionJobActivityTree: %v", err)
	}
	liveRow := stableReadonlyActivityRow(t, live, "dlg_parity")
	coldRow := stableReadonlyActivityRow(t, cold, "dlg_parity")
	if !reflect.DeepEqual(coldRow, liveRow) {
		t.Fatalf("cold/live stable delegate mismatch:\n cold=%#v\n live=%#v", coldRow, liveRow)
	}
}

func TestDelegateReadOnly_ActivityProjectsPublicLifecycleAndInternalPhase(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	settlingID := "dlg_activity_settling"
	settlingDescriptor := stableReadonlyDescriptor(s, settlingID)
	closedID := "dlg_activity_closed"
	closedDescriptor := stableReadonlyDescriptor(s, closedID)
	startedAt := time.Unix(100, 0).UTC()
	packet := delegateControllerReportedPacket("settling")
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: settlingID,
			Created:    &delegatestore.DelegateCreated{Descriptor: settlingDescriptor},
		},
		delegateControllerRunStartedEvent(settlingID, 1, delegatestore.TriggerInitial, startedAt),
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: settlingID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     packet,
			},
		},
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: closedID,
			Created:    &delegatestore.DelegateCreated{Descriptor: closedDescriptor},
		},
		delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			DelegateID:         closedID,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test closure"},
		},
	)
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable activity phases: %v", err)
	}

	live, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("live JobActivityTree: %v", err)
	}
	cold, err := LoadSessionJobActivityTree(context.Background(), stateDir, s.ID(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("cold LoadSessionJobActivityTree: %v", err)
	}
	for source, tree := range map[string]appwire.JobActivityTree{"live": live, "cold": cold} {
		for _, tc := range []struct {
			id        string
			lifecycle string
			phase     string
		}{
			{id: settlingID, lifecycle: "running", phase: "settling"},
			{id: closedID, lifecycle: "idle", phase: "closed"},
		} {
			row := stableReadonlyActivityRow(t, tree, tc.id)
			if row["lifecycle"] != tc.lifecycle || row["status"] != tc.lifecycle || row["phase"] != tc.phase {
				t.Errorf("%s activity %s lifecycle/status/phase = %#v/%#v/%#v, want %q/%q/%q", source, tc.id, row["lifecycle"], row["status"], row["phase"], tc.lifecycle, tc.lifecycle, tc.phase)
			}
		}
	}
}

func TestDelegateReadOnly_MissingFilesRemainMissing(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	sessionDir := jobsDir(stateDir, sessionID)
	if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, sessionID, appwire.JobsListParams{}); err != nil {
		t.Fatalf("LoadSessionJobActivityTree missing state: %v", err)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("read-only cold projection created %s: %v", sessionDir, err)
	}
}

type stableReadonlyCountingClock struct {
	clock.Clock
	now   time.Time
	calls atomic.Int32
}

func (c *stableReadonlyCountingClock) Now() time.Time {
	call := c.calls.Add(1)
	return c.now.Add(time.Duration(call-1) * time.Hour)
}

func stableReadonlyDescriptor(s *Session, id string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		ChildSessionID:   "child-" + id,
		TranscriptRef:    "local:child-" + id,
		OwnerSessionID:   s.ID(),
		VisibleSessionID: s.ID(),
		Task:             "task " + id,
		Description:      "description " + id,
		AgentType:        "general",
		ResolvedModel:    "gpt-5.2",
		ToolNameCeiling:  []string{"communicate"},
		Resumable:        true,
	}
}

func seedStableReadonlyFinish(t *testing.T, s *Session, id string, descriptor delegatestore.Descriptor, startedAt time.Time, finish delegateFinish, acknowledge bool) {
	t.Helper()
	deliveryID := delegatetree.DeliveryID(id, 1)
	finished := delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 1}), finish.outcome, finish.disposition, finish.reason, finish.endedAt, deliveryID, finish.packet)
	finished.RunFinished.Outcome.Error = finish.errorText
	finished.RunFinished.Outcome.ExhaustionBudget = finish.exhaustionBudget
	finished.RunFinished.Outcome.ExhaustionLimit = finish.exhaustionLimit
	if finish.exhaustionResumable != nil {
		value := *finish.exhaustionResumable
		finished.RunFinished.Outcome.Resumable = &value
	}
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, startedAt),
		finished,
	}
	if acknowledge {
		events = append(events, delegatestore.Event{
			Kind: delegatestore.EventDelegateDeliveryAcknowledged, DelegateID: id,
			DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID},
		})
	}
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(events...)
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable read-only delegate %s: %v", id, err)
	}
}

func stableReadonlyActivityRow(t *testing.T, tree appwire.JobActivityTree, delegateID string) map[string]any {
	t.Helper()
	for _, entry := range tree.Root.Entries {
		if entry.Delegate == nil || entry.Delegate.DelegateID != delegateID {
			continue
		}
		raw, err := json.Marshal(entry.Delegate)
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	t.Fatalf("stable delegate %s absent from activity tree: %#v", delegateID, tree.Root.Entries)
	return nil
}

func stableReadonlyRootDiagnostics(t *testing.T, tree appwire.JobActivityTree) []string {
	t.Helper()
	raw, err := json.Marshal(tree.Root)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	values, _ := root["diagnostics"].([]any)
	diagnostics := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			diagnostics = append(diagnostics, text)
		}
	}
	return diagnostics
}

func seedStableReadonlyTornJournal(t *testing.T, stateDir, sessionID string) string {
	t.Helper()
	path := filepath.Join(jobsDir(stateDir, sessionID), "delegates.jsonl")
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := delegatestore.Descriptor{
		ChildSessionID: "child-torn", TranscriptRef: "local:child-torn",
		OwnerSessionID: sessionID, VisibleSessionID: sessionID,
		Task: "retain torn tail", AgentType: "general", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
	startedAt := time.Unix(50, 0).UTC()
	_, _, err = store.AppendBatch(make(delegatestore.State), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_torn", Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent("dlg_torn", 1, delegatestore.TriggerInitial, startedAt),
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"events":[`); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// A cancelled evener/jobs/list request stops the live session's tree build
// before it opens the next exited descendant's job journal.
//
// The cancellation lands on the FIRST exited descendant's journal, not on the
// live root's: cancelling during the root's own scan proves only that the root
// read stops, and would leave a build that kept walking descendants after that
// unobserved. Cancelling here also proves the fixture reaches the descendants at
// all, since the assertion below cannot pass unless the second one was skipped.
func TestJobActivityTree_CancelReachesDescendantScans(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	startedAt := time.Unix(10, 0).UTC()
	for _, id := range []string{"dlg_a", "dlg_b"} {
		descriptor := stableReadonlyDescriptor(s, id)
		finish := delegateFinishFromRun(delegateTerminalRunInputs{
			result:           "complete",
			communicated:     true,
			descriptor:       descriptor,
			startedAt:        startedAt,
			latestActivityAt: startedAt,
			endedAt:          startedAt.Add(time.Second),
		})
		seedStableReadonlyFinish(t, s, id, descriptor, startedAt, finish, true)
		s1cov_writeJobLog(t, stateDir, descriptor.ChildSessionID,
			jobstore.Event{Kind: jobstore.EventJobStarted, TS: startedAt, JobID: "job_" + id, Type: jobstore.JobShell, OwnerSessionID: descriptor.ChildSessionID, VisibleToSession: descriptor.ChildSessionID, StartedAt: &startedAt},
		)
	}

	ctx, cancel := context.WithCancel(t.Context())
	var scanned []string
	original := scanJobJournal
	scanJobJournal = func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		scanned = append(scanned, path)
		// The live root's own journal folds first and must complete; only an
		// exited descendant's journal cancels the request.
		if filepath.Base(filepath.Dir(path)) != s.ID() {
			cancel()
		}
		return original(ctx, path, fromOffset, limits)
	}
	t.Cleanup(func() { scanJobJournal = original })

	if _, err := s.JobActivityTree(ctx, appwire.JobsListParams{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("JobActivityTree error = %v, want context.Canceled", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("scanned %v, want the live root's journal then exactly one exited descendant", scanned)
	}
	for _, path := range scanned {
		if strings.Contains(filepath.Base(filepath.Dir(path)), "dlg_b") {
			t.Fatalf("scanned %v: the second descendant's journal was opened after cancellation", scanned)
		}
	}
}

type delegateShellTree struct {
	controller *delegateTreeController
	root       *Session
	child      *Session
	grandchild *Session
	rootJM     *jobManager
	childJM    *jobManager
	grandJM    *jobManager
}

func TestDelegateShell_ParentDelegateIDReplacesSyntheticParentJob(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "typed parent")

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	fields := stableShellRecordFields(t, stored)
	if got := fields["parent_delegate_id"]; got != "dlg_child" {
		t.Fatalf("shell parent_delegate_id = %v, want dlg_child", got)
	}
	if got := fields["parent_job_id"]; got != nil {
		t.Fatalf("shell retained synthetic parent_job_id = %v", got)
	}
	if !strings.HasPrefix(rec.JobID, "job_") || rec.Type != jobstore.JobShell {
		t.Fatalf("stable delegate shell identity = %q/%q, want job_*/shell", rec.JobID, rec.Type)
	}
}

func TestDelegateShell_CompletionAttentionReachesDirectOwner(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "notify direct owner")
	finishDelegateShell(t, tree.childJM, rec.JobID)

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	attentionID := job.ShellAttentionID(rec.JobID, stored.TerminalGen)
	childFold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.child.ID()), tree.child.ID())
	if err != nil {
		t.Fatalf("read direct owner attention: %v", err)
	}
	message, pending := childFold.Content[attentionID]
	if !pending {
		t.Fatalf("direct owner attention missing exact shell identity %q", attentionID)
	}
	rootFold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.root.ID()), tree.root.ID())
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if _, leaked := rootFold.Content[attentionID]; leaked {
		t.Fatalf("ancestor transcript received child-owned shell attention %q", attentionID)
	}
	if !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) ||
		!strings.Contains(message.Text(), `job_type="shell"`) || strings.Contains(message.Text(), "delegate-notification") {
		t.Fatalf("shell completion attention = %q", message.Text())
	}
	if stored.TerminalGen == "" || stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("terminal shell = %+v, want durable generation and acknowledged direct-owner attention", stored)
	}
	if got := tree.child.jobNotifs.peek(); got != 0 {
		t.Fatalf("direct owner retained %d legacy shell notifications", got)
	}

	retryTree := newDelegateShellTree(t)
	retryTree.child.sessionCtx = t.Context()
	run, err := retryTree.childJM.newDelayedShell(shelltool.Request{Command: "true", Description: "retry direct owner arm"})
	if err != nil {
		t.Fatal(err)
	}
	if err := retryTree.childJM.commitDelayedShell(run); err != nil {
		t.Fatal(err)
	}
	jobID := run.Rec.JobID
	injected := errors.New("injected stable shell arm failure")
	faulted := false
	retryTree.child.cfg.testOnly.delegateAttentionArmFault = func() error {
		if faulted {
			return nil
		}
		faulted = true
		return injected
	}
	code := 0
	if err := retryTree.childJM.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, injected) {
		t.Fatalf("first shell finalization error = %v, want %v", err, injected)
	}
	pendingRecord := loadStableShellRecord(t, retryTree.childJM, jobID)
	if pendingRecord.NotifyState != jobstore.NotifyPending || pendingRecord.TerminalGen == "" {
		t.Fatalf("failed shell arm = %+v, want pending with a terminal generation", pendingRecord)
	}
	pendingRun, _, _ := retryTree.childJM.recordForRead(jobID)
	running := pendingRun != nil
	retryTree.child.laneEvidence.mu.Lock()
	jobs := retryTree.child.laneEvidence.jobs
	retryTree.child.laneEvidence.mu.Unlock()
	if !running || jobs != 1 {
		t.Fatalf("failed shell arm: running=%t held jobs=%d, want true/1", running, jobs)
	}
	// The ancestor goes away after the owner arms the wake, before the
	// manager forwards the acknowledgement. The direct owner stays live.
	retryTree.childJM.testOnlyAfterStableAttentionArm = func(string) {
		lease := delegateLease{delegateID: "dlg_child", generation: 1}
		retryTree.childJM.bindDelegateParent(retryTree.controller, lease.delegateID, retryTree.controller.shellAdmission(lease), nil, retryTree.child.stableJobBinding())
	}
	finishDelegateShell(t, retryTree.childJM, jobID)
	retryStored := loadStableShellRecord(t, retryTree.childJM, jobID)
	retryAttentionID := job.ShellAttentionID(jobID, pendingRecord.TerminalGen)
	entries := countAttentionEntries(t, transcriptPath(retryTree.controller.stateDir, retryTree.child.ID()), retryAttentionID)
	if retryStored.NotifyState != jobstore.NotifyDelivered || retryStored.TerminalGen != pendingRecord.TerminalGen || entries != 1 || retryTree.child.jobNotifs.peek() != 0 {
		t.Fatalf("retried shell = %+v, entries=%d, want one direct delivery of %s", retryStored, entries, retryAttentionID)
	}
	if ancestor := loadStableShellRecord(t, retryTree.rootJM, jobID); ancestor.NotifyState != jobstore.NotifyPending {
		t.Fatalf("detached ancestor got acknowledgement: %+v", ancestor)
	}
	retryTree.child.laneEvidence.mu.Lock()
	jobs, stop := retryTree.child.laneEvidence.jobs, retryTree.child.laneEvidence.stop
	retryTree.child.laneEvidence.mu.Unlock()
	if jobs != 0 || stop != nil {
		t.Fatalf("retried shell: held jobs=%d ticker=%t, want 0/false", jobs, stop != nil)
	}
}

func TestDelegateShell_CompletionUsesExactDurableAttention(t *testing.T) {
	tree := newDelegateShellTree(t)
	path := transcriptPath(tree.controller.stateDir, tree.child.ID())
	rec := createDelegateShell(t, tree.childJM, "exact durable attention")
	lease := delegateLease{delegateID: "dlg_child", generation: 1}
	finish := delegateFinishFromRun(delegateTerminalRunInputs{result: "owner idle", communicated: true})
	continued, _, err := tree.controller.prepareSettlementForTest(lease, finish.packet)
	if err != nil || continued {
		t.Fatalf("settle owning delegate generation = continued:%t err:%v", continued, err)
	}
	_, err = tree.controller.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("finish owning delegate generation: %v", err)
	}
	finishDelegateShell(t, tree.childJM, rec.JobID)

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	attentionID := "shell:" + rec.JobID + ":" + stored.TerminalGen
	fold, err := attentionfold.Read(path, tree.child.ID())
	if err != nil {
		t.Fatalf("read shell attention: %v", err)
	}
	message, pending := fold.Content[attentionID]
	if !pending || !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) {
		t.Fatalf("shell attention %q = %#v, want exact durable terminal block", attentionID, message)
	}
	if stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("terminal shell notify state = %q, want delivered after receiver fsync", stored.NotifyState)
	}
	if got := tree.child.jobNotifs.peek(); got != 0 {
		t.Fatalf("stable shell left %d legacy notification tokens", got)
	}
}

func TestDelegateShell_AncestorCanSeeDescendantShell(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.grandJM, "visible descendant")

	out, err := jobListTool(tree.root, map[string]any{"include_descendants": true}, 1<<20)
	if err != nil {
		t.Fatalf("job_list(include_descendants): %v", err)
	}
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(handlerJSON(t, out), &payload); err != nil {
		t.Fatalf("decode descendant list: %v", err)
	}
	row := stableShellJobRow(payload.Items, rec.JobID)
	if row == nil {
		t.Fatalf("ancestor items = %+v, want descendant shell %q", payload.Items, rec.JobID)
	}
	if got := row["parent_delegate_id"]; got != "dlg_grandchild" {
		t.Fatalf("descendant public parent_delegate_id = %v, want dlg_grandchild", got)
	}
	if got := row["parent_job_id"]; got != nil {
		t.Fatalf("descendant public row retained synthetic parent_job_id = %v", got)
	}
}

func TestDelegateShell_AncestorCannotControlWithoutDirectDelegateHandle(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.grandJM, "direct edge only")
	var signals atomic.Int32
	run, _, _ := tree.grandJM.recordForRead(rec.JobID)
	tree.grandJM.setShellSignal(run, func() { signals.Add(1) })

	if _, err := tree.root.stopNestedOrLocal(rec.JobID); err == nil || !strings.Contains(err.Error(), `direct delegate "dlg_child"`) {
		t.Fatalf("ancestor stop error = %v, want direct delegate dlg_child guidance", err)
	}
	if got := signals.Load(); got != 0 {
		t.Fatalf("ancestor stop signalled descendant shell %d times, want 0", got)
	}
	if _, err := tree.child.stopNestedOrLocal(rec.JobID); err != nil {
		t.Fatalf("direct stable delegate owner could not stop job-addressed shell: %v", err)
	}
	if got := signals.Load(); got != 1 {
		t.Fatalf("direct owner stop signals = %d, want 1", got)
	}
}

func TestDelegateShell_OutputStatusWatchAndStopRemainJobAddressed(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "job controls")
	var signals atomic.Int32
	run, _, _ := tree.childJM.recordForRead(rec.JobID)
	tree.childJM.setShellSignal(run, func() { signals.Add(1) })
	output := run.Output
	if _, err := tree.childJM.appendJobOutput(rec.JobID, output, []byte("stable shell output\n")); err != nil {
		t.Fatalf("append shell output: %v", err)
	}

	status, err := jobStatusTool(tree.root, map[string]any{"job_id": rec.JobID}, 1<<20)
	if err != nil {
		t.Fatalf("job_status(%s): %v", rec.JobID, err)
	}
	var statusState map[string]any
	if err := json.Unmarshal(handlerJSON(t, status), &statusState); err != nil {
		t.Fatalf("decode job_status: %v", err)
	}
	if statusState["job_id"] != rec.JobID || statusState["kind"] != "shell" {
		t.Fatalf("job_status state = %+v, want job-addressed shell", statusState)
	}

	ownerJM, ownerRec, err := tree.root.nestedOrLocalJobManager(rec.JobID)
	if err != nil || ownerJM != tree.childJM || ownerRec == nil {
		t.Fatalf("job output route = manager %p record %+v err %v, want direct child manager", ownerJM, ownerRec, err)
	}
	text, _, _, err := ownerJM.readOutput(rec.JobID, 1024)
	if err != nil || text != "stable shell output\n" {
		t.Fatalf("job output = %q, %v", text, err)
	}

	watch, err := jobWatchTool(tree.root, map[string]any{
		"operation":    "create",
		"source":       rec.JobID,
		"output_match": "next line",
	}, 1<<20)
	if err != nil {
		t.Fatalf("job_watch(%s): %v", rec.JobID, err)
	}
	if !strings.Contains(string(handlerJSON(t, watch)), rec.JobID) {
		t.Fatalf("job watch state = %s, want job source %q", handlerJSON(t, watch), rec.JobID)
	}

	stopped, err := jobStopTool(context.Background(), tree.root, map[string]any{"job_id": rec.JobID}, 1<<20)
	if err != nil {
		t.Fatalf("job_stop(%s): %v", rec.JobID, err)
	}
	if !strings.Contains(string(handlerJSON(t, stopped)), rec.JobID) || signals.Load() != 1 {
		t.Fatalf("job stop = %s signals=%d, want job-addressed stop", handlerJSON(t, stopped), signals.Load())
	}
}

func TestDelegateShell_RestartRepairsCompletionAttentionOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "repair after restart")
	run, _, _ := tree.childJM.recordForRead(rec.JobID)
	if err := run.Output.Close(); err != nil {
		t.Fatalf("close crashed shell output: %v", err)
	}
	if err := tree.childJM.closeStoreOnly(); err != nil {
		t.Fatalf("close crashed shell store: %v", err)
	}

	plan := delegateShellRepairPlan{
		DelegateID:    "dlg_child",
		StorePath:     filepath.Join(jobsDir(tree.controller.stateDir, tree.child.ID()), "jobs.jsonl"),
		RunningJobIDs: []string{rec.JobID},
	}
	for i := range 2 {
		if err := executeDelegateShellRepair(plan, time.Unix(200+int64(i), 0).UTC()); err != nil {
			t.Fatalf("restart shell repair %d: %v", i+1, err)
		}
	}

	restoredJM, err := newJobManagerNoSync(tree.controller.stateDir, tree.child.ID(), func(n delivery.JobNotification) { tree.child.jobNotifs.enqueueAndNotify(n, tree.child.notify) })
	if err != nil {
		t.Fatalf("reopen child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.closeStoreOnly() })
	restoredJM.watchTree = tree.controller
	tree.child.jobManager = restoredJM
	bindDelegateActivity(tree.child, tree.controller, delegateLease{delegateID: "dlg_child", generation: 1})
	if err := restoredJM.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recover forwarded terminal shell: %v", err)
	}
	if err := restoredJM.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm repaired shell completion: %v", err)
	}
	if err := restoredJM.recoverForwardedPendingNotifications(); err != nil {
		t.Fatalf("recover forwarded shell attention: %v", err)
	}

	events, err := restoredJM.store.LoadEvents()
	if err != nil {
		t.Fatalf("load repaired shell events: %v", err)
	}
	finished, pending := 0, 0
	for _, event := range events {
		if event.JobID != rec.JobID {
			continue
		}
		switch event.Kind {
		case jobstore.EventJobFinished:
			finished++
		case jobstore.EventJobNotificationPending:
			pending++
		}
	}
	if finished != 1 || pending != 1 {
		t.Fatalf("repaired shell durable events = finished:%d pending:%d, want 1/1", finished, pending)
	}
	attentionID := job.ShellAttentionID(rec.JobID, loadStableShellRecord(t, restoredJM, rec.JobID).TerminalGen)
	fold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.child.ID()), tree.child.ID())
	if err != nil {
		t.Fatalf("read repaired shell attention: %v", err)
	}
	message, pendingAttention := fold.Content[attentionID]
	if !pendingAttention || !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) || !strings.Contains(message.Text(), `job_type="shell"`) {
		t.Fatalf("repaired shell completion attention %q = %#v", attentionID, message)
	}
	if got := tree.child.jobNotifs.peek(); got != 0 {
		t.Fatalf("repaired shell queued %d legacy notification tokens", got)
	}
	forwarded := loadStableShellRecord(t, tree.rootJM, rec.JobID)
	if !forwarded.Status.IsTerminal() || forwarded.TerminalGen == "" {
		t.Fatalf("ancestor repaired shell visibility = %+v, want terminal generation", forwarded)
	}
}

func TestDelegateShell_ColdRestartRearmsExactCompletionAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	childJM, err := newJobManagerNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("open cold child job manager: %v", err)
	}
	childJM.parentDelegateID = fixture.delegateID
	childJM.now = func() time.Time { return time.Unix(300, 0).UTC() }
	rec, err := childJM.createShell(createShellOpts{Command: "true", Description: "cold shell attention"})
	if err != nil {
		_ = childJM.closeStoreOnly()
		t.Fatalf("create cold stable shell: %v", err)
	}
	code := 0
	if err := childJM.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		_ = childJM.closeStoreOnly()
		t.Fatalf("finish cold stable shell: %v", err)
	}
	if err := childJM.closeStoreOnly(); err != nil {
		t.Fatalf("close cold child job manager: %v", err)
	}

	attentionSeen := false
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(request llm.Request) llm.Response {
			attentionSeen = requestContainsText(request, `<job-notification job_id="`+rec.JobID+`"`)
			return agenttest.CommunicateResponse(true, "cold shell completion handled")
		},
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "root drained cold shell delegate completion")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests during cold shell repair = %d, want 0", got)
	}
	if !root.sessionWorkPending() {
		t.Fatal("cold stable shell completion did not rearm root work-pending")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("drive cold shell attention: %v", err)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !attentionSeen {
		t.Fatal("cold shell attention generation omitted the exact durable terminal block")
	}
	if _, err := root.DrainJobTree(context.Background()); err != nil {
		t.Fatalf("drain cold shell attention: %v", err)
	}
	restoredJM, err := newJobManagerNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("reopen cold child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.closeStoreOnly() })
	stored := loadStableShellRecord(t, restoredJM, rec.JobID)
	attentionID := job.ShellAttentionID(rec.JobID, stored.TerminalGen)
	sub := root.subagents.get(fixture.childID)
	if sub == nil {
		t.Fatalf("cold shell child %q was not tracked", fixture.childID)
	}
	controller := sub.sess.delegateController
	controller.mu.Lock()
	aggregate := controller.durable[sub.sess.owningDelegateID]
	var stillQueued bool
	if aggregate != nil {
		for _, row := range aggregate.PendingAttention {
			if row.AttentionID == attentionID {
				stillQueued = true
			}
		}
	}
	controller.mu.Unlock()
	if stillQueued {
		t.Fatalf("cold shell attention %q is still queued, want consumed", attentionID)
	}
	if stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("cold shell notification state = %q, want delivered", stored.NotifyState)
	}
}

func newDelegateShellTree(t *testing.T) *delegateShellTree {
	t.Helper()
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, controller, "dlg_child", "")
	seedDelegateControllerRunning(t, controller, "dlg_grandchild", "dlg_child")

	newManager := func(sessionID string) *jobManager {
		jm, err := newJobManagerNoSync(controller.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("new job manager %s: %v", sessionID, err)
		}
		jm.now = func() time.Time { return time.Unix(100, 0).UTC() }
		jm.newJobID = func(string) (string, error) {
			return "job_" + strings.ReplaceAll(sessionID, "-", "_"), nil
		}
		jm.watchTree = controller
		return jm
	}
	rootJM := newManager("root-session")
	childJM := newManager("child-dlg_child")
	grandJM := newManager("child-dlg_grandchild")
	root := &Session{
		id: "root-session", stateDir: controller.stateDir, jobManager: rootJM,
		delegateController: controller, delegateRootSessionID: "root-session",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	child := &Session{
		id: "child-dlg_child", stateDir: controller.stateDir, jobManager: childJM,
		delegateController: controller, delegateRootSessionID: "root-session", owningDelegateID: "dlg_child",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	grandchild := &Session{
		id: "child-dlg_grandchild", stateDir: controller.stateDir, jobManager: grandJM,
		delegateController: controller, delegateRootSessionID: "root-session", owningDelegateID: "dlg_grandchild",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	for _, session := range []*Session{root, child, grandchild} {
		writer, err := transcript.NewWriter(transcriptPath(controller.stateDir, session.ID()), transcript.Header{SessionID: session.ID()})
		if err != nil {
			t.Fatalf("create %s transcript: %v", session.ID(), err)
		}
		session.attachTranscript(writer, nil)
		t.Cleanup(func() { _ = session.closeAttachedTranscript() })
	}
	rootJM.enqueue = func(n delivery.JobNotification) { root.jobNotifs.enqueueAndNotify(n, root.notify) }
	childJM.enqueue = func(n delivery.JobNotification) { child.jobNotifs.enqueueAndNotify(n, child.notify) }
	grandJM.enqueue = func(n delivery.JobNotification) { grandchild.jobNotifs.enqueueAndNotify(n, grandchild.notify) }
	root.subagents.track(&subagent{id: child.id, sess: child, status: SubagentRunning})
	child.subagents.track(&subagent{id: grandchild.id, sess: grandchild, status: SubagentRunning})
	controller.mu.Lock()
	controller.rootRuntime = root
	controller.live["dlg_child"].bindFixtureRuntime(child)
	controller.live["dlg_grandchild"].bindFixtureRuntime(grandchild)
	controller.mu.Unlock()
	bindDelegateActivity(child, controller, delegateLease{delegateID: "dlg_child", generation: 1})
	bindDelegateActivity(grandchild, controller, delegateLease{delegateID: "dlg_grandchild", generation: 1})

	tree := &delegateShellTree{
		controller: controller, root: root, child: child, grandchild: grandchild,
		rootJM: rootJM, childJM: childJM, grandJM: grandJM,
	}
	t.Cleanup(func() {
		for _, jm := range []*jobManager{grandJM, childJM, rootJM} {
			jm.mu.Lock()
			ids := make([]string, 0, jm.runs.Len())
			for id := range jm.runs.All() {
				ids = append(ids, id)
			}
			jm.mu.Unlock()
			for _, id := range ids {
				code := 0
				_ = jm.finalize(id, jobstore.StatusCompleted, "test_cleanup", &code)
			}
		}
		_ = grandJM.closeStoreOnly()
		_ = childJM.closeStoreOnly()
		_ = rootJM.closeStoreOnly()
	})
	return tree
}

func createDelegateShell(t *testing.T, jm *jobManager, description string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create stable delegate shell: %v", err)
	}
	return rec
}

func finishDelegateShell(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize stable delegate shell: %v", err)
	}
}

func stableShellRecordFields(t *testing.T, rec *jobstore.JobRecord) map[string]any {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal shell record: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode shell record: %v", err)
	}
	return fields
}

func stableShellJobRow(rows []map[string]any, jobID string) map[string]any {
	for _, row := range rows {
		if row["job_id"] == jobID {
			return row
		}
	}
	return nil
}

func loadStableShellRecord(t *testing.T, jm *jobManager, jobID string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load shell records: %v", err)
	}
	if rec == nil {
		t.Fatalf("shell record %q missing", jobID)
	}
	return rec
}

func TestDelegateTerminalCommunicateMarksGenerationEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	c.mu.Lock()
	runtime := c.live[lease.delegateID].binding.Runtime()
	c.mu.Unlock()
	runtime.profile = NewOpenAIProfile("gpt-5.2")

	reg := toolpkg.NewRegistry()
	_ = registerCommunicateTool(reg, newToolDeps(runtime))
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	if _, err := reg.Get("communicate").Exec(ctx, nil, map[string]any{
		"content": "reported result",
		"next":    "send_and_end_turn",
	}); err != nil {
		t.Fatalf("communicate: %v", err)
	}
	if !runtime.communicated() || !strings.Contains(runtime.communicateOutput(), "reported result") {
		t.Fatalf("reported path changed: called=%t output=%q", runtime.communicated(), runtime.communicateOutput())
	}
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || recorded {
		t.Fatalf("record no-action after terminal = recorded:%t err:%v, want refusal", recorded, err)
	}
	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot: %v", err)
	}
	if !snapshot.terminalSeen || snapshot.outcome != children.NoOutcome {
		t.Fatalf("terminal evidence = %#v, want terminal-seen with no no-action outcome", snapshot)
	}
}

func TestDelegateResourceSupervision_AttentionQuietYieldRecordsExplicitNoAction(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:no-action", "inspect the completed work")
	waitForStableSupervisionRun(t, root, fixture.childID)
	snapshot := <-snapshots
	if snapshot.requirement != children.AttentionOnly || snapshot.outcome != children.AttentionNoAction || snapshot.terminalSeen {
		t.Fatalf("quiet attention evidence = %#v, want explicit attention no-action", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm report plus one quiet attention response", got)
	}
}

func TestDelegateResourceSupervision_AttentionFollowUpRequiresReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			if err := root.subagents.get(fixture.childID).sess.Enqueue(context.Background(), "queued follow-up work"); err != nil {
				t.Fatal(err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("follow-up report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:follow-up", "inspect before follow-up")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("attention follow-up evidence = %#v, want report-required terminal", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" || aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("attention follow-up finish = %#v aggregate=%#v, want reported delivery", finished, aggregate)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four follow-up attempts, and recovery report", got)
	}
}

// TestDelegateResourceSupervision_FinalTurnFinalizesWithNoRootWake pins the
// half of the finalization contract that would be a defect if it failed: a
// delegate whose final turn completes with nothing outstanding reaches its
// terminal phase on its own. It supplies no wake and installs no root wake
// consumer — it never calls serveSupervisionRootWakes, never runs a root turn,
// and arms no attention that a root retry would have to drive. Nothing but the
// run's own completion can move the row, so a green result here says
// finalization does not wait for an unrelated event.
//
// It also shows why the report's own wake is not the trigger: the report is
// delivered to a root that is never woken, and the row is terminal anyway.
// The run's tail holds finalization open only while the delegate owns
// outstanding work (drainForFinalization, agent/subagents.go); with no jobs
// there is nothing to hold it, so the tail reaches RunFinished directly. A
// tail that waited on a root wake instead would leave sub.finalizing set, and
// waitForStableSupervisionRun would refuse until its tripwire.
func TestDelegateResourceSupervision_FinalTurnFinalizesWithNoRootWake(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("final report") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	// Unserved: the warm run IS the terminal run under test, so there is no
	// attention arm here for the root's retry to own.
	warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Non-vacuity: the turn ran and answered terminally. A row that finalized
	// without ever reaching the provider would satisfy the phase check for the
	// wrong reason.
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests = %d, want the final turn's single request", got)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 1 || finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" {
		t.Fatalf("final turn finish = %#v, want generation 1's reported delivery", finished)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("finalized row = phase:%s current_run_open:%t, want the terminal idle row with no run open", aggregate.Phase, aggregate.CurrentRunOpen)
	}
	if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("finalized row packet = %#v, want the delivered report", aggregate.LatestPacket)
	}
}

// TestDelegateResourceSupervision_CommittedAttentionStartRefusesASecondTurn
// pins the attention start hand-off. Between the committed start and the run
// goroutine that takes the generation over, sub.running is still false, the
// reservation is consumed, and the attention id is no longer pending -- so a
// wake-edge drive arriving in that gap declines the attention drive (nothing
// left to dispatch) and falls through to driveSubagentNotificationTurn, which
// reads the child as idle and launches a second, UNLEASED EntryNotification
// turn on the very session the generation is about to run.
//
// The two turns then share one session: whichever reaches its drain ladder
// first pops the follow-up the attention turn queued, and when that is the
// unleased turn the run never admits report-requiring work. The generation
// settles attention-only/no-action instead of report-required, which is the
// load-sensitive failure this pins:
//
//	attention follow-up evidence = {requirement:0x0 outcome:0x1 terminalSeen:false}
func TestDelegateResourceSupervision_CommittedAttentionStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			if err := root.subagents.get(fixture.childID).sess.Enqueue(context.Background(), "queued follow-up work"); err != nil {
				t.Fatal(err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("follow-up report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	var handoffMu sync.Mutex
	var handoffSeen, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(committed *subagent) {
			launched := root.driveSubagentNotificationTurn(committed)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if handoffSeen {
				return
			}
			handoffSeen, secondTurnLaunched = true, launched
		}
	})
	armStableSupervisionAttention(t, sub, "attention:committed-start", "inspect before follow-up")
	waitForStableSupervisionRun(t, root, fixture.childID)

	handoffMu.Lock()
	seen, launched := handoffSeen, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the committed attention start hand-off was never observed")
	}
	if launched {
		t.Fatal("a committed attention start left the child drivable as a plain notification turn")
	}
	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("committed-start attention evidence = %#v, want report-required terminal", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four follow-up attempts, and recovery report", got)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRefusesASecondTurn pins the
// send-path start hand-off (issue #940): the same committed-start window #932
// closed for attention starts also exists on the delegate send path. CommitStart
// consumes the reservation, but sub.running stays false through the restored
// side effects and the start-input mutation plans (BeginStartInput, preseedInput,
// CompleteStartInput), so a wake-edge drive arriving in that gap reads an idle
// child and driveChildIfNotStopGated falls through to
// driveSubagentNotificationTurn, which launches a second, UNLEASED
// EntryNotification turn on the session the generation is about to run. The two
// turns then share one drain ladder and the queue pop (a destructive pop with no
// owner check) lets the unleased turn steal the run's queued input. The send path
// must take the drive claim atomically with its drivability check and hold it
// across the whole window, so the child refuses the drive-down.
func TestDelegateResourceSupervision_CommittedSendStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var handoffMu sync.Mutex
	var handoffSeen, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartCommitted = func(committed *subagent) {
			launched := root.driveSubagentNotificationTurn(committed)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if handoffSeen {
				return
			}
			handoffSeen, secondTurnLaunched = true, launched
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "committed send start", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("committed send start = %+v, want started", outcome.result)
	}

	handoffMu.Lock()
	seen, launched := handoffSeen, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the committed send start hand-off was never observed")
	}
	if launched {
		t.Fatal("a committed send start left the child drivable as a plain notification turn")
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// TestDelegateResourceSupervision_EarlyCommittedSendStartRefusesASecondTurn
// pins the EARLIEST stretch of the send-start window (#940): commit -> child
// resolution. The late delegateSendStartCommitted seam fires only after
// restoreIdleForSend has produced the child AND the per-subagent `driving`
// claim is held, so it proves nothing about the stretch the issue names:
// CommitStart -> restoreIdleForSend -> admitReconstructed/AttachRuntime. This
// test drives the child from a seam placed immediately after CommitStart, while
// the child object is not yet resolved, and asserts the id-keyed claim refuses
// the drive: the retained idle child never reads drivable and no second,
// unleased EntryNotification turn launches on it.
func TestDelegateResourceSupervision_EarlyCommittedSendStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var handoffMu sync.Mutex
	var claimSeen, claimHeld, candidateFound, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			// Resolve the retained idle child by the id the claim is keyed by,
			// exactly as the wake edge would before the child is re-resolved.
			candidate := root.subagents.get(childSessionID)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if claimSeen {
				return
			}
			claimSeen = true
			claimHeld = root.childCommittedSend.held(childSessionID)
			if candidate == nil {
				return
			}
			candidateFound = true
			// This is the drive the wake edge would launch. With the id-keyed
			// claim held the guard must refuse it; without the claim the idle
			// child passes and this launches a second, unleased turn.
			secondTurnLaunched = root.driveSubagentNotificationTurn(candidate)
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "early committed send start", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("early committed send start = %+v, want started", outcome.result)
	}

	handoffMu.Lock()
	seen, held, found, launched := claimSeen, claimHeld, candidateFound, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the early committed send start claim was never observed")
	}
	if !found {
		t.Fatal("the retained idle child was not resident at the early committed send start")
	}
	if !held {
		t.Fatal("the committed send start did not hold the id-keyed claim before the child was resolved")
	}
	if launched {
		t.Fatal("an early committed send start left the child drivable as a plain notification turn")
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm plus the one send turn", got)
	}
}

// TestDelegateResourceSupervision_UnleasedTurnWithholdsWatchAttentionOnly pins
// both directions of a stable delegate's unleased admission.
//
// Withholding: a pending watch row is durable attention a leased generation
// presents, and the unleased projection keeps it out of the request the child
// prepares. Carrying: ordinary work the child owns is not watch work and still
// runs, because a guard that suppressed the whole unleased turn is WORSE than
// the bug it would fix -- it strands the completion drives and restored-delegate
// tasks the same code path serves.
//
// The two directions are one test on purpose. Only both together describe the
// invariant: withholding the watch row may not cost the child its ordinary work.
func TestDelegateResourceSupervision_UnleasedTurnWithholdsWatchAttentionOnly(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Preparation is not a pure builder: its context-management phase elicits a
	// compaction note and summarizes history, both provider calls. The child is
	// put under enough pressure that the phase runs, so the assertions below are
	// about a request that really was prepared rather than one short-circuited
	// before the history was built.
	seedSessionHistory(t, sub.sess, 10)
	forcePressureAbove(t, sub.sess, sub.sess.contextMgr.CheckpointThreshold)

	// DIRECTION ONE -- the notice never reaches an unleased request. The case is
	// the issue's own: a watch notice on the child's queue while an unleased turn
	// prepares. Asserted structurally -- the notice is ABSENT from the request
	// history and PRESENT as pending durable attention -- never by message text.
	//
	// Both surfaces matter and pin different bugs. Asking only about the queue is
	// the wrong surface: a deferred notice has been APPENDED to resident history,
	// so the queue reads empty while the request expands exactly the turn the
	// projection exists to withhold. Asking only about the durable row pins the
	// write and misses the presentation.
	// The notice is made durable attention WITHOUT arming its wake, so this proof
	// cannot race the leased generation the arm would start: the row is still
	// pending when the unleased request is prepared, which is precisely the
	// window the finding names.
	queued := delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		JobID:  "job:unleased-admission",
		Status: delivery.JobNotificationEventWatch,
		Reason: "watch send failed",
	}
	wantID := deferredWatchAttentionID(queued)
	notice := sub.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: queued}})
	if _, err := sub.sess.appendDelegateNotificationDurably(wantID, notice); err != nil {
		t.Fatalf("append the deferred watch notice: %v", err)
	}
	fold, foldErr := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if foldErr != nil {
		t.Fatalf("read the child's attention fold: %v", foldErr)
	}
	if !slices.Contains(fold.PendingIDs(), wantID) {
		t.Fatalf("pending attention rows = %v, want %q: the notice is not the pending item this proof needs", fold.PendingIDs(), wantID)
	}
	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased model request on the stable child = %v, want it to carry its ordinary work", err)
	}
	for _, msg := range history {
		if strings.Contains(msg.Text(), "job:unleased-admission") {
			t.Fatal("the unleased request presents the watch notice: the durable row was appended to history and then expanded into the request")
		}
	}
	// Settled history is PRESERVED: a row a leased generation already presented
	// is conversation, not withheld work, and holding it back would rewrite the
	// child's own history.
	if kept, dropped := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: "delegate:already-presented"},
	}); len(dropped) != 0 || len(kept) != 1 {
		t.Fatalf("the unleased projection dropped %d settled row(s), want it to preserve conversation the child already holds", len(dropped))
	}
	sub.sess.jobNotifs.drain()

	// DIRECTION TWO -- unleased work that is NOT watch work still runs. This is
	// the assertion a "refuse everything without a lease" guard fails, and that
	// guard is worse than the bug: it strands every legitimate unleased path the
	// audit says to preserve (a restored delegate's first task, a completion
	// drive). An ordinary terminal completion is the sharpest case, because it is
	// the one a stable child must still be able to consume.
	seedOwnedDurablePending(t, sub.sess.jobManager, "job_ordinary_unleased", jobstore.JobShell)
	sub.sess.jobNotifs.enqueue(delivery.JobNotification{
		JobID:   "job_ordinary_unleased",
		JobType: "shell",
		Status:  "completed",
	})
	if queuedWatchNotices(t, sub.sess) != 0 {
		t.Fatal("an ordinary completion is being read as a watch notice")
	}
	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-ordinary") {
		t.Fatal("an unleased turn carrying an ordinary completion was refused: the guard broke the fallback it must preserve")
	}
}

// TestDelegateResourceSupervision_LateWatchNoticeNeverReachesAnUnleasedRequest
// pins the round-boundary write.
//
// A watch notice can arrive AFTER a stable child's unleased turn has accepted its
// opening batch and BEFORE the next request is prepared. injectLaterJobNotifications
// is the write that sees it there, so the deferral has to be that same shared
// code: a check that only looked at opening acceptance would leave this arrival
// on the queue, and the request that follows would present it outside a lease.
//
// The assertion is the DURABLE ATTENTION ROW plus the emptied queue, not the
// message text: the notice must be owed to a leased generation and absent from
// the unleased turn's reminder.
func TestDelegateResourceSupervision_LateWatchNoticeNeverReachesAnUnleasedRequest(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	late := watchSendDiagnosticNotification("watch:late", "job:late", "watch send failed: delivery_id=late")
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}
	// Hold the wake the deferral arms. The wake drives a leased generation
	// synchronously, and that generation presents the row: running it here would
	// measure the leased presentation instead of the unleased request this test
	// is about. Held, the row stays pending across that request, which is
	// exactly the window the projection has to cover.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })

	// The round boundary: this is exactly what the round loop calls before each
	// request, and it is where the late notice would otherwise be written.
	sub.sess.jobNotifs.enqueue(late)
	sub.sess.injectLaterJobNotifications(context.Background())
	if wakes.Load() == 0 {
		t.Fatal("the deferral armed no wake: no leased generation would ever present the row")
	}

	// The notice is not on the queue (it cannot ride an unleased turn)...
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatal("the late watch notice is still on the ordinary queue after the round-boundary write")
	}
	// ...and it is DURABLE, so a leased generation still presents it.
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	wantID := deferredWatchAttentionID(late)
	found := false
	for _, id := range fold.Order {
		if id == wantID {
			found = true
		}
	}
	if !found {
		t.Fatalf("child attention rows = %v, want the late notice under %q: it was neither carried nor deferred", fold.Order, wantID)
	}
	// And the unleased request that follows is admitted without the notice: with
	// nothing queued there is no unleased watch turn to prepare, so the request
	// proceeds and its history carries no watch reminder.
	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased request after the round-boundary write = %v, want it admitted", err)
	}
	for _, msg := range history {
		if strings.Contains(msg.Text(), wantID) || strings.Contains(msg.Text(), "job:late") {
			t.Fatal("the unleased request presents the late watch notice: the boundary write left it deliverable")
		}
	}
}

// TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch
// pins the MIXED batch. A recovered shell completion and a deliverable watch
// notice can share a stable child's queue. The completion has no lease to inherit
// but is perfectly deliverable, so the turn must carry it; the watch notice must
// not ride along, and must not be dropped either.
//
// A gate that refuses the whole batch passes the watch half and fails here: every
// retry sees the same pair, so the completion is never delivered until some
// unrelated generation intervenes. That is the failure mode this test exists for.
func TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// A deliverable ordinary completion beside a watch notice, both owed.
	seedOwnedDurablePending(t, sub.sess.jobManager, "job_mixed_completion", jobstore.JobShell)
	sub.sess.jobNotifs.enqueue(delivery.JobNotification{
		JobID:   "job_mixed_completion",
		JobType: "shell",
		Status:  "completed",
	})
	sub.sess.jobNotifs.enqueue(watchSendDiagnosticNotification("watch:mixed", "job:mixed", "watch send failed: delivery_id=mixed"))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatal("the mixed batch did not land as one watch notice plus one ordinary completion")
	}
	foldBefore, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold before the turn: %v", err)
	}

	// The unleased turn is ADMITTED: the completion is real work it owns.
	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-mixed") {
		t.Fatal("a mixed batch was refused whole: the ordinary completion can never be delivered on any retry")
	}

	// The watch notice left the ordinary queue: it can no longer ride an unleased
	// turn.
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatal("the watch notice is still on the ordinary queue after the mixed turn")
	}
	// And it is DURABLE, not dropped: the child's own attention fold holds a row
	// under the deferral identity this half owns. The fold is the model-visible
	// surface, so a row there is what a leased generation presents.
	foldAfter, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold after the turn: %v", err)
	}
	if len(foldAfter.Order) <= len(foldBefore.Order) {
		t.Fatalf("child attention rows = %v, want the deferred watch notice appended (was %v)", foldAfter.Order, foldBefore.Order)
	}
	if !slices.ContainsFunc(foldAfter.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want one under the deferral identity", foldAfter.Order)
	}
}

// TestDelegateResourceSupervision_NotificationDriveIsAnUnleasedInputTurn pins
// the documented drive exception (#6797). A stable child's notification drive
// is an admitted input on the resident runtime, not a leased generation
// (docs/subagent-management/11-delegate-resource-model.md, "Notification drives
// are input turns"), and the bounds written there are what make it safe:
//
//   - the ordinary completion the drive exists to serve rides the drive turn, and
//   - the watch notice beside it does NOT, because an unleased turn withholds
//     every pending watch row and defers the notice to leased attention, which
//     then presents it and credits the presentation.
//
// This is the regression guard for the documented contract. If a later change
// gives the drive a lease of its own, the watch notice may ride the turn and
// this test's expectation has to move with the doc.
func TestDelegateResourceSupervision_NotificationDriveIsAnUnleasedInputTurn(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	recoverProvider(adapter)
	root, _ := newQuotaDelegateRoot(t, adapter)
	sub, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(sub) })

	// The structural premise: this child is a stable delegate child (it carries
	// an owning delegate id), so any turn without a lease in its context is the
	// unleased case this contract describes. The drive passes none.
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this contract describes")
	}

	// The drive quietly acknowledges the ordinary completion in one round.
	adapter.mu.Lock()
	adapter.streamScript = func(st *llm.ChanStream) {
		resp := quietYieldResponse("drive-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &resp.Finish, Usage: &resp.Usage, Response: &resp})
	}
	adapter.mu.Unlock()

	// One deliverable completion beside one watch notice, both owed by the child.
	enqueueCompletedJobNotification(t, sub.sess, "job_drive_completion")
	const watchSentinel = "drivewatch-sentinel"
	sub.sess.jobNotifs.enqueue(watchSendDiagnosticNotification(
		"watch:drive", "job:drive", "watch send failed: delivery_id="+watchSentinel,
	))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatalf("the mixed batch did not land as one watch notice plus one ordinary completion: watch=%d ordinary=%d",
			queuedWatchNotices(t, sub.sess), queuedOrdinaryNotices(t, sub.sess))
	}

	preDrive := len(adapterRequests(adapter))
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification drive did not launch")
	}
	testwait.Until(t, "the drive delivers its ordinary completion", func() bool {
		return sub.sess.jobNotifs.deliveredCount() == 1 && !driving(sub)
	})

	// The drive turn carried the completion and not the watch notice. An
	// unleased turn must not present attention a leased generation has to
	// credit.
	requests := adapterRequests(adapter)
	if len(requests) <= preDrive {
		t.Fatal("the drive turn made no provider request")
	}
	driveReq := requests[preDrive : preDrive+1]
	if !requestsContain(driveReq, "job_drive_completion") {
		t.Fatal("the drive turn did not carry the queued completion")
	}
	if requestsContain(driveReq, watchSentinel) {
		t.Fatal("the drive turn presented a watch notice unleased: no generation can credit that presentation")
	}
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatalf("watch notices still queued after the drive turn = %d, want the notice deferred", got)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.ContainsFunc(fold.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want the watch notice deferred under %q", fold.Order, deferredWatchAttentionPrefix)
	}

	// The deferral is not a drop: a leased generation presents the notice and
	// credits the presentation. Only a leased turn covers an attention row, so
	// the consumed marker is the proof that the presentation was leased.
	testwait.Until(t, "a leased generation presents the deferred watch notice", func() bool {
		return requestsContain(adapterRequests(adapter)[preDrive:], watchSentinel)
	})
	// The store queue is the authority: a leased presentation removes the
	// deferred row, with no transcript resolution marker. Consumption lands on
	// the turn's settled finish, after the request the loop above saw.
	var pendingWatch []string
	testwait.Until(t, "the leased presentation consumes the deferred watch notice", func() bool {
		ids, err := sub.sess.pendingDelegateAttentionIDs()
		if err != nil {
			return false
		}
		pendingWatch = ids
		return !slices.ContainsFunc(ids, func(id string) bool {
			return strings.HasPrefix(id, deferredWatchAttentionPrefix)
		})
	})
	consumed := !slices.ContainsFunc(pendingWatch, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	})
	if !consumed {
		t.Fatalf("pending child attention = %v, want the deferred row consumed by its presentation", pendingWatch)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedWake
// pins the deferred-wake regression the id-keyed committed-send-start claim
// introduced (#940). While the claim is held a wake-edge drive refuses, so a
// child notification that arrives in the window is DROPPED: its notify runs
// driveChildIfNotStopGated, which returns early on the claim, and nothing else
// re-triggers the drive. On the hand-off path the run about to launch drains the
// child's queue, so the drop is harmless. But when the send FAILS after taking
// the claim -- here its start reservation is aborted before the commit -- no run
// is handed over, and unless the non-handoff rollback re-drives the child's
// undelivered attention the queued notification sits undriven forever.
//
// The notice is an ORDINARY terminal completion, not a watch delivery. A watch
// notice is the one payload a stable child's unleased turn must refuse (LIFE-01,
// #2340), so seeding one here would pin the drop against a drive the gate is
// required to deny. What this test pins is the rollback's re-drive, which every
// other kind of queued notification still needs, so the payload is the kind the
// gate permits: a terminal shell completion with a durable pending record, which
// is what makes it deliverable at all.
//
// This test is load-bearing for that fix: with the rollback's re-drive removed,
// the notification enqueued while the claim was held is never drained and the
// child never runs a second turn.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedWake(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("drained notification") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, wakeDropped bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// A child notification arrives with the claim held: enqueue it and
			// fire the child's notify exactly as a real arrival would. The wake
			// edge reads the claim and refuses, leaving the queue undelivered.
			seedOwnedDurablePending(t, candidate.sess.jobManager, "job_redrive_dropped_wake", jobstore.JobShell)
			candidate.sess.jobNotifs.enqueue(delivery.JobNotification{
				JobID:   "job_redrive_dropped_wake",
				JobType: "shell",
				Status:  "completed",
			})
			candidate.sess.notify()
			mu.Lock()
			claimSeen = true
			wakeDropped = root.childCommittedSend.held(childSessionID) &&
				root.subagents.get(childSessionID).sess.jobNotifs.peek() > 0
			mu.Unlock()
			// Fail the send after the claim: abort the in-flight reservation so
			// the commit below cannot hand a run over.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	warmRequests := supervisionRequestCount(fixture.adapter)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, dropped := claimSeen, wakeDropped
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !dropped {
		t.Fatal("the claim did not leave the child's queued notification undelivered")
	}

	// The rollback's re-drive is now the only thing that can drain the queue.
	testwait.Until(t, "dropped notification redriven after the rollback", func() bool {
		return supervisionRequestCount(fixture.adapter) > warmRequests
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	if pending := sub.sess.jobNotifs.peek(); pending != 0 {
		t.Fatalf("child notifications pending after rollback re-drive = %d, want 0", pending)
	}
	if got := supervisionRequestCount(fixture.adapter); got != warmRequests+1 {
		t.Fatalf("provider requests = %d, want warm plus one notification-drive turn", got)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedAttention
// pins the stable-delegate-attention half of the deferred-wake regression the
// id-keyed committed-send-start claim introduced (#940). Attention wakes do not
// travel the notification path: an armed attention reaches
// driveDelegateAttention through the child's notify, and the claim makes
// that return early. So attention armed while the claim is held is dropped
// exactly like a queued notification, and driveChildrenWithUndeliveredAttention
// does not see it. When the send FAILS after taking the claim -- here its start
// reservation is aborted before the commit -- no run is handed over, and unless
// the rollback also re-drives pending stable attention the armed attention sits
// undriven forever.
//
// This test is load-bearing for that fix: with the rollback's attention re-drive
// removed, the attention armed while the claim was held is never driven and the
// child never runs a second turn.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, wakeDropped bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// A stable attention is armed with the claim held: arming notifies,
			// the child's notify runs driveDelegateAttention, and the claim
			// refuses it, leaving the attention pending and undriven.
			armStableSupervisionAttention(t, candidate, "attention:redrive-dropped-wake", "inspect before the drive is admitted")
			pending, err := candidate.sess.pendingDelegateAttentionIDs()
			if err != nil {
				t.Errorf("inspect armed attention: %v", err)
			}
			mu.Lock()
			claimSeen = true
			wakeDropped = root.childCommittedSend.held(childSessionID) && len(pending) > 0
			mu.Unlock()
			// Fail the send after the claim: abort the in-flight reservation so
			// the commit below cannot hand a run over.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	warmRequests := supervisionRequestCount(fixture.adapter)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, dropped := claimSeen, wakeDropped
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !dropped {
		t.Fatal("the claim did not leave the armed attention undriven")
	}

	// The rollback's attention re-drive is now the only thing that can drive the
	// armed attention.
	testwait.Until(t, "dropped attention redriven after the rollback", func() bool {
		return supervisionRequestCount(fixture.adapter) > warmRequests
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	pending, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("inspect pending attention after rollback re-drive: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("child attention pending after rollback re-drive = %v, want none", pending)
	}
	if got := supervisionRequestCount(fixture.adapter); got != warmRequests+1 {
		t.Fatalf("provider requests = %d, want warm plus one attention-drive turn", got)
	}
}
