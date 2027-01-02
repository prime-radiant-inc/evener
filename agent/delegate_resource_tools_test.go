package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/identifier"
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
	if err := s.jobManager.Store().Append(jobstore.Event{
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

func seedStableToolShell(t *testing.T, jm *jobmgr.Manager, id string, startedAt time.Time, status jobstore.Status) {
	t.Helper()
	if err := jm.Store().Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: startedAt, JobID: id, Type: jobstore.JobShell,
		OwnerSessionID: jm.SessionID(), VisibleToSession: jm.SessionID(), Command: "echo stable", Description: "stable shell", StartedAt: &startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if status != jobstore.StatusRunning {
		endedAt := startedAt.Add(time.Second)
		if err := jm.Store().Append(jobstore.Event{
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
	sessionDir := jobmgr.JobsDir(stateDir, sessionID)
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
	deliveryID := delegateDeliveryID(id, 1)
	finished := delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 1}, finish.outcome, finish.disposition, finish.reason, finish.endedAt, deliveryID, finish.packet)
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
	path := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "delegates.jsonl")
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
	rootJM     *jobmgr.Manager
	childJM    *jobmgr.Manager
	grandJM    *jobmgr.Manager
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
	if got := tree.child.peekNotifications(); got != 0 {
		t.Fatalf("direct owner retained %d legacy shell notifications", got)
	}

	retryTree := newDelegateShellTree(t)
	retryTree.child.sessionCtx = t.Context()
	run, err := retryTree.childJM.NewDelayedShell(jobmgr.ShellSpec{Command: "true", Description: "retry direct owner arm"})
	if err != nil {
		t.Fatal(err)
	}
	if err := retryTree.childJM.CommitDelayedShell(run); err != nil {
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
	if err := retryTree.childJM.Finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, injected) {
		t.Fatalf("first shell finalization error = %v, want %v", err, injected)
	}
	pendingRecord := loadStableShellRecord(t, retryTree.childJM, jobID)
	if pendingRecord.NotifyState != jobstore.NotifyPending || pendingRecord.TerminalGen == "" {
		t.Fatalf("failed shell arm = %+v, want pending with a terminal generation", pendingRecord)
	}
	pendingRun, _, _ := retryTree.childJM.RecordForRead(jobID)
	running := pendingRun != nil
	retryTree.child.laneEvidenceMu.Lock()
	jobs := retryTree.child.laneEvidenceJobs
	retryTree.child.laneEvidenceMu.Unlock()
	if !running || jobs != 1 {
		t.Fatalf("failed shell arm: running=%t held jobs=%d, want true/1", running, jobs)
	}
	// The ancestor goes away after the owner arms the wake, before the
	// manager forwards the acknowledgement. The direct owner stays live.
	retryTree.childJM.SetTestHooks(jobmgr.TestHooks{AfterStableAttentionArm: func(string) {
		lease := delegateLease{delegateID: "dlg_child", generation: 1}
		retryTree.childJM.BindDelegateParent(retryTree.controller, lease.delegateID, retryTree.controller.shellAdmission(lease), nil, retryTree.child.stableJobBinding())
	}})
	finishDelegateShell(t, retryTree.childJM, jobID)
	retryStored := loadStableShellRecord(t, retryTree.childJM, jobID)
	retryAttentionID := job.ShellAttentionID(jobID, pendingRecord.TerminalGen)
	entries := countAttentionEntries(t, transcriptPath(retryTree.controller.stateDir, retryTree.child.ID()), retryAttentionID)
	if retryStored.NotifyState != jobstore.NotifyDelivered || retryStored.TerminalGen != pendingRecord.TerminalGen || entries != 1 || retryTree.child.peekNotifications() != 0 {
		t.Fatalf("retried shell = %+v, entries=%d, want one direct delivery of %s", retryStored, entries, retryAttentionID)
	}
	if ancestor := loadStableShellRecord(t, retryTree.rootJM, jobID); ancestor.NotifyState != jobstore.NotifyPending {
		t.Fatalf("detached ancestor got acknowledgement: %+v", ancestor)
	}
	retryTree.child.laneEvidenceMu.Lock()
	jobs, stop := retryTree.child.laneEvidenceJobs, retryTree.child.laneEvidenceStop
	retryTree.child.laneEvidenceMu.Unlock()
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
	if got := tree.child.peekNotifications(); got != 0 {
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
	run, _, _ := tree.grandJM.RecordForRead(rec.JobID)
	tree.grandJM.SetShellSignal(run, func() { signals.Add(1) })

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
	run, _, _ := tree.childJM.RecordForRead(rec.JobID)
	tree.childJM.SetShellSignal(run, func() { signals.Add(1) })
	output := run.Output
	if _, err := tree.childJM.AppendJobOutput(rec.JobID, output, []byte("stable shell output\n")); err != nil {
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
	text, _, _, err := ownerJM.ReadOutput(rec.JobID, 1024)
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
	run, _, _ := tree.childJM.RecordForRead(rec.JobID)
	if err := run.Output.Close(); err != nil {
		t.Fatalf("close crashed shell output: %v", err)
	}
	if err := tree.childJM.CloseStoreOnly(); err != nil {
		t.Fatalf("close crashed shell store: %v", err)
	}

	plan := delegateShellRepairPlan{
		delegateID:    "dlg_child",
		storePath:     filepath.Join(jobmgr.JobsDir(tree.controller.stateDir, tree.child.ID()), "jobs.jsonl"),
		runningJobIDs: []string{rec.JobID},
	}
	for i := range 2 {
		if err := executeDelegateShellRepair(plan, time.Unix(200+int64(i), 0).UTC()); err != nil {
			t.Fatalf("restart shell repair %d: %v", i+1, err)
		}
	}

	restoredJM, err := jobmgr.NewNoSync(tree.controller.stateDir, tree.child.ID(), tree.child.enqueueJobNotificationAndNotify)
	if err != nil {
		t.Fatalf("reopen child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.CloseStoreOnly() })
	restoredJM.TestSetWatchTree(tree.controller)
	tree.child.jobManager = restoredJM
	bindDelegateActivity(tree.child, tree.controller, delegateLease{delegateID: "dlg_child", generation: 1})
	if err := restoredJM.RecoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recover forwarded terminal shell: %v", err)
	}
	if err := restoredJM.ArmPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm repaired shell completion: %v", err)
	}
	if err := restoredJM.RecoverForwardedPendingNotifications(); err != nil {
		t.Fatalf("recover forwarded shell attention: %v", err)
	}

	events, err := restoredJM.Store().LoadEvents()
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
	if got := tree.child.peekNotifications(); got != 0 {
		t.Fatalf("repaired shell queued %d legacy notification tokens", got)
	}
	forwarded := loadStableShellRecord(t, tree.rootJM, rec.JobID)
	if !forwarded.Status.IsTerminal() || forwarded.TerminalGen == "" {
		t.Fatalf("ancestor repaired shell visibility = %+v, want terminal generation", forwarded)
	}
}

func TestDelegateShell_ColdRestartRearmsExactCompletionAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	childJM, err := jobmgr.NewNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("open cold child job manager: %v", err)
	}
	childJM.BindDelegateParent(nil, fixture.delegateID, nil, nil, nil)
	childJM.SetTestHooks(jobmgr.TestHooks{Now: func() time.Time { return time.Unix(300, 0).UTC() }})
	run, err := childJM.NewDelayedShell(jobmgr.ShellSpec{Command: "true", Description: "cold shell attention"})
	if err == nil {
		err = childJM.CommitDelayedShell(run)
	}
	var rec *jobstore.JobRecord
	if run != nil {
		rec = run.Rec
	}
	if err != nil {
		_ = childJM.CloseStoreOnly()
		t.Fatalf("create cold stable shell: %v", err)
	}
	code := 0
	if err := childJM.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		_ = childJM.CloseStoreOnly()
		t.Fatalf("finish cold stable shell: %v", err)
	}
	if err := childJM.CloseStoreOnly(); err != nil {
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
	restoredJM, err := jobmgr.NewNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("reopen cold child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.CloseStoreOnly() })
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

	newManager := func(sessionID string) *jobmgr.Manager {
		jm, err := jobmgr.NewNoSync(controller.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("new job manager %s: %v", sessionID, err)
		}
		jm.SetTestHooks(jobmgr.TestHooks{
			Now: func() time.Time { return time.Unix(100, 0).UTC() },
			NewJobID: func(string) (string, error) {
				return "job_" + strings.ReplaceAll(sessionID, "-", "_"), nil
			},
		})
		jm.TestSetWatchTree(controller)
		return jm
	}
	rootJM := newManager("root-session")
	childJM := newManager("child-dlg_child")
	grandJM := newManager("child-dlg_grandchild")
	root := &Session{
		id: "root-session", stateDir: controller.stateDir, jobManager: rootJM,
		sessionCtx:         t.Context(),
		delegateController: controller, delegateRootSessionID: "root-session",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	child := &Session{
		id: "child-dlg_child", stateDir: controller.stateDir, jobManager: childJM,
		sessionCtx:         t.Context(),
		delegateController: controller, delegateRootSessionID: "root-session", owningDelegateID: "dlg_child",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	grandchild := &Session{
		id: "child-dlg_grandchild", stateDir: controller.stateDir, jobManager: grandJM,
		sessionCtx:         t.Context(),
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
	rootJM.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotificationAndNotify
	}})
	childJM.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return child.enqueueJobNotificationAndNotify
	}})
	grandJM.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return grandchild.enqueueJobNotificationAndNotify
	}})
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
		for _, jm := range []*jobmgr.Manager{grandJM, childJM, rootJM} {
			runs := jm.TestSnapshot().Runs
			ids := make([]string, 0, len(runs))
			for id := range runs {
				ids = append(ids, id)
			}
			for _, id := range ids {
				code := 0
				_ = jm.Finalize(id, jobstore.StatusCompleted, "test_cleanup", &code)
			}
		}
		_ = grandJM.CloseStoreOnly()
		_ = childJM.CloseStoreOnly()
		_ = rootJM.CloseStoreOnly()
	})
	return tree
}

func createDelegateShell(t *testing.T, jm *jobmgr.Manager, description string) *jobstore.JobRecord {
	t.Helper()
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create stable delegate shell: %v", err)
	}
	return rec
}

func finishDelegateShell(t *testing.T, jm *jobmgr.Manager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.Finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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

func loadStableShellRecord(t *testing.T, jm *jobmgr.Manager, jobID string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.LoadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load shell records: %v", err)
	}
	if rec == nil {
		t.Fatalf("shell record %q missing", jobID)
	}
	return rec
}
