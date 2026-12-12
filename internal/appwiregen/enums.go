package appwiregen

import (
	"reflect"

	"primeradiant.com/evener/appwire"
)

// StringEnum is a Go string type whose closed value set the client generators
// emit: TypeScript as a runtime catalog (ConstName) plus the type derived from
// it (TypeName), Swift as an open enum named TypeName. Either generator then
// references the type wherever a field has that Go type. A Go enum joins the
// wire contract by adding a row; a new value in its All list reaches the
// clients on the next generate.
type StringEnum struct {
	GoType    reflect.Type
	ConstName string
	TypeName  string
	Values    []string
}

// StringEnums is every Go string enum the clients share.
var StringEnums = []StringEnum{
	{reflect.TypeFor[appwire.LifecycleClass](), "LIFECYCLE_CLASSES", "LifecycleClass", appwire.AllLifecycleClasses()},
	{reflect.TypeFor[appwire.MachineKind](), "MACHINE_KINDS", "MachineKind", appwire.AllMachineKinds()},
	{reflect.TypeFor[appwire.SessionState](), "SESSION_STATES", "SessionState", appwire.AllSessionStates()},
	{reflect.TypeFor[appwire.JobStatus](), "JOB_STATUSES", "JobStatus", appwire.AllJobStatuses()},
	{reflect.TypeFor[appwire.DelegatePhase](), "DELEGATE_PHASES", "DelegatePhase", appwire.AllDelegatePhases()},
	{reflect.TypeFor[appwire.DelegateRunStatus](), "DELEGATE_RUN_STATUSES", "DelegateRunStatus", appwire.AllDelegateRunStatuses()},
	{reflect.TypeFor[appwire.DelegateOutcome](), "DELEGATE_OUTCOMES", "DelegateOutcome", appwire.AllDelegateOutcomes()},
	{reflect.TypeFor[appwire.GoalStatus](), "GOAL_STATUSES", "GoalStatus", appwire.AllGoalStatuses()},
	{reflect.TypeFor[appwire.OperationState](), "OPERATION_STATES", "OperationState", appwire.AllOperationStates()},
	{reflect.TypeFor[appwire.SessionActivityScope](), "SESSION_ACTIVITY_SCOPES", "SessionActivityScope", []string{string(appwire.SessionActivityScopeSession), string(appwire.SessionActivityScopeSubtree)}},
	{reflect.TypeFor[appwire.SessionActivityResource](), "SESSION_ACTIVITY_RESOURCES", "SessionActivityResource", []string{string(appwire.SessionActivityResourceSummary), string(appwire.SessionActivityResourceDelegates), string(appwire.SessionActivityResourceJobs), string(appwire.SessionActivityResourceWatches)}},
	{reflect.TypeFor[appwire.SessionSourceState](), "SESSION_SOURCE_STATES", "SessionSourceState", []string{string(appwire.SessionSourceAnswered), string(appwire.SessionSourceAttemptedFailed), string(appwire.SessionSourceNotSelected), string(appwire.SessionSourceSkippedUnattached)}},
	{reflect.TypeFor[appwire.SessionWatchState](), "SESSION_WATCH_STATES", "SessionWatchState", []string{string(appwire.SessionWatchStateArmed), string(appwire.SessionWatchStateEnded), string(appwire.SessionWatchStateUnknown)}},
	{reflect.TypeFor[appwire.ThreadProbeState](), "THREAD_PROBE_STATES", "ThreadProbeState", []string{string(appwire.ThreadProbeStateFresh), string(appwire.ThreadProbeStateRetained)}},
	{reflect.TypeFor[appwire.ThreadItemEventKind](), "THREAD_ITEM_EVENT_KINDS", "ThreadItemEventKind", appwire.AllThreadItemEventKinds},
	{reflect.TypeFor[appwire.TaskStatus](), "TASK_STATUSES", "TaskStatus", appwire.AllTaskStatuses},
	{reflect.TypeFor[appwire.TranscriptLevel](), "TRANSCRIPT_LEVELS", "TranscriptLevel", appwire.AllTranscriptLevels},
	{reflect.TypeFor[appwire.TranscriptHookExitDetail](), "TRANSCRIPT_HOOK_EXIT_DETAILS", "TranscriptHookExitDetail", appwire.AllTranscriptHookExitDetails},
}
