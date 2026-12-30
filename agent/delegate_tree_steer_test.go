package agent

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
	if snapshot.requirement != delegateCompletionReportRequired {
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
	if before.requirement != delegateCompletionAttentionOnly {
		t.Fatalf("late steering escalated first request to %v, want attention-only", before.requirement)
	}

	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("complete next model request: %v", err)
	}
	after, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot after next request: %v", err)
	}
	if after.requirement != delegateCompletionReportRequired {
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
	c.live[lease.delegateID].runtime = runtime
	c.live[lease.delegateID].binding.runtime = runtime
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
	c.live[lease.delegateID].runtime = runtime
	c.live[lease.delegateID].binding.runtime = runtime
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
	c.live[lease.delegateID].runtime = runtime
	c.live[lease.delegateID].binding.runtime = runtime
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
	c.live[lease.delegateID].runtime = runtime
	c.live[lease.delegateID].binding.runtime = runtime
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
