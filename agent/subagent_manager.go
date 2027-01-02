package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// subagentManager coordinates the child registry with the parent's lock tracer.
//
// Close takes the manager mutex under Session.mu. Reconstruction holds the
// manager mutex while taking delegateTreeController.mu. Live paths release
// the manager mutex before taking sub.mu or calling into a child's Session.
type subagentManager struct {
	mu       locktrace.Mutex
	children children.Registry[*subagent]
	// testBeforeReconstructionWait observes the exact parent-close join boundary.
	// Nil in production.
	testBeforeReconstructionWait func()
}

// defaultMaxRetainedTerminal is the default cap on retained terminal child records.
const defaultMaxRetainedTerminal = 2048

// Lock rule names distinguish the manager from the children it tracks.
const (
	subagentManagerLockRule = "subagentManager.mu"
	subagentLockRule        = "subagent.mu"
)

func newSubagentManager(tracer *locktrace.Tracer) *subagentManager {
	return &subagentManager{
		mu: locktrace.Mutex{Rule: subagentManagerLockRule, Tracer: tracer},
	}
}

// childLock reports to the manager's tracer. A notification drive turn
// holds the child's mutex while taking Session.mu.
func (m *subagentManager) childLock() locktrace.Mutex {
	return locktrace.Mutex{Rule: subagentLockRule, Tracer: m.mu.Tracer}
}

// track registers a subagent under its id.
func (m *subagentManager) track(sub *subagent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.Track(sub.id, sub)
}

func (m *subagentManager) beginReconstruction(childID string) (*subagent, *children.Reconstruction[*subagent], bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.BeginReconstruction(childID)
}

func (m *subagentManager) finishReconstruction(childID string, pending *children.Reconstruction[*subagent], sub *subagent, err error) {
	m.mu.Lock()
	m.children.FinishReconstruction(childID, pending, sub, err)
	m.mu.Unlock()
}

// trackIfAbsent registers sub unless another runtime already owns that child id.
// The existing runtime is returned on collision; callers close the rejected
// candidate outside the manager lock.
func (m *subagentManager) trackIfAbsent(sub *subagent) (*subagent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.TrackIfAbsent(sub.id, sub)
}

// admitReconstructed makes a restored runtime visible only after bind accepts
// that exact runtime. Holding the manager lock across both steps makes parent
// close observe either the fully bound child or no child at all.
func (m *subagentManager) admitReconstructed(sub *subagent, bind func(*subagent) error) (*subagent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sub == nil || sub.sess == nil {
		return m.children.AdmitReconstructed("", nil, bind)
	}
	return m.children.AdmitReconstructed(sub.id, sub, func(selected *subagent) error {
		if selected.sess == nil {
			return errors.New("delegate session collision with unavailable retained runtime")
		}
		return bind(selected)
	})
}

func (m *subagentManager) waitForReconstructions() {
	m.mu.Lock()
	pending := m.children.Pending()
	m.mu.Unlock()
	if m.testBeforeReconstructionWait != nil {
		m.testBeforeReconstructionWait()
	}
	pending.Wait()
}

// get returns the subagent for id, or nil if absent. This is the single locked
// accessor for child lookup; both the agent-management tools and the send_input
// handler route through it so the read is always under the manager mutex.
func (m *subagentManager) get(id string) *subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.Get(id)
}

// remove deletes the subagent for id.
func (m *subagentManager) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.Remove(id)
}

// removeSession removes only the exact resident child. A concurrently restored
// successor for the same stable identity remains tracked.
func (m *subagentManager) removeSession(id string, session *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.RemoveIf(id, func(sub *subagent) bool { return sub.sess == session })
}

func (m *subagentManager) sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := make([]*Session, 0, m.children.Len())
	for _, sub := range m.children.All() {
		if sub != nil && sub.sess != nil {
			sessions = append(sessions, sub.sess)
		}
	}
	return sessions
}

// directSubagents returns every tracked direct-child subagent (matching
// sessions()' membership: sub != nil && sub.sess != nil), so a caller that needs
// the *subagent — its running/driving flags, not just its Session — can read
// them under each sub's own lock. Unlike liveDirectSubagents it does NOT filter
// closed children, so the set it yields is exactly what sessions() yields; the
// caller decides how to label each state.
func (m *subagentManager) directSubagents() []*subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	subs := make([]*subagent, 0, m.children.Len())
	for _, sub := range m.children.All() {
		if sub != nil && sub.sess != nil {
			subs = append(subs, sub)
		}
	}
	return subs
}

// drainForClose collects all tracked subagents and clears the map under the
// mutex, returning the collected slice. The caller closes each child OUTSIDE
// the lock (the manager mutex must not be held while a child *Session closes).
func (m *subagentManager) drainForClose() []*subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.DrainForClose()
}

// hasRunningChildren reports whether any tracked child has unfinished work:
// a run still executing, a drive or committed start in flight, a finalization
// still draining, a restoration still reconstructing, or a runner whose done
// channel has not closed. An opportunistic release of the owning runtime
// must refuse while any of these hold instead of abandoning the child.
func (m *subagentManager) hasRunningChildren() bool {
	m.mu.Lock()
	if m.children.PendingCount() != 0 {
		m.mu.Unlock()
		return true
	}
	subs := m.children.Snapshot()
	m.mu.Unlock()
	for _, sub := range subs {
		sub.mu.Lock()
		busy := sub.running || sub.driving || sub.finalizing
		done := sub.done
		sub.mu.Unlock()
		if busy {
			return true
		}
		if done == nil {
			// A restored-idle record is built without a runner channel and
			// keeps it until its first run starts (resetSubagentForRunLocked
			// sets running and done under one hold), so nil done is the
			// restored-idle steady state, not liveness — treating it as busy
			// would pin the owner's release forever.
			continue
		}
		select {
		case <-done:
		default:
			return true
		}
	}
	return false
}

type subagentModelSelection struct {
	agent          *plugin.Agent
	profile        *provider.Profile
	requestedModel string
	warning        *events.WarningData
}

type pluginAgentModelResolution struct {
	profile *provider.Profile
	reason  string
}

func (s *Session) selectSubagentModel(
	ctx context.Context,
	explicitModel string,
	agentType string,
) (subagentModelSelection, error) {
	s.mu.Lock()
	allowance := s.delegationAllowance
	s.mu.Unlock()
	if allowance <= 0 {
		return subagentModelSelection{}, errors.New("delegation not permitted: your delegation_allowance is 0")
	}

	agentType = strings.TrimSpace(agentType)
	var agent *plugin.Agent
	if agentType != "" {
		a, ok := s.plugins.agents[agentType]
		if !ok {
			return subagentModelSelection{}, fmt.Errorf("unknown plugin agent type: %s", agentType)
		}
		agent = &a
	}

	base := s.currentProfile()
	explicitModel = strings.TrimSpace(explicitModel)
	pluginModel := ""
	if agent != nil {
		pluginModel = strings.TrimSpace(agent.Model)
	}
	if pluginModel != "" && pluginModel != "inherit" {
		resolution := s.resolvePluginAgentModel(ctx, base, pluginModel)
		if resolution.reason == "" {
			return subagentModelSelection{
				agent:          agent,
				profile:        resolution.profile,
				requestedModel: pluginModel,
			}, nil
		}

		fallbackProfile := base
		if explicitModel != "" {
			resolved, crossProvider, err := s.resolveProfileForRef(base, explicitModel)
			if err != nil {
				return subagentModelSelection{}, fmt.Errorf("model override %q: %w", explicitModel, err)
			}
			if crossProvider {
				resolved = resolved.WithCommunicateOverridesFrom(base)
			}
			resolved, _, _, err = resolveModelSwitchTarget(s.client, resolved, s.id, *s.providerAdapterTimeout(), "", nil)
			if err != nil {
				return subagentModelSelection{}, fmt.Errorf("model override %q: %w", explicitModel, err)
			}
			fallbackProfile = resolved
		}
		selected := subagentModelSelection{
			agent:          agent,
			profile:        fallbackProfile,
			requestedModel: explicitModel,
		}
		warning := events.WarningData{
			Source:     "plugin",
			Title:      "plugin agent model unavailable",
			PluginName: agent.PluginName,
			Message: fmt.Sprintf(
				"plugin %q agent %q requested model %q, but it is %s on active provider %q; using %q",
				agent.PluginName,
				agentType,
				pluginModel,
				resolution.reason,
				base.ID(),
				fallbackProfile.ID()+"/"+fallbackProfile.Model(),
			),
		}
		selected.warning = &warning
		return selected, nil
	}

	selected := subagentModelSelection{
		agent:   agent,
		profile: base,
	}
	if explicitModel == "" {
		return selected, nil
	}
	resolved, crossProvider, err := s.resolveProfileForRef(base, explicitModel)
	if err != nil {
		return subagentModelSelection{}, fmt.Errorf("model override %q: %w", explicitModel, err)
	}
	if crossProvider {
		resolved = resolved.WithCommunicateOverridesFrom(base)
	}
	resolved, _, _, err = resolveModelSwitchTarget(s.client, resolved, s.id, *s.providerAdapterTimeout(), "", nil)
	if err != nil {
		return subagentModelSelection{}, fmt.Errorf("model override %q: %w", explicitModel, err)
	}
	selected.profile = resolved
	selected.requestedModel = explicitModel
	return selected, nil
}

func (s *Session) resolvePluginAgentModel(
	ctx context.Context,
	base *provider.Profile,
	requested string,
) pluginAgentModelResolution {
	ref, reason := model.ResolvePluginAgentRef(s.client.Registry(), base, requested)
	if reason != "" {
		return pluginAgentModelResolution{reason: reason}
	}
	candidate, crossInstance, err := s.resolveProfileForRef(base, ref)
	if err != nil {
		return pluginAgentModelResolution{reason: "unresolvable"}
	}
	if crossInstance {
		candidate = candidate.WithCommunicateOverridesFrom(base)
	}
	if candidate.ID() == base.ID() && candidate.Model() == base.Model() {
		return pluginAgentModelResolution{profile: base}
	}

	listCtx, cancel := context.WithTimeout(ctx, liveModelMetadataTimeout)
	defer cancel()
	listCtx = llm.WithModelListingTimeout(listCtx, *s.providerAdapterTimeout())
	listing, err := s.client.Models(listCtx, candidate.ID())
	if err != nil {
		return pluginAgentModelResolution{reason: "unverified"}
	}
	if listing.Usable {
		if _, ok := liveModelFor(listing.Models, candidate.Model()); !ok {
			return pluginAgentModelResolution{reason: "unavailable"}
		}
	}
	if res, err := s.client.Resolve(candidate.ID() + "/" + candidate.Model()); err == nil {
		candidate = candidate.WithResolved(res)
	}
	return pluginAgentModelResolution{profile: candidate}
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
	parked := s.worktree.RestoreEnv()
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
		if err := delegatestore.RemoveArtifactsDir(sess.stateDir, sess.id); err != nil {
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

// A coordinator may keep delegation tools. No child may inherit the
// parent's ability to ask the user, edit the session URL list, or start
// sessions, even through an explicit grant.
func protectedGrantTools() []string {
	return []string{"ask_user", "urls_add", "urls_remove", startSessionToolName}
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

// subagentToolGrant resolves one role against the parent's registered names.
// Both roster and spawn use the grant before Session removes names that are
// unreachable in the child's workspace.
type subagentToolGrant struct {
	allowed        map[string]bool
	reg            *tool.Registry
	resultToolName string
}

// ceiling intersects requested wire or canonical names with the role grant.
// The result tool and any necessary recovery reader must themselves be granted.
func (g subagentToolGrant) ceiling(requested []string, nameMap map[string]string) []string {
	if g.allowed == nil {
		return nil
	}
	if len(requested) == 0 || len(g.allowed) == 0 {
		names := make([]string, 0, len(g.allowed))
		for name := range g.allowed {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}
	selected := make(map[string]bool, len(requested)+2)
	for _, raw := range requested {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		canonical := toolcatalog.CanonicalName(trimmed, nameMap)
		if g.allowed[canonical] {
			selected[canonical] = true
		} else if g.allowed[trimmed] {
			selected[trimmed] = true
		}
	}
	if g.allowed[g.resultToolName] {
		selected[g.resultToolName] = true
	}
	narrowed := slices.Collect(maps.Keys(selected))
	if g.allowed["read_transcript"] {
		narrowed = ensureRecoveryReader(narrowed, g.reg)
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
func newSubagentToolGrant(agent *plugin.Agent, canDelegate bool, isolation string, registered map[string]bool, reg *tool.Registry, resultToolName string) subagentToolGrant {
	if reg == nil {
		return subagentToolGrant{}
	}
	allTools, allowed, denied := baseSubagentToolPolicy(agent, canDelegate)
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
	return subagentToolGrant{allowed: selected, reg: reg, resultToolName: resultToolName}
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
	return s.mcp.ChildExclusionSets()
}

// rosterExclusion returns the roster decision both cached surfaces render from.
func (s *Session) rosterExclusion() bool {
	return s.mcp.RosterExcludesCLIMCP()
}

// setRosterExclusion writes the roster decision. Callers hold s.mu when they
// follow it with a cache rebuild, so a render cannot observe the new decision
// beside a cache built from the old one.
func (s *Session) setRosterExclusion(exclude bool) {
	s.mcp.SetRosterExcludesCLIMCP(exclude)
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
	if len(s.plugins.mcpConfigs) > 0 {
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
// CLI-MCP freshness check.
const exclusionFreshnessRequestBudget = 12 * time.Second

func (s *Session) probeCLIEvidenceFresh(ctx context.Context, env execenv.ExecutionEnvironment) bool {
	return s.mcp.ProbeCLIEvidenceFresh(ctx, env, s.pluginMCPSourcesUnverified(), s.cfg.testOnly.evidenceProbeChecked)
}

func (s *Session) setOneShotOmittedTools(names map[string]bool) {
	s.mcp.SetOneShotOmittedTools(names)
}

func (s *Session) registeredWithOneShotOmitted(registered map[string]bool) map[string]bool {
	if !s.cfg.TurnEndsProcess || registered == nil {
		return registered
	}
	return s.mcp.MergeOneShotOmitted(registered)
}

// startupMCPProjectLayer is the project MCP layer this session read at its own
// startup, as a value a child config can carry.
func (s *Session) startupMCPProjectLayer() *mcpconfig.LayerEvidence {
	if s == nil {
		return nil
	}
	return s.mcp.StartupProjectLayer()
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
	s.mcp.ResetRosterExclusion()
}

func frozenDelegateSandboxMatches(env execenv.ExecutionEnvironment, want *delegatestore.SandboxSnapshot) bool {
	got := delegatebox.SnapshotFromEnv(env)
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
	target := worktree.CanonicalOrClean(path)
	var out []string
	s.collectLiveShellsUnderTree(target, &out)
	return out
}

func (s *Session) collectLiveShellsUnderTree(target string, out *[]string) {
	if s.jobManager != nil {
		for _, h := range s.jobManager.liveShellHandles() {
			if identifier.PathUnder(worktree.CanonicalOrClean(h.dir), target) {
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
	if len(desc.ToolNameCeiling) > 0 && delegatebox.ReadOnlyScope(false, desc.ToolNameCeiling) {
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
	target := worktree.CanonicalOrClean(parentDir)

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
		if env != nil && worktree.CanonicalOrClean(env.WorkingDirectory()) == target {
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

type delegatePreparedEnvironment struct {
	env       execenv.ExecutionEnvironment
	ownsFresh bool
}

type delegatePreparedEnvironmentContextKey struct{}

// delegateSandboxSchemaForEnv is the lock-safe form used while tool/prompt
// caches are rebuilt under s.mu. Callers must pass the environment snapshot
// they already own instead of calling currentEnv again.
func (s *Session) delegateSandboxSchemaForEnv(env execenv.ExecutionEnvironment) tool.DelegateSandboxSchema {
	host := s.sandboxHostFacts.forEnv(env, s.cfg)
	if !delegatebox.BackendAvailable(host) {
		return tool.DelegateSandboxSchema{Available: false}
	}
	parent := delegatebox.Parent(env)
	modes := make([]string, 0, len(sandbox.AllModes()))
	for _, mode := range sandbox.AllModes() {
		if parent.ModeAllowed(mode) {
			modes = append(modes, mode.String())
		}
	}
	result := tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       modes,
		SandboxEnum: tool.DelegateSandboxEnumFromModes(modes, parent.Network, parent.Mode == sandbox.ModeOff),
	}
	return result
}

func (s *Session) prepareSubagentEnvironment(workingDir string, requested *sandbox.SandboxPolicy) (execenv.ExecutionEnvironment, bool, error) {
	return s.prepareSubagentEnvironmentFor(workingDir, requested, "", "")
}

// prepareSubagentEnvironmentFor is prepareSubagentEnvironment for the child
// session childSessionID: an environment built for the child names its scratch
// after the child, in this session's root's tree, before any sandbox mints it,
// so the child's scratch is kept until the root is archived and reopened when
// the child is restored. recordedScratchBase is a restored child's
// SessionMeta.ScratchTempDir. An empty childSessionID leaves the scratch disposable.
// The parent's own environment, handed over when the child needs neither a
// working dir nor a box, is never renamed.
func (s *Session) prepareSubagentEnvironmentFor(workingDir string, requested *sandbox.SandboxPolicy, childSessionID, recordedScratchBase string) (execenv.ExecutionEnvironment, bool, error) {
	subEnv := s.currentEnv()
	name := func(local *execenv.LocalExecutionEnvironment) {
		if childSessionID != "" {
			local.SetScratchIdentity(s.scratchTreeRootID(), childSessionID)
			local.SetRecordedScratchBase(recordedScratchBase)
		}
	}
	workingDir = strings.TrimSpace(workingDir)
	if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok && local.AppsDir() != "" && workingDir == "" && requested == nil {
		workingDir = local.WorkingDirectory()
	}
	if workingDir != "" {
		local, ok := subEnv.(*execenv.LocalExecutionEnvironment)
		if s.subagentPrepareFault("working_dir_env") != nil || !ok {
			return nil, false, errors.New("execution environment does not support working_dir override")
		}
		rerooted := local.WithWorkingDirectory(workingDir)
		name(rerooted)
		rerootErr := rerooted.SandboxReRootError()
		if fault := s.subagentPrepareFault("sandbox_reroot"); fault != nil {
			rerootErr = fault
		}
		if rerootErr != nil {
			return nil, false, fmt.Errorf("sandbox cannot confine the subagent to %s: %w", workingDir, rerootErr)
		}
		subEnv = rerooted
	}
	if requested != nil {
		local, ok := subEnv.(*execenv.LocalExecutionEnvironment)
		if s.subagentPrepareFault("sandbox_env") != nil || !ok {
			return nil, false, errors.New("execution environment does not support a per-delegate sandbox")
		}
		if workingDir == "" {
			local = local.WithWorkingDirectory(local.WorkingDirectory())
			name(local)
		}
		var resolved sandbox.ResolvedPolicy
		var err error
		if fault := s.subagentPrepareFault("sandbox_resolve"); fault != nil {
			err = fault
		} else {
			policy := *requested
			cfg := s.configSnapshot()
			policy.InfraReadRoots = SessionInfraRoots(cfg, local)
			resolved, err = delegatebox.ResolveForLaunch(local, policy, s.sandboxHostFacts.forEnv(local, cfg))
		}
		if err != nil {
			local.DisposeSandboxScratch()
			return nil, false, fmt.Errorf("per-delegate sandbox: %w", err)
		}
		if fault := s.subagentPrepareFault("sandbox_enable"); fault != nil {
			err = fault
		} else {
			err = local.EnableSandbox(&resolved)
		}
		if err != nil {
			local.DisposeSandboxScratch()
			return nil, false, fmt.Errorf("per-delegate sandbox: %w", err)
		}
		subEnv = local
	} else if workingDir != "" {
		// A fresh isolated clone normally inherits its parent's already-provisioned
		// wrapper scratch. The degraded read-only policy has no wrapper, so the clone
		// inherits the policy but not the parent's owned scratch. Provision its own
		// before any file tool can cache an enforcement layer with no writable root.
		if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok &&
			local.Sandbox != nil && local.Sandbox.FileToolConfined() && local.Wrapper == nil {
			if err := local.EnableSandbox(local.Sandbox); err != nil {
				local.DisposeSandboxScratch()
				return nil, false, fmt.Errorf("inherited delegate sandbox: %w", err)
			}
			subEnv = local
		}
	}
	return subEnv, workingDir != "" || requested != nil, nil
}

// scratchTreeRootID is the top-level session whose scratch tree this session's
// and its descendants' scratch live in.
func (s *Session) scratchTreeRootID() string {
	// A delegate resumed on its own is a root for its delegate resources
	// (delegateRootSessionID is its own ID), but its scratch tree is still the
	// root it was spawned under.
	if s.restoredScratchTreeRoot != "" {
		return s.restoredScratchTreeRoot
	}
	if s.delegateRootSessionID != "" {
		return s.delegateRootSessionID
	}
	return s.id
}

// CloseDiscardingScratch closes a throwaway top-level session and removes its
// scratch tree. A session's scratch normally outlives its close until the hub
// archives it; a session no hub will ever index (a tool catalog, a probe) uses
// this so it leaves nothing behind. On a delegate it only closes: the tree is
// its root's.
func (s *Session) CloseDiscardingScratch() {
	s.Close()
	if s.cfg.spawn.parentSessionID == "" {
		_ = sandbox.RemoveSessionScratchTree(s.scratchTreeRootID())
	}
}

// disposeOwnedChildScratch removes a permanently disposed child session's own
// named scratch directory (leaving any shared parent scratch untouched). It
// inspects both runtime metadata (when resident) and persisted SessionMeta so
// a wrapperless child whose EndSessionScratch already cleared its live base
// still locates its recorded scratch base and tree root. Returns a warning
// message when removal fails so callers surface leftover disk usage; absent
// scratch returns "".
func (s *Session) disposeOwnedChildScratch(childSessionID string, runtime *Session) string {
	if s == nil || childSessionID == "" || childSessionID == s.id {
		return ""
	}
	var metas []schema.SessionMeta
	if runtime != nil {
		metas = append(metas, runtime.Meta())
	}
	if stateDir := s.currentStateDir(); stateDir != "" {
		if loaded, err := schema.LoadSessionMeta(stateDir, childSessionID); err == nil {
			metas = append(metas, loaded)
		}
	}
	treeRoot := s.scratchTreeRootID()
	var extraBases []string
	for _, meta := range metas {
		if meta.ScratchDirSessionID != "" && meta.ScratchDirSessionID != childSessionID {
			return ""
		}
		if treeRoot == s.scratchTreeRootID() && meta.ScratchTreeRootID != "" {
			treeRoot = meta.ScratchTreeRootID
		}
		if meta.ScratchTempDir != "" {
			extraBases = append(extraBases, meta.ScratchTempDir)
		}
	}
	if err := sandbox.RemoveSessionScratch(treeRoot, childSessionID, extraBases...); err != nil {
		return fmt.Sprintf("child scratch cleanup failed for %s (tree %s): %v", childSessionID, treeRoot, err)
	}
	return ""
}

func (s *Session) readOnlyDelegateSandbox() (*sandbox.SandboxPolicy, error) {
	return delegatebox.Parent(s.currentEnv()).ReadOnly(s.delegateSandboxHost, s.delegateFileToolEnforceable)
}

func (s *Session) delegateSandboxHost() sandbox.HostFacts {
	if s == nil {
		return sandbox.RealProber{}.Probe()
	}
	return s.sandboxHostFacts.forEnv(s.currentEnv(), s.configSnapshot())
}

func (s *Session) delegateFileToolEnforceable() bool {
	if s != nil && s.cfg.testOnly.fileToolEnforceable != nil {
		return s.cfg.testOnly.fileToolEnforceable()
	}
	return execenv.FileToolEnforceable()
}

type degradedReadOnlyBoundary struct {
	ShellSandboxed           bool
	ShellMayReadHostFiles    bool
	ShellMayWriteHostFiles   bool
	ShellNetworkUnrestricted bool
}

func degradedReadOnlyBoundaryFor(mode sandbox.Mode, writeBlocked bool) (degradedReadOnlyBoundary, bool) {
	if mode != sandbox.ModeOff || !writeBlocked {
		return degradedReadOnlyBoundary{}, false
	}
	return degradedReadOnlyBoundary{
		ShellMayReadHostFiles:    true,
		ShellMayWriteHostFiles:   true,
		ShellNetworkUnrestricted: true,
	}, true
}

func degradedReadOnlyBoundaryFromEnv(env execenv.ExecutionEnvironment) (degradedReadOnlyBoundary, bool) {
	parent := delegatebox.Parent(env)
	return degradedReadOnlyBoundaryFor(parent.Mode, parent.WriteBlocked)
}

func (b degradedReadOnlyBoundary) shellDisclosure(subject string) string {
	parts := make([]string, 0, 3)
	if !b.ShellSandboxed {
		parts = append(parts, subject+" is unsandboxed")
	}
	if b.ShellMayReadHostFiles && b.ShellMayWriteHostFiles {
		parts = append(parts, "may read or write anything the host user can")
	}
	if b.ShellNetworkUnrestricted {
		parts = append(parts, "uses unrestricted network access")
	}
	return strings.Join(parts, ", ")
}

// degradedReadOnlyDelegateAdvisory is the spawn-result disclosure the PARENT
// reads: the delegate it just launched is read-only for its file tools and only
// advisory for its shell, because this host cannot enforce the box. It rides the
// create result's warnings, the same non-blocking channel the shared-workspace
// advisory uses — metadata for the caller's next decision, not delegate output.
// Empty for every other policy — only the degraded box is write-blocked with no
// OS sandbox behind it — so an enforced delegate's result is unchanged.
// The remediation it offers claims only what this host can deliver. A worktree
// lane is NOT a boundary here — an isolated delegate takes the same unwrapped
// path, so its shell can still write any absolute path — but it does put the
// delegate's own directory somewhere an ACCIDENTAL write lands harmlessly, which
// is the same collision-avoidance claim the shared-workspace advisory makes.
func degradedReadOnlyDelegateAdvisory(env execenv.ExecutionEnvironment) string {
	boundary, ok := degradedReadOnlyBoundaryFromEnv(env)
	if !ok {
		return ""
	}
	return "this delegate's read-only boundary is enforced for its file tools (every file-tool write outside its own scratch dir and $TMPDIR is denied) but ADVISORY for its shell: no sandbox backend is available on this host, so " + boundary.shellDisclosure("its shell") + ". Its prompt says so too. No sandbox mode can harden this here; isolation=\"worktree\" only gives it a separate checkout, so a stray write lands off your tree rather than being blocked."
}

// provisionRestoredSandbox engages enforcement on a RESUMED root session's env from
// its PERSISTED mode, the resume-path counterpart to cmd/evener.provisionSandbox for a
// fresh session. Off/empty skips the host probe and restores byte-identically. A
// non-off mode re-resolves the persisted request against freshly-probed host facts
// and the restored cwd (never replaying stored roots), then builds the enforced env
// via EnableSandbox; a host that can no longer enforce the mode surfaces the
// resolver's *sandbox.RefusalError so the resume fails closed rather than running
// unconfined. On successful enforcement it returns the raw host facts (before
// session-specific directory overlays) so callers can reuse them without probing
// twice. A non-local env carrying a non-off mode is a misconfiguration — only
// the local env can sandbox. Tests inject a sandboxtest.FakeProber via
// cfg.testOnly so the resume path stays hermetic.
func provisionRestoredSandbox(cfg SessionConfig, env execenv.ExecutionEnvironment) (*sandbox.HostFacts, error) {
	if sandbox.ModeIsOff(cfg.Sandbox) {
		return nil, nil
	}
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil, fmt.Errorf("restore session sandbox: execution environment does not support sandboxing (mode %q)", cfg.Sandbox)
	}
	// The test prober and pre-probed context facts are checked before building
	// a real prober, because building the real one resolves the login shell's
	// PATH. The environment's LoginPATH is that PATH, the one its spawned
	// commands get.
	var host sandbox.HostFacts
	switch {
	case cfg.testOnly.sandboxProber != nil:
		host = cfg.testOnly.sandboxProber.Probe()
	default:
		if preProbed, ok := probedSandboxHostFacts(cfg.LifetimeContext); ok {
			host = preProbed
		} else {
			host = sandbox.RealProber{CommandPATH: le.LoginPATH}.Probe()
		}
	}
	rawHost := host
	host.SessionStateDir = cfg.StateDir
	host.AddSessionCredentialDirs(cfg.MCPOAuthStoreRoot, cfg.RendezvousDir)
	rp, err := sandbox.ResolveNamed(cfg.Sandbox, cfg.SandboxNet, host, env.WorkingDirectory(), SessionInfraRoots(cfg, env))
	if err != nil {
		return nil, fmt.Errorf("restore session sandbox: %w", err)
	}
	if err := le.EnableSandbox(rp); err != nil {
		return nil, fmt.Errorf("restore session sandbox: %w", err)
	}
	return &rawHost, nil
}

// SessionInfraRoots returns the session's hook and MCP-server paths: the read/
// exec roots a sandboxed session needs so its SessionStart (and every other) hook
// script and its stdio MCP-server programs can actually run. Ruled 2026-08-06:
// hooks and MCP servers are session INFRASTRUCTURE and must work in every sandbox
// mode. Before that, a hook script installed in the plugin cache — outside
// restricted mode's worktree-only read/exec surface — died with exit 126,
// "Operation not permitted".
//
// Every root is derived from the session's ACTUAL configuration, never from a
// home-directory glob such as ~/.claude/plugins/*:
//
//   - Each selected plugin root in cfg.PluginDirs. A fresh native launch
//     resolves these paths before sandbox setup. Resume reuses saved paths.
//     A plugin directory holds hook scripts and bundled MCP servers, and
//     a hook's command is an arbitrary shell string that cannot be parsed for the
//     script path it will exec.
//   - For each configured stdio MCP server, the directory holding its program,
//     plus the directory of any absolute REGULAR-FILE argument — a script-
//     interpreter server (`node /srv/mcp/server.js`) needs its script and that
//     script's neighbours, not just the interpreter.
//
// A glob would be wrong twice over: it would grant plugin caches this session does
// not load, and it would miss a --plugin-dir or MCP server configured anywhere
// else.
//
// # Only inputs the model cannot write may feed this
//
// MCP servers come from mcpconfig.DiscoverTrusted, NOT Discover: the per-project
// layer (<git root>/.evener/mcp.json) sits inside the model's own write surface, and
// a sandbox grant derived from a model-writable file would break SandboxPolicy's
// core promise that nothing the model does mid-session can widen its own box. The
// concrete escalation: plant .evener/mcp.json naming a path, spawn a delegate with
// sandbox="restricted" (which re-derives these roots live), and read whatever you
// named. A project-declared MCP server still CONNECTS normally — it just cannot
// hand itself filesystem roots. Its program must already be reachable (inside the
// worktree, or under a system root). A file in the project that its launch settings
// name (cfg.ProjectMCPConfigFiles) counts only while the user's approval matches its
// content, so editing it withdraws its roots instead of moving them.
//
// Every candidate is then filtered by infraGuard, which refuses shared,
// multi-tenant locations — see sandbox.RootGuard for the exact rule.
//
// The result is a read/exec grant only — SandboxPolicy.InfraReadRoots reaches the
// spawned layer and never a write root — and the credential denylist still wins
// over it (sandbox.Resolve drops any root at or under a masked path, and both
// backends deny masked paths after every allow).
//
// It is fail-soft: a config layer that cannot be read contributes no roots rather
// than failing session start, because the same config is loaded again (with proper
// diagnostics) by initMCP and initPlugins.
//
// Callers invoke it only for a sandboxed session, so an unsandboxed run never
// pays for the config reads.
func SessionInfraRoots(cfg SessionConfig, env execenv.ExecutionEnvironment) []string {
	return infraRoots(env, cfg.PluginDirs, cfg.mcpConfigFiles, cfg.MCPInline, cfg.ApproveProjectMCP)
}

// infraRoots collects plugin directories and local programs from trusted MCP
// servers. Resolve config files after checking plugins: project discovery
// samples the working directory independently of the guard's launch-time anchor.
func infraRoots(env execenv.ExecutionEnvironment, pluginDirs []string, configFiles func(execenv.ExecutionEnvironment) []mcpconfig.ConfigFile, inline []string, approved mcpconfig.ProjectApproval) []string {
	guard := newInfraGuard(env)
	var roots []string
	add := func(root string) {
		if root != "" && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}

	for _, dir := range pluginDirs {
		add(guard.directoryRoot(dir))
	}

	// Errors are deliberately dropped: initMCP re-runs discovery and reports them.
	servers, _, _ := mcpconfig.DiscoverTrusted(configFiles(env), inline, approved)
	for _, srv := range servers {
		if srv.Type != "" && srv.Type != "stdio" {
			continue // remote servers spawn no local program
		}
		add(guard.programRoot(srv.Command))
		for _, arg := range srv.Args {
			if filepath.IsAbs(arg) {
				add(guard.programRoot(arg))
			}
		}
	}
	return roots
}

// infraGuard decides whether a configured path may become a read/exec root. The
// safety rule itself lives in sandbox.RootGuard — the single implementation the
// developer-toolchain grant shares — and this type only resolves a configured
// plugin dir or MCP program to the candidate root to hand it.
type infraGuard struct {
	sandbox.RootGuard
}

// newInfraGuard anchors the guard on the session's shared, multi-tenant
// locations: the user's home, the session's own worktree, and the temp roots.
func newInfraGuard(env execenv.ExecutionEnvironment) infraGuard {
	anchors := []string{os.TempDir(), "/tmp"}
	if home, err := userdirs.HomeDir(); err == nil {
		anchors = append(anchors, home)
	}
	if env != nil {
		// Unlike the home and temp anchors, this one is NOT pinned at session start:
		// it is whatever the environment reports at derivation time, and the delegate
		// path re-derives the roots per delegate. That is deliberate — a delegate
		// re-rooted into its own lane must be guarded against ITS lane's parent, not
		// the parent session's — and it is safe today because the value comes from
		// the execution environment, which no tool call can set. If a model-settable
		// working directory is ever introduced, this anchor stops being trustworthy
		// and must be pinned at session start instead.
		anchors = append(anchors, env.WorkingDirectory())
	}
	return infraGuard{RootGuard: sandbox.NewRootGuard(anchors...)}
}

// directoryRoot resolves a configured plugin directory to the root to grant. The
// path must exist and be a DIRECTORY; a plugin dir that is a file is malformed and
// contributes nothing.
func (g infraGuard) directoryRoot(path string) string {
	resolved, fi := statCanonical(path)
	if resolved == "" || !fi.IsDir() {
		return ""
	}
	return g.Permit(resolved)
}

// programRoot resolves a configured MCP command or argument to the root to grant:
// the directory CONTAINING it, because an executable generally needs its
// neighbours — dynamic libraries, a node_modules tree — to run.
//
// The path must be a REGULAR FILE. Requiring that is load-bearing, not tidiness:
// when any existing path qualified, a directory-valued argument (`args: ["/Users"]`)
// was granted verbatim, which is a grant of that whole tree rather than of some
// program's parent. The stated rationale — an interpreter resolving a script's
// neighbours — only ever justified the directory of a script FILE.
func (g infraGuard) programRoot(path string) string {
	resolved, fi := statCanonical(path)
	if resolved == "" || !fi.Mode().IsRegular() {
		return ""
	}
	return g.Permit(filepath.Dir(resolved))
}

// statCanonical resolves path to its absolute, SYMLINK-RESOLVED form and stats it,
// returning ("", nil) when it does not exist or cannot be resolved.
//
// Resolving symlinks before the safety checks is load-bearing: filepath.Abs does
// not follow links and os.Stat follows the link while leaving the textual path
// alone, so a link named in config (`plugin -> /Users/jesse`) would sail past a
// check on its own spelling while granting the target's contents. It also puts
// macOS paths in the canonical form the anchors use (/tmp -> /private/tmp,
// /var -> /private/var), so an ancestor check cannot miss on spelling alone.
func statCanonical(path string) (string, os.FileInfo) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", nil
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nil // missing, or a broken link: nothing to grant
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", nil
	}
	return sandbox.StripDataVolumeAlias(resolved), fi
}
