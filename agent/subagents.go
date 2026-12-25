package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

const delegateSalvagedDraftNote = "partial draft salvaged in the child transcript — resume it with delegate_send rather than re-dispatching"

// SubagentStatus tracks the lifecycle of a sub-agent run. It is the declared
// delegate run machine, so the in-memory subagent model and the durable
// delegate store name the same states.
type SubagentStatus = appwire.DelegateRunStatus

const (
	// SubagentRunning indicates the sub-agent is currently executing a run.
	SubagentRunning = appwire.DelegateRunRunning
	// SubagentCompleted indicates the sub-agent's run finished without error.
	SubagentCompleted = appwire.DelegateRunCompleted
	// SubagentFailed indicates the sub-agent's run finished with an error.
	SubagentFailed = appwire.DelegateRunFailed
	// SubagentCancelled indicates the sub-agent's run was cancelled.
	SubagentCancelled = appwire.DelegateRunCancelled
	// SubagentExhausted indicates the sub-agent stopped at a configured budget.
	SubagentExhausted = appwire.DelegateRunExhausted
)

// subagentResult is the structured output from a completed sub-agent.
type subagentResult struct {
	AgentID       string         `json:"agent_id"`
	Status        SubagentStatus `json:"status"`
	Closed        bool           `json:"closed"`
	Output        string         `json:"output"`
	Success       bool           `json:"success"`
	TurnsUsed     int            `json:"turns_used"`
	TranscriptRef string         `json:"transcript_ref,omitempty"`
}

// defaultSubagentInstructions is the role-specific prompt for default subagents
// (no agent_type). Appended after the common subagent base prompt.
const defaultSubagentInstructions = `You are a general-purpose subagent. Do the work yourself using the tools
available in this session.
Do NOT try to spawn further subagents.

Your job is to complete the task and report your findings.`

const defaultDelegatingSubagentInstructions = `You are a general-purpose subagent. Do the work yourself using the tools
available in this session.

You may delegate scoped subwork when it reduces context, parallelizes independent
work, or gives you a focused verifier. You remain responsible for inspecting the
delegate's result before relying on it.

Your job is to complete the task and report your findings.`

var rootOnlyJobPresenceTools = []string{"delegate"}

// rootOnlyWorktreeTools are worktree lifecycle tools reserved for the root
// session. Delegates receive worktree isolation via delegate(isolation:"worktree"),
// which the parent-side harness manages; no child flow needs to call
// manage_worktree, and a child that could would be able to force-remove
// sibling worktrees the parent created.
var rootOnlyWorktreeTools = []string{"manage_worktree"}

type subagent struct {
	id   string
	sess *Session

	mu                    sync.Mutex
	running               bool
	status                SubagentStatus
	turnsUsed             int
	done                  chan struct{}
	result                string
	err                   error
	resultConsumed        bool // true after the first wait returns this run's result
	endEmitted            bool
	runProvenance         *provenance.Causal // immutable causal provenance for the completed run result
	runStructured         any                // communicate structured result captured before this run releases its finalization gate
	runStructuredCaptured bool               // runStructured was captured, including an authoritative nil result
	nudgeEnabled          bool               // true for default subagents that should be nudged to communicate
	cancel                context.CancelFunc // cancels the current run's context
	cancelRequested       bool               // set by requestRunCancel (either caller), so finalize maps a context.Canceled run to cancelled
	userStopRequested     bool               // set by requestRunCancel(true): S6's direct user stop (StopDelegateRun), read by buildDelegateFinish so only this path reports "Stopped by the user."
	settlementClaimed     bool               // cancellation admission closes after the run's final pre-settlement check
	// hookStopped is set when a SubagentStop continue:false ended this run. The
	// terminal packet is then built from the hook's reason alone: the child's own
	// communicated report belongs to an earlier turn, and both the drain and
	// captureCommunicateReport would otherwise replace the hook's result with it.
	hookStopped      bool
	agentType        string                    // plugin agent type name; empty for default subagents
	createdAt        time.Time                 // set once at spawn; never reset on resume
	startedAt        time.Time                 // set at spawn; re-stamped at each idle-resume
	endedAt          *time.Time                // set at run finalize; cleared to nil at idle-resume
	stableDescriptor *delegatestore.Descriptor // immutable committed identity/config for stable terminal evidence
	closed           bool                      // session torn down; record retained as terminal history
	closeTimedOut    bool                      // session-close wait exceeded its bound; close not confirmed
	driving          bool                      // a drive-down notification turn (§3), or a committed delegate start not yet handed to its run, is in flight on this idle child
	driveCancel      context.CancelFunc        // cancels the drive turn in flight; nil when none is
	driveStopped     bool                      // a Stop (stopDrive) cancelled the drive turn in flight
	fatalRunGated    bool                      // terminal run error freezes automatic drives, for a stable delegate until runBar is lifted
	runBar           *delegateRunBar           // the bar behind fatalRunGated; nil for an ephemeral child and while the failed run still stops its owned work
	diskCuts         int                       // consecutive runs that only the disk ended
	finalizing       bool                      // the run accepts no input while owned work drains and terminal state/notify ownership are handed off
	// disposeGated freezes a quiescent, retained TERMINAL child while a dispose op
	// (spec §P1 step 4) evaluates and evicts it: no wake-edge drive may launch and
	// no delegate_send may resume the child while it is set. Guarded by sub.mu; set
	// only after re-verifying !running && !driving under the same hold, so a drive
	// or resume that raced ahead wins and the gate is refused. Reversed on every
	// pre-eviction dispose refusal/failure exit.
	disposeGated bool
	// attentionDriveRefused records that an attention drive was refused while
	// another drive held this child's drive guard (driving), dropping its
	// wake. The holder reads and clears it when it gives the guard back
	// (releaseDriveGuard): an attention drive that launched no run, or a
	// notification turn, then re-drives the child. A holder that hands the
	// guard to a run clears it instead (resetSubagentForRunLocked), since that
	// run drains the child. Guarded by sub.mu.
	attentionDriveRefused bool
}

// startBlockedLocked reports whether the child can't take a new generation
// now: a run, a drive or a finalizer is in flight, or worktree disposal holds
// it. The caller holds a.mu.
func (a *subagent) startBlockedLocked() bool {
	return a.running || a.driving || a.finalizing || a.disposeGated
}

type preparedSubagentRun struct {
	sub                *subagent
	input              string
	runCtx             context.Context
	runCancel          context.CancelFunc
	parentSessionID    string
	originToolCallID   string
	originItemID       string
	task               string
	agentType          string
	requestedModel     string
	resolvedAgentName  string
	reasoningEffort    string
	frozenRolePrompt   string
	frozenTaskPrompt   string
	frozenToolNames    []string
	frozenSkillNames   []string
	frozenSkillBodies  []string
	workingDir         string
	localEnvPolicy     string
	sandboxSnapshot    *delegatestore.SandboxSnapshot
	isolation          string
	resultSchema       map[string]any
	explicitToolGrants []string
}

// endEnvironmentScratch settles the scratch an environment owns when the
// session or setup that owned it ends (EndSessionScratch): a session's named
// scratch is kept for its root's archive, a disposable one is removed, and
// every lease is released. A no-op for an environment that is not local. It
// must run only on an environment built for the ending thing, never on a
// shared parent's, whose scratch the parent is still working in.
func endEnvironmentScratch(env execenv.ExecutionEnvironment) {
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
		_ = local.EndSessionScratch()
	}
}

// teardownChildSession closes a child session and settles what it owned. It is
// the one teardown every child takes — the parent's own close, the eviction of
// a retained terminal child, the stable controller's reclamation of a retained
// runtime, the disposal of a child that never became a tracked delegate, and
// the disposal of an isolation lane — so every path makes the same two
// decisions.
//
// Invariant: a session runs Cleanup only on an environment whose process table
// it constructed, at its own close, and never on a child's. A child's
// environment is the parent's own (a delegate with neither a working dir nor a
// box of its own), a WithWorkingDirectory clone built for it at spawn, or — a
// delegate on the parent's own environment can still build one mid-life by
// entering a worktree — a clone the child built for itself later. Every clone
// shares the process table it was cloned from by pointer, so Cleanup on one
// signals that table's live owner. A child's own processes end without it: its
// job manager stops its shells and cancellation ends its tool commands at
// close, and whatever survives is reaped when the table's owner closes. What a
// child owns outright is its clone's scratch — the sandbox-provisioned dir, the
// one an unsandboxed clone minted on its first command, and the one a
// shared-environment child minted after entering a worktree — and that is
// removed here, both kinds together. The parent's own environment is left
// untouched in every respect: the parent is still working in it. Which
// environment (if any) a teardown settles is two Session decisions:
// Session.environmentOwnedAtTeardown's for the object the child still holds
// and Session.ownedParkedWorktreeEnvironment's for the one an enter parked,
// so a teardown reaching a child no parent bookkeeping names still settles
// both correctly.
func teardownChildSession(ctx context.Context, sess *Session) {
	_ = teardownChildSessionWithPolicy(ctx, sess, releaseTerminal)
}

// teardownChildSessionWithPolicy is teardownChildSession under an explicit
// release policy. Retirement uses it so a resident child runtime is released
// non-terminally: its durable identity, descriptor, outcome and lanes stay
// intact while its process-local resources and scratch are settled.
func teardownChildSessionWithPolicy(ctx context.Context, sess *Session, policy runtimeReleasePolicy) error {
	if sess == nil {
		return nil
	}
	sess.releaseTranscriptFrontier()
	releaseErr := sess.releaseRuntime(ctx, closeOptions{}, policy)
	// Every entry is a clone the child built for itself by entering or switching
	// worktrees and then swapped away from: no child close runs the cleanupEnv
	// block that drains sess.abandonedEnvs, so this is the only teardown that
	// reaches them. Their scratch is removed like the environment the child
	// still holds, and neither removal touches a process table. The parent's
	// own object can never be in this list (recordAbandonedEnvironmentLocked
	// excludes it by construction).
	sess.disposeAbandonedEnvironmentScratch()
	releaseOwnedChildEnvironment(sess.environmentOwnedAtTeardown())
	// The environment an enter parked (worktreeRestoreEnv) is a THIRD object a
	// teardown can settle and the close above does not: a child that owned its
	// spawn-built environment and entered a worktree parked that object while
	// working in the clone it now holds. A grandchild sharing the parked object
	// can mint a scratch there after the enter, and nothing else will ever reach
	// it. ownedParkedWorktreeEnvironment excludes the one parked object this
	// teardown must never touch: a child that started on its live parent's own
	// environment parks THAT, and its scratch is the parent's to close.
	releaseOwnedChildEnvironment(sess.ownedParkedWorktreeEnvironment())
	return releaseErr
}

// sameEnvironment reports whether a and b are the same execution environment.
// Identity is what every ownership decision here asks, and each environment a
// session runs on is a pointer, so `==` answers it — with one trap: `==` on two
// interfaces holding the same NON-comparable dynamic type panics at runtime
// instead of answering, and an environment is an interface a struct value may
// satisfy. A value nothing else can alias is not the same environment as
// anything, which is the answer this returns where `==` would end the process.
func sameEnvironment(a, b execenv.ExecutionEnvironment) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) || !ta.Comparable() {
		return false
	}
	return a == b
}

// environmentOwnedAtTeardown returns the environment this session's own
// teardown settles, or nil when the session is still holding the one its live
// parent works in. Ownership is not frozen at spawn: a child handed its
// parent's own environment builds one of its own the moment it enters a
// worktree, and that clone's scratch is the child's — nothing else will ever
// reach it. The parent's object is the one thing this never names.
func (s *Session) environmentOwnedAtTeardown() execenv.ExecutionEnvironment {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownsEnv {
		return s.env
	}
	if s.parentSharedEnv == nil || sameEnvironment(s.env, s.parentSharedEnv) {
		return nil
	}
	return s.env
}

// ownedParkedWorktreeEnvironment returns the environment this session parked
// the first time it entered a worktree, or nil when there is no such
// environment or it is the live parent's own object. A child spawned with its
// own environment parks that environment, and its teardown is the only thing
// that will ever settle the scratch a grandchild sharing the parked object
// minted there. A child that started on its parent's own environment parks the
// parent's object instead; the parent is still working in it, so this returns
// nil and leaves its scratch to the parent's close, exactly as
// environmentOwnedAtTeardown excludes it.
func (s *Session) ownedParkedWorktreeEnvironment() execenv.ExecutionEnvironment {
	s.mu.Lock()
	defer s.mu.Unlock()
	parked := s.worktreeRestoreEnv
	if parked == nil || sameEnvironment(parked, s.parentSharedEnv) {
		return nil
	}
	return parked
}

// releaseOwnedChildEnvironment is teardownChildSession's environment step on
// its own, for the one child close that is not a close(): a restore candidate
// nothing adopted is discarded by discardRestoredCandidate, which settles the
// candidate's own resources and then makes exactly this decision for its env.
// env is nil when the child is still holding its parent's own environment —
// there is nothing for this teardown to settle.
func releaseOwnedChildEnvironment(env execenv.ExecutionEnvironment) {
	if env == nil {
		return
	}
	endEnvironmentScratch(env)
}

// recordEnvironmentOwnership records whether env was built FOR this child
// (ownsFresh) or is the live parent's own object it was handed instead. A
// child that does not own env keeps a reference to it in parentSharedEnv so a
// later teardown — including one that finds env swapped for a clone the child
// built for itself mid-life — knows which environment, if either, is its own
// to settle. Both call sites write this before the session is published
// anywhere else reachable, so no lock is needed.
func (s *Session) recordEnvironmentOwnership(env execenv.ExecutionEnvironment, ownsFresh bool) {
	s.ownsEnv = ownsFresh
	if !ownsFresh {
		s.parentSharedEnv = env
	}
}

// disposeUnadoptedSubagentSession tears down a child that never became a
// tracked/adopted delegate: the create-path twin of discardRestoredCandidate.
// No owner is left to hand anything to, so its owned scratch goes with it.
func disposeUnadoptedSubagentSession(sess *Session) {
	// The delegation's durable artifacts directory is created at creation, so a
	// child disposed before it was ever adopted must take its artifacts with it;
	// the transcript and metadata are left for the resumability evidence the
	// teardown below preserves. This runs before the teardown closes the event
	// stream, so a cleanup failure can still be surfaced as a warning.
	if sess != nil {
		sess.releaseTranscriptFrontier()
		if err := removeDelegateArtifacts(sess.stateDir, sess.id); err != nil {
			sess.emit(events.WarningData{Message: "delegate artifacts directory cleanup failed: " + err.Error()})
		}
		// The child never became a delegate, so the scratch it was given — named
		// or not — holds nothing anyone will come back for: remove it rather than
		// keep it for its root's archive, as a session end would.
		for _, env := range []execenv.ExecutionEnvironment{sess.environmentOwnedAtTeardown(), sess.ownedParkedWorktreeEnvironment()} {
			if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
				_ = local.DisposeSessionScratch()
			}
		}
	}
	teardownChildSession(context.Background(), sess)
}

func (p *preparedSubagentRun) disposeUnadopted() {
	if p == nil || p.sub == nil {
		return
	}
	disposeUnadoptedSubagentSession(p.sub.sess)
}

func hasString(items []string, want string) bool {
	return slices.Contains(items, want)
}

func appendUniqueStrings(items []string, extras ...string) []string {
	for _, extra := range extras {
		if extra == "" || hasString(items, extra) {
			continue
		}
		items = append(items, extra)
	}
	return items
}

func ensureRecoveryReader(names []string, reg *tool.Registry) []string {
	if reg != nil && reg.RequiresOutputRecovery(names) {
		return appendUniqueStrings(append([]string(nil), names...), "read_transcript")
	}
	return names
}

func removeStrings(items, removals []string) []string {
	if len(removals) == 0 {
		return append([]string(nil), items...)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if hasString(removals, item) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func rootOnlySubagentTools() []string {
	all := appendUniqueStrings(append([]string(nil), rootOnlyJobPresenceTools...), rootOnlyJobControlTools...)
	return appendUniqueStrings(all, rootOnlyWorktreeTools...)
}

func isRootOnlySubagentTool(name string) bool {
	return hasString(rootOnlySubagentTools(), name)
}

// protectedGrantTools lists tools that grant_tools may never add to a
// subagent, independent of rootOnlySubagentTools. That list's removal is
// allowance-gated (a coordinator with delegation_allowance keeps its
// members), but these exclusions are unconditional: ask_user cannot be asked
// by a subagent (spec §7 point 1), and only the coordinator writes the session
// URL list (#6080). The grant loop otherwise consults the PARENT's own
// registry, where ask_user and the URL tools are legitimately registered on an
// interactive root session. Without this check the loop has no reason to
// reject them.
func protectedGrantTools() []string {
	return []string{"ask_user", "urls_add", "urls_remove"}
}

func isProtectedGrantTool(name string) bool {
	return hasString(protectedGrantTools(), name)
}

func removeRootOnlySubagentTools(items []string) []string {
	return removeStrings(items, rootOnlySubagentTools())
}

// intrinsicSubagentTools ride along on every typed role's tools: allow-list.
// None is a capability a role opts into, so no role's list may take one away
// (the untyped surface keeps them all on the deny-list path):
//   - task_list is the child's own work list;
//   - compact_context is context hygiene, not a capability, so a child that
//     cannot compact can only wait for the automatic compaction unsteered;
//   - use_skill is the skill-activation capability, without which a brief that
//     directs a delegate to run a skill cannot be followed literally;
//   - job_list, job_status, job_stop, and job_watch supervise the session's OWN
//     jobs. Each authorizes its target itself — a watch's `parent` source needs
//     delegate(watch_parent=true), and a concrete job id must be owned by the
//     reading or stopping session (see rootOnlyJobControlTools) — so a leaf
//     gains no reach over its parent's jobs. Without them a long foreground
//     command promoted to a background job is unawaitable, and the one-shot
//     drain kills it after its two escalation turns (#2645).
var intrinsicSubagentTools = []string{"task_list", "compact_context", "use_skill", "job_list", "job_status", "job_stop", "job_watch"}

func baseSubagentToolPolicy(agent *plugin.Agent, canDelegate bool) (allTools bool, allowed []string, denied []string) {
	switch {
	case agent != nil && agent.AllTools:
		return true, nil, nil
	case agent != nil && len(agent.Tools) > 0:
		allowed = append([]string(nil), agent.Tools...)
		if agent.PluginName == "builtin" {
			allowed = appendUniqueStrings(allowed, memoryReadToolNames...)
		}
		allowed = appendUniqueStrings(allowed, intrinsicSubagentTools...)
		allowed = removeStrings(allowed, protectedGrantTools())
		// Delegation tools in a typed role's list are allowance-gated: a role
		// granted delegation keeps delegate; a leaf loses it on every spawn
		// path, exactly as the untyped surface does.
		if !canDelegate {
			allowed = removeRootOnlySubagentTools(allowed)
		}
		return false, allowed, nil
	default:
		if canDelegate {
			// An untyped child with an allowance keeps delegate and job_watch,
			// but the unconditionally forbidden tools are still denied.
			return false, nil, protectedGrantTools()
		}
		return false, nil, appendUniqueStrings(rootOnlySubagentTools(), protectedGrantTools()...)
	}
}

// subagentToolScopeIsReadOnly reports whether an explicitly tool-scoped agent
// has any direct workspace mutation capability. Shell is intentionally not in
// this list: the bundled explorer/reviewer/verifier roles need shell for
// inspection, but a shell is still a write-capable process unless the child's
// execution environment supplies a kernel boundary. The boundary is therefore
// derived from the structured tool scope, never from role prose.
func subagentToolScopeIsReadOnly(allTools bool, allowed []string) bool {
	if allTools || len(allowed) == 0 {
		return false
	}
	for _, name := range allowed {
		switch name {
		case "write_file", "edit_file", "apply_patch", "manage_worktree":
			return false
		}
	}
	return true
}

func frozenSubagentToolNames(allTools bool, allowed, denied []string) []string {
	switch {
	case allTools:
		return []string{"*"}
	case len(allowed) > 0:
		return append([]string(nil), allowed...)
	case len(denied) > 0:
		return nil
	default:
		return nil
	}
}

// subagentToolNameCeilingFromRegistered builds the role ceiling from a
// registered-name snapshot. The prompt path calls it while holding s.mu and
// reads the roster decision the request refresh stored; the spawn path goes
// through subagentToolNameCeilingAndExcluded instead, which probes freshness
// outside the lock and also reports the reachability-excluded half.
func (s *Session) subagentToolNameCeilingFromRegistered(registered map[string]bool, agent *plugin.Agent, canDelegate bool, isolationName string) []string {
	allTools, allowedTools, deniedTools := baseSubagentToolPolicy(agent, canDelegate)
	ceiling := delegateToolNameCeilingFromRegistered(registered, s.reg, s.resultToolName(), allTools, allowedTools, deniedTools, canDelegate, isolationName)
	return s.removeChildUnreachableTools(ceiling, isolationName, s.rosterExclusion())
}

// subagentToolNameCeilingAndExcluded is the ceiling together with the names
// reachability removed from it, which is what the spawn path must record.
//
// The two need separating because they mean different things. A name the ROLE
// forbids is authorization: it stays out forever, and a cold resume honor that.
// A name REACHABILITY removed is a fact about one workspace's configuration at
// one moment — the child could not register it then. Freezing the second kind
// into the ceiling is how a delegate that was denied a CLI-only tool loses it
// permanently after an operator adds that server to the project or global
// config, which is this issue's own failure inverted: the child now discovers
// and registers the tool, and the frozen ceiling strips it.
//
// So the caller records both, and resume re-admits the reachability half when
// the configuration it was derived from no longer holds.
//
// The reachability half comes from a probe run HERE, for this caller's own
// target workspace, and its result is used locally and never stored on the
// session. That is the whole fix: a spawn that times out, or that runs for a
// workspace the session has since left, can only fail to exclude a name in the
// ceiling IT records. It cannot erase a newer verdict, because there is no
// shared verdict to erase.
func (s *Session) subagentToolNameCeilingAndExcluded(ctx context.Context, agent *plugin.Agent, canDelegate bool, isolationName string) (ceiling, excluded []string) {
	excludeCLIMCP := s.probeExclusionForSpawn(ctx, isolationName)
	var registered map[string]bool
	if s.reg != nil {
		registered = s.reg.RegisteredNames()
	}
	allTools, allowedTools, deniedTools := baseSubagentToolPolicy(agent, canDelegate)
	ceiling = delegateToolNameCeilingFromRegistered(s.registeredWithOneShotOmitted(registered), s.reg, s.resultToolName(), allTools, allowedTools, deniedTools, canDelegate, isolationName)
	kept := s.removeChildUnreachableTools(ceiling, isolationName, excludeCLIMCP)
	if s.cfg.TurnEndsProcess {
		kept = removeStrings(kept, oneShotCeremonyToolNames)
	}
	return kept, diffToolNames(ceiling, kept)
}

// narrowSubagentToolCeiling intersects an already-resolved role/parent ceiling
// with caller-requested tool names (normalizing wire names to canonical names).
// It never widens past ceiling, always retains resultToolName when present in
// ceiling, and keeps the recovery reader when narrowed tools can truncate
// output. Returned names are sorted and deduplicated so the narrowed list can
// feed directly into subagentToolScopeIsReadOnly and durable descriptors.
func (s *Session) narrowSubagentToolCeiling(ceiling, requested []string) []string {
	if len(requested) == 0 || len(ceiling) == 0 {
		return ceiling
	}
	allowedSet := make(map[string]bool, len(ceiling))
	for _, name := range ceiling {
		allowedSet[name] = true
	}
	selected := make(map[string]bool, len(requested)+2)
	for _, raw := range requested {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		canonical := s.canonicalToolName(trimmed)
		if allowedSet[canonical] {
			selected[canonical] = true
		} else if allowedSet[trimmed] {
			selected[trimmed] = true
		}
	}
	resultName := s.resultToolName()
	if allowedSet[resultName] {
		selected[resultName] = true
	}
	narrowed := slices.Collect(maps.Keys(selected))
	if allowedSet["read_transcript"] {
		narrowed = ensureRecoveryReader(narrowed, s.reg)
	}
	slices.Sort(narrowed)
	return narrowed
}

// probeExclusionForSpawn resolves the CLI-MCP half of the exclusion a spawn
// applies to its own ceiling, for the workspace that child will spawn in.
//
// A fresh worktree lane does not need it: its ceiling ignores the MCP half
// whatever the probe says (removeChildUnreachableTools). Probing anyway made
// every spawn wait on a check whose answer it would discard, so a config that
// had once been readable and then stalled held the spawn open until the mount
// answered or the user pressed Stop.
//
// A shared-workspace spawn does need it, and the wait is bounded. The turn's
// context may carry no deadline at all, which is the ordinary case for an
// interactive session, so the budget is derived from it here: twelve seconds of
// a stalled mount, and the spawn proceeds with reachability unknown rather than
// blocked indefinitely.
//
// The answer is returned, not published. Two spawns racing, or a spawn whose
// workspace the session leaves while it waits, therefore cannot affect each
// other's ceiling or the roster the session will render next.
func (s *Session) probeExclusionForSpawn(ctx context.Context, isolationName string) bool {
	if isolationName == "worktree" {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, exclusionFreshnessRequestBudget)
	defer cancel()
	return s.probeCLIEvidenceFresh(bounded, s.currentEnv())
}

// diffToolNames returns the names in before that are absent from after, in
// before's order.
func diffToolNames(before, after []string) []string {
	if len(before) == 0 {
		return nil
	}
	kept := make(map[string]bool, len(after))
	for _, name := range after {
		kept[name] = true
	}
	var removed []string
	for _, name := range before {
		if !kept[name] {
			removed = append(removed, name)
		}
	}
	return removed
}

// The invariant this file's ceiling work answers to: the ceiling bounds what a
// delegate may use, and recovery reads it; availability is what the child
// registered, and only the child itself knows that. The two must not answer each
// other's question. A frozen ceiling is correct even when the child registered
// fewer names than it lists.
func delegateToolNameCeilingFromRegistered(registered map[string]bool, reg *tool.Registry, resultToolName string, allTools bool, allowed, denied []string, canDelegate bool, isolation string) []string {
	if reg == nil {
		return nil
	}
	selected := make(map[string]bool, len(registered))
	switch {
	case allTools:
		maps.Copy(selected, registered)
	case len(allowed) > 0:
		allowed = ensureRecoveryReader(allowed, reg)
		for _, name := range allowed {
			if registered[name] {
				selected[name] = true
			}
		}
	default:
		maps.Copy(selected, registered)
		for _, name := range denied {
			delete(selected, name)
		}
	}
	if registered[resultToolName] {
		selected[resultToolName] = true
	}
	for _, name := range protectedGrantTools() {
		delete(selected, name)
	}
	// No delegate saves memory (filterUnavailableMemoryTools).
	for _, name := range memorySaveToolNames {
		delete(selected, name)
	}
	if !canDelegate {
		for _, name := range rootOnlySubagentTools() {
			delete(selected, name)
		}
		// model_list browses the model catalog for delegate(model=...): session
		// init registers it only for a session with a delegation budget
		// (hasConfiguredDelegateCapability), so a non-delegating ceiling that
		// names it advertises a tool its spawn withholds.
		delete(selected, "model_list")
	}
	if isolation == "worktree" && !canDelegate {
		delete(selected, "manage_worktree")
	}
	if resultToolName != "tool_search" {
		delete(selected, "tool_search")
	}
	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// removeChildUnreachableTools drops every tool a spawned child can never
// register. The ceiling BOUNDS what a delegate may use, and recovery reads it;
// availability is what the child registered, and only the child itself knows
// that. This function is the ceiling's half only.
//
// The two sources are recorded by the mechanisms that supply them, not by a
// list kept beside them:
//
//   - managerOnlyTools: Manager composition registered the tool with no
//     ordinary registration behind it (composeHubRegistry). Every spawn path
//     sets Manager=false, so a child never composes one. session_control is
//     today's member; a tool added to that composition is excluded with no
//     edit here.
//   - cliMCPToolNames: a server only the CLI layers declare supplied the tool
//     (initMCP). Every spawn path clears MCPConfigFiles and MCPInline, so a
//     child never discovers that server — but ONLY in the workspace that
//     observation was made in. The exhaustive rule is: exclude a name only when
//     the startup snapshot positively establishes that a CLI entry shadows the
//     server that would serve it, in the delegate's OWN target workspace.
//     Anything the snapshot cannot establish keeps the name eligible, because
//     unknown reachability means the child gets to try — excluding on
//     ignorance hides a callable tool.
//
// Both surfaces — the <available_agents> roster and descriptor.ToolNameCeiling
// — reach the registry through the caller, so one exclusion keeps them
// agreeing.
//
// isolationName is the delegate's target workspace selector. A worktree spawn
// cuts a fresh lane and the child spawns inside it, where a
// <lane>/.evener/mcp.json the parent never read may declare any server. The
// snapshot therefore does not describe that workspace, and the MCP half of the
// exclusion does not apply. The Manager half still does: no spawn path composes
// the hub, whatever the workspace.
//
// excludeCLIMCP is the CALLER's answer for its target workspace, never a shared
// verdict read back off the session: the prompt path passes the roster decision
// the request refresh stored, and a spawn passes the outcome of its own bounded
// probe. Keeping it a parameter is what makes the two paths' disagreement
// impossible to express.
func (s *Session) removeChildUnreachableTools(names []string, isolationName string, excludeCLIMCP bool) []string {
	managerOnly, cliMCP := s.childExclusionSets()
	if len(managerOnly) == 0 && len(cliMCP) == 0 {
		return names
	}
	// The plugin gate belongs HERE, at the point the CLI half is subtracted, not
	// only inside the probe. A plugin source the evidence cannot fingerprint makes
	// a CLI-only name reachable no matter what any probe answered, so the half is
	// inapplicable whatever the caller concluded for its workspace.
	excludeCLIMCP = excludeCLIMCP && isolationName != "worktree" && !s.pluginMCPSourcesUnverified()
	out := make([]string, 0, len(names))
	for _, name := range names {
		if managerOnly[name] || (excludeCLIMCP && cliMCP[name]) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// childExclusionSets reads the two recorded name sets the ceiling subtracts.
//
// It deliberately answers only the SETS, not whether the CLI half applies: that
// half is a per-workspace, per-caller answer (see removeChildUnreachableTools),
// and this function has no caller that knows a workspace to apply it to.
func (s *Session) childExclusionSets() (managerOnly, cliMCP map[string]bool) {
	s.delegateExclusionsMu.RLock()
	defer s.delegateExclusionsMu.RUnlock()
	managerOnly = s.managerOnlyTools
	cliMCP = s.cliMCPToolNames
	return managerOnly, cliMCP
}

// rosterExclusion returns the roster decision both cached surfaces render from.
func (s *Session) rosterExclusion() bool {
	s.delegateExclusionsMu.RLock()
	defer s.delegateExclusionsMu.RUnlock()
	return s.rosterExcludesCLIMCP
}

// setRosterExclusion writes the roster decision. Callers hold s.mu when they
// follow it with a cache rebuild, so a render cannot observe the new decision
// beside a cache built from the old one.
func (s *Session) setRosterExclusion(exclude bool) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.rosterExcludesCLIMCP = exclude
}

// pluginMCPSourcesUnverified reports whether this session loads MCP servers from
// plugin directories whose contents the freshness evidence cannot verify.
//
// A spawned child clears the CLI layers and reloads every plugin directory from
// disk, so a plugin source can supply a name this session believes only a CLI
// server provides. ConfigEvidence fingerprints the global and project layers,
// and that is all it can do: plugin MCP configs arrive here already merged, with
// no file path or digest to compare. A plugin directory that gains a matching
// server after startup therefore makes a CLI-only name reachable with nothing
// able to notice.
//
// A plugin directory that declared NO MCP servers at startup is unverified too,
// and it is the case a check on the merged configs alone misses: the directory
// can gain its first .mcp.json mid-session, so the child reloads a source whose
// contents this session has never seen. The test is therefore on the configured
// directories, not on whether any server came from them.
//
// Reachability that cannot be established is not an exclusion, so with any such
// source present the CLI half is not applied and its names stay eligible. The
// MANAGER half is unaffected: no spawn path composes the hub whatever the
// plugins declare.
//
// pluginMCPConfigs is read without s.mu, which is this file's rule for anything
// reached from the ceiling build: the prompt-render path calls it holding s.mu,
// so taking that lock here would deadlock. The field is written only while
// plugins load during session initialization, before any request renders, so the
// read cannot race a write.
func (s *Session) pluginMCPSourcesUnverified() bool {
	if s == nil {
		return true
	}
	if len(s.pluginMCPConfigs) > 0 {
		return true
	}
	// A configured plugin directory that supplied NO MCP entries at startup is
	// unverified for the same reason, and this is the case that is easy to miss.
	// The child reloads every plugin directory from disk, so a directory that
	// gains its first .mcp.json after this session starts supplies a server the
	// startup snapshot never saw — and an empty pluginMCPConfigs says nothing
	// about it either way. "This plugin declared no servers" and "this plugin's
	// servers cannot be fingerprinted" are both unknown reachability, so both
	// leave the CLI names eligible.
	//
	// cfg.PluginDirs is read rather than s.plugins: a directory whose manifest
	// failed to load is still one the child will scan, and it is exactly the kind
	// of source whose contents this session cannot vouch for. cfg is never
	// reassigned after construction, so this read needs no lock for the same
	// reason pluginMCPConfigs does not.
	return len(s.cfg.PluginDirs) > 0
}

// exclusionFreshnessRequestBudget bounds how long one model request waits for the
// CLI-MCP freshness check. The check reads at most two config layers and forks
// git for the root; the git half already carries gitExecTimeout, and this bound
// covers the reads on a mount that has stopped answering. Exceeding it is
// unknown reachability, never a negative: the names stay eligible and the next
// request re-runs the check.
const exclusionFreshnessRequestBudget = 12 * time.Second

// cliMCPClassificationEvidence is what the CLI-only MCP classification was
// derived from, so a later check can tell whether it still describes the
// session's workspace. Every input that can make an excluded name reachable
// again is in here, because an input left out is an input that can change
// without invalidating the answer: the project layer (<git root>/.evener/
// mcp.json) and the user-global layer, each with its path and the digest of the
// bytes discovery parsed, or an empty digest when the layer was confirmed
// absent.
//
// A session that switches branches in place, or has a repository initialized
// around it, keeps its environment: no swap runs, so nothing else would notice
// that a layer now declares a server the startup snapshot never saw.
type cliMCPClassificationEvidence struct {
	layers mcpconfig.ConfigEvidence
}

// probeCLIEvidenceFresh answers ONE question for ONE caller, about ONE
// workspace: could a spawned child in env still register every tool this
// session classified as CLI-only?
//
// It returns that answer to its caller and mutates nothing. That is the whole
// design, and it is what replaced a shared verdict, an environment revision
// counter, a single-flight check and two cache version stamps. Three defects in
// one review range came from the same shape — a probe PUBLISHING into session
// state — and each was another patch on it:
//
//   - a probe that timed out erased a newer workspace's published verdict;
//   - a completed probe whose workspace had been left erased it too;
//   - a caller holding an old revision could replace the new revision's slot.
//
// None of those can be expressed now: there is no publication, no slot, and no
// revision. A caller that times out or whose workspace moved gets `false` for
// ITS call — unknown reachability, names stay eligible — and every other caller
// is unaffected, because each ran its own probe against its own env.
//
// false is also the answer before the probe runs, in the two cases where it
// could not change any surface:
//
//   - no classified CLI names: nothing for the exclusion to remove.
//   - a plugin source the child reloads but the evidence cannot fingerprint: a
//     plugin-supplied server can make such a name reachable, so the CLI half is
//     never applied and the probe's answer is discarded.
//
// It does the I/O itself, so it must be called WITHOUT s.mu: it reads at most
// two capped config layers and forks git for the root, and a ceiling build runs
// under the session lock. A FIFO-shaped path or a stopped mount makes those
// calls block without observing cancellation, so ctx must carry a bound; the
// request and spawn paths derive one from exclusionFreshnessRequestBudget. A
// probe that cannot finish inside the bound is UNKNOWN reachability, never a
// negative, and the next call probes again.
func (s *Session) probeCLIEvidenceFresh(ctx context.Context, env execenv.ExecutionEnvironment) bool {
	s.delegateExclusionsMu.RLock()
	evidence := s.cliMCPEvidence
	names := len(s.cliMCPToolNames)
	s.delegateExclusionsMu.RUnlock()
	if names == 0 || s.pluginMCPSourcesUnverified() {
		return false
	}
	return s.boundedEvidenceCurrent(ctx, evidence, env)
}

// boundedEvidenceCurrent runs evidence.layers.EvidenceCurrent(env) and reports
// whether it answered true before ctx ended.
//
// The read is not cancellation-observable — it is capped file reads and a git
// fork — so the bound comes from abandoning the wait, not from aborting the
// work: the goroutine finishes (and is collected) whenever the filesystem
// answers, and this caller returns the moment its context says stop. The
// buffered result channel is what lets that goroutine exit without a receiver.
//
// Because the abandoned goroutine outlives the caller, this is also where the
// ONE-at-a-time rule lives: at most one check is outstanding per workspace. A
// caller whose workspace already has one answers unknown reachability
// immediately rather than parking a second goroutine in the same stall, so a
// mount that stopped answering costs one parked check for the session instead of
// one per model request plus a full budget of waiting each time. The key is the
// workspace, so a healthy second workspace is unaffected — its own check runs.
func (s *Session) boundedEvidenceCurrent(ctx context.Context, evidence cliMCPClassificationEvidence, env execenv.ExecutionEnvironment) bool {
	if ctx.Err() != nil {
		return false
	}
	key := evidenceProbeKey(env)
	if !s.claimEvidenceProbe(key) {
		return false
	}
	result := make(chan bool, 1)
	go func() {
		current := evidence.layers.EvidenceCurrent(env)
		// Released when the check ANSWERS, not when its caller collects the
		// answer. The claim means "a check is outstanding", and once the read has
		// returned there is none. Holding the claim until the caller receives the
		// answer makes an answered probe look in flight, so a second check on the
		// same workspace is refused and reports the evidence as unknown. A caller
		// that gave up is unaffected: the claim is held until this read answers,
		// which is the one-at-a-time rule.
		s.releaseEvidenceProbe(key)
		if hook := s.cfg.testOnly.evidenceProbeChecked; hook != nil {
			hook()
		}
		result <- current
	}()
	select {
	case current := <-result:
		return current
	case <-ctx.Done():
		return false
	}
}

// evidenceProbeKey names the workspace a check is about. The working directory
// is the identity the check itself reads through — the project layer resolves
// from it and the evidence is compared against what it holds — and it is a
// string, so it can key a map. The environment cannot: `==` on two interfaces
// holding the same non-comparable dynamic type panics, and an environment is an
// interface a struct value may satisfy.
//
// An environment the check cannot name is the empty key, which keeps those
// callers on the same one-at-a-time rule instead of exempting them from it.
func evidenceProbeKey(env execenv.ExecutionEnvironment) string {
	if env == nil {
		return ""
	}
	return env.WorkingDirectory()
}

// claimEvidenceProbe records key as having a check outstanding, or reports that
// it already does. A nil map is created on first use, so a zero Session — which
// tests build directly — claims normally.
func (s *Session) claimEvidenceProbe(key string) bool {
	s.evidenceProbesMu.Lock()
	defer s.evidenceProbesMu.Unlock()
	if _, inFlight := s.evidenceProbes[key]; inFlight {
		return false
	}
	if s.evidenceProbes == nil {
		s.evidenceProbes = make(map[string]struct{})
	}
	s.evidenceProbes[key] = struct{}{}
	return true
}

// releaseEvidenceProbe clears key, so a workspace whose check has finished can
// be probed again. A key nobody holds is not an error: the release is what the
// completing check owes, and a double release can only mean this ran after the
// map was already cleared for that key.
func (s *Session) releaseEvidenceProbe(key string) {
	s.evidenceProbesMu.Lock()
	defer s.evidenceProbesMu.Unlock()
	delete(s.evidenceProbes, key)
}

func (s *Session) setManagerOnlyTools(names map[string]bool) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.managerOnlyTools = names
}

func (s *Session) setCLIMCPToolNames(names map[string]bool) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.cliMCPToolNames = names
}

func (s *Session) setOneShotOmittedTools(names map[string]bool) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.oneShotOmittedTools = names
}

func (s *Session) registeredWithOneShotOmitted(registered map[string]bool) map[string]bool {
	if !s.cfg.TurnEndsProcess || registered == nil {
		return registered
	}
	s.delegateExclusionsMu.RLock()
	defer s.delegateExclusionsMu.RUnlock()
	if len(s.oneShotOmittedTools) == 0 {
		return registered
	}
	merged := maps.Clone(registered)
	for name := range s.oneShotOmittedTools {
		merged[name] = true
	}
	return merged
}

// setCLIMCPServers installs a classification together with the evidence it was
// derived from. The evidence is a parameter rather than something captured here,
// because the only sound evidence is the bytes discovery parsed: fingerprinting
// the file again would pair a classification from one read with a digest from
// another, and a file edited in between then verifies forever against a
// classification it no longer describes (see mcpconfig.ConfigEvidence).
func (s *Session) setCLIMCPServers(names map[string]bool, evidence mcpconfig.ConfigEvidence) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.cliMCPServers = names
	s.cliMCPEvidence = cliMCPClassificationEvidence{layers: evidence}
	// New evidence, so the roster decision derived from the old evidence is not
	// carried forward: unknown reachability keeps the names eligible until a
	// probe against this evidence says otherwise.
	s.rosterExcludesCLIMCP = false
}

// Note on lock discipline: nothing in this file reads the environment while
// holding delegateExclusionsMu, and nothing here takes s.mu. The ceiling is
// built from both the prompt-render path (s.mu held) and the delegate-create
// path (s.mu not held), and the clear runs from the environment-swap path
// (s.mu held), so either lock taken here would deadlock one of them.

// startupMCPProjectLayer is the project MCP layer this session read at its own
// startup, as a value a child config can carry. A zero record (no path) means
// this process recorded no project layer — the launch was outside a repository,
// or the resolution could not answer — and it authorizes nothing; see
// mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv.
func (s *Session) startupMCPProjectLayer() *mcpconfig.LayerEvidence {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recorded := s.startupMCPProjectEvidence
	return &recorded
}

// refreshCachesForExclusionChangeContext is the request path's ONE update of
// the delegate roster decision. It probes reachability for the installed
// workspace, and rebuilds the delegate schema from that answer only when the
// answer differs from the decision the schema was built from.
//
// It rebuilds the TOOL DEFINITIONS and nothing else. The launch prompt is Turn 0
// and immutable (#6959), and <available_agents> no longer carries a per-role tool
// list — that list moved to the agent_type schema, which is rebuilt here — so a
// roster flip cannot change a byte of the prompt. Re-rendering it anyway would
// arm an environment-context diff that then rendered nothing: the runtime
// <environment_context> tracks the parent's CALLABLE tool names, and a role's
// ceiling is not one of them, so the model would be told a change was pending and
// handed no statement of it.
//
// It takes s.mu itself and must be called without it. The caller's context
// bounds the probe, so Stop can interrupt preparation instead of leaving it on a
// stalled workspace mount.
//
// The probe answer is workspace-scoped and used locally: it is computed for the
// env this session holds now, and applied only after re-checking under s.mu
// that the env is still that one. A probe that finishes after a worktree switch
// discards its own answer.
func (s *Session) refreshCachesForExclusionChangeContext(ctx context.Context) {
	if s == nil {
		return
	}
	// A session that will never offer a delegate has no ceiling, no roster and no
	// delegate schema, so the decision cannot change one byte it sends — and the
	// probe is not free: it reads and hashes up to two config layers and forks git
	// for the root.
	//
	// An APPLIED decision is still re-derived here, because this is also the path
	// that CLEARS one: a session that lost its delegation grant after the
	// exclusion was applied must not stay stranded on it.
	delegationAvailable := s.hasConfiguredDelegateCapability()
	if !delegationAvailable && !s.rosterExclusion() {
		return
	}
	probedEnv := s.currentEnv()
	// The turn's context often carries no deadline at all, and the probe reads
	// files and forks git, so it gets a bound of its own.
	bounded, cancel := context.WithTimeout(ctx, exclusionFreshnessRequestBudget)
	wantExclude := delegationAvailable && s.probeCLIEvidenceFresh(bounded, probedEnv)
	cancel()
	s.mu.Lock()
	// The workspace moved while this probe ran: its answer describes an
	// environment the session has left, so it is discarded rather than applied.
	// The decision the installed workspace established — or the safe default the
	// swap reset it to — stands, and the next request probes afresh. This is the
	// guard the shared-verdict design kept getting wrong, and it is a discard
	// here, not a write, because there is no shared verdict to clear.
	if !sameEnvironment(s.env, probedEnv) {
		s.mu.Unlock()
		return
	}
	if wantExclude == s.rosterExclusion() {
		s.mu.Unlock()
		return
	}
	s.setRosterExclusion(wantExclude)
	s.rebuildToolDefsCache()
	s.mu.Unlock()
}

// resetRosterExclusionForWorkspaceChange runs when the session's workspace
// changes, because the roster decision was derived from one workspace's project
// layer (<git root>/.evener/mcp.json) and says nothing about the next one: a
// lane entered, or a project config added while the session is open, can declare
// a server the startup snapshot never saw, and the child — which spawns in the
// new workspace and discovers that layer — registers its tools.
//
// Under the rule the rest of this file follows, that is not a case to re-derive
// by discovery here. Reachability is unknown, and unknown means the child gets
// to try: an exclusion kept across the change would hide a tool the child can
// call, which is the defect this classification exists to prevent. The tools a
// Manager-composition-only registration supplies are unaffected — no spawn path
// composes one, whatever the workspace.
//
// So the roster decision goes back to the safe default: CLI-only names stay
// ELIGIBLE until a probe of the newly installed workspace says otherwise.
//
// It does NOT clear the classification. Server names, shadow flags, tool names
// and their evidence are all preserved, because they describe what the CLI
// layers supply — which a workspace change does not alter — and the evidence
// records the layers it was derived from. Dropping both meant that entering a
// worktree erased the classification and returning to the unchanged original
// workspace could not get it back: later probes had no names and no evidence to
// re-check, so for the rest of the session the roster and new descriptors could
// advertise CLI-only tools that same-workspace children cannot register.
//
// Nothing here reads the environment, and that is load-bearing: this runs from
// swapEnvAndRefresh, which holds s.mu and has already installed the next
// environment, so reading it back (currentEnv, or an evidence capture) would
// re-enter s.mu and deadlock every worktree switch. It is also why the reset is
// unconditional rather than a probe: the probe would run while the session lock
// is held.
//
// Resetting is the right half to drop. The decision is an answer about one
// environment, so it must not survive a swap; the next request probes the
// INSTALLED environment, which is what makes the exclusion recover on return to
// the workspace its evidence describes and stay inactive in a different one —
// the locations are resolved fresh, so the same evidence that matched the
// original workspace matches it again.
func (s *Session) resetRosterExclusionForWorkspaceChange() {
	s.setRosterExclusion(false)
}

// cliMCPServersSnapshot returns the CLI-supplied server names.
func (s *Session) cliMCPServersSnapshot() map[string]bool {
	s.delegateExclusionsMu.RLock()
	defer s.delegateExclusionsMu.RUnlock()
	return s.cliMCPServers
}

// setShadowedLayerNamespaces records the registered-name prefixes the non-CLI
// configuration layers supply, so the tool classifier can tell that a name this
// session registered from a CLI server could ALSO be registered by a server the
// child keeps. It is guarded by delegateExclusionsMu with the sets it qualifies,
// because it is one of the inputs the exclusion set is derived from.
func (s *Session) setShadowedLayerNamespaces(prefixes []string) {
	s.delegateExclusionsMu.Lock()
	defer s.delegateExclusionsMu.Unlock()
	s.cliMCPOtherNamespaces = prefixes
}

// cliMCPOtherNamespacesSnapshot reads the recorded prefixes under the same lock
// as the server sets, so the classifier cannot see a half-installed decision.
func (s *Session) cliMCPOtherNamespacesSnapshot() []string {
	s.delegateExclusionsMu.RLock()
	defer s.delegateExclusionsMu.RUnlock()
	return s.cliMCPOtherNamespaces
}

func frozenDelegateSandboxMatches(env execenv.ExecutionEnvironment, want *delegatestore.SandboxSnapshot) bool {
	got := sandboxSnapshotFromEnv(env)
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	if got.Mode != want.Mode || got.WriteBlocked != want.WriteBlocked || !slices.Equal(got.DenylistAdd, want.DenylistAdd) || !slices.Equal(got.DenylistRemove, want.DenylistRemove) || !slices.Equal(got.ExtraWritableRoots, want.ExtraWritableRoots) || !slices.Equal(got.ExtraReadRoots, want.ExtraReadRoots) {
		return false
	}
	if got.Network == nil || want.Network == nil {
		return got.Network == nil && want.Network == nil
	}
	return *got.Network == *want.Network
}

func localEnvPolicyName(env execenv.ExecutionEnvironment) string {
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return ""
	}
	switch le.EnvPolicy {
	case execenv.EnvPolicyAll:
		return "all"
	case execenv.EnvPolicyNone:
		return "none"
	case execenv.EnvPolicyCoreOnly:
		return "core_only"
	default:
		return "default"
	}
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return cloneShallowMap(in)
	}
	var out map[string]any
	// json.Marshal only returns syntactically valid JSON. Unmarshal into the
	// matching generic shape therefore cannot fail here.
	_ = json.Unmarshal(b, &out)
	return out
}

func cloneShallowMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func subagentNeedsCommunicateNudge(agent *plugin.Agent) bool {
	if agent == nil {
		return true
	}
	return agent.PluginName == "builtin" && agent.Name == "subagent"
}

func restoreFrozenSkillBodies(skillNames, skillBodies []string) ([]string, error) {
	if len(skillNames) == 0 {
		if len(skillBodies) != 0 {
			return nil, errors.New("restore frozen skills: descriptor has skill bodies without skill names")
		}
		return nil, nil
	}
	if len(skillBodies) == 0 {
		return nil, errors.New("restore frozen skills: descriptor missing frozen skill bodies")
	}
	if len(skillBodies) != len(skillNames) {
		return nil, fmt.Errorf("restore frozen skills: descriptor has %d skill bodies for %d skill names", len(skillBodies), len(skillNames))
	}
	bodies := make([]string, 0, len(skillBodies))
	for i, body := range skillBodies {
		if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("restore frozen skill %q: skill body unavailable", skillNames[i])
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}

// liveShellsUnderTree collects the handles of every live background-shell job
// rooted at or under path, across THIS session and every retained descendant
// session in its subagent tree (spec §P1 step 3). It exists because each
// session's jobManager.liveShellHandles() only sees its own running map: a shell
// launched inside a grandchild lives in the grandchild's manager and is
// invisible to a parent-only scan. The disposal op consumes this to distinguish
// a lane with genuine running work from one held open only by retained, idle
// delegate children (which liveWorkUnder labels honestly).
//
// The walk follows treeHasOutstandingWork's leaf-lock discipline: it enumerates
// direct children via liveDirectSubagents (which releases each sub.mu before
// returning), then descends into each child's Session, so no sub.mu (or
// jobManager mutex) is ever held across the recursion.
func (s *Session) liveShellsUnderTree(path string) []string {
	target := canonicalOrClean(path)
	var out []string
	s.collectLiveShellsUnderTree(target, &out)
	return out
}

func (s *Session) collectLiveShellsUnderTree(target string, out *[]string) {
	if s.jobManager != nil {
		for _, h := range s.jobManager.liveShellHandles() {
			if identifier.PathUnder(canonicalOrClean(h.dir), target) {
				*out = append(*out, h.handle)
			}
		}
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.sess.collectLiveShellsUnderTree(target, out)
	}
}

// sharedWorkspaceDelegateWarning returns a non-blocking advisory when a new
// non-isolated delegate would join a running non-isolated sibling already
// working in this session's directory. The caller's isolation choice stays
// authoritative: this inspects no files, takes no locks beyond the
// manager-then-leaf discipline liveDirectSubagents already follows, creates no
// worktree, and never blocks the spawn.
//
// A delegate's working directory is not a caller-supplied parameter: a delegate
// either shares its parent's current directory or gets its own worktree lane, so
// the only comparison is the parent's live working directory against each live
// child's — which is also what catches a child that re-rooted itself.
func delegateDescriptorIsReadOnly(desc *delegatestore.Descriptor) bool {
	if desc == nil {
		return false
	}
	if desc.Sandbox != nil {
		modeStr := strings.TrimSpace(desc.Sandbox.Mode)
		if modeStr == "read-only" || strings.HasPrefix(modeStr, "read-only") {
			return true
		}
		if mode, err := sandbox.ParseMode(modeStr); err == nil && mode == sandbox.ModeReadOnly {
			return true
		}
	}
	if len(desc.ToolNameCeiling) > 0 && subagentToolScopeIsReadOnly(false, desc.ToolNameCeiling) {
		return true
	}
	return false
}

func runningSubagentIsReadOnly(sub *subagent) bool {
	if sub == nil {
		return false
	}
	if sub.stableDescriptor != nil && delegateDescriptorIsReadOnly(sub.stableDescriptor) {
		return true
	}
	if sub.sess != nil {
		if local, ok := sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment); ok && local.Sandbox != nil {
			if local.Sandbox.Inputs().Mode == sandbox.ModeReadOnly {
				return true
			}
		}
		if !sub.sess.canInstructTool("write_file") && !sub.sess.canInstructTool("edit_file") && !sub.sess.canInstructTool("apply_patch") && !sub.sess.canInstructTool("manage_worktree") {
			return true
		}
	}
	return false
}

func (s *Session) sharedWorkspaceDelegateWarning(requestedIsolation string, newDelegateDesc ...*delegatestore.Descriptor) string {
	if s == nil || s.subagents == nil || strings.TrimSpace(requestedIsolation) != "" {
		return ""
	}
	if len(newDelegateDesc) > 0 && newDelegateDesc[0] != nil && delegateDescriptorIsReadOnly(newDelegateDesc[0]) {
		return ""
	}
	parentEnv := s.currentEnv()
	if parentEnv == nil {
		return ""
	}
	parentDir := parentEnv.WorkingDirectory()
	target := canonicalOrClean(parentDir)

	hasRunningMatchingSibling := false
	allRunningSiblingsReadOnly := true
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		active := sub.running || sub.driving
		isolation := ""
		if sub.stableDescriptor != nil {
			isolation = sub.stableDescriptor.Isolation
		}
		sub.mu.Unlock()
		if !active || strings.TrimSpace(isolation) != "" {
			continue
		}
		env := sub.sess.currentEnv()
		if env != nil && canonicalOrClean(env.WorkingDirectory()) == target {
			hasRunningMatchingSibling = true
			if !runningSubagentIsReadOnly(sub) {
				allRunningSiblingsReadOnly = false
			}
		}
	}
	if !hasRunningMatchingSibling || allRunningSiblingsReadOnly {
		return ""
	}
	return fmt.Sprintf(
		"shared workspace %q already has a running delegate; this delegate will still launch, "+
			"but consider isolation=\"worktree\" to avoid file, report, branch, and Git-state collisions",
		parentDir,
	)
}

// subagentHookAgentType is the agent type a SubagentStart/SubagentStop matcher
// targets and the value the same hooks receive as agent_type input. A plugin
// agent is named by its catalog key (plugin:agent); an unnamed delegate's
// descriptor carries the sentinel "default" and must report its resolved name.
func subagentHookAgentType(requested, agentName string) string {
	if r := strings.TrimSpace(requested); r != "" && r != "default" {
		return r
	}
	// A legacy frozen descriptor and an unnamed plugin agent can both carry an
	// empty agent name; the type must still never be empty inside a subagent.
	if agentName == "" {
		return "subagent"
	}
	return agentName
}
func (s *Session) prepareDelegateRun(ctx context.Context, descriptor delegatestore.Descriptor, watchParent bool, selection subagentModelSelection, inheritedContext []transcript.Entry) (*preparedSubagentRun, error) {
	if selection.profile == nil || selection.profile.ID() != descriptor.ResolvedProfileID || selection.profile.Model() != descriptor.ResolvedModel {
		actual := "<nil>"
		if selection.profile != nil {
			actual = selection.profile.ID() + "/" + selection.profile.Model()
		}
		return nil, fmt.Errorf("committed delegate profile %s/%s is unavailable from frozen selection %s", descriptor.ResolvedProfileID, descriptor.ResolvedModel, actual)
	}
	if len(descriptor.ResultSchema) > 0 {
		var resultSchema map[string]any
		if err := json.Unmarshal(descriptor.ResultSchema, &resultSchema); err != nil {
			return nil, fmt.Errorf("decode committed delegate result schema: %w", err)
		}
		if len(resultSchema) > 0 {
			ctx = context.WithValue(ctx, ctxCommunicateOutputSchema, resultSchema)
		}
	}
	if watchParent {
		ctx = context.WithValue(ctx, ctxWatchParent, true)
	}
	selection.agent = nil
	return s.prepareSubagentRunFromSelection(
		ctx, descriptor.Task, descriptor.WorkingDir, 0, descriptor.AgentType, descriptor.Config.ReasoningEffort,
		nil, nil, selection, &descriptor, inheritedContext,
	)
}

// subagentConfigFromFrozenDescriptor rebuilds a stable delegate's SessionConfig
// from its frozen descriptor snapshot, re-taking every process-scoped field
// from the LIVE parent. The snapshot answers "what was this delegate asked to
// be"; anything about the process now hosting it — paths, credentials, clocks,
// test wiring, process lifetime — belongs to the restorer, and inheriting it
// from the freeze-time snapshot would carry one process's answer into another
// (a one-shot run's descriptor restored under serve, or the reverse).
func subagentConfigFromFrozenDescriptor(frozenConfig schema.ConfigSnapshot, parentCfg SessionConfig) SessionConfig {
	subCfg := configFromSnapshot(frozenConfig.Clone())
	subCfg.MemoryStateRoot = parentCfg.MemoryStateRoot
	subCfg.DisableMemory = subCfg.DisableMemory || parentCfg.DisableMemory
	subCfg.MemoryProjectID = parentCfg.MemoryProjectID
	subCfg.Project = parentCfg.Project
	subCfg.LifetimeContext = parentCfg.LifetimeContext
	subCfg.LLMRetryPolicy = parentCfg.LLMRetryPolicy
	subCfg.LLMSleep = parentCfg.LLMSleep
	subCfg.clock = parentCfg.clock
	subCfg.StateDir = parentCfg.StateDir
	// A delegate shares the host-local MCP OAuth store and run directory of the
	// process hosting the tree now, like StateDir; the snapshot cannot carry
	// those runtime paths.
	subCfg.MCPOAuthStoreRoot = parentCfg.MCPOAuthStoreRoot
	subCfg.RendezvousDir = parentCfg.RendezvousDir
	subCfg.AcquireSessionOwnership = parentCfg.AcquireSessionOwnership
	subCfg.ExportATIFPath = parentCfg.ExportATIFPath
	subCfg.ExportATIFProviderHandles = parentCfg.ExportATIFProviderHandles
	subCfg.ResolveProfile = parentCfg.ResolveProfile
	// The personal doc belongs to whoever is running the tree now — the hub's
	// root — so a delegate reads the same file its live parent does.
	subCfg.AgentsDocPath = parentCfg.AgentsDocPath
	subCfg.testOnly = parentCfg.testOnly
	subCfg.TurnEndsProcess = parentCfg.TurnEndsProcess
	subCfg.ForceRealIO = parentCfg.ForceRealIO
	subCfg.spawn.descendantEvent = parentCfg.spawn.descendantEvent
	subCfg.spawn.descendantRecorded = parentCfg.spawn.descendantRecorded
	subCfg.spawn.descendantPublication = parentCfg.spawn.descendantPublication
	subCfg.spawn.driveCounter = parentCfg.spawn.driveCounter
	subCfg.spawn.treeCounter = parentCfg.spawn.treeCounter
	subCfg.spawn.jobActivityClock = parentCfg.spawn.jobActivityClock
	return subCfg
}

func (s *Session) prepareSubagentRunFromSelection(
	ctx context.Context,
	task, workingDir string,
	maxTurns int,
	agentType, reasoningEffort string,
	parentTasks []taskpkg.TaskTemplate,
	grantTools []string,
	selection subagentModelSelection,
	frozen *delegatestore.Descriptor,
	inheritedContext []transcript.Entry,
) (*preparedSubagentRun, error) {
	s.mu.Lock()
	depth := s.depth
	parentCfg := s.cfg
	subscriberCount := s.subscriberCountFn
	s.mu.Unlock()
	agentType = strings.TrimSpace(agentType)
	agent := selection.agent
	subProfile := selection.profile

	subCfg := parentCfg
	if frozen != nil {
		subCfg = subagentConfigFromFrozenDescriptor(frozen.Config, parentCfg)
	}
	// The project MCP layer a SANDBOXED child may expand through the process
	// environment is the one this process read at ITS own startup. That read
	// belongs to the live parent hosting the tree now, for the same reason
	// AgentsDocPath above does: it is a fact about this workspace as THIS
	// process discovered it, and it replaces whatever a frozen snapshot could
	// not have carried.
	subCfg.StartupMCPProjectEvidence = s.startupMCPProjectLayer()
	subCfg.ApproveProjectMCP = parentCfg.ApproveProjectMCP
	subCfg.StartupWarnings = nil
	// Ordinary children never inherit the parent's session-start role.
	subCfg.Manager = false
	subCfg.artifactStore = s.artifactStore
	subCfg.artifactStoreInherited = true
	subCfg.codeWorkerPool = s.codeWorkerPool
	subCfg.codeWorkerPoolInherited = true
	subCfg.MCPConfigFiles = nil
	subCfg.ProjectMCPConfigFiles = nil
	subCfg.MCPInline = nil
	subCfg.spawn.sessionID = ""
	subCfg.spawn.parentDelegateID = ""
	subCfg.spawn.delegateController = s.delegateController
	subCfg.spawn.retirementController = s.retirementController.Load()
	subCfg.spawn.delegateRootSessionID = s.delegateRootSessionID
	subCfg.spawn.owningDelegateID = ""
	subCfg.spawn.subscriberCount = subscriberCount
	subCfg.spawn.forwardJobEvent = nil
	subCfg.spawn.parentWatchGranted = false
	if frozen != nil {
		subCfg.spawn.rolePromptOverride = ""
		subCfg.spawn.activatedSkillNames = nil
		subCfg.spawn.activatedSkillBodies = nil
		subCfg.spawn.frozenSkillMetadata = nil
		subCfg.spawn.allowedToolNames = nil
		subCfg.spawn.deniedToolNames = nil
		subCfg.spawn.communicateOutputSchema = nil
		subCfg.spawn.isolation = frozen.Isolation
		subCfg.spawn.delegationAllowance = frozen.DelegationAllowance
	}
	subCfg.spawn.parentSessionID = s.id
	subCfg.spawn.subagentTask = task
	subCfg.spawn.inheritedContext = inheritedContext
	subCfg.spawn.depth = depth + 1
	subCfg.spawn.parentSteer = s.steerWithProvenance
	subCfg.spawn.parentSystemNotification = s.routeSystemNotification
	if subCfg.ShareTasksWithChildren {
		ownerSessionID := parentCfg.spawn.sharedTaskStoreOwnerSessionID
		sharedStore := s.getOrCreateTaskStore()
		if frozen != nil {
			ownerSessionID = frozen.SharedTaskStoreOwnerSessionID
			var err error
			sharedStore, err = s.resolveStableSharedTaskStore(ownerSessionID)
			if err != nil {
				return nil, err
			}
		} else if ownerSessionID == "" {
			ownerSessionID = s.id
		}
		subCfg.spawn.sharedTaskStore = sharedStore
		subCfg.spawn.sharedTaskStoreOwnerSessionID = ownerSessionID
	} else {
		subCfg.spawn.sharedTaskStore = nil
		subCfg.spawn.sharedTaskStoreOwnerSessionID = ""
	}
	s.applyCallerContext(ctx, &subCfg)
	childCanDelegate := subCfg.spawn.delegationAllowance > 0
	if schema, ok := ctx.Value(ctxCommunicateOutputSchema).(map[string]any); ok && len(schema) > 0 {
		subCfg.spawn.communicateOutputSchema = schema
	}
	if frozen == nil {
		if maxTurns > 0 {
			subCfg.MaxTurns = maxTurns
		} else {
			subCfg.MaxTurns = 500
		}
		if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
			subCfg.ReasoningEffort = reasoningEffort
		}
	}
	canonicalGrantTools := s.canonicalizeToolNames(grantTools)

	agentName, rolePrompt := s.applyChildRole(&subCfg, agent, frozen, childCanDelegate)
	requestedAgentType := agentType
	if frozen != nil {
		requestedAgentType = frozen.AgentType
	}
	subCfg.spawn.agentType = subagentHookAgentType(requestedAgentType, agentName)
	if err := s.applyChildSkillPreloads(ctx, &subCfg, agent, frozen); err != nil {
		return nil, err
	}

	allTools, allowedTools, deniedTools, err := s.applyChildToolPolicy(&subCfg, agent, frozen, childCanDelegate, canonicalGrantTools)
	if err != nil {
		return nil, err
	}
	// Resolve inherited ToolMode/CodeMode after computing the child's final
	// effective tool policy/ceiling: when run_code is excluded, fall back to
	// direct so authorized direct tools stay callable.
	parentHasRunCode := s.reg != nil && s.reg.Get("run_code") != nil
	childDropsRunCode := slices.Contains(subCfg.spawn.deniedToolNames, "run_code")
	if frozen != nil {
		childDropsRunCode = childDropsRunCode || (parentHasRunCode && !slices.Contains(subCfg.spawn.toolNameCeiling, "run_code"))
	} else if !allTools {
		if len(allowedTools) > 0 && !slices.Contains(allowedTools, "run_code") {
			childDropsRunCode = true
		} else if slices.Contains(deniedTools, "run_code") {
			childDropsRunCode = true
		}
	}
	roleName := ""
	if agent != nil {
		roleName = agent.Name
	}
	applyChildCodeToolMode(&subCfg.CodeMode, &subCfg.ToolMode, childDropsRunCode, roleName)

	subEnv, ownsFreshEnv, hasPreparedEnv, err := s.prepareChildEnvironment(ctx, workingDir, subCfg.spawn.sessionID, allTools, allowedTools, frozen)
	if err != nil {
		return nil, err
	}

	if schema := subCfg.spawn.communicateOutputSchema; len(schema) > 0 {
		var err error
		subProfile, err = provider.WithCommunicateOutputSchema(subProfile, schema)
		if err != nil {
			return nil, err
		}
	}

	// Each child gets its own client when a factory is injected (the fuzz
	// harness's per-child adapter seam); production leaves it nil and shares the
	// parent's client.
	childClient := s.client
	if factory := parentCfg.testOnly.childClientFactory; factory != nil {
		childClient = factory()
	}
	var subSess *Session
	if fault := s.subagentPrepareFault("new_session"); fault != nil {
		err = fault
	} else {
		subSess, err = NewSession(childClient, subProfile, subEnv, subCfg)
	}
	if err != nil {
		// A fresh environment that failed before session adoption never reaches the
		// session cleanup path, so dispose every scratch it provisioned: the
		// sandbox-owned one AND the one an unsandboxed environment mints on its
		// first command, which the construction above reaches through its own git
		// snapshot. The child never existed, so its named scratch goes too
		// rather than waiting for the root's archive. A prepared environment
		// belongs to whoever prepared it.
		if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok && ownsFreshEnv && !hasPreparedEnv {
			_ = local.DisposeSessionScratch()
		}
		return nil, err
	}
	// The child owns a fresh env iff we re-rooted to a lane and/or enforced a
	// per-delegate sandbox; otherwise subEnv is the shared parent env.
	subSess.recordEnvironmentOwnership(subEnv, ownsFreshEnv)
	disposeUnadopted := func() {
		disposeUnadoptedSubagentSession(subSess)
	}
	if err := subSess.mintBootGeneration(); err != nil {
		disposeUnadopted()
		return nil, fmt.Errorf("child boot generation: %w", err)
	}
	if len(canonicalGrantTools) > 0 {
		var missing []string
		for _, toolName := range canonicalGrantTools {
			if subSess.reg.Get(toolName) == nil {
				missing = append(missing, toolName)
			}
		}
		if len(missing) > 0 {
			disposeUnadopted()
			return nil, fmt.Errorf("cannot grant tool(s) to spawned subagent: %s", strings.Join(missing, ", "))
		}
	}

	if err := s.seedChildTasks(subSess, agent, frozen, parentTasks, subCfg.spawn.sharedTaskStore); err != nil {
		disposeUnadopted()
		return nil, err
	}

	now := s.sclock().Now()
	nudgeEnabled := subagentNeedsCommunicateNudge(agent)
	if frozen != nil {
		nudgeEnabled = frozen.Config.AgentName == "subagent"
	}
	sub := &subagent{
		id:           subSess.id,
		sess:         subSess,
		running:      true,
		status:       SubagentRunning,
		done:         make(chan struct{}),
		nudgeEnabled: nudgeEnabled,
		agentType:    agentType,
		createdAt:    now,
		startedAt:    now,
	}
	if frozen != nil {
		descriptor := cloneDelegateStartDescriptor(*frozen)
		sub.stableDescriptor = &descriptor
	}

	// Drive-down wake (spec §3): a child's notify must reach its parent, which
	// drives the child's own drain loop for a notification turn. This is the
	// parent-side analog of serve.go's SetNotifyFunc on the root — the child's
	// jm.wake (= subSess.notify) fires whenever the child arms a job notification
	// (enqueueJobNotificationAndNotify), so the parent learns of undelivered
	// attention on an idle child and drives it. The drive is launched only when
	// the child is live and idle (driveSubagentNotificationTurn's guard) and not
	// stop-gated (a deliberately stopped child is never resurrected by a wake for
	// pre-stop attention — spec §3 stop-gating).
	subSess.SetNotifyFunc(func() { s.driveChildIfNotStopGated(sub) })

	// Subagent execution must outlive the parent tool-call context.
	// The parent may stop waiting, finish its input, or time out while the
	// child keeps running. Child cancellation is handled by subSess.Close(),
	// including when the parent session closes. The per-run context lets
	// parent stops interrupt this run without destroying the child session.
	runCtx, runCancel := context.WithCancel(s.sessionCtx)
	sub.mu.Lock()
	sub.cancel = runCancel
	sub.cancelRequested = false
	sub.mu.Unlock()
	prepared := &preparedSubagentRun{
		sub:                sub,
		input:              task,
		runCtx:             runCtx,
		runCancel:          runCancel,
		parentSessionID:    subCfg.spawn.parentSessionID,
		originToolCallID:   subCfg.spawn.parentToolCallID,
		originItemID:       subCfg.spawn.parentItemID,
		task:               task,
		agentType:          agentType,
		requestedModel:     selection.requestedModel,
		resolvedAgentName:  agentName,
		reasoningEffort:    reasoningEffort,
		frozenRolePrompt:   rolePrompt,
		frozenToolNames:    frozenSubagentToolNames(allTools, allowedTools, deniedTools),
		frozenSkillNames:   append([]string(nil), subCfg.spawn.activatedSkillNames...),
		frozenSkillBodies:  append([]string(nil), subCfg.spawn.activatedSkillBodies...),
		workingDir:         subEnv.WorkingDirectory(),
		localEnvPolicy:     localEnvPolicyName(subEnv),
		sandboxSnapshot:    sandboxSnapshotFromEnv(subEnv),
		isolation:          subCfg.spawn.isolation,
		resultSchema:       cloneMap(subCfg.spawn.communicateOutputSchema),
		explicitToolGrants: append([]string(nil), canonicalGrantTools...),
	}
	if frozen != nil {
		prepared.task = frozen.Task
		prepared.agentType = frozen.AgentType
		prepared.requestedModel = frozen.RequestedModel
		prepared.resolvedAgentName = frozen.Config.AgentName
		prepared.reasoningEffort = frozen.Config.ReasoningEffort
		prepared.frozenRolePrompt = frozen.FrozenRolePrompt
		prepared.frozenToolNames = append([]string(nil), frozen.ToolNameCeiling...)
		prepared.frozenSkillNames = append([]string(nil), frozen.FrozenSkillNames...)
		prepared.frozenSkillBodies = append([]string(nil), frozen.FrozenSkillBodies...)
		prepared.workingDir = frozen.WorkingDir
		prepared.localEnvPolicy = frozen.LocalEnvPolicy
		prepared.isolation = frozen.Isolation
		prepared.resultSchema = cloneMap(subCfg.spawn.communicateOutputSchema)
	} else if agent != nil && len(agent.Tasks) > 0 {
		if current, ok := subSess.getOrCreateTaskStore().CurrentInProgress(); ok {
			prepared.frozenTaskPrompt = current.Prompt
		}
	}
	return prepared, nil
}

// applyCallerContext folds what the delegating tool call carries on its context
// (origin ids, the delegate lineage, isolation, the granted allowance, the
// parent watch) into the child's spawn configuration.
func (s *Session) applyCallerContext(ctx context.Context, subCfg *SessionConfig) {
	if callID, ok := ctx.Value(ctxToolCallID).(string); ok {
		subCfg.spawn.parentToolCallID = callID
	}
	if itemID, ok := ctx.Value(ctxToolItemID).(string); ok {
		subCfg.spawn.parentItemID = itemID
	}
	if delegateID, ok := ctx.Value(ctxParentDelegateID).(string); ok {
		subCfg.spawn.parentDelegateID = delegateID
		subCfg.spawn.owningDelegateID = delegateID
		if s.jobManager != nil {
			subCfg.spawn.forwardJobEvent = s.jobManager.forwardEvent
		}
	}
	if childSessionID, ok := ctx.Value(delegateChildSessionIDContextKey{}).(string); ok {
		subCfg.spawn.sessionID = childSessionID
	}
	if isolation, ok := ctx.Value(ctxIsolation).(string); ok {
		subCfg.spawn.isolation = isolation
	}
	// The granted delegation_allowance (validated by createDelegate against this
	// session's own allowance) shapes the child's grant capability. The delegate
	// path always sets it (0 = leaf); other spawn paths leave it at the inherited
	// default.
	if grantedAllowance, ok := ctx.Value(ctxDelegationAllowance).(int); ok {
		subCfg.spawn.delegationAllowance = grantedAllowance
	}
	if watchParent, ok := ctx.Value(ctxWatchParent).(bool); ok && watchParent {
		subCfg.spawn.parentWatchGranted = true
	}
}

// applyChildRole picks the child's agent name and role prompt, and sets the
// role prompt override when the role does not come from the built-in default.
func (s *Session) applyChildRole(subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor, childCanDelegate bool) (string, string) {
	// Determine agent name and role prompt for the subagent.
	// Named agents use their own SystemPrompt; unnamed agents get the "subagent" persona.
	var agentName string
	var rolePrompt string
	if frozen != nil {
		agentName = frozen.Config.AgentName
		rolePrompt = frozen.FrozenRolePrompt
	} else if agent != nil && strings.TrimSpace(agent.SystemPrompt) != "" {
		agentName = agent.Name
		rolePrompt = agent.SystemPrompt
	} else if agent == nil && childCanDelegate {
		agentName = "subagent"
		rolePrompt = defaultDelegatingSubagentInstructions
	} else if subagentAgent, ok := s.pluginAgents["subagent"]; ok {
		agentName = "subagent"
		rolePrompt = subagentAgent.SystemPrompt
	} else {
		agentName = "subagent"
		rolePrompt = defaultSubagentInstructions
	}
	subCfg.AgentName = agentName // ensure subagent gets its own tasks, not parent's

	if frozen != nil {
		subCfg.spawn.rolePromptOverride = rolePrompt
	} else if (agent != nil && strings.TrimSpace(agent.SystemPrompt) != "" && agent.PluginName != "builtin") ||
		(agent == nil && childCanDelegate) {
		subCfg.spawn.rolePromptOverride = rolePrompt
	}
	return agentName, rolePrompt
}

// applyChildSkillPreloads sets the skills preloaded into the child's permanent
// prompt: the descriptor's saved ones on a restore, the role's own on a fresh
// spawn.
func (s *Session) applyChildSkillPreloads(ctx context.Context, subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor) error {
	if frozen != nil {
		// Frozen restoration uses the saved names/bodies exactly — never a
		// disk reload of legacy frozen bytes. The typed metadata is optional:
		// a legacy descriptor without it keeps unknown provenance.
		bodies, err := restoreFrozenSkillBodies(frozen.FrozenSkillNames, frozen.FrozenSkillBodies)
		if err != nil {
			return err
		}
		subCfg.spawn.activatedSkillNames = append([]string(nil), frozen.FrozenSkillNames...)
		subCfg.spawn.activatedSkillBodies = bodies
		subCfg.spawn.frozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), frozen.FrozenSkillMetadata...)
	} else if agent != nil && len(agent.Skills) > 0 {
		// A delegate parent's preload slices are shared with this spawn by the
		// struct copy above. Clone them before appending so concurrent sibling
		// spawns cannot write through the same spare capacity.
		subCfg.spawn.activatedSkillNames = append([]string(nil), subCfg.spawn.activatedSkillNames...)
		subCfg.spawn.activatedSkillBodies = append([]string(nil), subCfg.spawn.activatedSkillBodies...)
		subCfg.spawn.frozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), subCfg.spawn.frozenSkillMetadata...)
		for _, skillName := range agent.Skills {
			// Fresh role preloads use the shared loader/renderer: the
			// permanent prompt carries the complete rendered document, and
			// the typed preload metadata freezes its provenance for the
			// delegate's lifetime.
			invocationID, err := s.mintSkillOperationID()
			if err != nil {
				// Persisting the operation identity is not a skill-resolution
				// failure: continuing here starts the delegate WITHOUT the
				// configured role preloads, silently, so the parent must see it.
				return fmt.Errorf("persisting the skill operation identity for role preload %q: %w", skillName, err)
			}
			batch, err := s.prepareSkillActivations(ctx, []skillInvocation{{
				Name: skillName, Route: "role_preload",
				InvocationID: invocationID, AtomicGroupID: invocationID,
			}})
			if fault := s.subagentPrepareFault("skill_resolve"); fault != nil {
				err = fault
			}
			if err != nil || len(batch.Items) == 0 {
				continue
			}
			item := batch.Items[0]
			if strings.TrimSpace(item.Rendered.Content) != "" {
				subCfg.spawn.activatedSkillNames = append(subCfg.spawn.activatedSkillNames, item.Loaded.Descriptor.CatalogName)
				subCfg.spawn.activatedSkillBodies = append(subCfg.spawn.activatedSkillBodies, item.Rendered.Content)
				subCfg.spawn.frozenSkillMetadata = append(subCfg.spawn.frozenSkillMetadata, frozenPreloadRecord(item))
			}
		}
	}
	return nil
}

// applyChildToolPolicy resolves the child's tool ceiling, including explicit
// grants, and records it in the child's spawn configuration.
func (s *Session) applyChildToolPolicy(subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor, childCanDelegate bool, canonicalGrantTools []string) (bool, []string, []string, error) {
	var allTools bool
	var allowedTools, deniedTools []string
	if frozen != nil {
		// The ceiling was captured at creation, when baseSubagentToolPolicy had
		// already added the intrinsic tools, so a restore honors it instead of
		// re-applying the current policy: the frozen ceiling is authoritative,
		// and a descriptor written before an intrinsic tool existed keeps that
		// older set by design (widening it here is what the session-init ceiling
		// comment forbids). Fresh spawns carry every intrinsic tool.
		allowedTools = append([]string(nil), frozen.ToolNameCeiling...)
		// The reachability half travels SEPARATELY, exactly as cold restore hands
		// it over. It is a fact about the workspace the ceiling was computed in,
		// not about the role, and it can have stopped being true — an operator
		// adding the CLI-only server to the project or global config makes the
		// tool discoverable. But the authority on "the child can register it now"
		// is the CHILD's registry, so NewSession applies effectiveChildToolCeiling
		// against its own registrations before it caches tools. Re-admitting here
		// from the PARENT's registry answers a different question: the parent
		// holds tools the child cannot construct, so a name would enter the
		// child's ceiling on the parent's evidence and then be unavailable.
		//
		// Role denials are untouched. They were never in the reachability list,
		// and a name the role forbids is in no registry, so neither path admits
		// it.
		subCfg.spawn.toolNameCeiling = allowedTools
		subCfg.spawn.ceilingReachabilityExcluded = append([]string(nil), frozen.CeilingReachabilityExcluded...)
	} else {
		// The policy follows the CHILD's granted allowance, not this session's:
		// a leaf loses the delegation tools it cannot use, while the intrinsic
		// job tools stay — they act on the leaf's own jobs, not the parent's.
		allTools, allowedTools, deniedTools = baseSubagentToolPolicy(agent, childCanDelegate)
	}
	if frozen == nil && len(canonicalGrantTools) > 0 {
		currentTools := s.reg.RegisteredNames()
		for _, toolName := range canonicalGrantTools {
			if isProtectedGrantTool(toolName) {
				return false, nil, nil, fmt.Errorf("%s is root-only or coordinator-only and cannot be granted to subagents", toolName)
			}
			if isRootOnlySubagentTool(toolName) {
				return false, nil, nil, fmt.Errorf("cannot grant tool %q via grant_tools: delegation tools are enabled by the delegate tool's delegation_allowance parameter, not grant_tools", toolName)
			}
			baseHasTool := allTools ||
				hasString(allowedTools, toolName) ||
				(len(allowedTools) == 0 && !hasString(deniedTools, toolName))
			if baseHasTool {
				continue
			}
			if !currentTools[toolName] {
				return false, nil, nil, fmt.Errorf("cannot grant tool %q: it is not currently callable in this session", toolName)
			}
			if len(allowedTools) > 0 {
				allowedTools = appendUniqueStrings(allowedTools, toolName)
			}
		}
	}
	if frozen == nil && !allTools {
		allowedTools = ensureRecoveryReader(allowedTools, s.reg)
	}

	if frozen != nil {
		// The descriptor's ceiling was captured from the effective parent registry
		// before CommitStart. NewSession intersects it with the complete registry the
		// child can build, including intrinsic recovery tools, before caching tools.
	} else if allTools {
		// Leave the registry unrestricted for explicit all-tools agents.
	} else if len(allowedTools) > 0 {
		subCfg.spawn.allowedToolNames = append([]string(nil), allowedTools...)
	} else {
		subCfg.spawn.deniedToolNames = append([]string(nil), deniedTools...)
	}
	// Frozen descriptors remember old allowances, never a live parent's revoked
	// native capability. Apply this on all construction paths, even all-tools.
	subCfg.spawn.deniedToolNames = appendUniqueStrings(subCfg.spawn.deniedToolNames, s.unavailableMemoryToolNames()...)
	return allTools, allowedTools, deniedTools, nil
}

// prepareChildEnvironment returns the environment the child runs on: the one
// the caller prepared, or a fresh one. A restore checks that it matches the
// committed descriptor.
func (s *Session) prepareChildEnvironment(ctx context.Context, workingDir, sessionID string, allTools bool, allowedTools []string, frozen *delegatestore.Descriptor) (execenv.ExecutionEnvironment, bool, bool, error) {
	var reqSandbox *sandbox.SandboxPolicy
	if v, ok := ctx.Value(ctxDelegateSandboxPolicy).(*sandbox.SandboxPolicy); ok {
		reqSandbox = v
	}
	if reqSandbox == nil && subagentToolScopeIsReadOnly(allTools, allowedTools) {
		var sandboxErr error
		reqSandbox, sandboxErr = s.readOnlyDelegateSandbox()
		if sandboxErr != nil {
			return nil, false, false, fmt.Errorf("read-only delegate sandbox: %w", sandboxErr)
		}
	}
	preparedEnv, hasPreparedEnv := ctx.Value(delegatePreparedEnvironmentContextKey{}).(delegatePreparedEnvironment)
	subEnv := preparedEnv.env
	ownsFreshEnv := preparedEnv.ownsFresh
	if !hasPreparedEnv {
		var err error
		subEnv, ownsFreshEnv, err = s.prepareSubagentEnvironmentFor(workingDir, reqSandbox, sessionID)
		if err != nil {
			return nil, false, false, err
		}
	}
	if frozen != nil {
		if subEnv == nil || subEnv.WorkingDirectory() != frozen.WorkingDir || localEnvPolicyName(subEnv) != frozen.LocalEnvPolicy || !frozenDelegateSandboxMatches(subEnv, frozen.Sandbox) {
			actualWorkingDir := ""
			if subEnv != nil {
				actualWorkingDir = subEnv.WorkingDirectory()
			}
			return nil, false, false, fmt.Errorf("committed delegate environment is unavailable: cwd %q/%q policy %q/%q", actualWorkingDir, frozen.WorkingDir, localEnvPolicyName(subEnv), frozen.LocalEnvPolicy)
		}
	}
	return subEnv, ownsFreshEnv, hasPreparedEnv, nil
}

// seedChildTasks populates the child's task list from its role's templates and
// the parent's tasks, then queues the child's first plan announcement.
func (s *Session) seedChildTasks(subSess *Session, agent *plugin.Agent, frozen *delegatestore.Descriptor, parentTasks []taskpkg.TaskTemplate, sharedTaskStore *taskpkg.TaskStore) error {
	// Populate default tasks from agent definition + parent tasks.
	var defaultTasks []taskpkg.TaskTemplate
	if frozen != nil {
		defaultTasks = append(defaultTasks, frozen.TaskTemplates...)
	} else if agent != nil {
		defaultTasks = agent.Tasks
	}
	if len(defaultTasks) > 0 {
		subStore := subSess.getOrCreateTaskStore()
		populateErr := subStore.MutateAndPublish(func(epoch, revision uint64) error {
			err := subStore.PopulateFromTemplates(defaultTasks, parentTasks)
			if fault := s.subagentPrepareFault("task_populate"); fault != nil {
				err = fault
			}
			if err != nil {
				return err
			}
			summary := taskpkg.Summarize(subStore.View())
			subSess.emit(taskUpdatedData(summary, subSess.taskStoreOwnerSessionID(), epoch, revision))
			return nil
		})
		if err := populateErr; err != nil {
			// Non-fatal: surface as a warning so the spawn still proceeds but the
			// failure is observable instead of silently swallowed.
			s.emit(warningDataFromError("failed to populate subagent tasks from templates", err))
		}
		// A shared store is the parent's list, not this child's plan. Announcing
		// it would push every parent step and prompt into a leaf delegate's
		// first request, so that mode keeps its single current-task reminder.
		if sharedTaskStore == nil {
			if err := steerDelegatePlan(subSess, subStore); err != nil {
				return err
			}
		} else if current, ok := subStore.CurrentInProgress(); ok {
			if err := subSess.steerKind(formatCurrentTaskSteering(current, subSess.canInstructTool("task_list")), events.SteeringKindCurrentTask); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Session) noteParentJobActivity(phase string) {
	if s == nil {
		return
	}
	if reports := s.parentReports.Load(); reports != nil {
		reports.activity(phase)
	}
}

// noteParentJobIntent reports the open generation's newest stated tool-call
// intent to the child's own delegate row, or the explicit clear an execution
// start states. Plain phase reports never touch this channel.
func (s *Session) noteParentJobIntent(intent string) {
	if s == nil {
		return
	}
	if reports := s.parentReports.Load(); reports != nil {
		reports.intent(intent)
	}
}

// markSalvagedTurnPersisted records that Component 3 settlement just appended
// a salvaged assistant turn to this session's transcript, stamping the round
// it happened in (totalRounds). Called only from persistSalvagedTurn, on the
// success path, so it can never stamp a draft that never actually reached
// the transcript. Overwritten on every subsequent salvage — see
// hasSalvageFromFinalRound for why the round stamp matters.
func (s *Session) markSalvagedTurnPersisted() {
	s.mu.Lock()
	s.salvagedTurnRound = s.totalRounds
	s.mu.Unlock()
}

// hasSalvageFromFinalRound reports whether this session's transcript holds a
// Component 3 salvaged turn from the LAST round the session ever ran — the
// round whose failure actually ended it, not some earlier settlement the
// session ran past on its way to a later, unrelated failure. A delegating
// parent calls this on a failed child's session at finalize time to decide
// whether the failed delegate result should point at resuming the draft
// (delegate_send).
//
// The round scope matters: a session can salvage a transient stall on round
// 2, run several more rounds, and finally die of context length on round 8 —
// a class Component 3 deliberately excludes from salvage/steering, because
// appending more input to an already-overflowing history makes it worse.
// Recommending delegate_send off the stale round-2 salvage would defeat that
// exclusion by a side door. Comparing salvagedTurnRound to the CURRENT
// totalRounds (read after the child has fully stopped, so both are stable)
// is exact: equal means nothing ran after the salvage, so it explains why
// the session stopped; unequal means the salvage is stale.
func (s *Session) hasSalvageFromFinalRound() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.salvagedTurnRound != 0 && s.salvagedTurnRound == s.totalRounds
}

// trySetDisposeGate arms the dispose gate on a quiescent retained child, but only
// after re-verifying under sub.mu that no run or drive turn is live. It returns
// false (gate NOT set) when the child is running or driving — a drive/resume that
// raced the dispose op wins, and the caller must refuse the dispose. On success
// the child is frozen: driveSubagentNotificationTurn and the retained delegate_send
// path refuse until clearDisposeGate reverses it.
func (a *subagent) trySetDisposeGate() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running || a.driving || a.finalizing || a.disposeGated {
		return false
	}
	a.disposeGated = true
	return true
}

// clearDisposeGate reverses trySetDisposeGate. The dispose op calls it on every
// pre-eviction refusal/failure exit so a child that survives disposal is drivable
// and resumable again.
func (a *subagent) clearDisposeGate() {
	a.mu.Lock()
	a.disposeGated = false
	a.mu.Unlock()
}

// driveTurnTimeout bounds a single drive-down notification turn: a hung child
// turn is cancelled and its drive slot freed rather than pinned until parent
// close. A var so tests can shrink it.
var driveTurnTimeout = 5 * time.Minute

// driveRedriveMinInterval paces the post-turn re-drive: when attention remains
// after a drive turn, the next drive of the same child waits this long instead
// of launching immediately, so a child whose attention never drains cannot
// hot-loop its budget slot. A var so tests can shrink it.
var driveRedriveMinInterval = 1 * time.Second

// driveSubagentNotificationTurn launches ONE EntryNotification turn on a live,
// idle direct child whose own loop has undelivered attention (spec §3 drive-down:
// a parent never renders a non-owned job's notification; it runs the child whose
// own loop delivers). It is the parent-side analog of serve.go's notify→
// EntryNotification wake, but driven internally by the parent at its loop
// boundaries. NO delegate job record is minted and the child's terminal subagent
// record is left intact — this is the child processing its OWN notification queue
// (acceptNotificationInput drains it), not new tasked work or a delegate resume.
//
// Concurrency discipline (T11-T13): the live/idle guard reads sub.closed and
// sub.running under sub.mu; a child that is closing, mid-run, or already being
// driven is skipped so no run goroutine is launched on a torn-down or active
// child. The driving flag makes the launch idempotent — exactly one drive turn is
// in flight per child at a time (the EntryNotification drain loop self-services
// every queued notification within that single turn, so one launch suffices). No
// session or jobManager lock is held while ProcessInputKind runs.
// notificationDriveBlockedLocked reports whether the child is in a state
// that must refuse a notification drive: gone, closed, busy in a run or a
// drive, or gated against one. The caller holds a.mu; the nil-session term
// short-circuits before the committed-send check reads the session id.
func (a *subagent) notificationDriveBlockedLocked(s *Session) bool {
	return a.sess == nil || a.closed || a.running || a.driving || a.disposeGated || a.fatalRunGatedLocked() || a.finalizing || a.sess.sessionContext().Err() != nil || s.childCommittedSendStart(a.sess.id)
}

// driveSubagentNotificationTurn returns true when it launches a drive turn
// (a successful handoff) and false when the live/idle guard skips the child
// (closed, mid-run, or already being driven). The caller uses the handoff result
// to settle the parent's forwarded drive signal (spec §3 settle).
//
// The turn is an admitted INPUT on the resident runtime, not a delegate
// generation, so no delegate lease rides its context. That is the documented
// exception in docs/subagent-management/11-delegate-resource-model.md
// ("Notification drives are input turns", issue #6797): the controller has no
// generation to admit a notification drive into, and its bounds are the runtime
// input claim, the one tree-wide drive counter the root mints and every
// descendant inherits, the drive's hung-turn bound, the stop that cancels it,
// and the unleased watch-notice split that keeps watch notices out of it (the
// turn credits no attention row, because only a leased generation commits a
// presentation).
func (s *Session) driveSubagentNotificationTurn(sub *subagent) bool {
	if sub == nil {
		return false
	}
	release, err := s.beginRetirementMutation("delegate_drive")
	if err != nil {
		return false
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()
	// The busy/gated guard runs before the lane revalidation so a closed or
	// gated child never pays the revalidation's git work — and never
	// re-locks a lane a concurrent disposer just unlocked. The revalidation
	// below runs without the guard held, so the guard is re-checked after it
	// for the claim window.
	sub.mu.Lock()
	blocked := sub.notificationDriveBlockedLocked(s)
	sub.mu.Unlock()
	if blocked {
		return false
	}
	if !s.validateDrivenDelegateLane(sub) {
		s.recordDrainAbandonedChildOnLaneRefusal(sub, "its lane failed revalidation before a notification turn")
		return false
	}
	// Admit the drive's turn on the child runtime before marking it driving:
	// admission and a runtime reclamation's claim decide under one controller
	// lock, so either the reclamation already holds the runtime and the drive
	// does not launch, or the turn counts as in flight and no reclamation can
	// select the runtime (claimableRuntimeSubtreeLocked).
	sub.mu.Lock()
	admittedSess := sub.sess
	sub.mu.Unlock()
	if admittedSess == nil || !admittedSess.admitIdleRuntimeInput() {
		return false
	}
	inputHandedOff := false
	defer func() {
		if !inputHandedOff {
			admittedSess.inputsInFlight.Add(-1)
		}
	}()
	sub.mu.Lock()
	if sub.notificationDriveBlockedLocked(s) || sub.sess != admittedSess {
		sub.mu.Unlock()
		return false
	}
	// Reserve a drive-budget slot for the drive turn: a drive launches a running
	// delegate turn (the child's EntryNotification render) and holds the slot for
	// its duration. Drive turns budget separately from spawns (driveCounter), so
	// notification maintenance never starves user fan-out. At capacity the drive
	// does not launch — return false, the not-launched signal the caller already
	// honors (no settle), so the child's durable ledger stays queued and the next
	// loop boundary retries (spec §3). A child call waiting out a usage limit
	// gives the slot back for the wait and takes one again to retry
	// (driveTurn), so waits that can last days never fill the budget.
	reserved, ok := s.reserveDriveSlot()
	if !ok {
		sub.mu.Unlock()
		return false
	}
	// The drive ctx is parented to the session's lifetime ctx (cancelled by
	// cancelFunc at the very start of close(), before child closes and before
	// sendersWG.Wait) — NOT to context.Background(): the drive goroutine holds
	// s.sendersWG, so a drive whose ctx nothing cancels on teardown parks
	// session Close until driveTurnTimeout (5m) whenever the child turn or the
	// paced re-drive wait below is blocked on something close cannot otherwise
	// reach (e.g. a frozen session clock: sclock().After never fires). Close
	// cancelling sessionCtx both interrupts the child's ProcessInputKind turn
	// and fires the driveCtx.Done() arm of the re-drive select, so sendersWG
	// drains promptly and the Close comment "already cancelled above" is true
	// again. The ctx is still independent of the LAUNCHING turn's ctx:
	// sessionCtx outlives every turn and dies only at Close. The timeout is
	// the driveTurn's hung-turn bound: a child turn waiting out a usage limit
	// inside its model call is not hung, so the bound pauses for the wait.
	// A Stop of the delegate reaches the drive through sub.driveCancel.
	driveCtx, driveCancel := context.WithCancel(s.sessionCtx)
	drive := startDriveTurn(s, sub.sess, reserved, driveTurnTimeout, driveCancel)
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		sub.mu.Unlock()
		drive.end()
		driveCancel()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	sub.driving = true
	sub.driveCancel = driveCancel
	childSess := sub.sess
	sub.mu.Unlock()
	if hook := s.cfg.testOnly.driveLaunching; hook != nil {
		hook()
	}

	launched = true
	inputHandedOff = true
	go func() {
		defer release()
		defer childSess.inputsInFlight.Add(-1)
		defer s.sendersWG.Done()
		defer driveCancel()
		// The re-check defer is registered BEFORE drive.end so LIFO runs
		// the release first: the paced re-drive wait below holds no slot, and
		// the re-drive can claim one even at drive budget 1.
		defer func() {
			if releaseDriveGuard(sub) {
				s.redriveLiveChild(childSess.id)
			}
			s.redriveChildIfAttentionRemains(driveCtx, sub, childSess)
		}()
		defer drive.end()
		// No lease on this ctx by design (see the function comment and #6797).
		// The unleased predicate this turn sees is what withholds watch
		// notices and defers them to a leased generation; the turn itself
		// credits no attention row.
		_, err := childSess.keepingReport(childSess.ProcessInputKind)(withDriveTurn(driveCtx, drive), "", nil, EntryNotification)
		// A Stop of the delegate (stopDrive) cancelled the turn: that is the
		// ordinary nonfatal end of a stopped run, so the work the delegate
		// owns is left alone.
		sub.mu.Lock()
		stopped := sub.driveStopped
		sub.driveCancel, sub.driveStopped = nil, false
		sub.mu.Unlock()
		if stopped {
			// A tool call already in flight when the Stop landed can have armed
			// a timer behind it. The turn arms no more, so this ends the last.
			childSess.endOwnTimers()
		}
		if err != nil && (!stopped || !errors.Is(err, context.Canceled)) {
			if cleanupErr := sub.gateFatalRun(err); cleanupErr != nil {
				childSess.emit(warningDataFromError("delegate owned-work cleanup incomplete", cleanupErr))
			}
			if stableDelegateChild(childSess) {
				s.reportFailedNotificationTurn(sub, err)
			}
		}
	}()
	return true
}

// redriveChildIfAttentionRemains is the post-turn re-drive check (spec §3): a
// notify that fired while driving==true was dropped at the live/idle guard, so
// a notification landing after the child's final in-turn peek would otherwise
// strand (the parent is idle and there is no autonomous poll). It runs AFTER
// sub.driving is cleared so the inner guard passes, and AFTER the drive slot
// is released so the wait holds no budget. It is idempotent and
// self-terminating: it re-drives only when real attention remains, each
// re-drive is a fresh goroutine, and it stops when
// peek==0 && !hasDrivableWatchSends. The re-drive is paced: it waits
// driveRedriveMinInterval (or drive cancel) before launching so a child whose
// attention never drains cannot hot-loop its budget slot.
func (s *Session) redriveChildIfAttentionRemains(driveCtx context.Context, sub *subagent, childSess *Session) {
	if sub == nil || childSess == nil {
		return
	}
	if sub.fatalRunGatedSnapshot() {
		return
	}
	if s.childStopGated(childSess.id) {
		return
	}
	if childSess.peekNotifications() > 0 || (childSess.jobManager != nil && childSess.jobManager.hasDrivableWatchSends()) {
		select {
		case <-s.sclock().After(driveRedriveMinInterval):
		case <-driveCtx.Done():
			return
		}
		if s.driveSubagentNotificationTurn(sub) {
			s.settleDrivenChildForwardedPendings(childSess.id)
		}
	}
}

func (a *subagent) gateFatalRun(err error) error {
	if a == nil || err == nil {
		return nil
	}
	byDisk := stoppedByDisk(err)
	a.mu.Lock()
	a.fatalRunGated, a.runBar = true, nil
	if byDisk {
		a.diskCuts++
	} else {
		a.diskCuts = 0
	}
	diskCuts := a.diskCuts
	a.mu.Unlock()
	if a.sess == nil {
		return nil
	}
	// The gate refuses every turn a timer could start, so an armed one would
	// hold the runtime without ever waking the delegate.
	a.sess.endOwnTimers()
	// A failed child turn must not leave owned managed work alive. Preserve the
	// retained run's error/state even if stopping races with a job-manager error.
	_, cleanupErr := a.sess.stopDelegateSubtreeAndWait(a.sess)
	// The bar comes last: the news that the stopped work leaves is a consequence
	// of the failure, not a new reason to run.
	if stableDelegateChild(a.sess) {
		bar := a.sess.delegateController.barDelegateRuns(a.sess.owningDelegateID, byDisk)
		a.mu.Lock()
		a.runBar = bar
		a.mu.Unlock()
		if byDisk {
			a.awaitDisk(bar, backoffDelay(diskCuts-1, jobNotificationRetryInitialDelay, diskRunRetryMaxDelay))
		}
	}
	return cleanupErr
}

func (a *subagent) gateFatalRunError(err error) error {
	if cleanupErr := a.gateFatalRun(err); cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("stop delegate-owned work: %w", cleanupErr))
	}
	return err
}

func (s *Session) subagentPrepareFault(point string) error {
	if hook := s.cfg.testOnly.subagentPrepareFault; hook != nil {
		return hook(point)
	}
	return nil
}

func resetSubagentForRunLocked(sub *subagent, cancel context.CancelFunc, startedAt time.Time) {
	sub.done = make(chan struct{})
	sub.running = true
	sub.finalizing = false
	sub.status = SubagentRunning
	sub.result = ""
	sub.err = nil
	sub.resultConsumed = false
	sub.endEmitted = false
	sub.runProvenance = nil
	sub.runStructured = nil
	sub.runStructuredCaptured = false
	// A hook stop belongs to the generation that raised it. A retained child
	// resumed by a later send whose hook allows completion must drain and
	// capture its report like any other run.
	sub.hookStopped = false
	sub.cancel = cancel
	sub.cancelRequested = false
	sub.userStopRequested = false
	sub.settlementClaimed = false
	sub.startedAt = startedAt
	sub.endedAt = nil
	sub.closed = false
	sub.closeTimedOut = false
	// The run drains the child's attention, so a refusal recorded on the guard
	// it takes over is no longer owed a re-drive.
	sub.attentionDriveRefused = false
}

// endWithoutRun ends a child whose first run failed to start with err. A new
// child counts as running from its construction on, and only the run it was
// built for ends that otherwise.
func (a *subagent) endWithoutRun(err error) {
	endedAt := a.sess.sclock().Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancel()
	a.running = false
	a.status = SubagentFailed
	a.err = err
	a.endedAt = &endedAt
	close(a.done)
}

func (s *Session) launchSubagentRun(runCtx context.Context, sub *subagent, runCancel context.CancelFunc, input string, inputProvenance *provenance.Causal) {
	// Resume runs should also be independent of the caller's wait context.
	go func() {
		defer s.sendersWG.Done()
		defer runCancel()
		if stopReason, stop := s.runSubagentStartHook(runCtx, sub, sub.agentTypeName()); stop {
			// continue:false stops Claude's processing after the hook runs, so the
			// child never starts: settle the run the way a finished one settles,
			// closing done and the generation exactly once.
			s.settleStoppedSubagentRun(runCtx, sub, stopReason)
			return
		}
		sub.run(runCtx, input, inputProvenance)
	}()
}

// agentTypeName reports the child's hook-visible agent type: the plugin-scoped
// catalog key for a plugin agent ("toolsmith:toolsmith"). The spawn config holds
// subagentHookAgentType's answer, which owns the never-empty fallback; this only
// reads it. sub.agentType is a different, older field that is empty for unnamed
// delegates, so it is not the answer here.
func (a *subagent) agentTypeName() string {
	if a == nil || a.sess == nil {
		return ""
	}
	a.sess.mu.Lock()
	name := a.sess.cfg.spawn.agentType
	a.sess.mu.Unlock()
	return name
}

// runSubagentStartHook fires the parent's SubagentStart hooks for one child run
// launch. additionalContext reaches the child as steering; a copy the child
// already holds, or one an earlier hook in this same launch already delivered,
// is not delivered twice. That is what makes an idle-attention drive (a launch
// on a child that already ran) a no-op when nothing was compacted away. A failed
// hook must not fail the spawn: its summarized warning goes to the operator and
// the run continues.
//
// SubagentStart has no decision control in Claude — its table lists it with
// SessionStart under "Context only ... no blocking or decision control" — so a
// decision:"block" from this event is correctly dropped. Only additionalContext
// and the universal fields (continue/stopReason, systemMessage, exit code) apply.
//
// A true stop means continue:false was honored: the caller must not launch the
// child. stopReason is the hook's reason, already delivered to the user here.
//
// The hook runs on the PARENT's runner — the parent owns the plugin set — but
// reads the CHILD's identity, which is the value a matcher targets.
func (s *Session) runSubagentStartHook(ctx context.Context, sub *subagent, agentType string) (stopReason string, stop bool) {
	if s.hookRunner == nil || sub == nil || sub.sess == nil {
		return "", false
	}
	// subagentHookAgentType owns the never-empty normalization, so the matcher
	// target and the agent_type input are byte-identical.
	agentType = subagentHookAgentType(agentType, "")
	in := s.hookInput(plugin.HookSubagentStart)
	in.AgentID = sub.sess.ID()
	in.AgentType = agentType
	res := s.hookRunner.RunSubagentStartFor(s.apiLogContext(ctx), in, agentType)
	delivered := make(map[string]bool, len(res.ModelContext))
	for _, m := range res.ModelContext {
		if delivered[m] || sub.sess.hookContextAlreadyPresent(m) {
			continue
		}
		delivered[m] = true
		if err := sub.sess.deliverHookContext(m); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: err.Error()})
		}
	}
	for _, m := range res.UserMessages {
		s.deliverHookUserMessage(m)
	}
	if !res.Stopped {
		return "", false
	}
	reason := s.hookStopText(res.StopReason, "SubagentStart hook stopped this run")
	s.deliverHookUserMessage(reason)
	return reason, true
}

// settleStoppedSubagentRun settles a child run that a SubagentStart hook's
// continue:false kept from launching. It hands the SAME finalize tail subagent.run
// uses (finalizeRun) the hook's reason as the run's result, so the two paths
// cannot drift: the attention re-arm, the announcements, the single done close,
// and the idle release all happen exactly as a completed run's do. The stop is an
// ordinary finish, not a failure — classifyRunEnd reads the nil error and the
// run's unset cancel flag as SubagentCompleted — so the parent's delegate result
// reads the hook's reason and the caller returns normally.
//
// The finish is hookStoppedFinish's, not subagent.stableDelegateFinish's: that
// builder reports the child's communicate state, which on a rerun would replace
// the stop reason with the previous run's reply, and which on a first launch
// settles a nil-error run with no report as a FAILED ended_without_report. The
// durable outcome and the local status must agree, so both say Completed.
func (s *Session) settleStoppedSubagentRun(ctx context.Context, sub *subagent, stopReason string) {
	if sub == nil || sub.sess == nil {
		return
	}
	lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	_, attentionRun := ctx.Value(delegateAttentionRunContextKey{}).(struct{})
	sub.finalizeRun(subagentFinalize{
		result:    stopReason,
		finish:    sub.hookStoppedFinish(stopReason, nil),
		lease:     lease,
		stableRun: stableRun,
		// An attention-triggered launch consumed its row before the hook could
		// stop it. Without this the unpresented-trigger recovery is skipped and
		// the report is neither presented nor left pending.
		attentionRun: attentionRun,
		// The launch never reached the model, so the row is unpresented even
		// though the run itself completed cleanly.
		attentionUnpresented: true,
	})
}

// hookContextAlreadyPresent reports whether the child's current history holds a
// hook-context steering turn with exactly this text. Claude re-injects a
// SubagentStart hook's context only when the child no longer carries an earlier
// copy, so a compaction that discarded the copy re-injects on the next launch
// with no extra durable state. The scan reads history under s.mu; delivery
// happens outside the lock, so hooks never run under it.
func (s *Session) hookContextAlreadyPresent(text string) bool {
	if s == nil || strings.TrimSpace(text) == "" {
		return false
	}
	wrapped := wrapHookContext(text)
	for _, turn := range s.hydrateResidentTurns(func(t schema.Turn) bool {
		return t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindHookContext
	}) {
		if turn.Message.Text() == wrapped {
			return true
		}
	}
	return false
}

func (s *Session) getSub(agentID string) *subagent {
	return s.subagents.get(agentID)
}

func (a *subagent) fatalRunGatedSnapshot() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fatalRunGatedLocked()
}

func (s *Session) childFatalRunGated(childSessionID string) bool {
	if s == nil || s.subagents == nil || childSessionID == "" {
		return false
	}
	sub := s.getSub(childSessionID)
	return sub != nil && sub.fatalRunGatedSnapshot()
}

// communicateNudge returns the message sent to a subagent that stops without
// calling the result tool. Sent at most once.
func communicateNudge(toolName string) string {
	return "You stopped without calling " + toolName + ". " +
		`If running work or a delegate will wake you and you have nothing to report, call ` + toolName + ` with next="log_quietly_and_end_turn" and a brief one-line wait note in content. ` +
		`For complete findings, a blocker, or a readiness line, call ` + toolName + ` with next="send_and_end_turn" and content. ` +
		"Your parent receives only the " + toolName + " message, not the rest of your turn."
}

// communicateUpdateNudge is the reminder for a subagent that sent its parent a
// non-terminal update (next="send_and_continue") and then ended its turn without a
// result. It must not repeat communicateNudge's false premise that the delegate
// never called communicate, and it must not read as a new caller instruction to
// report and stop: the bounded run's work is still allowed to execute, and an
// automatic retry authorizes no new work (#3734).
func communicateUpdateNudge(toolName string) string {
	return `You ended your turn after sending the parent an update with ` + toolName + ` next="send_and_continue". ` +
		"The parent received that update; it is not a result. " +
		delegateContinueAuthorized + `. If running work or a delegate will wake you and you have nothing to report, call ` + toolName + ` with next="log_quietly_and_end_turn" and a brief one-line wait note in content. ` +
		`For complete findings, a blocker, or a readiness line, call ` + toolName + ` with next="send_and_end_turn" and content. ` +
		"This is an automatic runtime reminder, not a new instruction from the parent, and it authorizes no new work."
}

// delegateContinueAuthorized is the one statement of the reminder's authority
// boundary, shared by both strings the delegate sees in the recovery turn.
const delegateContinueAuthorized = "Continue the work you were already authorized to do"

// delegateNudgeText selects the reminder for a delegate that ended its turn
// without a terminal result: the update-aware one when it already sent its
// parent a send_and_continue update, else the one for a delegate that never
// called the result tool.
func delegateNudgeText(toolName string, updated bool) string {
	if updated {
		return communicateUpdateNudge(toolName)
	}
	return communicateNudge(toolName)
}

// deliverCommunicateNudge sends the missing-report reminder. It is queued as a
// daemon steering turn, not as fresh user input, so the delegate's transcript
// and request identify it as runtime-authored rather than as something its
// caller said (#3734); the neutral continuation then starts the turn that reads
// it. If the session refuses the steer, the reminder is delivered directly so a
// missing report is still addressed.
func (a *subagent) deliverCommunicateNudge(ctx context.Context, inputProvenance *provenance.Causal) (string, error) {
	updated := a.sess.communicateUpdate()
	if hook := a.sess.cfg.testOnly.subagentNudgeSelected; hook != nil {
		hook(updated)
	}
	nudge := delegateNudgeText(a.sess.resultToolName(), updated)
	accepted, err := a.sess.trySteerEnqueue(wrapHookContext(nudge), nil, nil, "", events.SteeringKindDelegateNudge)
	if err != nil || !accepted {
		// The queue refused the steer. Record the reminder directly so recovery
		// still runs as a runtime entry, never as caller input.
		a.sess.appendSteeringTurn(wrapHookContext(nudge), events.SteeringKindDelegateNudge)
	}
	return a.sess.processRuntimeInput(ctx, a.followUpProvenance(inputProvenance))
}

func (a *subagent) run(ctx context.Context, input string, inputProvenance *provenance.Causal) {
	kind := EntryUserInput
	_, attentionRun := ctx.Value(delegateAttentionRunContextKey{}).(struct{})
	if attentionRun {
		kind = EntryDelegateAttention
	}
	// A generation the delegate's own job completion started continues a
	// delegate that has already stopped; the stop the hook reviewed is still
	// the one standing. This generation has a stop of its own only if it said
	// something, settled a report, or failed. The row is read before the first
	// request, the only window the latch holds it.
	attentionRow := ""
	reportBefore := false
	if attentionRun {
		attentionRow = a.sess.acceptedDelegateAttentionTriggerID()
		reportBefore = a.sess.hasSettledReport()
		a.sess.beginProseTracking()
	}
	lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	nudgeAvailable := true
	hookAvailable := true
	var res string
	var err error
	var restoreParentDriveNotify func()
	var finish delegateFinish
	var noActionClaim *delegateSettlementClaim
	var settlementErr error
	iteration := 0
	for {
		iteration++
		if observer := a.sess.cfg.testOnly.subagentRunIteration; observer != nil {
			observer(a, iteration)
		}
		runInput := func(inCtx context.Context, text string, images []ImageAttachment, inKind EntryKind) (string, error) {
			return a.sess.processInputKindWithProvenance(inCtx, text, images, inKind, inputProvenance)
		}
		if iteration > 1 {
			res, err = a.sess.keepingReport(runInput)(ctx, input, nil, kind)
		} else {
			res, err = runInput(ctx, input, nil, kind)
		}
		_, budgetExhausted := budgetExhaustionFromError(err)
		a.mu.Lock()
		cancelRequested := a.cancelRequested
		a.mu.Unlock()
		settlementMode := delegateSettlementModeForRun(err, cancelRequested)
		if stableRun && a.sess.delegateController != nil {
			boundary, boundaryErr := a.sess.delegateController.SupervisionBoundary(lease, settlementMode)
			if boundaryErr != nil && !errors.Is(boundaryErr, errDelegateTargetBusy) {
				err = errors.Join(err, boundaryErr)
			}
			switch boundary {
			case delegateSupervisionContinue:
				input = "Continue with the newly received steering before settling."
				kind = EntryContinuation
				continue
			case delegateSupervisionSuppress:
				cancelRequested = true
			}
		}
		var needsNudge bool
		if stableRun && a.sess.delegateController != nil {
			decision, decisionErr := a.sess.delegateController.completionDecision(lease)
			if decisionErr != nil {
				err = errors.Join(err, decisionErr)
				needsNudge = false
			} else {
				needsNudge = decision == delegateCompletionNeedsNudge
			}
		} else {
			needsNudge = !a.sess.communicatedUnblocked()
		}
		shouldNudge := nudgeAvailable && !cancelRequested &&
			!budgetExhausted &&
			a.nudgeEnabled &&
			needsNudge &&
			!a.sess.hookStoppedTheInput() &&
			(err == nil || errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted))
		deferStopHook := false
		if needsNudge && !cancelRequested && !budgetExhausted && !a.sess.hookStoppedTheInput() && err == nil && a.sess.quietlyYielded() {
			// An explicit quiet yield parks the generation until its owned work
			// wakes it. Both the report nudge and SubagentStop wait until the
			// drain and any required post-drain report nudge finish.
			outstanding, workErr := a.sess.subagentHasDrainableWork()
			if workErr != nil {
				err = workErr
				shouldNudge = false
			} else if outstanding {
				deferStopHook = true
				shouldNudge = false
			}
		}
		if shouldNudge {
			nudgeAvailable = false
			res, err = a.deliverCommunicateNudge(ctx, inputProvenance)
			_, budgetExhausted = budgetExhaustionFromError(err)
		}
		if !deferStopHook && hookAvailable && !cancelRequested && !budgetExhausted {
			if a.stopHookOwed(ctx, attentionRow, reportBefore, err) {
				hookAvailable = false
				res, err = a.runSubagentStopHook(ctx, res, err, a.followUpProvenance(inputProvenance))
			} else {
				// The drain that follows presents the completion and the model
				// can settle a report or speak on that turn, so the decision is
				// taken again in the post-drain branch.
				deferStopHook = true
			}
		}
		restoreParentDriveNotify = nil
		if a.hookStoppedRun() || a.sess.stopHookReplacedReplyNow() || a.sess.hookStoppedTheInput() {
			// A hook ended the run or vetoed its reply. drainForFinalization
			// would return the child's earlier communicated reply in place of
			// the hook's text. A hook-stopped input is excluded for a second
			// reason: the drain starts an EntryNotification turn, whose per-turn
			// reset clears the marker, and the stopped prompt then reaches the
			// model.
		} else if err == nil {
			res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
		}
		if stableRun && a.sess.delegateController != nil && nudgeAvailable && !cancelRequested && !budgetExhausted && a.nudgeEnabled &&
			!a.sess.hookStoppedTheInput() &&
			(err == nil || errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted)) {
			decision, decisionErr := a.sess.delegateController.completionDecision(lease)
			if decisionErr != nil {
				err = errors.Join(err, decisionErr)
			} else if decision == delegateCompletionNeedsNudge {
				nudgeAvailable = false
				if restoreParentDriveNotify != nil {
					a.sess.SetNotifyFunc(restoreParentDriveNotify)
					restoreParentDriveNotify = nil
				}
				a.mu.Lock()
				a.finalizing = false
				a.mu.Unlock()
				res, err = a.deliverCommunicateNudge(ctx, inputProvenance)
				_, budgetExhausted = budgetExhaustionFromError(err)
				a.mu.Lock()
				cancelRequested = cancelRequested || a.cancelRequested
				a.mu.Unlock()
				settlementMode = delegateSettlementModeForRun(err, cancelRequested)
				boundary, boundaryErr := a.sess.delegateController.SupervisionBoundary(lease, settlementMode)
				if boundaryErr != nil && !errors.Is(boundaryErr, errDelegateTargetBusy) {
					err = errors.Join(err, boundaryErr)
				}
				switch boundary {
				case delegateSupervisionContinue:
					input = "Continue with the newly received steering before settling."
					kind = EntryContinuation
					continue
				case delegateSupervisionSuppress:
					cancelRequested = true
				}
				if err == nil && !a.hookStoppedRun() && !a.sess.stopHookReplacedReplyNow() && !a.sess.hookStoppedTheInput() {
					res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
				}
			}
		}
		if deferStopHook && hookAvailable {
			a.mu.Lock()
			cancelRequested = cancelRequested || a.cancelRequested
			a.mu.Unlock()
			if stableRun && a.sess.delegateController != nil {
				settlementMode = delegateSettlementModeForRun(err, cancelRequested)
				boundary, boundaryErr := a.sess.delegateController.SupervisionBoundary(lease, settlementMode)
				if boundaryErr != nil && !errors.Is(boundaryErr, errDelegateTargetBusy) {
					err = errors.Join(err, boundaryErr)
				}
				switch boundary {
				case delegateSupervisionContinue:
					if restoreParentDriveNotify != nil {
						a.sess.SetNotifyFunc(restoreParentDriveNotify)
						restoreParentDriveNotify = nil
					}
					a.mu.Lock()
					a.finalizing = false
					a.mu.Unlock()
					input = "Continue with the newly received steering before settling."
					kind = EntryContinuation
					continue
				case delegateSupervisionSuppress:
					cancelRequested = true
				}
			}
			if !cancelRequested && !budgetExhausted && a.stopHookOwed(ctx, attentionRow, reportBefore, err) {
				hookAvailable = false
				if restoreParentDriveNotify != nil {
					a.sess.SetNotifyFunc(restoreParentDriveNotify)
					restoreParentDriveNotify = nil
				}
				a.mu.Lock()
				a.finalizing = false
				a.mu.Unlock()
				res, err = a.runSubagentStopHook(ctx, res, err, a.followUpProvenance(inputProvenance))
				if err == nil && !a.hookStoppedRun() && !a.sess.stopHookReplacedReplyNow() && !a.sess.hookStoppedTheInput() {
					res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
				}
			}
		}
		if observer := a.sess.cfg.testOnly.subagentBeforeSettlement; observer != nil {
			observer(a)
		}
		a.mu.Lock()
		cancelRequested = a.cancelRequested
		if stableRun && a.sess.delegateController != nil {
			a.settlementClaimed = true
		}
		a.mu.Unlock()
		if cancelRequested && err == nil {
			err = context.Canceled
		}
		settlementMode = delegateSettlementModeForRun(err, cancelRequested)
		if !stableRun || a.sess.delegateController == nil {
			if err != nil {
				err = a.gateFatalRunError(err)
			}
			finish = a.buildDelegateFinish(res, err)
			break
		}
		settlementClaim, continueRun, settleErr := a.sess.delegateController.BeginRunFinalization(lease, settlementMode, err)
		if settleErr != nil {
			if !errors.Is(settleErr, errDelegateTargetBusy) {
				err = errors.Join(err, settleErr)
			}
			if settlementMode == delegateSettlementTerminal {
				if delegateFatalRun(err) {
					err = a.gateFatalRunError(err)
				}
			} else if err != nil {
				err = a.gateFatalRunError(err)
			}
			finish = a.buildDelegateFinish(res, err)
			break
		}
		if continueRun {
			if restoreParentDriveNotify != nil {
				a.sess.SetNotifyFunc(restoreParentDriveNotify)
			}
			a.mu.Lock()
			a.finalizing = false
			a.settlementClaimed = false
			a.mu.Unlock()
			input = "Continue with the newly received steering before settling."
			kind = EntryContinuation
			continue
		}
		<-settlementClaim.ready
		attentionPlans, attentionErr := a.sess.delegateController.AttentionResolutionsForFinalization(settlementClaim)
		if executeErr := a.sess.executeDelegateMutationPlans(attentionPlans); attentionErr == nil {
			attentionErr = executeErr
		}
		if attentionErr != nil {
			err = errors.Join(err, attentionErr)
		}
		if settlementClaim.mode == delegateSettlementTerminal {
			if delegateFatalRun(err) {
				err = a.gateFatalRunError(err)
			}
			finish = a.buildDelegateFinish(res, err)
			break
		}
		if attentionErr != nil {
			if err != nil {
				err = a.gateFatalRunError(err)
			}
			finish = a.buildDelegateFinish(res, err)
			break
		}
		if err != nil {
			err = a.gateFatalRunError(err)
		}
		finish = a.buildDelegateFinish(res, err)
		decision, decisionErr := a.sess.delegateController.completionDecision(lease)
		if decisionErr != nil {
			err = errors.Join(err, decisionErr)
		} else if err == nil && decision == delegateCompletionFinishNoAction {
			prepared, prepareErr := a.sess.delegateController.prepareNoAction(settlementClaim, finish)
			if prepareErr != nil {
				err = errors.Join(err, prepareErr)
			} else if prepared {
				noActionClaim = settlementClaim
				break
			}
		}
		plans, settleErr := a.sess.delegateController.CompleteSettlement(settlementClaim, finish.packet)
		if executeErr := a.sess.executeDelegateMutationPlans(plans); settleErr == nil {
			settleErr = executeErr
		}
		settlementErr = settleErr
		// A journal that cannot take the result yet is not the run's failure:
		// the finish keeps the run's own outcome for the retry.
		if settleErr != nil && !a.sess.delegateController.finalizationRetryOwed(lease, settleErr) {
			if !errors.Is(settleErr, errDelegateTargetBusy) {
				err = errors.Join(err, settleErr)
			}
			if err != nil {
				err = a.gateFatalRunError(err)
			}
			finish = a.buildDelegateFinish(res, err)
		}
		break
	}
	a.finalizeRun(subagentFinalize{
		result:                   res,
		err:                      err,
		finish:                   finish,
		lease:                    lease,
		stableRun:                stableRun,
		attentionRun:             attentionRun,
		settlementErr:            settlementErr,
		noActionClaim:            noActionClaim,
		restoreParentDriveNotify: restoreParentDriveNotify,
		inputProvenance:          inputProvenance,
	})
}

// subagentFinalize is everything a finished child run hands to finalizeRun:
// what the run produced, how it ended, and which owner it ended under. A run
// that never called the model (a SubagentStart hook's continue:false) passes the
// same fields with the hook's reason as its result.
type subagentFinalize struct {
	result    string
	err       error
	finish    delegateFinish
	lease     delegateLease
	stableRun bool
	// attentionRun marks a run an attention row triggered, so its finalize tail
	// can reopen an unpresented report instead of leaving the consumed row
	// stranded.
	attentionRun bool
	// attentionUnpresented marks a run that consumed its attention row but never
	// reached the model (a hook stopped it), so the row is still unpresented
	// even though the run settled cleanly.
	attentionUnpresented bool
	// settlementErr is why the settlement ahead of the finish failed, when it
	// did.
	settlementErr            error
	noActionClaim            *delegateSettlementClaim
	restoreParentDriveNotify func()
	inputProvenance          *provenance.Causal
}

// finalizeRun is a child run's one finalize tail: process-local terminal state,
// the generation's finish, its announcements, the remaining-attention re-arm,
// done, and the idle release. subagent.run and the SubagentStart stop path both
// call it, so neither can drift from the other. a.mu is never held across
// FinishGeneration or the announcements.
func (a *subagent) finalizeRun(f subagentFinalize) {
	a.sess.mu.Lock()
	turns := a.sess.turns
	a.sess.mu.Unlock()

	runProvenance := a.followUpProvenance(f.inputProvenance)
	runStructured := a.sess.communicateStructured()
	finalizeTime := f.finish.endedAt
	if finalizeTime.IsZero() {
		finalizeTime = a.sess.sclock().Now()
	}
	a.mu.Lock()
	a.finalizing = true
	a.result = f.result
	a.err = f.err
	a.runProvenance = provenance.Clone(runProvenance)
	a.runStructured = runStructured
	a.runStructuredCaptured = true
	a.running = false
	a.turnsUsed = turns
	a.endedAt = &finalizeTime
	runEnd := classifyRunEnd(f.err, a.cancelRequested)
	a.status = runEnd.status
	if !stoppedByDisk(f.err) {
		a.diskCuts = 0
	}
	// The payload is non-nil exactly when the run published Exhausted
	// (classifier contract), so its presence alone is the overwrite decision.
	if runEnd.exhaustion != nil {
		a.err = runEnd.exhaustion
	}
	done := a.done
	a.endEmitted = true
	userStopped := a.userStopRequested
	a.mu.Unlock()
	if hook := a.sess.cfg.testOnly.subagentAfterFinalStatePublish; hook != nil {
		hook(a)
	}
	if f.stableRun && a.sess.delegateController != nil {
		// A tool call already in flight when the Stop landed can have armed a
		// timer behind it. The run arms no more, so this ends the last one
		// before the Stop reports itself complete.
		if userStopped || a.sess.delegateController.stopPending(f.lease.delegateID) {
			a.sess.endOwnTimers()
		}
		f.finish.endedAt = finalizeTime
		// The report this finish queues carries this run's lineage, whatever
		// delivery plan it gets: a report queued behind an undelivered head
		// has no plan to register it from.
		f.finish.cause = delegateCause{sessionID: a.sess.id, lineage: a.runProvenance}
	}
	retryOwed := false
	if finishErr := a.settleRun(f); finishErr != nil {
		if f.settlementErr != nil && errors.Is(finishErr, errDelegateTargetBusy) {
			// The finish met only the latch that the failed settlement set.
			finishErr = f.settlementErr
		}
		// The one warning about this run's end: the retries stay silent.
		a.sess.emit(warningDataFromError("delegate generation settlement incomplete", finishErr))
		retryOwed = a.sess.delegateController.finalizationRetryOwed(f.lease, finishErr)
	}
	if retryOwed {
		a.scheduleFinalizationRetry(f, jobNotificationRetryInitialDelay)
	} else {
		a.rearmRemainingAttention(f)
	}
	if done != nil {
		close(done)
	}
	a.scheduleRunIdleRelease(f)
}

// scheduleRunIdleRelease arms the idle release of a finalized generation.
func (a *subagent) scheduleRunIdleRelease(f subagentFinalize) {
	if f.stableRun && a.sess.delegateController != nil {
		// The schedule is armed whether or not the quiescence report
		// succeeded, and that is load-bearing: a failed report is
		// stale-shaped — this generation superseded, the resident runtime
		// replaced by a racing restore, or the controller closing — and the
		// release's own generation and claim guards refuse on exactly those,
		// while a replacement runtime of the still-current generation is the
		// restored-idle resident this release exists to reap. Scheduling only
		// on report success would strand that replacement, which has no
		// finalize tail of its own. The retention rationale and the fixture
		// opt-out live on the seam's field comment.
		// The seam is runtime-mutable through updateSessionTestConfig, so its
		// read shares the setter's session mutex.
		a.sess.mu.Lock()
		releaseDisabled := a.sess.cfg.testOnly.disableDelegateIdleRelease
		a.sess.mu.Unlock()
		if !releaseDisabled {
			a.sess.scheduleIdleRuntimeRelease(f.lease.generation)
		}
	}
}

// settleRun is the finalize tail's part that a finalization retry repeats: the
// generation's finish, its trigger and its announcements. It returns why the
// generation is not settled.
func (a *subagent) settleRun(f subagentFinalize) error {
	// The finished generation's announcements (its idle snapshot, and its
	// result to the parent and any waiting send) wait until the tail's end:
	// see announceFinishedGeneration.
	var announcements delegateMutationPlans
	var finishErr error
	var finishBatchErr error
	if f.stableRun && a.sess.delegateController != nil {
		a.mu.Lock()
		stopRequestedBeforeFinish := a.userStopRequested
		a.mu.Unlock()
		var plans delegateMutationPlans
		if f.attentionRun && (stopRequestedBeforeFinish || f.attentionUnpresented) {
			// The stop that just settled this run is newer evidence than the
			// unpresented trigger. Carry the row into the finish batch so the
			// hold is durable with the outcome that explains it.
			f.finish.holdAttentionID = a.sess.acceptedDelegateAttentionTriggerID()
		}
		if f.noActionClaim != nil {
			plans, finishErr = a.sess.delegateController.FinishNoAction(f.noActionClaim, f.finish.holdAttentionID)
		} else {
			plans, finishErr = a.sess.delegateController.FinishGeneration(f.lease, f.finish)
		}
		// The batch that carries the outcome and its hold landed when only the
		// plan execution afterwards failed; the latch can clear in that case.
		finishBatchErr = finishErr
		announcements = delegateMutationPlans{updates: plans.updates, deliveries: plans.deliveries}
		plans.updates, plans.deliveries = nil, nil
		if executeErr := a.sess.executeDelegateMutationPlans(plans); finishErr == nil {
			finishErr = executeErr
		}
	}
	if f.restoreParentDriveNotify != nil {
		a.sess.SetNotifyFunc(f.restoreParentDriveNotify)
	}
	a.mu.Lock()
	a.finalizing = false
	userStopped := a.userStopRequested
	a.mu.Unlock()
	if f.restoreParentDriveNotify != nil && a.sess.peekNotifications() > 0 {
		a.sess.notify()
	}
	// An unpresented accepted trigger is settled BEFORE the generation is
	// announced: the announce's release wakes the parent's drive, and a drive
	// that wins that wake could latch another row before this tail ran. The
	// store is the authority, so settling is one atomic Apply: a user or hook
	// stop stamps a durable hold on the row (a stopped delegate retires cleanly
	// instead of relaunching), and a plain transient failure leaves it unheld
	// and pending for the next drive. A row a settled request already presented
	// was consumed by the turn's exit rule, so nothing is left to settle.
	if f.stableRun && f.attentionRun {
		quietAt := uint64(0)
		if userStopped || f.attentionUnpresented {
			quietAt = f.lease.generation
		}
		a.sess.settleUnpresentedDelegateTrigger(quietAt, f.finish.holdAttentionID, finishBatchErr == nil)
	}
	// Attention a settled request presented whose resolution append failed is
	// retried before the generation is announced: the announce wakes the
	// parent's drive, and a drive that wins must not start a successor for a
	// message the model already read. Only a successful append ends the
	// awaiting episode; a failing journal keeps the row withheld.
	if f.stableRun {
		if flushErr := a.sess.flushAwaitingDelegateAttentionResolutions(); flushErr != nil {
			a.sess.warnDelegateAttentionFailed(delegateAttentionResolveLabel, a.sess.owningDelegateID, flushErr)
		}
	}
	if f.stableRun && a.sess.delegateController != nil {
		if hook := a.sess.cfg.testOnly.subagentBeforeGenerationAnnounced; hook != nil {
			hook(a)
		}
		a.announceFinishedGeneration(f.lease, announcements)
	}
	return finishErr
}

// rearmRemainingAttention arms the attention a finished generation left, once
// that generation is announced and released: a successor generation must not
// start ahead of its predecessor's result, and a finish the journal still owes
// keeps every one of them out. With none remaining, the generation may have
// consumed attention it presented (finishAttentionTurn), which no attention
// reservation reported, so it lowers the controller's lingering needs-attention
// projection itself instead of leaving it for a parent drive that may never
// come.
func (a *subagent) rearmRemainingAttention(f subagentFinalize) {
	if !f.stableRun {
		return
	}
	pending, err := a.sess.pendingDelegateAttentionIDs()
	if err != nil {
		a.sess.emit(warningDataFromError("inspect remaining delegate attention", err))
		return
	}
	if len(pending) == 0 {
		return
	}
	// pendingDelegateAttentionIDs returns only UNHELD rows, so a row a user or
	// hook stop just held is not re-armed here: the stop's quiet stands until a
	// fresh wake or an explicit send clears it. Every row the stop never touched
	// still presents through the ordinary arm.
	if err := a.sess.armDelegateAttention(pending[0]); err != nil {
		a.sess.emit(warningDataFromError("rearm remaining delegate attention", err))
	}
}

// scheduleFinalizationRetry settles a finished generation the journal could not
// take yet, with the outcome its run left in memory, once the journal takes it
// again. A stop or a close that comes first owns the generation and ends the
// retries.
func (a *subagent) scheduleFinalizationRetry(f subagentFinalize, delay time.Duration) {
	f.restoreParentDriveNotify = nil
	controller := a.sess.delegateController
	a.sess.sclock().AfterFunc(delay, func() {
		if !controller.resumeFinalization(f.lease, a.sess) {
			return
		}
		a.mu.Lock()
		a.finalizing = true
		a.mu.Unlock()
		// settleRun ends finalizing itself, before it releases the delegate to a
		// successor run.
		if err := a.settleRun(f); err != nil && controller.suspendFinalization(f.lease, err) {
			a.scheduleFinalizationRetry(f, min(delay*2, jobNotificationRetryMaxDelay))
			return
		}
		a.rearmRemainingAttention(f)
		a.scheduleRunIdleRelease(f)
	})
}

// announceFinishedGeneration is a stable run's last step for its finished
// generation: it announces the generation (its idle snapshot, and its result
// to the parent and to any waiting send), then releases the delegate for its
// next start, whatever announcing did. Until then the delegate is refused a
// start (a send waits for the release), so nothing hears the generation
// finished before the delegate is ready for a send, and no successor starts
// ahead of the result.
func (a *subagent) announceFinishedGeneration(lease delegateLease, announcements delegateMutationPlans) {
	if err := a.sess.executeDelegateMutationPlans(announcements); err != nil {
		a.sess.emit(warningDataFromError("delegate result delivery incomplete", err))
	}
	if hook := a.sess.cfg.testOnly.subagentBeforeGenerationReleased; hook != nil {
		hook(a, lease)
	}
	a.sess.releaseFinishedGeneration(lease, a.sess)
}

func (a *subagent) drainForFinalization(ctx context.Context, result string) (string, func(), error) {
	a.sess.mu.Lock()
	parentDriveNotify := a.sess.notifyFunc
	a.sess.mu.Unlock()
	a.mu.Lock()
	a.finalizing = true
	a.mu.Unlock()
	// The drain can hold the generation open for as long as a descendant
	// runs, after this session's own turn — and its turn ticker — has ended:
	// a coordinator awaiting a descendant is still active delegate work, and
	// its lane's marker parent evidence must stay fresh through the wait or
	// a foreign prune can release the lane mid-finalization.
	stopEvidenceTicker := a.sess.startLaneEvidenceTicker(ctx)
	defer stopEvidenceTicker()
	// The hold the delegate's row reports. It is set for exactly the span the
	// drain keeps the run open, and each edge publishes a delegate update: a
	// row a client loaded BEFORE its shell started has no other way to learn
	// the wait, because entering the drain moves no durable delegate field and
	// the shell's own completion only invalidates the jobs collection. The
	// count alone could not answer this — a delegate mid-turn with the same
	// background shell has the same count and is not held.
	a.sess.setDrainHeld(true)
	defer a.sess.setDrainHeld(false)
	drained, err := a.sess.drainJobTreeKeepingReport(ctx)
	if err != nil {
		return result, parentDriveNotify, err
	}
	// The report is the latest one the session accepted, taken whole: its
	// text and its structured output come from the same source, whatever
	// text the drain's turns returned.
	if reply, reported := a.sess.communicatedReply(); reported {
		return reply, parentDriveNotify, nil
	}
	if drained != "" {
		result = drained
	}
	return result, parentDriveNotify, nil
}

// runEndClass is the shared classification of a delegate run's terminal error.
type runEndClass struct {
	mode   delegateSettlementMode
	fatal  bool
	status SubagentStatus
	// exhaustion is non-nil exactly when status == SubagentExhausted; its
	// presence is the caller's decision to replace the run error, so a
	// cancelled run whose error also carries a budget component never sees it.
	exhaustion *budgetExhaustionError
}

// classifyRunEnd maps a run error plus the local cancel request onto the
// settlement-mode, fatality, and status projections in one pattern-match over
// the run-end taxonomy. It is pure: no locking, I/O, Session, or controller
// access. Load-bearing pins:
//
//   - Settlement mode is terminal when cancelRequested regardless of err,
//     while SubagentCancelled additionally requires errors.Is(err,
//     context.Canceled): "this runtime can no longer settle ordinarily" vs
//     "the user stopped this run".
//   - Budget exhaustion is tested BEFORE the bare-text/empty-response
//     sentinels (so Join(bareText, exhaustion) settles terminally), and a
//     joined exhaustion+Canceled under cancel still publishes Cancelled with
//     no exhaustion payload — the error is kept verbatim there.
//   - context.Canceled is never fatal even when cancelRequested is false —
//     a host interrupt, not a user stop.
//   - errors.Is/errors.As semantics are preserved for wrapped and joined
//     (errors.Join) error values.
func classifyRunEnd(err error, cancelRequested bool) runEndClass {
	exhaustion, budgetExhausted := budgetExhaustionFromError(err)
	ordinary := !budgetExhausted && (err == nil ||
		errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted))
	nonFatal := ordinary || budgetExhausted || errors.Is(err, context.Canceled)
	var cls runEndClass
	if !cancelRequested && ordinary {
		cls.mode = delegateSettlementOrdinary
	} else {
		cls.mode = delegateSettlementTerminal
	}
	cls.fatal = !nonFatal
	switch {
	case cancelRequested && errors.Is(err, context.Canceled):
		cls.status = SubagentCancelled
	case budgetExhausted:
		cls.status = SubagentExhausted
		cls.exhaustion = exhaustion
	case err != nil:
		cls.status = SubagentFailed
	default:
		cls.status = SubagentCompleted
	}
	return cls
}

func delegateSettlementModeForRun(err error, cancelRequested bool) delegateSettlementMode {
	return classifyRunEnd(err, cancelRequested).mode
}

func delegateFatalRun(err error) bool {
	return classifyRunEnd(err, false).fatal
}

func buildDelegateFinish(sess *Session, result string, runErr error) delegateFinish {
	inputs := delegateTerminalRunInputs{session: sess, result: result, runErr: runErr}
	inputs.captureCommunicateReport(sess)
	finish := delegateFinishFromRun(inputs)
	return finish
}

func (a *subagent) buildDelegateFinish(result string, runErr error) delegateFinish {
	if a == nil || a.sess == nil {
		return buildDelegateFinish(nil, result, runErr)
	}
	a.mu.Lock()
	hookStopped := a.hookStopped
	a.mu.Unlock()
	a.sess.mu.Lock()
	stopReplacedReply := a.sess.stopHookReplacedReply
	stoppedInput := a.sess.hookStoppedInput
	a.sess.mu.Unlock()
	// A prompt stop on the child's own input is the third way a hook ends this
	// run, after SubagentStop and Stop. Without it the packet reads
	// failed/ended_without_report with an empty message while finalizeRun marks
	// the run completed.
	if stopReplacedReply || stoppedInput {
		// A Stop hook vetoed the reply this turn would have delivered, so the
		// run's result (the hook's text) is the packet's message. Capturing the
		// communicate report here would hand the parent the vetoed reply.
		if strings.TrimSpace(result) == "" {
			a.sess.mu.Lock()
			if reason := a.sess.hookStopReason; reason != "" {
				result = reason
			}
			a.sess.mu.Unlock()
		}
		return a.hookStoppedFinish(result, runErr)
	}
	if hookStopped {
		// The hook ended this run, so its reason IS the result. captureCommunicateReport
		// would replace it with a report the child made on an earlier turn.
		return a.hookStoppedFinish(result, runErr)
	}
	inputs := a.delegateTerminalRunInputs(result, runErr)
	inputs.captureCommunicateReport(a.sess)
	finish := delegateFinishFromRun(inputs)
	if finish.outcome == delegatestore.OutcomeFailed && a.sess.hasSalvageFromFinalRound() && finish.packet != nil {
		finish.packet.Warnings = appendUniqueStrings(finish.packet.Warnings, delegateSalvagedDraftNote)
	}
	return finish
}

// delegateTerminalRunInputs snapshots everything a terminal packet reports about
// this run except its result text: the descriptor, the run's times, usage,
// worktree and scratch path. It reads no communicate state, so a caller that
// must not report a previous run's reply (a hook-stopped launch on a child that
// already reported) can build its own packet from it.
func (a *subagent) delegateTerminalRunInputs(result string, runErr error) delegateTerminalRunInputs {
	endedAt := a.sess.sclock().Now()
	a.mu.Lock()
	startedAt := a.startedAt
	stoppedByUser := a.userStopRequested
	var descriptor delegatestore.Descriptor
	if a.stableDescriptor != nil {
		descriptor = cloneDelegateStartDescriptor(*a.stableDescriptor)
	}
	a.mu.Unlock()
	inputs := delegateTerminalRunInputs{
		session:          a.sess,
		result:           result,
		runErr:           runErr,
		descriptor:       descriptor,
		startedAt:        startedAt,
		endedAt:          endedAt,
		latestActivityAt: endedAt,
		usage:            cumulativeUsageSnapshot(a.sess.CumulativeUsageSnapshot()),
		stoppedByUser:    stoppedByUser,
	}
	reporter := a.sess
	if controller := a.sess.delegateController; controller != nil {
		controller.mu.Lock()
		for _, live := range controller.live {
			if live != nil && live.runtime == a.sess && !live.activityAt.IsZero() {
				inputs.latestActivityAt = live.activityAt
				break
			}
		}
		if controller.rootRuntime != nil {
			reporter = controller.rootRuntime
		}
		controller.mu.Unlock()
	}
	inputs.worktree = reporter.descriptorWorktreeReport(descriptor)
	// SessionScratchDir is a reporting-only accessor (never provisions), so this
	// is safe to read even on an externally cancelled run — it costs nothing and
	// carries no side effect, matching the worktree report above.
	if le, ok := a.sess.currentEnv().(*execenv.LocalExecutionEnvironment); ok {
		inputs.scratchPath = le.SessionScratchDir()
	}
	return inputs
}

// stopHookReplacedReplyNow reports whether a Stop hook vetoed this turn's reply.
func (s *Session) stopHookReplacedReplyNow() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopHookReplacedReply
}

// hookStoppedRun reports whether a SubagentStop continue:false ended this run.
func (a *subagent) hookStoppedRun() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hookStopped
}

// hookStoppedFinish is the terminal result of a child run a hook's
// continue:false ended: a SubagentStart stop that kept the launch from
// starting, a SubagentStop stop, or a Stop that vetoed the reply. The hook's
// reason IS the run's result.
//
// runErr is the run's own error, so a stop that followed a provider failure
// still settles failed, cancelled or exhausted. Only a hook that ended a
// healthy run yields a completed outcome.
//
// It deliberately does not read the child's communicate state: a resumed child
// that reported on an earlier run still carries that report, and
// captureCommunicateReport would replace the stop reason with it. For the same
// reason it never reports the earlier run's structured result.
func (a *subagent) hookStoppedFinish(stopReason string, runErr error) delegateFinish {
	inputs := a.delegateTerminalRunInputs(stopReason, runErr)
	inputs.completedWithoutReport = true
	finish := delegateFinishFromRun(inputs)
	if finish.outcome == delegatestore.OutcomeFailed && a.sess.hasSalvageFromFinalRound() && finish.packet != nil {
		finish.packet.Warnings = appendUniqueStrings(finish.packet.Warnings, delegateSalvagedDraftNote)
	}
	return finish
}

// delegateTerminalRunInputs is the immutable run evidence used to construct a
// stable delegate's terminal result. The packet builder consumes this snapshot
// after the run has finished all provider, transcript, and worktree activity.
type delegateTerminalRunInputs struct {
	session      *Session
	result       string
	runErr       error
	communicated bool
	// completedWithoutReport marks a run that completed with the result it
	// carries and no communicate report: a SubagentStart hook's continue:false
	// ends the run before it launches, and the hook's stop reason is its result.
	// Without this, a nil-error run with no report reads as ended_without_report.
	completedWithoutReport  bool
	structuredResult        any
	structuredResultPresent bool
	descriptor              delegatestore.Descriptor
	startedAt               time.Time
	endedAt                 time.Time
	latestActivityAt        time.Time
	usage                   schema.CumulativeUsage
	worktree                *delegateWorktreeReport
	scratchPath             string
	// stoppedByUser: the run was cancelled on request (requestRunCancel), so a
	// cancelled run with nothing to report tells its coordinator so.
	stoppedByUser bool
}

// captureCommunicateReport keeps the accepted human report and structured value
// paired without changing the generic reply or a failed run's diagnostic text.
func (inputs *delegateTerminalRunInputs) captureCommunicateReport(sess *Session) {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	settled := sess.communicatedSettledLocked()
	inputs.communicated = settled
	if settled {
		inputs.structuredResult = sess.comm.structured
		inputs.structuredResultPresent = sess.comm.structured != nil
		if inputs.runErr == nil {
			inputs.result = sess.comm.text
		}
	}
}

type delegateTerminalPacketMetadata struct {
	Outcome           delegatestore.OutcomeStatus     `json:"outcome,omitempty"`
	Reason            string                          `json:"reason,omitempty"`
	Error             string                          `json:"error,omitempty"`
	Name              string                          `json:"name,omitempty"`
	Task              string                          `json:"task,omitempty"`
	Description       string                          `json:"description,omitempty"`
	AgentType         string                          `json:"agent_type,omitempty"`
	Tools             []string                        `json:"tools,omitempty"`
	RequestedModel    string                          `json:"requested_model,omitempty"`
	ResolvedProfileID string                          `json:"resolved_profile_id,omitempty"`
	ResolvedModel     string                          `json:"resolved_model,omitempty"`
	ReasoningEffort   string                          `json:"reasoning_effort,omitempty"`
	RunStartedAt      string                          `json:"run_started_at,omitempty"`
	RunEndedAt        string                          `json:"run_ended_at,omitempty"`
	LatestActivityAt  string                          `json:"latest_activity_at,omitempty"`
	CumulativeUsage   *schema.CumulativeUsage         `json:"cumulative_usage,omitempty"`
	Worktree          *delegateTerminalWorktreeReport `json:"worktree,omitempty"`
	// ScratchPath is the delegate's absolute per-session scratch directory
	// (SessionScratchDir), reported for the same reason Worktree is: it is
	// partial evidence a parent needs to recover after an externally cancelled
	// run (kata tpb0). It is kept until the root session is archived or
	// deleted. Empty when the delegate never
	// provisioned one (unsandboxed and no tool spawned yet).
	ScratchPath         string                         `json:"scratch_path,omitempty"`
	ExhaustionBudget    delegatestore.ExhaustionBudget `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit     int                            `json:"exhaustion_limit,omitempty"`
	ExhaustionResumable *bool                          `json:"resumable,omitempty"`
}

type delegateTerminalWorktreeReport struct {
	Path         string `json:"path"`
	Branch       string `json:"branch"`
	HeadSHA      string `json:"head_sha"`
	Ahead        int    `json:"ahead"`
	Dirty        bool   `json:"dirty"`
	DisposalHint string `json:"disposal_hint,omitempty"`
}

// delegateFinishFromRun constructs the one immutable packet used by
// settlement, crash replay, and owner delivery.
func delegateFinishFromRun(inputs delegateTerminalRunInputs) delegateFinish {
	message := strings.TrimSpace(inputs.result)
	if message == "" && inputs.runErr != nil {
		message = inputs.runErr.Error()
	}
	rawMessage, _ := json.Marshal(message)
	packet := delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketTerminalError,
		Message: rawMessage,
	}
	// A failure's reason says which failure it was; the branches below
	// replace it for a run that reported, exhausted, or was cancelled.
	reason := "ended_without_report"
	if inputs.runErr != nil {
		reason = "run_error"
	}
	finish := delegateFinish{
		outcome:     delegatestore.OutcomeFailed,
		disposition: delegatestore.DispositionTerminalError,
		reason:      reason,
		packet:      &packet,
		endedAt:     inputs.endedAt,
	}
	metadata := delegateTerminalMetadataFromRun(inputs)
	if inputs.runErr == nil && (inputs.communicated || inputs.completedWithoutReport) {
		packet.Kind = delegatestore.PacketReported
		finish.outcome = delegatestore.OutcomeCompleted
		finish.disposition = delegatestore.DispositionReported
		finish.reason = ""
		if inputs.communicated {
			captureDelegateStructuredResult(&packet, inputs)
		}
	} else if exhaustion, exhausted := budgetExhaustionFromError(inputs.runErr); exhausted {
		finish.outcome = delegatestore.OutcomeExhausted
		finish.reason = exhaustion.reason()
		finish.exhaustionBudget = delegatestore.ExhaustionBudget(exhaustion.Budget)
		finish.exhaustionLimit = exhaustion.Limit
		resumable := exhaustion.Resumable
		finish.exhaustionResumable = &resumable
		metadata.ExhaustionBudget = finish.exhaustionBudget
		metadata.ExhaustionLimit = exhaustion.Limit
		metadata.ExhaustionResumable = &resumable
	} else if errors.Is(inputs.runErr, context.Canceled) {
		finish.outcome = delegatestore.OutcomeCancelled
		finish.reason = "cancelled"
		if inputs.stoppedByUser && strings.TrimSpace(inputs.result) == "" {
			packet.Message, _ = json.Marshal(delegateUserStopMessage)
		}
	}
	if finish.outcome == delegatestore.OutcomeFailed && inputs.runErr != nil {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(inputs.runErr.Error()), "\n")
		finish.errorText = boundedFinishText(firstLine)
	}
	metadata.Outcome = finish.outcome
	metadata.Reason = finish.reason
	metadata.Error = finish.errorText
	if raw, err := json.Marshal(metadata); err == nil && string(raw) != "{}" {
		packet.Metadata = raw
	}
	return finish
}

func captureDelegateStructuredResult(packet *delegatestore.TerminalPacket, inputs delegateTerminalRunInputs) {
	if packet == nil {
		return
	}
	if !inputs.structuredResultPresent {
		if len(inputs.descriptor.ResultSchema) != 0 {
			valid := false
			packet.StructuredResultValid = &valid
			packet.StructuredResultReason = structuredResultReasonSchemaResultMissing
		}
		return
	}
	raw, err := json.Marshal(inputs.structuredResult)
	if err != nil {
		valid := false
		packet.StructuredResultValid = &valid
		packet.StructuredResultReason = structuredResultReasonSchemaCaptureFailed
		return
	}
	if len(raw) > delegatestore.MaxTerminalStructuredResultBytes {
		valid := false
		packet.StructuredResultValid = &valid
		packet.StructuredResultReason = structuredResultReasonSchemaResultTooLarge
		return
	}
	packet.StructuredResult = append(json.RawMessage(nil), raw...)
	valid := true
	packet.StructuredResultValid = &valid
	// Name the capture source so a client can stop shape-matching (#3548).
	if len(inputs.descriptor.ResultSchema) == 0 {
		packet.StructuredResultSource = delegatestore.StructuredResultSourceDefaultEnvelope
		return
	}
	packet.StructuredResultSource = delegatestore.StructuredResultSourceSchema
	decodeExactJSON := func(data []byte, into any) error {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		return decoder.Decode(into)
	}
	var schemaValue any
	var structuredValue any
	if err := decodeExactJSON(inputs.descriptor.ResultSchema, &schemaValue); err != nil ||
		decodeExactJSON(raw, &structuredValue) != nil ||
		validateStructuredResult(structuredValue, schemaValue) != nil {
		valid = false
		packet.StructuredResultValid = &valid
		packet.StructuredResultReason = structuredResultReasonSchemaValidationFailed
	}
}

func delegateTerminalMetadataFromRun(inputs delegateTerminalRunInputs) delegateTerminalPacketMetadata {
	metadata := delegateTerminalPacketMetadata{
		Name:              inputs.descriptor.Name,
		Task:              inputs.descriptor.Task,
		Description:       inputs.descriptor.Description,
		AgentType:         inputs.descriptor.AgentType,
		Tools:             append([]string(nil), inputs.descriptor.ToolNameCeiling...),
		RequestedModel:    inputs.descriptor.RequestedModel,
		ResolvedProfileID: inputs.descriptor.ResolvedProfileID,
		ResolvedModel:     inputs.descriptor.ResolvedModel,
		ReasoningEffort:   inputs.descriptor.Config.ReasoningEffort,
	}
	if !inputs.startedAt.IsZero() {
		metadata.RunStartedAt = inputs.startedAt.UTC().Format(time.RFC3339Nano)
	}
	if !inputs.endedAt.IsZero() {
		metadata.RunEndedAt = inputs.endedAt.UTC().Format(time.RFC3339Nano)
	}
	if !inputs.latestActivityAt.IsZero() {
		metadata.LatestActivityAt = inputs.latestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	if inputs.usage != (schema.CumulativeUsage{}) {
		usage := inputs.usage
		metadata.CumulativeUsage = &usage
	}
	if inputs.worktree != nil {
		metadata.Worktree = &delegateTerminalWorktreeReport{
			Path:         inputs.worktree.Path,
			Branch:       inputs.worktree.Branch,
			HeadSHA:      inputs.worktree.HeadSHA,
			Ahead:        inputs.worktree.Ahead,
			Dirty:        inputs.worktree.Dirty,
			DisposalHint: inputs.worktree.DisposalHint,
		}
	}
	metadata.ScratchPath = inputs.scratchPath
	return metadata
}

// stopHookOwed reports whether this generation reached a stop the SubagentStop
// hook has not already reviewed. A generation the delegate's own job completion
// woke presents that completion and continues a delegate whose report stands:
// presenting it is not a new stop, so the hook runs again only when the
// generation has something new to review — an assistant turn of its own, a
// report of its own, or a failure. Without that, the completion wakes the
// delegate a second time and a stop-blocking hook decides the same stop twice,
// with nothing in the payload to review.
func (a *subagent) stopHookOwed(ctx context.Context, attentionRow string, reportBefore bool, err error) bool {
	if !strings.HasPrefix(attentionRow, "shell:") || !reportBefore || err != nil {
		return true
	}
	// A draft the reply Stop hook blocked never survives in the transcript, so
	// text the assistant turn still carries is what this generation said. A
	// generation that only acknowledged the completion ends on a tool-only
	// turn, whose text is empty.
	if a.sess.spokeInRun() {
		return true
	}
	// A report of this generation is the lease's own terminal evidence.
	if lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok && a.sess.delegateController != nil {
		if decision, decisionErr := a.sess.delegateController.completionDecision(lease); decisionErr == nil && decision == delegateCompletionUseExistingTerminal {
			return true
		}
	}
	return false
}

func (a *subagent) runSubagentStopHook(ctx context.Context, res string, err error, inputProvenance *provenance.Causal) (string, error) {
	if a.sess == nil || a.sess.hookRunner == nil {
		return res, err
	}
	input := a.sess.hookInput(plugin.HookSubagentStop)
	if err != nil {
		input.Reason = err.Error()
	} else {
		input.Reason = "complete"
	}
	// The matcher target and the input's agent_type are the same value: the type
	// SubagentStart reported for this child, normalized once by
	// subagentHookAgentType so neither can be empty.
	agentType := subagentHookAgentType(a.agentTypeName(), "")
	input.AgentType = agentType
	// stop_hook_active is always false here. Claude sets it when a Stop-type hook
	// is dispatched again after its own block; a SubagentStop block is surfaced
	// as the run's next input from inside this same dispatch (the caller never
	// dispatches the hook twice), so no continuation dispatch exists to report.
	// The field is still present, as false, so a hook reading it sees Claude's
	// type rather than an absence.
	stopHookActive := false
	input.StopHookActive = &stopHookActive
	// last_assistant_message is the child's last ASSISTANT turn, which is what
	// the child said. The delivered report is not the same thing: a run that
	// ends on a nudge or an empty result can deliver text that no assistant turn
	// carries.
	input.LastAssistantMessage = a.lastAssistantText()
	stopResult := a.sess.hookRunner.RunSubagentStopFor(a.sess.apiLogContext(ctx), input, agentType)
	for _, m := range stopResult.ModelContext {
		if steerErr := a.sess.deliverHookContext(m); steerErr != nil {
			return res, errors.Join(err, steerErr)
		}
	}
	for _, m := range stopResult.UserMessages {
		a.sess.deliverHookUserMessage(m)
	}
	// continue:false ends the child run instead of starting a continuation. A
	// block asks the child to keep working; a stop says the action itself is
	// over, so it wins over a block and its reason becomes the run's result —
	// the same value a completed run reports, so no model turn follows for the
	// hook's own reason. The run's error is returned unchanged: a stop ends the
	// run, it does not launder a failed one into a completed one.
	if stopResult.Stopped {
		reason := a.sess.hookStopText(stopResult.StopReason, "SubagentStop hook stopped this run")
		a.sess.deliverHookUserMessage(reason)
		a.mu.Lock()
		a.hookStopped = true
		a.mu.Unlock()
		return reason, err
	}
	if stopResult.Blocked || len(stopResult.ModelContext) != 0 || len(stopResult.UserMessages) != 0 {
		if lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); stableRun && a.sess.delegateController != nil {
			if escalationErr := a.sess.delegateController.escalateCompletionRequirement(lease); escalationErr != nil {
				return res, errors.Join(err, escalationErr)
			}
		}
	}
	if !stopResult.Blocked {
		return res, err
	}
	if a.sess.hookStoppedTheInput() {
		// The continuation below starts a user-input turn, whose per-turn reset
		// clears the stopped marker, so a SessionStart stop would stop applying
		// and the original assignment would reach the model.
		return res, err
	}
	reason := strings.TrimSpace(stopResult.BlockReason)
	if reason == "" {
		reason = "SubagentStop hook blocked completion. Continue and address the hook feedback before stopping."
	}
	return a.sess.processInputWithProvenance(ctx, reason, nil, inputProvenance)
}

// lastAssistantText is the child's most recent ASSISTANT turn text, or "" when
// it has none. It is SubagentStop's last_assistant_message.
func (a *subagent) lastAssistantText() string {
	if a == nil || a.sess == nil {
		return ""
	}
	turn, ok := a.sess.hydrateResidentTurn(true, func(t schema.Turn) bool { return t.Kind == schema.TurnAssistant })
	if !ok {
		return ""
	}
	return turn.Message.Text()
}

func (a *subagent) followUpProvenance(inputProvenance *provenance.Causal) *provenance.Causal {
	if a == nil || a.sess == nil {
		return provenance.Clone(inputProvenance)
	}
	return provenance.Union(inputProvenance, a.sess.activeCausalProvenance(), a.sess.completedCausalProvenance())
}

func (a *subagent) resultSnapshotLocked() subagentResult {
	output := a.result
	if strings.TrimSpace(output) == "" && a.err != nil {
		output = a.err.Error()
	}
	return subagentResult{
		AgentID:       a.id,
		Status:        a.status,
		Closed:        a.closed,
		Output:        output,
		Success:       a.status == SubagentCompleted,
		TurnsUsed:     a.turnsUsed,
		TranscriptRef: encodeRef("", a.sess.ID()),
	}
}
