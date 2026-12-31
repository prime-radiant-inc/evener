package agent

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
)

func TestDelegateOutcomeJobStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome delegatestore.OutcomeStatus
		want    jobstore.Status
	}{
		{delegatestore.OutcomeCompleted, jobstore.StatusCompleted},
		{delegatestore.OutcomeCancelled, jobstore.StatusCancelled},
		{delegatestore.OutcomeStopped, jobstore.StatusStopped},
		{delegatestore.OutcomeExhausted, jobstore.StatusExhausted},
		{delegatestore.OutcomeFailed, jobstore.StatusFailed},
		{"unknown", jobstore.StatusFailed},
	} {
		if got := delegateOutcomeJobStatus(tc.outcome); got != tc.want {
			t.Errorf("delegateOutcomeJobStatus(%q) = %q, want %q", tc.outcome, got, tc.want)
		}
	}
}

func TestPopulateDelegateSendResult(t *testing.T) {
	t.Parallel()
	// Nil result is a no-op.
	populateDelegateSendResult(nil, delegatestore.TerminalPacket{})
	// Full packet populates all fields.
	resumable := false
	valid := true
	metadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Task:                "inspect",
		Description:         "desc",
		AgentType:           "general",
		RequestedModel:      "gpt-5.2",
		ResolvedProfileID:   "openai",
		ResolvedModel:       "gpt-5.2",
		ReasoningEffort:     "high",
		RunStartedAt:        "2026-01-01T00:00:00Z",
		RunEndedAt:          "2026-01-01T00:10:00Z",
		LatestActivityAt:    "2026-01-01T00:09:00Z",
		CumulativeUsage:     &schema.CumulativeUsage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150},
		Worktree:            &delegateTerminalWorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 2, Dirty: true},
		ExhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		ExhaustionLimit:     5,
		ExhaustionResumable: &resumable,
	})
	packet := delegatestore.TerminalPacket{
		Kind:                   delegatestore.PacketReported,
		Message:                json.RawMessage(`"output text"`),
		StructuredResult:       json.RawMessage(`{"ok":true}`),
		StructuredResultValid:  &valid,
		StructuredResultReason: "validated",
		Warnings:               []string{"w1", "w2"},
		Metadata:               metadata,
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Task != "inspect" || result.Description != "desc" || result.AgentType != "general" {
		t.Fatalf("task/desc/agent = %q/%q/%q", result.Task, result.Description, result.AgentType)
	}
	if result.RequestedModel != "gpt-5.2" || result.ResolvedProfileID != "openai" || result.ResolvedModel != "gpt-5.2" {
		t.Fatalf("model fields = %q/%q/%q", result.RequestedModel, result.ResolvedProfileID, result.ResolvedModel)
	}
	if result.ReasoningEffort != "high" {
		t.Errorf("reasoningEffort = %q", result.ReasoningEffort)
	}
	if result.RunStartedAt != "2026-01-01T00:00:00Z" || result.RunEndedAt != "2026-01-01T00:10:00Z" {
		t.Errorf("run timestamps = %q/%q", result.RunStartedAt, result.RunEndedAt)
	}
	if result.Output != "output text" {
		t.Errorf("output = %q", result.Output)
	}
	if result.StructuredResultValidSet != true || !result.StructuredResultValid {
		t.Errorf("structuredValid = %v/%v", result.StructuredResultValidSet, result.StructuredResultValid)
	}
	if result.StructuredResultReason != "validated" {
		t.Errorf("structuredResultReason = %q", result.StructuredResultReason)
	}
	if len(result.Warnings) != 2 || result.Warnings[0] != "w1" {
		t.Errorf("warnings = %v", result.Warnings)
	}
	if result.CumulativeUsage == nil || result.CumulativeUsage.InputTokens != 100 {
		t.Errorf("cumulativeUsage = %+v", result.CumulativeUsage)
	}
	if result.Worktree == nil || result.Worktree.Path != "/wt" || result.Worktree.Ahead != 2 {
		t.Errorf("worktree = %+v", result.Worktree)
	}
	// Exhaustion fields are populated by delegatePreparedFinish only for
	// non-reported (exhausted) packets; for PacketReported the finish
	// returns before the exhaustion branch, so they stay zero here.
	// Status should be Completed for a reported packet.
	if result.Status != jobstore.StatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
}

func TestPopulateDelegateSendResult_InvalidMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketTerminalError,
		Metadata: json.RawMessage(`{invalid`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	// With invalid metadata, metadata-derived fields stay zero.
	if result.Task != "" || result.Worktree != nil {
		t.Fatalf("invalid metadata should leave fields empty: task=%q worktree=%v", result.Task, result.Worktree)
	}
	// Status should be Failed for terminal error.
	if result.Status != jobstore.StatusFailed {
		t.Errorf("status = %q, want failed", result.Status)
	}
}

func TestPopulateDelegateSendResult_NoMetadata(t *testing.T) {
	t.Parallel()
	// Packet with no metadata: finish comes from delegatePreparedFinish with
	// default outcome.
	packet := delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketReported,
		Message: json.RawMessage(`"done"`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Status != jobstore.StatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
	if result.Output != "done" {
		t.Errorf("output = %q", result.Output)
	}
}

func TestPopulateDelegateSendResult_StructuredResultOnly(t *testing.T) {
	t.Parallel()
	// StructuredResult present but StructuredResultValid nil.
	packet := delegatestore.TerminalPacket{
		Kind:             delegatestore.PacketReported,
		StructuredResult: json.RawMessage(`{"result":"data"}`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if !result.StructuredResultValidSet {
		t.Error("StructuredResultValidSet should be true when StructuredResult is present")
	}
	if result.StructuredResultValid {
		t.Error("StructuredResultValid should be false (default) when packet value is nil")
	}
}

func TestCovDescriptorProvenance(t *testing.T) {
	t.Parallel()
	// nil provenance — returns nil (Clone nil-safety).
	desc := delegatestore.Descriptor{}
	if descriptorProvenance(desc) != nil {
		t.Fatal("nil provenance should return nil")
	}

	// Non-nil provenance — returns a deep clone of every mutable field.
	desc.Provenance = &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	got := descriptorProvenance(desc)
	if got == nil || !reflect.DeepEqual(got, desc.Provenance) {
		t.Fatalf("cloned provenance = %#v, want %#v", got, desc.Provenance)
	}
	got.WatchKeys[0].WatchID = "watch_mutated"
	got.Chain[0].DeliveryID = "delivery_mutated"
	got.ChainTruncated = false
	if desc.Provenance.WatchKeys[0].WatchID != "watch_original" || desc.Provenance.Chain[0].DeliveryID != "delivery_original" || !desc.Provenance.ChainTruncated {
		t.Fatalf("mutating cloned provenance changed descriptor: %#v", desc.Provenance)
	}
}

// TestCovEmitDelegateUpdate_WithRows covers forwarding a stable update
// to the root callback when the delegate owner runtime is not resident.
func TestCovEmitDelegateUpdate_WithRows(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 20, 30, 0, 0, time.UTC)
	var forwarded []events.SessionEvent
	s := &Session{
		clock:              agenttest.NewFakeClockAt(now),
		delegateController: &delegateTreeController{rootSessionID: "root-session"},
		cfg: SessionConfig{spawn: spawnConfig{
			descendantEvent: func(event events.SessionEvent) { forwarded = append(forwarded, event) },
		}},
	}
	originalProvenance := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "wg_1"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
	}
	s.emitDelegateUpdate(delegateUpdatePlan{
		rows: []delegateSnapshot{
			{
				id:        "dlg_remote",
				lifecycle: delegateLifecycleIdle,
				phase:     delegatestore.PhaseClosed,
				resumable: true,
				revision:  9,
				lastOutcome: &delegatestore.Outcome{
					Status: delegatestore.OutcomeCompleted,
					Reason: "reported_result",
				},
				descriptor: delegatestore.Descriptor{
					OwnerSessionID:    "owner-remote",
					ChildSessionID:    "child-remote",
					TranscriptRef:     "local:child-remote",
					Task:              "inspect remote state",
					Description:       "remote delegate",
					AgentType:         "reviewer",
					ResolvedProfileID: "openai",
					ResolvedModel:     "gpt-5",
					Provenance:        originalProvenance,
				},
			},
		},
	})
	if len(forwarded) != 1 {
		t.Fatalf("forwarded events = %d, want 1", len(forwarded))
	}
	event := forwarded[0]
	if event.Kind != events.EventDelegateUpdated || event.SessionID != "owner-remote" || !event.Timestamp.Equal(now) {
		t.Fatalf("forwarded envelope = kind:%q session:%q timestamp:%v", event.Kind, event.SessionID, event.Timestamp)
	}
	wantData := events.DelegateUpdatedData{
		DelegateID: "dlg_remote", OwnerSessionID: "owner-remote", RootSessionID: "root-session",
		ChildSessionID: "child-remote", ChildRef: "local:child-remote", TranscriptRef: "local:child-remote", Type: "delegate",
		Lifecycle: "idle", Phase: "closed", Status: "idle", Outcome: "completed", Reason: "reported_result",
		Terminal: true, Resumable: true, ProjectionRevision: 9, Task: "inspect remote state",
		Description: "remote delegate", AgentType: "reviewer", ResolvedProfileID: "openai", ResolvedModel: "gpt-5", Model: "gpt-5",
	}
	gotData, ok := event.Data.(events.DelegateUpdatedData)
	if !ok || !reflect.DeepEqual(gotData, wantData) {
		t.Fatalf("forwarded data = %#v (%T), want %#v", event.Data, event.Data, wantData)
	}
	if event.Provenance == originalProvenance || !reflect.DeepEqual(event.Provenance, originalProvenance) {
		t.Fatalf("forwarded provenance = %#v, want independent clone of %#v", event.Provenance, originalProvenance)
	}
	event.Provenance.WatchKeys[0].WatchID = "mutated"
	event.Provenance.Chain[0].DeliveryID = "mutated"
	if originalProvenance.WatchKeys[0].WatchID != "watch_1" || originalProvenance.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("forwarded provenance shares storage with descriptor: %#v", originalProvenance)
	}
}
