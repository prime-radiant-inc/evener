package agent

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/naming"
)

// RetirementClock exposes the existing injectable clock boundary to daemon
// callers.
type RetirementClock = clock.Clock

// RetirementTimer exposes the existing injectable timer boundary to daemon
// callers.
type RetirementTimer = clock.Timer

// RetirementTicker exposes the existing injectable ticker boundary to daemon
// callers.
type RetirementTicker = clock.Ticker

// ErrRetirementUnavailable means the process admission fence is closed.
var ErrRetirementUnavailable = errors.New("retirement unavailable")

// RetirementBlocker identifies an obligation that prevents retirement.
type RetirementBlocker struct {
	Category   string
	SessionID  string
	DelegateID string
}

// RetirementSnapshot describes process retirement, not conversation state.
type RetirementSnapshot struct {
	Phase         string
	Timeout       time.Duration
	EligibleSince time.Time
	Deadline      time.Time
	Blockers      []RetirementBlocker
	Failure       string
	// LastAttempt is the outcome of the most recent automatic retirement
	// attempt, nil until the idle timer has made one.
	LastAttempt *RetirementAttempt
}

// RetirementAttempt records why an automatic retirement attempt did not
// retire the process: the full-evidence blockers that refused the claim, the
// error that failed it, or both. Blockers carry obligations that hold no
// admission lease (a running job, a watch, pending attention), which the live
// snapshot cannot show.
type RetirementAttempt struct {
	At       time.Time
	Blockers []RetirementBlocker
	Error    string
}

// RetirementController owns the process admission fence. Its mutex is held only
// for controller state: never across work, callbacks, Session locks or waits.
// This primitive is not a runtime eligibility proof; integration must add the
// complete tree predicate before enabling retirement.
type RetirementController struct {
	mu                sync.Mutex
	root              *Session
	externalEvidence  func() []RetirementBlocker
	generation        uint64
	phase             string
	active            map[uint64]RetirementBlocker
	nextLease         uint64
	readers           int
	readersDone       chan struct{}
	changed           chan struct{}
	clock             RetirementClock
	timeout           time.Duration
	configuredTimeout time.Duration
	timeoutWrites     uint64
	eligibleSince     time.Time
	failure           string
	lastAttempt       *RetirementAttempt
	claim             *RetirementClaim
	// evidenceGate is a test-only observation seam: when set it runs inside
	// nonBlockingEvidenceRead, with the caller's captured root and generation
	// already fixed, so a test can change the controller identity while that read
	// is in flight. It is nil in production and is installed before the controller
	// is used concurrently, so it needs no lock of its own.
	evidenceGate func()
	// namingHeld counts the active leases that are a session namer naming its
	// session: work that settles on its own within naming.Timeout, which
	// a manual retire waits for (TryManualClaim). namingWake is closed, and
	// replaced, whenever the leases change while one of them is held, so a
	// waiting retire re-checks.
	namingHeld int
	namingWake chan struct{}
}

// RetirementClaim is an identity-bound preparing fence owned by its controller.
// Its fields are protected by that controller's mutex.
type RetirementClaim struct {
	controller *RetirementController
	root       *Session
	generation uint64
	tree       *delegateTreeController
	committed  bool
	finished   bool
}

// errRetirementTimeoutNegative is the single refusal a negative idle deadline
// meets, whether at controller construction or at a runtime Retarget.
var errRetirementTimeoutNegative = errors.New("retirement timeout must not be negative")

// NewRetirementController constructs a dormant process admission controller.
func NewRetirementController(timeout time.Duration, clk RetirementClock) (*RetirementController, error) {
	if timeout < 0 {
		return nil, errRetirementTimeoutNegative
	}
	if clk == nil {
		return nil, errors.New("retirement clock is required")
	}
	return &RetirementController{
		phase: "resident", active: make(map[uint64]RetirementBlocker),
		changed: make(chan struct{}, 1), clock: clk, timeout: timeout, configuredTimeout: timeout,
		namingWake: make(chan struct{}),
	}, nil
}

// AttachRoot publishes the current serve root and resets the idle deadline to
// the configured baseline: the fresh root starts from the same deadline a
// fresh spawn would boot with, not whatever the predecessor's archive
// decision left armed, and minting that reset as a timeout write supersedes
// every pending undo token, so a stale setter can never undo past the root
// swap. The caller retains its mutation lease through construction,
// publication and old-root settlement. Atomic Session publication lets the
// phase check and generation change share one short critical section without
// acquiring a Session lock or exposing a split-publication race.
func (c *RetirementController) AttachRoot(root *Session) error {
	if root == nil {
		return errors.New("retirement root is required")
	}
	return c.attachRoot(root, nil)
}

// AttachExternalRoot publishes an externally managed runtime. A tools host
// supplies its Session too; a thin runtime has none. TryClaim calls evidence
// with mutation admission closed and no controller lock held. The external
// owner handles preparation and calls Commit or Abort directly.
func (c *RetirementController) AttachExternalRoot(root *Session, evidence func() []RetirementBlocker) error {
	if evidence == nil {
		return errors.New("external retirement evidence is required")
	}
	return c.attachRoot(root, evidence)
}

func (c *RetirementController) hasRootLocked() bool {
	return c.root != nil || c.externalEvidence != nil
}

func (c *RetirementController) attachRoot(root *Session, evidence func() []RetirementBlocker) error {
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return ErrRetirementUnavailable
	}
	if root != nil && !root.retirementController.CompareAndSwap(nil, c) && root.retirementController.Load() != c {
		c.mu.Unlock()
		return ErrRetirementUnavailable
	}
	c.root = root
	c.externalEvidence = evidence
	c.generation++
	c.eligibleSince = time.Time{}
	c.timeout = c.configuredTimeout
	c.timeoutWrites++
	c.mu.Unlock()
	c.Changed()
	return nil
}

type retirementLeaseKind uint8

const (
	retirementMutation retirementLeaseKind = iota
	retirementNaming
	retirementIdleReleaseCheck
)

// BeginMutation admits one operation without retaining a mutex across its work.
// Nested operations get independent leases; cancellation may release each once.
//
// The category is a closed vocabulary rather than free text, because it reaches
// the wire in RetirementSnapshot.Blockers: an unrecognized value is replaced
// with "unsupported" instead of being echoed back. Every category a caller
// actually passes must therefore be listed here, or its blocker reports as
// unknown work.
func (c *RetirementController) BeginMutation(sessionID, category string) (func(), error) {
	return c.beginLease(sessionID, category, retirementMutation)
}

// BeginNamingMutation admits a session namer's naming of its session. It
// blocks retirement as autonomous work, like any other lease, but a manual
// retire waits for it to settle rather than being refused (TryManualClaim).
func (c *RetirementController) BeginNamingMutation(sessionID string) (func(), error) {
	return c.beginLease(sessionID, "autonomous", retirementNaming)
}

func (c *RetirementController) beginLease(sessionID, category string, kind retirementLeaseKind) (func(), error) {
	switch category {
	case "turn", "input", "autonomous", "question", "job", "watch", "delegate",
		"environment", "persistence", "admission", "notification",
		"delegate_drive", "delegate_delivery", "delegate_restore", "unsupported":
	default:
		category = "unsupported"
	}
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return nil, ErrRetirementUnavailable
	}
	c.wakeNamingWaitersLocked()
	c.nextLease++
	lease := c.nextLease
	c.active[lease] = RetirementBlocker{Category: category, SessionID: sessionID}
	if kind == retirementNaming {
		c.namingHeld++
	}
	if kind != retirementIdleReleaseCheck {
		c.eligibleSince = time.Time{}
	}
	c.mu.Unlock()
	c.Changed()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.wakeNamingWaitersLocked()
			delete(c.active, lease)
			if kind == retirementNaming {
				c.namingHeld--
			}
			c.mu.Unlock()
			c.Changed()
		})
	}, nil
}

// TryManualClaim is TryClaim for a user's retire. A session namer only names
// the session and settles on its own, so a retire that arrives while namers
// are the only work holding the process waits for them to release, up to
// sessionNameTimeout, before claiming, rather than being refused over them
// (#3921). With any other lease held the retire is refused at once, as
// TryClaim does, since waiting would end in the same refusal. An obligation
// that holds no lease but appears in the non-blocking evidence read (an open
// question, an in-memory job notification, an active goal between turns, the
// shared tree's in-memory owner state, a running job, a watch, a journal-only
// pending notification, pending attention) cannot end the wait on its own, and
// TryClaim refuses over it while it is present (the shared tree's wake set is a
// conservative proxy; the full read decides from the transcript folds), so
// awaitNaming reads those directly and skips the wait when one exists (#4055,
// #4528). The sources whose read used to block are read under TryLock counters
// or a bounded lock-free journal scan; a source that cannot be read without
// waiting contributes no evidence, so a retire beside only that work keeps
// today's wait.
func (c *RetirementController) TryManualClaim(ctx context.Context) (*RetirementClaim, RetirementSnapshot, error) {
	c.awaitNaming(ctx, naming.Timeout)
	if err := ctx.Err(); err != nil {
		// The caller gave up while the retire waited: it must not claim.
		return nil, RetirementSnapshot{}, err
	}
	return c.TryClaim(true)
}

// awaitNaming returns once namers are no longer the only work holding the
// process, ctx is done or bound has passed on the controller's clock. It
// returns at once, without arming the timer, when non-blocking evidence other
// than the namer's own naming holds the process, because TryClaim then refuses
// either way (#4055): namingHeld sees only naming leases, so the wait decision
// reads that evidence too (namingExcludedEvidence).
func (c *RetirementController) awaitNaming(ctx context.Context, bound time.Duration) {
	c.mu.Lock()
	if !c.onlyNamingLocked() {
		c.mu.Unlock()
		return
	}
	root, generation := c.root, c.generation
	c.mu.Unlock()
	if c.namingExcludedEvidence(root, generation) {
		return
	}
	timer := c.clock.NewTimer(bound)
	defer timer.Stop()
	for {
		c.mu.Lock()
		if !c.onlyNamingLocked() {
			c.mu.Unlock()
			return
		}
		wake := c.namingWake
		c.mu.Unlock()
		select {
		case <-wake:
		case <-timer.C():
			return
		case <-ctx.Done():
			return
		}
	}
}

// namingExcludedEvidence reports whether a non-blocking obligation other than a
// namer's own naming.pending holds the process. It is the manual retire's wait
// pre-check (#4055): a retire that arrives while such an obligation exists
// beside the namer would wait the namer out only to be refused, so awaitNaming
// skips the wait instead. root and generation are the controller identity the
// caller captured under c.mu; the read runs without c.mu, and a read of a
// superseded root is discarded, so it cannot skip a wait on an obligation the
// current root no longer holds. It is consulted only to skip a wait, never to
// decide the retire, which TryClaim alone decides. It must be called without
// c.mu.
func (c *RetirementController) namingExcludedEvidence(root *Session, generation uint64) bool {
	if root == nil {
		return false
	}
	if len(c.nonBlockingEvidenceRead(root, false)) == 0 {
		return false
	}
	c.mu.Lock()
	stale := c.root != root || c.generation != generation
	c.mu.Unlock()
	return !stale
}

// wakeNamingWaitersLocked wakes a retire waiting on naming leases, if any
// are held, so it re-checks after the lease change the caller is about to
// make. Callers hold c.mu.
func (c *RetirementController) wakeNamingWaitersLocked() {
	if c.namingHeld != 0 {
		close(c.namingWake)
		c.namingWake = make(chan struct{})
	}
}

// onlyNamingLocked reports whether the resident process is held by naming
// leases and nothing else. Callers hold c.mu.
func (c *RetirementController) onlyNamingLocked() bool {
	return c.phase == "resident" && c.namingHeld != 0 && len(c.active) == c.namingHeld
}

// Changed coalesces notifications; callers notify only after dropping owner locks.
func (c *RetirementController) Changed() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// Retarget changes the automatic-retirement idle deadline at runtime, from the
// Hub's archive/unarchive decision. The settled instant is preserved, so the
// new deadline is eligibleSince+timeout: shortening fires proportionally sooner
// — immediately when the new timeout is below already-elapsed idle time — and
// lengthening re-arms later. Zero restores the disabled state. A negative
// timeout is refused without touching the armed interval. Refused while a
// retirement claim is preparing or retiring, like every other entry point; the
// claim re-proves the deadline against the current timeout, so a stale tick
// from the pre-Retarget timer can never claim before the new deadline.
//
// It also reports the deadline the write replaced and mints a write token —
// the count of timeout writes after this one. UndoRetarget needs both: the
// previous deadline as its restore target, and the token as the exact identity
// of the write being undone, because two writers can legitimately choose the
// same deadline and a value comparison cannot tell them apart.
func (c *RetirementController) Retarget(timeout time.Duration) (previous time.Duration, token uint64, err error) {
	if timeout < 0 {
		return 0, 0, errRetirementTimeoutNegative
	}
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return 0, 0, ErrRetirementUnavailable
	}
	previous = c.timeout
	c.timeout = timeout
	c.timeoutWrites++
	token = c.timeoutWrites
	c.mu.Unlock()
	c.Changed()
	return previous, token, nil
}

// UndoRetarget restores the deadline to `to` only while `token` still names
// the newest timeout write — a later Retarget, even one that chose the same
// deadline, owns the controller's timeout now and must survive the caller's
// undo. The token check and the restore share one critical section, so no
// writer can slip between the guard and the undo. It reports whether the
// restore ran; a controller that is no longer resident never restores, since
// the process is preparing or retiring and the deadline no longer matters.
func (c *RetirementController) UndoRetarget(token uint64, to time.Duration) bool {
	// Token 0 never names a write on a fresh controller (whose write count
	// starts at 0), and a negative restore target is refused exactly like a
	// negative Retarget: neither may bypass Retarget's validation.
	if token == 0 || to < 0 {
		return false
	}
	c.mu.Lock()
	if c.phase != "resident" || c.timeoutWrites != token {
		c.mu.Unlock()
		return false
	}
	c.timeout = to
	c.timeoutWrites++
	c.mu.Unlock()
	c.Changed()
	return true
}

// Borrow protects an in-flight read, not a subscription's lifetime. Reads may
// enter during preparation; Commit closes their admission before draining them.
func (c *RetirementController) Borrow() (func(), error) {
	c.mu.Lock()
	if c.phase == "retiring" {
		c.mu.Unlock()
		return nil, ErrRetirementUnavailable
	}
	c.readers++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.readers--
			if c.phase == "retiring" && c.readers == 0 {
				close(c.readersDone)
			}
			c.mu.Unlock()
		})
	}, nil
}

// Commit irreversibly closes admission without waiting for existing readers.
func (c *RetirementController) Commit(claim *RetirementClaim) error {
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return ErrRetirementUnavailable
	}
	claim.committed = true
	c.phase = "retiring"
	c.readersDone = make(chan struct{})
	if c.readers == 0 {
		close(c.readersDone)
	}
	c.mu.Unlock()
	c.Changed()
	return nil
}

// DrainReaders waits outside the controller lock. Failure never reopens admission.
func (c *RetirementController) DrainReaders(ctx context.Context) error {
	c.mu.Lock()
	if c.phase != "retiring" {
		c.mu.Unlock()
		return ErrRetirementUnavailable
	}
	done := c.readersDone
	c.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		c.failure = "reader_drain_failed"
		c.mu.Unlock()
		c.Changed()
		return ctx.Err()
	}
}

// Snapshot returns a detached view of controller state.
func (c *RetirementController) Snapshot() RetirementSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked()
}

func (c *RetirementController) snapshotLocked() RetirementSnapshot {
	return c.snapshotWithBlockersLocked(nil)
}

// claimSnapshotCurrent builds a claim-attempt snapshot from the live controller
// state plus a fresh, non-blocking evidence read of root. It never consults cached
// evidence and never holds c.mu across the evidence read, so it cannot present a
// settled obligation as current and cannot wait on an owner lock admitted work
// holds; the read itself may do bounded filesystem I/O. root and
// generation are the controller identity captured under c.mu; a nil root yields no
// Session evidence. The automatic (manual=false) path skips the read: Run records only
// the refusal's blockers, and an early return carries the leases that refused
// it, which explain the refusal on their own. The manual response at
// cmd/evener/serve.go renders the full read.
//
// AttachRoot replaces c.root and advances c.generation under c.mu, so it can run
// entirely within the window where c.mu is dropped for the evidence read. The read
// then describes the previous root while the controller now owns a new one.
// Revalidating the captured pair after relocking and discarding a mismatched read
// is what keeps the snapshot from combining the old root's obligations with the
// new root's live leases; this is the same root/generation counter-idiom
// validClaimLocked uses on the claim path. On mismatch the snapshot degrades to
// live controller state only, and the next attempt reads the new root afresh.
func (c *RetirementController) claimSnapshotCurrent(root *Session, generation uint64, manual bool, held ...RetirementBlocker) RetirementSnapshot {
	var evidence []RetirementBlocker
	if manual {
		evidence = c.nonBlockingEvidenceRead(root, true)
	}
	// held carries the leases captured under the admission predicate's own lock.
	// claimSnapshotCurrent assembles its snapshot after this read, and re-reads
	// c.active then, so a lease that releases in between would vanish and leave
	// the refusal with no obligation behind it. The caller captures the leases it
	// refused for; a captured lease from a root that a concurrent AttachRoot
	// replaced is dropped with the rest of the stale evidence below.
	evidence = append(evidence, held...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.root != root || c.generation != generation {
		evidence = nil
	}
	return c.snapshotWithBlockersLocked(evidence)
}

// nonBlockingEvidenceRead reads the obligations that cannot wait on an owner
// lock admitted work holds, mirroring the full read's root-vs-tree split; the
// journal source is read through a bounded, lock-free scan. includeNaming keeps each
// namer's own naming.pending contribution: true for the claim snapshot, whose
// refusal must name the namer, and false for the manual retire's wait pre-check
// (#4055), which waits for a namer and nothing else and so must drop it by
// identity. The tree reads an unreadable owner as no evidence when includeNaming
// is false, so the pre-check never skips a wait it cannot justify. It must be
// called without c.mu.
func (c *RetirementController) nonBlockingEvidenceRead(root *Session, includeNaming bool) []RetirementBlocker {
	if root == nil {
		return nil
	}
	if c.evidenceGate != nil {
		c.evidenceGate()
	}
	if tree := root.delegateController; tree != nil {
		return tree.retirementNonBlockingEvidenceRead(includeNaming)
	}
	return root.retirementNonBlockingEvidenceWithNaming(includeNaming)
}

// snapshotWithBlockersLocked builds a snapshot from live controller state plus
// any extra blockers the caller supplies.
func (c *RetirementController) snapshotWithBlockersLocked(extra []RetirementBlocker) RetirementSnapshot {
	state := RetirementSnapshot{Phase: c.phase, Timeout: c.timeout,
		EligibleSince: c.eligibleSince, Failure: c.failure}
	if c.lastAttempt != nil {
		attempt := *c.lastAttempt
		attempt.Blockers = slices.Clone(attempt.Blockers)
		state.LastAttempt = &attempt
	}
	if !c.hasRootLocked() {
		state.Blockers = append(state.Blockers, RetirementBlocker{Category: "unsupported"})
	}
	if c.timeout > 0 && !c.eligibleSince.IsZero() {
		state.Deadline = c.eligibleSince.Add(c.timeout)
	}
	state.Blockers = append(state.Blockers, extra...)
	for _, blocker := range c.active {
		state.Blockers = append(state.Blockers, blocker)
	}
	slices.SortFunc(state.Blockers, func(a, b RetirementBlocker) int {
		if order := cmp.Compare(a.Category, b.Category); order != 0 {
			return order
		}
		if order := cmp.Compare(a.SessionID, b.SessionID); order != 0 {
			return order
		}
		return cmp.Compare(a.DelegateID, b.DelegateID)
	})
	state.Blockers = slices.Compact(state.Blockers)
	return state
}

// TryClaim never waits for admitted work. Every return presents current
// obligations: the pre-evidence early returns and the invalid-claim return read
// only the non-blocking evidence sources (root input predicate, in-memory owner
// counters, goal store, pending job notifications, and the shared tree's
// in-memory owner state plus its live members), while the refusal and success
// paths use the complete evidence they just read with nothing admitted. No path
// consults cached evidence, so a prior attempt's refusal can never surface on a
// later one, an active-lease refusal, or a different generation/root. Full tree
// proof is still required before automatic retirement can be activated.
func (c *RetirementController) TryClaim(manual bool) (*RetirementClaim, RetirementSnapshot, error) {
	// The injected clock is a callback boundary too; do not call it under mu.
	var now time.Time
	if !manual {
		now = c.clock.Now()
	}
	c.mu.Lock()
	if c.phase != "resident" {
		root, generation := c.root, c.generation
		c.mu.Unlock()
		return nil, c.claimSnapshotCurrent(root, generation, manual), ErrRetirementUnavailable
	}
	if len(c.active) != 0 || !c.hasRootLocked() {
		root, generation := c.root, c.generation
		// Capture the leases under this lock, the one the predicate above read:
		// claimSnapshotCurrent re-reads c.active when it assembles the snapshot,
		// so a lease that releases in between would disappear and the refusal
		// would present no obligation at all (#3009's empty "missing
		// notification evidence" snapshot).
		held := make([]RetirementBlocker, 0, len(c.active))
		for _, blocker := range c.active {
			held = append(held, blocker)
		}
		c.mu.Unlock()
		return nil, c.claimSnapshotCurrent(root, generation, manual, held...), nil
	}
	if !manual && (c.timeout == 0 || c.eligibleSince.IsZero() || now.Before(c.eligibleSince.Add(c.timeout))) {
		root, generation := c.root, c.generation
		c.mu.Unlock()
		return nil, c.claimSnapshotCurrent(root, generation, manual), nil
	}
	c.phase = "preparing"
	claim := &RetirementClaim{controller: c, root: c.root, generation: c.generation}
	if c.root != nil {
		claim.tree = c.root.delegateController
	}
	c.claim = claim
	externalEvidence := c.externalEvidence
	c.mu.Unlock()
	var blockers []RetirementBlocker
	var evidenceErr error
	if claim.tree != nil {
		evidenceErr = claim.tree.setRetirementFence(claim)
		if evidenceErr == nil {
			var treeBlockers []RetirementBlocker
			treeBlockers, _, evidenceErr = claim.tree.retirementEvidence()
			blockers = append(blockers, treeBlockers...)
		}
	} else if claim.root != nil {
		blockers, evidenceErr = claim.root.retirementEvidence()
	}
	if externalEvidence != nil {
		blockers = append(blockers, externalEvidence()...)
	}
	if evidenceErr != nil || len(blockers) != 0 {
		if claim.tree != nil {
			claim.tree.clearRetirementFence(claim)
		}
	}
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		// claim.root/claim.generation are the identity the rejected claim was
		// created with; revalidation against the live pair rejects (and discards)
		// an evidence read that no longer describes the controller's root.
		return nil, c.claimSnapshotCurrent(claim.root, claim.generation, manual), ErrRetirementUnavailable
	}
	if len(blockers) != 0 || evidenceErr != nil {
		claim.finished = true
		c.claim = nil
		c.phase = "resident"
		c.eligibleSince = time.Time{}
		snapshot := c.snapshotWithBlockersLocked(blockers)
		root := claim.root
		c.mu.Unlock()
		// The refusal returned the controller to the resident phase and dropped
		// the interval, exactly like Abort/AttachRoot/BeginMutation. Notify after
		// dropping the lock so Run re-evaluates the settled process and re-arms
		// the idle timer instead of waiting for an unrelated event.
		c.Changed()
		// The same return reopens admission, so it also owes the input path
		// whatever the closed window refused. The evidence that refused this
		// claim is the work itself: a queue head claimable before the phase left
		// resident is refused a lease for the read, and this refusal is what
		// makes it claimable again. Nothing else wakes it -- the client already
		// holds its Applied receipt, so no later accept arrives to send one, and
		// Changed reaches only Run.
		if root != nil {
			root.wakeRunnableInputAfterResidency()
		}
		return nil, snapshot, evidenceErr
	}
	snapshot := c.snapshotWithBlockersLocked(blockers)
	c.mu.Unlock()
	return claim, snapshot, nil
}

func (c *RetirementController) validClaimLocked(claim *RetirementClaim) bool {
	return c.phase == "preparing" && claim != nil && c.claim == claim &&
		claim.controller == c && claim.root == c.root && claim.generation == c.generation &&
		!claim.committed && !claim.finished
}

// Abort reopens admission only for the exact uncommitted preparation.
func (c *RetirementController) Abort(claim *RetirementClaim, failure string) error {
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return ErrRetirementUnavailable
	}
	claim.finished = true
	// Keep outer admission closed until the exact tree fence has been removed.
	c.mu.Unlock()
	if claim.tree != nil {
		claim.tree.clearRetirementFence(claim)
	}
	c.mu.Lock()
	c.claim = nil
	c.phase = "resident"
	c.eligibleSince = time.Time{}
	switch failure {
	case "", "prepare_failed", "release_failed", "reader_drain_failed":
		c.failure = failure
	default:
		c.failure = "prepare_failed"
	}
	root := c.root
	c.mu.Unlock()
	c.Changed()
	// Abort reopens admission, exactly as the evidence refusal above does, so it
	// owes the input path the same re-probe.
	if root != nil {
		root.wakeRunnableInputAfterResidency()
	}
	return nil
}

// RealRetirementClock returns the production wall clock for daemon callers
// (cmd/evener serve) that cannot import the agent-internal clock package.
func RealRetirementClock() RetirementClock { return clock.Real() }

// Run drives the daemon-owned idle timer until ctx is done. It is the only
// automatic source of retirement claims: every other caller passes manual=true
// to TryClaim. The timer exists only while the process is fully settled —
// root attached, phase resident, no admitted work — and every tick re-proves
// eligibility through TryClaim rather than trusting that the tick is fresh,
// so a tick already in flight when a lease disarms its timer retires nothing.
//
// Mutation admission clears eligibility. An idle release check only disarms
// the timer while it holds the fence: a refusal is not activity. A preparation
// failure is survivable — the consumer aborts the claim, evaluate observes
// the settled process again and arms a fresh full interval, and Run lives on.
// Run returns nil when ctx is done; the consumer owns Abort/Commit.
//
// Every tick that reaches an attempt and does not retire is recorded as the
// snapshot's LastAttempt: the full-evidence blockers of a refusal, or the
// error of a failed claim or consumer. report, when non-nil, receives the
// attempt only when its reason differs from the previous attempt's, so a
// daemon refused for the same reason every interval logs it once.
func (c *RetirementController) Run(ctx context.Context, retire func(context.Context, *RetirementClaim) error, report func(RetirementAttempt)) error {
	var timer clock.Timer
	disarm := func() {
		if timer != nil {
			timer.Stop()
		}
	}
	arm := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if timer == nil {
			timer = c.clock.NewTimer(d)
		} else {
			timer.Reset(d)
		}
	}
	evaluate := func() {
		// The injected clock is a callback boundary; never call it under mu.
		now := c.clock.Now()
		c.mu.Lock()
		resident := c.hasRootLocked() && c.phase == "resident"
		if !resident {
			c.eligibleSince = time.Time{}
		}
		if !resident || len(c.active) != 0 {
			c.mu.Unlock()
			disarm()
			return
		}
		if c.eligibleSince.IsZero() {
			c.eligibleSince = now
		}
		if c.timeout == 0 {
			// Automatic retirement disabled: eligibility still tracked for
			// diagnostics, but no expiry timer exists.
			c.mu.Unlock()
			disarm()
			return
		}
		remaining := c.eligibleSince.Add(c.timeout).Sub(now)
		c.mu.Unlock()
		arm(remaining)
	}
	defer disarm()
	evaluate()
	for {
		var tick <-chan time.Time
		if timer != nil {
			tick = timer.C()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.changed:
			evaluate()
		case <-tick:
			if attempt := c.attemptRetirement(ctx, retire); attempt != nil {
				// Run is the only writer of lastAttempt, so the reason it
				// compares against cannot change before the store below.
				c.mu.Lock()
				changed := c.lastAttempt == nil || !sameRetirementReason(*c.lastAttempt, *attempt)
				c.mu.Unlock()
				if changed && report != nil {
					report(*attempt)
				}
				// Recorded after the report, so a reader that sees this
				// attempt in a snapshot knows its report was already made.
				c.mu.Lock()
				c.lastAttempt = attempt
				c.mu.Unlock()
			}
			evaluate()
		}
	}
}

// attemptRetirement makes one automatic attempt and returns why it did not
// retire, or nil when it retired (committed, whatever its teardown reported)
// or the tick was not an attempt. A tick that
// arrives before the deadline (stale, or re-armed by a Retarget) gets no
// claim, no blockers and no error from TryClaim: nothing was evaluated, so it
// is not recorded as a refusal with no reason.
func (c *RetirementController) attemptRetirement(ctx context.Context, retire func(context.Context, *RetirementClaim) error) *RetirementAttempt {
	// The injected clock is a callback boundary; never call it under mu.
	at := c.clock.Now()
	claim, refusal, err := c.TryClaim(false)
	if claim != nil {
		err := retire(ctx, claim)
		c.mu.Lock()
		committed := claim.committed
		c.mu.Unlock()
		// Past Commit the process has retired: a teardown error is already the
		// lifecycle's Failure, not a reason the attempt did not retire.
		if err != nil && !committed {
			return &RetirementAttempt{At: at, Error: err.Error()}
		}
		return nil
	}
	if err == nil && len(refusal.Blockers) == 0 {
		return nil
	}
	attempt := &RetirementAttempt{At: at, Blockers: refusal.Blockers}
	if err != nil {
		attempt.Error = err.Error()
	}
	return attempt
}

// sameRetirementReason reports whether two attempts failed for the same
// reason. Snapshot blockers are sorted and deduplicated, so equal sets
// compare equal.
func sameRetirementReason(a, b RetirementAttempt) bool {
	return a.Error == b.Error && slices.Equal(a.Blockers, b.Blockers)
}
