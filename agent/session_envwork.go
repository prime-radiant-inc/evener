package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/workspace"
)

// envWorkID handles one admission in envWork, so its label can be dropped
// again when the work returns.
type envWorkID uint64

type envWorkRecord struct {
	label   string
	release func()
}

// registerEnvWorkLocked records an admission described by label and returns its
// handle. The caller holds s.mu and has already established that the session is
// not closing — that pairing is the whole point (see beginEnvWork).
func (s *Session) registerEnvWorkLocked(label string, release func()) envWorkID {
	s.envWorkSeq++
	id := envWorkID(s.envWorkSeq)
	if s.envWork == nil {
		s.envWork = make(map[envWorkID]envWorkRecord)
	}
	if len(s.envWork) == 0 {
		s.envWorkDrained = make(chan struct{})
	}
	s.envWork[id] = envWorkRecord{label: label, release: release}
	return id
}

// beginEnvWork admits work that runs commands on the session's execution
// environment and must therefore finish before Close reaps that environment's
// process table: a whole manage_worktree call at its dispatch, the cut of a
// delegate's isolation lane and the rollback that undoes it, and the rollback a
// refused or failed operation owes after its swap has already released the
// swap's own admission. It is the beginDispose idiom again — the closing check
// AND the admission happen under one s.mu hold, so a successful admission
// happens-before Close()'s join. A true return MUST be paired with a (deferred)
// endEnvWork().
//
// label says what the work is, in the terms a human reading a shutdown warning
// would want: it is what the close names if its bounded join gives up on this
// admission.
//
// swapEnvAndRefresh calls registerEnvWorkLocked directly rather than this,
// because it needs the environment it is adopting from out of the same lock
// hold that reads `closing`; it is the same admission Close() joins.
//
// A false return means the close was already under way when this work began.
// There is nothing left to fence it against — the environment it would run on
// is already being torn down, and the close may already be past its join — and
// the two kinds of caller answer that differently, on purpose:
//
//   - The manage_worktree DISPATCH refuses the call, and a delegate's
//     isolation step refuses the spawn (errWorktreeOpWhileClosing). The work
//     has not started, and running it unfenced would lock lanes and write
//     sidecars against an environment being reaped and stores being closed. A
//     closing session was never going to complete it anyway.
//   - A ROLLBACK proceeds best-effort, exactly as it did before the fence
//     existed. Its admission failing is the expected case — the close is what
//     made the rollback necessary — and it is an undo the session already owes,
//     so skipping it would leave the residue the rollback exists to prevent.
//     Better unfenced cleanup than none.
func (s *Session) beginEnvWork(label string) (envWorkID, bool) {
	release, err := s.beginRetirementMutation("environment")
	if err != nil {
		return 0, false
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		release()
		return 0, false
	}
	id := s.registerEnvWorkLocked(label, release)
	s.mu.Unlock()
	return id, true
}

// relabelEnvWork renames a live admission. An operation's admission is taken
// before the work it will eventually have to undo, so the label that is honest
// during the operation is not the one that is honest once its rollback starts;
// the rollback renames itself as it begins. A handle no longer live (the work
// returned) renames nothing.
func (s *Session) relabelEnvWork(id envWorkID, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if work, live := s.envWork[id]; live {
		work.label = label
		s.envWork[id] = work
	}
}

// endEnvWork releases an admission obtained from beginEnvWork(). Ending a
// handle that already ended releases nothing, so it cannot end the join early
// while another admission is still live.
func (s *Session) endEnvWork(id envWorkID) {
	s.mu.Lock()
	work, live := s.envWork[id]
	if live {
		delete(s.envWork, id)
		if len(s.envWork) == 0 {
			close(s.envWorkDrained)
			s.envWorkDrained = nil
		}
	}
	s.mu.Unlock()
	if work.release != nil {
		work.release()
	}
}

// outstandingEnvWork lists the labels of every admission still in flight,
// ordered so a warning reads the same way twice.
func (s *Session) outstandingEnvWork() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	labels := make([]string, 0, len(s.envWork))
	for _, work := range s.envWork {
		labels = append(labels, work.label)
	}
	slices.Sort(labels)
	return labels
}

// joinEnvWorkWithinCloseBudget waits for every admitted environment work item
// before the close touches anything that work is still using — the delegate
// tree, this session's lanes and locks, the stores recording them, and finally
// the environment's process table — and says what it walked past when the
// shared close budget expires first.
//
// The four kinds of admission reach this join by different routes:
//
//   - A whole OPERATION, admitted at the manage_worktree dispatch, runs its git
//     on the request context of the tool call. A close cancels the turn context
//     that call descends from, so it stops of its own accord — but only the
//     operations that reach a cancellation point do, and an operation that has
//     already committed to a git command finishes it.
//   - A delegate's LANE CREATE, admitted in prepareIsolation, runs its git on
//     the request context of the spawn, which descends from that same turn
//     context: it stops exactly the way an operation does, and likewise
//     finishes a git command it has already committed to.
//   - A SWAP's refresh runs under the session's own context, which this close
//     cancelled in its step 2, well before reaching here. It stops on its own.
//   - A ROLLBACK (worktree.Runtime.CleanupRun) is DETACHED on purpose: it runs on
//     context.Background() with a close-cascade budget of its own, because the
//     close that refused the swap — or the spawn whose lane it is taking back —
//     has already cancelled the request context the op's runner was bound to,
//     and a rollback through that would fail silently. Cancelling the close
//     cannot shorten it.
//
// So this bound is not a restatement of the rollback's bound: the close budget
// is one close-cascade budget minted when the close began and partly spent by
// the time it gets here, while a rollback's is a full close-cascade budget
// starting later. The join can therefore always expire first. That is accepted
// rather than fixed by waiting longer, for two reasons. The cascade budget
// (spec §P0) exists so a whole close is bounded, and this join is a participant
// in it, not an exception: giving rollback admissions their own full budget
// would let one refused create roughly double a shutdown, which is the
// unbounded-fence failure in slower motion. And when time is left the gap
// rarely bites — a rollback of a just-created, still-empty lane is three git
// commands and a sidecar unlink, and only approaches its ceiling when git is
// already wedged, which is exactly the case the bound exists for.
//
// Sometimes there is no time left at all, and then a perfectly healthy rollback
// is walked past: a close whose delegate-tree stop was hopeless calls
// cancelBudget() outright, so the join below is zero-length by the time it
// runs. That is the deliberate order of a shutdown that has already given up on
// one subtree — but it is why the warning matters, and why it must name a real
// admission rather than fire on every such close.
//
// If the two budgets ever do need reconciling, the move is to shorten the
// ROLLBACK's (it cleans up an empty lane; it is not a disposal pass) rather
// than lengthen the close — a budget change, and its own decision, not
// something to smuggle in here.
//
// Walking past is the lesser failure either way. But the cleanup below is about
// to reap the process table under whatever is still running, which must not
// happen silently, so the warning names it.
func (s *Session) joinEnvWorkWithinCloseBudget(ctx context.Context) {
	s.mu.Lock()
	drained := s.envWorkDrained
	s.mu.Unlock()
	if drained == nil {
		return
	}
	// testOnly seam: see testConfig.closeAwaitingEnvWork. Nil in production.
	// Only an endEnvWork of the last live admission closes drained, and the
	// budget is not yet spent, so the select below blocks.
	if observe := s.cfg.testOnly.closeAwaitingEnvWork; observe != nil && ctx.Err() == nil {
		observe()
	}
	select {
	case <-drained:
		return
	case <-ctx.Done():
	}
	// The budget is spent. Warn only about work that is actually still there:
	// a close reaches this join with an already-expired budget whenever the
	// delegate-tree stop cancelled the cascade outright, and one that also
	// admitted nothing has nothing the cleanup below can run under. An empty
	// list is likewise what a drain that won the race by a hair leaves — both
	// are silence, not a warning naming nobody.
	outstanding := s.outstandingEnvWork()
	if len(outstanding) == 0 {
		return
	}
	s.emit(events.WarningData{Message: fmt.Sprintf(
		"close budget expired with environment work still in flight (%s); the environment is cleaned under it",
		strings.Join(outstanding, "; "))})
}

// errSwapWhileClosing is what an environment swap returns when the session
// began closing under it; the worktree op surfaces it to the caller.
var errSwapWhileClosing = errors.New("manage_worktree: the session is closing; environment swap refused")

// swapEnvAndRefresh atomically installs next as the session's execution
// environment and refreshes everything derived from it (envInfo, the git
// snapshot, and the tool/prompt caches). See spec §7 "envInfo +
// system-prompt refresh" for the full rationale; the two steps below are
// normative, not incidental structure.
//
// Callers must always construct next via WithWorkingDirectory on the current
// env (never execenv.NewLocalExecutionEnvironment), so PID tracking and the
// afero filesystem backing survive the swap — see local.go's
// WithWorkingDirectory doc comment. That invariant is the caller's
// responsibility (enterWorktree/exitWorktree/switch/remove); this helper
// installs whatever it is given, and moves the session's scratch onto it.
//
// The scratch follows the session across every swap: the environment the
// session currently holds is the one its close releases, and a clone owns
// nothing of its original, so without the move an enter parks the lease on
// an environment a later exit discards, and it is held for the rest of the
// daemon's uptime. (resumeWorktreeReentry makes the same move for the swap it
// performs before this helper can run.)
//
// The swap is fenced against close. Close cleans the environment the session
// holds when it runs, and between the move below and the install the session
// still holds the OLD environment, which owns nothing any more: a close in that
// window would leave next's lease with no teardown owner. So the swap refuses
// to start once the session is closing, and re-checks under s.mu before
// installing; a close that began meanwhile undoes step 0 and returns
// errSwapWhileClosing for the op to surface. What the undo is follows what step
// 0 did: a swap that moved the scratch retains it on next (lease released,
// directory kept, the handoff a close makes); an exempt ENTER drops what the
// refresh minted on next, a clone nothing will reach again; an exempt EXIT
// leaves next alone, because next is the live parent's own environment. Both
// `closing` and the install are written under s.mu, so one of the two always
// sees the other.
//
// A swap that passes that first check is ADMITTED: it registers in envWork
// under the same s.mu hold that read `closing` (the beginDispose idiom), so the
// admission happens-before Close()'s join, and Close waits for it before cleaning the
// environment. Without that wait a close walks past the refusal it just caused
// and reaps the process table while step 1's git is still forking on it, on
// contexts the close never reaches. The refusal alone is not enough: it lands at
// step 2, AFTER those commands have run.
//
// record, when non-nil, runs under the same s.mu hold that installs next, so
// the session's worktree occupancy — above all the environment an enter parks
// (worktreeRestoreEnv), whose scratch close retains — is published atomically
// with the swap. A close then observes either the pre-swap state entirely or
// the post-swap state with its parked environment set, never an installed
// next with nothing parked: in that gap a child sharing the old environment
// could mint a scratch there that nothing would ever release. record runs
// with s.mu held: it may only assign session fields, and must neither block
// nor take s.mu itself.
func (s *Session) swapEnvAndRefresh(next *execenv.LocalExecutionEnvironment, record func()) error {
	release, err := s.beginRetirementMutation("environment")
	if err != nil {
		return err
	}
	// Step 0 — move the session's scratch onto next BEFORE any command runs on
	// it: the git snapshot below spawns through next, and a
	// command is what mints a scratch on an environment that owns none. Adopting
	// after them would find next already owning a fresh one, keep it, and retain
	// the session's original — a silently changed $EVENER_SCRATCH_DIR and an
	// extra retained directory per enter.
	//
	// A session running on its parent's own environment object (parentSharedEnv)
	// is exempt from the move in both directions: it neither takes the scratch
	// the parent is working in (current == shared, an enter) nor hands its own
	// clone's scratch off to the parent (next == shared, an exit). The clone
	// provisions its own scratch on its first command instead, and the child's
	// own teardown is what settles it — moving it here would either steal the
	// live parent's scratch out from under it or leave the parent holding a
	// lease that belongs to a session already gone.
	//
	// Inside a kernel box the exemption costs the clone nothing: the box's
	// session tmp is the scratch the wrapper carries across a re-root
	// (sandbox.Wrapper.ReRoot), so the clone reports and works in the same one
	// with no move at all, and its lease belongs to the parent's environment —
	// the one the live parent closes. Moving it would hand that lease to a
	// session whose teardown then releases it under a parent still working in
	// the directory.
	s.mu.Lock()
	closing := s.closing
	current, _ := s.env.(*execenv.LocalExecutionEnvironment)
	shared := s.parentSharedEnv
	var admission envWorkID
	if !closing {
		admission = s.registerEnvWorkLocked("environment swap to "+next.WorkingDirectory(), release)
	}
	s.mu.Unlock()
	if closing {
		release()
		return errSwapWhileClosing
	}
	defer s.endEnvWork(admission)
	if err := next.ContinueAppsDir(current); err != nil {
		return err
	}
	moved := current != nil && !sameEnvironment(shared, current) && !sameEnvironment(shared, next)
	if moved {
		next.AdoptSessionScratch(current)
	}
	// Step 0b — the context step 1's git runs under. Every command below forks
	// on the process table the session's close reaps, so none of them may
	// outlive that close: the refresh context is the session's own, which the
	// close cancels before it waits here and cleans the environment.
	refreshCtx, cancelRefresh := context.WithCancel(s.sessionContext())
	defer cancelRefresh()
	if hook := s.cfg.testOnly.swapEnvAfterAdopt; hook != nil {
		hook(refreshCtx)
	}

	// Step 1 — OUTSIDE s.mu: compute the new EnvInfo and its git snapshot. The
	// git snapshot forks several `git` subprocesses and `git status` can take
	// seconds on a big repo; s.mu must never be held across a subprocess (it
	// would stall every event emit, Meta() autosave, and hub poll while
	// forking). Step 2's refreshSystemPromptCache runs under s.mu, so the
	// prompt render must never start a subprocess either: it reads session
	// state and files only.
	newWD := next.WorkingDirectory()
	ei := s.snapshotEnvironmentInfo(next)
	if !s.cfg.testOnly.skipGitSnapshot {
		inRepo, branch, mod, untracked, commits, statusKnown, probeFailed := workspace.SnapshotGit(refreshCtx, next, newWD, gitExecTimeout)
		ei.GitSnapshotFailed = probeFailed
		if inRepo {
			ei.IsGitRepo = true
			ei.GitBranch = branch
			ei.GitModifiedFiles = mod
			ei.GitUntrackedFiles = untracked
			ei.GitStatusUnknown = !statusKnown
			ei.GitRecentCommitTitles = commits
			ei.GitOriginURL = workspace.GitOriginURL(refreshCtx, next, newWD, gitExecTimeout)
		}
	}
	// Step 2 — under s.mu: atomically install env+envInfo (so the two are
	// never observed in a torn intermediate state) and rebuild the caches that
	// derive from them. The prompt render here reads session state and files
	// only and starts no subprocess.
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		// Roll back exactly what step 0 moved: the session's own scratch goes back
		// to the environment the session still holds, so the close removes it
		// last, after the SessionEnd hooks and MCP servers that still use it.
		// What next minted for itself is disposed with next below.
		//
		// A swap exempt from the move has no adopted lease to release, and what
		// it must do instead depends on what next is. On a shared child's exit
		// next is the live parent's own environment, whose scratch the parent is
		// still working in: hands off entirely. On that child's enter next is a
		// clone this session built and is now abandoning, and step 1's git
		// snapshot mints a scratch on an environment that owns none — so the
		// clone leaves with a directory and a lease nothing else will ever
		// reference. It goes with the clone, the decision every other discarded
		// clone's scratch takes (the re-entry probes, the worktree control env,
		// a spawn that failed before adoption).
		if moved {
			current.AdoptSessionScratch(next)
		}
		if moved || (shared != nil && !sameEnvironment(shared, next)) {
			_ = next.EndSessionScratch()
		}
		return errSwapWhileClosing
	}
	ei.KnowledgeCutoff = s.envInfo.KnowledgeCutoff // profile-derived, not env-derived; swap must not clobber it
	prior, _ := s.env.(*execenv.LocalExecutionEnvironment)
	s.env = next
	s.envInfo = ei
	// The roster decision about the CLI-only MCP classification was made for the
	// workspace being left, so it must not survive this swap: it goes back to
	// "names eligible" and the next request probes the installed workspace. The
	// classification itself was NOT derived from that workspace — it is what the
	// CLI layers supply, and the evidence records the layers it came from — so
	// keeping it lets the exclusion recover when this session returns to the
	// workspace it describes (see resetRosterExclusionForWorkspaceChange).
	s.resetRosterExclusionForWorkspaceChange()
	if record != nil {
		record()
	}
	// After record, because record is what decides whether prior is the
	// environment this swap PARKS. Anything neither parked nor installed is
	// reachable from nothing the session holds, and a child that shares it can
	// still mint a scratch on it, so the close has to keep a reference.
	s.recordAbandonedEnvironmentLocked(prior, next)
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(next)
	installedWorkingDir := s.envInfo.WorkingDir
	s.mu.Unlock()
	s.emit(events.EnvironmentChangedData{WorkingDir: installedWorkingDir})
	s.reportPromptRenderFailure(promptWarning)
	return nil
}
