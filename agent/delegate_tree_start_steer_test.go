package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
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

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureError
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureError(t *testing.T) {
	t.Parallel()
	cause := errors.New("underlying error")
	err := &delegateCommittedStartFailureError{
		disposition: delegateCommittedStartFailureStopWon,
		cause:       cause,
	}
	if err.Error() != "underlying error" {
		t.Fatalf("error = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatalf("expected Unwrap to return cause")
	}
}

func TestDelegateCommittedStartFailureErrorAppendFailed(t *testing.T) {
	t.Parallel()
	cause := errors.New("append failed")
	err := &delegateCommittedStartFailureError{
		disposition: delegateCommittedStartFailureAppendFailed,
		cause:       cause,
	}
	if err.Error() != "append failed" {
		t.Fatalf("error = %q", err.Error())
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureDisposition
// ---------------------------------------------------------------------------

func TestCommittedStartFailureDisposition(t *testing.T) {
	t.Parallel()
	t.Run("with failure error", func(t *testing.T) {
		err := &delegateCommittedStartFailureError{
			disposition: delegateCommittedStartFailureStopWon,
			cause:       errors.New("stop won"),
		}
		if d := committedStartFailureDisposition(err); d != delegateCommittedStartFailureStopWon {
			t.Fatalf("disposition = %d, want %d", d, delegateCommittedStartFailureStopWon)
		}
	})
	t.Run("without failure error", func(t *testing.T) {
		err := errors.New("plain error")
		if d := committedStartFailureDisposition(err); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
	t.Run("nil error", func(t *testing.T) {
		if d := committedStartFailureDisposition(nil); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("all fields empty", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{}, "fallback_reason", "fallback message", now)
		if f.outcome != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %v, want failed", f.outcome)
		}
		if f.reason != "fallback_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now) {
			t.Fatalf("endedAt = %v, want %v", f.endedAt, now)
		}
		if f.packet == nil {
			t.Fatalf("expected packet to be set")
		}
		if f.packet.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("packet kind = %v", f.packet.Kind)
		}
		var msg string
		if err := json.Unmarshal(f.packet.Message, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg != "fallback message" {
			t.Fatalf("message = %q", msg)
		}
	})
	t.Run("all fields provided", func(t *testing.T) {
		packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"custom"`)}
		f := normalizeDelegateStartFailure(delegateFinish{
			outcome: delegatestore.OutcomeCompleted,
			reason:  "custom_reason",
			endedAt: now.Add(-time.Hour),
			packet:  packet,
		}, "fallback", "fallback msg", now)
		if f.outcome != delegatestore.OutcomeCompleted {
			t.Fatalf("outcome = %v", f.outcome)
		}
		if f.reason != "custom_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now.Add(-time.Hour)) {
			t.Fatalf("endedAt = %v", f.endedAt)
		}
		if f.packet != packet {
			t.Fatalf("packet should be preserved")
		}
	})
	t.Run("whitespace reason", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{reason: "   "}, "fallback", "msg", now)
		if f.reason != "fallback" {
			t.Fatalf("reason = %q, want 'fallback'", f.reason)
		}
	})
}

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureDisposition constants
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureDispositionConstants(t *testing.T) {
	t.Parallel()
	if delegateCommittedStartFailureStopWon != 1 {
		t.Fatalf("delegateCommittedStartFailureStopWon = %d, want 1", delegateCommittedStartFailureStopWon)
	}
	if delegateCommittedStartFailureAppendFailed != 2 {
		t.Fatalf("delegateCommittedStartFailureAppendFailed = %d, want 2", delegateCommittedStartFailureAppendFailed)
	}
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure: long message truncation
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailureLongMessage(t *testing.T) {
	t.Parallel()
	now := time.Now()
	longMessage := strings.Repeat("x", 600)
	f := normalizeDelegateStartFailure(delegateFinish{reason: longMessage}, "fallback", longMessage, now)
	// normalizeDelegateStartFailure does not truncate the reason; a long
	// reason must be preserved intact.
	if len(f.reason) != len(longMessage) {
		t.Fatalf("reason truncated: got len %d, want %d", len(f.reason), len(longMessage))
	}
	// The packet message should be the full message (json.Marshal doesn't truncate).
	if f.packet == nil {
		t.Fatalf("expected packet")
	}
}

// ---------------------------------------------------------------------------
// startInputFailureBatch
// ---------------------------------------------------------------------------

func TestStartInputFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.startInputFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "input_persist_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureBatch
// ---------------------------------------------------------------------------

func TestCommittedStartFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.committedStartFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

func TestDelegateControllerInputAndCompensatingFinishFailureKeepsExactBinding(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	beforeBytes := readDelegateControllerFile(t, path)
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) || !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("AdmitStartInput error = %v, want input and compensating append failures", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleRunning || row.lastOutcome != nil {
		t.Fatalf("double-failure plan = %#v, want captured running state", row)
	}
	live := c.live["dlg_target"]
	if live == nil || live.binding == nil || live.binding.Lease() != started.lease || live.binding.Runtime() != runtime || !live.recoveryRequired {
		t.Fatalf("double-failure live state = %#v, want exact latched binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 1 {
		t.Fatalf("double-failure capacity = %d, want 1", turns)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen {
		t.Fatalf("double-failure aggregate = %#v, want durable running", aggregate)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("double-failure bytes changed:\n got %q\nwant %q", got, beforeBytes)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("recovery-required model admission error = %v, want busy", err)
	}
}

func TestDelegateControllerStopCanSettleRecoveryRequiredStart(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return inputErr }); err == nil {
		t.Fatal("AdmitStartInput double failure returned nil")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()

	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeStopped, reason: "stopped_for_recovery"})
	if err != nil {
		t.Fatalf("FinishGeneration recovery-required lease: %v", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("recovery stop plan = %#v, want idle stopped", row)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil || live.recoveryRequired {
		t.Fatalf("live state after recovery stop = %#v, want resident without binding or latch", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after recovery stop = %d, want zero", turns)
	}
}

func TestDelegateControllerInputPersistFailureUsesCanonicalAtomicFinish(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) {
		t.Fatalf("AdmitStartInput error = %v, want input failure", err)
	}
	row := plan.updates[0].rows[0]
	if row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeFailed || row.lastOutcome.Reason != "input_persist_failed" {
		t.Fatalf("input-failure plan = %#v", row)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after input failure = %d, want zero", turns)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("binding after settled input failure = %#v, want released resident", live)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 {
		t.Fatalf("store lines = %d, want version/create/start/input-failure batches\n%s", len(lines), raw)
	}
	if !bytes.Contains(lines[3], []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(lines[3], []byte(`"delegate_run_finished"`)) {
		t.Fatalf("input-failure batch is not canonical terminal+finish: %s", lines[3])
	}
}

func TestDelegateControllerInputPersistFailureClaimsWaiterAndReturnsDelivery(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	waiter, err := c.RegisterInlineWaiter(reservation)
	if err != nil {
		t.Fatalf("RegisterInlineWaiter: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if err := c.AttachRuntime(started.lease, &Session{}); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	inputErr := errors.New("injected input persistence failure")
	plans, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) {
		t.Fatalf("AdmitStartInput error = %v, want input failure", err)
	}
	if len(plans.updates) != 1 || len(plans.deliveries) != 1 || plans.deliveries[0].waiter != waiter {
		t.Fatalf("input-failure plans = %#v, want exact claimed waiter", plans)
	}
	c.mu.Lock()
	remaining := c.live["dlg_target"].waiters[started.lease.generation]
	c.mu.Unlock()
	if remaining != nil {
		t.Fatalf("claimed waiter remains registered: %#v", remaining)
	}
	if _, err := deliverDelegatePacket(plans.deliveries[0], nil); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.fallback || resolution.packet == nil || resolution.packet.Kind != delegatestore.PacketTerminalError || resolution.commit == nil {
		t.Fatalf("input-failure waiter resolution = %#v", resolution)
	}
	var packetMessage string
	if err := json.Unmarshal(resolution.packet.Message, &packetMessage); err != nil || packetMessage != inputErr.Error() {
		t.Fatalf("input-failure packet message = %q (decode err %v), want the input error text %q", packetMessage, err, inputErr.Error())
	}
	if _, err := resolution.commit.Complete(false); err != nil {
		t.Fatalf("Complete(false): %v", err)
	}
}

func TestDelegateControllerInputPersistFinishAppendFailureDoesNotClaimWaiter(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	waiter, err := c.RegisterInlineWaiter(reservation)
	if err != nil {
		t.Fatalf("RegisterInlineWaiter: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if err := c.AttachRuntime(started.lease, &Session{}); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	before := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	inputErr := errors.New("injected input persistence failure")
	plans, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) || !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("AdmitStartInput error = %v, want input and append failures", err)
	}
	if len(plans.deliveries) != 0 {
		t.Fatalf("failed append published delivery plans: %#v", plans.deliveries)
	}
	c.mu.Lock()
	live := c.live["dlg_target"]
	remaining := live.waiters[started.lease.generation]
	recoveryRequired := live.recoveryRequired
	c.mu.Unlock()
	if remaining != waiter || !recoveryRequired {
		t.Fatalf("failed append waiter=%#v recovery=%t, want original waiter and recovery latch", remaining, recoveryRequired)
	}
	select {
	case resolution := <-waiter.resolution:
		t.Fatalf("failed append resolved waiter: %#v", resolution)
	default:
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("failed append changed bytes:\n got %q\nwant %q", got, before)
	}
}

func TestDelegateControllerCommittedStartFailureStopWins(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	plans, claimedForClose, err := c.FailCommittedStart(started.lease, delegatePermanentStartFailure(errors.New("construction failed"), "construction_failed"), "construction_failed", nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("FailCommittedStart after stop error = %v, want target busy", err)
	}
	if claimedForClose {
		t.Fatal("FailCommittedStart claimed a runtime without an exact close candidate")
	}
	if len(plans.updates) != 1 {
		t.Fatalf("FailCommittedStart after stop plans = %#v, want stopped update", plans)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || !aggregate.Resumable {
		t.Fatalf("committed-failure stop aggregate = %#v, want stopped and resumable", aggregate)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("committed-failure stop live state = %#v, want released binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("committed-failure stop retained capacity = %d, want zero", turns)
	}
}

// TestDelegateControllerCommittedStartFailureAppendFailureIsNotAStopWin pins the
// distinction FailCommittedStart exists to make. A pre-attach stop race has two
// outcomes, and they are not interchangeable: the stop WON (the stopped-finish
// landed durably, the generation is closed, and the caller may dispose the
// unadopted child), or the stopped-finish APPEND FAILED (the generation is still
// durably open, recovery is fenced, and the child must be retained).
//
// Both exits of finishStoppedStartLocked are errDelegateTargetBusy-shaped -- the
// failure path returns errors.Join(errDelegateTargetBusy, appendErr) -- so
// classifying them with errors.Is matches the joined error too and reports a
// failed durable write as a won race.
func TestDelegateControllerCommittedStartFailureAppendFailureIsNotAStopWin(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	// The generation is durably open and the store now refuses every write, so
	// the stopped-finish append cannot land. A closed store is the real failure
	// this path must survive, not an injected one.
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	_, claimedForClose, failErr := c.FailCommittedStart(
		started.lease,
		delegatePermanentStartFailure(errors.New("construction failed"), "construction_failed"),
		"construction_failed",
		nil,
	)
	if got := committedStartFailureDisposition(failErr); got != delegateCommittedStartFailureAppendFailed {
		t.Fatalf("disposition = %d, want %d (append failed); err = %v",
			got, delegateCommittedStartFailureAppendFailed, failErr)
	}
	if claimedForClose {
		t.Fatal("a failed durable append claimed the runtime for close")
	}
	if live := c.live["dlg_target"]; live == nil || !live.recoveryRequired {
		t.Fatalf("live state = %#v, want recoveryRequired after a failed append", live)
	}
}

// TestSteer_EmptyMessage covers the empty-message path (lines 55-56).
func TestSteer_EmptyMessage(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "")
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy, got %v", err)
	}
	// Whitespace-only message also triggers it.
	_, err = c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "   ")
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy for whitespace, got %v", err)
	}
}

// TestSteer_CancelledContext covers the ctx.Err path (lines 52-53).
func TestSteer_CancelledContext(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Steer(ctx, rootDelegateActor("root-session"), "dlg_target", "hello")
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

// TestSteer_AuthorizeMutationFailure covers the BeginSteerPersistence error
// path (lines 59-61) when the delegate doesn't exist.
func TestSteer_AuthorizeMutationFailure(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "nonexistent", "hello")
	if err == nil {
		t.Fatal("expected error for nonexistent delegate")
	}
}

// TestBeginSteerPersistence_NoLiveBinding covers the no-live-binding path
// (lines 133-135).
func TestBeginSteerPersistence_NoLiveBinding(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
	_, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), "dlg_idle")
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy, got %v", err)
	}
}

// TestBeginSteerPersistence_AuthorizeFailure covers the authorizeMutation failure
// path (lines 102-103).
func TestBeginSteerPersistence_AuthorizeFailure(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	_, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent delegate")
	}
}

// TestSteer_Success covers the full Steer happy path (lines 63-68).
func TestSteer_Success(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	plans, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "steer message")
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("expected 1 update, got %d", len(plans.updates))
	}
}

// TestSteer_AppendFailure covers the appendDelegateSteeringDurably error path
// (lines 64-66).
func TestSteer_AppendFailure(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.fail = true
	_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "must fail")
	if err == nil {
		t.Fatal("expected error for append failure")
	}
}

// A parent's delegate_send into its running delegate is steering from the
// parent: source parent, no daemon kind, and the delegate's model reads the
// attribution line before the parent's words.
func TestDelegateSteerArrivesFromTheParent(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := afero.NewMemMapFs()
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "use drain_log"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	entries := decodeTranscriptEntries(t, fs, "/dlg_target.jsonl")
	if len(entries) != 1 {
		t.Fatalf("delegate transcript = %#v, want one steer", entries)
	}
	turn := entries[0].Turn
	if turn.Kind != schema.TurnSteering || turn.SteeringSource != events.SteeringSourceParent || turn.SteeringKind != "" ||
		turn.Message.Text() != parentMessageAttribution+"use drain_log" {
		t.Fatalf("parent steer = %#v, want source parent with the attribution line first", turn)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.history) != 1 || runtime.history[0].StableTurnID != turn.StableTurnID {
		t.Fatalf("resident history = %#v, want the same steer", runtime.history)
	}
}

func TestDelegateControllerSteerPersistsBeforeAcknowledgement(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := &delegateSteerBarrierFS{Fs: afero.NewMemMapFs()}
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.controller = c
	fs.syncEntered = make(chan struct{})
	fs.allowSync = make(chan struct{})
	fs.blockSync = true

	result := make(chan error, 1)
	go func() {
		_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "persist me")
		result <- err
	}()
	select {
	case <-fs.syncEntered:
	case err := <-result:
		t.Fatalf("Steer returned without reaching transcript fsync: %v", err)
	}
	select {
	case err := <-result:
		t.Fatalf("Steer returned before transcript fsync: %v", err)
	default:
	}
	close(fs.allowSync)
	if err := <-result; err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if !fs.controllerWasUnlocked {
		t.Fatal("controller mutex was held at the transcript durability boundary")
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.history) != 1 || runtime.history[0].Message.Text() != parentMessageAttribution+"persist me" || runtime.history[0].StableTurnID == "" {
		t.Fatalf("durable steering history = %#v", runtime.history)
	}
}

func TestDelegateControllerSteerAppendFailureIsNotAccepted(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.fail = true

	plans, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "must fail")
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Fatalf("Steer error = %v, want injected transcript failure", err)
	}
	if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
		t.Fatalf("failed Steer published plans: %#v", plans)
	}
	c.mu.Lock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		c.mu.Unlock()
		t.Fatalf("failed Steer was accepted: %#v", got)
	}
	c.mu.Unlock()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.history) != 0 {
		t.Fatalf("failed Steer entered history: %#v", runtime.history)
	}
}

func TestDelegateControllerSteerUpdatesActivityWithoutStateRevision(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	before := c.Snapshot().rows[0]

	plans, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "activity")
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("Steer update count = %d, want 1", len(plans.updates))
	}
	after := plans.updates[0].rows[0]
	runtime.mu.Lock()
	entryAt := runtime.history[0].Timestamp
	runtime.mu.Unlock()
	if after.revision != before.revision {
		t.Fatalf("Steer revision = %d, want unchanged %d", after.revision, before.revision)
	}
	if !after.latestActivityAt.Equal(entryAt) || !after.latestActivityAt.After(before.latestActivityAt) {
		t.Fatalf("Steer activity = %s, entry=%s before=%s", after.latestActivityAt, entryAt, before.latestActivityAt)
	}
}

// TestLiveGenerationOwesSteering covers liveGenerationOwesSteering: returns true when any pending steer
// does not carry across generation.
func TestLiveGenerationOwesSteering(t *testing.T) {
	t.Parallel()
	// No pending steers -> false.
	live := &delegateLiveState{}
	if liveGenerationOwesSteering(live) {
		t.Fatal("no pending steers should return false")
	}
	// All steers carry across generation -> false.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: true},
		{entryID: "e2", carriesAcrossGeneration: true},
	}
	if liveGenerationOwesSteering(live) {
		t.Fatal("all carriesAcrossGeneration should return false")
	}
	// At least one steer does NOT carry across generation -> true.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: true},
		{entryID: "e2", carriesAcrossGeneration: false},
	}
	if !liveGenerationOwesSteering(live) {
		t.Fatal("one non-carrying steer should return true")
	}
	// Single non-carrying steer -> true.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: false},
	}
	if !liveGenerationOwesSteering(live) {
		t.Fatal("single non-carrying steer should return true")
	}
}

// TestProjectDelegatePendingSteers covers projectDelegatePendingSteers for the main cases: pending steers found
// in history, pending steers not found, excluded steers skipped.
func TestProjectDelegatePendingSteers(t *testing.T) {
	t.Parallel()
	// Empty history and no pending -> empty projected, empty bound.
	projected, bound, _ := projectDelegatePendingSteers(nil, nil, nil)
	if len(projected) != 0 || len(bound) != 0 {
		t.Fatalf("empty: projected=%d bound=%d", len(projected), len(bound))
	}

	// History with turns, no pending steers -> all turns projected.
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi")),
	}
	projected, _, _ = projectDelegatePendingSteers(history, nil, nil)
	if len(projected) != 2 {
		t.Fatalf("no pending: projected=%d, want 2", len(projected))
	}

	// Pending steer found in history -> appended after other turns, bound.
	steerTurn := schema.NewTurn(schema.TurnSteering, llm.User("steer"))
	steerTurn.StableTurnID = "turn_steer_1"
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		steerTurn,
	}
	pending := []delegateSteeringAdmission{{entryID: "turn_steer_1"}}
	projected, bound, removedAt := projectDelegatePendingSteers(history, pending, nil)
	// The steer should be removed from its position and appended at the end.
	if len(projected) != 2 {
		t.Fatalf("found: projected=%d, want 2", len(projected))
	}
	if projected[0].Kind != schema.TurnUserInput {
		t.Fatal("first should be user input")
	}
	if projected[1].Kind != schema.TurnSteering {
		t.Fatal("second should be the steering turn")
	}
	if _, ok := bound["turn_steer_1"]; !ok {
		t.Fatal("bound should contain turn_steer_1")
	}
	if len(removedAt) != 1 || removedAt[0] != 1 {
		t.Fatalf("found: removedAt=%v, want [1]: lifting the steer shifts the turns after it", removedAt)
	}

	// Pending steer NOT found in history -> not projected, not bound.
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
	}
	pending = []delegateSteeringAdmission{{entryID: "turn_missing"}}
	projected, bound, _ = projectDelegatePendingSteers(history, pending, nil)
	if len(projected) != 1 {
		t.Fatalf("not found: projected=%d, want 1", len(projected))
	}
	if len(bound) != 0 {
		t.Fatalf("not found: bound=%d, want 0", len(bound))
	}

	// Excluded steering turn -> skipped from history.
	excludedSteer := schema.NewTurn(schema.TurnSteering, llm.User("excluded"))
	excludedSteer.StableTurnID = "turn_excluded"
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		excludedSteer,
	}
	projected, _, droppedAt := projectDelegatePendingSteers(history, nil, map[string]struct{}{"turn_excluded": {}})
	if len(projected) != 1 {
		t.Fatalf("excluded: projected=%d, want 1", len(projected))
	}
	if projected[0].Kind != schema.TurnUserInput {
		t.Fatal("excluded steer should be removed from projection")
	}
	if len(droppedAt) != 1 || droppedAt[0] != 1 {
		t.Fatalf("excluded: droppedAt=%v, want [1]", droppedAt)
	}
}

func TestDelegateControllerBeginModelRequestBindsPendingEntriesOnce(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	for _, message := range []string{"first", "second"} {
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", message); err != nil {
			t.Fatalf("Steer(%q): %v", message, err)
		}
	}

	history, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	if got := []string{history[0].Text(), history[1].Text()}; !reflect.DeepEqual(got, []string{parentMessageAttribution + "first", parentMessageAttribution + "second"}) {
		t.Fatalf("bound history = %#v", got)
	}
	c.mu.Lock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		c.mu.Unlock()
		t.Fatalf("pending steers after bind = %#v", got)
	}
	c.mu.Unlock()
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("second BeginModelRequest: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		t.Fatalf("already-bound steers re-entered pending state: %#v", got)
	}
}

func TestDelegateControllerBoundSteeringRequiresReport(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	attachDelegateSteerRuntime(t, c, lease.delegateID, afero.NewMemMapFs())
	c.mu.Lock()
	evidence := c.live[lease.delegateID].binding.evidence
	c.mu.Unlock()
	if evidence == nil {
		t.Fatal("CommitStart retained no generation evidence")
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "inspect this"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("complete model request: %v", err)
	}
	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot: %v", err)
	}
	if snapshot.requirement != children.ReportRequired {
		t.Fatalf("bound steering requirement = %v, want report-required", snapshot.requirement)
	}
	c.mu.Lock()
	retained := c.live[lease.delegateID].binding.evidence
	c.mu.Unlock()
	if retained != evidence {
		t.Fatalf("bound steering replaced generation evidence: before=%p after=%p", evidence, retained)
	}
}

func TestDelegateControllerBoundSteeringLegacyBindingWithoutEvidenceDoesNotPanic(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunningWithoutEvidence(t, c, "dlg_target", "")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "legacy steering"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	history, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("complete legacy model request: %v", err)
	}
	if len(history) != 1 || history[0].Text() != parentMessageAttribution+"legacy steering" {
		t.Fatalf("legacy bound history = %#v, want projected steering", history)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live[lease.delegateID].binding.evidence != nil {
		t.Fatal("legacy model binding synthesized production completion evidence")
	}
	if len(c.live[lease.delegateID].pendingSteers) != 0 {
		t.Fatalf("legacy bound steering remained pending: %#v", c.live[lease.delegateID].pendingSteers)
	}
}

func TestDelegateControllerBeginModelRequestProjectsInFlightSteersAfterResponseOnce(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	initial := schema.NewTurn(schema.TurnUserInput, llm.User("initial"))
	initial.StableTurnID = "turn_initial"
	runtime.recordTurn(initial, initial)
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("initial BeginModelRequest: %v", err)
	}

	requestInFlight := make(chan struct{})
	releaseResponse := make(chan struct{})
	responseRecorded := make(chan struct{})
	go func() {
		close(requestInFlight)
		<-releaseResponse
		response := schema.NewTurn(schema.TurnAssistant, llm.Assistant("in-flight response"))
		response.StableTurnID = "turn_response"
		runtime.recordTurn(response, response)
		close(responseRecorded)
	}()
	<-requestInFlight

	for _, message := range []string{"first steer", "second steer"} {
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", message); err != nil {
			t.Fatalf("Steer(%q): %v", message, err)
		}
	}
	close(releaseResponse)
	<-responseRecorded

	raw := runtime.delegateModelHistorySnapshot()
	if len(raw) != 4 {
		t.Fatalf("durable chronological history length = %d, want 4: %#v", len(raw), raw)
	}
	if got := []schema.TurnKind{raw[0].Kind, raw[1].Kind, raw[2].Kind, raw[3].Kind}; !reflect.DeepEqual(got, []schema.TurnKind{
		schema.TurnUserInput,
		schema.TurnSteering,
		schema.TurnSteering,
		schema.TurnAssistant,
	}) {
		t.Fatalf("durable chronological history kinds = %#v", got)
	}
	steerIDs := []string{raw[1].StableTurnID, raw[2].StableTurnID}
	if steerIDs[0] == "" || steerIDs[1] == "" || steerIDs[0] == steerIDs[1] {
		t.Fatalf("durable steer IDs = %#v, want distinct stable IDs", steerIDs)
	}

	request, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next BeginModelRequest: %v", err)
	}
	got := make([]string, len(request))
	for i := range request {
		got[i] = request[i].Text()
	}
	want := []string{"initial", "in-flight response", parentMessageAttribution + "first steer", parentMessageAttribution + "second steer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("next request history = %#v, want %#v", got, want)
	}
	for _, steer := range want[2:] {
		count := 0
		for _, message := range got {
			if message == steer {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("next request contains %q %d times, want exactly once", steer, count)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if pending := c.live["dlg_target"].pendingSteers; len(pending) != 0 {
		t.Fatalf("bound in-flight steers remain pending: %#v", pending)
	}
}

func TestDelegateControllerSteerAfterRequestBindWaitsForNextRequest(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "first"); err != nil {
		t.Fatalf("first Steer: %v", err)
	}
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("first BeginModelRequest: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "next"); err != nil {
		t.Fatalf("second Steer: %v", err)
	}
	c.mu.Lock()
	pending := append([]delegateSteeringAdmission(nil), c.live["dlg_target"].pendingSteers...)
	c.mu.Unlock()
	if len(pending) != 1 || pending[0].entryID == "" {
		t.Fatalf("pending steers before next request = %#v", pending)
	}
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("second BeginModelRequest: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.live["dlg_target"].pendingSteers) != 0 {
		t.Fatalf("next request did not bind later steer: %#v", c.live["dlg_target"].pendingSteers)
	}
}

func TestDelegateControllerLateSteeringEscalatesOnNextRequest(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	attachDelegateSteerRuntime(t, c, lease.delegateID, afero.NewMemMapFs())

	first, err := c.BeginModelRequest(lease)
	if err != nil {
		t.Fatalf("BeginModelRequest first: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late steering"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if _, _, err := c.CompleteModelRequest(first, first.runtime.delegateModelHistorySnapshot(), replay.Scope{}); err != nil {
		t.Fatalf("CompleteModelRequest first: %v", err)
	}
	before, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot before next request: %v", err)
	}
	if before.requirement != children.AttentionOnly {
		t.Fatalf("late steering escalated first request to %v, want attention-only", before.requirement)
	}

	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("complete next model request: %v", err)
	}
	after, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot after next request: %v", err)
	}
	if after.requirement != children.ReportRequired {
		t.Fatalf("next request requirement = %v, want report-required", after.requirement)
	}
}

func TestDelegateControllerModelSnapshotDefersUncompletedSteerUntilNextRequest(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	steerClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	entry, err := steerClaim.runtime.appendDelegateSteeringDurably("in-flight steer", steerClaim.entryID)
	if err != nil {
		t.Fatalf("append steering: %v", err)
	}

	current, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("current model request: %v", err)
	}
	if countMessageText(current, parentMessageAttribution+"in-flight steer") != 0 {
		t.Fatalf("uncompleted steer entered current request: %#v", current)
	}
	if _, err := c.CompleteSteerPersistence(steerClaim, entry); err != nil {
		t.Fatalf("CompleteSteerPersistence: %v", err)
	}
	next, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next model request: %v", err)
	}
	if got := countMessageText(next, parentMessageAttribution+"in-flight steer"); got != 1 {
		t.Fatalf("next request contains in-flight steer %d times, want once: %#v", got, next)
	}
}

func TestDelegateControllerModelSnapshotDefersSteerAcceptedAfterRequestBind(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	modelClaim, err := c.BeginModelRequest(lease)
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late accepted steer"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	filtered, scope, err := c.CompleteModelRequest(modelClaim, runtime.delegateModelHistorySnapshot(), replay.Scope{})
	if err != nil {
		t.Fatalf("CompleteModelRequest: %v", err)
	}
	current := replay.Expand(filtered, scope)
	for _, turn := range filtered {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == parentMessageAttribution+"late accepted steer" {
			t.Fatalf("the controller's filtered turns retained the late accepted steer: %#v", filtered)
		}
	}
	if countMessageText(current, parentMessageAttribution+"late accepted steer") != 0 {
		t.Fatalf("late accepted steer entered already-bound request: %#v", current)
	}
	next, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next model request: %v", err)
	}
	if got := countMessageText(next, parentMessageAttribution+"late accepted steer"); got != 1 {
		t.Fatalf("next request contains late accepted steer %d times, want once: %#v", got, next)
	}
}

// The bound round records its unprojected fallback source from the controller's
// filtered turns, so a steer the controller defers cannot ride a failover:
// callModelWithFallback re-expands those same turns.
func TestDelegateFallbackSourceUsesControllerFilteredTurns(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	runtime := newSession(t, withStateDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn:            spawnConfig{delegateController: c, delegateRootSessionID: "root-session"},
	}))
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	const input = "input before steering"
	runtime.appendTurn(schema.TurnUserInput, llm.User(input))
	// The steer's durable append lands while its persistence is in flight:
	// the turn a request bound before the append filters out.
	steerClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	const deferred = "deferred steer must wait for the next request"
	if _, err := steerClaim.runtime.appendDelegateSteeringDurably(deferred, steerClaim.entryID); err != nil {
		t.Fatalf("append steering: %v", err)
	}

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if got := countMessageText(history, parentMessageAttribution+deferred); got != 0 {
		t.Fatalf("the bound request presented the deferred steer %d times, want 0", got)
	}
	source := prepared.fallbackSource
	fallbackHistory := runtime.requestMessages(prepared.systemPrompt, replay.Expand(source.turns, source.scope))
	if got := countMessageText(fallbackHistory, input); got != 1 {
		t.Fatalf("the fallback source presented the initial input %d times, want 1", got)
	}
	if got := countMessageText(fallbackHistory, parentMessageAttribution+deferred); got != 0 {
		t.Fatalf("the fallback source presented the deferred steer %d times, want 0", got)
	}
}

// The in-flight boundary indexes the projection CompleteModelRequest returns,
// so it moves with every row that projection removes: a late steer it drops,
// and a bound steer it lifts to the tail.
func TestDelegateControllerModelRequestShiftsInFlightBoundary(t *testing.T) {
	t.Run("late steer", func(t *testing.T) {
		c, runtime := newControllerWithSteerRuntime(t)
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		runtime.mu.Lock()
		runtime.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("prior"))}
		runtime.mu.Unlock()
		claim, err := c.BeginModelRequest(lease)
		if err != nil {
			t.Fatalf("BeginModelRequest: %v", err)
		}
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late steer"); err != nil {
			t.Fatalf("Steer: %v", err)
		}
		// [prior, late steer, in-flight]: the dropped steer sits below the boundary.
		runtime.mu.Lock()
		runtime.history = append(runtime.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("in flight")))
		runtime.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 2}
		runtime.mu.Unlock()
		projection := runtime.delegateModelHistorySnapshotWithCoverage()
		presented, scope, err := c.CompleteModelRequest(claim, projection.turns, replay.Scope{Boundaries: projection.boundaries})
		if err != nil {
			t.Fatalf("CompleteModelRequest: %v", err)
		}
		if len(presented) != 2 || scope.Boundaries.InFlight != 1 || scope.Boundaries.Image != 1 || presented[scope.Boundaries.InFlight].Kind != schema.TurnAssistant {
			t.Fatalf("projected %d turns with boundaries (in-flight %d, image %d), want 2 and (1, 1) at the in-flight turn", len(presented), scope.Boundaries.InFlight, scope.Boundaries.Image)
		}
	})

	t.Run("bound steer", func(t *testing.T) {
		c, runtime := newControllerWithSteerRuntime(t)
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "bound steer"); err != nil {
			t.Fatalf("Steer: %v", err)
		}
		// [bound steer, in-flight]: lifting the steer to the tail moves the
		// in-flight turn one position left.
		runtime.mu.Lock()
		runtime.history = append(runtime.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("in flight")))
		runtime.turnBoundaries = replay.Boundaries{InFlight: 1, Image: 1}
		runtime.mu.Unlock()
		claim, err := c.BeginModelRequest(lease)
		if err != nil {
			t.Fatalf("BeginModelRequest: %v", err)
		}
		projection := runtime.delegateModelHistorySnapshotWithCoverage()
		presented, scope, err := c.CompleteModelRequest(claim, projection.turns, replay.Scope{Boundaries: projection.boundaries})
		if err != nil {
			t.Fatalf("CompleteModelRequest: %v", err)
		}
		if len(presented) != 2 || scope.Boundaries.InFlight != 0 || scope.Boundaries.Image != 0 || presented[scope.Boundaries.InFlight].Kind != schema.TurnAssistant {
			t.Fatalf("projected %d turns with boundaries (in-flight %d, image %d), want 2 and (0, 0) at the in-flight turn", len(presented), scope.Boundaries.InFlight, scope.Boundaries.Image)
		}
	})
}

func TestDelegateControllerModelRequestUsesOutgoingReplayScope(t *testing.T) {
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile))
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()
	prior := assistantThinkingTurn("ant", "claude-opus-4-6", "claude-opus-4-6")
	prior.StableTurnID = "turn_prior_model"
	runtime.mu.Lock()
	runtime.history = []schema.Turn{prior}
	runtime.turnBoundaries.InFlight = len(runtime.history)
	runtime.mu.Unlock()
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if hasContentKind(history, llm.ContentThinking) {
		t.Fatalf("delegate request replayed thinking from a different anthropic model: %#v", history)
	}
	if !hasContentKind(history, llm.ContentText) {
		t.Fatalf("delegate request stripped ordinary answer text: %#v", history)
	}
}

// The held-row filter drops turns from the projection, so every turn after a
// dropped one moves one position left; the in-flight boundary is an index into
// the projection, and a drop strictly before it must move the boundary with it
// — the same rule the resident drop applies to replay.Boundaries.InFlight. Unshifted,
// the run's first in-flight turn falls below the boundary and loses its N4
// exemption: a same-protocol fallback that changes models mid-run strips its
// thinking from the outgoing request.
func TestHeldAttentionDropShiftsTheInFlightBoundary(t *testing.T) {
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile))
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	const heldID = "delegate:dlg_worker/delivery/1/reopened/2"
	held := schema.NewTurn(schema.TurnSteering, llm.User("held report"))
	held.AttentionID = heldID
	inFlight := assistantThinkingTurn("ant", "claude-opus-4-6", "claude-opus-4-6")
	runtime.mu.Lock()
	runtime.history = []schema.Turn{held, inFlight}
	runtime.turnBoundaries.InFlight = 1
	runtime.mu.Unlock()
	c.seedAttentionRowForTest("dlg_target", heldID, true)
	if err := c.holdDelegateAttention("dlg_target", heldID, 1); err != nil {
		t.Fatalf("hold attention: %v", err)
	}

	ctx := context.WithValue(context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease), delegateAttentionRunContextKey{}, struct{}{})
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if !hasContentKind(history, llm.ContentThinking) {
		t.Fatalf("the held-row drop moved the in-flight boundary past the run's first turn, stripping its thinking on the model switch: %#v", history)
	}
}

type delegateBlockingContextStrategy struct {
	spyStrategy
	entered chan struct{}
	release chan struct{}
}

func (s *delegateBlockingContextStrategy) ManageContext(ctx context.Context, _ *[]schema.Turn, _ int, _ func(events.EventKind, events.EventData)) error {
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDelegateControllerSteerDuringContextManagementEntersNextRequestOnce(t *testing.T) {
	strategy := &delegateBlockingContextStrategy{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	cfg := SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}
	cfg.testOnly.contextStrategyOverride = strategy
	runtime := newSession(t, withConfig(cfg))
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	type prepareResult struct {
		history []llm.Message
		err     error
	}
	result := make(chan prepareResult, 1)
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	go func() {
		var timings events.RoundTimings
		prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
		history := prepared.history
		result <- prepareResult{history: history, err: err}
	}()

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(strategy.release) }) }
	defer release()
	waitForTestSignal(t, strategy.entered, "delegate context management")
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "accepted during context management"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	release()
	prepared := <-result
	if prepared.err != nil {
		t.Fatalf("prepare model request: %v", prepared.err)
	}
	if got := countMessageText(prepared.history, parentMessageAttribution+"accepted during context management"); got != 1 {
		t.Fatalf("next request contains context-management steer %d times, want once: %#v", got, prepared.history)
	}
}

func TestDelegateControllerBeginToolRejectsStoppingOrStaleLease(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if err := c.BeginTool(delegateLease{delegateID: "dlg_target", generation: 2}); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("BeginTool stale error = %v, want stale lease", err)
	}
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
	if err := c.BeginTool(lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginTool stopping error = %v, want target busy", err)
	}
}
