package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// ---------------------------------------------------------------------------
// delegatestore.AttentionProjectionEligible
// ---------------------------------------------------------------------------

func TestDelegateAttentionProjectionEligibleNilAggregate(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{"dlg_1": nil}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for nil aggregate")
	}
}

func TestDelegateAttentionProjectionEligibleNotResumable(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{Resumable: false},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for non-resumable")
	}
}

func TestDelegateAttentionProjectionEligiblePendingStop(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{Resumable: true, PendingStopSeq: 5},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for pending stop")
	}
}

func TestDelegateAttentionProjectionEligiblePhaseClosed(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{Resumable: true, Phase: delegatestore.PhaseClosed},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for closed phase")
	}
}

func TestDelegateAttentionProjectionEligiblePhaseStopping(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{Resumable: true, Phase: delegatestore.PhaseStopping},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for stopping phase")
	}
}

func TestDelegateAttentionProjectionEligibleEligible(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{Resumable: true, Phase: delegatestore.PhaseIdle},
	}
	if !delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected true for eligible delegate")
	}
}

func TestDelegateAttentionProjectionEligibleAncestorNotResumable(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"},
		},
		"dlg_parent": &delegatestore.Aggregate{Resumable: false},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for non-resumable ancestor")
	}
}

func TestDelegateAttentionProjectionEligibleAncestorNil(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_missing"},
		},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for nil ancestor")
	}
}

func TestDelegateAttentionProjectionEligibleAncestorEligible(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"},
		},
		"dlg_parent": &delegatestore.Aggregate{Resumable: true, Phase: delegatestore.PhaseIdle},
	}
	if !delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected true for eligible with resumable ancestor")
	}
}

func TestDelegateAttentionProjectionEligibleCycle(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_2"},
		},
		"dlg_2": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"},
		},
	}
	if delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected false for cycle")
	}
}

func TestDelegateAttentionProjectionEligibleEmptyParent(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{
			Resumable:  true,
			Phase:      delegatestore.PhaseIdle,
			Descriptor: delegatestore.Descriptor{ParentDelegateID: ""},
		},
	}
	if !delegatestore.AttentionProjectionEligible(state, "dlg_1") {
		t.Fatalf("expected true for empty parent (root delegate)")
	}
}

// TestDelegateAttentionProjectionEligible covers the pure helper function.
func TestDelegateAttentionProjectionEligible(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
	c.mu.Lock()
	durable := c.durable
	c.mu.Unlock()
	// An idle delegate should be eligible.
	if !delegatestore.AttentionProjectionEligible(durable, "dlg_idle") {
		t.Fatal("expected idle delegate to be eligible")
	}
	// Nonexistent delegate: not eligible.
	if delegatestore.AttentionProjectionEligible(durable, "nonexistent") {
		t.Fatal("expected nonexistent delegate to NOT be eligible")
	}
}

// ---------------------------------------------------------------------------
// noteDelegateAttentionLocked (through noteDelegateAttentionForTest)
// ---------------------------------------------------------------------------

func TestNoteDelegateAttentionLockedEmptyDelegateID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.noteDelegateAttentionForTest("", "att_1") {
		t.Fatalf("expected false for empty delegate ID")
	}
}

func TestNoteDelegateAttentionLockedEmptyAttentionID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{"dlg_1": {}},
	}
	if c.noteDelegateAttentionForTest("dlg_1", "") {
		t.Fatalf("expected false for empty attention ID")
	}
}

func TestNoteDelegateAttentionLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	if c.noteDelegateAttentionForTest("dlg_missing", "att_1") {
		t.Fatalf("expected false for nil aggregate")
	}
}

func TestNoteDelegateAttentionLockedNew(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	if !c.noteDelegateAttentionForTest("dlg_1", "att_1") {
		t.Fatalf("expected true for new attention")
	}
	if got := c.attentionWakeIDsForTest("dlg_1"); len(got) != 1 {
		t.Fatalf("queue holds %v, want 1 attention ID", got)
	}
	if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; !committed {
		t.Fatal("noting new attention did not mark its wake committed")
	}
	c.mu.Lock()
	needsAttention := c.durable["dlg_1"].NeedsAttention
	c.mu.Unlock()
	if !needsAttention {
		t.Fatal("noting new attention did not derive NeedsAttention from its row")
	}
}

func TestNoteDelegateAttentionLockedDuplicate(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", true)
	if c.noteDelegateAttentionForTest("dlg_1", "att_1") {
		t.Fatalf("expected false for duplicate attention")
	}
}

// A start commit copies the rows its generation carries into the durable queue
// uncommitted. Committing one of them for the first time is new attention to
// the drive: it reports true, so the caller knows the wake published, and the
// row takes the committed mark its arm's wake owns.
func TestNoteDelegateAttentionLockedCommitsACopiedRider(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", false)
	if !c.noteDelegateAttentionForTest("dlg_1", "att_1") {
		t.Fatalf("expected true for a copied rider's first commit")
	}
	if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; !committed {
		t.Fatal("the copied rider was not marked committed")
	}
	if got := c.attentionWakeIDsForTest("dlg_1"); len(got) != 1 {
		t.Fatalf("committing the rider changed the queue to %v, want its one row", got)
	}
}

// ---------------------------------------------------------------------------
// forgetDelegateAttentionLocked
// ---------------------------------------------------------------------------

func TestForgetDelegateAttentionLocked(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", true)
	c.seedAttentionRowForTest("dlg_1", "att_2", true)
	c.mu.Lock()
	err := c.forgetDelegateAttentionLocked("dlg_1", "att_1")
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("forget att_1: %v", err)
	}
	if _, exists := attentionWakeIDsOf(c, "dlg_1")["att_1"]; exists {
		t.Fatalf("expected att_1 to be resolved")
	}
	if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; committed {
		t.Fatalf("forgetting att_1 left its committed row behind")
	}
	if ids := c.attentionWakeIDsForTest("dlg_1"); len(ids) != 1 {
		t.Fatalf("queue = %v, want dlg_1 to still owe att_2", ids)
	}
}

func TestForgetDelegateAttentionLockedLastID(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", true)
	c.mu.Lock()
	err := c.forgetDelegateAttentionLocked("dlg_1", "att_1")
	rows := len(c.durable["dlg_1"].PendingAttention)
	needsAttention := c.durable["dlg_1"].NeedsAttention
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("forget att_1: %v", err)
	}
	if rows != 0 {
		t.Fatalf("expected an empty queue once the last ID is forgotten, got %d rows", rows)
	}
	if needsAttention {
		t.Fatal("forgetting the last row left NeedsAttention raised")
	}
}

func TestForgetDelegateAttentionLockedNonExistent(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", true)
	c.mu.Lock()
	before := c.durable["dlg_1"].ProjectionRevision
	err := c.forgetDelegateAttentionLocked("dlg_1", "att_missing")
	after := c.durable["dlg_1"].ProjectionRevision
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("forgetting a missing ID: %v", err)
	}
	if after != before {
		t.Fatalf("forgetting a missing ID appended an event: revision %d -> %d", before, after)
	}
	if _, kept := attentionWakeIDsOf(c, "dlg_1")["att_1"]; !kept {
		t.Fatal("forgetting a missing ID resolved an existing row")
	}
}

// ---------------------------------------------------------------------------
// hasPendingDelegateAttention
// ---------------------------------------------------------------------------

func TestHasPendingDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.hasPendingDelegateAttention() {
		t.Fatalf("expected false for nil controller")
	}
}

func TestHasPendingDelegateAttentionEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		attention: map[string]*delegateAttentionState{},
		durable:   map[string]*delegatestore.Aggregate{},
	}
	if c.hasPendingDelegateAttention() {
		t.Fatalf("expected false for empty")
	}
}

func TestHasPendingDelegateAttentionWithPending(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {
				Resumable: true,
				Phase:     delegatestore.PhaseIdle,
				PendingAttention: []delegatestore.PendingAttention{
					{AttentionID: "att_1", Committed: true},
				},
			},
		},
	}
	if !c.hasPendingDelegateAttention() {
		t.Fatalf("expected true for pending attention")
	}
}

func TestHasPendingDelegateAttentionNotResumable(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {
				Resumable: false,
				PendingAttention: []delegatestore.PendingAttention{
					{AttentionID: "att_1", Committed: true},
				},
			},
		},
	}
	if c.hasPendingDelegateAttention() {
		t.Fatalf("expected false for non-resumable")
	}
}

func TestHasPendingDelegateAttentionClosedPhase(t *testing.T) {
	t.Parallel()
	// The fold cannot produce {Resumable: true, Phase: PhaseClosed}: every
	// transition into PhaseClosed requires a non-resumable delegate. Build the
	// fixture through the controller's own append/fold path.
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_1", "")
	if !c.noteDelegateAttention("dlg_1", "att_1") {
		t.Fatal("note delegate attention")
	}
	closeDelegateControllerResumability(t, c, "dlg_1", "test-closure")
	c.mu.Lock()
	aggregate := c.durable["dlg_1"]
	c.mu.Unlock()
	if aggregate == nil || aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed {
		t.Fatalf("folded closed aggregate = %#v, want closed and not resumable", aggregate)
	}
	if c.hasPendingDelegateAttention() {
		t.Fatalf("expected false for a closed delegate's retained wake")
	}
}

func TestHasPendingDelegateAttentionEmptyQueue(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Resumable: true},
		},
	}
	if c.hasPendingDelegateAttention() {
		t.Fatalf("expected false for an empty queue")
	}
}

// TestHasPendingDelegateAttention_NoPending covers the path where there are
// no pending attention IDs.
func TestHasPendingDelegateAttention_NoPending(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
	if c.hasPendingDelegateAttention() {
		t.Fatal("expected false with no pending attention")
	}
}

// ---------------------------------------------------------------------------
// hasRunnableDelegateAttention
// ---------------------------------------------------------------------------

func TestHasRunnableDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.hasRunnableDelegateAttention() {
		t.Fatalf("expected false for nil controller")
	}
}

func TestHasRunnableDelegateAttentionEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		attention: map[string]*delegateAttentionState{},
		durable:   map[string]*delegatestore.Aggregate{},
	}
	if c.hasRunnableDelegateAttention() {
		t.Fatalf("expected false for empty")
	}
}

// ---------------------------------------------------------------------------
// retryDelegateAttentionLater
// ---------------------------------------------------------------------------

func TestRetryDelegateAttentionLaterNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	c.retryDelegateAttentionLater() // should be a no-op
}

func TestRetryDelegateAttentionLaterNilRoot(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	c.retryDelegateAttentionLater() // should be a no-op
}

// ---------------------------------------------------------------------------
// nextIdleDelegateAttention
// ---------------------------------------------------------------------------

func TestNextIdleDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, _, ok := c.nextIdleDelegateAttention()
	if ok {
		t.Fatalf("expected false for nil controller")
	}
}

func TestNextIdleDelegateAttentionEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		attention: map[string]*delegateAttentionState{},
		durable:   map[string]*delegatestore.Aggregate{},
	}
	_, _, ok := c.nextIdleDelegateAttention()
	if ok {
		t.Fatalf("expected false for empty")
	}
}

// TestNextIdleDelegateAttention_NoPending covers the path where there are
// no pending attention IDs.
func TestNextIdleDelegateAttention_NoPending(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
	_, _, pending := c.nextIdleDelegateAttention()
	if pending {
		t.Fatal("expected pending=false with no attention")
	}
}

// ---------------------------------------------------------------------------
// permanentlyFencedDelegateAttention
// ---------------------------------------------------------------------------

func TestPermanentlyFencedDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.permanentlyFencedDelegateAttention() != nil {
		t.Fatalf("expected nil for nil controller")
	}
}

// TestPermanentlyFencedDelegateAttention covers the method with no fenced
// delegates.
func TestPermanentlyFencedDelegateAttention(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
	plans := c.permanentlyFencedDelegateAttention()
	if len(plans) != 0 {
		t.Fatalf("expected 0 fenced plans, got %d", len(plans))
	}
}

// ---------------------------------------------------------------------------
// noteDelegateAttention (public, nil-safe)
// ---------------------------------------------------------------------------

func TestNoteDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.noteDelegateAttention("dlg_1", "att_1") {
		t.Fatalf("expected false for nil controller")
	}
}

// ---------------------------------------------------------------------------
// tryOpenDelegateAttention nil/empty
// ---------------------------------------------------------------------------

func TestTryOpenDelegateAttentionNilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, _, _, _, err := c.tryOpenDelegateAttention("dlg_1", "att_1")
	if err == nil || !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable, got %v", err)
	}
}

func TestTryOpenDelegateAttentionEmptyDelegateID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	_, _, _, _, err := c.tryOpenDelegateAttention("", "att_1")
	if err == nil || !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable, got %v", err)
	}
}

func TestTryOpenDelegateAttentionEmptyAttentionID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	_, _, _, _, err := c.tryOpenDelegateAttention("dlg_1", "")
	if err == nil || !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable, got %v", err)
	}
}

func TestTryOpenDelegateAttentionNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	_, _, _, _, err := c.tryOpenDelegateAttention("dlg_missing", "att_1")
	if err == nil || !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable for nil aggregate, got %v", err)
	}
}

func TestTryOpenDelegateAttentionAlreadyExists(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_1")
	c.seedAttentionRowForTest("dlg_1", "att_1", true)
	added, blocker, _, emit, err := c.tryOpenDelegateAttention("dlg_1", "att_1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if added {
		t.Fatalf("expected added=false for a committed row")
	}
	if blocker != nil {
		t.Fatalf("expected nil blocker")
	}
	if emit {
		t.Fatalf("expected emit=false")
	}
}

// ---------------------------------------------------------------------------
// delegateAttentionWillRaiseLocked
// ---------------------------------------------------------------------------

func TestDelegateAttentionWillRaiseLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_missing") {
		t.Fatalf("expected false for a nil aggregate")
	}
}

func TestDelegateAttentionWillRaiseLockedNeedsAttention(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {NeedsAttention: true, Resumable: true, Phase: delegatestore.PhaseIdle},
		},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected false when NeedsAttention is already raised")
	}
}

func TestDelegateAttentionWillRaiseLockedNotResumable(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {NeedsAttention: false, Resumable: false},
		},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected false for a non-resumable delegate")
	}
}

func TestDelegateAttentionWillRaiseLockedPendingStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {NeedsAttention: false, Resumable: true, PendingStopSeq: 5},
		},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected false for a pending stop")
	}
}

func TestDelegateAttentionWillRaiseLockedPhaseClosed(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseClosed},
		},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected false for a closed phase")
	}
}

func TestDelegateAttentionWillRaiseLockedPhaseStopping(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseStopping},
		},
	}
	if c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected false for a stopping phase")
	}
}

func TestDelegateAttentionWillRaiseLockedEligible(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {
				NeedsAttention: false,
				Resumable:      true,
				Phase:          delegatestore.PhaseIdle,
			},
		},
	}
	if !c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected true for an eligible delegate with an empty queue")
	}
}

// A queued row with the projection still false is exactly the inconsistent
// state the next queue-changing event repairs: the projection is derived from
// the unheld rows, so the raise is still owed.
func TestDelegateAttentionWillRaiseLockedRepairsAnUnraisedQueuedRow(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {
				NeedsAttention: false,
				Resumable:      true,
				Phase:          delegatestore.PhaseIdle,
				PendingAttention: []delegatestore.PendingAttention{
					{AttentionID: "att_1", Committed: true},
				},
			},
		},
	}
	if !c.delegateAttentionWillRaiseLocked("dlg_1") {
		t.Fatalf("expected true: the unraised pending row still owes its projection")
	}
}

// ---------------------------------------------------------------------------
// delegateAttentionWakeEligibleLocked
// ---------------------------------------------------------------------------

func TestDelegateAttentionWakeEligibleLockedClosing(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		closing: true,
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for closing controller")
	}
}

func TestDelegateAttentionWakeEligibleLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_missing") {
		t.Fatalf("expected false for nil aggregate")
	}
}

func TestDelegateAttentionWakeEligibleLockedNotIdle(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseRunning, Resumable: true},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for non-idle phase")
	}
}

func TestDelegateAttentionWakeEligibleLockedNotResumable(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: false},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for non-resumable")
	}
}

func TestDelegateAttentionWakeEligibleLockedPendingStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true, PendingStopSeq: 3},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for pending stop")
	}
}

func TestDelegateAttentionWakeEligibleLockedWithBinding(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true},
		},
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: &delegateRuntimeBinding{}},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for live with binding")
	}
}

func TestDelegateAttentionWakeEligibleLockedWithRecovery(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true},
		},
		live: map[string]*delegateLiveState{
			"dlg_1": {recoveryRequired: true},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for recoveryRequired")
	}
}

func TestDelegateAttentionWakeEligibleLockedEligible(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true},
		},
	}
	if !c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected true for eligible delegate")
	}
}

func TestDelegateAttentionWakeEligibleLockedWithAttentionReservation(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true},
		},
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1", trigger: delegatestore.TriggerAttention},
		},
	}
	if !c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected true for attention reservation")
	}
}

func TestDelegateAttentionWakeEligibleLockedWithNonAttentionReservation(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true},
		},
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1", trigger: delegatestore.TriggerOwnerInput},
		},
	}
	if c.delegateAttentionWakeEligibleLocked("dlg_1") {
		t.Fatalf("expected false for non-attention reservation")
	}
}

// A finalizer can read a pending row, lose the controller lock to a stop that
// resolves or discards it, and then arm that stale identity. The arm must see
// the journal resolution under c.mu and become a clean no-op, while a fresh
// delivery still queues and raises NeedsAttention.
func TestOpenDelegateAttentionIgnoresResolvedRow(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	const (
		staleID = "attention-resolved-late"
		freshID = "attention-fresh-after-resolved"
	)
	if !c.noteDelegateAttentionForTest("dlg_target", staleID) {
		t.Fatal("seed the stale attention row")
	}
	if err := c.forgetDelegateAttention("dlg_target", staleID); err != nil {
		t.Fatalf("resolve the stale attention row: %v", err)
	}
	added, err := c.openDelegateAttention("dlg_target", staleID)
	if err != nil || added {
		t.Fatalf("late arm of a resolved row = added:%t err:%v, want a no-op", added, err)
	}
	if rows := pendingAttentionRowsForTest(t, c, "dlg_target"); len(rows) != 0 {
		t.Fatalf("resolved row was resurrected: %#v", rows)
	}
	if needsAttentionForTest(t, c, "dlg_target") {
		t.Fatal("late arm of a resolved row raised NeedsAttention")
	}

	added, err = c.openDelegateAttention("dlg_target", freshID)
	if err != nil || !added {
		t.Fatalf("fresh arm = added:%t err:%v, want the row queued and its wake raised", added, err)
	}
	rows := pendingAttentionRowsForTest(t, c, "dlg_target")
	if len(rows) != 1 || rows[0].AttentionID != freshID || !rows[0].Committed {
		t.Fatalf("fresh delivery rows = %#v, want one committed %q row", rows, freshID)
	}
	if !needsAttentionForTest(t, c, "dlg_target") {
		t.Fatal("fresh arm did not raise NeedsAttention")
	}
}

// ---------------------------------------------------------------------------
// Attention resolution persistence
// ---------------------------------------------------------------------------

func TestDelegateAttentionResolutionConstants(t *testing.T) {
	t.Parallel()
	if attentionfold.Consumed != "consumed" {
		t.Fatalf("attentionfold.Consumed = %q", attentionfold.Consumed)
	}
	if attentionfold.Discarded != "discarded" {
		t.Fatalf("attentionfold.Discarded = %q", attentionfold.Discarded)
	}
}

func TestDelegateAttentionSchemaStrictRoundTrip(t *testing.T) {
	t.Parallel()
	entries := [][]byte{
		[]byte(`{"kind":"entry","seq":0,"turn":{"kind":"STEERING","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_id":"shell:job-shell:terminal-1"}}`),
		[]byte(`{"kind":"entry","seq":1,"turn":{"kind":"ATTENTION_RESOLUTION","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_resolution":{"attention_id":"shell:job-shell:terminal-1","disposition":"discarded"}}}`),
	}
	for _, raw := range entries {
		entry, err := transcript.DecodeEntry(raw)
		if err != nil {
			t.Fatalf("strict decode %s: %v", raw, err)
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal decoded entry: %v", err)
		}
		if bytes.Contains(raw, []byte(`"attention_id"`)) && !bytes.Contains(encoded, []byte(`"attention_id"`)) {
			t.Fatalf("private attention identity was dropped: %s", encoded)
		}
	}
}

// ---------------------------------------------------------------------------
// Restored attention cleanup
// ---------------------------------------------------------------------------

// newIdleDelegateWithColdAttention seeds an idle dlg_target controller whose
// cold transcript carries attentionID, the state a restored delegate is in.
func newIdleDelegateWithColdAttention(t *testing.T, attentionID string) *delegateTreeController {
	t.Helper()
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", attentionID)
	return c
}

// stopAndReconcileAttention stops dlg_target through the real stop path and
// returns the attention cleanup plans Reconcile produced.
func stopAndReconcileAttention(t *testing.T, c *delegateTreeController) ([]delegateAttentionCleanupPlan, error) {
	t.Helper()
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	return plans.attention, err
}

func TestDelegateControllerCloseExecutesColdAttentionCleanup(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-close")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close with synchronously repairable attention: %v", err)
	}
	// Close resolves the cold row in delegatestore; no transcript marker is
	// written, so the journal is the record of the repair.
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-close"]
	pendingRows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_target"].PendingAttention...)
	c.mu.Unlock()
	if !resolved || len(pendingRows) != 0 {
		t.Fatalf("attention after close resolved=%t pending=%#v, want the journal resolution", resolved, pendingRows)
	}
}

// A restart between a busy-class refusal and the retry that would present the
// reopened row must not read the transcript as one delegate owing two
// generations: the consume markers the failed starts left behind claim the
// same unjournaled generation — the source's claim and the reopened row's own
// claim, one reopen identity deeper per refusal — and both are superseded by
// the pending row their reopens re-delivered. The restore read skips any
// claim whose reopen row exists as pending content: the reopened row presents
// through the ordinary pending path, so admitting the superseded source would
// double-present the report, and the chain's second claim would read as a
// second owed generation — an error that recurs on every restart, because
// nothing rewrites the transcript.
func TestDelegateAttentionRestoreSkipsSupersededResumeClaims(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const chainedID = "dlg_reopen_chain"
	const singleID = "dlg_reopen_single"
	seedDelegateControllerIdle(t, c, chainedID, "")
	seedDelegateControllerIdle(t, c, singleID, "")

	const report = "the retained child's report"
	chainedPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+chainedID+".transcript.jsonl")
	const source = "delegate:chain-source"
	firstReopen := conversation.ReopenID(source, 1)
	secondReopen := conversation.ReopenID(firstReopen, 1)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, source, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, firstReopen, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, secondReopen, report)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, source, 1)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, firstReopen, 1)

	singlePath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+singleID+".transcript.jsonl")
	const singleSource = "delegate:single-source"
	singleReopen := conversation.ReopenID(singleSource, 1)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleSource, report)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleReopen, report)
	appendColdConsumedClaim(t, singlePath, "child-"+singleID, singleSource, 1)

	owed, err := c.owedAttentionStartsFromTranscripts()
	if err != nil {
		t.Fatalf("restore read of a reopen-chain transcript: %v", err)
	}
	for _, start := range owed {
		if start.delegateID == chainedID || start.delegateID == singleID {
			t.Fatalf("restore admitted generation %d for superseded attention %q on %s; the pending reopened row owns the presentation",
				start.generation, start.attentionID, start.delegateID)
		}
	}
	// The reopened rows are what the restart presents: one pending row per
	// delegate, the deepest chain member, and the superseded sources resolved.
	chainedFold, foldErr := attentionfold.Read(chainedPath, "child-"+chainedID)
	if foldErr != nil {
		t.Fatalf("read the chained delegate's fold: %v", foldErr)
	}
	if pending := chainedFold.PendingIDs(); len(pending) != 1 || pending[0] != secondReopen {
		t.Fatalf("the chained delegate's pending attention = %#v, want only the twice-reopened row %q", pending, secondReopen)
	}
	singleFold, foldErr := attentionfold.Read(singlePath, "child-"+singleID)
	if foldErr != nil {
		t.Fatalf("read the single-reopen delegate's fold: %v", foldErr)
	}
	if pending := singleFold.PendingIDs(); len(pending) != 1 || pending[0] != singleReopen {
		t.Fatalf("the single-reopen delegate's pending attention = %#v, want only the reopened row %q", pending, singleReopen)
	}
}

func TestDelegateAttentionAppendFailureLeavesStopPending(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-failure")
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
	}
	// The discard appends its resolution to delegatestore; a failed journal
	// append must leave the stop pending rather than complete it.
	journalDown := errors.New("delegate journal unavailable")
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.AttentionResolved != nil && event.AttentionResolved.AttentionID == "attention-failure" {
				return journalDown
			}
		}
		return nil
	}
	t.Cleanup(func() { c.appendFault = nil })
	if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, journalDown) {
		t.Fatalf("attention cleanup with a failing journal = %v, want %v", err, journalDown)
	}
	if c.stop == nil {
		t.Fatal("attention append failure completed stop")
	}
}

func TestDelegateAttentionCleanupRejectsNilRuntimeReplacementAndStaleEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*delegateTreeController)
	}{
		{
			name: "nil runtime replaced",
			mutate: func(c *delegateTreeController) {
				c.live["dlg_target"] = &delegateLiveState{runtime: &Session{}}
				c.evidenceVersion++
			},
		},
		{
			name: "evidence version changed",
			mutate: func(c *delegateTreeController) {
				c.evidenceVersion++
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newIdleDelegateWithColdAttention(t, "attention-stale")
			plans, err := stopAndReconcileAttention(t, c)
			if err != nil || len(plans) != 1 || plans[0].runtime != nil {
				t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
			}
			c.mu.Lock()
			test.mutate(c)
			c.mu.Unlock()
			if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("stale cleanup error = %v, want stale lease", err)
			}
			// A rejected cleanup resolves nothing: the journal never records the
			// stale report and the stop stays pending.
			c.mu.Lock()
			_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-stale"]
			stopPending := c.stop != nil
			c.mu.Unlock()
			if resolved || !stopPending {
				t.Fatalf("stale report state resolved=%t stopPending=%t, want unresolved and pending", resolved, stopPending)
			}
		})
	}
}

// TestReconcileDelegateAttentionFromTranscripts_Empty covers the happy path
// with no eligible delegates (lines 70-76, 96-100).
func TestReconcileDelegateAttentionFromTranscripts_Empty(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Live attention cleanup
// ---------------------------------------------------------------------------

func TestDelegateAttentionCleanupRejectsReplacedRuntime(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-stale")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	originalWriter, _, err := transcript.OpenWriterForSession(path, "child-dlg_target")
	if err != nil {
		t.Fatalf("OpenWriterForSession original runtime: %v", err)
	}
	defer func() { _ = originalWriter.Close() }()
	original := &Session{id: "child-dlg_target", stateDir: c.stateDir, transcript: originalWriter}
	original.recorder.Attach()
	c.live["dlg_target"] = &delegateLiveState{runtime: original}
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 || plans[0].runtime != original {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
	}
	c.mu.Lock()
	c.live["dlg_target"].runtime = &Session{}
	c.evidenceVersion++
	c.mu.Unlock()
	if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("cleanup after runtime replacement = %v, want stale lease", err)
	}
	if c.stop == nil {
		t.Fatal("stale runtime report completed stop")
	}
}

func TestDelegateControllerLiveAttentionCleanupKeepsOneWriterSequence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	sessionID := "child-dlg_target"
	path := schema.SessionTranscriptPath(c.stateDir, sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	runtime := &Session{id: sessionID, stateDir: c.stateDir, transcript: writer}
	runtime.recorder.Attach()
	attention := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	attention.AttentionID = "attention-live"
	if err := runtime.writeTranscriptDurable(attention); err != nil {
		t.Fatalf("write attention: %v", err)
	}
	c.live["dlg_target"] = &delegateLiveState{runtime: runtime}
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 || plans[0].runtime != runtime {
		t.Fatalf("attention plans = %#v err=%v", plans, err)
	}
	if err := c.executeDelegateAttentionCleanup(plans[0]); err != nil {
		t.Fatalf("execute live cleanup: %v", err)
	}
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-live"]
	c.mu.Unlock()
	if !resolved {
		t.Fatal("live cleanup did not resolve the row in the journal")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect after live cleanup: %v", err)
	}
	if _, err := c.Reconcile(evidence); err != nil {
		t.Fatalf("complete stop after live cleanup: %v", err)
	}
	if c.stop != nil {
		t.Fatalf("stop remained after live cleanup: %#v", c.stop)
	}
	ordinary := schema.NewTurn(schema.TurnSteering, llm.User("resident write after cleanup"))
	if err := runtime.writeTranscriptDurable(ordinary); err != nil {
		t.Fatalf("resident write after cleanup: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}
	reopened, entries, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("reopen one-writer transcript: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened writer: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entry count = %d, want attention and the resident write", len(entries))
	}
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d sequence = %d, want %d", i, entry.Seq, i)
		}
	}
	if entries[1].Turn.Message.Text() != "resident write after cleanup" {
		t.Fatalf("one-writer entry order = %#v", entries)
	}
}

func TestDelegateControllerStopRescansAttentionCreatedByCancellation(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-before-cancel")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c.live["dlg_target"].binding.cancel = func() {
		appendDelegateAttentionTurn(t, path, "child-dlg_target", "attention-from-cancel")
		if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
			t.Fatalf("FinishGeneration from cancellation: %v", err)
		}
	}
	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.drainStopForClose(ctx, c.stopForResult(result)); err != nil {
		t.Fatalf("drain cancellation attention: %v", err)
	}
	// The drain resolves both rows in delegatestore -- the one the evidence
	// snapshot carried and the one cancellation created after it -- and the
	// transcript keeps both messages because a child resolution writes no marker.
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	stopPending := c.stop != nil
	resolved := make([]bool, 0, 2)
	for _, attentionID := range []string{"attention-before-cancel", "attention-from-cancel"} {
		_, done := aggregate.ResolvedAttention[attentionID]
		resolved = append(resolved, done)
	}
	pendingRows := append([]delegatestore.PendingAttention(nil), aggregate.PendingAttention...)
	c.mu.Unlock()
	if !resolved[0] || !resolved[1] || len(pendingRows) != 0 || stopPending {
		t.Fatalf("attention after the drain resolved=%v pending=%#v stopPending=%t, want both resolved and the stop complete", resolved, pendingRows, stopPending)
	}
}

// ---------------------------------------------------------------------------
// Owed attention admission and cleanup guards
// ---------------------------------------------------------------------------

func TestTakeOwedAttentionAdmissionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.takeOwedAttentionAdmission() {
		t.Fatalf("expected false for nil controller")
	}
}

func TestTakeOwedAttentionAdmissionFalse(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{owedAdmission: false}
	if c.takeOwedAttentionAdmission() {
		t.Fatalf("expected false when owedAdmission is false")
	}
}

func TestTakeOwedAttentionAdmissionTrue(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{owedAdmission: true}
	if !c.takeOwedAttentionAdmission() {
		t.Fatalf("expected true when owedAdmission is true")
	}
	// Should be consumed
	if c.owedAdmission {
		t.Fatalf("expected owedAdmission to be consumed (set to false)")
	}
}

func TestOwedAttentionStartsFromTranscriptsNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, err := c.owedAttentionStartsFromTranscripts()
	if err == nil || err.Error() != "delegate controller is nil" {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

func TestRepairPermanentlyUnreachableDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := repairPermanentlyUnreachableDelegateAttention(c)
	if err == nil || err.Error() != "delegate controller is nil" {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

func TestExecuteDelegateAttentionCleanupStabilizeNilRuntime(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	plan := delegateAttentionCleanupPlan{
		stabilize: true,
		runtime:   nil,
	}
	err := c.executeDelegateAttentionCleanup(plan)
	if err == nil || !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("expected errDelegateDeliveryReceiverUnavailable, got %v", err)
	}
}

// A daemon killed between creating a delegate's transcript and writing its
// header leaves a file without a complete first line. The root session must
// still start.
func TestDelegateAttentionRepairAcceptsTranscriptWithoutHeader(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			const childID = "child"
			path := transcriptPath(stateDir, childID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			controller := &delegateTreeController{
				stateDir:      stateDir,
				rootSessionID: "root",
				now:           time.Now,
				durable: delegatestore.State{"dlg": {
					Phase:      delegatestore.PhaseClosed,
					Descriptor: delegatestore.Descriptor{ChildSessionID: childID, TranscriptRef: bucketref.RefFor("", childID)},
				}},
			}
			if err := repairPermanentlyUnreachableDelegateAttention(controller); err != nil {
				t.Fatalf("a delegate that recorded nothing stops its root session: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// The start reads the transcript of every delegate, closes the one that never
// recorded anything and repairs what the closing fences off. It succeeds, and
// so does every later one. The delegate beside it stays usable.
func TestSessionStartsBesideADelegateThatRecordedNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
			seedStableAttentionRepairDelegate(t, c, "dlg_blank", "", true)
			seedStableAttentionRepairDelegate(t, c, "dlg_sound", "", true)
			path := transcriptPath(c.stateDir, "child-dlg_blank")
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_sound"})
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			copyDelegateJournalForBootstrap(t, c, journalPath)

			for start := 1; start <= 2; start++ {
				root := newAttentionRepairRoot(c.stateDir, nil)
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatalf("start %d: %v", start, err)
				}
				root.delegateController.mu.Lock()
				blank, sound := *root.delegateController.durable["dlg_blank"], *root.delegateController.durable["dlg_sound"]
				root.delegateController.mu.Unlock()
				if blank.Phase != delegatestore.PhaseClosed || blank.Resumable {
					t.Errorf("start %d: the delegate that recorded nothing is %q, resumable %t", start, blank.Phase, blank.Resumable)
				}
				if sound.Phase != delegatestore.PhaseIdle || !sound.Resumable {
					t.Errorf("start %d: the delegate beside it is %q, resumable %t", start, sound.Phase, sound.Resumable)
				}
				if err := root.closeOwnedDelegateStore(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// A damaged first line with records behind it is another matter: what the
// delegate is owed is unknown, so the start fails.
func TestSessionDoesNotStartOverADelegateRecordItCannotRead(t *testing.T) {
	t.Parallel()
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg", "", true)
	path := transcriptPath(c.stateDir, "child-dlg")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg", "delegate:owed")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, records, _ := strings.Cut(string(whole), "\n")
	if records == "" {
		t.Fatal("the transcript holds no record behind its header")
	}
	if err := os.WriteFile(path, []byte(`{"type":"hea`+"\n"+records), 0o600); err != nil {
		t.Fatal(err)
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	root := newAttentionRepairRoot(c.stateDir, nil)
	if err := root.bootstrapDelegateResources(); err == nil {
		_ = root.closeOwnedDelegateStore()
		t.Fatal("the start took a damaged transcript for one that holds nothing")
	}
}

// TestCovAbortOwedDelegateBootstrap covers abortOwedDelegateBootstrap: the error-cleanup path that iterates
// restored candidates in reverse, calling prepareDeferredOwedStart for each
// not-done entry.
func TestCovAbortOwedDelegateBootstrap(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	root := &Session{
		id:                 "root-session",
		state:              SessionProcessing,
		delegateController: controller,
		subagents:          newSubagentManager(nil),
		stream:             newEventStream(4),
	}
	controller.rootRuntime = root

	newRestored := func(delegateID string) owedBootstrapRuntime {
		t.Helper()
		seedDelegateControllerRunning(t, controller, delegateID, "")
		child := &Session{
			id:        "child-" + delegateID,
			subagents: newSubagentManager(nil),
			stream:    newEventStream(1),
		}
		sub := &subagent{id: child.id, sess: child}
		root.subagents.track(sub)
		lease := delegateLease{delegateID: delegateID, generation: 1}
		controller.mu.Lock()
		controller.live[delegateID].bindFixtureRuntime(child)
		descriptor := controller.durable[delegateID].Descriptor
		controller.mu.Unlock()
		return owedBootstrapRuntime{
			owner: root,
			sub:   sub,
			started: delegateStartCommit{
				lease:      lease,
				descriptor: descriptor,
			},
		}
	}

	first := newRestored("dlg_first")
	second := newRestored("dlg_second")
	doneChild := &Session{id: "child-done", subagents: newSubagentManager(nil), stream: newEventStream(1)}
	doneSub := &subagent{id: doneChild.id, sess: doneChild}
	root.subagents.track(doneSub)
	gate := &owedBootstrapRestore{
		restored: []owedBootstrapRuntime{first, {sub: doneSub}, second},
		done:     map[*subagent]bool{doneSub: true},
	}
	if err := root.abortOwedDelegateBootstrap(gate, errors.New("test abort")); err != nil {
		t.Fatalf("abort owed bootstrap: %v", err)
	}

	root.delegateDeliveryMu.Lock()
	gotOrder := make([]string, 0, len(root.pendingDelegateDeliveries))
	for _, delivery := range root.pendingDelegateDeliveries {
		gotOrder = append(gotOrder, delivery.delegateID)
	}
	root.delegateDeliveryMu.Unlock()
	if want := []string{"dlg_second", "dlg_first"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("cleanup delivery order = %v, want reverse restored order %v", gotOrder, want)
	}
	for _, restored := range []owedBootstrapRuntime{first, second} {
		if got := root.subagents.get(restored.sub.id); got != nil {
			t.Fatalf("unfinished restored subagent %q remained tracked", restored.sub.id)
		}
		restored.sub.sess.mu.Lock()
		state := restored.sub.sess.state
		restored.sub.sess.mu.Unlock()
		if state != SessionClosed {
			t.Fatalf("unfinished restored session %q state = %v, want closed", restored.sub.id, state)
		}
	}
	if got := root.subagents.get(doneSub.id); got != doneSub {
		t.Fatalf("done restored subagent = %p, want retained %p", got, doneSub)
	}
	doneChild.mu.Lock()
	doneState := doneChild.state
	doneChild.mu.Unlock()
	if doneState == SessionClosed {
		t.Fatal("done restored session was cleaned up")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil session should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilController(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil controller should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_EmptyStateDir(t *testing.T) {
	t.Parallel()
	s := &Session{delegateController: &delegateTreeController{}}
	if err := s.admitOwedDelegateAttentionStarts(); err != nil {
		t.Fatalf("empty StateDir should return nil: %v", err)
	}
}

// TestCovOwedBootstrapRestoreOpen covers owedBootstrapRestore.open.
func TestCovOwedBootstrapRestoreOpen(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{
		held:    true,
		pending: make(map[*Session]func()),
		done:    make(map[*subagent]bool),
	}
	// Add a pending callback.
	called := false
	sess := &Session{}
	gate.pending[sess] = func() { called = true }
	gate.open()
	if gate.held {
		t.Fatal("held should be false after open")
	}
	if !called {
		t.Fatal("pending callback should be called")
	}
	if len(gate.pending) != 0 {
		t.Fatal("pending should be cleared")
	}
	if gate.restored != nil {
		t.Fatal("restored should be cleared")
	}
	if gate.done != nil {
		t.Fatal("done should be cleared")
	}

	// Open with no pending — no panic.
	gate2 := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	gate2.open()
	if gate2.held {
		t.Fatal("held should be false")
	}
}

// TestCovOwedBootstrapRestoreAdd_NilNotify covers owedBootstrapRestore.add: nil notify callback.
func TestCovOwedBootstrapRestoreAdd_NilNotify(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	sub := &subagent{sess: &Session{}}
	// sess has nil notifyFunc — should return error.
	err := gate.add(&Session{}, sub, delegateStartCommit{})
	if err == nil {
		t.Fatal("nil notifyFunc should return error")
	}
	if !strings.Contains(err.Error(), "notify callback is unavailable") {
		t.Fatalf("error: %v", err)
	}
}

// While a finished generation is still finalizing, its delegate is not
// eligible for an attention wake either, so an attention successor can't
// start ahead of the result; the release makes it eligible again.
func TestDelegateControllerRefusesAnAttentionWakeWhileFinalizing(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	eligible := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.delegateAttentionWakeEligibleLocked("dlg_target")
	}
	if eligible() {
		t.Fatal("an attention wake was eligible while the finished generation finalized")
	}
	reportFinalizeTailDone(t, c, lease, runtime)
	if !eligible() {
		t.Fatal("an attention wake was still refused after the release")
	}
}

// The root's attention drive skips a delegate while its finished generation
// finalizes, so a release that leaves attention owed to it must wake the
// drive: nothing else will. The quiescence report is also how a send
// releases a generation whose run never launched, which has no tail to
// re-arm attention; a replaced or dropped resident runtime releases it with
// no tail involved at all.
func TestDelegateControllerWakesTheAttentionDriveWhenAFinalizationIsReleased(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(t *testing.T, c *delegateTreeController, lease delegateLease, runtime *Session)
	}{
		{"the finished runtime reports quiescence", reportFinalizeTailDone},
		{"another runtime becomes resident", func(_ *testing.T, c *delegateTreeController, _ delegateLease, _ *Session) {
			c.mu.Lock()
			c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
			c.mu.Unlock()
		}},
		{"the resident runtime is dropped", func(_ *testing.T, c *delegateTreeController, _ delegateLease, _ *Session) {
			c.mu.Lock()
			c.setResidentRuntimeLocked(c.live["dlg_target"], nil)
			c.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, lease, runtime := finishedDelegateStillFinalizing(t)
			wakes := make(chan struct{}, 1)
			root := &Session{}
			root.notifyFunc = func() {
				select {
				case wakes <- struct{}{}:
				default:
				}
			}
			c.mu.Lock()
			c.rootRuntime = root
			_, _ = c.appendLocked(attentionQueuedEvent("dlg_target", "attention-owed", true))
			c.mu.Unlock()
			tc.release(t, c, lease, runtime)
			testwait.Receive(t, "the wake for the root's attention drive", wakes)
		})
	}
}
