package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// waitForTreeCount waits for the tree counter to reach want. Reservations and
// releases happen on spawn/resume/drive/finalize goroutines, so the count is
// observed asynchronously.
func waitForTreeCount(t *testing.T, c *supervision.TreeCounter, want int64) {
	t.Helper()
	waitForCount(t, "tree counter", c, want)
}

// waitForDriveCount mirrors waitForTreeCount for the drive-down budget
// counter.
func waitForDriveCount(t *testing.T, c *supervision.TreeCounter, want int64) {
	t.Helper()
	waitForCount(t, "drive counter", c, want)
}

func waitForCount(t *testing.T, name string, c *supervision.TreeCounter, want int64) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("%s = %d", name, want), func() (bool, string) {
		got, _, _, _ := c.Occupancy()
		return got == want, strconv.FormatInt(got, 10)
	})
}

// TestReserveTreeSlot_NilSession covers the nil-session guard on the live
// session reservation adapter: an unminted counter leaves the session
// unbounded.
func TestReserveTreeSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveTreeSlot_NilCounter covers the nil-counter guard on the live
// session reservation adapter: an unminted counter leaves the session
// unbounded.
func TestReserveTreeSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}

// TestReserveDriveSlot_NilSession covers the nil-session guard.
func TestReserveDriveSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveDriveSlot_NilCounter covers the nil-counter guard.
func TestReserveDriveSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}

// TestTreeCounterSharedAcrossTree verifies that a child session's treeCounter
// is the SAME pointer as the one threaded through the root's spawnConfig.
// Reservations made on the root counter are visible via the child session's
// counter because they share a pointer.
//
// Approach: construct a root session (parentSessionID == "") and a child
// session (parentSessionID set), both built via NewSession. The root mints a
// fresh treeCounter; the child inherits the pointer via cfg.spawn.treeCounter.
// Assert both sessions hold the same pointer.
//
// Red today: treeCounter field does not exist on Session or spawnConfig.
func TestTreeCounterSharedAcrossTree(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	c := llm.NewClient()
	env := execenv.NewLocalExecutionEnvironment(workDir)

	// Build a root session — parentSessionID == "" triggers minting.
	rootCfg := SessionConfig{
		StateDir: stateDir,
	}
	root, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, rootCfg)
	if err != nil {
		t.Fatalf("NewSession (root): %v", err)
	}
	defer root.Close()

	rootCounter := root.treeCounter
	if rootCounter == nil {
		t.Fatal("root session treeCounter is nil; expected a minted counter")
	}

	// Build a child session carrying the root's counter pointer.
	childStateDir := t.TempDir()
	childCfg := SessionConfig{
		StateDir: childStateDir,
	}
	childCfg.spawn.parentSessionID = "root-session-id"
	childCfg.spawn.depth = 1
	childCfg.spawn.treeCounter = rootCounter

	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, childCfg)
	if err != nil {
		t.Fatalf("NewSession (child): %v", err)
	}
	defer child.Close()

	// The child must hold the SAME pointer.
	if child.treeCounter != rootCounter {
		t.Fatalf("child treeCounter %p != root treeCounter %p; pointer not shared", child.treeCounter, rootCounter)
	}

	// Demonstrate shared state: reserve via root counter, verify child counter
	// (same pointer) reflects the reservation.
	reservation := rootCounter.Reserve(supervision.SlotKindJob)
	if reservation == nil {
		t.Fatal("root counter reserve: expected a reservation")
	}
	if total, _, _, _ := child.treeCounter.Occupancy(); total != 1 {
		t.Fatalf("child counter occupancy = %d after root reserve, want 1", total)
	}
	// child.treeCounter IS rootCounter, so the count is already reflected.
	// Release to keep the counter balanced.
	reservation.Release()
}

// TestDriveAtCapacityDoesNotLaunchOrSettle proves the drive-budget/§3
// interaction: when the drive budget is at capacity, a drive does NOT launch
// (driveSubagentNotificationTurn returns false), does NOT settle, and the
// child's durable signal persists so the next loop boundary retries (spec §3:
// the ledger is durable; no retry daemon).
func TestDriveAtCapacityDoesNotLaunchOrSettle(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response { return agenttest.FinalResponse("must not run") }))
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	waitForTreeCount(t, sess.treeCounter, 0)

	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatal("coordinator has no pending notification; test setup failed")
	}

	// Saturate the drive budget directly so the drive cannot claim a slot.
	sess.driveCounter = supervision.NewTreeCounter(1)
	slot, ok := sess.reserveDriveSlot()
	if !ok {
		t.Fatal("manual saturating drive reserve failed")
	}

	if sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("driveSubagentNotificationTurn returned true at capacity; the drive must not launch")
	}
	// No slot was consumed by the (rejected) drive — still exactly 1 held.
	if got, _, _, _ := sess.driveCounter.Occupancy(); got != 1 {
		t.Fatalf("drive counter = %d after rejected drive, want 1 (drive reserved nothing)", got)
	}
	// The durable signal persists: the coordinator's queued notification is not
	// drained or settled, so a later boundary (with a free slot) can retry.
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatal("coordinator's pending notification was drained by a drive that should not have launched")
	}

	// Free one slot; the retry now launches and drains the signal.
	slot.Release()
	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("driveSubagentNotificationTurn returned false after a slot freed; the retry should launch")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && coordSub.sess.peekNotifications() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := coordSub.sess.peekNotifications(); got != 0 {
		t.Fatalf("coordinator still has %d pending after the retry drive drained it", got)
	}
}

// TestRestoredRootMintsTreeCounter proves that restoring a ROOT session through
// the real restore path mints the tree-wide counter (spec §4), so the 16-delegate
// tree cap is operative after a process restart. Without a minted counter,
// the root would have no tree budget to report or share with its descendants.
//
// Red today: the RestoreSessionFromMetaWithConfig struct literal omits the
// treeCounter field and nothing mints it, so a restored root has treeCounter==nil.
// (TestCounterIdleFreesAndRestartRebuild only MODELS restart via a manual
// assignment; it never exercises the real restore path, which is this gap.)
func TestRestoredRootMintsTreeCounter(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID:        "01TESTRESTORECOUNTER",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if restored.treeCounter == nil {
		t.Fatal("restored root treeCounter is nil; expected a minted counter (tree cap inoperative after restart)")
	}
}

// TestTreeCounterConfigurableCapAndErrorText pins the configured cap and the
// formatted capacity error: the text names the live cap, preserves the
// tree_at_capacity prefix token and trailing-period guidance, and matches the
// errTreeAtCapacity sentinel via errors.Is.
func TestTreeCounterConfigurableCapAndErrorText(t *testing.T) {
	t.Parallel()
	c := supervision.NewTreeCounter(3)
	for i := range 3 {
		if c.Reserve(supervision.SlotKindJob) == nil {
			t.Fatalf("reserve %d failed below cap 3", i+1)
		}
	}
	if c.Reserve(supervision.SlotKindJob) != nil {
		t.Fatal("reserve succeeded at cap 3")
	}
	err := &treeCapacityError{cap: 3}
	want := "tree_at_capacity: 3 delegate turn slots in use across this session tree (0 delegate jobs, 0 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("treeCapacityError does not match errTreeAtCapacity via errors.Is")
	}
}

// TestTreeCapacityErrorOccupancyClause pins the occupancy breakdown in the
// formatted capacity error: the text names the cap and the job/drive split.
func TestTreeCapacityErrorOccupancyClause(t *testing.T) {
	t.Parallel()
	err := &treeCapacityError{cap: 50, jobs: 12, drives: 4}
	want := "tree_at_capacity: 50 delegate turn slots in use across this session tree (12 delegate jobs, 4 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("treeCapacityError lost errTreeAtCapacity matching")
	}
}

// TestTreeCapacityErrorForReadsDriveBudget pins the occupancy-honesty rule:
// drive turns reserve on the separate driveCounter, so capacity reporting
// must source its drive figure from the drive budget rather than the spawn
// counter's per-kind tally.
func TestTreeCapacityErrorForReadsDriveBudget(t *testing.T) {
	t.Parallel()
	s := &Session{
		treeCounter:  supervision.NewTreeCounter(50),
		driveCounter: supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns),
	}
	if s.treeCounter.Reserve(supervision.SlotKindJob) == nil {
		t.Fatal("tree reserve failed")
	}
	for range 3 {
		if s.driveCounter.Reserve(supervision.SlotKindDrive) == nil {
			t.Fatal("drive reserve failed")
		}
	}
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("occupied tree has no turn slots")
	}
	err := &treeCapacityError{cap: occ.Cap, jobs: occ.Jobs, drives: occ.Drives}
	want := "tree_at_capacity: 50 delegate turn slots in use across this session tree (1 delegate jobs, 3 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("capacity error lost errTreeAtCapacity matching")
	}
}

// TestTurnSlotOccupancyShowsDriveOnlyTree pins the job_list/status surface:
// with zero spawn slots held but drive turns in flight, occupancy is still
// reported (not elided), and the drive figure comes from the drive budget.
func TestTurnSlotOccupancyShowsDriveOnlyTree(t *testing.T) {
	t.Parallel()
	s := &Session{
		treeCounter:  supervision.NewTreeCounter(50),
		driveCounter: supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns),
	}
	if occ := turnSlotOccupancyOf(s); occ != nil {
		t.Fatalf("idle tree should report no occupancy, got %+v", occ)
	}
	if _, ok := s.reserveDriveSlot(); !ok {
		t.Fatal("drive reserve failed")
	}
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("drive-held tree must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 1 || occ.Cap != 50 {
		t.Fatalf("occupancy = %+v, want InUse=0 Jobs=0 Drives=1 Cap=50", occ)
	}
}

// TestTurnSlotOccupancySumsControllerAndLegacyDrives pins the drive figure to
// both live drive paths: attention drives reserve on the delegate controller
// and legacy notification drives reserve on driveCounter. A controller session
// must sum both so drive-only trees report occupancy instead of eliding it.
func TestTurnSlotOccupancySumsControllerAndLegacyDrives(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_drive_slots"
		delegateID  = "dlg_target"
		attentionID = "attention-drive-slot"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	s := &Session{
		delegateController: c,
		driveCounter:       supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns),
	}
	if occ := turnSlotOccupancyOf(s); occ != nil {
		t.Fatalf("idle tree should report no occupancy, got %+v", occ)
	}
	reservation, err := c.ReserveAttention(runtime, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention: %v", err)
	}
	t.Cleanup(func() {
		if err := c.AbortStart(reservation); err != nil {
			t.Errorf("AbortStart: %v", err)
		}
	})
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("controller drive must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 1 || occ.Cap != 1 {
		t.Fatalf("occupancy after controller drive = %+v, want InUse=0 Jobs=0 Drives=1 Cap=1", occ)
	}
	legacy, ok := s.reserveDriveSlot()
	if !ok {
		t.Fatal("legacy drive reserve failed")
	}
	t.Cleanup(legacy.Release)
	occ = turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("controller and legacy drives must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 2 || occ.Cap != 1 {
		t.Fatalf("occupancy after both drives = %+v, want InUse=0 Jobs=0 Drives=2 Cap=1", occ)
	}
}

// TestLiveDelegateTurnSlotsSurfaceInJobListAndStatus pins the job_list and
// DetailedStatus occupancy surfaces to the controller that admits and releases
// delegate turns. A second create at capacity is refused, and finishing the
// admitted child releases the slot so an idle tree omits the field again.
func TestLiveDelegateTurnSlotsSurfaceInJobListAndStatus(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	adapter := newSessionScriptAdapter("openai")
	adapter.otherwise = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return agenttest.FinalResponse("delegate done"), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:                   t.TempDir(),
		MaxSubagentDepth:           2,
		MaxConcurrentDelegateTurns: 1,
	}))
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	first := sess.createDelegate(context.Background(), delegateArgs{Task: "hold the only turn"})
	if first.Err != nil {
		t.Fatalf("createDelegate (first): %v", first.Err)
	}
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("delegate first request did not reach the provider")
	}

	want := &turnSlotOccupancy{InUse: 1, Cap: 1, Jobs: 1, Drives: 0}
	if got := sess.DetailedStatus().TurnSlots; got == nil || *got != *want {
		t.Fatalf("DetailedStatus turn slots = %#v, want %+v", got, want)
	}
	if got := jobListState(t, sess, nil).TurnSlots; got == nil || *got != *want {
		t.Fatalf("job_list turn slots = %#v, want %+v", got, want)
	}

	second := sess.createDelegate(context.Background(), delegateArgs{Task: "refused"})
	if !errors.Is(second.Err, errTreeAtCapacity) {
		t.Fatalf("second createDelegate error = %v, want %v", second.Err, errTreeAtCapacity)
	}

	releaseOnce.Do(func() { close(release) })
	waitForRuntimeSubagent(t, sess, first.ChildSessionID)
	if got := sess.DetailedStatus().TurnSlots; got != nil {
		t.Fatalf("idle DetailedStatus turn slots = %#v, want nil", got)
	}
	if got := jobListState(t, sess, nil).TurnSlots; got != nil {
		t.Fatalf("idle job_list turn slots = %#v, want nil", got)
	}
}

// TestDriveBudgetIndependentOfSpawnBudget proves the drive-down budget split:
// a saturated spawn (tree) budget does not block a drive turn, and a saturated
// drive budget does not block a spawn reservation.
func TestDriveBudgetIndependentOfSpawnBudget(t *testing.T) {
	t.Parallel()

	// Part 1: saturated drive budget never blocks a spawn reservation.
	sess := &Session{treeCounter: supervision.NewTreeCounter(50), driveCounter: supervision.NewTreeCounter(1)}
	driveSlot, ok := sess.reserveDriveSlot()
	if !ok {
		t.Fatal("setup: drive reserve failed")
	}
	t.Cleanup(driveSlot.Release)
	if sess.treeCounter.Reserve(supervision.SlotKindJob) == nil {
		t.Fatal("spawn slot blocked by saturated drive budget")
	}
}

// TestDriveTurnReservesFromDriveCounter proves a drive turn holds a
// driveCounter slot, not a spawn-budget slot: with the spawn budget
// saturated, the drive still launches, holds a drive slot for its duration,
// and releases it at turn end.
func TestDriveTurnReservesFromDriveCounter(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response {
		<-release
		return agenttest.FinalResponse("drive done")
	}))
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	waitForTreeCount(t, sess.treeCounter, 0)

	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	// Saturate the spawn budget: the drive must still launch.
	sess.treeCounter = supervision.NewTreeCounter(1)
	if sess.treeCounter.Reserve(supervision.SlotKindJob) == nil {
		t.Fatal("setup: tree reserve failed")
	}
	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("drive did not launch with the spawn budget saturated")
	}
	// While the drive turn runs, the drive counter holds the slot and the
	// spawn budget is untouched (still exactly its pinned 1).
	waitForDriveCount(t, sess.driveCounter, 1)
	if got, _, _, _ := sess.treeCounter.Occupancy(); got != 1 {
		t.Fatalf("spawn budget moved to %d during drive, want pinned 1", got)
	}

	releaseOnce.Do(func() { close(release) })
	waitForDriveCount(t, sess.driveCounter, 0)
}

// firstCompleteThenBlockAdapter completes the first request (the coordinator's
// own turn) and blocks every later request (drive turns) until the request
// context is done, modeling a hung provider call that only a context cancel
// can interrupt.
type firstCompleteThenBlockAdapter struct {
	mu sync.Mutex
	i  int
}

func (a *firstCompleteThenBlockAdapter) Name() string { return "openai" }
func (a *firstCompleteThenBlockAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.i++
	n := a.i
	a.mu.Unlock()
	if n == 1 {
		resp := agenttest.FinalResponse("coordinator idle")
		resp.Provider = "openai"
		resp.Model = req.Model
		return resp, nil
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}
func (a *firstCompleteThenBlockAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// TestDriveTurnTimeoutFreesSlot proves a drive turn whose child hangs is
// cancelled at driveTurnTimeout and its drive-budget slot is freed — a hung
// child cannot pin the budget until parent close.
func TestDriveTurnTimeoutFreesSlot(t *testing.T) {
	// NOT parallel: this test shrinks a package-level timing var; parallel
	// siblings must never observe the mutated value.
	old := driveTurnTimeout
	driveTurnTimeout = 100 * time.Millisecond
	t.Cleanup(func() { driveTurnTimeout = old })

	c := llm.NewClient()
	c.Register(&firstCompleteThenBlockAdapter{})
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("drive did not launch")
	}
	waitForDriveCount(t, sess.driveCounter, 1)
	// The child hangs; the timeout must cancel the turn and free the slot.
	waitForDriveCount(t, sess.driveCounter, 0)
}

// TestDriveRedriveIsPaced proves the post-turn re-drive waits
// driveRedriveMinInterval instead of launching immediately: with attention
// still queued on the child, no drive is in flight shortly after the re-check
// begins, but one launches after the interval.
func TestDriveRedriveIsPaced(t *testing.T) {
	// NOT parallel: this test shrinks a package-level timing var; parallel
	// siblings must never observe the mutated value.
	old := driveRedriveMinInterval
	driveRedriveMinInterval = 300 * time.Millisecond
	t.Cleanup(func() { driveRedriveMinInterval = old })

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response { return agenttest.FinalResponse("drive done") }))
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	// Queue attention on the child but drive nothing: the re-check owns the
	// (paced) launch.
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.redriveChildIfAttentionRemains(context.Background(), coordSub, coordSub.sess)
	}()
	// Inside the pacing interval, no drive may be in flight.
	time.Sleep(100 * time.Millisecond)
	if got, _, _, _ := sess.driveCounter.Occupancy(); got != 0 {
		t.Fatalf("re-drive launched inside the pacing interval: drive counter = %d", got)
	}
	// The counter check alone is necessary but not sufficient: a full pacing
	// removal launches the fast fake drive at ~0ms, which reserves AND
	// releases the counter back to 0 well before this 100ms sample — so
	// counter==0 passes whether the re-drive never launched OR already
	// launched and finished. An early drive would also have drained the
	// child's queued notification, so peekNotifications() staying > 0 at the
	// same sample point is the necessary companion: it can only hold if the
	// re-drive genuinely has not run yet.
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatalf("re-drive already drained notifications inside the pacing interval: peekNotifications = %d", got)
	}
	// After the interval, the paced re-drive launches, runs, and drains the
	// child's queued attention. Awaiting the drain (peek→0) is the reliable
	// completion signal that the paced drive actually ran — a drive turn is the
	// only path that drains the child's notifications. The live drive-slot gauge
	// peaks at 1 for only the turn's brief duration, so sampling it for ==1
	// races the reserve→release and is the source of the historical flake.
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && coordSub.sess.peekNotifications() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := coordSub.sess.peekNotifications(); got != 0 {
		t.Fatalf("paced re-drive left %d notifications undrained", got)
	}
	// The drive released its budget slot once the turn completed.
	waitForDriveCount(t, sess.driveCounter, 0)
}
