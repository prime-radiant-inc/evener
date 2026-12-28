package agent

// lockFieldClass is the rule class a lock field carries in the agent module.
type lockFieldClass string

const (
	// lockOrder marks a lock that takes part in a rule about which lock comes
	// first.
	lockOrder lockFieldClass = "order"
	// lockExclusion marks a lock with a rule that something must never happen
	// while it is held, or that it must never be taken while another is held.
	lockExclusion lockFieldClass = "exclusion"
	// lockMode marks a lock with a rule about read mode or a single instance.
	lockMode lockFieldClass = "mode"
)

const (
	// classifiedLockCountPin is the exact number of lock fields whose rule class
	// is recorded below.
	classifiedLockCountPin = 31
	// unclassifiedLockCountPin is the exact number of lock fields still waiting
	// for a rule class. The count may go down in a change that lowers this pin;
	// it never goes up.
	unclassifiedLockCountPin = 69
)

const agentPackagePath = "primeradiant.com/evener/agent"

// classifiedLockFields records every lock field whose rule class is known from
// the production code and its guard tests.
//
// The Session struct's lock order is stated beside the struct
// (agent/session.go), in session_envelope_sampling.go, and in
// docs/internals/architecture.md. The subagent manager states its outer/inner
// order on subagentManager (agent/subagent_manager.go). Leaf exclusions,
// never-nested rules, read-mode rules, and one-instance guards come from the
// field comments and their guard tests.
var classifiedLockFields = map[lockFieldKey]lockFieldClass{
	// Order rules.
	{agentPackagePath, "Session", "mu"}:                    lockOrder, // central lock; every ordered pair below names mu
	{agentPackagePath, "Session", "responseSideEffectsMu"}: lockOrder, // responseSideEffectsMu > mu
	{agentPackagePath, "Session", "delegateDeliveryMu"}:    lockOrder, // delegateDeliveryMu > mu
	{agentPackagePath, "Session", "metaSaveMu"}:            lockOrder, // metaSaveMu > mu
	{agentPackagePath, "Session", "goalUpdateMu"}:          lockOrder, // goalUpdateMu > mu
	{agentPackagePath, "Session", "notesUpdateMu"}:         lockOrder, // notesUpdateMu > mu
	{agentPackagePath, "Session", "queueEventsMu"}:         lockOrder, // queueEventsMu > mu
	{agentPackagePath, "Session", "queuePersistMu"}:        lockOrder, // queuePersistMu then briefly mu; never the reverse
	{agentPackagePath, "Session", "modelSwitchPublishMu"}:  lockOrder, // acquired before s.mu, never the other way
	{agentPackagePath, "Session", "pendingJobNotifsMu"}:    lockOrder, // jm.mu first, pendingJobNotifsMu second; never under sub.mu
	{agentPackagePath, "Session", "readFilesMu"}:           lockOrder, // s.mu > readFilesMu
	{agentPackagePath, "Session", "executionFrontierMu"}:   lockOrder, // sampling takes mu before this leaf
	{agentPackagePath, "Session", "attentionMu"}:           lockOrder, // attentionMu > s.mu; non-blocking readers use TryLock
	{agentPackagePath, "subagentManager", "mu"}:            lockOrder, // manager mutex is the outer lock
	{agentPackagePath, "subagent", "mu"}:                   lockOrder, // each sub.mu is the inner lock

	// Exclusion rules.
	{agentPackagePath, "Session", "delegateExclusionsMu"}:   lockExclusion, // nothing takes s.mu while held
	{agentPackagePath, "Session", "evidenceProbesMu"}:       lockExclusion, // no other lock, I/O, emit, or channel wait under it
	{agentPackagePath, "Session", "drainAbandonedMu"}:       lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "laneEvidenceMu"}:         lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "childCommittedSendMu"}:   lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "uploadsInitMu"}:          lockExclusion, // no staging while the sweep holds it
	{agentPackagePath, "Session", "externalSessionStartMu"}: lockExclusion, // taken outside any worker lock
	{agentPackagePath, "Session", "codeEscalationMu"}:       lockExclusion, // at most one pending escalation card per cell
	{agentPackagePath, "Session", "memoryMu"}:               lockExclusion, // no host I/O under it; shared through the pre-read window
	{agentPackagePath, "Session", "turnNameRetryMu"}:        lockExclusion, // never held across notify, which takes s.mu
	{agentPackagePath, "Session", "releaseRetryMu"}:         lockExclusion, // never held across notify, which takes s.mu

	// Mode rules.
	{agentPackagePath, "Session", "eventsMu"}:                lockMode, // emit holds the read lock; Close takes the write lock
	{agentPackagePath, "Session", "closeCtxMu"}:              lockMode, // hot path reads; the first emitter upgrades to write
	{agentPackagePath, "Session", "clientMutationsInitMu"}:   lockMode, // one-time store initialization instance
	{agentPackagePath, "Session", "outputReductionMu"}:       lockMode, // guards outputReductionWarned alone
	{agentPackagePath, "Session", "delegateAttentionWarnMu"}: lockMode, // guards delegateAttentionWarned alone
}

// unclassifiedLockFields pins every lock field whose rule class is still
// unknown, grouped by package path and owner type. The count of unclassified
// locks never grows: a new lock must be classified, and an entry leaves this
// list when its lock is classified or removed.
var unclassifiedLockFields = []lockFieldKey{
	// primeradiant.com/evener/agent
	{"primeradiant.com/evener/agent", "HeadlessClientMutationStore", "mu"},
	{"primeradiant.com/evener/agent", "NestedToolRequest", "EscalationMu"},
	{"primeradiant.com/evener/agent", "RetirementController", "mu"},
	{"primeradiant.com/evener/agent", "clientMutationStore", "mu"},
	{"primeradiant.com/evener/agent", "clientMutationStore", "stateMu"},
	{"primeradiant.com/evener/agent", "delegateAttentionCauses", "mu"},
	{"primeradiant.com/evener/agent", "delegateQuietWatchHost", "mu"},
	{"primeradiant.com/evener/agent", "delegateShellReceipt", "mu"},
	{"primeradiant.com/evener/agent", "delegateTreeController", "mu"},
	{"primeradiant.com/evener/agent", "diskWait", "mu"},
	{"primeradiant.com/evener/agent", "driveTurn", "mu"},
	{"primeradiant.com/evener/agent", "inlineDelegateState", "mu"},
	{"primeradiant.com/evener/agent", "jobManager", "mu"},
	{"primeradiant.com/evener/agent", "jobManager", "watchActivityMu"},
	{"primeradiant.com/evener/agent", "jobManager", "watchNotifyMu"},
	{"primeradiant.com/evener/agent", "jobManager", "watchPersistMu"},
	{"primeradiant.com/evener/agent", "jobStatusPolls", "mu"},
	{"primeradiant.com/evener/agent", "liveJobFold", "mu"},
	{"primeradiant.com/evener/agent", "nestedCallScheduler", "mu"},
	{"primeradiant.com/evener/agent", "owedBootstrapRestore", "mu"},
	{"primeradiant.com/evener/agent", "sessionActivityIndexes", "Mutex"},
	{"primeradiant.com/evener/agent", "sessionCodeAgentHost", "mu"},
	{"primeradiant.com/evener/agent", "shellEvidenceMemo", "mu"},
	{"primeradiant.com/evener/agent", "startOnlyContext", "mu"},
	{"primeradiant.com/evener/agent", "transcriptHydration", "mu"},
	{"primeradiant.com/evener/agent", "treeCounter", "freedMu"},
	// primeradiant.com/evener/agent/acpdelegate
	{"primeradiant.com/evener/agent/acpdelegate", "Controller", "closeMu"},
	{"primeradiant.com/evener/agent/acpdelegate", "Controller", "mu"},
	// primeradiant.com/evener/agent/execenv
	{"primeradiant.com/evener/agent/execenv", "ConfinedFileRoot", "mu"},
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "envMu"},
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "sbMu"},
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "scratchMu"},
	{"primeradiant.com/evener/agent/execenv", "gitRootCache", "mu"},
	{"primeradiant.com/evener/agent/execenv", "ignoreMatcherCache", "mu"},
	{"primeradiant.com/evener/agent/execenv", "sandboxFS", "mu"},
	// primeradiant.com/evener/agent/internal/agenttest
	{"primeradiant.com/evener/agent/internal/agenttest", "FakeAdapter", "mu"},
	{"primeradiant.com/evener/agent/internal/agenttest", "FakeClock", "mu"},
	{"primeradiant.com/evener/agent/internal/agenttest", "ModelTrackingAdapter", "mu"},
	{"primeradiant.com/evener/agent/internal/agenttest", "Script", "mu"},
	{"primeradiant.com/evener/agent/internal/agenttest", "ScriptedAdapter", "mu"},
	// primeradiant.com/evener/agent/internal/artifactstore
	{"primeradiant.com/evener/agent/internal/artifactstore", "Store", "mu"},
	// primeradiant.com/evener/agent/internal/codemode
	{"primeradiant.com/evener/agent/internal/codemode", "WorkerLease", "mu"},
	{"primeradiant.com/evener/agent/internal/codemode", "WorkerPool", "mu"},
	{"primeradiant.com/evener/agent/internal/codemode", "WorkspaceStore", "mu"},
	{"primeradiant.com/evener/agent/internal/codemode", "pauseableTimer", "mu"},
	{"primeradiant.com/evener/agent/internal/codemode", "workerEntry", "writeMu"},
	// primeradiant.com/evener/agent/internal/contextmgr
	{"primeradiant.com/evener/agent/internal/contextmgr", "Manager", "mu"},
	// primeradiant.com/evener/agent/internal/delegatestore
	{"primeradiant.com/evener/agent/internal/delegatestore", "Store", "mu"},
	// primeradiant.com/evener/agent/internal/foldcache
	{"primeradiant.com/evener/agent/internal/foldcache", "Cache", "mu"},
	// primeradiant.com/evener/agent/internal/goal
	{"primeradiant.com/evener/agent/internal/goal", "Store", "mu"},
	// primeradiant.com/evener/agent/internal/jobstore
	{"primeradiant.com/evener/agent/internal/jobstore", "OutputStore", "mu"},
	{"primeradiant.com/evener/agent/internal/jobstore", "Store", "mu"},
	{"primeradiant.com/evener/agent/internal/jobstore", "journalWriter", "mu"},
	// primeradiant.com/evener/agent/internal/mcp
	{"primeradiant.com/evener/agent/internal/mcp", "authRefusalObserver", "mu"},
	{"primeradiant.com/evener/agent/internal/mcp", "conn", "mu"},
	{"primeradiant.com/evener/agent/internal/mcp", "reconnectFlight", "mu"},
	// primeradiant.com/evener/agent/internal/sessionlog
	{"primeradiant.com/evener/agent/internal/sessionlog", "SessionLog", "mu"},
	// primeradiant.com/evener/agent/internal/singlecall
	{"primeradiant.com/evener/agent/internal/singlecall", "auxState", "mu"},
	// primeradiant.com/evener/agent/internal/tool
	{"primeradiant.com/evener/agent/internal/tool", "Registry", "mu"},
	{"primeradiant.com/evener/agent/internal/tool", "failureLedger", "mu"},
	// primeradiant.com/evener/agent/mcpauth
	{"primeradiant.com/evener/agent/mcpauth", "Service", "mu"},
	{"primeradiant.com/evener/agent/mcpauth", "authenticatingTransport", "mu"},
	// primeradiant.com/evener/agent/sandbox
	{"primeradiant.com/evener/agent/sandbox", "BackendRecheck", "mu"},
	// primeradiant.com/evener/agent/task
	{"primeradiant.com/evener/agent/task", "TaskStore", "mu"},
	{"primeradiant.com/evener/agent/task", "TaskStore", "mutationPublicationMu"},
	// primeradiant.com/evener/agent/transcript
	{"primeradiant.com/evener/agent/transcript", "Writer", "mu"},
	{"primeradiant.com/evener/agent/transcript", "appendTail", "mu"},
	{"primeradiant.com/evener/agent/transcript", "openTails", "mu"},
	{"primeradiant.com/evener/agent/transcript", "resumeDecodeBudget", "mu"},
}
