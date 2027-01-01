package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delivery"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/children"
	tool "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/execsupport/shellquote"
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
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.appendLocked(
		delegateControllerCreatedEvent(id, parentID),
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
		delegateRunFinishedEvent(lease, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", c.now(), delegateDeliveryID(delegateID, lease.generation), nil),
	)
	if err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
}

func emptyDelegateReconcileEvidence(c *delegateTreeController) delegateReconcileEvidence {
	requirements := c.ReconcileRequirements()
	evidence := delegateReconcileEvidence{
		evidenceVersion: requirements.evidenceVersion,
		shells:          map[string]shellRuntimeLossEvidence{},
		attention:       map[string][]string{},
	}
	for id := range requirements.shellStores {
		evidence.shells[id] = shellRuntimeLossEvidence{}
	}
	for id := range requirements.attentionTranscripts {
		evidence.attention[id] = nil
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
