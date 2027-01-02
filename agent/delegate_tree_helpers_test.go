package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	tool "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func newDelegateControllerTestHarness(t testing.TB, turnLimit, driveLimit int) (*delegateTreeController, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "delegate-events.jsonl")
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("delegatestore.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		stateDir:      root,
		worktreeRoot:  filepath.Join(root, "worktrees"),
		turnLimit:     turnLimit,
		driveLimit:    driveLimit,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return c, path
}

func newControllerWithIdleDelegate(t *testing.T, id string) (*delegateTreeController, string) {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, id, "")
	return c, path
}

func newControllerWithRunningDelegate(t *testing.T, id string) (*delegateTreeController, string) {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, id, "")
	return c, path
}

func seedDelegateControllerIdle(t *testing.T, c *delegateTreeController, id, parentID string) {
	t.Helper()
	created := delegateControllerCreatedEvent(id, parentID)
	created.Created.Descriptor.OwnerSessionID = c.rootSessionID
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.appendLocked(created)
	if err != nil {
		t.Fatalf("seed delegate %s: %v", id, err)
	}
}

func readyDelegateBinding(lease delegateLease, runtime *Session) *delegateRuntimeBinding {
	return &delegateRuntimeBinding{Generation: children.Bind(lease, runtime, true), cancel: func() {}}
}

// An attention fixture may already have a placeholder runtime from CommitStart.
func (live *delegateLiveState) bindFixtureRuntime(runtime *Session) {
	live.binding.Detach(live.binding.Runtime())
	live.binding.Attach(runtime)
	live.runtime = runtime
}

func seedDelegateControllerRunning(t testing.TB, c *delegateTreeController, id, parentID string) {
	t.Helper()
	seedRunningDelegateFromCreation(t, c, delegateControllerCreatedEvent(id, parentID))
}

func seedRunningDelegateFromCreation(t testing.TB, c *delegateTreeController, created delegatestore.Event) {
	t.Helper()
	id := created.DelegateID
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.appendLocked(
		created,
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
	)
	if err != nil {
		t.Fatalf("seed running delegate %s: %v", id, err)
	}
	binding := readyDelegateBinding(delegateLease{delegateID: id, generation: 1}, nil)
	binding.evidence = children.NewEvidence[delegateFinish](delegatestore.TriggerInitial)
	c.live[id] = &delegateLiveState{binding: binding}
}

// seedDelegateControllerRunningWithoutEvidence seeds a running delegate whose
// binding omits the completion evidence a production start always attaches.
func seedDelegateControllerRunningWithoutEvidence(t testing.TB, c *delegateTreeController, id, parentID string) {
	t.Helper()
	seedDelegateControllerRunning(t, c, id, parentID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live[id].binding.evidence = nil
}

func readDelegateControllerFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return raw
}

func cloneDelegateControllerState(t *testing.T, state delegatestore.State) delegatestore.State {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal controller state clone: %v", err)
	}
	var clone delegatestore.State
	if err := json.Unmarshal(raw, &clone); err != nil {
		t.Fatalf("unmarshal controller state clone: %v", err)
	}
	// PendingDeliveries is omitempty, but the fold retains non-nil empty
	// slices. Preserve that shape so DeepEqual detects mutations, not JSON loss.
	for id, aggregate := range state {
		if aggregate != nil && aggregate.PendingDeliveries != nil && len(aggregate.PendingDeliveries) == 0 {
			clone[id].PendingDeliveries = []delegatestore.PendingDelivery{}
		}
		if aggregate != nil && aggregate.PendingAttention != nil && len(aggregate.PendingAttention) == 0 {
			clone[id].PendingAttention = []delegatestore.PendingAttention{}
		}
	}
	return clone
}

func delegateControllerCreatedEvent(id, parentID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   "child-" + id,
			TranscriptRef:    "local:child-" + id,
			ParentDelegateID: parentID,
			OwnerSessionID:   "root-session",
			Task:             "test task",
			AgentType:        "general",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}},
	}
}

func delegateControllerReportedPacket(message string) delegatestore.TerminalPacket {
	valid := false
	return delegatestore.TerminalPacket{
		Kind:                   delegatestore.PacketReported,
		Message:                json.RawMessage(`"` + message + `"`),
		StructuredResult:       json.RawMessage(`null`),
		StructuredResultValid:  &valid,
		StructuredResultReason: "schema mismatch",
		Warnings:               []string{"warning"},
		Metadata:               json.RawMessage(`{"source":"test"}`),
	}
}

func delegateControllerCreateDescriptor() delegatestore.Descriptor {
	return delegatestore.Descriptor{
		Task:            "create a dormant delegate",
		Description:     "controller test",
		AgentType:       "general",
		ToolNameCeiling: []string{"communicate"},
		Isolation:       "worktree",
		Resumable:       true,
	}
}

func commitAttachedDelegateControllerStart(t *testing.T, c *delegateTreeController, delegateID string) (delegateStartCommit, *Session) {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	runtime := &Session{}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	return started, runtime
}

func startHarnessDelegateGeneration(t *testing.T, c *delegateTreeController, actor delegateActor, id string, runtime *Session) delegateLease {
	t.Helper()
	reservation, err := c.ReserveStart(actor, id)
	if err != nil {
		t.Fatalf("reserve %s start: %v", id, err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("commit %s start: %v", id, err)
	}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("attach %s runtime: %v", id, err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("admit %s input: %v", id, err)
	}
	return started.lease
}

// AdmitStartInput is the test-only callback adapter used by controller fuzz
// programs that exercise transcript success and failure as one operation. It
// runs the callback only after BeginStartInput releases the controller mutex.
func (c *delegateTreeController) AdmitStartInput(lease delegateLease, admitInput func() error) (delegateMutationPlans, error) {
	claim, err := c.BeginStartInput(lease)
	if err != nil {
		return delegateMutationPlans{}, err
	}
	inputErr := admitInput()
	if inputErr == nil {
		return c.CompleteStartInput(claim, true, delegateFinish{})
	}
	plans, finishErr := c.CompleteStartInput(claim, false, delegatePermanentStartFailure(inputErr, delegatestore.ReasonInputPersistFailed))
	return plans, errors.Join(inputErr, finishErr)
}

func startDelegateAttentionEvidenceGeneration(t *testing.T, c *delegateTreeController, delegateID string) delegateLease {
	t.Helper()
	return startDelegateAttentionEvidenceGenerationFor(t, c, delegateID, &Session{id: "child-" + delegateID, stateDir: c.stateDir, delegateController: c})
}

func startDelegateAttentionEvidenceGenerationFor(t *testing.T, c *delegateTreeController, delegateID string, runtime *Session) delegateLease {
	t.Helper()
	c.mu.Lock()
	if _, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionChanged,
		DelegateID: delegateID,
		AttentionChanged: &delegatestore.DelegateAttentionChanged{
			NeedsAttention: true,
		},
	}); err != nil {
		c.mu.Unlock()
		t.Fatalf("append attention projection: %v", err)
	}
	c.live[delegateID] = &delegateLiveState{runtime: runtime}
	c.noteDelegateAttentionLockedForTest(delegateID, "attention-"+delegateID)
	c.mu.Unlock()

	reservation, err := c.ReserveAttention(runtime, "attention-"+delegateID)
	if err != nil {
		t.Fatalf("ReserveAttention: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart attention: %v", err)
	}
	return started.lease
}

func (c *delegateTreeController) prepareSettlementForTest(lease delegateLease, packet *delegatestore.TerminalPacket) (bool, delegateMutationPlans, error) {
	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun {
		return continueRun, delegateMutationPlans{}, err
	}
	plans, err := c.CompleteSettlement(claim, packet)
	return false, plans, err
}

func countMessageText(messages []llm.Message, want string) int {
	count := 0
	for _, message := range messages {
		if message.Text() == want {
			count++
		}
	}
	return count
}

func completeDelegateModelRequest(c *delegateTreeController, lease delegateLease) ([]llm.Message, error) {
	claim, err := c.BeginModelRequest(lease)
	if err != nil {
		return nil, err
	}
	presented, scope, err := c.CompleteModelRequest(claim, claim.runtime.delegateModelHistorySnapshot(), replay.Scope{})
	if err != nil {
		return nil, err
	}
	return replay.Expand(presented, scope), nil
}

func newControllerWithSteerRuntime(t *testing.T) (*delegateTreeController, *Session) {
	t.Helper()
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	return c, runtime
}

func attachDelegateSteerRuntime(t *testing.T, c *delegateTreeController, delegateID string, fs afero.Fs) *Session {
	t.Helper()
	writer, err := transcript.NewWriterWithFS(fs, "/"+delegateID+".jsonl", transcript.Header{SessionID: "child-" + delegateID})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	runtime := &Session{}
	runtime.attachTranscript(writer, nil)
	c.mu.Lock()
	c.live[delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()
	return runtime
}

type delegateSteerBarrierFS struct {
	afero.Fs
	controller            *delegateTreeController
	blockSync             bool
	syncEntered           chan struct{}
	allowSync             chan struct{}
	controllerWasUnlocked bool
	once                  sync.Once
}

func (fs *delegateSteerBarrierFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &delegateSteerBarrierFile{File: file, fs: fs}, nil
}

type delegateSteerBarrierFile struct {
	afero.File
	fs *delegateSteerBarrierFS
}

func (file *delegateSteerBarrierFile) Sync() error {
	if !file.fs.blockSync {
		return file.File.Sync()
	}
	file.fs.once.Do(func() {
		if file.fs.controller.mu.TryLock() {
			file.fs.controllerWasUnlocked = true
			file.fs.controller.mu.Unlock()
		}
		close(file.fs.syncEntered)
	})
	<-file.fs.allowSync
	return file.File.Sync()
}

// drainStop is the ordinary stop drain as a package-local test helper: the same
// reconciliation as the close drain, executing every plan the pass settled, with
// no abandon signal and no warnings-only mode.
//
// It lives here rather than in delegate_tree_stop.go because production has no
// caller for it any more. closeRuntimeTree routes the close through
// drainStopForClose, which needs the warningsOnly mode this signature cannot
// name, so the wrapper's only users are tests. A production symbol needs a
// production caller; the tests that drive the ordinary drain keep their seam.
func (c *delegateTreeController) drainStop(ctx context.Context, stop *delegateStopState, root *Session) error {
	return c.drainStopAbandonable(ctx, stop, root, nil, false)
}

type delegateStopWaitBarrierContext struct {
	entered  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

func newDelegateStopWaitBarrierContext() *delegateStopWaitBarrierContext {
	return &delegateStopWaitBarrierContext{
		entered:  make(chan struct{}, 8),
		canceled: make(chan struct{}),
	}
}

func (c *delegateStopWaitBarrierContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *delegateStopWaitBarrierContext) Done() <-chan struct{} {
	c.entered <- struct{}{}
	return c.canceled
}
func (c *delegateStopWaitBarrierContext) Err() error {
	select {
	case <-c.canceled:
		return context.Canceled
	default:
		return nil
	}
}
func (c *delegateStopWaitBarrierContext) Value(any) any { return nil }
func (c *delegateStopWaitBarrierContext) cancel() {
	c.once.Do(func() { close(c.canceled) })
}

func appendDelegateControllerStopRequest(t *testing.T, c *delegateTreeController, delegateID string) uint64 {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	appended, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID: delegateID,
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
			TargetDelegateID: delegateID,
		},
	})
	if err != nil {
		t.Fatalf("append stop request: %v", err)
	}
	return appended[0].Seq
}

func latestDelegateControllerRunFinished(t *testing.T, c *delegateTreeController, delegateID string) delegatestore.RunFinished {
	t.Helper()
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load delegate events: %v", err)
	}
	for _, event := range slices.Backward(events) {
		if event.DelegateID == delegateID && event.RunFinished != nil {
			return *event.RunFinished
		}
	}
	t.Fatalf("no run-finished event for %s", delegateID)
	return delegatestore.RunFinished{}
}

func seedDelegateControllerDelivery(t *testing.T, c *delegateTreeController, delegateID string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("delegate %s is not idle", delegateID)
	}
	lease := delegateLease{delegateID: delegateID, generation: aggregate.Generation + 1}
	packet := delegateControllerReportedPacket("seed")
	_, err := c.appendLocked(
		delegateControllerRunStartedEvent(delegateID, lease.generation, delegatestore.TriggerOwnerInput, c.now()),
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: delegateID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: lease.generation,
				Packet:     packet,
			},
		},
		delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", c.now(), delegatetree.DeliveryID(delegateID, lease.generation), nil),
	)
	if err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
}

func emptyDelegateReconcileEvidence(c *delegateTreeController) delegateReconcileEvidence {
	requirements := c.ReconcileRequirements()
	evidence := delegateReconcileEvidence{
		EvidenceVersion: requirements.EvidenceVersion,
		Shells:          map[string]shellRuntimeLossEvidence{},
		Attention:       map[string][]string{},
	}
	for id := range requirements.ShellStores {
		evidence.Shells[id] = shellRuntimeLossEvidence{}
	}
	for id := range requirements.AttentionTranscripts {
		evidence.Attention[id] = nil
	}
	return evidence
}

func reopenDelegateController(t *testing.T, c *delegateTreeController, path string) *delegateTreeController {
	t.Helper()
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		stateDir:      c.stateDir,
		worktreeRoot:  c.worktreeRoot,
		turnLimit:     c.turnLimit,
		driveLimit:    c.driveLimit,
		now:           c.now,
	})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return restarted
}

func countDelegateRunFinished(t *testing.T, c *delegateTreeController, delegateID string) int {
	t.Helper()
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	count := 0
	for _, event := range events {
		if event.DelegateID == delegateID && event.Kind == delegatestore.EventDelegateRunFinished {
			count++
		}
	}
	return count
}

func seedDelegateShellStoreAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("OpenNoSync: %v", err)
	}
	now := time.Unix(10, 0).UTC()
	if err := store.Append(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             now,
		JobID:          "job-shell",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child-dlg_child",
		StartedAt:      &now,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// attentionWakeIDsOf returns delegateID's durable attention queue IDs, nil when
// it owes none. It reads the aggregate without taking c.mu because its callers
// include tests that already hold the controller lock; callers must not race it
// with a mutation of the same controller.
func attentionWakeIDsOf(c *delegateTreeController, delegateID string) map[string]struct{} {
	if c == nil {
		return nil
	}
	aggregate := c.durable[delegateID]
	if aggregate == nil || len(aggregate.PendingAttention) == 0 {
		return nil
	}
	ids := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		ids[row.AttentionID] = struct{}{}
	}
	return ids
}

// attentionRestoreFailuresOf returns delegateID's consecutive cold-restore
// failure count, zero when it has none.
func attentionRestoreFailuresOf(c *delegateTreeController, delegateID string) int {
	if state := c.attention[delegateID]; state != nil {
		return state.restoreFailures
	}
	return 0
}

// attentionParkedOf reports whether the drive parked delegateID.
func attentionParkedOf(c *delegateTreeController, delegateID string) bool {
	state := c.attention[delegateID]
	return state != nil && state.parked
}

func appendColdAttentionRow(t *testing.T, path, sessionID, attentionID, content string) {
	t.Helper()
	if _, statErr := os.Stat(path); statErr != nil {
		writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
		if err != nil {
			t.Fatalf("create attention transcript: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close created attention transcript: %v", err)
		}
	}
	if _, err := delivery.AppendColdNotification(path, sessionID, attentionID, content, time.Unix(100, 0).UTC(), transcript.OpenWriterForSession); err != nil {
		t.Fatalf("append cold attention row %q: %v", attentionID, err)
	}
}

func appendColdConsumedClaim(t *testing.T, path, sessionID, attentionID string, generation uint64) {
	t.Helper()
	appendColdAttentionResolutionMarker(t, path, sessionID, attentionID, attentionfold.Consumed, generation)
}

// appendColdAttentionResolutionMarker seeds a legacy on-disk resolution marker.
// Production no longer writes them; the read side still honors them.
func appendColdAttentionResolutionMarker(t *testing.T, path, sessionID, attentionID string, disposition attentionfold.Resolution, generation uint64) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("open cold attention transcript %q: %v", sessionID, err)
	}
	if _, err := writer.Record(delegateAttentionResolutionTurnForGeneration(attentionID, disposition, generation), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("append cold attention resolution %q: %v", attentionID, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close cold attention transcript %q: %v", sessionID, err)
	}
}

func writeDelegateAttentionTranscript(t *testing.T, stateDir, sessionID, attentionID string) {
	t.Helper()
	turn := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	turn.AttentionID = attentionID
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID}, turn)
}

func appendDelegateAttentionTurn(t *testing.T, path, sessionID, attentionID string) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	turn := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	turn.AttentionID = attentionID
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("Record(DoorDurable) attention: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close attention writer: %v", err)
	}
}

func seedDelegateReclaimRuntime(t testing.TB, c *delegateTreeController, id, parentID string, endedAt time.Time, acknowledged, closed bool) *Session {
	t.Helper()
	runtime := &Session{id: "child-" + id}
	seedDelegateReclaimRuntimeSession(t, c, id, parentID, endedAt, acknowledged, closed, runtime)
	return runtime
}

// seedDelegateReclaimRuntimeSession is seedDelegateReclaimRuntime with a
// caller-built resident runtime, for a test whose subject is what closing that
// runtime touches.
func seedDelegateReclaimRuntimeSession(t testing.TB, c *delegateTreeController, id, parentID string, endedAt time.Time, acknowledged, closed bool, runtime *Session) {
	t.Helper()
	originalNow := c.now
	c.now = func() time.Time { return endedAt }
	t.Cleanup(func() { c.now = originalNow })
	seedDelegateControllerRunning(t, c, id, parentID)
	c.mu.Lock()
	c.live[id].bindFixtureRuntime(runtime)
	c.mu.Unlock()
	finishDelegateReclaimRuntime(t, c, delegateLease{delegateID: id, generation: 1}, delegateFinish{
		outcome: delegatestore.OutcomeCompleted,
		reason:  "completed",
		endedAt: endedAt,
	}, acknowledged, closed)
}

// installSessionEndMarkerHook registers a matching SessionEnd hook that touches
// marker, and returns marker. A residency-only release must leave it absent.
func installSessionEndMarkerHook(t *testing.T, s *Session) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "session-end-fired")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(marker),
	})
	s.hookRunner = runner
	return marker
}

func finishDelegateReclaimRuntime(t testing.TB, c *delegateTreeController, lease delegateLease, finish delegateFinish, acknowledged, closed bool) {
	t.Helper()
	id := lease.delegateID
	plans, err := c.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("FinishGeneration(%s): %v", id, err)
	}
	for _, plan := range plans.deliveries {
		token, admitted, err := c.BeginDelivery(plan)
		if err != nil || !admitted {
			t.Fatalf("BeginDelivery(%s): admitted=%v err=%v", id, admitted, err)
		}
		if _, err := c.CompleteDelivery(token, false); err != nil {
			t.Fatalf("release delivery claim for %s: %v", id, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if acknowledged {
		aggregate := c.durable[id]
		if aggregate == nil || len(aggregate.PendingDeliveries) != 1 {
			t.Fatalf("seed %s pending deliveries = %#v, want one", id, aggregate)
		}
		if _, err := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateDeliveryAcknowledged,
			DelegateID: id,
			DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{
				DeliveryID: aggregate.PendingDeliveries[0].DeliveryID,
			},
		}); err != nil {
			t.Fatalf("acknowledge %s: %v", id, err)
		}
	}
	if closed {
		if _, err := c.appendLocked(delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			DelegateID:         id,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test_closed"},
		}); err != nil {
			t.Fatalf("close resumability %s: %v", id, err)
		}
	}
}

func reclamationDelegateIDs(claim *delegateRuntimeReclamationClaim) []string {
	ids := make([]string, 0, len(claim.entries))
	for _, entry := range claim.entries {
		ids = append(ids, entry.delegateID)
	}
	return ids
}

func reclamationRootIDs(claim *delegateRuntimeReclamationClaim) []string {
	ids := make([]string, 0, len(claim.roots))
	for _, root := range claim.roots {
		ids = append(ids, root.delegateID)
	}
	return ids
}

// idleReleaseFirstGenerationTripwire bounds the idle-release fixtures' waits for
// a delegate runner's first generation to finish: sub.done, closed at the end of
// the stable-run finalize tail (subagents.go). It is a hang guard, never a speed
// assertion, and it is NOT the fixture's rendezvous — the residue plants and
// forced refusals begin only after this wait returns, and each subtree release
// begins only after every member's runner has reported done. Nothing the
// fixture controls closes `done`: it follows the runner goroutine's whole first
// turn — the model turn, the durable generation settlement (these fixtures set
// ForceRealIO, so the append path fsyncs), the announcement, and the attention
// re-arm. (The child Session's construction is not in the span: createDelegate
// builds it synchronously before it launches the runner.) No production
// deadline bounds the wait either: the runner's context adds only cancellation
// (context.WithCancel(started.ctx), delegate_create.go), and these fixtures pass
// context.Background(). The inline 10s the original wait used was sized as if
// `done` closed at the millisecond rendezvous its old comment claimed; a
// controlled 12s pause on one legitimate post-publication finalize step
// (testOnly.subagentAfterFinalStatePublish) makes a 10s bound fire at 10.03s
// with the runner healthy, while this bound passes. The wide-subtree fixture's
// inline 20s was likewise sized for the scripted turn rather than for the whole
// generation. 30s matches this package's standing whole-operation tripwire for
// in-process work (stallHandshakeTimeout, retirementCreateBarrierTripwire,
// stalledRefreshTripwire).
const idleReleaseFirstGenerationTripwire = 30 * time.Second

// claimSettledIdleSubtree waits until delegateID's resident subtree has
// settled and returns the idle-release claim over it, still held; the caller
// inspects it and aborts it before driving the release under test.
//
// Settled is more than claimable. A child's result delivered to a finished
// parent becomes delegate attention on the parent, and the attention wake
// drives each owed attention as one more parent generation. Between two of
// those generations the parent is idle and the subtree is claimable, yet the
// next owed generation is still coming: once it reserves, the release
// correctly refuses the subtree as busy. So every member must also owe no
// delegate attention and pass the release's own pre-gates, which cover the
// delivery parcels not yet turned into attention. Those checks run BEFORE the
// claim: a held claim fences the delegate, so polling claims while attention
// is owed would push the wake into retry backoff instead of letting it run.
// Nothing can become owed after the checks pass — the callers already waited
// out every member's runner, and a finished member's deliveries reach their
// receiver before its runner reports done — so a claim that then succeeds
// covers a subtree with no generation left to run.
func claimSettledIdleSubtree(t *testing.T, tree *delegateTreeController, delegateID string, members ...*Session) *delegateRuntimeReclamationClaim {
	t.Helper()
	var claim *delegateRuntimeReclamationClaim
	testwait.UntilSeen(t, "subtree of "+delegateID+" to settle with no delegate attention owed", func() (bool, string) {
		// One pass over the members, so the detail describes the reads that
		// blocked this poll rather than a later observation of them. An input
		// in flight holds the claim too, so it counts as unsettled here instead
		// of being discovered by a refused claim.
		var blocked []string
		for _, member := range members {
			owed, err := member.pendingDelegateAttentionIDs()
			if err != nil {
				t.Fatalf("pendingDelegateAttentionIDs(%s): %v", member.id, err)
			}
			pregates := member.idleReleasePregatesClear()
			inputs := member.inputsInFlight.Load()
			if len(owed) == 0 && pregates && inputs == 0 {
				continue
			}
			blocked = append(blocked, fmt.Sprintf("%s owed=%v pregatesClear=%v inputsInFlight=%d",
				member.id, owed, pregates, inputs))
		}
		if len(blocked) != 0 {
			return false, strings.Join(blocked, "; ")
		}
		var err error
		claim, _, err = tree.ClaimIdleRuntimeRelease(delegateID)
		if err != nil {
			t.Fatalf("ClaimIdleRuntimeRelease: %v", err)
		}
		if claim != nil {
			return true, ""
		}
		return false, "every member settled, so the release claim itself was refused"
	})
	return claim
}

// assertDelegateUnchanged fails unless delegateID is still at before's
// generation with before's latest outcome.
func assertDelegateUnchanged(t *testing.T, c *delegateTreeController, delegateID string, before delegatestore.Aggregate, why string) {
	t.Helper()
	after := delegateAggregateSnapshot(t, c, delegateID)
	if after.Generation != before.Generation || !reflect.DeepEqual(after.LatestOutcome, before.LatestOutcome) {
		t.Fatalf("%s changed the delegate: generation %d → %d, outcome %+v → %+v", why, before.Generation, after.Generation, before.LatestOutcome, after.LatestOutcome)
	}
}

// sendTaken reports whether a delegate_send result took the send: it started
// a generation, or (with a wait) the generation it started completed.
func sendTaken(res tool.ExecResult) bool {
	return !res.IsError && (strings.Contains(res.Output, "started") || strings.Contains(res.Output, "completed"))
}

// finishedDelegateStillFinalizing finishes a delegate's generation the way a
// run's finalize tail does, up to (not including) its quiescence report.
func finishedDelegateStillFinalizing(t *testing.T) (*delegateTreeController, delegateLease, *Session) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	runtime := &Session{}
	return c, finishGenerationOn(t, c, runtime), runtime
}

// finishGenerationOn runs one generation of dlg_target on runtime through to
// FinishGeneration, leaving it finalizing.
func finishGenerationOn(t *testing.T, c *delegateTreeController, runtime *Session) delegateLease {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	if _, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	return started.lease
}

// reportFinalizeTailDone reports lease's finished runtime quiesced, as the
// child's finalize tail does when it is done, releasing the delegate for its
// next start.
func reportFinalizeTailDone(t *testing.T, c *delegateTreeController, lease delegateLease, runtime *Session) {
	t.Helper()
	if err := c.ReportFinalizationQuiesced(lease, runtime); err != nil {
		t.Fatalf("ReportFinalizationQuiesced: %v", err)
	}
}

func assertStartRefused(t *testing.T, c *delegateTreeController, delegateID, why string) {
	t.Helper()
	if _, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart %s = %v, want target busy", why, err)
	}
}

func assertStartAdmitted(t *testing.T, c *delegateTreeController, delegateID, why string) {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart %s: %v", why, err)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
}

// messagingAdapter scripts a root session and the delegates under it, each
// from its own step list, so sessions running at the same time never race
// for one script. The root is recognized by its session id. A delegate is
// recognized by the first marker one of its user messages carries (its brief
// names it) and keeps that script for the rest of its life. A step may block
// on a channel the test controls: steps run outside the adapter's lock. An
// unscripted request is answered with a plain final report.
type messagingAdapter struct {
	mu       sync.Mutex
	rootID   string
	markers  []string
	scripts  map[string]*agenttest.Script[func(llm.Request) llm.Response]
	sessions map[string]string
	requests map[string][]llm.Request
	arrived  chan struct{}
}

func newMessagingAdapter(markers ...string) *messagingAdapter {
	return &messagingAdapter{
		markers:  markers,
		scripts:  make(map[string]*agenttest.Script[func(llm.Request) llm.Response]),
		sessions: make(map[string]string),
		requests: make(map[string][]llm.Request),
		arrived:  make(chan struct{}, 1),
	}
}

func (*messagingAdapter) Name() string { return "openai" }

func (*messagingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// script appends steps to a script: "root", or one of the markers.
func (a *messagingAdapter) script(key string, steps ...func(llm.Request) llm.Response) {
	a.mu.Lock()
	defer a.mu.Unlock()
	script := a.scripts[key]
	if script == nil {
		script = &agenttest.Script[func(llm.Request) llm.Response]{}
		a.scripts[key] = script
	}
	script.Append(steps...)
}

func (a *messagingAdapter) requestsFor(key string) []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.requests[key])
}

// waitForRequests waits until key's script has answered at least n requests.
func (a *messagingAdapter) waitForRequests(t *testing.T, key string, n int) []llm.Request {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		if requests := a.requestsFor(key); len(requests) >= n {
			return requests
		}
		select {
		case <-a.arrived:
		case <-deadline:
			t.Fatalf("%s made %d requests, want %d", key, len(a.requestsFor(key)), n)
		}
	}
}

func (a *messagingAdapter) keyLocked(req llm.Request) string {
	if req.SessionID == a.rootID {
		return "root"
	}
	if key, ok := a.sessions[req.SessionID]; ok {
		return key
	}
	for _, msg := range req.Messages {
		if msg.Role != llm.RoleUser {
			continue
		}
		for _, marker := range a.markers {
			if strings.Contains(msg.Text(), marker) {
				a.sessions[req.SessionID] = marker
				return marker
			}
		}
	}
	return ""
}

func (a *messagingAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	key := a.keyLocked(req)
	a.requests[key] = append(a.requests[key], req)
	script := a.scripts[key]
	a.mu.Unlock()
	// Wake the request pollers before the step runs: a step may block on a
	// gate the poller's assertion opens, so the signal must not wait for it.
	select {
	case a.arrived <- struct{}{}:
	default:
	}
	response := agenttest.FinalResponse("done")
	if script != nil {
		if step, ok := script.Shift(); ok {
			response = step(req)
		}
	}
	response.Provider = a.Name()
	response.Model = req.Model
	return response, nil
}

// newMessagingRoot starts a root session answered by adapter. configure, when
// set, adjusts the root's config first, for test-only hooks.
func newMessagingRoot(t *testing.T, adapter *messagingAdapter, configure func(*SessionConfig)) *Session {
	t.Helper()
	return newMessagingRootIn(t, adapter, execenv.NewLocalExecutionEnvironment(t.TempDir()), configure)
}

// newMessagingRootIn is newMessagingRoot running in env, for a test that
// stands in for the process launcher.
func newMessagingRootIn(t *testing.T, adapter *messagingAdapter, env execenv.ExecutionEnvironment, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{StateDir: t.TempDir()}
	if configure != nil {
		configure(&cfg)
	}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	adapter.mu.Lock()
	adapter.rootID = sess.ID()
	adapter.mu.Unlock()
	return sess
}

// delegateToolResponse is a model turn that starts one delegate with prompt.
func delegateToolResponse(id, prompt string) llm.Response {
	return delegateToolCall(id, map[string]any{"prompt": prompt})
}

// delegateToolResponseWithResultSchema starts one delegate whose final
// report must match resultSchema.
func delegateToolResponseWithResultSchema(id, prompt string, resultSchema map[string]any) llm.Response {
	return delegateToolCall(id, map[string]any{"prompt": prompt, "result_schema": resultSchema})
}

func delegateToolCall(id string, arguments map[string]any) llm.Response {
	args, _ := json.Marshal(arguments)
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "delegate", Arguments: args, Type: "function"})
}

// rootPendingAttention lists root's unresolved attention in transcript order,
// read from its transcript the way restore reads it, or nil when the read
// fails.
func rootPendingAttention(root *Session) []string {
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		return nil
	}
	return fold.PendingIDs()
}

// rootAttentionFold is root's attention fold, read from its transcript.
func rootAttentionFold(t *testing.T, root *Session) attentionfold.Fold {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("fold root attention: %v", err)
	}
	return fold
}

// updateResponse is a delegate's model turn that sends message to its parent
// as an update: communicate(next="send_and_continue").
func updateResponse(id, message string) llm.Response {
	return agenttest.ToolCallResponse(communicateCallArgs(id, map[string]any{"content": message, "next": "send_and_continue"}))
}

// delegateSendResponse is a model turn that sends message to delegateID and
// waits up to maxWaitMS for the generation it starts.
func delegateSendResponse(id, delegateID, message string, maxWaitMS int) llm.Response {
	args, _ := json.Marshal(map[string]any{"to": delegateID, "content": message, "max_wait_ms": maxWaitMS})
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "delegate_send", Arguments: args, Type: "function"})
}

// jobListResponse is a model turn that calls job_list: a tool round that
// changes nothing, so the request after it is the turn's next model boundary.
func jobListResponse(id string) llm.Response {
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "job_list", Arguments: json.RawMessage(`{}`), Type: "function"})
}

// requireSoleChildIdle waits until every other goroutine in the test's
// synctest bubble is blocked, then asserts root has exactly one child session
// and it is idle, and returns it.
func requireSoleChildIdle(t *testing.T, root *Session) *Session {
	t.Helper()
	synctest.Wait()
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("root has %d child sessions once quiet, want 1", len(children))
	}
	if state := children[0].State(); state != SessionIdle {
		t.Fatalf("the quiet child is %v, want idle", state)
	}
	return children[0]
}

// awaitSignal waits for ch to close. Scripted steps call it on provider
// goroutines, so a hang is reported with Errorf, never Fatalf; waitForTestSignal
// is the Fatalf form for the test goroutine.
func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(testwait.BudgetOrCeiling(t)):
		t.Errorf("timed out waiting for %s", what)
	}
}

// waitForRootAttention waits until root holds at least n unresolved
// attention items and returns them in transcript order.
func waitForRootAttention(t *testing.T, root *Session, n int) []string {
	t.Helper()
	var pending []string
	testwait.Until(t, fmt.Sprintf("root to hold %d unresolved attention items", n), func() bool {
		pending = rootPendingAttention(root)
		return len(pending) >= n
	})
	return pending
}

// settleSendDelivery acknowledges the result a send's inline wait returned,
// as the tool round that records the send's reply does, so the result is not
// left admitted for the root's Close to wait out. A send that returned no
// result has nothing to acknowledge.
func settleSendDelivery(t *testing.T, root *Session, outcome delegateSendOutcome) {
	t.Helper()
	if outcome.commit == nil {
		return
	}
	completed, err := completeDelegateDeliveryCommits(append(slices.Clone(outcome.earlierCommits), outcome.commit))
	if err != nil {
		t.Fatalf("acknowledge the send's result: %v", err)
	}
	for _, plans := range completed {
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatalf("execute the send's acknowledgement: %v", err)
		}
	}
}

var deferredHeadDelegateID = regexp.MustCompile(`dlg_[A-Za-z0-9_-]+`)

func deferredHeadToolResults(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		for _, p := range m.Content {
			if p.ToolResult != nil {
				fmt.Fprintln(&b, p.ToolResult.Content)
			}
		}
	}
	return b.String()
}

func lastToolResultText(messages []llm.Message) string {
	for _, message := range slices.Backward(messages) {
		for _, p := range message.Content {
			if p.ToolResult != nil {
				return fmt.Sprint(p.ToolResult.Content)
			}
		}
	}
	return ""
}

// executeDelegateTool runs one tool call as a session's tool round does, with
// the call's id added to ctx. It never fails the test itself, so a test may
// call it off its own goroutine.
func executeDelegateTool(ctx context.Context, s *Session, id, name string, args map[string]any) tool.ExecResult {
	// The arguments are plain maps of strings and numbers, which always
	// marshal.
	raw, _ := json.Marshal(args)
	ctx = context.WithValue(ctx, ctxToolCallID, id)
	return s.reg.ExecuteCall(ctx, s.currentEnv(), llm.ToolCallData{ID: id, Name: name, Arguments: raw})
}

// newRealDelegateRoot starts a root session against a real state directory and
// workspace, with its provider answering every request with a final response.
func newRealDelegateRoot(t *testing.T, clock *agenttest.FakeClock, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	workspace := realTempDirForTest(t)
	cfg := SessionConfig{
		StateDir:         realTempDirForTest(t),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	}
	if clock != nil {
		cfg.clock = clock
	}
	if configure != nil {
		configure(&cfg)
	}
	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// createRealDelegate starts the first delegate through the root's tool and
// returns its create receipt.
func createRealDelegate(t *testing.T, s *Session, prompt, name string) delegateCreateResult {
	t.Helper()
	create := executeDelegateTool(context.Background(), s, "call_create", "delegate", map[string]any{"prompt": prompt, "name": name})
	var receipt delegateCreateResult
	if err := json.Unmarshal([]byte(create.Output), &receipt); err != nil || receipt.DelegateID == "" {
		t.Fatalf("delegate receipt %q names no delegate: %v", create.Output, err)
	}
	return receipt
}

// finalizingDelegate is a stable delegate whose first generation is held
// part-way through its finalize tail: its result is being handed to its
// parent and the controller has not yet released the delegate for a start.
// release lets it finish.
type finalizingDelegate struct {
	s          *Session
	delegateID string
	child      *subagent
	release    func()
}

// holdDelegateFinalizing starts a delegate and holds its first generation in
// that window: the parent's delivery hook runs while the tail announces the
// generation, before it releases the finalization, so holding it there pins
// the window with no timing.
func holdDelegateFinalizing(t *testing.T) finalizingDelegate {
	t.Helper()
	return holdDelegateTail(t, holdAtResultDelivery)
}

// tailHoldPoint is where holdDelegateTail pins a delegate's finalize tail.
type tailHoldPoint int

const (
	// holdAtResultDelivery pins the tail while it hands the result to the
	// parent.
	holdAtResultDelivery tailHoldPoint = iota
	// holdBeforeAnnouncement pins the tail after the child stopped
	// finalizing locally, before it announces anything.
	holdBeforeAnnouncement
)

// holdDelegateTail starts a delegate and holds its first generation's
// finalize tail at the given point, with no timing.
func holdDelegateTail(t *testing.T, at tailHoldPoint) finalizingDelegate {
	t.Helper()
	held, hold := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	var childMu sync.Mutex
	var child *subagent
	pin := func() {
		holdOnce.Do(func() {
			close(held)
			<-hold
		})
	}
	s := newRealDelegateRoot(t, nil, func(cfg *SessionConfig) {
		cfg.testOnly.subagentAfterFinalStatePublish = func(a *subagent) {
			childMu.Lock()
			child = a
			childMu.Unlock()
		}
		switch at {
		case holdAtResultDelivery:
			cfg.testOnly.delegateDeliveryClassified = func(*Session, bool) { pin() }
		case holdBeforeAnnouncement:
			cfg.testOnly.subagentBeforeGenerationAnnounced = func(*subagent) { pin() }
		}
	})
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	// Cleanups run last-registered first: the held finalize path is let go
	// before the session closes.
	t.Cleanup(release)
	receipt := createRealDelegate(t, s, "Find the race.", "settle-race")
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate never reached its finalize path")
	}
	childMu.Lock()
	defer childMu.Unlock()
	return finalizingDelegate{s: s, delegateID: receipt.DelegateID, child: child, release: release}
}

// holdDelegateReleasedByTheController holds a delegate finalizing, with its
// child published, and reports the tail done to the controller: the
// controller admits a start while the child's own finalize tail is still
// held. The caller defers release.
func holdDelegateReleasedByTheController(t *testing.T) finalizingDelegate {
	t.Helper()
	held := holdDelegateFinalizing(t)
	ready := false
	defer func() {
		if !ready {
			held.release()
		}
	}()
	if held.child == nil {
		t.Fatal("the held delegate's child was never published")
	}
	lease := delegateLease{delegateID: held.delegateID, generation: delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation}
	reportFinalizeTailDone(t, held.s.delegateController, lease, held.child.sess)
	ready = true
	return held
}

func newRetirementDelegateController(t *testing.T) (*Session, *delegateTreeController, *RetirementController) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	// These fixtures exercise whole-tree retirement and idle entrypoints over
	// LIVE child runtimes; the per-delegate idle release is a separate subject
	// with its own test, so keep the children deliberately warm here.
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if root.delegateController == nil {
		t.Fatal("root delegate controller is nil")
	}
	return root, root.delegateController, c
}

type retirementDelegateAdapter struct{ fakeAdapter }

func (a *retirementDelegateAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response := communicateWithDefaultOutput("result-sentinel")
	response.Provider, response.Model = a.name, req.Model
	return response, nil
}

func retirementIdleDelegate(t *testing.T, root *Session) delegateResult {
	t.Helper()
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	result := root.createDelegate(context.Background(), delegateArgs{Task: "idle-delegate-sentinel"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	retirementSettleDelegate(t, root, result)
	return result
}

// retirementIdleDelegateWithTranscriptAttention appends one attention item to
// a live idle delegate's transcript without opening it, so the transcript owes
// the item while the controller holds no wake for it.
func retirementIdleDelegateWithTranscriptAttention(t *testing.T, root *Session, attentionID, content string) delegateResult {
	t.Helper()
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatal(err)
	}
	return d
}

// retirementColdIdleDelegate creates a settled idle delegate, then reclaims
// its runtime through production capacity reclamation including actual child
// teardown, leaving a durable-only member.
func retirementColdIdleDelegate(t *testing.T, root *Session, tree *delegateTreeController) delegateResult {
	t.Helper()
	d := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	return d
}

// retirementRunnerCompletionTripwire bounds retirementSettleDelegate's wait for
// a created delegate runner's first generation to finish: sub.done, closed at
// the end of the stable-run finalize tail (subagents.go). That is the same close
// point idleReleaseFirstGenerationTripwire documents, so the bound is shared
// rather than duplicated. The retirement fixture does not set ForceRealIO, so
// that comment's fsync detail does not apply here, but the span (model turn,
// settlement, announcement, attention re-arm) and the bound do. No fixture
// channel closes `done` and no production deadline precedes it: the launch adds
// only cancellation over the caller's context and the fixture passes
// context.Background().
const retirementRunnerCompletionTripwire = idleReleaseFirstGenerationTripwire

func retirementSettleDelegate(t *testing.T, root *Session, result delegateResult) {
	t.Helper()
	sub := root.subagents.get(result.ChildSessionID)
	if sub == nil {
		t.Fatal("created delegate missing from original manager")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(retirementRunnerCompletionTripwire):
		t.Fatal("delegate runner did not finish")
	}
	if _, err := root.ProcessInput(context.Background(), "settle-root-sentinel", nil); err != nil {
		t.Fatal(err)
	}
	// The child's task and the settle turn each launched their session's async
	// namer, which holds an "autonomous" retirement lease until it finishes and
	// is joined by neither the run's done channel nor ProcessInput.
	joinRetirementTreeEmitters(root)
}

// retirementModelBarrier parks exactly one provider call: the named session's
// own turn model call. sessionID is that session's id, which every turn request
// carries (Session.applyModelRequestMetadata) while the client's auxiliary calls
// do not: initial-prompt session naming goes through llm.GenerateObject and
// leaves SessionID empty, and a turn on any other session carries a different id.
// Gating on the id — rather than on "the first call to arrive" — is what makes
// entered mean the delegate's turn is parked; without it the async naming call
// is often the first caller, the real turn has not dispatched, and the stop
// cancels the run before it ever reaches the model, which mutates the delegate
// store mid-assertion.
type retirementModelBarrier struct {
	retirementDelegateAdapter
	sessionID string
	once      sync.Once
	entered   chan struct{}
	resume    chan struct{}
}

func (a *retirementModelBarrier) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID != a.sessionID {
		return a.retirementDelegateAdapter.Complete(ctx, req)
	}
	a.once.Do(func() { close(a.entered); <-a.resume })
	return a.retirementDelegateAdapter.Complete(ctx, req)
}

// retirementStartBlockedDelegateSend registers a model barrier for the
// delegate's next turn and sends sentinel into it, leaving the turn parked
// until the returned release runs.
func retirementStartBlockedDelegateSend(t *testing.T, root *Session, d delegateResult, sentinel string) (*retirementModelBarrier, func()) {
	t.Helper()
	adapter := &retirementModelBarrier{name: "openai", sessionID: d.ChildSessionID, entered: make(chan struct{}), resume: make(chan struct{})}
	release := sync.OnceFunc(func() { close(adapter.resume) })
	root.client.Register(adapter)
	if result := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, sentinel, 0).result; result.Err != nil {
		release()
		t.Fatal(result.Err)
	}
	return adapter, release
}

func retirementAwait(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	testwait.Receive(t, "the external dependency barrier", ready)
}

// retirementColdClaimTripwire bounds each blocking wait in
// retirementPauseColdClaim. The reach wait it bounds is NOT the rendezvous the
// old inline comment claimed: it spans the claim's whole path to the target
// member's metadata read — the controller lock, setRetirementFence and the tree
// owner scan, the transcript folds and cold evidence of every member ordered
// before the target, and the read itself — and the claim can instead return
// before it ever reads. That early return is a state this barrier must name, not
// time out: TryClaim refuses early while a lease is held or the controller is
// not resident, setRetirementFence refuses on a leftover
// fence, and retirementEvidence returns early when a cold member's evidence read
// errors. At rest the read is reached in well
// under a millisecond, so this is a hang guard, never a speed assertion, and 30s
// matches this package's standing whole-operation tripwire for in-process work
// (stallHandshakeTimeout, retirementCreateBarrierTripwire, stalledRefreshTripwire,
// idleReleaseFirstGenerationTripwire).
const retirementColdClaimTripwire = 30 * time.Second

// A FIFO pauses the real cold metadata read after outer admission has closed.
// No controller phase, scheduler or claim is forged by this barrier.
func retirementPauseColdClaim(t *testing.T, c *RetirementController, path string) func() {
	t.Helper()
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("cold filesystem barrier requires mkfifo")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
			if err := os.Rename(path+".original", path); err != nil {
				t.Error(err)
			}
		})
	}
	if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		restore()
		t.Fatalf("mkfifo: %s %v", output, err)
	}
	type result struct {
		claim *RetirementClaim
		state RetirementSnapshot
		err   error
	}
	done := make(chan result, 1)
	go func() { claim, state, err := c.TryClaim(true); done <- result{claim, state, err} }()
	type opened struct {
		f   *os.File
		err error
	}
	writer := make(chan opened, 1)
	go func() { f, err := os.OpenFile(path, os.O_WRONLY, 0600); writer <- opened{f, err} }()
	// abandon releases the writer goroutine (so a failing wait leaks neither it
	// nor the FIFO) and puts the real metadata file back.
	abandon := func() {
		guard, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			// The FIFO is still linked here, so this is not a missing-file race:
			// report it rather than leaving the writer goroutine parked.
			t.Error(err)
			restore()
			return
		}
		select {
		case w := <-writer:
			if w.f != nil {
				w.f.Close()
			}
		case <-time.After(retirementColdClaimTripwire):
			t.Error("cold claim writer never paired with the guard reader")
		}
		if err := guard.Close(); err != nil {
			t.Error(err)
		}
		restore()
	}
	var out opened
	// Each arm names its state: the FIFO pairing means the claim reached the
	// metadata read; the claim's own return means it never will; the tripwire
	// means it has done neither.
	select {
	case out = <-writer:
	case returned := <-done:
		abandon()
		if returned.claim != nil {
			// The claim can only reach the read by opening the FIFO, so an
			// admitted claim here means the read was skipped; abort it rather
			// than leave the controller preparing.
			c.Abort(returned.claim, "")
		}
		t.Fatalf("cold claim returned before reaching its metadata read (claim=%v err=%v phase=%q blockers=%+v): the fixture's FIFO never paired, so the claim did not read the cold member's metadata", returned.claim != nil, returned.err, returned.state.Phase, returned.state.Blockers)
	case <-time.After(retirementColdClaimTripwire):
		abandon()
		t.Fatalf("cold claim did not reach metadata read within %s and has not returned: it is still inside its pre-read path", retirementColdClaimTripwire)
	}
	if out.err != nil {
		restore()
		t.Fatal(out.err)
	}
	finished := false
	finish := func() {
		if finished {
			return
		}
		finished = true
		// Every path that reaches this cleanup has a paired writer: the failing
		// wait arms above Fatal before t.Cleanup(finish) is registered, and the
		// callers only reach finish after the writer arm. The guard is defensive.
		if out.f == nil {
			return
		}
		if _, err := out.f.Write(data); err != nil {
			t.Error(err)
		}
		if err := out.f.Close(); err != nil {
			t.Error(err)
		}
		select {
		case got := <-done:
			if got.claim != nil {
				c.Abort(got.claim, "")
				t.Error("populated source admitted retirement")
			}
			if got.err != nil && !errors.Is(got.err, errDelegateTargetBusy) {
				t.Error(got.err)
			}
		case <-time.After(retirementColdClaimTripwire):
			t.Error("cold claim did not finish")
		}
		restore()
	}
	t.Cleanup(finish)
	return finish
}

func retirementDelegateDurableState(t *testing.T, tree *delegateTreeController) []byte {
	t.Helper()
	tree.mu.Lock()
	state, err := json.Marshal(tree.durable)
	tree.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// Test-only adapters and lifecycle fixtures for the delegate attention queue,
// drive and reporting suites. Production code drives the queue through the
// controller methods; these helpers keep unit tests that used to poke the
// deleted wake maps reading and writing the same durable rows.

// newAttentionDriveFixture builds the cold delegate fixture, scripts its
// provider with steps, and restores the supervision root. Callers whose steps
// reach the fixture or root predeclare both and assign the results; no step
// runs during construction.
func newAttentionDriveFixture(t *testing.T, steps ...func(llm.Request) llm.Response) (coldDelegateFixture, *Session) {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps(steps)
	return fixture, restoreSupervisionRoot(t, fixture, nil)
}

// warmAttentionDelegate starts the fixture child's warm run through the served
// root and waits for that run to quiesce, returning the child.
func warmAttentionDelegate(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	return sub
}

// attentionRunStarts counts the fixture delegate's generations its journal
// records as started by attention.
func attentionRunStarts(t *testing.T, fixture coldDelegateFixture) int {
	t.Helper()
	events, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	starts := 0
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateRunStarted && event.DelegateID == fixture.delegateID &&
			event.RunStarted.Trigger == delegatestore.TriggerAttention {
			starts++
		}
	}
	return starts
}

func (c *delegateTreeController) noteDelegateAttentionForTest(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noteDelegateAttentionLockedForTest(delegateID, attentionID)
}

// noteDelegateAttentionLockedForTest is noteDelegateAttentionForTest for a
// caller that already holds c.mu.
func (c *delegateTreeController) noteDelegateAttentionLockedForTest(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	if c.durable[delegateID] == nil {
		return false
	}
	if c.delegateAttentionCommittedLocked(delegateID, attentionID) {
		return false
	}
	if _, err := c.appendLocked(attentionQueuedEvent(delegateID, attentionID, true)); err != nil {
		return false
	}
	c.resetDelegateAttentionAttemptsLocked(delegateID)
	return true
}

// attentionWakeIDsForTest reads delegateID's durable queue IDs with the
// controller lock held.
func (c *delegateTreeController) attentionWakeIDsForTest(delegateID string) map[string]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.delegateAttentionWakeIDsLocked(delegateID)
}

// attentionCommittedWakeIDsForTest reads the IDs whose durable row has already
// published a wake.
func (c *delegateTreeController) attentionCommittedWakeIDsForTest(delegateID string) map[string]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return nil
	}
	ids := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		if row.Committed {
			ids[row.AttentionID] = struct{}{}
		}
	}
	return ids
}

// seedAttentionRowForTest appends one durable queue row through the journal, so
// tests that used to seed delegateAttentionState.wakeIDs directly exercise the
// same apply path production does.
func (c *delegateTreeController) seedAttentionRowForTest(delegateID, attentionID string, committed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.appendLocked(attentionQueuedEvent(delegateID, attentionID, committed))
}

// failingRequestAdapter serves its fakeAdapter's script but fails the request
// at index failAt (zero-based, counting every request) with err.
type failingRequestAdapter struct {
	*fakeAdapter
	failAt int
	err    error

	callsMu sync.Mutex
	calls   int
}

func (a *failingRequestAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.callsMu.Lock()
	call := a.calls
	a.calls++
	a.callsMu.Unlock()
	if call == a.failAt {
		return llm.Response{}, a.err
	}
	return a.fakeAdapter.Complete(ctx, req)
}

const closeDrainCascadeBudget = 10 * time.Second

// Only the publication window has ended. The parent stays live for teardown.
func expiredPublicationCutoff(parent context.Context) context.Context {
	cutoff, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	cancel()
	return cutoff
}

func armPartialHookWrite(t *testing.T, s *Session) {
	t.Helper()
	attachEnvironmentPoisoningWrite(t, s,
		errors.New("injected partial transcript write"),
		errors.New("injected transcript rollback failure"))
}

// Count actual command invocations independently of event delivery. Callers
// that dispatch asynchronously must join the hooks before reading the count.
func newCountingNotificationHook(t *testing.T) (*hooks.Runner, func() int) {
	t.Helper()
	dispatchLog := filepath.Join(t.TempDir(), "hook-dispatches")
	runner := hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf 'hit\n' >> ` + shellquote.Literal(dispatchLog),
		Timeout: 30,
	})
	return runner, func() int {
		t.Helper()
		data, readErr := os.ReadFile(dispatchLog)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatalf("read hook dispatch log: %v", readErr)
		}
		return strings.Count(string(data), "hit")
	}
}

// publishCloseBudgetForTest publishes a close budget on s and returns it, so a
// send observes a live cascade exactly as it would during Close.
func publishCloseBudgetForTest(t *testing.T, s *Session, budget time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(cancel)
	s.shutdown.budgetMu.Lock()
	s.shutdown.ctx = ctx
	s.shutdown.budgetMu.Unlock()
	t.Cleanup(func() {
		s.shutdown.budgetMu.Lock()
		s.shutdown.ctx = nil
		s.shutdown.budgetMu.Unlock()
	})
	return ctx
}

type coldDelegateFixture struct {
	meta       schema.SessionMeta
	client     *llm.Client
	profile    *provider.Profile
	stateDir   string
	workspace  string
	adapter    *fakeAdapter
	delegateID string
	childID    string
}

func newBlockingColdDelegateRuntime(t *testing.T) (*Session, coldDelegateFixture, <-chan struct{}, chan struct{}) {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-release
		return agenttest.CommunicateResponse(true, "done")
	}})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		root.Close()
	})
	return root, fixture, entered, release
}

func newColdDelegateFixture(t *testing.T, sharedOwner string) coldDelegateFixture {
	return newColdDelegateFixtureConfigured(t, sharedOwner, nil)
}

func newColdDelegateFixtureConfigured(t *testing.T, sharedOwner string, configure func(*delegatestore.Descriptor)) coldDelegateFixture {
	t.Helper()
	return newColdDelegateFixtureConfiguredInState(t, sharedOwner, realTempDirForTest(t), configure)
}

// newColdDelegateFixtureConfiguredInState builds the cold delegate fixture
// with the parent session inside a caller-chosen state directory, so a test
// can share one state root between the parent and the session that examines
// it.
func newColdDelegateFixtureConfiguredInState(t *testing.T, sharedOwner, stateDir string, configure func(*delegatestore.Descriptor)) coldDelegateFixture {
	t.Helper()
	meta, client, profile, _, workspace, adapter := closedDelegateResourceBootstrapFixtureInState(t, stateDir)
	delegateID := identifier.MustNewDelegateID()
	childID := identifier.MustNewSessionID()
	config := meta.Config.Clone()
	config.MaxToolRoundsPerInput = 17
	config.ReasoningEffort = "high"
	config.AgentName = "subagent"
	config.ShareTasksWithChildren = sharedOwner != ""
	ownerID := ""
	if sharedOwner == "root" {
		ownerID = meta.ID
	} else if sharedOwner != "" {
		ownerID = sharedOwner
	}
	descriptor := delegatestore.Descriptor{
		ChildSessionID:                childID,
		TranscriptRef:                 bucketref.RefFor("", childID),
		OwnerSessionID:                meta.ID,
		VisibleSessionID:              meta.ID,
		Task:                          "resume from committed descriptor",
		AgentType:                     "default",
		ResolvedProfileID:             "openai",
		ResolvedModel:                 "gpt-5.2",
		FrozenRolePrompt:              defaultSubagentInstructions,
		TaskTemplates:                 []taskpkg.TaskTemplate{{Title: "Frozen workflow", Prompt: "Use committed workflow"}},
		ToolNameCeiling:               []string{"communicate"},
		WorkingDir:                    workspace,
		LocalEnvPolicy:                "default",
		Config:                        config,
		SharedTaskStoreOwnerSessionID: ownerID,
		Resumable:                     true,
	}
	if configure != nil {
		configure(&descriptor)
	}
	store, err := delegatestore.Open(delegateResourceStorePath(stateDir, meta.ID))
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = store.AppendBatch(state, []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateCreated,
		TS:         time.Unix(1_700_000_200, 0).UTC(),
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	}})
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	childMeta := meta
	childMeta.ID = childID
	childMeta.ParentSessionID = meta.ID
	childMeta.IsSubagent = true
	childMeta.Config.MaxToolRoundsPerInput = 999
	childMeta.Config.ReasoningEffort = "low"
	if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(transcriptPath(stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: meta.ID,
		Task:            descriptor.Task,
		ProfileID:       descriptor.ResolvedProfileID,
		Model:           descriptor.ResolvedModel,
		WorkingDir:      workspace,
		Depth:           1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return coldDelegateFixture{meta: meta, client: client, profile: profile, stateDir: stateDir, workspace: workspace, adapter: adapter, delegateID: delegateID, childID: childID}
}
