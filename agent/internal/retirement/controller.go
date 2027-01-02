package retirement

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"primeradiant.com/evener/agent/internal/clock"
)

// ErrUnavailable means the process admission fence is closed.
var ErrUnavailable = errors.New("retirement unavailable")

// errTimeoutNegative is the single refusal a negative idle deadline meets,
// whether at controller construction or at a runtime Retarget.
var errTimeoutNegative = errors.New("retirement timeout must not be negative")

// Root is the attached session (and its optional delegate tree) observed by
// Controller. Implementations own their own locking; Root exposes no lock
// methods.
type Root interface {
	AttachRetirementController(c *Controller) bool
	NonBlockingRetirementEvidence(includeNaming bool) []Blocker
	FenceAndReadRetirementEvidence(claim *Claim) ([]Blocker, error)
	ClearRetirementFence(claim *Claim)
	WakeRunnableInputAfterResidency()
}

// Snapshot describes process retirement, not conversation state.
type Snapshot struct {
	Phase         string
	Timeout       time.Duration
	EligibleSince time.Time
	Deadline      time.Time
	Blockers      []Blocker
	Failure       string
	// LastAttempt is the outcome of the most recent automatic retirement
	// attempt, nil until the idle timer has made one.
	LastAttempt *Attempt
}

// Attempt records why an automatic retirement attempt did not retire the
// process: the full-evidence blockers that refused the claim, the error that
// failed it, or both. Blockers carry obligations that hold no admission lease
// (a running job, a watch, pending attention), which the live snapshot cannot
// show.
type Attempt struct {
	At       time.Time
	Blockers []Blocker
	Error    string
}

// Controller owns the process admission fence. Its mutex is held only for
// controller state: never across work, callbacks, Root locks or waits.
type Controller struct {
	mu                sync.Mutex
	root              Root
	generation        uint64
	phase             string
	active            map[uint64]Blocker
	nextLease         uint64
	readers           int
	readersDone       chan struct{}
	changed           chan struct{}
	clock             clock.Clock
	timeout           time.Duration
	configuredTimeout time.Duration
	namingWaitBound   time.Duration
	timeoutWrites     uint64
	eligibleSince     time.Time
	failure           string
	lastAttempt       *Attempt
	claim             *Claim
	// namingHeld counts the active leases that are a session namer naming its
	// session: work that settles on its own within namingWaitBound, which a
	// manual retire waits for (TryManualClaim). namingWake is closed, and
	// replaced, whenever the leases change while one of them is held, so a
	// waiting retire re-checks.
	namingHeld int
	namingWake chan struct{}
}

// Claim is an identity-bound preparing fence owned by its controller. Its
// fields are protected by that controller's mutex.
type Claim struct {
	controller *Controller
	root       Root
	generation uint64
	committed  bool
	finished   bool
}

// Root returns the attached root captured when the claim was minted.
func (cl *Claim) Root() Root {
	if cl == nil {
		return nil
	}
	return cl.root
}

// Generation returns the root generation captured when the claim was minted.
func (cl *Claim) Generation() uint64 {
	if cl == nil {
		return 0
	}
	return cl.generation
}

// NewController constructs a dormant process admission controller.
// namingWaitBound bounds TryManualClaim's wait when only naming leases are held.
func NewController(timeout, namingWaitBound time.Duration, clk clock.Clock) (*Controller, error) {
	if timeout < 0 {
		return nil, errTimeoutNegative
	}
	if clk == nil {
		return nil, errors.New("retirement clock is required")
	}
	return &Controller{
		phase:             "resident",
		active:            make(map[uint64]Blocker),
		changed:           make(chan struct{}, 1),
		clock:             clk,
		timeout:           timeout,
		configuredTimeout: timeout,
		namingWaitBound:   namingWaitBound,
		namingWake:        make(chan struct{}),
	}, nil
}

// AttachRoot publishes the current serve root and resets the idle deadline to
// the configured baseline, minting that reset as a timeout write so any stale
// UndoRetarget token cannot undo past the root swap. The caller retains its
// mutation lease through construction, publication and old-root settlement.
func (c *Controller) AttachRoot(root Root) error {
	if root == nil {
		return errors.New("retirement root is required")
	}
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return ErrUnavailable
	}
	if !root.AttachRetirementController(c) {
		c.mu.Unlock()
		return ErrUnavailable
	}
	c.root = root
	c.generation++
	c.eligibleSince = time.Time{}
	c.timeout = c.configuredTimeout
	c.timeoutWrites++
	c.mu.Unlock()
	c.Changed()
	return nil
}

type leaseKind uint8

const (
	leaseMutation leaseKind = iota
	leaseNaming
	leaseIdleReleaseCheck
)

// BeginMutation admits one operation without retaining a mutex across its work.
// Nested operations get independent leases; cancellation may release each once.
//
// The category is a closed vocabulary rather than free text, because it reaches
// the wire in Snapshot.Blockers: an unrecognized value is replaced with
// "unsupported" instead of being echoed back.
func (c *Controller) BeginMutation(sessionID, category string) (func(), error) {
	return c.beginLease(sessionID, category, leaseMutation)
}

// BeginNamingMutation admits a session namer's naming of its session. It
// blocks retirement as autonomous work, like any other lease, but a manual
// retire waits for it to settle rather than being refused (TryManualClaim).
func (c *Controller) BeginNamingMutation(sessionID string) (func(), error) {
	return c.beginLease(sessionID, "autonomous", leaseNaming)
}

// BeginIdleReleaseCheck admits an idle delegate release check. It disarms the
// idle timer while held without resetting eligibility on a refusal.
func (c *Controller) BeginIdleReleaseCheck(sessionID string) (func(), error) {
	return c.beginLease(sessionID, "delegate", leaseIdleReleaseCheck)
}

func (c *Controller) beginLease(sessionID, category string, kind leaseKind) (func(), error) {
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
		return nil, ErrUnavailable
	}
	c.wakeNamingWaitersLocked()
	c.nextLease++
	lease := c.nextLease
	c.active[lease] = Blocker{Category: category, SessionID: sessionID}
	if kind == leaseNaming {
		c.namingHeld++
	}
	if kind != leaseIdleReleaseCheck {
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
			if kind == leaseNaming {
				c.namingHeld--
			}
			c.mu.Unlock()
			c.Changed()
		})
	}, nil
}

// TryManualClaim is TryClaim for a user's retire. When naming leases are the
// only work holding the process it waits for them to release, up to
// namingWaitBound, before claiming. If non-blocking evidence other than the
// namer's own naming holds the process it skips the wait and refuses at once.
func (c *Controller) TryManualClaim(ctx context.Context) (*Claim, Snapshot, error) {
	c.awaitNaming(ctx, c.namingWaitBound)
	if err := ctx.Err(); err != nil {
		return nil, Snapshot{}, err
	}
	return c.TryClaim(true)
}

// awaitNaming returns once namers are no longer the only work holding the
// process, ctx is done or bound has passed on the controller's clock. It
// returns at once when non-blocking evidence other than naming holds the
// process.
func (c *Controller) awaitNaming(ctx context.Context, bound time.Duration) {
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
// namer's own naming.pending holds the process. A read of a superseded root is
// discarded so it cannot skip a wait on an obligation the current root no
// longer holds. Must be called without c.mu.
func (c *Controller) namingExcludedEvidence(root Root, generation uint64) bool {
	if root == nil {
		return false
	}
	if len(root.NonBlockingRetirementEvidence(false)) == 0 {
		return false
	}
	c.mu.Lock()
	stale := c.root != root || c.generation != generation
	c.mu.Unlock()
	return !stale
}

func (c *Controller) wakeNamingWaitersLocked() {
	if c.namingHeld != 0 {
		close(c.namingWake)
		c.namingWake = make(chan struct{})
	}
}

func (c *Controller) onlyNamingLocked() bool {
	return c.phase == "resident" && c.namingHeld != 0 && len(c.active) == c.namingHeld
}

// Changed coalesces notifications; callers notify only after dropping owner locks.
func (c *Controller) Changed() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// Retarget changes the automatic-retirement idle deadline at runtime, preserving
// eligibleSince. Zero restores the disabled state; negative values are refused.
// Returns the replaced deadline and a write token for UndoRetarget.
func (c *Controller) Retarget(timeout time.Duration) (previous time.Duration, token uint64, err error) {
	if timeout < 0 {
		return 0, 0, errTimeoutNegative
	}
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return 0, 0, ErrUnavailable
	}
	previous = c.timeout
	c.timeout = timeout
	c.timeoutWrites++
	token = c.timeoutWrites
	c.mu.Unlock()
	c.Changed()
	return previous, token, nil
}

// UndoRetarget restores the deadline to to only while token still names the
// newest timeout write and the controller is resident.
func (c *Controller) UndoRetarget(token uint64, to time.Duration) bool {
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
func (c *Controller) Borrow() (func(), error) {
	c.mu.Lock()
	if c.phase == "retiring" {
		c.mu.Unlock()
		return nil, ErrUnavailable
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
func (c *Controller) Commit(claim *Claim) error {
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return ErrUnavailable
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
func (c *Controller) DrainReaders(ctx context.Context) error {
	c.mu.Lock()
	if c.phase != "retiring" {
		c.mu.Unlock()
		return ErrUnavailable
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

// Root returns the currently attached root, or nil if none is attached.
func (c *Controller) Root() Root {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.root
}

// Snapshot returns a detached view of controller state.
func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotWithBlockersLocked(nil)
}

// ClaimIdentity validates that claim is the controller's active uncommitted
// preparing claim and returns its captured root and generation.
func (c *Controller) ClaimIdentity(claim *Claim) (Root, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.validClaimLocked(claim) {
		return nil, 0, false
	}
	return claim.root, claim.generation, true
}

// IsCommittedClaim reports whether claim is the controller's active committed
// claim in the retiring phase.
func (c *Controller) IsCommittedClaim(claim *Claim) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase == "retiring" && claim != nil && c.claim == claim &&
		claim.controller == c && claim.root == c.root &&
		claim.generation == c.generation && claim.committed && !claim.finished
}

// SetReleaseFailure records the bounded release diagnostic without reopening
// admission or reopening the claim.
func (c *Controller) SetReleaseFailure() {
	c.mu.Lock()
	if c.phase == "retiring" {
		c.failure = "release_failed"
	}
	c.mu.Unlock()
	c.Changed()
}

// LeaseSequence returns the monotonic count of admitted leases so a regression
// test can prove a synchronous critical section admitted no transient lease.
func (c *Controller) LeaseSequence() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextLease
}

// DrainPendingChange consumes any coalesced change notification and reports
// whether one was pending.
func (c *Controller) DrainPendingChange() bool {
	select {
	case <-c.changed:
		return true
	default:
		return false
	}
}

// claimSnapshotCurrent builds a claim-attempt snapshot from live controller
// state plus (when manual is true) a fresh non-blocking evidence read of root.
// A read whose captured (root, generation) no longer matches after relocking
// is discarded so old-root evidence never mixes with new-root leases.
func (c *Controller) claimSnapshotCurrent(root Root, generation uint64, manual bool, held ...Blocker) Snapshot {
	var evidence []Blocker
	if manual && root != nil {
		evidence = root.NonBlockingRetirementEvidence(true)
	}
	evidence = append(evidence, held...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.root != root || c.generation != generation {
		evidence = nil
	}
	return c.snapshotWithBlockersLocked(evidence)
}

func (c *Controller) snapshotWithBlockersLocked(extra []Blocker) Snapshot {
	state := Snapshot{
		Phase:         c.phase,
		Timeout:       c.timeout,
		EligibleSince: c.eligibleSince,
		Failure:       c.failure,
	}
	if c.lastAttempt != nil {
		attempt := *c.lastAttempt
		attempt.Blockers = slices.Clone(attempt.Blockers)
		state.LastAttempt = &attempt
	}
	if c.root == nil {
		state.Blockers = append(state.Blockers, Blocker{Category: "unsupported"})
	}
	if c.timeout > 0 && !c.eligibleSince.IsZero() {
		state.Deadline = c.eligibleSince.Add(c.timeout)
	}
	state.Blockers = append(state.Blockers, extra...)
	for _, blocker := range c.active {
		state.Blockers = append(state.Blockers, blocker)
	}
	slices.SortFunc(state.Blockers, func(a, b Blocker) int {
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
// obligations without consulting cached evidence.
func (c *Controller) TryClaim(manual bool) (*Claim, Snapshot, error) {
	// The injected clock is a callback boundary; do not call it under mu.
	var now time.Time
	if !manual {
		now = c.clock.Now()
	}
	c.mu.Lock()
	if c.phase != "resident" {
		root, generation := c.root, c.generation
		c.mu.Unlock()
		return nil, c.claimSnapshotCurrent(root, generation, manual), ErrUnavailable
	}
	if len(c.active) != 0 || c.root == nil {
		root, generation := c.root, c.generation
		// Capture held leases under the same lock that read the predicate so a
		// lease released before claimSnapshotCurrent relocks still explains the
		// refusal.
		held := make([]Blocker, 0, len(c.active))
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
	c.claim = &Claim{controller: c, root: c.root, generation: c.generation}
	claim := c.claim
	c.mu.Unlock()

	blockers, evidenceErr := claim.root.FenceAndReadRetirementEvidence(claim)
	if evidenceErr != nil || len(blockers) != 0 {
		claim.root.ClearRetirementFence(claim)
	}
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return nil, c.claimSnapshotCurrent(claim.root, claim.generation, manual), ErrUnavailable
	}
	if len(blockers) != 0 || evidenceErr != nil {
		claim.finished = true
		c.claim = nil
		c.phase = "resident"
		c.eligibleSince = time.Time{}
		snapshot := c.snapshotWithBlockersLocked(blockers)
		root := claim.root
		c.mu.Unlock()
		c.Changed()
		if root != nil {
			root.WakeRunnableInputAfterResidency()
		}
		return nil, snapshot, evidenceErr
	}
	snapshot := c.snapshotWithBlockersLocked(blockers)
	c.mu.Unlock()
	return claim, snapshot, nil
}

func (c *Controller) validClaimLocked(claim *Claim) bool {
	return c.phase == "preparing" && claim != nil && c.claim == claim &&
		claim.controller == c && claim.root == c.root && claim.generation == c.generation &&
		!claim.committed && !claim.finished
}

// Abort reopens admission only for the exact uncommitted preparation.
func (c *Controller) Abort(claim *Claim, failure string) error {
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return ErrUnavailable
	}
	claim.finished = true
	// Keep outer admission closed until the exact tree fence has been removed.
	c.mu.Unlock()
	if claim.root != nil {
		claim.root.ClearRetirementFence(claim)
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
	if root != nil {
		root.WakeRunnableInputAfterResidency()
	}
	return nil
}

// Run drives the daemon-owned idle timer until ctx is done. It is the only
// automatic source of retirement claims: every other caller passes manual=true
// to TryClaim.
func (c *Controller) Run(ctx context.Context, retire func(context.Context, *Claim) error, report func(Attempt)) error {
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
		resident := c.root != nil && c.phase == "resident"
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
				c.mu.Lock()
				changed := c.lastAttempt == nil || !sameReason(*c.lastAttempt, *attempt)
				c.mu.Unlock()
				if changed && report != nil {
					report(*attempt)
				}
				c.mu.Lock()
				c.lastAttempt = attempt
				c.mu.Unlock()
			}
			evaluate()
		}
	}
}

func (c *Controller) attemptRetirement(ctx context.Context, retire func(context.Context, *Claim) error) *Attempt {
	at := c.clock.Now()
	claim, refusal, err := c.TryClaim(false)
	if claim != nil {
		err := retire(ctx, claim)
		c.mu.Lock()
		committed := claim.committed
		c.mu.Unlock()
		if err != nil && !committed {
			return &Attempt{At: at, Error: err.Error()}
		}
		return nil
	}
	if err == nil && len(refusal.Blockers) == 0 {
		return nil
	}
	attempt := &Attempt{At: at, Blockers: refusal.Blockers}
	if err != nil {
		attempt.Error = err.Error()
	}
	return attempt
}

func sameReason(a, b Attempt) bool {
	return a.Error == b.Error && slices.Equal(a.Blockers, b.Blockers)
}
