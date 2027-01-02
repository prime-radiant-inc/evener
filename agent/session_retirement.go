package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
)

// ExternalChildRetirementBlocked reports a host's local obligations, including jobs and
// watches. The external owner fences admission and checks each host separately.
func ExternalChildRetirementBlocked(s *Session) bool {
	blockers, err := s.retirementEvidence()
	return err != nil || len(blockers) != 0
}

// RetirementClock exposes the existing injectable clock boundary to daemon callers.
type RetirementClock = clock.Clock

// RetirementTimer exposes the existing injectable timer boundary to daemon callers.
type RetirementTimer = clock.Timer

// RetirementTicker exposes the existing injectable ticker boundary to daemon callers.
type RetirementTicker = clock.Ticker

// ErrRetirementUnavailable means the process admission fence is closed.
var ErrRetirementUnavailable = retirement.ErrUnavailable

// RetirementBlocker identifies an obligation that prevents retirement.
type RetirementBlocker = retirement.Blocker

// RetirementSnapshot describes process retirement, not conversation state.
type RetirementSnapshot = retirement.Snapshot

// RetirementAttempt records why an automatic retirement attempt did not retire
// the process.
type RetirementAttempt = retirement.Attempt

// RetirementClaim is an identity-bound preparing fence owned by its controller.
type RetirementClaim = retirement.Claim

type retirementController = retirement.Controller

// RetirementController owns the process admission fence and idle timer.
type RetirementController struct {
	*retirementController
}

// NewRetirementController constructs a dormant process admission controller.
func NewRetirementController(timeout time.Duration, clk RetirementClock) (*RetirementController, error) {
	c, err := retirement.NewController(timeout, naming.Timeout, clk)
	if err != nil {
		return nil, err
	}
	return &RetirementController{retirementController: c}, nil
}

// AttachRoot publishes the current serve root and resets the idle deadline to
// the configured baseline.
func (c *RetirementController) AttachRoot(root *Session) error {
	if root == nil {
		return errors.New("retirement root is required")
	}
	return c.retirementController.AttachRoot(retirementRootAdapter{s: root})
}

// AttachExternalRoot publishes a runtime that prepares its own retirement.
// Tools hosts also have a Session; thin workers rely on external evidence alone.
func (c *RetirementController) AttachExternalRoot(root *Session, evidence func() []RetirementBlocker) error {
	if evidence == nil {
		return errors.New("external retirement evidence is required")
	}
	return c.retirementController.AttachRoot(&externalRetirementRoot{retirementRootAdapter{s: root}, evidence})
}

type externalRetirementRoot struct {
	retirementRootAdapter
	evidence func() []RetirementBlocker
}

func (a *externalRetirementRoot) FenceAndReadRetirementEvidence(claim *RetirementClaim) ([]RetirementBlocker, error) {
	if a.s == nil {
		return a.evidence(), nil
	}
	blockers, err := a.retirementRootAdapter.FenceAndReadRetirementEvidence(claim)
	return append(blockers, a.evidence()...), err
}

// RealRetirementClock returns the production wall clock for daemon callers
// (cmd/evener serve) that cannot import the agent-internal clock package.
func RealRetirementClock() RetirementClock { return clock.Real() }

// retirementRootAdapter implements retirement.Root without adding exported
// methods referencing internal types to Session. It is a comparable single-pointer
// value, so equal *Session pointers compare equal as retirement.Root values.
type retirementRootAdapter struct {
	s *Session
}

func (a retirementRootAdapter) AttachRetirementController(c *retirement.Controller) bool {
	return a.s == nil || a.s.retirementController.CompareAndSwap(nil, c) || a.s.retirementController.Load() == c
}

func (a retirementRootAdapter) NonBlockingRetirementEvidence(includeNaming bool) []RetirementBlocker {
	if a.s == nil {
		return nil
	}
	if tree := a.s.delegateController; tree != nil {
		return tree.retirementNonBlockingEvidenceRead(includeNaming)
	}
	return a.s.retirementNonBlockingEvidenceWithNaming(includeNaming)
}

func (a retirementRootAdapter) FenceAndReadRetirementEvidence(claim *RetirementClaim) ([]RetirementBlocker, error) {
	if tree := a.s.delegateController; tree != nil {
		if err := tree.setRetirementFence(claim); err != nil {
			return nil, err
		}
		blockers, _, err := tree.retirementEvidence()
		return blockers, err
	}
	return a.s.retirementEvidence()
}

func (a retirementRootAdapter) ClearRetirementFence(claim *RetirementClaim) {
	if a.s == nil {
		return
	}
	if tree := a.s.delegateController; tree != nil {
		tree.clearRetirementFence(claim)
	}
}

func (a retirementRootAdapter) WakeRunnableInputAfterResidency() {
	if a.s != nil {
		a.s.wakeRunnableInputAfterResidency()
	}
}

// beginRetirementMutation must be called before any owner lock or first effect.
// Ordinary sessions have no process controller and preserve their existing path.
func (s *Session) beginRetirementMutation(category string) (func(), error) {
	if c := s.retirementController.Load(); c != nil {
		return c.BeginMutation(s.id, category)
	}
	return func() {}, nil
}

// beginNamingRetirementMutation is beginRetirementMutation for a session namer
// naming this session, which a manual retire waits for rather than being
// refused over (RetirementController.TryManualClaim).
func (s *Session) beginNamingRetirementMutation() (func(), error) {
	if c := s.retirementController.Load(); c != nil {
		return c.BeginNamingMutation(s.id)
	}
	return func() {}, nil
}

// retirementInputBlockers is the root-only predicate.
// The caller has closed admission, but holds no controller or session lock.
func (s *Session) retirementInputBlockers() []RetirementBlocker {
	var blockers []RetirementBlocker
	s.mu.Lock()
	if s.state == SessionProcessing || s.goal.InTurnLocked() || !s.turnStartedAt.IsZero() {
		blockers = append(blockers, RetirementBlocker{Category: "turn", SessionID: s.id})
	}
	// External startup output waits for the first prompt. Resume hooks cannot
	// reproduce it, and reading it must not start an autonomous turn.
	startup := len(s.externalStartupContext) != 0 || s.externalStartupStop != ""
	// The full evidence read checks whether a child can restore its steering.
	queued := s.inbox.InputDepth() != 0 || (!s.cfg.ToolsOnlyChild && s.inbox.HasQueued())
	if queued || startup || (!s.cfg.ToolsOnly && s.sessionStartHookStop != "") {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	s.mu.Unlock()
	s.clientMutationsInitMu.Lock()
	store := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if store != nil && store.RetirementInputPending() {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	return blockers
}

// retirementDelegateBlockers checks only this runtime's local obligations.
// No other lock is taken under the manager mutex: each child guards its own state.
func (s *Session) retirementDelegateBlockers() []RetirementBlocker {
	blocked := s.delegateDeliveryResiduePending()
	if m := s.subagents; m != nil {
		m.mu.Lock()
		blocked = blocked || m.children.PendingCount() != 0 || m.children.Closing()
		subs := m.children.Snapshot()
		m.mu.Unlock()
		for _, sub := range subs {
			sub.mu.Lock()
			blocked = blocked || sub.running || sub.driving || sub.finalizing
			sub.mu.Unlock()
		}
	}
	if blocked {
		return []RetirementBlocker{{Category: "delegate", SessionID: s.id, DelegateID: s.owningDelegateID}}
	}
	return nil
}

// Child task reminders wait for the next run. Persistence failures only warn,
// so compare the live queue with what resumeToolsOnly would actually restore.
func childTaskSteeringReplayable(s *Session) bool {
	s.mu.Lock()
	queued := s.inbox.SteeringSnapshot()
	s.mu.Unlock()
	if len(queued) == 0 {
		return true
	}
	for _, entry := range queued {
		if entry.Kind != events.SteeringKindCurrentTask && entry.Kind != events.SteeringKindTasksDone {
			return false
		}
	}
	saved, err := loadQueues(s.stateDir, s.id)
	return err == nil && reflect.DeepEqual(queued, admission.DaemonSourced(saved))
}

// retirementEvidence reads only this Session's owners. The shared delegate
// controller invokes it once per exact resident, outside its mutex and before
// revalidating the captured tree version and pointers. It never scans that tree.
func (s *Session) retirementEvidence() ([]RetirementBlocker, error) {
	blockers := s.retirementLocalBlockers()
	blockers = append(blockers, s.retirementDelegateBlockers()...)
	if s.cfg.ToolsOnlyChild && !childTaskSteeringReplayable(s) {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	// Root attention cached behind a Stop's park or a permanent provider
	// failure's pause is not work this process can do: it waits for the user,
	// and both the attention (transcript fold) and the park (the durable
	// queue/steering holds) are restored by the next resume. A fresh delegate
	// wake or a paced retry is still work. This is pendingRootDelegateAttention's
	// rule, applied inside the one attentionMu section below rather than
	// through it: an arm-retry callback moves IDs from delegateAttentionArmIDs
	// to rootAttentionWakeIDs under attentionMu, and only a single section sees
	// that handoff atomically. The park is read first, the lock order
	// rootAttentionRailParked documents.
	if s.retirementAttentionBlocked(s.rootAttentionRailParked()) {
		blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
	}
	if state, ok := s.getOrCreateGoalStore().Snapshot(); ok && state.Status == goal.StatusActive {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	if s.jobManager != nil {
		jobs := s.jobManager.retirementObservation(false)
		if s.cfg.ToolsOnlyChild {
			s.jobNotifs.mu.Lock()
			jobs.ChildCompletions = s.jobNotifs.inbox.QueuedCompletions()
			if len(jobs.ChildCompletions) != s.jobNotifs.inbox.Owed() {
				blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
			}
			s.jobNotifs.mu.Unlock()
		}
		local, err := jobs.Evidence(s.id)
		blockers = append(blockers, local...)
		if err != nil {
			return blockers, err
		}
	}
	return blockers, nil
}

// retirementNonBlockingEvidenceWithNaming reads this Session's obligations
// whose owner locks cannot be held across admitted durable I/O, so a claim
// attempt may call it while work is admitted without ever waiting on one of
// those locks. It may do a bounded read of the job journal. It is the subset
// of retirementEvidence that omits retirementDelegateBlockers (the delivery and
// child-manager locks) and the shared tree's durable-member validation; the
// attention registry and the job manager's counters are read through their own
// non-blocking forms.
//
// It is deliberately partial, not a claim that the omitted work is always covered
// by a live lease: retirementDelegateBlockers (delegate delivery residue and the
// child-manager locks) and the tree's durable-only member validation can each
// outlive the lease that created them. An early return that takes this read can
// therefore under-report those; it does not invent an obligation it did not read
// (a busy owner lock yields silence in the pre-check), and the full read that
// gates the actual retire/refuse decision runs only once nothing is admitted.
//
// includeNaming keeps this Session's namer's own naming.pending contribution
// (#4055): the claim snapshot passes true; the manual retire's wait pre-check
// passes false, because it waits for a namer and nothing else, and naming.pending
// reports the same "autonomous" category as an active goal, so the namer's
// contribution has to be dropped by identity rather than filtered by category.
// It is also the snapshot/pre-check split for the fail-closed cautions: true
// lets an unreadable source add a shape-honest placeholder to a diagnostic
// snapshot, false keeps the wait pre-check silent on it.
func (s *Session) retirementNonBlockingEvidenceWithNaming(includeNaming bool) []RetirementBlocker {
	blockers := s.retirementLocalBlockersWithNaming(includeNaming)
	blockers = append(blockers, s.retirementNonBlockingAttention(includeNaming)...)
	if state, ok := s.getOrCreateGoalStore().Snapshot(); ok && state.Status == goal.StatusActive {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	if s.jobManager != nil {
		jobs := s.jobManager.retirementObservation(true)
		blockers = append(blockers, jobs.NonBlockingEvidence(s.id, includeNaming)...)
	}
	return blockers
}

// retirementAttentionBlocked reports whether the attention registry holds an
// obligation. parked is rootAttentionRailParked's answer, read before
// attentionMu per the lock order that function documents. It takes attentionMu.
func (s *Session) retirementAttentionBlocked(parked bool) bool {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.retirementAttentionBlockedLocked(parked)
}

// retirementAttentionBlockedLocked is the one attention predicate shared by the
// full and non-blocking reads, so the two cannot drift. Callers hold
// attentionMu; parked is the durable rail hold, read before the lock. It never
// calls rootAttentionRailParked itself, so it cannot invert that lock order.
// stableAttentionRetry is deliberately absent: the full read does not count it,
// so counting it here would change the decision read.
func (s *Session) retirementAttentionBlockedLocked(parked bool) bool {
	deferred := s.rootAttentionPaused && !s.rootAttentionWake && !s.rootAttentionRetry.Active()
	rootAttentionPending := len(s.rootAttentionWakeIDs) != 0 && !parked && !deferred
	return rootAttentionPending || s.rootAttentionRetry.Active() || s.attentionCallbacks != 0 || len(s.delegateAttentionArmIDs) != 0 || s.delegateAttentionArmRetry.Active()
}

// retirementNonBlockingAttention reads the attention registry without waiting
// on admitted transcript work. attentionMu is held across a durable transcript
// fold (rearmRootDelegateAttentionFromTranscript), so the read uses TryLock,
// mirroring the tree read's owner TryLock branch (#4055). A busy lock reports
// nothing for the manual retire's wait pre-check, so the retire keeps waiting
// rather than treating contention as clear; reportUnreadable adds the
// shape-honest "notification" caution the diagnostic snapshot uses. parked is
// read before the lock, the order rootAttentionRailParked documents.
func (s *Session) retirementNonBlockingAttention(reportUnreadable bool) []RetirementBlocker {
	if s == nil {
		return nil
	}
	parked := s.rootAttentionRailParked()
	if !s.attentionMu.TryLock() {
		if !reportUnreadable {
			return nil
		}
		return []RetirementBlocker{{Category: "notification", SessionID: s.id}}
	}
	blocked := s.retirementAttentionBlockedLocked(parked)
	s.attentionMu.Unlock()
	if !blocked {
		return nil
	}
	return []RetirementBlocker{{Category: "notification", SessionID: s.id}}
}

// retirementLocalBlockers reads this Session's lease-free in-memory obligations.
// Every lock it takes (s.mu, clientMutationsInitMu, the committed-generation
// stateMu, pendingJobNotifsMu, the goal store) is held only for an in-memory read
// and never across durable I/O, so a caller may invoke it while work is admitted.
func (s *Session) retirementLocalBlockers() []RetirementBlocker {
	return s.retirementLocalBlockersWithNaming(true)
}

// retirementLocalBlockersWithNaming is retirementLocalBlockers with the
// naming.pending contribution optionally omitted; see
// RetirementController.nonBlockingEvidenceRead for why the manual retire's
// pre-check omits it.
func (s *Session) retirementLocalBlockersWithNaming(includeNaming bool) []RetirementBlocker {
	blockers := s.retirementInputBlockers()
	s.mu.Lock()
	if len(s.envWork) != 0 || len(s.disposeRetirement) != 0 || len(s.pendingReLock) != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "environment", SessionID: s.id})
	}
	if s.questions.HasPendingAskOrAnswer() {
		blockers = append(blockers, RetirementBlocker{Category: "question", SessionID: s.id})
	}
	if includeNaming && s.naming.Status().Pending != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	s.mu.Unlock()
	s.jobNotifs.mu.Lock()
	retry := s.jobNotifs.inbox.RetryState()
	// The full check matches child notices against their durable generations.
	if (!s.cfg.ToolsOnlyChild && s.jobNotifs.inbox.Owed() != 0) || retry.Active() || s.jobNotifs.callbacks != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
	}
	s.jobNotifs.mu.Unlock()
	return blockers
}

// rematerializeDurablePendings can hold jm.mu across a store load, so a
// non-blocking read must try the lock. The journal directory is immutable;
// retirement can check it independently after the live observation returns.
func (jm *jobManager) retirementObservation(nonBlocking bool) retirement.JobObservation {
	if nonBlocking {
		if !jm.mu.TryLock() {
			return retirement.JobObservation{Dir: jm.dir, Busy: true}
		}
	} else {
		jm.mu.Lock()
	}
	defer jm.mu.Unlock()
	return retirement.JobObservation{
		Dir:          jm.dir,
		Running:      jm.runs.Len() != 0,
		WatchPending: jm.watchRetirementPendingLocked(),
	}
}

// watchRetirementPendingLocked reports whether this manager holds watch work
// retirement must refuse over. Caller holds jm.mu.
func (jm *jobManager) watchRetirementPendingLocked() bool {
	watchPending := jm.watches.Len() != 0
	for cfg := range jm.watches.Detached() {
		watchPending = watchPending || len(cfg.pending) != 0
	}
	// Claimed stable deliveries (receipts awaiting commit) and retained
	// settlement retries are process-only owner state; the session pending-work
	// inventory already treats them as outstanding, so evidence must too.
	return watchPending || jm.watchSends.HasReceipts() || jm.watchSends.HasPendingRetries()
}

// retirementLaneEvidence records one occupied worktree lane a prepared
// retirement must preserve: the exact path, its branch, and the session/delegate
// that owns its lock. It is identity evidence captured at preparation, not a
// handle to take or release.
type retirementLaneEvidence struct {
	sessionID  string
	delegateID string
	path       string
	branch     string
	owner      string
}

// RetirementPreparation is the one-use proof that a preparing claim's runtime
// tree is durably reconstructible. It carries the exact claim, root generation,
// leaf-first resident sessions, verified identities, occupied lanes and the
// tree evidence version. It is not a restored runtime: nothing is closed,
// cancelled, unlocked, hooked, swept or allocated while building it.
type RetirementPreparation struct {
	claim           *RetirementClaim
	root            *Session
	generation      uint64
	sessions        []*Session
	evidenceVersion uint64
	lanes           []retirementLaneEvidence
	// released is the one-use teardown guard. It is an atomic so concurrent
	// ReleaseForRetirement calls race through a compare-and-swap rather than an
	// unsynchronized read-modify-write.
	released atomic.Bool
}

// checkRetirementReady validates this job manager's primary jobs.jsonl through
// the store's own serialization boundary, rereading from the file rather than a
// cached fold. A manager without an open store has no durable obligation.
func (jm *jobManager) checkRetirementReady() error {
	if jm == nil {
		return nil
	}
	jm.mu.Lock()
	store := jm.store
	jm.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.CheckRetirementReady()
}

// Prepare validates that the exact preparing claim's whole runtime tree is
// durably reconstructible before any release is attempted. It never closes a
// session, cancels work, releases a lease, runs a hook, sweeps scratch or
// allocates a lane. On any failure the claim is left intact for Abort.
func (c *RetirementController) Prepare(ctx context.Context, claim *RetirementClaim) (*RetirementPreparation, error) {
	rawRoot, generation, ok := c.ClaimIdentity(claim)
	if !ok {
		return nil, ErrRetirementUnavailable
	}
	adapter, ok := rawRoot.(retirementRootAdapter)
	if !ok || adapter.s == nil {
		return nil, ErrRetirementUnavailable
	}
	root := adapter.s
	tree := root.delegateController

	var (
		blockers []RetirementBlocker
		sessions []*Session
		err      error
	)
	if tree != nil {
		blockers, sessions, err = tree.retirementEvidence()
	} else {
		blockers, err = root.retirementEvidence()
	}
	if err != nil {
		return nil, fmt.Errorf("retirement preparation: runtime evidence: %w", err)
	}
	if len(blockers) != 0 {
		return nil, fmt.Errorf("retirement preparation: %d obligation(s) remain", len(blockers))
	}
	// sessions is leaf-first and excludes the root; validate each resident child
	// before its owner, then the root last, so reconstruction prerequisites are
	// proven bottom-up. No Session lock is held across the I/O inside.
	for _, child := range sessions {
		if err := child.validateRetirementRestore(ctx); err != nil {
			return nil, err
		}
	}
	if err := root.validateRetirementRestore(ctx); err != nil {
		return nil, err
	}
	// Capture occupied-lane identity and lock ownership from the live lock for
	// every resident runtime, leaf-first then root. A lane that is unlocked or
	// owned by someone else blocks preparation.
	var lanes []retirementLaneEvidence
	for _, child := range sessions {
		childLanes, err := child.retirementLaneEvidence(ctx)
		if err != nil {
			return nil, err
		}
		lanes = append(lanes, childLanes...)
	}
	rootLanes, err := root.retirementLaneEvidence(ctx)
	if err != nil {
		return nil, err
	}
	lanes = append(lanes, rootLanes...)
	// Durable stores must be readable from their primary files. The delegate
	// store is validated through its strict Load; the job store rereads its
	// journal rather than trusting a cached fold.
	if tree != nil && tree.store != nil {
		if err := tree.store.CheckRetirementReady(); err != nil {
			return nil, fmt.Errorf("retirement preparation: delegate store: %w", err)
		}
	}
	if root.jobManager != nil {
		if err := root.jobManager.checkRetirementReady(); err != nil {
			return nil, fmt.Errorf("retirement preparation: job store: %w", err)
		}
	}
	// Recheck the controller claim and current root generation, then the exact
	// tree version/pointers, so a transition that landed during validation is
	// never laundered into a successful preparation.
	if curRoot, curGen, ok := c.ClaimIdentity(claim); !ok || curRoot != rawRoot || curGen != generation {
		return nil, ErrRetirementUnavailable
	}
	if tree != nil {
		var reblockers []RetirementBlocker
		reblockers, _, err = tree.retirementEvidence()
		if err != nil {
			return nil, fmt.Errorf("retirement preparation: tree recheck: %w", err)
		}
		if len(reblockers) != 0 {
			return nil, fmt.Errorf("retirement preparation: tree changed with %d obligation(s)", len(reblockers))
		}
	}
	var evidenceVersion uint64
	if tree != nil {
		tree.mu.Lock()
		evidenceVersion = tree.evidenceVersion
		tree.mu.Unlock()
	}
	return &RetirementPreparation{
		claim:           claim,
		root:            root,
		generation:      generation,
		sessions:        sessions,
		evidenceVersion: evidenceVersion,
		lanes:           lanes,
	}, nil
}

// retirementLaneEvidence captures the occupied worktree lane for one resident
// runtime: its exact path, branch, owning delegate and the lock owner's marker,
// verified against the live lock. It reads session fields under mu, then forks
// git with no Session lock held. A runtime occupying no lane returns nil.
func (s *Session) retirementLaneEvidence(ctx context.Context) ([]retirementLaneEvidence, error) {
	s.mu.Lock()
	path := s.worktree.CurrentPath()
	sessionID := s.id
	delegateID := s.owningDelegateID
	branch := s.envInfo.GitBranch
	s.mu.Unlock()
	if path == "" {
		return nil, nil
	}
	run := s.newWorktreeGitRunner(ctx, s.currentEnv())
	entries, err := worktree.ReadPorcelain(run)
	if err != nil {
		return nil, fmt.Errorf("retirement preparation: lane %q lock read: %w", path, err)
	}
	target := worktree.CanonicalOrClean(path)
	entry, _ := worktree.EntryAt(entries, target)
	if !entry.Locked {
		return nil, fmt.Errorf("retirement preparation: occupied lane %q is not locked", target)
	}
	state := entry.LockState(sessionID, delegateID)
	if state != worktree.OwnSession && state != worktree.OwnDelegate {
		return nil, fmt.Errorf("retirement preparation: occupied lane %q is locked by another owner", target)
	}
	if branch == "" {
		for _, entry := range entries {
			if worktree.CanonicalOrClean(entry.Path) == target && entry.Branch != "" {
				branch = strings.TrimPrefix(entry.Branch, "refs/heads/")
				break
			}
		}
	}
	owner := entry.LockReason
	if owner == "" {
		if state == worktree.OwnDelegate && delegateID != "" {
			owner = worktree.FormatDelegateMarker(delegateID, sessionID)
		} else {
			owner = worktree.FormatSessionMarker(sessionID)
		}
	}
	return []retirementLaneEvidence{{
		sessionID:  sessionID,
		delegateID: delegateID,
		path:       target,
		branch:     branch,
		owner:      owner,
	}}, nil
}

// validateRetirementRestore proves one session's durable artifacts are
// reconstructible from their primary files. It finishes pending metadata and
// mutation writes, fsyncs the live transcript without closing it or appending an
// end event, and rereads the original meta, transcript and mutation records with
// the production parsers. It never holds Session.mu over I/O and never repairs a
// corrupt primary record from a stale memory snapshot.
func (s *Session) validateRetirementRestore(ctx context.Context) error {
	if s == nil {
		return errors.New("retirement preparation: nil session")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stateDir == "" {
		return errors.New("retirement preparation: session has no state directory")
	}
	if err := s.saveMeta(); err != nil {
		return fmt.Errorf("retirement preparation: metadata persistence: %w", err)
	}
	if tw := s.attachedTranscript(); tw != nil {
		if err := tw.EstablishDurability(); err != nil {
			return fmt.Errorf("retirement preparation: transcript durability: %w", err)
		}
	}
	data, err := transcriptview.ReadTranscriptFull(ctx, s.TranscriptPath(), s.stateDir)
	if err != nil {
		return fmt.Errorf("retirement preparation: transcript reconstruction: %w", err)
	}
	if data.Header.SessionID != s.id {
		return fmt.Errorf("retirement preparation: transcript header session %q does not match %q", data.Header.SessionID, s.id)
	}
	meta, err := schema.LoadSessionMeta(s.stateDir, s.id)
	if err != nil {
		return fmt.Errorf("retirement preparation: metadata reconstruction: %w", err)
	}
	if meta.ID != s.id {
		return fmt.Errorf("retirement preparation: metadata session %q does not match %q", meta.ID, s.id)
	}
	// Finish and surface the task store's durable writes. Task mutations persist
	// synchronously, so rereading the primary file proves it is reconstructible
	// and surfaces a corrupt list as a preparation failure.
	if store := s.getOrCreateTaskStore(); store != nil {
		if err := store.Load(); err != nil {
			return fmt.Errorf("retirement preparation: task store reconstruction: %w", err)
		}
	}
	// Attention state is transcript-backed. The fold read is the strict
	// readiness check (it stats before and after); EstablishDurability above
	// already flushed any pending attention bytes.
	if _, err := attentionReader.Existing(s.TranscriptPath(), s.id); err != nil {
		return fmt.Errorf("retirement preparation: attention reconstruction: %w", err)
	}
	s.clientMutationsInitMu.Lock()
	mutations := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if err := mutations.CheckRetirementReady(); err != nil {
		return fmt.Errorf("retirement preparation: client mutation reconstruction: %w", err)
	}
	return nil
}

// runtimeReleasePolicy selects the teardown semantics of Session.releaseRuntime.
// It is the plan's explicit policy that keeps retirement out of the durable
// stop-all and lane-disposal paths.
type runtimeReleasePolicy uint8

const (
	// releaseTerminal is the ordinary Session.Close policy: stop durable
	// delegates, cancel jobs/watches, dispose isolation lanes, unlock this
	// session's own managed worktrees, run the SessionEnd hook and emit
	// session_closed. It preserves every existing close branch unchanged.
	releaseTerminal runtimeReleasePolicy = iota
	// releaseRetirement is the non-terminal policy: release only process-local
	// runtime resources, keeping every durable session, delegate and lane
	// record resumable. It never cancels jobs, drops watches,
	// disposes lanes, unlocks occupied worktrees, runs the SessionEnd hook or
	// emits session_closed.
	releaseRetirement
)

// retirementReleaseFault injects deterministic failures at the non-terminal
// release boundary, after Commit and before the corresponding side effect. It
// is nil in production. It is read on the release path, which can run on a
// goroutine outliving the test that set it, so the seam is synchronized: a
// plain read racing a test's plain write is a data race under the Go memory
// model, and this repository runs -race. Its "transcript_close" point is
// evaluated only under the retirement policy, so it can never affect a terminal
// close.
var (
	retirementReleaseFaultMu sync.Mutex
	retirementReleaseFault   func(point string) error
)

// setRetirementReleaseFault installs fn as the release-fault injector and
// returns a function that restores the previous seam. Tests pair it with
// t.Cleanup; production never calls it.
func setRetirementReleaseFault(fn func(point string) error) func() {
	retirementReleaseFaultMu.Lock()
	prev := retirementReleaseFault
	retirementReleaseFault = fn
	retirementReleaseFaultMu.Unlock()
	return func() {
		retirementReleaseFaultMu.Lock()
		retirementReleaseFault = prev
		retirementReleaseFaultMu.Unlock()
	}
}

func retirementReleaseFailure(point string) error {
	retirementReleaseFaultMu.Lock()
	fault := retirementReleaseFault
	retirementReleaseFaultMu.Unlock()
	if fault == nil {
		return nil
	}
	return fault(point)
}

// errRetirementTeardownSpent means the session's single release pass (a terminal
// Close or an earlier non-terminal release) already consumed closeOnce, so this
// call cannot perform the non-terminal release it was asked for.
var errRetirementTeardownSpent = errors.New("retirement release: the session teardown pass was already spent")

// retirementTeardownSpent reports whether the session is already closing/closed,
// i.e. the one teardown pass is spent or in flight. It is side-effect-free.
func (s *Session) retirementTeardownSpent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closingOrClosedLocked()
}

// ReleaseForRetirement is the free-function form of the non-terminal release
// named by the cross-task interface contract.
func ReleaseForRetirement(ctx context.Context, prepared *RetirementPreparation) error {
	if prepared == nil || prepared.root == nil {
		return errors.New("retirement release: no committed preparation")
	}
	return prepared.root.ReleaseForRetirement(ctx, prepared)
}

// ReleaseForRetirement releases the root and every exact resident child runtime
// of a committed preparation without terminating the durable sessions. It
// requires the exact committed preparation and errors before any side effect
// otherwise. A failure leaves the controller in the retiring phase with a
// bounded diagnostic; it never reopens admission or runs a fallback terminal
// Close.
func (s *Session) ReleaseForRetirement(ctx context.Context, prepared *RetirementPreparation) error {
	c, err := s.validateRetirementRelease(prepared)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		c.SetReleaseFailure()
		return err
	}
	// Re-check with no lock held: a Close racing validation must not let a
	// refused release consume the preparation or touch any child.
	if s.retirementTeardownSpent() {
		c.SetReleaseFailure()
		return errRetirementTeardownSpent
	}
	// The preparation is one-use: claim it with an atomic compare-and-swap so a
	// concurrent release cannot also pass the check and enter teardown before
	// closeOnce stops its later effects. Exactly one caller wins.
	if !prepared.released.CompareAndSwap(false, true) {
		return errors.New("retirement release: preparation already released")
	}

	if err := retirementReleaseFailure("before_release"); err != nil {
		c.SetReleaseFailure()
		return err
	}
	if s.retirementTeardownSpent() {
		c.SetReleaseFailure()
		return errRetirementTeardownSpent
	}

	if err := s.releaseRetirementTeardown(ctx, prepared); err != nil {
		c.SetReleaseFailure()
		return err
	}
	// Only exact process pointers change. No durable stop, disposal or outcome
	// rewrite happens here.
	if tree := s.delegateController; tree != nil {
		exact := make(map[string]*Session, len(prepared.sessions))
		for _, child := range prepared.sessions {
			if child != nil && child.owningDelegateID != "" {
				exact[child.owningDelegateID] = child
			}
		}
		if err := tree.releaseRetiredRuntimes(exact); err != nil {
			c.SetReleaseFailure()
			return err
		}
	}
	return nil
}

// releaseRetirementTeardown claims the session's single teardown pass and, under
// that claim, releases every prepared resident child runtime leaf-first and then
// the root's non-terminal runtime. Claiming the pass before any child is
// released closes the window in which a concurrent terminal Close could consume
// the one teardown pass after children had already been mutated — leaving
// retirement to fail over partially-torn-down child state. A terminal Close that
// arrives while this pass runs blocks on closeOnce until the pass completes, then
// observes it spent and does nothing.
func (s *Session) releaseRetirementTeardown(ctx context.Context, prepared *RetirementPreparation) error {
	var releaseErr error
	ran := false
	s.closeOnce.Do(func() {
		ran = true
		// The observation/fault seam at the reservation boundary; the concurrent
		// release test relies on the point running exactly once.
		_ = retirementReleaseFailure("teardown_claimed")
		// Release the exact resident children leaf-first (prepared.sessions is
		// ordered leaf-first and excludes the root), keeping their durable
		// identity, descriptors, outcomes and lanes intact.
		var childErr error
		for _, child := range prepared.sessions {
			if child == nil || child == s {
				continue
			}
			if err := retirementReleaseFailure("child_release"); err != nil {
				childErr = errors.Join(childErr, err)
				break
			}
			childErr = errors.Join(childErr, child.releaseChildRuntimeForRetirement(ctx))
		}
		if childErr != nil {
			releaseErr = childErr
			return
		}
		releaseErr = s.releaseRuntimeOnce(ctx, closeOptions{}, releaseRetirement)
	})
	if !ran {
		return errRetirementTeardownSpent
	}
	return releaseErr
}

// validateRetirementRelease proves the preparation belongs to this session, is
// exactly the controller's committed claim, and has not already been released.
// It performs no side effect.
func (s *Session) validateRetirementRelease(prepared *RetirementPreparation) (*retirement.Controller, error) {
	if prepared == nil || prepared.claim == nil || prepared.root == nil {
		return nil, errors.New("retirement release: no committed preparation")
	}
	if prepared.root != s {
		return nil, errors.New("retirement release: preparation belongs to another session")
	}
	if prepared.released.Load() {
		return nil, errors.New("retirement release: preparation already released")
	}
	// A terminal Close or an earlier release has already consumed the single
	// teardown pass. Error here — before any side effect — rather than reporting
	// a vacuous success over a stopped tree.
	if s.retirementTeardownSpent() {
		return nil, errRetirementTeardownSpent
	}
	c := s.retirementController.Load()
	if c == nil {
		return nil, errors.New("retirement release: preparation has no controller")
	}
	if !c.IsCommittedClaim(prepared.claim) {
		return nil, ErrRetirementUnavailable
	}
	return c, nil
}

// releaseChildRuntimeForRetirement performs a non-terminal release of one
// resident child runtime: its scratch is ended, its durable records kept.
func (s *Session) releaseChildRuntimeForRetirement(ctx context.Context) error {
	return teardownChildSessionWithPolicy(ctx, s, releaseRetirement)
}

// endRetirementScratch ends the scratch this session's parked and abandoned
// environments own (EndSessionScratch: a named scratch is kept with its lease
// released, a disposable one removed). The current environment's scratch is
// ended at the end of close (endOwnedCurrentScratch), after MCP servers shut down.
func (s *Session) endRetirementScratch() {
	// The parked environment is the parent's own for a child that started on it
	// and then entered a worktree; ownedParkedWorktreeEnvironment names the
	// parked object this session owns and returns nil for that shared one.
	if parked, ok := s.ownedParkedWorktreeEnvironment().(*execenv.LocalExecutionEnvironment); ok {
		_ = parked.EndSessionScratch()
	}
	s.disposeAbandonedEnvironmentScratch()
}
