package tasktool

import (
	"context"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
)

// State is the task-list mutation snapshot carried to human clients.
// Started is present for every in_progress task in a mutation snapshot. It is
// true only when this call transitioned that task into progress (explicitly or
// by auto-advance), letting the frontend distinguish that from an existing
// current task or a status reassertion without changing the model-facing tool
// schema or the persisted Task shape. Settled is the terminal-status analogue:
// present for every done or cancelled task in a mutation snapshot, true only
// when this call transitioned that task into its terminal status (the
// pre-call status differed), so the frontend can render a re-asserted settle
// as an annotation rather than as fresh news.
type State struct {
	taskpkg.Task
	Started *bool `json:"started,omitempty"`
	Settled *bool `json:"settled,omitempty"`
}

// StateSnapshot renders the native task_list State: each task plus the
// started/settled markers for the statuses those markers describe.
func StateSnapshot(tasks []taskpkg.Task, started map[int]bool, settled map[int]bool) []State {
	snapshot := make([]State, len(tasks))
	for i, task := range tasks {
		snapshot[i].Task = task
		switch task.Status {
		case taskpkg.TaskInProgress:
			transitioned := started[task.ID]
			snapshot[i].Started = &transitioned
		case taskpkg.TaskDone, taskpkg.TaskCancelled:
			settledThisCall := settled[task.ID]
			snapshot[i].Settled = &settledThisCall
		}
	}
	return snapshot
}

// Mutation is the headless outcome of applying one task_list mutation.
// After is the final store snapshot, including a completed task's
// auto-advanced successor; Added holds the tasks this call appended; and
// Started/Settled are the transition markers StateSnapshot renders.
// CompletedAny, ManualStartedID and AutoAdvancedID let the native session
// reproduce its steering. A surface that returns the snapshot inline ignores
// them and observes the same current and next task through the snapshot.
type Mutation struct {
	After           []taskpkg.Task
	Added           []taskpkg.Task
	Started         map[int]bool
	Settled         map[int]bool
	CompletedAny    bool
	ManualStartedID int
	AutoAdvancedID  int
	AutoAdvanceErr  error
}

// Host is the lock-free capability surface the task_list handler needs from
// its owning session. Implementations own their own synchronization.
type Host interface {
	Store() *taskpkg.TaskStore
	MarkUsed()
	Emit(data events.EventData)
	Steer(text, kind string) error
	BlockingDelegateIDs() []string
	SendCompletionSteering(blockingDelegateIDs []string, allDone bool) error
}

// handlerHooks holds optional scheduling seams used only by package tests.
type handlerHooks struct {
	beforeBareTaskView    func()
	afterFailedTaskReload func()
	beforeAutoAdvance     func()
}

// MutateAndPublish runs mutation inside store.MutateAndPublish and returns its
// computed tool result.
func MutateAndPublish(store *taskpkg.TaskStore, mutation func(epoch, revision uint64) (any, error)) (any, error) {
	var result any
	err := store.MutateAndPublish(func(epoch, revision uint64) error {
		var err error
		result, err = mutation(epoch, revision)
		return err
	})
	return result, err
}

// ApplyMutation applies one decoded task_list mutation headlessly:
// add-only appends, add+update and update-only apply as one batch, and a
// settled task auto-advances the first eligible open task when the caller
// started none and nothing is current. It performs no steering, event
// publication, or output formatting; its callers own those.
func ApplyMutation(store *taskpkg.TaskStore, adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, beforeAutoAdvance func()) (Mutation, error) {
	if len(updates) == 0 {
		added, err := store.Append(adds)
		if err != nil {
			return Mutation{}, err
		}
		return Mutation{After: store.View(), Added: added}, nil
	}

	var snapshot taskpkg.TaskUpdateSnapshot
	var err error
	if len(adds) == 0 {
		snapshot, err = store.Update(updates)
	} else {
		snapshot, err = store.ApplyBatch(adds, updates)
	}
	if err != nil {
		return Mutation{}, err
	}
	result := Mutation{
		After:   snapshot.After,
		Settled: snapshot.Settled,
		Started: make(map[int]bool),
	}

	// Classify each ID from the final status the store applied, so duplicate
	// entries cannot steer a task that ended completed or suppress
	// auto-advance after the final state is known.
	previous := make(map[int]taskpkg.TaskStatus, len(snapshot.Before))
	for _, task := range snapshot.Before {
		previous[task.ID] = task.Status
	}
	afterByID := make(map[int]taskpkg.Task, len(snapshot.After))
	for _, task := range snapshot.After {
		afterByID[task.ID] = task
	}
	seenIDs := make(map[int]struct{}, len(updates))
	for _, u := range updates {
		if _, seen := seenIDs[u.ID]; seen {
			continue
		}
		seenIDs[u.ID] = struct{}{}
		if snapshot.Settled[u.ID] {
			result.CompletedAny = true
		}
		if afterByID[u.ID].Status == taskpkg.TaskInProgress && previous[u.ID] != taskpkg.TaskInProgress {
			result.Started[u.ID] = true
			result.ManualStartedID = u.ID
		}
	}
	if len(adds) > 0 && len(snapshot.After) >= len(snapshot.Before) {
		result.Added = snapshot.After[len(snapshot.Before):]
	}

	// Auto-advance unless the agent already picked what to do next, or
	// another task is still the current one. Starting a second in_progress
	// task would be refused by the store, so leave the active task alone.
	summary := taskpkg.Summarize(result.After)
	if result.CompletedAny && result.ManualStartedID == 0 && summary.Current == nil {
		eligible := store.NextEligible()
		if len(eligible) > 0 {
			next := eligible[0]
			if beforeAutoAdvance != nil {
				beforeAutoAdvance()
			}
			auto, err := store.Update([]taskpkg.TaskUpdate{{ID: next.ID, Status: taskpkg.TaskInProgress}})
			if err != nil {
				result.AutoAdvanceErr = err
			} else {
				result.After = auto.After
				result.Started[next.ID] = true
				result.AutoAdvancedID = next.ID
			}
		}
	}
	return result, nil
}

// Register installs the task_list tool in reg using register.
func Register(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, effortLevels []string, host Host) error {
	return registerWithHooks(reg, register, effortLevels, host, handlerHooks{})
}

func registerWithHooks(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, effortLevels []string, host Host, hooks handlerHooks) error {
	if register == nil {
		register = func(r *tool.Registry, t tool.RegisteredTool) error { return r.Register(t) }
	}
	return register(reg, tool.RegisteredTool{
		Definition:    tool.DefTaskList(effortLevels),
		NormalizeArgs: NormalizeArgs,
		PreValidate:   ValidateArgs,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			host.MarkUsed()
			store := host.Store()
			adds, updates, err := Decode(args, true)
			if err != nil {
				return nil, err
			}
			if err := store.LoadError(); err != nil {
				// A first load can fail transiently before the task file is
				// readable again. Retry the existing read path here; a continued
				// failure leaves the store fenced and preserves its bytes.
				if reloadErr := store.Load(); reloadErr != nil {
					if hooks.afterFailedTaskReload != nil {
						hooks.afterFailedTaskReload()
					}
					return nil, fmt.Errorf("%w: %w", taskpkg.ErrTaskStoreUnavailable, reloadErr)
				}
			}
			if len(adds) == 0 && len(updates) == 0 {
				// Bare or all-empty call: view. (Empty arrays decode to nil
				// slices; a mutation with nothing to mutate is the view.)
				if hooks.beforeBareTaskView != nil {
					hooks.beforeBareTaskView()
				}
				tasks, err := store.ViewWithError()
				if err != nil {
					return nil, err
				}
				return tool.StateResult{Output: FormatList(tasks), State: tasks}, nil
			}

			return MutateAndPublish(store, func(epoch, revision uint64) (any, error) {
				mutation, err := ApplyMutation(store, adds, updates, hooks.beforeAutoAdvance)
				if err != nil {
					return nil, err
				}
				if len(updates) == 0 {
					// Adds only: terse acknowledgement with assigned task IDs.
					// Newly added tasks stay open until started. The current
					// task is announced via a separate SYSTEM-REMINDER steering
					// message when the agent actually transitions one to
					// in_progress, either manually or via auto-advance.
					summary := taskpkg.Summarize(mutation.After)
					host.Emit(UpdatedData(summary, "", epoch, revision))
					return tool.StateResult{
						Output: fmt.Sprintf("Added %d task(s)%s. Progress: %s.", len(mutation.Added), FormatAddedTaskIDs(mutation.Added), summary.ProgressText()),
						State:  mutation.After,
					}, nil
				}

				// afterByID serves the steering lookup: one pass over the
				// snapshot instead of a scan per purpose.
				afterByID := make(map[int]taskpkg.Task, len(mutation.After))
				for _, t := range mutation.After {
					afterByID[t.ID] = t
				}

				var postCommitErr error
				var postCommitAdvice string
				// If the agent explicitly started a task, fire its current-task
				// steering so the SYSTEM-REMINDER for the new task shows up on
				// the next turn.
				if mutation.ManualStartedID != 0 {
					// Inside the task_list handler: the tool is registered by
					// construction, so the steering may name it.
					if err := host.Steer(sysmsg.FormatCurrentTaskSteering(afterByID[mutation.ManualStartedID], true), events.SteeringKindCurrentTask); err != nil {
						postCommitErr = fmt.Errorf("post-commit current-task steering failed: %w", err)
						postCommitAdvice = "The task update was committed, but the current-task reminder was not delivered; inspect the committed task state before choosing the next update."
					}
				}
				// Auto-advance ran in the shared mutation. A success is
				// announced with the same current-task steering as a manual
				// start; a failure is post-commit advice, never a tool error.
				if mutation.AutoAdvanceErr != nil {
					postCommitErr = fmt.Errorf("post-commit auto-advance failed: %w", mutation.AutoAdvanceErr)
					postCommitAdvice = "The terminal update was committed, but the next-task update failed; inspect the committed task state and resolve the reported cause before choosing the next task update."
				} else if mutation.AutoAdvancedID != 0 {
					if err := host.Steer(sysmsg.FormatCurrentTaskSteering(afterByID[mutation.AutoAdvancedID], true), events.SteeringKindCurrentTask); err != nil {
						postCommitErr = fmt.Errorf("post-commit auto-advance steering failed: %w", err)
						postCommitAdvice = "The terminal update and auto-advance were committed, but the current-task reminder was not delivered; inspect the committed task state before choosing the next update."
					}
				}

				summary := taskpkg.Summarize(mutation.After)
				if !mutation.CompletedAny && mutation.ManualStartedID == 0 {
					host.Emit(UpdatedData(summary, "", epoch, revision))
					return tool.StateResult{
						// Every successful mutation output carries Progress:
						// the card's footer (aggregate, meter, and the
						// Open-list affordance) renders from it, so a mixed
						// add + non-terminal update must not lose the footer.
						Output: fmt.Sprintf("%s Progress: %s.", FormatMutationAck(mutation.Added, updates), summary.ProgressText()),
						State:  StateSnapshot(mutation.After, mutation.Started, mutation.Settled),
					}, nil
				}

				var msg strings.Builder
				msg.WriteString(FormatMutationAck(mutation.Added, updates))
				msg.WriteString(" ")
				if mutation.CompletedAny && mutation.ManualStartedID == 0 && summary.Current == nil {
					// No eligible task and nothing remains open or in_progress:
					// signal the agent that the list is exhausted. A successful
					// auto-advance leaves a current task, and a failed one has
					// its own reported cause, so neither reaches this branch.
					if len(store.NextEligible()) == 0 && summary.NoActionableTasks() && summary.Total > 0 {
						blockingDelegateIDs := host.BlockingDelegateIDs()
						if err := host.SendCompletionSteering(blockingDelegateIDs, summary.AllDone()); err != nil {
							postCommitErr = fmt.Errorf("post-commit task-completion steering failed: %w", err)
							postCommitAdvice = "The terminal update was committed, but the completion reminder was not delivered; inspect the committed task state before choosing the next task update."
						} else if len(blockingDelegateIDs) == 0 {
							if summary.AllDone() {
								msg.WriteString("All tasks complete. ")
							} else {
								msg.WriteString("No actionable tasks remain. ")
							}
						} else {
							if summary.AllDone() {
								msg.WriteString("All tasks complete; waiting for delegate(s) ")
							} else {
								msg.WriteString("No actionable tasks remain; waiting for delegate(s) ")
							}
							msg.WriteString(strings.Join(blockingDelegateIDs, ", "))
							msg.WriteString(". ")
						}
					}
				}

				host.Emit(UpdatedData(summary, "", epoch, revision))
				if postCommitErr != nil {
					msg.WriteString(postCommitErr.Error())
					msg.WriteString(" ")
					msg.WriteString(postCommitAdvice)
					msg.WriteString(" ")
				}
				fmt.Fprintf(&msg, "Progress: %s.", summary.ProgressText())
				return tool.StateResult{Output: msg.String(), State: StateSnapshot(mutation.After, mutation.Started, mutation.Settled)}, nil
			})
		},
	})
}

// StateData is the single conversion from transport-neutral task semantics to
// event task state, shared by start seeds and mutation carriers.
func StateData(summary taskpkg.ListSummary) events.TaskStateData {
	data := events.TaskStateData{
		Total:     summary.Total,
		Done:      summary.Done,
		Cancelled: summary.Cancelled,
		Remaining: summary.Remaining,
	}
	if summary.Current != nil {
		data.Current = &events.TaskSummaryData{
			ID:          summary.Current.ID,
			Description: summary.Current.Description,
		}
	}
	return data
}

// UpdatedData builds the task-updated event payload for summary and its
// publication metadata.
func UpdatedData(summary taskpkg.ListSummary, taskStoreOwnerSessionID string, publicationEpoch, publicationRevision uint64) events.TaskUpdatedData {
	state := StateData(summary)
	return events.TaskUpdatedData{
		Total:                   state.Total,
		Done:                    state.Done,
		Cancelled:               state.Cancelled,
		Remaining:               state.Remaining,
		Current:                 state.Current,
		TaskStoreOwnerSessionID: taskStoreOwnerSessionID,
		TaskPublicationEpoch:    publicationEpoch,
		TaskPublicationRevision: publicationRevision,
	}
}
