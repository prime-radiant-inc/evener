package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// Delegate-lane disposal tunables (auto-delegate-lane-disposal spec §Constants).
// Package vars hold the mutex and override stack so tests can shorten the
// shipped budget without waiting wall-clock time.
//
// defaultLaneClosePassBudget bounds a session's close, and a cleanup asked
// for on its own (dispose, unlock, a rollback). It is long because each of a
// cleanup's git commands is a separate sandboxed process, slow on a busy host,
// and a cleanup cut off midway leaves its lane behind. Each command keeps its
// own cap (worktree.GitTimeoutMS). A close wedged behind a tool call that cannot
// be cancelled gives up after half of the budget.
const defaultLaneClosePassBudget = 15 * time.Minute

var (
	laneClosePassBudgetMu sync.RWMutex
	// laneClosePassBudgetOverrides holds the active temporary budgets. The
	// override pointers let each restore closure remove its own entry even when
	// nested scopes finish out of order.
	laneClosePassBudgetOverrides []*closePassBudgetOverride
	// laneTailWarnThreshold is the lane count above which the budget-exempt
	// touch+unlock tail earns a second aggregated warning (a pathological
	// session leaked far more lanes than a close pass can collect).
	laneTailWarnThreshold = 50
	// laneSweepDelay is how long after a top-level session opens its one-shot
	// P3 residue-collection sweep fires (spec §P3): long enough to clear the
	// revival races a just-restored owner needs to re-lock its own lanes.
	laneSweepDelay = 10 * time.Minute
	// laneGrace is the minimum sidecar mtime age (spec §P3 "Grace = sidecar
	// mtime") before the P3 sweep will collect an unlocked delegate lane. Every
	// KEEP path touches the sidecar first, so a lane a close pass just released
	// stays untouched until the hand-off window has passed.
	laneGrace = 30 * time.Minute
)

type closePassBudgetOverride struct {
	budget time.Duration
}

func laneClosePassBudget() time.Duration {
	laneClosePassBudgetMu.RLock()
	defer laneClosePassBudgetMu.RUnlock()
	if n := len(laneClosePassBudgetOverrides); n > 0 {
		return laneClosePassBudgetOverrides[n-1].budget
	}
	return defaultLaneClosePassBudget
}

// SetLaneClosePassBudget installs a temporary close-cascade budget and returns
// a restore function. The restore is safe to call once, and overrides can be
// restored in any order without clobbering a still-active nested scope. This
// is intended for end-to-end tests that need to shorten the shipped budget
// without racing a close already running in the background.
func SetLaneClosePassBudget(d time.Duration) (restore func()) {
	override := &closePassBudgetOverride{budget: d}
	laneClosePassBudgetMu.Lock()
	laneClosePassBudgetOverrides = append(laneClosePassBudgetOverrides, override)
	laneClosePassBudgetMu.Unlock()

	return sync.OnceFunc(func() {
		laneClosePassBudgetMu.Lock()
		defer laneClosePassBudgetMu.Unlock()
		for i, active := range laneClosePassBudgetOverrides {
			if active != override {
				continue
			}
			laneClosePassBudgetOverrides = slices.Delete(laneClosePassBudgetOverrides, i, i+1)
			return
		}
	})
}

// isolationLane names one stable worktree-isolated delegate lane.
type isolationLane struct {
	delegateID string
	path       string
	// branch is the lane's git branch, resolved from its sidecar via
	// Sidecar.BranchOrName(). Only the branch-acting paths populate it — a
	// lane built for the touch+unlock tail or a relock never touches a branch.
	branch string
	// keepBranch removes the lane folder and leaves branch in place.
	keepBranch bool
	// markerSessionID is the session the lane's evener:dlg: marker names: the
	// one that spawned the lane-owning delegate, whose disposal lifecycle owns
	// the lane and whose activity evidence the orphan reclaim reads. A re-lock
	// restores this marker even when the launch revalidating the lane runs on
	// another session of the tree, as a shared descendant's wake does.
	markerSessionID string
}

// disposeDelegateLanesAtClose disposes the isolation delegate lanes this
// session created, in this session's own close path (native worktree tools
// spec §9 step 4). It runs AFTER child sessions are closed and BEFORE the
// jobstore is closed, because the disposed mark (step 5) is a durable append:
// the store must still be open. Per lane, in the load-bearing order the spec
// pins (rev-7 rejected marking first): evaluate the shared unchanged predicate,
// then either UNLOCK+KEEP a changed lane (descriptor untouched, still
// resumable) or UNLOCK → `git worktree remove` (non-force) → mark disposed →
// delete branch+sidecar for an unchanged one. A late dirty write racing the
// clean check makes the non-force remove refuse, which downgrades the lane back
// to KEEP and re-locks it. Every step is best-effort: a lane it cannot cleanly
// dispose is left for `sweep` / the crash net (step 5's WorkingDir stat), never
// force-removed. The kept lanes are surfaced as a close-time notice.
func (s *Session) disposeDelegateLanesAtClose(ctx context.Context) {
	if s.delegateController == nil {
		return
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return // env swapping / local git worktrees are a local-env-only feature
	}
	delegates := s.delegateController.ownedStableWorktreeSnapshots(s)
	if len(delegates) == 0 {
		return
	}

	// The whole close cascade shares ONE budget (spec §P0, Implementation-order
	// item 4): reuse an incoming cascade deadline, or mint one here when this is
	// the initiating close. The close-cascade budget bounds evaluation + disposal git
	// work only — never the touch+unlock tail below.
	budgetCtx, cancel := ensureCloseBudget(ctx)
	defer cancel()

	var kept []string
	var tail []string
	for _, delegate := range delegates {
		lane := isolationLane{delegateID: delegate.delegateID, path: delegate.descriptor.WorkingDir}
		// Budget check at the top of each iteration: once the deadline passes,
		// every remaining lane gets ONLY the budget-exempt touch+unlock tail (no
		// predicate evaluation, no remove/branch-D) so a pathological session
		// never blocks shutdown on git — yet no lane is ever left locked.
		if budgetCtx.Err() != nil {
			if note := s.touchUnlockLaneTail(local, lane); note != "" {
				tail = append(tail, note)
			}
			continue
		}
		note, wasKept := s.disposeOneDelegateLane(budgetCtx, local, delegate)
		// The budget can expire inside a git operation after the top-of-loop
		// check. Route that lane through the same non-expiring safety tail as all
		// later lanes so an interrupted lock query or unlock never strands it
		// locked.
		if budgetCtx.Err() != nil {
			if tailNote := s.touchUnlockLaneTail(local, lane); tailNote != "" {
				tail = append(tail, tailNote)
			}
			continue
		}
		if wasKept {
			kept = append(kept, note)
		}
	}
	if len(kept) > 0 {
		s.emit(events.WarningData{
			Message: "kept " + strconv.Itoa(len(kept)) + " isolation worktree lane(s) not collected automatically (unmerged or squash-merged), dirty, or unverifiable at session close: " + strings.Join(kept, "; "),
		})
	}
	if len(tail) > 0 {
		s.emit(events.WarningData{
			Message: "close budget exhausted; " + strconv.Itoa(len(tail)) + " isolation worktree lane(s) touched+unlocked without disposal (evaluation skipped, left resumable for sweep): " + strings.Join(tail, "; "),
		})
		if len(tail) > laneTailWarnThreshold {
			s.emit(events.WarningData{
				Message: "delegate lane close tail of " + strconv.Itoa(len(tail)) + " lane(s) exceeded threshold " + strconv.Itoa(laneTailWarnThreshold) + ": this session leaked more isolation lanes than a bounded close pass can collect",
			})
		}
	}
}

// disposeOneDelegateLane applies the existing close-time D0 and lock
// rules, then fsyncs stable resumability closure before the first destructive
// worktree operation. A closure failure leaves the lane intact.
func (s *Session) disposeOneDelegateLane(ctx context.Context, local *execenv.LocalExecutionEnvironment, delegate delegateWorktreeSnapshot) (note string, kept bool) {
	lane := isolationLane{delegateID: delegate.delegateID, path: delegate.descriptor.WorkingDir}
	lanePath := filepath.Clean(lane.path)
	if lanePath == "" || lanePath == "." {
		return "", false
	}
	// A mid-tree delegate session closes while the shared controller is still
	// live: fence its lane's subtree so a descendant cold restore cannot install
	// into the lane this close is about to unlock and remove. The root close has
	// already set c.closing, which refuses every admission on its own.
	switch s.delegateController.beginSubtreeLaneHandoff(lane.delegateID) {
	case laneHandoffAcquired:
		defer s.delegateController.endSubtreeLaneHandoff(lane.delegateID)
	case laneHandoffAlreadyCovered:
		// Closing or an ancestor's handoff already fences this lane's whole
		// subtree, so this disposal can proceed without a second fence.
	default:
		// Work is in flight in this lane's own subtree; retain it (and its lock).
		return lane.delegateID + " at " + lanePath + " (descendant admission in flight; retained)", true
	}
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return "", false
	}
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return "", false
	}
	defer done()
	run := s.newWorktreeGitRunner(ctx, controlEnv)
	metaDir, sc, scErr := worktree.LaneRecord(s.currentStateDir(), lane.delegateID, lanePath)
	if scErr != nil {
		return "", false
	}
	lane.branch = sc.BranchOrName()

	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil {
		return "", false
	}
	st := entry.LockState(s.id, lane.delegateID)
	laneRun, doneRead := s.worktreeLaneReadRunner(ctx, run, controlEnv, metaDir, lanePath, sc)
	defer doneRead()
	collectible, _, evalErr := worktree.Automatic.CheckLane(laneRun, laneRun, lanePath, sc)
	if evalErr != nil || !collectible {
		if !s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID) {
			return "", false
		}
		if evalErr != nil {
			return lane.delegateID + " at " + lanePath + " (state unverifiable)", true
		}
		dirty := "dirty unknown"
		if clean, _, cleanErr := worktree.CleanTree(laneRun, lanePath); cleanErr == nil {
			dirty = fmt.Sprintf("dirty=%t", !clean)
		}
		ahead := "ahead unknown"
		if count, _, ok := worktree.AheadCount(laneRun, lanePath, sc.BaseSHA, lane.branch); ok {
			ahead = fmt.Sprintf("%d ahead", count)
		}
		return fmt.Sprintf("%s at %s (branch %s, %s, %s)", lane.delegateID, lanePath, lane.branch, ahead, dirty), true
	}

	removalControl, doneRemoval := s.worktreeRemovalControl(controlEnv, metaDir, lanePath, sc)
	defer doneRemoval()
	if err := requireRemovableLane(run, removalControl, lanePath); err != nil {
		if !s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID) {
			return "", false
		}
		return lane.delegateID + " at " + lanePath + " (" + err.Error() + ")", true
	}

	closedState, _, plans, closeErr := s.delegateController.closeStableWorktreeResumability(s, lane.delegateID, stableWorktreeDisposalReason, true)
	if closeErr != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane resumability closure failed for %s: %v", lane.delegateID, closeErr)})
		return lane.delegateID + " at " + lanePath + " (resumability closure failed; retained intact)", true
	}
	s.delegateController.emitDelegateUpdates(plans)
	runtime := closedState.runtime
	if runtime == nil {
		runtime = delegate.runtime
	}
	outcome, cleanupNote := s.disposeUnchangedLaneMechanics(laneRun, removalControl, st, lane, metaDir, downgradeUnlockKeep, false)
	if outcome == laneKept {
		return cleanupNote + " (resumability closed; retained residue)", true
	}
	if outcome == laneDeclined {
		if cleanupNote != "" {
			return lane.delegateID + " at " + lanePath + " (resumability closed; retained residue: " + cleanupNote + ")", true
		}
		return lane.delegateID + " at " + lanePath + " (resumability closed; retained residue because the cleanup lock could not be released or ownership changed)", true
	}
	scratchWarn := s.disposeOwnedChildScratch(closedState.descriptor.ChildSessionID, runtime)
	cleanupNote = strings.TrimSpace(cleanupNote + " " + scratchWarn)
	if cleanupNote != "" {
		s.emit(events.WarningData{Message: cleanupNote})
	}
	return "", false
}

// closeBudgetMintHook is a test-only seam invoked exactly when ensureCloseBudget
// MINTS a fresh deadline (not when it reuses an inherited one), so a cascade test
// can assert the whole close/dispose cascade minted a single shared budget. It is
// nil in production.
var closeBudgetMintHook func()

type closeBudgetContextKey struct{}

func closePassBudget(ctx context.Context) time.Duration {
	if ctx != nil {
		if budget, ok := ctx.Value(closeBudgetContextKey{}).(time.Duration); ok {
			return budget
		}
	}
	return laneClosePassBudget()
}

// ensureCloseBudget returns a context carrying the shared close-cascade deadline.
// When ctx already carries a deadline (a descendant reached through the close
// cascade), it is reused unchanged so per-session budgets never stack. The
// budget value is attached separately from the deadline so every close phase
// keeps using the value minted by the initiating close even if a test override
// changes while the cascade is running.
func ensureCloseBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(closeBudgetContextKey{}).(time.Duration); ok {
		return ctx, func() {}
	}
	budget := laneClosePassBudget()
	ctx = context.WithValue(ctx, closeBudgetContextKey{}, budget)
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	if closeBudgetMintHook != nil {
		closeBudgetMintHook()
	}
	timed, cancelTimeout := context.WithTimeout(ctx, budget)
	// The cascade's ONE publication cutoff is minted HERE, on the context every
	// descendant of this close inherits, rather than by the first disposal pass
	// that happens to need one. A cutoff minted by a pass lived only on that
	// pass's own derived context, so the next pass -- a resident child, or the
	// root after its children -- found no value, minted another, and reserved a
	// fresh slice of what was left. N children therefore spent the removals'
	// time in N serial waits even though each pass looked like one reservation.
	if cutoff, ok := closeStopJoinCutoff(timed); ok {
		timed = context.WithValue(timed, closeCascadePublicationKey{}, cutoff)
	}
	return timed, cancelTimeout
}

// closeStopJoinCutoff reports the absolute deadline closeStopJoinContext would
// mint for ctx, without creating a context and without reporting an
// ObserveCloseStopJoinBudget observation. ensureCloseBudget needs the deadline
// alone to record the cascade's single publication cutoff, and the observer's
// readers count the stop joins a close performs -- a cutoff recorded for
// publication is not one of those joins.
func closeStopJoinCutoff(ctx context.Context) (time.Time, bool) {
	cascadeDeadline, bounded := ctx.Deadline()
	if !bounded {
		return time.Time{}, false
	}
	return time.Now().Add(closeStopJoinBudget(time.Until(cascadeDeadline), closePassBudget(ctx))), true
}

// closeCascadePublicationKey carries the ONE publication cutoff a close cascade
// mints, so successive passes reuse it instead of each reserving a fresh slice.
type closeCascadePublicationKey struct{}

// closeCascadePublicationContext returns the close cascade's single publication
// cutoff, creating it on the first call and reusing it for every later pass in
// the same cascade.
//
// closeStopJoinContext derives its budget from what is LEFT of the cascade, so
// calling it once per pass charges the reservation repeatedly: each resident
// child's disposal pass created a fresh cutoff before the root began its own,
// and several children publishing to a full root stream halved the remainder
// again and again. Eight such waits took the default 30-second cascade under 120
// milliseconds before any Git work ran, and the root's collectible lanes were
// left on disk for a later sweep.
//
// One cutoff per cascade makes the reservation what it was meant to be: a single
// slice, shared by every publisher in the pass, so the time the removals need
// cannot be spent by the number of children that happen to exist. A nil
// returned cancel is valid and means the cutoff was already minted upstream.
func closeCascadePublicationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline, minted := ctx.Value(closeCascadePublicationKey{}).(time.Time)
	if !minted {
		// No inherited cutoff: this pass is not running under a close cascade
		// that minted one (a direct caller, or a context carrying a deadline of
		// its own). Reserve a slice for this pass alone. The cascade's shared
		// case is minted once by ensureCloseBudget, on the context every
		// descendant inherits.
		cutoff, cancel := closeStopJoinContext(ctx)
		if d, ok := cutoff.Deadline(); ok {
			cutoff = context.WithValue(cutoff, closeCascadePublicationKey{}, d)
		}
		return cutoff, cancel
	}
	// A later pass: reuse the same cutoff. It ends when the cascade's slice
	// ends, not when this pass's own share would have.
	cutoff, cancel := context.WithDeadline(ctx, deadline)
	return context.WithValue(cutoff, closeCascadePublicationKey{}, deadline), cancel
}

// laneCloseReleaseBudget bounds one session's close-time lock-release pass. It
// reserves half of the close-cascade budget, the same split closeStopJoinContext
// makes and for the same reason: child sessions close serially inside the
// parent's close, and every one of them runs this pass on a budget of its own.
// Halving caps that amplification — a wedged git costs the cascade budget plus
// (K children + 1) x budget/2 rather than (K + 1) x the full
// budget.
func laneCloseReleaseBudget(ctx context.Context) time.Duration {
	return closePassBudget(ctx) / 2
}

// closeStopJoinContext reserves half of the shared close budget for the
// bounded joins and teardown that follow the delegate stop. A stop driver can
// be parked forever behind an uncancellable tool call; letting that driver
// consume the entire cascade deadline makes the later bounded joins nominal
// only and turns an abandoned subtree into a full-budget shutdown. If this is
// a descendant close, halve the remaining inherited budget instead so a nested
// stop cannot consume the time its parent has left.
func closeStopJoinContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	cascadeBudget := closePassBudget(ctx)
	budget := cascadeBudget / 2
	cascadeDeadline, bounded := ctx.Deadline()
	if bounded {
		budget = closeStopJoinBudget(time.Until(cascadeDeadline), cascadeBudget)
	}
	stopCtx, cancel := context.WithTimeout(ctx, budget)
	if bounded {
		if stopDeadline, ok := stopCtx.Deadline(); ok {
			if ObserveCloseStopJoinBudget != nil {
				ObserveCloseStopJoinBudget(stopDeadline, cascadeDeadline, cascadeBudget)
			}
		}
	}
	return stopCtx, cancel
}

// CloseStopJoinBudgetForCascade applies the stop-join split using the immutable
// budget captured by the initiating close cascade.
func CloseStopJoinBudgetForCascade(remaining, cascadeBudget time.Duration) time.Duration {
	return closeStopJoinBudget(remaining, cascadeBudget)
}

func closeStopJoinBudget(remaining, cascadeBudget time.Duration) time.Duration {
	budget := cascadeBudget / 2
	if remaining < budget {
		budget = remaining / 2
	}
	return budget
}

// ObserveCloseStopJoinBudget is the context-independent observation seam for
// cmd/evener's wedged-delegate run tests. It sees every stop join
// closeStopJoinContext bounds under a cascade deadline: the stop's own deadline,
// the cascade's, and the exact immutable cascade budget. They check the close
// tree's wiring off these values instead of wall-clock time, which host load can
// stretch past any ceiling. Nil in production.
var ObserveCloseStopJoinBudget func(stopDeadline, cascadeDeadline time.Time, cascadeBudget time.Duration)

// touchUnlockLaneTail runs the budget-exempt tail for a lane the close pass could
// not reach before the budget expired (spec §P0, rev-9.1 finding O2): touch the
// sidecar (so P3's grace keys on a fresh mtime) and release the disposer's own
// lock — two cheap constant-cost ops, no predicate evaluation and no remove. It
// uses a non-expiring background git runner precisely because the budget is
// already spent. The lock is kept when an admission is in flight in the lane's
// subtree, because unlocking would expose the installing runtime to a later
// sweep; the retention is reported in the tail warning. Returns a
// human-readable note for the aggregated tail warning, or "" for a lane not
// ours to touch.
func (s *Session) touchUnlockLaneTail(local *execenv.LocalExecutionEnvironment, lane isolationLane) string {
	lanePath := filepath.Clean(lane.path)
	if s.delegateController != nil {
		switch s.delegateController.beginSubtreeLaneHandoff(lane.delegateID) {
		case laneHandoffAcquired:
			defer s.delegateController.endSubtreeLaneHandoff(lane.delegateID)
		case laneHandoffAlreadyCovered:
			// Closing or an ancestor's handoff already fences this lane.
		default:
			// An admission is in flight in this lane's subtree. Unlocking here
			// would expose the lane to a later sweep while its runtime is still
			// installing; keep the lock and report the retention.
			return lane.delegateID + " at " + lanePath + " (descendant admission in flight; lock retained)"
		}
	}
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return ""
	}
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return ""
	}
	defer done()
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)
	metaDir, _, err := worktree.LaneRecord(s.currentStateDir(), lane.delegateID, lanePath)
	if err != nil {
		return ""
	}

	entry, lsErr := worktree.ReadEntry(run, lanePath)
	if lsErr != nil {
		// Lock state unverifiable: still touch so the lane's grace mtime is
		// fresh; leave the lock alone (we cannot prove it is ours to release).
		touchSidecar(metaDir, lane.delegateID)
		return lane.delegateID + " at " + lanePath + " (lock state unverifiable)"
	}
	st := entry.LockState(s.id, lane.delegateID)
	s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID)
	return lane.delegateID + " at " + lanePath
}

// touchSidecar rewrites the lane's sidecar in place (identical content, fresh
// mtime) so P3's residue-collection grace keys on a recent timestamp for a KEPT
// lane. Best-effort: a touch failure is not fatal — the lane is still unlocked
// and resumable, matching every other best-effort close-time git op.
func touchSidecar(metaDir, delegateID string) {
	_ = worktree.UpdateSidecar(metaDir, delegateID, func(*worktree.Sidecar) {})
}

// downgradePolicy selects how a late-dirty remove refusal is handled when an
// UNCHANGED lane cannot be cleanly removed: a write raced the clean check and
// git refused the non-force remove, so the lane is downgraded back to KEEP.
type downgradePolicy int

const (
	// downgradeRelockKeep re-locks the disposer's own evener:dlg marker on the
	// kept lane (live dispose: the owner is still around to hold the lock).
	downgradeRelockKeep downgradePolicy = iota
	// downgradeUnlockKeep leaves the kept lane unlocked (close path: a dead
	// owner whose lock nobody would ever release again).
	downgradeUnlockKeep
)

// laneDisposalOutcome distinguishes how disposeUnchangedLaneMechanics ended, so
// the model-facing dispose op can report an honest result (the close path only
// needs the kept/not-kept bit). laneDisposed covers both a clean remove and a
// concurrent-collector race where the lane was already gone when git refused
// the remove — either way the descriptor is marked Disposed and remnants are
// cleaned. laneKept is a lane whose removal failed, whatever stopped it (KEEP).
// laneDeclined is a lane the mechanics would not touch (foreign/session lock, or
// its own unlock failed) — left for sweep, never marked.
type laneDisposalOutcome int

const (
	laneDisposed laneDisposalOutcome = iota
	laneKept
	laneDeclined
)

// disposeUnchangedLaneMechanics runs the unlock → `git worktree remove`
// (non-force) → mark disposed → `branch -D` → sidecar-delete sequence for an
// UNCHANGED lane already judged collectible. It is the shared core of close-time
// disposal and the live `dispose` op. It returns laneDisposed, with removeLane's
// warning as the note, when the lane is removed (or was already gone to a
// concurrent collector) and marked, laneDeclined for a foreign / session-locked
// lane it will not touch (ActRefuse) or one whose own unlock failed, and laneKept
// with a note when the remove fails: a late dirty write that a non-force remove
// refuses, or a removal that stopped partway. The lane is then downgraded back to
// KEEP per the downgrade policy.
// forceRemove uses `git worktree remove --force` (spec §P1 step 8 "non-force
// unless dirty-forced"): the model-facing dispose op sets it when `force_dirty`
// discards a dirty lane, which a non-force remove would refuse. The close path
// never forces — a late dirty write there downgrades back to KEEP instead.
func (s *Session) disposeUnchangedLaneMechanics(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, st worktree.LockState, lane isolationLane, metaDir string, downgrade downgradePolicy, forceRemove bool) (outcome laneDisposalOutcome, note string) {
	if lane.branch == "" {
		// Defense in depth: a lane record that never resolved its branch (a
		// future caller's omission) must not delete the sidecar and strand the
		// real branch behind it. Touch nothing; the lane stays exactly as it
		// is, like a lane whose lock could not be released.
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", lane.delegateID)})
		return laneDeclined, "its branch was never resolved"
	}
	lanePath := filepath.Clean(lane.path)
	switch worktree.Decide(worktree.EvDisposeUnchanged, st) {
	case worktree.ActUnlock:
		// Touch BEFORE the unlock (spec §P0): if a late-dirty write downgrades
		// this to KEEP below, the lane is already released with a fresh sidecar;
		// on the common success path the sidecar is deleted anyway.
		touchSidecar(metaDir, lane.delegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return laneDeclined, "" // cannot release our lock; leave the lane for sweep
		}
	case worktree.ActNone:
		// Crash residue: already unlocked. The unlock is vacuous (running it on
		// an unlocked tree is fatal on git), so proceed straight to remove.
	default:
		return laneDeclined, "" // ActRefuse: not the disposer's dlg lock — leave it
	}

	if s.worktreeDisposeBeforeRemove != nil {
		s.worktreeDisposeBeforeRemove(lanePath)
	}
	warning, err := removeLane(run, control, lanePath, forceRemove)
	if err != nil {
		// A write since the lane was judged clean, or a removal that stopped
		// partway: git still has the lane, so its record and branch stay.
		switch downgrade {
		case downgradeRelockKeep:
			marker := worktree.FormatDelegateMarker(lane.delegateID, s.id)
			if _, lockErr := run("worktree", "lock", "--reason", marker, lanePath); lockErr != nil {
				s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s kept after eviction but its lock could not be re-acquired at %s: %v", lane.delegateID, lanePath, lockErr)})
			}
			return laneKept, fmt.Sprintf("%s at %s (not removed: %v; re-locked)", lane.delegateID, lanePath, err)
		default: // downgradeUnlockKeep
			return laneKept, fmt.Sprintf("%s at %s (not removed: %v; kept unlocked)", lane.delegateID, lanePath, err)
		}
	}

	if lane.keepBranch {
		s.recordKeptLaneBranch(run, lane, metaDir)
		return laneDisposed, warning
	}

	// Delete the branch (unchanged lane: tip == base, no work lost) and the
	// sidecar. Best-effort — the lane is already unrevivable.
	if _, err := run("branch", "-D", lane.branch); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane branch delete failed for %s: %v", lane.delegateID, err)})
	}
	_ = worktree.DeleteSidecar(metaDir, lane.delegateID)
	return laneDisposed, warning
}

// recordKeptLaneBranch leaves a removed lane's branch in place with the same
// removal record `remove` writes, so sweep deletes the branch only once it
// merges.
func (s *Session) recordKeptLaneBranch(run worktree.GitRunner, lane isolationLane, metaDir string) {
	if err := s.recordRemovedLane(run, metaDir, lane.delegateID, lane.branch, false); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s removal record: %v", lane.delegateID, err)})
	}
}

// unlockLaneIfOwn routes a changed-lane / unverifiable-lane unlock through the
// pure lock decision core (never hand-rolled reason parsing): it releases the
// lane's evener:dlg: lock when the observed state is the disposer's own marker,
// is a no-op for an already-unlocked (crash-residue) lane, and returns false
// when the state is foreign or a plain session marker (someone switched in) so
// the caller declines to touch it. Only ActUnlock and ActNone keep the lane.
// On both keeping outcomes it touches the sidecar BEFORE releasing the lock
// (spec §P0), so once the lane is observable as unlocked its sidecar is already
// fresh for P3's grace; a foreign / declined lane (ActRefuse) is never touched.
func (s *Session) unlockLaneIfOwn(run worktree.GitRunner, ev worktree.LockEvent, st worktree.LockState, lanePath, metaDir, delegateID string) bool {
	switch worktree.Decide(ev, st) {
	case worktree.ActUnlock:
		touchSidecar(metaDir, delegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return false
		}
		return true
	case worktree.ActNone:
		touchSidecar(metaDir, delegateID)
		return true
	default:
		return false
	}
}

// unlockOwnManagedWorktreeAtClose releases every managed worktree this session's
// own marker still holds on a clean close (native worktree tools spec §5
// close-unlock), so a close→resume round-trip re-enters unlocked trees. This is
// distinct from delegate-lane disposal: a managed worktree is unlocked on disk,
// never removed.
//
// It sweeps the project's managed lanes rather than only the occupied one
// (worktreeCurrentPath). A lane keeps this session's marker after a process
// death inside it, and after a resume whose re-entry was refused (child session,
// non-local env, out-of-project target, unverifiable registry) returned before
// the lane was recorded as current — and the residue sweeps take only unlocked
// lanes, so nothing else ever released it. Once this close finishes the session
// id those markers carry names no live session at all, which makes close the one
// place that can retire them without guessing at another owner's liveness.
//
// Every release routes through the EvLeave lock rule (own session marker →
// unlock; unlocked / foreign / delegate marker → leave untouched), so another
// session's lock stays put and a live delegate lane remains the parent's §9
// disposal lifecycle's to release. Child sessions are in scope: a delegating
// child keeps the full manage_worktree tool (session init strips it only for a
// worktree-isolated child and for a zero delegation allowance), so it does take
// an evener:<child-sid> marker of its own on a lane it creates or switches into.
//
// The pass runs on a release budget of its own, never on the close cascade's
// context. Releasing our own locks is tail work of the same kind as the P0
// pass's budget-exempt touch+unlock tail (which runs its unlocks unbounded),
// just capped: inheriting the cascade deadline would make the guarantee depend
// on how much of that budget the steps before it consumed, and a cascade
// expiring during the registry listing or between two unlocks would leave the
// markers held that this pass exists to clear. laneCloseReleaseBudget keeps the
// independent budget from amplifying across a subtree — see its doc comment for
// the bound.
func (s *Session) unlockOwnManagedWorktreeAtClose(closeCtx context.Context) {
	st := s.worktreeStateSnapshot()
	if st.env == nil || st.mainRepoRoot == "" || st.recordsRoot == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), laneCloseReleaseBudget(closeCtx))
	defer cancel()
	run, _, done, err := s.worktreeControlRun(ctx, st.mainRepoRoot)
	if err != nil {
		return
	}
	defer done()
	owned := worktree.ReadIndex(run, st.recordsRoot, st.project, s.cfg.WorktreeDir)
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("unlocking own worktree locks under %s at close failed: %v", owned.CreateDir, err)})
		return
	}
	for _, e := range owned.Entries(porcelain) {
		if e.Record == nil {
			continue
		}
		if err := e.Occupancy(e.Path, s.id).Leave(run); err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("unlocking own worktree %s at close failed: %v", e.Path, err)})
		}
	}
}
