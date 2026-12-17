package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// resumeWorktreeReentry re-enters the persisted active worktree BEFORE
// initSessionState runs (native worktree tools spec §7 "Persistence and
// resume"): the session must be rooted in its worktree before the
// environment snapshot, system prompt, and tool registry are built, so
// init's own envInfoFromEnv snapshot sees the right directory with no
// special refresh needed (spec §7: "Init's normal envInfoFromEnv snapshot
// then sees the right directory; no special refresh needed"). Called from
// RestoreSessionFromMetaWithConfig right after the Session struct literal is
// built, before initSessionState.
//
// When explicitDir is true the caller chose the restore directory (--dir), so
// that choice wins over re-entry: the environment and its tool registry stay
// at the chosen directory. The persisted lane record and its occupancy lock
// still survive on the session record, so a later bare resume can re-enter the
// kept lane and cleanup/sweeps do not treat it as unlocked residue.
//
// It mutates s.env, s.worktreeCurrentPath, s.worktreeCurrentManaged,
// s.worktreeRestoreEnv, and (when explicitDir is true) the retained lane
// record directly rather than through s.mu or
// enterWorktree/swapEnvAndRefresh: nothing else can observe s yet at this
// point in construction (mirrors the struct literal's own unlocked `env:
// env` assignment a few lines above the call site), and swapEnvAndRefresh's
// cache rebuild (tool defs, rendered system prompt) depends on state
// initSessionState has not built yet.
func (s *Session) resumeWorktreeReentry(meta schema.SessionMeta, explicitDir bool) error {
	path := strings.TrimSpace(meta.WorktreePath)
	if path == "" {
		return nil
	}
	// A child session may have created its own native worktree lane with
	// manage_worktree, so a persisted child worktree path is legitimate. The
	// normal project, existence and registration checks below decide whether
	// this session may enter it; for a managed lane the lock check applies too,
	// and a parent-owned delegate marker classifies Foreign and sends the child
	// back to its restore root with a notice. An unmanaged path entered with
	// the switch tool carries no evener lock, so it re-enters like a root
	// session's path-entered lane. The delegate restore path hands a child with
	// a persisted lane an owned environment, so this re-root cannot take the
	// parent's scratch.
	local, ok := s.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil // worktree re-entry is a local-execution-environment-only feature
	}
	restoreRoot := strings.TrimSpace(meta.WorktreeRestoreRoot)
	target := filepath.Clean(path)

	// Every environment the session leaves this function on is a clone of local,
	// and a clone owns nothing of its original: the scratch local already
	// provisioned (a launcher's own command may have minted it before the
	// restore) has to follow the session onto whichever clone it lands on, or
	// the session's own close reaches only the clone and local's lease is held
	// for the rest of the daemon's uptime. This is the one swap that cannot go
	// through swapEnvAndRefresh (see the doc comment above), which makes the
	// same move for every later enter and exit. worktreeRestoreEnv is not the
	// session's environment, so it adopts nothing until an exit swaps onto it.
	reroot := func(dir string) (*execenv.LocalExecutionEnvironment, error) {
		next := local.WithWorkingDirectory(dir)
		// Fail closed on the re-root exactly as a worktree switch does
		// (enterWorktree): WithWorkingDirectory hands back the child with BOTH
		// Sandbox and Wrapper nil plus a sticky refusal when the host cannot
		// re-anchor the policy to dir, so returning that child for publication
		// would run the restored session with unconfined file and command tools.
		// A refused re-root returns no environment, which leaves the session on
		// its prior, still-confined env.
		if err := next.SandboxReRootError(); err != nil {
			return nil, fmt.Errorf("sandbox re-root refused for %s: %w", dir, err)
		}
		if err := next.ContinueAppsDir(local); err != nil {
			return nil, err
		}
		next.AdoptSessionScratch(local)
		return next, nil
	}

	// notice lands the env at the persisted restore root (when one was
	// recorded) and surfaces a model-facing warning explaining why re-entry
	// did not happen (spec §7: worktree-gone and foreign-lock both "start at
	// the restore root... with a notice").
	notice := func(reason string) {
		if !explicitDir && restoreRoot != "" {
			// A restore root that is gone cannot host the session: re-rooting there
			// would leave every shell command with a working directory that does
			// not exist. Keep the caller's launch environment, which the resume
			// deliberately built, and say where the session stayed.
			if info, err := os.Stat(restoreRoot); err != nil || !info.IsDir() {
				reason += fmt.Sprintf("; staying in %s because the recorded restore root %s is gone",
					local.WorkingDirectory(), restoreRoot)
			} else {
				next, err := reroot(restoreRoot)
				// A refused re-root hands back no environment: the session stays on
				// its prior, confined env rather than landing at the restore root
				// unconfined, and the notice must not claim it landed there.
				if next != nil {
					s.env = next
					reason += "; resuming at " + restoreRoot
				}
				if err != nil {
					s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: err.Error()})
				}
			}
		}
		// Buffered, not emitted directly: this runs before initSessionState
		// (both via NewSession and RestoreSessionFromMetaWithConfig), strictly
		// before emitSessionStartEnvelope — see that function's doc comment
		// (kata 57j8, following et0x's ruling).
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: reason})
	}

	// The path must still exist and still be a real (linked) worktree.
	if !worktreeGitEntryExists(filepath.Join(target, ".git")) {
		notice(fmt.Sprintf("previous working directory %s no longer exists", target))
		return nil
	}

	// Resolve the canonical Project FROM the target (not from the launch env's
	// cwd, which may be unrelated to it). Reroot via WithWorkingDirectory first:
	// ExecCommand confines a workingDir override to the env's own RootDir, and
	// local is rooted at the launch cwd, not at target.
	rootedAtTarget := local.WithWorkingDirectory(target)
	// The probe clones here and below run git through their own environments, and
	// running a command is what mints a scratch dir and takes its lease. Nothing
	// keeps a reference to either past this function, so nothing else would ever
	// release what they minted — on a successful re-entry as much as a refused one.
	defer func() { _ = rootedAtTarget.DisposeSessionScratch() }()
	project, err := identifier.ResolveProjectWith(target, execenv.NewProjectResolver(rootedAtTarget))
	if err != nil {
		notice(fmt.Sprintf("previous working directory %s is no longer part of a git repository (%v)", target, err))
		return nil
	}
	if meta.WorktreeManaged {
		worktreeRoot, rootErr := s.worktreeRootForProject(s.currentStateDir(), project)
		if rootErr != nil {
			notice(fmt.Sprintf("previous managed worktree %s could not be resolved (%v)", target, rootErr))
			return nil
		}
		canonicalTarget := canonicalOrClean(target)
		canonicalProjectDir := canonicalOrClean(filepath.Join(worktreeRoot, project.ID))
		if !isUnderManagedDir(canonicalTarget, canonicalProjectDir) {
			notice(fmt.Sprintf("previous managed worktree %s is outside project lane %s", target, canonicalProjectDir))
			return nil
		}
		// Use the canonical target for registry, lock, and re-entry operations;
		// persisted paths may be symlink aliases of the registered worktree.
		target = canonicalTarget
	}
	mainRoot := project.CanonicalPath
	controlEnv := local.WithWorkingDirectory(mainRoot)
	defer func() { _ = controlEnv.DisposeSessionScratch() }()
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)

	// The path must still be a worktree git's own registry knows about (spec
	// §7: "validated as in switch by path").
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		notice(fmt.Sprintf("previous working directory %s could not be verified as a worktree (%v)", target, err))
		return nil
	}
	registered := false
	for _, e := range worktree.ParsePorcelain(out) {
		if canonicalOrClean(e.Path) == target {
			registered = true
			break
		}
	}
	if !registered {
		notice(fmt.Sprintf("previous working directory %s is no longer a registered worktree", target))
		return nil
	}

	// Managed only: apply the idempotent EvResumeReenter lock rule (spec §5
	// table row "resume re-entry"; §7): unlocked -> lock; own marker -> adopt
	// (crash-resume, a literal re-lock is fatal on git); foreign -> do NOT
	// re-enter, land at the restore root with a notice. A path-entered
	// non-managed worktree carries no evener lock at all (spec §4 by-path step
	// 3), so it re-enters unconditionally.
	if meta.WorktreeManaged {
		// The registry check above already read the listing, and the runner
		// memoizes it, so this derives the lock state from the entries in hand
		// rather than issuing a second identical read.
		locked, reason := lockStateFromPorcelain(worktree.ParsePorcelain(out), target)
		st := worktree.Unlocked
		if locked {
			st = worktree.ClassifyReason(reason, s.id, "")
		}
		switch worktree.Decide(worktree.EvResumeReenter, st) {
		case worktree.ActLock:
			marker := worktree.FormatSessionMarker(s.id)
			if _, err := run("worktree", "lock", "--reason", marker, target); err != nil {
				notice(fmt.Sprintf("failed to re-lock previous worktree %s (%v)", target, err))
				return nil
			}
		case worktree.ActAdopt:
			// Crash-resume case: the stale lock already carries this
			// session's own marker; adopt it rather than re-lock (a literal
			// re-lock is fatal on git).
		default: // ActRefuseToRestoreRoot: foreign (or delegate-owned) lock.
			occupant := reason
			if occupant == "" {
				occupant = "an unknown owner"
			}
			notice(fmt.Sprintf("previous worktree %s is now locked by %s", target, occupant))
			if explicitDir {
				s.worktreeRetainedPath = target
				s.worktreeRetainedManaged = meta.WorktreeManaged
				s.worktreeRetainedRestoreRoot = restoreRoot
			}
			return nil
		}
	}

	// An explicit --dir chose this resume's working directory. Keep the lane
	// record (and the lock taken above) for later resumes, but do not exchange
	// the caller's environment for the worktree.
	if explicitDir {
		s.worktreeRetainedPath = target
		s.worktreeRetainedManaged = meta.WorktreeManaged
		s.worktreeRetainedRestoreRoot = restoreRoot
		return nil
	}

	// Re-enter: root the env in the worktree directly. No swapEnvAndRefresh
	// here — see the doc comment above.
	reentered, err := reroot(target)
	if err != nil {
		return err
	}
	s.env = reentered
	s.worktreeCurrentPath = target
	s.worktreeCurrentManaged = meta.WorktreeManaged
	if restoreRoot != "" {
		// This parked environment is the third WithWorkingDirectory child built
		// here, and exitWorktree swaps the session straight onto it without a
		// refusal check of its own. Publishing one whose re-root the host refused
		// would therefore leave the session unconfined the moment it left the
		// worktree, so the refusal omits it: exit and remove both require a
		// restore env and refuse safely without one.
		parked := local.WithWorkingDirectory(restoreRoot)
		if err := parked.SandboxReRootError(); err != nil {
			s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: fmt.Sprintf(
				"could not prepare a confined restore environment at %s (%v); leaving the worktree stays unavailable rather than running unconfined",
				restoreRoot, err)})
		} else {
			s.worktreeRestoreEnv = parked
		}
	}
	return nil
}

func worktreeGitEntryExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// applyInitInsideWorktreeLock implements the native worktree tools spec §5
// lock-state-machine table row "session init, launch cwd inside a managed
// worktree": when a session's env is already rooted inside a managed
// worktree and occupancy is not already tracked (resumeWorktreeReentry, if
// it ran, would have set it), apply the idempotent EvInitInside lock rule so
// the session is not silently prune-collectible mid-session (spec §5
// occupancy locks, rev-7 review finding: "a session merely launched inside a
// kept lane held no lock and was prune-collectible mid-session"). A foreign
// lock warns loudly and continues co-occupying rather than refusing — a
// session cannot be un-launched (spec §5: "if the lane is foreign-locked the
// session continues but warns loudly that it is co-occupying").
//
// Scoped to root sessions (isSubagentSession false: no live spawn parent and
// no persisted subagent flag, since a bare `serve --resume <child-id>` restores
// with an empty spawn carrier) only: a delegate or an ordinary subagent spawned
// with a cwd inside a managed worktree does not take an independent lock here.
// Delegate lane locks are
// owned by the parent's own §9 create/revive/dispose lifecycle, not by the
// child session's init (spec §5: "The evener:dlg: lock on a delegate lane is
// owned by the parent's disposal lifecycle, not the child"); an ordinary
// (non-isolated) subagent sharing its parent's worktree must not compete for
// the parent's own lock or emit a spurious co-occupying warning on every
// spawn.
//
// The function decides repo-ness from its own structural facts —
// ResolveProjectWith (a managed-lane root resolves from its linked-worktree
// `.git` pointer) and projectIsGitCheckout — NOT from the caller's
// session-start git snapshot. That snapshot's IsGitRepo comes from snapshotGit,
// which reports a probe that timed out or failed as "not a repo"; gating this
// function on it let a starved probe silently disable the occupancy lock
// (#4132). The old parameter was documented as an optimization to skip a git
// fork for the common non-repo case, but the function returns for every
// non-local env and a managed-lane root never needs that fork, so the
// parameter could only ever subtract correctness. See #4138 for the probe
// conflation itself.
//
// Invariant carried from Task 18 into Task 21: this scoping was sound when
// every spawn path hardcoded workingDir="" (a child always inherited
// whatever env the parent happened to be in, never a distinct one of its
// own); §9 isolation delegates now root the CHILD env at its OWN managed
// worktree (createDelegateWorktree, job_delegate.go createDelegate). The
// parentSessionID != "" check above still holds unconditionally for such a
// child — createDelegateWorktree already takes the evener:dlg: lock atomically
// at `git worktree add` time on the PARENT side, before the child spawns, so
// there is no unlocked window for this function to (mis)detect on the
// child's own init.
func (s *Session) applyInitInsideWorktreeLock(resume bool) {
	if s.isSubagentSession() {
		return
	}
	s.mu.Lock()
	already := s.worktreeCurrentPath != ""
	s.mu.Unlock()
	if already {
		return
	}

	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return
	}
	activeRoot := local.WorkingDirectory()
	if resolved, err := filepath.EvalSymlinks(activeRoot); err == nil {
		activeRoot = resolved
	}
	project, err := identifier.ResolveProjectWith(activeRoot, execenv.NewProjectResolver(local))
	if err != nil {
		// A resolution failure is a genuine silent give-up: the session cannot
		// even decide repo-ness, so it neither applies nor reports the §5
		// occupancy lock. Buffer it like the other init-time failures in this
		// function.
		// The ordinary non-repo case below stays silent: warning there would
		// fire on every session launched outside a repository (#4511).
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
			Message: fmt.Sprintf("could not resolve the session's project; managed worktree occupancy was not checked: %v", err),
		})
		return
	}
	if !projectIsGitCheckout(project) {
		return
	}
	worktreeRoot, err := s.worktreeRootForProject(s.currentStateDir(), project)
	if err != nil {
		// Buffered, not emitted directly: this runs from initSessionState,
		// strictly before emitSessionStartEnvelope, on BOTH NewSession and
		// RestoreSessionFromMetaWithConfig — see that function's doc comment
		// (kata 57j8, following et0x's ruling).
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: fmt.Sprintf("could not resolve managed worktree state: %v", err)})
		return
	}
	projectDir := filepath.Join(worktreeRoot, project.ID)

	if !isUnderManagedDir(activeRoot, projectDir) {
		return
	}

	controlEnv := local.WithWorkingDirectory(project.CanonicalPath)
	defer func() { _ = controlEnv.DisposeSessionScratch() }()
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)
	locked, reason, err := lockStateOf(run, activeRoot)
	if err != nil {
		// Buffered — see the worktreeRootForProject error branch above.
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
			Message: fmt.Sprintf("could not inspect the lock on worktree %s at session start: %v", activeRoot, err),
		})
		return
	}
	st := worktree.Unlocked
	if locked {
		st = worktree.ClassifyReason(reason, s.id, "")
	}
	switch worktree.Decide(worktree.EvInitInside, st) {
	case worktree.ActLock:
		marker := worktree.FormatSessionMarker(s.id)
		if _, err := run("worktree", "lock", "--reason", marker, activeRoot); err != nil {
			// Buffered — see the worktreeRootForProject error branch above.
			s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
				Message: fmt.Sprintf("failed to lock worktree %s at session start: %v", activeRoot, err),
			})
			return
		}
	case worktree.ActAdopt:
		// Crash-resume case: already carries our own marker.
	case worktree.ActWarnCoOccupy:
		occupant := reason
		if occupant == "" {
			occupant = "an unknown owner"
		}
		// Buffered — see the worktreeRootForProject error branch above.
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
			Message: fmt.Sprintf("session started inside worktree %s, which is locked by %s; continuing and co-occupying it", activeRoot, occupant),
		})
	}

	s.mu.Lock()
	s.worktreeCurrentPath = activeRoot
	s.worktreeCurrentManaged = true
	// Fresh launches persist the active lane as their managed-worktree metadata
	// so directory pickers keep excluding it. A resume treats startup
	// occupancy as transient: activeRoot stays the live occupancy for tools and
	// thread/clear, while Meta preserves the session's original re-entry target.
	s.worktreeStartupOccupancy = resume
	s.mu.Unlock()
}
