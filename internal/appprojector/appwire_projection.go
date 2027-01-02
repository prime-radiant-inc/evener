package appprojector

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/invariant"
)

type AppNotification struct {
	ThreadID                string
	Method                  string
	Params                  any
	TaskStoreOwnerSessionID string
	TaskPublicationEpoch    uint64
	TaskPublicationRevision uint64
}

// AppEventProjector maps one thread's session events to its thread-level
// AppWire notifications: thread/started, thread/status/changed, the queue,
// goal, notes, URLs, tasks, delegates, model, effort and vision changes, jobs,
// escalations, the name, model retries and thread/closed. History reaches
// clients from recorded entries (history/updated) and live unrecorded state
// from the overlay, so the projector holds no turn or item state and mints no
// ids.
type AppEventProjector struct {
	threadID string
	ref      string
	// taskStoreOwnerSessionID is routing metadata for the server's cached
	// descendant projection. It never enters an AppWire params shape.
	taskStoreOwnerSessionID string
	// taskPublicationRevision is the newest internal task publication observed
	// by this source projector. It never enters an AppWire params shape.
	taskPublicationEpoch    uint64
	taskPublicationRevision uint64

	// runningTurnID is the running execution's TurnID, from its
	// EXECUTION_STARTED to its EXECUTION_ENDED (or the session's end).
	runningTurnID string
	// endedTurnID is the execution the running one ended, kept so a
	// SESSION_END arriving after it (the root discards the execution end's
	// own status; a closing session may emit nothing else) still names the
	// turn that ran. Only the session end that follows reads it; a new
	// execution start clears it.
	endedTurnID string
	delegates   map[string]appwire.EvenerDelegateInfo
}

func NewAppEventProjector(threadID, ref string) *AppEventProjector {
	return &AppEventProjector{
		threadID:  threadID,
		ref:       ref,
		delegates: map[string]appwire.EvenerDelegateInfo{},
	}
}

// TaskStoreOwnerSessionID returns internal routing metadata learned from typed
// task carriers. It is not part of any public AppWire params shape.
func (p *AppEventProjector) TaskStoreOwnerSessionID() string {
	return p.taskStoreOwnerSessionID
}

// TaskPublicationEpoch returns the newest process-local TaskStore incarnation
// observed by this projector. It is not part of any public AppWire params shape.
func (p *AppEventProjector) TaskPublicationEpoch() uint64 {
	return p.taskPublicationEpoch
}

// TaskPublicationRevision returns the newest internal task publication learned
// from typed task carriers. It is not part of any public AppWire params shape.
func (p *AppEventProjector) TaskPublicationRevision() uint64 {
	return p.taskPublicationRevision
}

// RunningTurnID returns the execution whose start its matching end has not
// settled. An end projected before that execution's own end must know it
// would be settling a turn it does not own.
func (p *AppEventProjector) RunningTurnID() string {
	return p.runningTurnID
}

func (p *AppEventProjector) observeTaskPublication(epoch, revision uint64) {
	if epoch > p.taskPublicationEpoch || (epoch == p.taskPublicationEpoch && revision > p.taskPublicationRevision) {
		p.taskPublicationEpoch = epoch
		p.taskPublicationRevision = revision
	}
}

func (p *AppEventProjector) Project(event events.SessionEvent) []AppNotification {
	if p.threadID == "" {
		p.threadID = event.SessionID
	}

	switch event.Kind {
	case events.EventSessionStart:
		data := eventData[events.SessionStartData](event.Data)
		if data.TaskStoreOwnerSessionID != "" {
			p.taskStoreOwnerSessionID = data.TaskStoreOwnerSessionID
		}
		p.observeTaskPublication(data.TaskPublicationEpoch, data.TaskPublicationRevision)
		// A restored session carries its re-derived state on the event (spec
		// §5.4's "two touchpoints"); a fresh session's State is empty and
		// defaults to idle, same as an unrecognized value.
		status := openThreadStatus(data.State)
		var tasks *appwire.TaskAggregate
		var goal *appwire.GoalState
		if data.CurrentWork != nil {
			tasks = taskAggregate(data.CurrentWork.Tasks)
			goal = goalState(data.CurrentWork.Goal)
		}
		// A hosted ACP child is owned by its harness, not a native profile:
		// the two name different things and never share the row.
		profile := data.Profile
		if data.ACPHarness != "" {
			profile = ""
		}
		var diagnostics *appwire.EvenerDiagnostics
		if data.Tools != nil {
			diagnostics = &appwire.EvenerDiagnostics{Tools: slices.Clone(data.Tools)}
		}
		out := []AppNotification{
			p.notification(appwire.NotifyThreadStarted, appwire.ThreadStartedParams{
				ThreadID: p.threadID,
				Ref:      p.ref,
				Thread: appwire.Thread{
					ID:            p.threadID,
					SessionID:     p.threadID,
					Source:        "local",
					ModelProvider: data.Model,
					CWD:           data.WorkingDir,
					Status:        appwire.ThreadStatus{Type: status},
					Evener: appwire.EvenerThread{
						Ref:                   p.ref,
						Profile:               profile,
						Harness:               data.ACPHarness,
						Tasks:                 tasks,
						Goal:                  goal,
						LatestExecutionTurnID: data.LatestExecutionTurnID,
						Diagnostics:           diagnostics,
					},
				},
			}),
			p.threadStatus(status),
		}
		for i := range out {
			out[i].TaskStoreOwnerSessionID = data.TaskStoreOwnerSessionID
			out[i].TaskPublicationEpoch = data.TaskPublicationEpoch
			out[i].TaskPublicationRevision = data.TaskPublicationRevision
		}
		return out
	case events.EventExecutionStarted:
		p.endedTurnID = ""
		p.runningTurnID = eventData[events.ExecutionStartedData](event.Data).TurnID
		return []AppNotification{p.threadStatus(appwire.ThreadStatusActive)}
	case events.EventExecutionEnded:
		if data := eventData[events.ExecutionEndedData](event.Data); data.TurnID != p.runningTurnID {
			// An end for an execution another one already replaced.
			return nil
		}
		// The frame names the turn it ended, read before the clear, so a
		// client can tell a Stop for the turn its snapshot still shows
		// running from one for an older turn.
		ended := p.runningTurnID
		p.runningTurnID = ""
		p.endedTurnID = ended
		return []AppNotification{p.threadStatusEnded(appwire.ThreadStatusIdle, ended)}
	case events.EventGoalUpdated:
		data := eventData[events.GoalUpdatedData](event.Data)
		var state *appwire.GoalState
		if data.Goal != nil {
			state = &appwire.GoalState{
				Objective:  data.Goal.Objective,
				Status:     data.Goal.Status,
				Iterations: data.Goal.Iterations,
			}
		}
		return []AppNotification{p.notification(appwire.NotifyEvenerGoalUpdated, appwire.GoalUpdatedParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Goal:     state,
		})}
	case events.EventNotesUpdated:
		data := eventData[events.NotesUpdatedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyEvenerNotesUpdated, appwire.NotesUpdatedParams{
			ThreadID:  p.threadID,
			Ref:       p.ref,
			HumanNote: data.HumanNote,
			AgentNote: data.AgentNote,
		})}
	case events.EventUrlsUpdated:
		data := eventData[events.UrlsUpdatedData](event.Data)
		urls := make([]appwire.SessionURL, 0, len(data.URLs))
		for _, u := range data.URLs {
			urls = append(urls, appwire.SessionURL{ID: u.ID, URL: u.URL, Label: u.Label, AddedBy: u.AddedBy, AddedAt: u.AddedAt})
		}
		return []AppNotification{p.notification(appwire.NotifyEvenerUrlsUpdated, appwire.UrlsUpdatedParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			URLs:     urls,
		})}
	case events.EventModelRetry:
		// Thread-scoped, item-less: the retry is state about the wait in
		// progress, not a fact worth a transcript row (see
		// appwire.ThreadModelRetryParams on why 91 rows is the wrong answer).
		data := eventData[events.ModelRetryData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyEvenerThreadModelRetry, appwire.ThreadModelRetryParams{
			ThreadID:       p.threadID,
			Ref:            p.ref,
			TurnID:         p.runningTurnID,
			Attempt:        data.Attempt,
			MaxAttempts:    data.MaxAttempts,
			DelayMS:        data.DelayMS,
			ErrorClass:     data.ErrorClass,
			StatusCode:     data.StatusCode,
			Message:        data.Message,
			Model:          data.Model,
			GroupElapsedMS: data.GroupElapsedMS,
			AttemptCap:     data.AttemptCap,
			WaitStartedAt:  data.WaitStartedAt,
			ResumesAt:      data.ResumesAt,
		})}
	case events.EventQueueChanged:
		data := eventData[events.QueueChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadQueueChanged, appwire.ThreadQueueChangedParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Queue: appwire.CloneQueueState(appwire.QueueState{
				Depth:             data.Depth,
				Revision:          data.Revision,
				Preview:           data.Preview,
				IDs:               data.IDs,
				ClientMutationIDs: data.ClientMutationIDs,
				Texts:             data.Texts,
				Actors:            data.Actors,
				SkillNames:        data.SkillNames,
				CommandNames:      data.CommandNames,
				Mentions:          data.Mentions,
				ImageCounts:       data.ImageCounts,
				FileCounts:        data.FileCounts,
			}),
			ConsumedClientMutationIDs: append([]string(nil), data.ConsumedClientMutationIDs...),
		})}
	case events.EventTaskUpdated:
		data := eventData[events.TaskUpdatedData](event.Data)
		if data.TaskStoreOwnerSessionID != "" {
			p.taskStoreOwnerSessionID = data.TaskStoreOwnerSessionID
		}
		p.observeTaskPublication(data.TaskPublicationEpoch, data.TaskPublicationRevision)
		notification := p.notification(appwire.NotifyEvenerTaskUpdated, appwire.TaskUpdatedParams{
			ThreadID:  p.threadID,
			Ref:       p.ref,
			Total:     data.Total,
			Done:      data.Done,
			Cancelled: data.Cancelled,
			Remaining: data.Remaining,
			Current:   taskSummary(data.Current),
		})
		notification.TaskStoreOwnerSessionID = data.TaskStoreOwnerSessionID
		notification.TaskPublicationEpoch = data.TaskPublicationEpoch
		notification.TaskPublicationRevision = data.TaskPublicationRevision
		return []AppNotification{notification}
	case events.EventSandboxEscalationRequested:
		// A harness-raised sandbox-exemption approval card (M7). It rides the event
		// stream ONLY — it is never appended to the transcript, so the model can
		// neither observe nor replay it. DeniedPath is the FULL location an approval
		// reaches, for informed consent (only non-sensitive containment denials
		// escalate; a sensitive path, which never escalates, would degrade to
		// "<denied>"), and RequestedPath the spelling the tool call used when a
		// symlink made it differ; file contents never appear. The shell fields are
		// reserved and empty in v1.
		data := eventData[events.SandboxEscalationRequestedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyEvenerSandboxEscalationRequested, appwire.SandboxEscalationRequested{
			ThreadID:      p.threadID,
			Ref:           p.ref,
			EscalationID:  data.EscalationID,
			Mode:          data.Mode,
			Tool:          data.Tool,
			Kind:          data.Kind,
			DeniedPath:    data.DeniedPath,
			RequestedPath: data.RequestedPath,
			Command:       data.Command,
			OutputSoFar:   data.OutputSoFar,
			PartiallyRan:  data.PartiallyRan,
			OuterCallID:   data.OuterCallID,
			InnerCallID:   data.InnerCallID,
		})}
	case events.EventSandboxEscalationResolved:
		// The pair to EventSandboxEscalationRequested above: a previously-raised
		// escalation left the pending set (resolved, turn-interrupted, or cleared by
		// session close — agent/session_notifications.go's escalateOnSandboxDenial emits
		// this exactly once per escalation from its convergence-point exit). Every
		// OTHER subscribed client uses it to clear its own stale copy of the card. It
		// carries no reason/approved (a review decision, additive later): the sole
		// consumer clears by id identically regardless of outcome, and the producer
		// cannot reliably distinguish close-cancel from interrupt anyway. Like
		// requested, it rides the event stream only and touches no turn/item state.
		data := eventData[events.SandboxEscalationResolvedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyEvenerSandboxEscalationResolved, appwire.SandboxEscalationResolved{
			ThreadID:     p.threadID,
			Ref:          p.ref,
			EscalationID: data.EscalationID,
		})}
	case events.EventSessionNameChanged:
		data := eventData[events.SessionNameChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadNameChanged, appwire.ThreadNameChangedParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Name:     data.Name,
			Source:   data.Source,
		})}
	case events.EventModelChanged:
		data := eventData[events.ModelChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadModelChanged, appwire.ThreadModelChangedParams{
			ThreadID:               p.threadID,
			Ref:                    p.ref,
			ModelProvider:          data.NewProvider,
			Model:                  data.NewModel,
			ReasoningEffortLevels:  data.ReasoningEffortLevels,
			SupportsReasoning:      data.SupportsReasoning,
			DefaultReasoningEffort: data.DefaultReasoningEffort,
			ContextUsed:            data.ContextUsed,
			ContextWindow:          data.ContextWindow,
			ContextPressure:        data.ContextPressure,
			ContextAssumed:         data.ContextAssumed,
			CompactionThreshold:    data.CompactionThreshold,
		})}
	case events.EventNextModelChanged:
		// An accepted pick folds into the same frame a committed switch does:
		// the client reducer cannot tell them apart, so the composer's label
		// moves at pick time exactly as it moves at the boundary.
		data := eventData[events.NextModelChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadModelChanged, appwire.ThreadModelChangedParams{
			ThreadID:               p.threadID,
			Ref:                    p.ref,
			ModelProvider:          data.Provider,
			Model:                  data.Model,
			ReasoningEffortLevels:  data.ReasoningEffortLevels,
			SupportsReasoning:      data.SupportsReasoning,
			DefaultReasoningEffort: data.DefaultReasoningEffort,
			ContextUsed:            data.ContextUsed,
			ContextWindow:          data.ContextWindow,
			ContextPressure:        data.ContextPressure,
			ContextAssumed:         data.ContextAssumed,
			CompactionThreshold:    data.CompactionThreshold,
		})}
	case events.EventReasoningEffortChanged:
		data := eventData[events.ReasoningEffortChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadReasoningEffortChanged, appwire.ThreadReasoningEffortChangedParams{
			ThreadID:        p.threadID,
			Ref:             p.ref,
			ReasoningEffort: data.ReasoningEffort,
		})}
	case events.EventVisionModelChanged:
		data := eventData[events.VisionModelChangedData](event.Data)
		return []AppNotification{p.notification(appwire.NotifyThreadVisionModelChanged, appwire.ThreadVisionModelChangedParams{
			ThreadID:    p.threadID,
			Ref:         p.ref,
			VisionModel: data.NewVisionModel,
		})}
	// The job lifecycle pair below is the ONLY job push on the wire, and it
	// serves every consumer: the webui folds it into subagent rows and uses it
	// as the jobs panel's refetch trigger, and the TUI applies it to its
	// transcript reducer. Job.JobID/Job.Status carry what a refetch trigger
	// needs, so no lighter-weight second notification exists for the same
	// instants (kata j7y6).
	case events.EventJobStarted:
		data := eventData[events.JobStartedData](event.Data)
		if data.JobType != "shell" {
			return nil
		}
		out := []AppNotification{p.notification(appwire.NotifyEvenerJobStarted, appwire.EvenerJobParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Job: appwire.EvenerJobInfo{
				JobID:            data.JobID,
				JobType:          data.JobType,
				Status:           data.Status,
				FromWatch:        data.FromWatch,
				Background:       data.Background,
				Command:          data.Command,
				Intent:           data.Intent,
				ParentDelegateID: data.ParentDelegateID,
				DelegateID:       data.DelegateID,
				Task:             data.Task,
				TranscriptRef:    data.TranscriptRef,
				OriginTurnID:     data.OriginTurnID,
				OriginToolCallID: data.OriginToolCallID,
				OriginItemID:     data.OriginItemID,
			},
		})}
		if data.RootSessionID != "" && data.TreeRevision > 0 {
			out = append(out, p.notification(appwire.NotifyEvenerJobsTreeUpdated, appwire.JobsTreeUpdatedParams{
				ThreadID: data.RootSessionID,
				Ref:      "local:" + data.RootSessionID,
				Revision: data.TreeRevision,
			}))
		}
		return out
	case events.EventJobFinished:
		data := eventData[events.JobFinishedData](event.Data)
		if data.JobType != "shell" {
			return nil
		}
		out := []AppNotification{p.notification(appwire.NotifyEvenerJobFinished, appwire.EvenerJobParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Job: appwire.EvenerJobInfo{
				JobID:            data.JobID,
				JobType:          data.JobType,
				Status:           data.Status,
				Reason:           data.Reason,
				ExhaustionBudget: data.ExhaustionBudget,
				ExhaustionLimit:  data.ExhaustionLimit,
				Resumable:        data.Resumable,
				ExitCode:         data.ExitCode,
				OutputBytes:      data.OutputBytes,
				TranscriptRef:    data.TranscriptRef,
				FromWatch:        data.FromWatch,
				Background:       data.Background,
				Command:          data.Command,
				Intent:           data.Intent,
				ParentDelegateID: data.ParentDelegateID,
				DelegateID:       data.DelegateID,
				Task:             data.Task,
				OriginTurnID:     data.OriginTurnID,
				OriginToolCallID: data.OriginToolCallID,
				OriginItemID:     data.OriginItemID,
			},
		})}
		if data.RootSessionID != "" && data.TreeRevision > 0 {
			out = append(out, p.notification(appwire.NotifyEvenerJobsTreeUpdated, appwire.JobsTreeUpdatedParams{
				ThreadID: data.RootSessionID,
				Ref:      "local:" + data.RootSessionID,
				Revision: data.TreeRevision,
			}))
		}
		return out
	case events.EventDelegateUpdated:
		data := eventData[events.DelegateUpdatedData](event.Data)
		// The owner's (root's) thread lists every delegate; a subagent's lists
		// the delegates in its subtree.
		listed := data.OwnerSessionID == p.threadID || slices.Contains(data.AncestorSessionIDs, p.threadID)
		if !listed || data.DelegateID == "" {
			return nil
		}
		incoming := appwireDelegateInfo(data)
		merged, changed := mergeAppwireDelegateInfo(p.delegates[data.DelegateID], incoming)
		if !changed {
			return nil
		}
		p.delegates[data.DelegateID] = appwire.CloneDelegateInfo(merged)
		return []AppNotification{p.notification(appwire.NotifyEvenerDelegateUpdated, appwire.EvenerDelegateParams{
			ThreadID: p.threadID,
			Ref:      p.ref,
			Delegate: appwire.CloneDelegateInfo(merged),
		})}
	case events.EventSessionEnd:
		data := eventData[events.SessionEndData](event.Data)
		// Only a real close ends the thread: an end with no state, or
		// closed, the states on which server/bridge.go's
		// sessionEventClosesSession closes the stored status. Any other value
		// leaves the session open for the next message and maps as a
		// SessionStart state does (openThreadStatus): an unrecognized value
		// reads idle.
		state := openThreadStatus(data.State)
		if data.State == "" || data.State == appwire.ThreadStatusClosed {
			state = appwire.ThreadStatusClosed
		}
		// A session end outlives no execution: the ended one's own event may
		// never arrive (a closing session stops emitting), so the frame
		// names the execution the projector held, read before the clear —
		// or the one the discarded execution end already ended, when the
		// root suppressed that end's status and only the session end
		// publishes the terminal word.
		ended := p.runningTurnID
		if ended == "" {
			ended = p.endedTurnID
		}
		p.runningTurnID = ""
		p.endedTurnID = ""
		out := []AppNotification{p.threadStatusEnded(state, ended)}
		if state == appwire.ThreadStatusClosed {
			// Still map[string]any, not appwire.ThreadClosedParams (kcb5):
			// data.Reason is empty whenever the source reported none (the type's
			// own doc comment), but this map always emits "reason" anyway;
			// Reason is tagged `omitempty` on the struct, so a typed literal
			// would drop the key when blank. Not provably byte-identical; left
			// as a map.
			out = append(out, p.notification(appwire.NotifyThreadClosed, map[string]any{
				"threadId": p.threadID,
				"ref":      p.ref,
				"reason":   data.Reason,
			}))
		}
		return out
	default:
		return nil
	}
}

func taskSummary(data *events.TaskSummaryData) *appwire.TaskSummary {
	if data == nil {
		return nil
	}
	return &appwire.TaskSummary{ID: data.ID, Description: data.Description}
}

func taskAggregate(data *events.TaskStateData) *appwire.TaskAggregate {
	if data == nil {
		return nil
	}
	return &appwire.TaskAggregate{
		Total:     data.Total,
		Done:      data.Done,
		Cancelled: data.Cancelled,
		Remaining: data.Remaining,
		Current:   taskSummary(data.Current),
	}
}

func goalState(data *events.GoalStateData) *appwire.GoalState {
	if data == nil {
		return nil
	}
	return &appwire.GoalState{Objective: data.Objective, Status: data.Status, Iterations: data.Iterations}
}

func appwireDelegateInfo(data events.DelegateUpdatedData) appwire.EvenerDelegateInfo {
	// The frame's prose is bounded with the same helper the activity read uses,
	// so a merge into a loaded row can never widen what the read capped. Task,
	// Description, Reason, Error and NotResumableReason share the delegate prose
	// cap; Model and the worktree branch/head use the shorter label cap, matching
	// the read row.
	out := appwire.EvenerDelegateInfo{
		DelegateID: data.DelegateID, OwnerSessionID: data.OwnerSessionID, RootSessionID: data.RootSessionID,
		ChildSessionID: data.ChildSessionID, ChildRef: data.ChildRef, TranscriptRef: data.TranscriptRef, ParentDelegateID: data.ParentDelegateID,
		Type: data.Type, Lifecycle: data.Lifecycle, Phase: data.Phase, Status: data.Status, Outcome: data.Outcome,
		Reason: activitybound.Truncate(data.Reason, activitybound.MaxDelegateProseRunes), Error: activitybound.Truncate(data.Error, activitybound.MaxDelegateProseRunes),
		Terminal: data.Terminal, Resumable: data.Resumable, NeedsAttention: data.NeedsAttention,
		NotResumableReason: activitybound.Truncate(data.NotResumableReason, activitybound.MaxDelegateProseRunes),
		RunGeneration:      data.RunGeneration, ProjectionRevision: data.ProjectionRevision,
		Task: activitybound.Truncate(data.Task, activitybound.MaxDelegateProseRunes), Description: activitybound.Truncate(data.Description, activitybound.MaxDelegateProseRunes), AgentType: data.AgentType,
		RequestedModel: data.RequestedModel, ResolvedProfileID: data.ResolvedProfileID, ResolvedModel: data.ResolvedModel,
		Model: activitybound.Truncate(data.Model, activitybound.MaxLabelRunes), ReasoningEffort: data.ReasoningEffort, OriginTurnID: data.OriginTurnID,
		OriginToolCallID: data.OriginToolCallID, OriginItemID: data.OriginItemID, RunStartedAt: data.RunStartedAt,
		RunEndedAt: data.RunEndedAt, LatestActivityAt: data.LatestActivityAt, RunningForMS: appwire.ClonePointer(data.RunningForMS),
		LatestIntent:              appwire.Excerpt(data.LatestIntent, appwire.MaxIntentRunes),
		DrainHeldByJobs:           data.DrainHeldByJobs,
		HoldSequence:              data.HoldSequence,
		RunningJobCount:           data.RunningJobCount,
		OldestRunningJobStartedAt: data.OldestRunningJobStartedAt,
		DrainHeldBySubagents:      data.DrainHeldBySubagents,
		RunningSubagentCount:      data.RunningSubagentCount,
		QuietForMS:                appwire.ClonePointer(data.QuietForMS), DurationMS: appwire.ClonePointer(data.DurationMS), PacketKind: data.PacketKind,
		Message: append(json.RawMessage(nil), data.Message...), StructuredResult: append(json.RawMessage(nil), data.StructuredResult...),
		StructuredValid: appwire.ClonePointer(data.StructuredValid), StructuredReason: data.StructuredReason,
		Warnings: append([]string(nil), data.Warnings...), Diagnostics: append([]string(nil), data.Diagnostics...),
		ExhaustionBudget: data.ExhaustionBudget, ExhaustionLimit: data.ExhaustionLimit,
		ExhaustionResumable: appwire.ClonePointer(data.ExhaustionResumable), DelegationAllowance: data.DelegationAllowance,
		ParentWatchGranted: data.ParentWatchGranted,
	}
	// The logical owner is the nearest ancestor session when there is one, else
	// the physical root. It is the same value sessionActivityDelegateOwner
	// derives from the durable tree, but the runtime already put it on the frame.
	out.LogicalOwnerSessionID = data.OwnerSessionID
	if len(data.AncestorSessionIDs) > 0 {
		out.LogicalOwnerSessionID = data.AncestorSessionIDs[0]
	}
	// A settled reported packet carries the same bounded preview the read
	// projects. An open run still owns its predecessor's packet, so only the
	// reported kind with a terminal run qualifies.
	if data.PacketKind == activitybound.PacketReported && data.Terminal && len(data.Message) > 0 {
		out.ReportPreview, out.ReportPreviewTruncated = activitybound.ReportPreview(data.Message)
	}
	if data.Usage != nil {
		out.Usage = &appwire.EvenerUsage{
			InputTokens: data.Usage.InputTokens, OutputTokens: data.Usage.OutputTokens,
			CacheReadTokens: data.Usage.CacheReadTokens, TotalTokens: data.Usage.TotalTokens,
		}
	}
	if data.Worktree != nil {
		out.Worktree = &appwire.JobActivityWorktree{
			Path:    activitybound.Truncate(data.Worktree.Path, activitybound.MaxDelegateProseRunes),
			Branch:  activitybound.Truncate(data.Worktree.Branch, activitybound.MaxLabelRunes),
			HeadSHA: activitybound.Truncate(data.Worktree.HeadSHA, activitybound.MaxLabelRunes),
			Ahead:   data.Worktree.Ahead, Dirty: data.Worktree.Dirty,
		}
	}
	return out
}

func mergeAppwireDelegateInfo(current, incoming appwire.EvenerDelegateInfo) (appwire.EvenerDelegateInfo, bool) {
	// The two facets are ordered separately. Read delegateFacetOrder for the
	// rule; this is the place both halves of it run.
	durableWins := current.DelegateID == "" || incoming.ProjectionRevision > current.ProjectionRevision
	merged := appwire.CloneDelegateInfo(current)
	if durableWins {
		merged = appwire.CloneDelegateInfo(incoming)
	}
	activityMoved := false
	if delegateActivityAfter(incoming.LatestActivityAt, merged.LatestActivityAt) {
		merged.LatestActivityAt = incoming.LatestActivityAt
		activityMoved = true
	}
	if delegateActivityAfter(current.LatestActivityAt, merged.LatestActivityAt) {
		merged.LatestActivityAt = current.LatestActivityAt
	}
	// The hold comes from the two original samples, never from the durable
	// winner: a newer revision does not mean a newer hold sample.
	holdMoved := applyDelegateHold(&merged, current, incoming)
	if current.DelegateID == "" || durableWins || activityMoved {
		return merged, true
	}
	if !holdMoved {
		return current, false
	}
	return merged, true
}

// delegateFacetOrder is the rule both hosts obey, written once:
//
//   - Durable fields (revision, status, lifecycle, report, timestamps) are
//     ordered by ProjectionRevision. A higher revision is a newer row.
//   - The drain hold (DrainHeldByJobs, RunningJobCount,
//     OldestRunningJobStartedAt, DrainHeldBySubagents, RunningSubagentCount,
//     HoldSequence) is ordered by HoldSequence alone, from the two samples
//     being merged, within the current source epoch.
//
// The two orders are independent because they answer different questions. A
// projection revision says "this row snapshot is current"; it says nothing
// about which hold sample was taken later. The hold's edges move no durable
// field at all, so they publish at the revision the row already carries, and a
// publisher that sampled the hold and paused can deliver an older sample after
// a newer one. Ordering the hold by revision therefore both drops edges (same
// revision) and rolls the wait back (higher revision, older sample).
//
// HoldSequence is assigned where the source samples the hold, under the lock
// that guards the live state, so it is monotonic within the control of one
// source. That is the "source epoch": a counter that restarts (a new daemon, a
// two of them. A zero sequence means "no sample ever differed" — it can fill an
// empty row but never displaces a numbered sample.
//
// The order is applied in one place per host: mergeAppwireDelegateInfo here,
// and the activity store's read, frame, buffered-frame and transcript merges on
// the client. Both hosts must compare the two original samples; comparing a
// winner against itself can never disagree.
func applyDelegateHold(dst *appwire.EvenerDelegateInfo, current, incoming appwire.EvenerDelegateInfo) bool {
	newer := incoming
	if current.HoldSequence > incoming.HoldSequence {
		newer = current
	}
	// A strictly newer sequence is news even when the displayed fields match: a
	// client that saw an intervening hold (a shorter count, from a read that
	// beat this sample through) needs this sample's sequence to clear it. An
	// exact duplicate — same sequence — stays suppressed.
	changed := dst.HoldSequence != newer.HoldSequence ||
		dst.DrainHeldByJobs != newer.DrainHeldByJobs ||
		dst.RunningJobCount != newer.RunningJobCount ||
		dst.OldestRunningJobStartedAt != newer.OldestRunningJobStartedAt ||
		dst.DrainHeldBySubagents != newer.DrainHeldBySubagents ||
		dst.RunningSubagentCount != newer.RunningSubagentCount
	dst.DrainHeldByJobs = newer.DrainHeldByJobs
	dst.RunningJobCount = newer.RunningJobCount
	dst.OldestRunningJobStartedAt = newer.OldestRunningJobStartedAt
	dst.DrainHeldBySubagents = newer.DrainHeldBySubagents
	dst.RunningSubagentCount = newer.RunningSubagentCount
	dst.HoldSequence = newer.HoldSequence
	return changed
}

func delegateActivityAfter(candidate, current string) bool {
	if strings.TrimSpace(candidate) == "" {
		return false
	}
	if strings.TrimSpace(current) == "" {
		return true
	}
	candidateAt, candidateErr := time.Parse(time.RFC3339Nano, candidate)
	currentAt, currentErr := time.Parse(time.RFC3339Nano, current)
	return candidateErr == nil && currentErr == nil && candidateAt.After(currentAt)
}

func (p *AppEventProjector) notification(method string, params any) AppNotification {
	// Every notification carries an AppWire method name the hub routes on. The
	// callers all pass a non-empty appwire.Notify* constant; an empty method
	// would produce an unroutable wire frame.
	invariant.Hold(method != "", "appprojector: notification with empty method (threadID=%q)", p.threadID)
	if invariant.Enabled {
		// The daemon restamps every notification's threadId/ref with its
		// authoritative fanout target (server.stampAppNotificationTarget), so
		// params must be either a struct implementing NotificationTargeted or
		// a map carrying the keys — anything else would ship untargeted.
		switch params.(type) {
		case appwire.NotificationTargeted, map[string]any:
		default:
			invariant.Hold(false, "appprojector: %s params %T cannot carry a notification target", method, params)
		}
	}
	return AppNotification{ThreadID: p.threadID, Method: method, Params: params}
}

// openThreadStatus normalizes a restored or resting status to one of the
// non-closed statuses a thread can carry while it stays open for the next
// message: idle, awaiting, systemError (a session resting on a failed turn,
// #2514) or active. An unrecognized value reads idle, matching a fresh
// session's default.
func openThreadStatus(state string) string {
	switch state {
	case appwire.ThreadStatusIdle, appwire.ThreadStatusAwaiting, appwire.ThreadStatusSystemError, appwire.ThreadStatusActive:
		return state
	}
	return appwire.ThreadStatusIdle
}

// threadStatus is a thread/status/changed carrying the running execution's
// TurnID when the thread is active.
func (p *AppEventProjector) threadStatus(status string) AppNotification {
	return p.threadStatusEnded(status, "")
}

// threadStatusEnded is threadStatus naming the turn a terminal status
// ended, empty when it ended none.
func (p *AppEventProjector) threadStatusEnded(status string, endedTurnID string) AppNotification {
	params := appwire.ThreadStatusChangedParams{
		ThreadID:    p.threadID,
		Ref:         p.ref,
		Status:      appwire.ThreadStatus{Type: status},
		EndedTurnID: endedTurnID,
	}
	if status == appwire.ThreadStatusActive {
		params.ActiveTurnID = p.runningTurnID
	}
	return p.notification(appwire.NotifyThreadStatusChanged, params)
}

func eventData[T events.EventData](data events.EventData) T {
	typed, _ := data.(T)
	return typed
}
