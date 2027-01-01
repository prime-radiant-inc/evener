// Package retirement owns the process admission fence and idle-retirement
// state machine. It is parameterized over the host root, delegate tree, and
// preparation proof types so it stays free of Session and LLM dependencies.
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

// Clock exposes the existing injectable clock boundary to daemon callers.
type Clock = clock.Clock

// Timer exposes the existing injectable timer boundary to daemon callers.
type Timer = clock.Timer

// Ticker exposes the existing injectable ticker boundary to daemon callers.
type Ticker = clock.Ticker

// ErrUnavailable means the process admission fence is closed.
var ErrUnavailable = errors.New("retirement unavailable")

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

// Hooks binds a Controller to its host root, delegate tree, and preparation
// check without importing those concrete packages.
type Hooks[R comparable, T comparable, P any] struct {
	// NamingTimeout bounds how long TryManualClaim waits for naming leases.
	NamingTimeout time.Duration
	// AttachRoot atomically publishes controller onto root, returning false if
	// root is already bound to a different controller.
	AttachRoot func(root R, controller *Controller[R, T, P]) bool
	// Tree returns root's delegate tree controller (zero if none).
	Tree func(root R) T
	// NonBlockingEvidence reads root's non-blocking obligations.
	NonBlockingEvidence func(root R, includeNaming bool) []Blocker
	// TreeNonBlockingEvidence reads tree's non-blocking obligations.
	TreeNonBlockingEvidence func(tree T, includeNaming bool) []Blocker
	// Evidence reads root's full retirement evidence.
	Evidence func(root R) ([]Blocker, error)
	// SetTreeFence installs claim on tree.
	SetTreeFence func(tree T, claim *Claim[R, T]) error
	// TreeEvidence reads tree's full retirement evidence.
	TreeEvidence func(tree T) ([]Blocker, error)
	// ClearTreeFence removes claim from tree if it still holds it.
	ClearTreeFence func(tree T, claim *Claim[R, T])
	// WakeRunnableInput re-probes runnable input after admission reopens.
	WakeRunnableInput func(root R)
	// Prepare validates durable reconstructibility for the claim. recheck
	// reports whether claim, root, and generation are still current under the
	// controller lock.
	Prepare func(ctx context.Context, claim *Claim[R, T], root R, generation uint64, tree T, recheck func() bool) (P, error)
}

// Controller owns the process admission fence. Its mutex is held only for
// controller state: never across work, callbacks, root locks or waits.
// This primitive is not a runtime eligibility proof; integration must add the
// complete tree predicate before enabling retirement.
type Controller[R comparable, T comparable, P any] struct {
	mu                sync.Mutex
	hooks             Hooks[R, T, P]
	root              R
	generation        uint64
	phase             string
	active            map[uint64]Blocker
	nextLease         uint64
	readers           int
	readersDone       chan struct{}
	changed           chan struct{}
	clock             Clock
	timeout           time.Duration
	configuredTimeout time.Duration
	timeoutWrites     uint64
	eligibleSince     time.Time
	failure           string
	lastAttempt       *Attempt
	claim             *Claim[R, T]
	// evidenceGate is a test-only observation seam: when set it runs inside
	// nonBlockingEvidenceRead, with the caller's captured root and generation
	// already fixed, so a test can change the controller identity while that read
	// is in flight. It is nil in production and is installed before the controller
	// is used concurrently, so it needs no lock of its own.
	evidenceGate func()
	// namingHeld counts the active leases that are a session namer naming its
	// session: work that settles on its own within hooks.NamingTimeout, which
	// a manual retire waits for (TryManualClaim). namingWake is closed, and
	// replaced, whenever the leases change while one of them is held, so a
	// waiting retire re-checks.
	namingHeld int
	namingWake chan struct{}
}

// Claim is an identity-bound preparing fence owned by its controller. Its
// fields are protected by that controller's mutex.
type Claim[R comparable, T comparable] struct {
	owner      any
	root       R
	generation uint64
	tree       T
	committed  bool
	finished   bool
}

// Root returns the root captured when the claim was minted.
func (cl *Claim[R, T]) Root() R { return cl.root }

// Generation returns the controller generation captured when the claim was minted.
func (cl *Claim[R, T]) Generation() uint64 { return cl.generation }

// Tree returns the delegate tree captured when the claim was minted.
func (cl *Claim[R, T]) Tree() T { return cl.tree }

// errTimeoutNegative is the single refusal a negative idle deadline meets,
// whether at controller construction or at a runtime Retarget.
var errTimeoutNegative = errors.New("retirement timeout must not be negative")

// NewController constructs a dormant process admission controller.
func NewController[R comparable, T comparable, P any](timeout time.Duration, clk Clock, hooks Hooks[R, T, P]) (*Controller[R, T, P], error) {
	if timeout < 0 {
		return nil, errTimeoutNegative
	}
	if clk == nil {
		return nil, errors.New("retirement clock is required")
	}
	return &Controller[R, T, P]{
		hooks: hooks, phase: "resident", active: make(map[uint64]Blocker),
		changed: make(chan struct{}, 1), clock: clk, timeout: timeout, configuredTimeout: timeout,
		namingWake: make(chan struct{}),
	}, nil
}

// RealClock returns the production wall clock for daemon callers that cannot
// import the agent-internal clock package.
func RealClock() Clock { return clock.Real() }

// AttachRoot publishes the current serve root and resets the idle deadline to
// the configured baseline: the fresh root starts from the same deadline a
// fresh spawn would boot with, not whatever the predecessor's archive
// decision left armed, and minting that reset as a timeout write supersedes
// every pending undo token, so a stale setter can never undo past the root
// swap. The caller retains its mutation lease through construction,
// publication and old-root settlement. Atomic root publication lets the phase
// check and generation change share one short critical section without
// acquiring a root lock or exposing a split-publication race.
func (c *Controller[R, T, P]) AttachRoot(root R) error {
	var zeroR R
	if root == zeroR {
		return errors.New("retirement root is required")
	}
	c.mu.Lock()
	if c.phase != "resident" {
		c.mu.Unlock()
		return ErrUnavailable
	}
	if c.hooks.AttachRoot != nil && !c.hooks.AttachRoot(root, c) {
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
// "unsupported" instead of being echoed back. Every category a caller actually
// passes must therefore be listed here, or its blocker reports as unknown work.
func (c *Controller[R, T, P]) BeginMutation(sessionID, category string) (func(), error) {
	return c.beginLease(sessionID, category, leaseMutation)
}

// BeginNamingMutation admits a session namer's naming of its session. It
// blocks retirement as autonomous work, like any other lease, but a manual
// retire waits for it to settle rather than being refused (TryManualClaim).
func (c *Controller[R, T, P]) BeginNamingMutation(sessionID string) (func(), error) {
	return c.beginLease(sessionID, "autonomous", leaseNaming)
}

// BeginIdleReleaseCheck admits a periodic idle-release check without treating
// a refusal as activity that resets idle eligibility.
func (c *Controller[R, T, P]) BeginIdleReleaseCheck(sessionID, category string) (func(), error) {
	return c.beginLease(sessionID, category, leaseIdleReleaseCheck)
}

func (c *Controller[R, T, P]) beginLease(sessionID, category string, kind leaseKind) (func(), error) {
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

// TryManualClaim is TryClaim for a user's retire. A session namer only names
// the session and settles on its own, so a retire that arrives while namers
// are the only work holding the process waits for them to release, up to
// NamingTimeout, before claiming, rather than being refused over them (#3921).
// With any other lease held the retire is refused at once, as TryClaim does,
// since waiting would end in the same refusal. An obligation that holds no
// lease but appears in the non-blocking evidence read cannot end the wait on
// its own, and TryClaim refuses over it while it is present, so awaitNaming
// reads those directly and skips the wait when one exists (#4055, #4528).
func (c *Controller[R, T, P]) TryManualClaim(ctx context.Context) (*Claim[R, T], Snapshot, error) {
	c.awaitNaming(ctx, c.hooks.NamingTimeout)
	if err := ctx.Err(); err != nil {
		// The caller gave up while the retire waited: it must not claim.
		return nil, Snapshot{}, err
	}
	return c.TryClaim(true)
}

// awaitNaming returns once namers are no longer the only work holding the
// process, ctx is done or bound has passed on the controller's clock. It
// returns at once, without arming the timer, when non-blocking evidence other
// than the namer's own naming holds the process.
func (c *Controller[R, T, P]) awaitNaming(ctx context.Context, bound time.Duration) {
	c.mu.Lock()
	if !c.onlyNamingLocked() {
		c.mu.Unlock()
		return
	}
	root, generation := c.root, c.generation
	c.mu.Unlock()
	if c.NamingExcludedEvidence(root, generation) {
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

// NamingExcludedEvidence reports whether a non-blocking obligation other than
// a namer's own naming.pending holds the process. root and generation are the
// controller identity the caller captured under c.mu; the read runs without
// c.mu, and a read of a superseded root is discarded.
func (c *Controller[R, T, P]) NamingExcludedEvidence(root R, generation uint64) bool {
	var zeroR R
	if root == zeroR {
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

func (c *Controller[R, T, P]) wakeNamingWaitersLocked() {
	if c.namingHeld != 0 {
		close(c.namingWake)
		c.namingWake = make(chan struct{})
	}
}

func (c *Controller[R, T, P]) onlyNamingLocked() bool {
	return c.phase == "resident" && c.namingHeld != 0 && len(c.active) == c.namingHeld
}

// Changed coalesces notifications; callers notify only after dropping owner locks.
func (c *Controller[R, T, P]) Changed() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// Retarget changes the automatic-retirement idle deadline at runtime, from the
// Hub's archive/unarchive decision. The settled instant is preserved, so the
// new deadline is eligibleSince+timeout. Zero restores the disabled state.
func (c *Controller[R, T, P]) Retarget(timeout time.Duration) (previous time.Duration, token uint64, err error) {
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

// UndoRetarget restores the deadline to `to` only while `token` still names
// the newest timeout write.
func (c *Controller[R, T, P]) UndoRetarget(token uint64, to time.Duration) bool {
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
func (c *Controller[R, T, P]) Borrow() (func(), error) {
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
func (c *Controller[R, T, P]) Commit(claim *Claim[R, T]) error {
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
func (c *Controller[R, T, P]) DrainReaders(ctx context.Context) error {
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

// ValidRetiringClaim reports whether claim is the exact committed, unfinished
// retiring claim for the current root and generation.
func (c *Controller[R, T, P]) ValidRetiringClaim(claim *Claim[R, T]) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase == "retiring" && claim != nil && c.claim == claim &&
		claim.owner == c && claim.root == c.root &&
		claim.generation == c.generation && claim.committed &&
		!claim.finished
}

// SetReleaseFailure records the bounded release diagnostic without reopening
// admission or reopening the claim.
func (c *Controller[R, T, P]) SetReleaseFailure() {
	c.mu.Lock()
	if c.phase == "retiring" {
		c.failure = "release_failed"
	}
	c.mu.Unlock()
	c.Changed()
}

// Prepare validates the exact preparing claim using the host's Prepare hook.
// On any failure the claim is left intact for Abort.
func (c *Controller[R, T, P]) Prepare(ctx context.Context, claim *Claim[R, T]) (P, error) {
	var zeroP P
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return zeroP, ErrUnavailable
	}
	root, generation, tree := claim.root, claim.generation, claim.tree
	c.mu.Unlock()
	recheck := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.validClaimLocked(claim) && c.root == root && c.generation == generation
	}
	return c.hooks.Prepare(ctx, claim, root, generation, tree, recheck)
}

// Snapshot returns a detached view of controller state.
func (c *Controller[R, T, P]) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotWithBlockersLocked(nil)
}

func (c *Controller[R, T, P]) claimSnapshotCurrent(root R, generation uint64, manual bool, held ...Blocker) Snapshot {
	var evidence []Blocker
	if manual {
		evidence = c.nonBlockingEvidenceRead(root, true)
	}
	evidence = append(evidence, held...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.root != root || c.generation != generation {
		evidence = nil
	}
	return c.snapshotWithBlockersLocked(evidence)
}

func (c *Controller[R, T, P]) nonBlockingEvidenceRead(root R, includeNaming bool) []Blocker {
	var zeroR R
	if root == zeroR {
		return nil
	}
	if c.evidenceGate != nil {
		c.evidenceGate()
	}
	var zeroT T
	if c.hooks.Tree != nil {
		if tree := c.hooks.Tree(root); tree != zeroT && c.hooks.TreeNonBlockingEvidence != nil {
			return c.hooks.TreeNonBlockingEvidence(tree, includeNaming)
		}
	}
	if c.hooks.NonBlockingEvidence != nil {
		return c.hooks.NonBlockingEvidence(root, includeNaming)
	}
	return nil
}

func (c *Controller[R, T, P]) snapshotWithBlockersLocked(extra []Blocker) Snapshot {
	var zeroR R
	state := Snapshot{Phase: c.phase, Timeout: c.timeout,
		EligibleSince: c.eligibleSince, Failure: c.failure}
	if c.lastAttempt != nil {
		attempt := *c.lastAttempt
		attempt.Blockers = slices.Clone(attempt.Blockers)
		state.LastAttempt = &attempt
	}
	if c.root == zeroR {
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
// obligations.
func (c *Controller[R, T, P]) TryClaim(manual bool) (*Claim[R, T], Snapshot, error) {
	var zeroR R
	var zeroT T
	// The injected clock is a callback boundary too; do not call it under mu.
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
	if len(c.active) != 0 || c.root == zeroR {
		root, generation := c.root, c.generation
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
	var tree T
	if c.hooks.Tree != nil {
		tree = c.hooks.Tree(c.root)
	}
	c.claim = &Claim[R, T]{owner: c, root: c.root, generation: c.generation, tree: tree}
	claim := c.claim
	c.mu.Unlock()
	var blockers []Blocker
	var evidenceErr error
	if claim.tree != zeroT {
		if c.hooks.SetTreeFence != nil {
			evidenceErr = c.hooks.SetTreeFence(claim.tree, claim)
		}
		if evidenceErr == nil && c.hooks.TreeEvidence != nil {
			var treeBlockers []Blocker
			treeBlockers, evidenceErr = c.hooks.TreeEvidence(claim.tree)
			blockers = append(blockers, treeBlockers...)
		}
	} else if c.hooks.Evidence != nil {
		blockers, evidenceErr = c.hooks.Evidence(claim.root)
	}
	if (evidenceErr != nil || len(blockers) != 0) && claim.tree != zeroT && c.hooks.ClearTreeFence != nil {
		c.hooks.ClearTreeFence(claim.tree, claim)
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
		if root != zeroR && c.hooks.WakeRunnableInput != nil {
			c.hooks.WakeRunnableInput(root)
		}
		return nil, snapshot, evidenceErr
	}
	snapshot := c.snapshotWithBlockersLocked(blockers)
	c.mu.Unlock()
	return claim, snapshot, nil
}

func (c *Controller[R, T, P]) validClaimLocked(claim *Claim[R, T]) bool {
	return c.phase == "preparing" && claim != nil && c.claim == claim &&
		claim.owner == c && claim.root == c.root && claim.generation == c.generation &&
		!claim.committed && !claim.finished
}

// Abort reopens admission only for the exact uncommitted preparation.
func (c *Controller[R, T, P]) Abort(claim *Claim[R, T], failure string) error {
	var zeroR R
	var zeroT T
	c.mu.Lock()
	if !c.validClaimLocked(claim) {
		c.mu.Unlock()
		return ErrUnavailable
	}
	claim.finished = true
	// Keep outer admission closed until the exact tree fence has been removed.
	c.mu.Unlock()
	if claim.tree != zeroT && c.hooks.ClearTreeFence != nil {
		c.hooks.ClearTreeFence(claim.tree, claim)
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
	if root != zeroR && c.hooks.WakeRunnableInput != nil {
		c.hooks.WakeRunnableInput(root)
	}
	return nil
}

// Run drives the daemon-owned idle timer until ctx is done. It is the only
// automatic source of retirement claims: every other caller passes manual=true
// to TryClaim.
func (c *Controller[R, T, P]) Run(ctx context.Context, retire func(context.Context, *Claim[R, T]) error, report func(Attempt)) error {
	var zeroR R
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
		resident := c.root != zeroR && c.phase == "resident"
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

func (c *Controller[R, T, P]) attemptRetirement(ctx context.Context, retire func(context.Context, *Claim[R, T]) error) *Attempt {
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

// Root returns the currently attached root.
func (c *Controller[R, T, P]) Root() R {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.root
}

// IdentityForTest returns the current root and generation pair captured under
// the controller mutex.
func (c *Controller[R, T, P]) IdentityForTest() (R, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.root, c.generation
}

// ClockForTest returns the controller's clock.
func (c *Controller[R, T, P]) ClockForTest() Clock { return c.clock }

// SetEligibleSinceForTest sets eligibleSince under the controller mutex.
func (c *Controller[R, T, P]) SetEligibleSinceForTest(at time.Time) {
	c.mu.Lock()
	c.eligibleSince = at
	c.mu.Unlock()
}

// SetEvidenceGateForTest installs the observation seam used inside
// nonBlockingEvidenceRead.
func (c *Controller[R, T, P]) SetEvidenceGateForTest(fn func()) { c.evidenceGate = fn }

// NextLeaseForTest returns the monotonic lease counter under the mutex.
func (c *Controller[R, T, P]) NextLeaseForTest() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextLease
}

// ChangedChanForTest exposes the coalesced change-notification channel.
func (c *Controller[R, T, P]) ChangedChanForTest() <-chan struct{} { return c.changed }
