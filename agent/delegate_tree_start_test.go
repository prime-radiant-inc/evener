package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
)

// ---------------------------------------------------------------------------
// delegateControllerRunStartedEvent
// ---------------------------------------------------------------------------

func TestDelegateControllerRunStartedEvent(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	event := delegateControllerRunStartedEvent("dlg_1", 5, delegatestore.TriggerAttention, now)
	if event.Kind != delegatestore.EventDelegateRunStarted {
		t.Fatalf("kind = %v", event.Kind)
	}
	if event.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", event.DelegateID)
	}
	if event.RunStarted == nil {
		t.Fatalf("expected RunStarted")
	}
	if event.RunStarted.Generation != 5 {
		t.Fatalf("generation = %d", event.RunStarted.Generation)
	}
	if event.RunStarted.Trigger != delegatestore.TriggerAttention {
		t.Fatalf("trigger = %v", event.RunStarted.Trigger)
	}
	if !event.RunStarted.StartedAt.Equal(now) {
		t.Fatalf("startedAt = %v", event.RunStarted.StartedAt)
	}
}

// ---------------------------------------------------------------------------
// cloneDelegateStartDescriptor
// ---------------------------------------------------------------------------

func TestCloneDelegateStartDescriptor(t *testing.T) {
	t.Parallel()
	t.Run("basic", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			Task:       "do something",
			AgentType:  "default",
			Resumable:  true,
			WorkingDir: "/path",
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Task != "do something" || clone.AgentType != "default" {
			t.Fatalf("clone fields wrong: %+v", clone)
		}
	})
	t.Run("slices deep-copied", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			TaskTemplates:      []taskpkg.TaskTemplate{{Title: "t1"}},
			ToolNameCeiling:    []string{"tool1"},
			FrozenSkillNames:   []string{"skill1"},
			FrozenSkillBodies:  []string{"body1"},
			ResultSchema:       json.RawMessage(`{"type":"object"}`),
			ExplicitToolGrants: []string{"grant1"},
		}
		clone := cloneDelegateStartDescriptor(desc)
		// Modify original
		desc.TaskTemplates[0] = taskpkg.TaskTemplate{Title: "modified"}
		desc.ToolNameCeiling[0] = "modified"
		desc.FrozenSkillNames[0] = "modified"
		desc.FrozenSkillBodies[0] = "modified"
		desc.ExplicitToolGrants[0] = "modified"
		// Verify clone is unaffected
		if clone.TaskTemplates[0].Title != "t1" {
			t.Fatalf("TaskTemplates not deep-copied")
		}
		if clone.ToolNameCeiling[0] != "tool1" {
			t.Fatalf("ToolNameCeiling not deep-copied")
		}
		if clone.FrozenSkillNames[0] != "skill1" {
			t.Fatalf("FrozenSkillNames not deep-copied")
		}
		if clone.FrozenSkillBodies[0] != "body1" {
			t.Fatalf("FrozenSkillBodies not deep-copied")
		}
		if clone.ExplicitToolGrants[0] != "grant1" {
			t.Fatalf("ExplicitToolGrants not deep-copied")
		}
	})
	t.Run("sandbox deep-copied", func(t *testing.T) {
		network := true
		desc := delegatestore.Descriptor{
			Sandbox: &delegatestore.SandboxSnapshot{
				Network:            &network,
				DenylistAdd:        []string{"x"},
				DenylistRemove:     []string{"y"},
				ExtraWritableRoots: []string{"/w"},
				ExtraReadRoots:     []string{"/r"},
			},
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Sandbox == nil {
			t.Fatalf("expected sandbox to be cloned")
		}
		if clone.Sandbox.Network == nil {
			t.Fatalf("expected network to be cloned")
		}
		// Modify original
		desc.Sandbox.DenylistAdd[0] = "modified"
		*desc.Sandbox.Network = false
		// Verify clone is unaffected
		if clone.Sandbox.DenylistAdd[0] != "x" {
			t.Fatalf("DenylistAdd not deep-copied")
		}
		if *clone.Sandbox.Network != true {
			t.Fatalf("Network not deep-copied")
		}
	})
	t.Run("nil sandbox", func(t *testing.T) {
		desc := delegatestore.Descriptor{}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Sandbox != nil {
			t.Fatalf("expected nil sandbox preserved")
		}
	})
	t.Run("provenance cloned", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			Provenance: &provenance.Causal{ChainTruncated: true},
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Provenance == nil {
			t.Fatalf("expected provenance to be cloned")
		}
		if !clone.Provenance.ChainTruncated {
			t.Fatalf("expected ChainTruncated to be preserved")
		}
	})
}

func TestDelegateControllerCreatedAppendFailurePublishesNothing(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	beforeBytes := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	commit, err := c.CommitStart(reservation)
	if err == nil {
		t.Fatal("CommitStart succeeded after store close")
	}
	if len(commit.plan.rows) != 0 {
		t.Fatalf("failed commit published plan %#v", commit.plan)
	}
	if len(c.durable) != 0 || len(c.live) != 0 {
		t.Fatalf("failed create published durable=%#v live=%#v", c.durable, c.live)
	}
	if turns, drives := c.capacityInUse(); turns != 0 || drives != 0 {
		t.Fatalf("capacity after failed create = (%d, %d), want zero", turns, drives)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("bytes changed after failed create:\n got %q\nwant %q", got, beforeBytes)
	}
}

func TestDelegateControllerRunStartedAppendFailureDoesNotInstallBinding(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	beforeBytes := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	commit, err := c.CommitStart(reservation)
	if err == nil {
		t.Fatal("CommitStart succeeded after store close")
	}
	if len(commit.plan.rows) != 0 {
		t.Fatalf("failed run start published plan %#v", commit.plan)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Generation != 0 || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("aggregate after failed run start = %#v", aggregate)
	}
	if live := c.live["dlg_target"]; live != nil && live.binding != nil {
		t.Fatalf("binding installed after failed run start: %#v", live.binding)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after failed run start = %d, want zero", turns)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("bytes changed after failed run start:\n got %q\nwant %q", got, beforeBytes)
	}
}

func TestDelegateControllerCreateCommitIsOneAtomicBatch(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 2 || !bytes.Contains(lines[1], []byte(`"delegate_created"`)) || !bytes.Contains(lines[1], []byte(`"delegate_run_started"`)) {
		t.Fatalf("create commit is not one created+run-started batch:\n%s", raw)
	}
	if row := started.plan.rows[0]; row.id != reservation.delegateID || row.lifecycle != delegateLifecycleRunning || row.revision != 2 || row.transcriptRef != reservation.descriptor.TranscriptRef {
		t.Fatalf("create commit plan = %#v", row)
	}
	live := c.live[reservation.delegateID]
	if live == nil || live.binding == nil || live.binding.Lease() != started.lease || live.binding.Runtime() != nil || live.binding.Ready() {
		t.Fatalf("create commit live state = %#v, want exact non-launched binding", live)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("create commit capacity = (%d,%d), want (1,0)", turns, drives)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	if !reflect.DeepEqual(folded, c.durable) {
		t.Fatalf("create commit fold differs from c.durable:\n got %#v\nwant %#v", folded, c.durable)
	}
}

func commitUnattachedDelegateStart(t *testing.T, c *delegateTreeController, id string) delegateStartCommit {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), id)
	if err != nil {
		t.Fatalf("reserve %s start: %v", id, err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("commit %s start: %v", id, err)
	}
	return started
}

func TestDelegateControllerCommittedUnreadyStartAdmitsOnlyStopOrFinish(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitUnattachedDelegateStart(t, c, "dlg_target")
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest unready error = %v, want busy", err)
	}
	if err := c.BeginTool(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginTool unready error = %v, want busy", err)
	}
	runtime := &Session{}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest before input error = %v, want busy", err)
	}
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeStopped, reason: "stopped_before_launch"})
	if err != nil {
		t.Fatalf("FinishGeneration exact unready lease: %v", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finish plan = %#v, want idle stopped", row)
	}
}

func TestDelegateControllerExactFinishSettlesStoppingGeneration(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitUnattachedDelegateStart(t, c, "dlg_target")
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID: "dlg_target",
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
			TargetDelegateID: "dlg_target",
		},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append stop request: %v", err)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest while stopping error = %v, want busy", err)
	}
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "cancelled"})
	if err != nil {
		t.Fatalf("FinishGeneration stopping exact lease: %v", err)
	}
	row := plan.updates[0].rows[0]
	if row.phase != delegatestore.PhaseStopping || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped || row.lastOutcome.Reason != "stopped_by_parent" {
		t.Fatalf("stopping finish plan = %#v", row)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after stopping finish = %d, want zero", turns)
	}
}

func TestDelegateControllerAdmitStartInputSuccessMarksReady(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	calls := 0
	plan, err := c.AdmitStartInput(started.lease, func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	if calls != 1 {
		t.Fatalf("input admission calls = %d, want 1", calls)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleRunning {
		t.Fatalf("successful input plan = %#v, want running", row)
	}
	if _, err := completeDelegateModelRequest(c, started.lease); err != nil {
		t.Fatalf("BeginModelRequest ready start: %v", err)
	}
	if err := c.BeginTool(started.lease); err != nil {
		t.Fatalf("BeginTool ready start: %v", err)
	}
}

func TestDelegateControllerStartInputClaimStopWinsBeforeCompletion(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	claim, err := c.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput: %v", err)
	}
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	plans, err := c.CompleteStartInput(claim, true, delegateFinish{})
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("CompleteStartInput after stop error = %v, want target busy", err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("CompleteStartInput after stop plans = %#v, want stopped update", plans)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("input-claim stop aggregate = %#v, want durably stopped generation", aggregate)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("input-claim stop live state = %#v, want released binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("input-claim stop retained capacity = %d, want zero", turns)
	}
}

func TestDelegateControllerRuntimeAttachmentIsOneToOne(t *testing.T) {
	t.Run("retained runtime is not replaced", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		first, retained := commitAttachedDelegateControllerStart(t, c, "dlg_target")
		if _, err := c.AdmitStartInput(first.lease, func() error { return nil }); err != nil {
			t.Fatalf("AdmitStartInput: %v", err)
		}
		if _, err := c.FinishGeneration(first.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
			t.Fatalf("FinishGeneration: %v", err)
		}
		reportFinalizeTailDone(t, c, first.lease, retained)

		second := commitUnattachedDelegateStart(t, c, "dlg_target")
		if err := c.AttachRuntime(second.lease, &Session{}); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("AttachRuntime replacement error = %v, want busy", err)
		}
		live := c.live["dlg_target"]
		if live.runtime != retained || live.binding == nil || live.binding.Runtime() != nil {
			t.Fatalf("live state after rejected replacement = %#v, want retained runtime and unattached binding", live)
		}
		if err := c.AttachRuntime(second.lease, retained); err != nil {
			t.Fatalf("AttachRuntime exact retained runtime: %v", err)
		}
	})

	t.Run("one runtime cannot attach to two delegates", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 2, 1)
		seedDelegateControllerIdle(t, c, "dlg_first", "")
		seedDelegateControllerIdle(t, c, "dlg_second", "")
		first := commitUnattachedDelegateStart(t, c, "dlg_first")
		second := commitUnattachedDelegateStart(t, c, "dlg_second")

		runtime := &Session{}
		if err := c.AttachRuntime(first.lease, runtime); err != nil {
			t.Fatalf("AttachRuntime first: %v", err)
		}
		if err := c.AttachRuntime(second.lease, runtime); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("AttachRuntime second owner error = %v, want busy", err)
		}
		if live := c.live["dlg_second"]; live.runtime != nil || live.binding == nil || live.binding.Runtime() != nil {
			t.Fatalf("second live state after rejected attachment = %#v", live)
		}
	})

	t.Run("ambiguous resident ownership is rejected", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 2, 1)
		seedDelegateControllerIdle(t, c, "dlg_first", "")
		seedDelegateControllerIdle(t, c, "dlg_second", "")
		runtime := &Session{}
		c.mu.Lock()
		c.live["dlg_first"] = &delegateLiveState{runtime: runtime}
		c.live["dlg_second"] = &delegateLiveState{runtime: runtime}
		c.mu.Unlock()

		reservation, err := c.ReserveAttention(runtime, "attention-exact")
		if reservation != nil {
			_ = c.AbortStart(reservation)
		}
		if !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("ReserveAttention ambiguous owner error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerReserveAttentionRequiresResidentRuntime(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	if _, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	reportFinalizeTailDone(t, c, started.lease, runtime)

	if _, err := c.ReserveAttention(&Session{}, "attention-1"); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("ReserveAttention foreign runtime error = %v, want exact-runtime rejection", err)
	}
	if _, err := c.ReserveAttention(runtime, ""); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention empty ID error = %v, want busy", err)
	}
	// ReserveAttention admits only a row the durable queue holds unheld.
	c.mu.Lock()
	_, err := c.appendLocked(attentionQueuedEvent("dlg_target", "attention-1", true))
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("queue attention-1: %v", err)
	}
	reservation, err := c.ReserveAttention(runtime, "attention-1")
	if err != nil {
		t.Fatalf("ReserveAttention exact runtime: %v", err)
	}
	if turns, drives := c.capacityInUse(); turns != 0 || drives != 1 {
		t.Fatalf("attention capacity = (%d, %d), want (0, 1)", turns, drives)
	}
	// Option 2 commits straight from the durable queue row: a start no longer
	// has to prepare or consume the trigger in the transcript first.
	attention, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart attention: %v", err)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.Trigger != delegatestore.TriggerAttention || aggregate.Generation != 2 {
		t.Fatalf("attention aggregate = %#v, want generation 2 attention", aggregate)
	}
	live := c.live["dlg_target"]
	if live.binding == nil || live.binding.Runtime() != runtime || !live.binding.Ready() {
		t.Fatalf("attention binding = %#v, want exact ready resident runtime", live.binding)
	}
	if _, err := completeDelegateModelRequest(c, attention.lease); err != nil {
		t.Fatalf("BeginModelRequest attention: %v", err)
	}
}

func TestDelegateControllerReservationReceiptCannotRedirectCommit(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	descriptor := delegateControllerCreateDescriptor()
	loopDetection := false
	descriptor.TaskTemplates = []taskpkg.TaskTemplate{{Title: "frozen", Prompt: "frozen prompt", ReasoningEffort: "high", Type: "verify", Insert: "parent_tasks"}}
	descriptor.ToolNameCeiling = []string{"communicate"}
	descriptor.ResultSchema = json.RawMessage(`{"type":"object"}`)
	descriptor.Config = schema.ConfigSnapshot{
		ToolOutputLimits:       map[string]schema.ToolOutputLimit{"read_file": {MaxChars: 111}},
		AgentName:              "controller-agent",
		ReasoningEffort:        "high",
		ModelFallbacks:         []string{"openai/frozen"},
		ShareTasksWithChildren: true,
		EnableLoopDetection:    &loopDetection,
	}
	descriptor.SharedTaskStoreOwnerSessionID = "root-session"
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), descriptor)
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	wantID := reservation.delegateID
	wantTranscriptRef := reservation.descriptor.TranscriptRef
	wantWorkingDir := reservation.descriptor.WorkingDir
	wantTask := reservation.descriptor.Task
	wantTaskTemplates := append([]taskpkg.TaskTemplate(nil), reservation.descriptor.TaskTemplates...)
	wantSchema := append(json.RawMessage(nil), reservation.descriptor.ResultSchema...)
	wantConfig := reservation.descriptor.Config.Clone()
	wantSharedTaskStoreOwner := reservation.descriptor.SharedTaskStoreOwnerSessionID
	wantTranscriptPath := reservation.transcriptPath
	wantWorktreePath := reservation.worktreePath

	forged := *reservation
	if err := c.AbortStart(&forged); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("AbortStart copied receipt error = %v, want busy", err)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("capacity after forged abort = (%d,%d), want (1,0)", turns, drives)
	}

	descriptor.ToolNameCeiling[0] = "caller-mutated"
	descriptor.TaskTemplates[0].Prompt = "caller-mutated"
	descriptor.Config.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 999}
	descriptor.Config.ModelFallbacks[0] = "openai/caller-mutated"
	*descriptor.Config.EnableLoopDetection = true
	reservation.delegateID = "dlg_redirected"
	reservation.descriptor.Task = "redirected task"
	reservation.descriptor.TaskTemplates[0].Prompt = "receipt-mutated"
	reservation.descriptor.ToolNameCeiling[0] = "receipt-mutated"
	reservation.descriptor.TranscriptRef = "local:redirected"
	reservation.descriptor.WorkingDir = filepath.Join(t.TempDir(), "redirected")
	reservation.descriptor.ResultSchema = json.RawMessage(`{"type":"number"}`)
	reservation.descriptor.Config.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 777}
	reservation.descriptor.Config.ModelFallbacks[0] = "openai/receipt-mutated"
	*reservation.descriptor.Config.EnableLoopDetection = true
	reservation.descriptor.SharedTaskStoreOwnerSessionID = "redirected-owner"
	reservation.transcriptPath = filepath.Join(t.TempDir(), "redirected.transcript.jsonl")
	reservation.worktreePath = filepath.Join(t.TempDir(), "redirected-worktree")

	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if started.lease.delegateID != wantID {
		t.Fatalf("committed delegate ID = %q, want reserved %q", started.lease.delegateID, wantID)
	}
	if started.ctx == nil || started.ctx.Err() != nil || started.transcriptPath != wantTranscriptPath || started.worktreePath != wantWorktreePath || started.descriptor.Task != wantTask || !reflect.DeepEqual(started.descriptor.TaskTemplates, wantTaskTemplates) || started.descriptor.TranscriptRef != wantTranscriptRef || started.descriptor.WorkingDir != wantWorkingDir || !bytes.Equal(started.descriptor.ResultSchema, wantSchema) || !reflect.DeepEqual(started.descriptor.Config, wantConfig) || started.descriptor.SharedTaskStoreOwnerSessionID != wantSharedTaskStoreOwner {
		t.Fatalf("committed construction outputs = %#v, want authoritative reserved descriptor and paths", started)
	}
	if c.durable["dlg_redirected"] != nil || c.live["dlg_redirected"] != nil {
		t.Fatalf("caller-mutated target became authoritative: durable=%#v live=%#v", c.durable["dlg_redirected"], c.live["dlg_redirected"])
	}
	aggregate := c.durable[wantID]
	if aggregate == nil {
		t.Fatalf("reserved delegate %q was not committed", wantID)
	}
	if got := aggregate.Descriptor; got.Task != wantTask || !reflect.DeepEqual(got.TaskTemplates, wantTaskTemplates) || got.TranscriptRef != wantTranscriptRef || got.WorkingDir != wantWorkingDir || !reflect.DeepEqual(got.ToolNameCeiling, []string{"communicate"}) || !bytes.Equal(got.ResultSchema, wantSchema) || !reflect.DeepEqual(got.Config, wantConfig) || got.SharedTaskStoreOwnerSessionID != wantSharedTaskStoreOwner {
		t.Fatalf("committed descriptor trusted caller mutation:\n got %#v\nwant task=%q transcript=%q working_dir=%q tools=[communicate] schema=%s", got, wantTask, wantTranscriptRef, wantWorkingDir, wantSchema)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("capacity after authoritative commit = (%d,%d), want (1,0)", turns, drives)
	}
}

// A recovered legacy owed generation whose identity a pre-queue journal never
// carried is queued in the same batch that commits its start. The journal then
// governs its later resolution, hold, or transient-failure retry even though
// the transcript still holds the old consumed marker.
func TestOwedLegacyCommitQueuesItsAttentionRowInTheStartBatch(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	path := transcriptPath(c.stateDir, "child-dlg_owed")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_owed", "att_legacy")
	appendColdConsumedClaim(t, path, "child-dlg_owed", "att_legacy", 1)
	owed, err := c.owedAttentionStartsFromTranscripts()
	if err != nil || len(owed) != 1 || owed[0].attentionID != "att_legacy" {
		t.Fatalf("owed starts = %#v (err %v), want the legacy claim", owed, err)
	}
	reservation, err := c.reserveOwedAttentionStart("dlg_owed", "att_legacy", 1)
	if err != nil {
		t.Fatalf("reserveOwedAttentionStart: %v", err)
	}
	c.mu.Lock()
	record, recordErr := c.reservationRecordLocked(reservation)
	queuesOnCommit := record != nil && record.queueAttentionOnCommit
	c.mu.Unlock()
	if recordErr != nil || !queuesOnCommit {
		t.Fatalf("owed reservation queues on commit = %t (%v), want the missing legacy row queued in the start batch", queuesOnCommit, recordErr)
	}
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	// Bootstrap's next step reconciles the queue with the transcripts. The
	// legacy consumed marker keeps the recovered row out of the transcript's
	// pending set, so the reconcile must preserve what the owed start queued.
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(owedAttentionPreserveSet(owed)); err != nil {
		t.Fatalf("reconcile after the owed commit: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, c, "dlg_owed")
	if len(rows) != 1 || rows[0].AttentionID != "att_legacy" || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after the owed commit = %#v, want the legacy row queued unheld", rows)
	}
	if !needsAttentionForTest(t, c, "dlg_owed") {
		t.Fatal("NeedsAttention = false, want the committed legacy row to be runnable")
	}

	// A first request that fails before settling keeps the row pending and
	// unheld, so the ordinary drive retries it.
	sess := &Session{delegateController: c, owningDelegateID: "dlg_owed"}
	sess.holdAcceptedTrigger("att_legacy")
	sess.settleUnpresentedDelegateTrigger(0, "", true)
	rows = pendingAttentionRowsForTest(t, c, "dlg_owed")
	if len(rows) != 1 || rows[0].AttentionID != "att_legacy" || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after a pre-settlement failure = %#v, want the legacy row unheld for retry", rows)
	}
}

// An owed identity the journal already carries is not queued a second time:
// the commit batch leaves the existing row as it was.
func TestOwedLegacyCommitDoesNotRequeueAPendingRow(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	c.mu.Lock()
	if _, err := c.appendLocked(attentionQueuedEvent("dlg_owed", "att_legacy", true)); err != nil {
		c.mu.Unlock()
		t.Fatalf("queue the existing legacy row: %v", err)
	}
	c.mu.Unlock()
	reservation, err := c.reserveOwedAttentionStart("dlg_owed", "att_legacy", 1)
	if err != nil {
		t.Fatalf("reserveOwedAttentionStart: %v", err)
	}
	c.mu.Lock()
	record, recordErr := c.reservationRecordLocked(reservation)
	queuesOnCommit := record != nil && record.queueAttentionOnCommit
	c.mu.Unlock()
	if recordErr != nil || queuesOnCommit {
		t.Fatalf("owed reservation queues on commit = %t (%v), want no duplicate event for a row the journal holds", queuesOnCommit, recordErr)
	}
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, "dlg_owed"); len(rows) != 1 || rows[0].AttentionID != "att_legacy" {
		t.Fatalf("pending rows after the owed commit = %#v, want the single existing row", rows)
	}
}

// The controller refuses a start from the moment FinishGeneration makes the
// delegate idle until the finished generation's runtime reports quiescence.
func TestDelegateControllerRefusesAStartUntilTheFinishedRuntimeQuiesces(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	assertStartRefused(t, c, "dlg_target", "while the finished runtime finalizes")
	reportFinalizeTailDone(t, c, lease, runtime)
	assertStartAdmitted(t, c, "dlg_target", "once the finished runtime has quiesced")
}

// A report for an earlier generation can't release a later generation that
// is still finalizing on the same runtime.
func TestDelegateControllerIgnoresAnEarlierGenerationsQuiescence(t *testing.T) {
	c, first, runtime := finishedDelegateStillFinalizing(t)
	reportFinalizeTailDone(t, c, first, runtime)
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart second: %v", err)
	}
	second, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart second: %v", err)
	}
	if err := c.AttachRuntime(second.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime second: %v", err)
	}
	if _, err := c.AdmitStartInput(second.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput second: %v", err)
	}
	if _, err := c.FinishGeneration(second.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
		t.Fatalf("FinishGeneration second: %v", err)
	}
	reportFinalizeTailDone(t, c, first, runtime)
	assertStartRefused(t, c, "dlg_target", "after only the earlier generation's report")
	reportFinalizeTailDone(t, c, second.lease, runtime)
	assertStartAdmitted(t, c, "dlg_target", "once the later generation has quiesced")
}

// A finished runtime that is no longer the resident one (a restore replaced
// it) no longer holds the delegate: the gate is about that runtime.
func TestDelegateControllerAdmitsAStartOnceTheFinishedRuntimeIsReplaced(t *testing.T) {
	c, _, _ := finishedDelegateStillFinalizing(t)
	assertStartRefused(t, c, "dlg_target", "while the finished runtime is resident")
	c.mu.Lock()
	c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
	c.mu.Unlock()
	assertStartAdmitted(t, c, "dlg_target", "once another runtime is resident")
}

// A generation whose input was admitted but whose run never launched has no
// finalize tail: the durable repair finishes it directly, handing back the
// generation's announcements for the caller to execute, and its release lets
// the delegate take its next start.
func TestDelegateControllerAUnlaunchedGenerationLeavesTheDelegateStartable(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	plans, err := c.FinishGeneration(started.lease, delegatePermanentStartFailure(errors.New("plans failed"), "launch_failed"))
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if len(plans.updates) == 0 {
		t.Fatal("the unlaunched generation's plans carry no idle snapshot to announce")
	}
	assertStartRefused(t, c, "dlg_target", "before the unlaunched generation is released")
	reportFinalizeTailDone(t, c, started.lease, runtime)
	if got := delegateAggregateSnapshot(t, c, "dlg_target"); got.LatestOutcome == nil || got.LatestOutcome.Reason != "launch_failed" {
		t.Fatalf("latest outcome = %+v, want launch_failed", got.LatestOutcome)
	}
	assertStartAdmitted(t, c, "dlg_target", "after an unlaunched generation failed")
}

// A finalize tail whose announcement fails still releases the delegate: the
// release doesn't depend on the result reaching anyone.
func TestDelegateTailReleasesADelegateWhoseAnnouncementFails(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	runtime := sessionOnHarness(t, c)
	lease := finishGenerationOn(t, c, runtime)
	assertStartRefused(t, c, "dlg_target", "before the tail announces")
	// A delivery with no controller fails outright (stale lease).
	failing := delegateMutationPlans{deliveries: []delegateDeliveryPlan{{receiver: committedCallerDeliveryReceiver{}, deliveryID: "dlg_target/delivery/1"}}}
	if err := runtime.executeDelegateMutationPlans(failing); err == nil {
		t.Fatal("the failing announcement didn't fail")
	}
	(&subagent{sess: runtime}).announceFinishedGeneration(lease, failing)
	assertStartAdmitted(t, c, "dlg_target", "after the tail released, though announcing failed")
}

// A finalizing runtime that stops being the delegate's resident runtime no
// longer holds it, and a send already waiting on its release is let go at
// once rather than at the wait's ceiling.
func TestDelegateControllerReleasesAFinalizationWhoseRuntimeIsReplaced(t *testing.T) {
	c, _, _ := finishedDelegateStillFinalizing(t)
	_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
	finalizing, ok := errors.AsType[delegateFinalizingError](err)
	if !ok {
		t.Fatalf("ReserveStart while finalizing = %v, want a finalizing refusal", err)
	}
	c.mu.Lock()
	c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
	c.mu.Unlock()
	select {
	case <-finalizing.released:
	default:
		t.Fatal("the replaced runtime's finalization was not released")
	}
	assertStartAdmitted(t, c, "dlg_target", "once the finalizing runtime was replaced")
}

// sessionOnHarness is a session whose delegate controller is the harness's,
// for driving the send's reservation directly. Its own controller goes back
// before it closes (cleanups run last-registered first), or closing would
// tear down the harness tree.
func sessionOnHarness(t *testing.T, c *delegateTreeController) *Session {
	t.Helper()
	s := newSession(t)
	own := s.delegateController
	s.delegateController = c
	t.Cleanup(func() { s.delegateController = own })
	return s
}

// A send that waited out one finalization and finds the delegate finalizing
// again (another generation finished in the gap) waits again rather than
// refusing, within the same ceiling.
func TestDelegateSendWaitsOutAFinalizationThatFollowsTheOneItWaitedFor(t *testing.T) {
	c, first, runtime := finishedDelegateStillFinalizing(t)
	s := sessionOnHarness(t, c)
	var second delegateLease
	waits := 0
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			waits++
			switch waits {
			case 1:
				// Release the first generation, and let another run and
				// finish before the send reserves again.
				reportFinalizeTailDone(t, c, first, runtime)
				second = finishGenerationOn(t, c, runtime)
			case 2:
				reportFinalizeTailDone(t, c, second, runtime)
			}
		}
	})
	reservation, err := s.reserveStartAfterFinalization(context.Background(), rootDelegateActor(c.rootSessionID), "dlg_target")
	if err != nil {
		t.Fatalf("reserve after two finalizations: %v (waited %d times)", err, waits)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
	if waits != 2 {
		t.Fatalf("the send waited %d times, want once for each finalization", waits)
	}
}

// A release that is ready wins over a cancellation (or ceiling) that is
// ready at the same moment: the delegate is sendable, so the send reserves.
func TestDelegateSendTakesAReleaseReadyAlongsideItsCancellation(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	s := sessionOnHarness(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			cancel()
			reportFinalizeTailDone(t, c, lease, runtime)
		}
	})
	reservation, err := s.reserveStartAfterFinalization(ctx, rootDelegateActor(c.rootSessionID), "dlg_target")
	if err != nil {
		t.Fatalf("reserve with the release and the cancellation both ready = %v, want the release taken", err)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
}
