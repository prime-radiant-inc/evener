package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/llm"
)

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
	if busy.reason != delegateBusyConcurrentSend {
		t.Fatalf("live steer with positive max_wait_ms reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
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
		if busy.reason != delegateBusyFinalizing {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyFinalizing)
		}
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.guidance(), busy.retryAfter)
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
		if busy := busyErrorOf(t, err); busy.reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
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
		if busy := busyErrorOf(t, outcome.result.Err); busy.reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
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
		if busy := busyErrorOf(t, err); busy.reason != delegateBusyStopping {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyStopping)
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
		if busy.reason != delegateBusyReclaiming {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyReclaiming)
		}
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.guidance(), busy.retryAfter)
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
		if busy.reason != delegateBusyNotResumable {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyNotResumable)
		}
		if busy.guidance() != delegateBusyDoNotRetry || busy.retryAfter != 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want no retry", busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("running delegate is a delayed retry", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerRunning(t, c, "dlg_target", "")
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyConcurrentSend || busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want concurrent_send delayed retry", busy.reason, busy.guidance(), busy.retryAfter)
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
		if busy.reason != delegateBusyLaneHandoff || busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want lane_handoff delayed retry", busy.reason, busy.guidance(), busy.retryAfter)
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
		if busy.reason != delegateBusyClosing || busy.guidance() != delegateBusyDoNotRetry {
			t.Fatalf("reason = %q guidance = %v, want closing with no retry", busy.reason, busy.guidance())
		}
	})
}

func TestWithBusyReasonTypesOnlyUntypedBusy(t *testing.T) {
	t.Parallel()
	if busy := busyErrorOf(t, withBusyReason(errDelegateTargetBusy)); busy.reason != delegateBusyConcurrentSend {
		t.Fatalf("untyped busy reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
	}
	stopping := busyBecause(delegateBusyStopping)
	if busy := busyErrorOf(t, withBusyReason(stopping)); busy.reason != delegateBusyStopping {
		t.Fatalf("typed busy reason = %q, want it kept", busy.reason)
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
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want a delayed retry", reason, busy.guidance(), busy.retryAfter)
		}
	}
	finalizing := busyErrorOf(t, finalizationOutwaited())
	if finalizing.guidance() != delegateBusyRetryShortly || finalizing.retryAfter <= 0 {
		t.Fatalf("finalizing guidance = %v retryAfter = %v, want a delayed retry", finalizing.guidance(), finalizing.retryAfter)
	}
	for _, reason := range []delegateBusyReason{delegateBusyClosing, delegateBusyNotResumable} {
		busy := busyErrorOf(t, busyBecause(reason))
		if busy.guidance() != delegateBusyDoNotRetry || busy.retryAfter != 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want no retry", reason, busy.guidance(), busy.retryAfter)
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
		delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 1}, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", endedAt, delegateDeliveryID(id, 1), &packet),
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
