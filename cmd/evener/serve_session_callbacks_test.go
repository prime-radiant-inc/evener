package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// serveEventTap receives every session event the daemon's bridge drains, so a
// test can wait for the event a callback is meant to provoke.
type serveEventTap struct{ events chan events.SessionEvent }

// tapServeEvents installs the tap over deps' bridge. The tap never blocks the
// bridge: an event past the buffer is dropped, and no test emits that many.
func tapServeEvents(deps *serveDeps) *serveEventTap {
	tap := &serveEventTap{events: make(chan events.SessionEvent, 4096)}
	bridge := deps.bridge
	deps.bridge = func(s serveServer, sess *agent.Session, observer func(events.SessionEvent), onDrained func()) {
		bridge(s, sess, func(ev events.SessionEvent) {
			select {
			case tap.events <- ev:
			default:
			}
			if observer != nil {
				observer(ev)
			}
		}, onDrained)
	}
	return tap
}

// await returns the first event of the kind, discarding earlier ones. A kind
// that never arrives fails the test after the bound.
func (tap *serveEventTap) await(t *testing.T, kind events.EventKind) events.SessionEvent {
	t.Helper()
	timeout := time.After(30 * time.Second) // TRIPWIRE: the scripted session only stalls on a real hang.
	for {
		select {
		case ev := <-tap.events:
			if ev.Kind == kind {
				return ev
			}
		case <-timeout:
			t.Fatalf("no %s event reached the daemon's bridge", kind)
		}
	}
}

// scriptedServeClient gives deps a client whose provider answers from adapter.
func scriptedServeClient(t *testing.T, deps *serveDeps, adapter *scriptedProvider) {
	t.Helper()
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		return scriptedRegistryClient(t, adapter), func() error { return nil }, nil
	}
}

// serveRPC runs a real serve and, once the daemon is up, hands inspect the live
// session's id, its ref and a caller that sends AppWire requests through the
// daemon's own router. The daemon is shut down when inspect returns.
func serveRPC(t *testing.T, deps serveDeps, state *clearTestState, args []string, inspect func(sessionID, ref string, call func(method string, params any) (any, error))) {
	t.Helper()
	deps.serveLogOut = io.Discard
	if err := serveUntilShutdown(t, deps, state, args, func() {
		id := state.session(0).ID()
		inspect(id, appwire.LocalRef(id).String(), func(method string, params any) (any, error) {
			return dispatchDaemonRPC(state.srv, method, params)
		})
	}); err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func mustRPC[T any](t *testing.T, call func(string, any) (any, error), method string, params any) T {
	t.Helper()
	out, err := call(method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	got, ok := out.(T)
	if !ok {
		t.Fatalf("%s result is %T", method, out)
	}
	return got
}

// A human's decision on a sandbox escalation reaches the live session's pending
// escalation as given: an approval lets the one denied read through, a denial
// leaves the model with the denial.
func TestServeResolvesASandboxEscalationAsTheHumanDecided(t *testing.T) {
	for _, tc := range []struct {
		name    string
		approve bool
	}{
		{name: "approve", approve: true},
		{name: "deny", approve: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const secret = "ESCALATION-SECRET-4f2a91"
			outside := filepath.Join(testfs.CanonicalTempDir(t), "secret.txt")
			if err := os.WriteFile(outside, []byte(secret), 0o644); err != nil {
				t.Fatal(err)
			}
			deps, state, args := newClearServeDeps(t)
			adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return scriptedToolCalls(scriptedReadFileCall("read_outside", outside))
				},
				func(llm.Request) llm.Response { return scriptedCommunicate("done") },
			}}
			scriptedServeClient(t, &deps, adapter)
			tap := tapServeEvents(&deps)
			facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
			deps.provisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
				return cmdutil.ProvisionSandboxWithHost(env, cfg, cwd, facts)
			}
			// A human is watching, which is what lets a denial escalate at all.
			deps.subscriberCount = func(serveServer, string) int { return 1 }

			serveRPC(t, deps, state, append(args, "--sandbox", "restricted"), func(id, ref string, call func(string, any) (any, error)) {
				mustRPC[appwire.TurnStartResponse](t, call, appwire.MethodTurnStart, appwire.TurnStartParams{
					Ref: ref, ClientMutationID: "read-outside", ExpectedInstanceID: id,
					Input: []appwire.InputItem{{Type: "text", Text: "read the file"}},
				})
				requested := tap.await(t, events.EventSandboxEscalationRequested).Data.(events.SandboxEscalationRequestedData)
				pending := state.srv.envelopeSource.PendingEscalations()
				if len(pending) != 1 || pending[0].EscalationID != requested.EscalationID || pending[0].Tool != requested.Tool {
					t.Fatalf("pending escalations = %+v, want the one the session raised: %+v", pending, requested)
				}
				mustRPC[appwire.EmptyResponse](t, call, appwire.MethodEvenerSandboxEscalationResolve, appwire.SandboxEscalationResolveParams{
					Ref: ref, EscalationID: requested.EscalationID, Approve: tc.approve,
				})
				tap.await(t, events.EventExecutionEnded)
			})

			adapter.mu.Lock()
			defer adapter.mu.Unlock()
			if len(adapter.requests) < 2 {
				t.Fatalf("model saw %d requests, want the turn to continue past the tool call", len(adapter.requests))
			}
			seen := strings.Contains(messagesText(adapter.requests[1].Messages), secret)
			if seen != tc.approve {
				t.Fatalf("model saw the file's content = %v after approve=%v", seen, tc.approve)
			}
		})
	}
}

// holdServeTurn gives deps a provider that parks every model call until the
// returned release runs or the turn is cancelled, so a turn stays in flight for
// as long as the test needs one. Release before the daemon shuts down.
func holdServeTurn(deps *serveDeps) (adapter *shutdownBlockingAdapter, release func()) {
	adapter = &shutdownBlockingAdapter{entered: make(chan struct{}, 1), cancelled: make(chan struct{}, 1), release: make(chan struct{})}
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client := llm.NewClient()
		client.Register(adapter)
		return client, func() error { return nil }, nil
	}
	var once sync.Once
	return adapter, func() { once.Do(func() { close(adapter.release) }) }
}

// startHeldTurn starts a turn through turn/start and returns once the provider
// holds it.
func startHeldTurn(t *testing.T, adapter *shutdownBlockingAdapter, call func(string, any) (any, error), id, ref string) {
	t.Helper()
	mustRPC[appwire.TurnStartResponse](t, call, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: ref, ClientMutationID: "held-turn", ExpectedInstanceID: id,
		Input: []appwire.InputItem{{Type: "text", Text: "hold"}},
	})
	select {
	case <-adapter.entered:
	case <-time.After(30 * time.Second): // TRIPWIRE: the scripted provider is called as soon as the turn starts.
		t.Fatal("the started turn never reached the provider")
	}
}

// The retry-safe turn callbacks act on the live session as their names say. The
// queue is the observable: steering never enters it, a queued message does, a
// cancel takes out exactly the entry it names, and a drain empties the queue
// into the running turn.
func TestServeTurnCallbacksActOnTheLiveSessionsQueue(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	adapter, release := holdServeTurn(&deps)
	queue := func() appwire.QueueState {
		q, _, _ := state.srv.envelopeSource.ClientMutationProjectionSnapshot()
		return q
	}

	serveRPC(t, deps, state, args, func(id, ref string, call func(string, any) (any, error)) {
		defer release()
		startHeldTurn(t, adapter, call, id, ref)
		text := func(s string) []appwire.InputItem { return []appwire.InputItem{{Type: "text", Text: s}} }

		steered := mustRPC[appwire.TurnSteerResponse](t, call, appwire.MethodTurnSteer, appwire.TurnSteerParams{
			Ref: ref, ClientMutationID: "steer", ExpectedInstanceID: id, Input: text("steer"),
		})
		if steered.Receipt.InstanceID != id || len(steered.Receipt.QueueEntryIDs) != 0 || queue().Depth != 0 {
			t.Fatalf("steer receipt %+v with queue depth %d: steering must not queue", steered.Receipt, queue().Depth)
		}

		first := mustRPC[appwire.TurnQueueResponse](t, call, appwire.MethodTurnQueue, appwire.TurnQueueParams{
			Ref: ref, ClientMutationID: "queue-first", ExpectedInstanceID: id, Input: text("queued first"),
		})
		second := mustRPC[appwire.TurnQueueResponse](t, call, appwire.MethodTurnQueue, appwire.TurnQueueParams{
			Ref: ref, ClientMutationID: "queue-second", ExpectedInstanceID: id,
			Input: append(text("queued second"), appwire.InputItem{Type: "image", MediaType: "image/png", Data: []byte("png")}),
		})
		if first.Receipt.InstanceID != id || len(first.Receipt.QueueEntryIDs) != 1 || len(second.Receipt.QueueEntryIDs) != 1 {
			t.Fatalf("queue receipts = %+v, %+v, want one entry each on session %s", first.Receipt, second.Receipt, id)
		}
		firstID, secondID := first.Receipt.QueueEntryIDs[0], second.Receipt.QueueEntryIDs[0]
		if q := queue(); !slices.Equal(q.IDs, []string{firstID, secondID}) || !slices.Equal(q.Texts, []string{"queued first", "queued second"}) || !slices.Equal(q.ImageCounts, []int{0, 1}) {
			t.Fatalf("queue = %+v, want both entries in order with the image on the second", q)
		}

		// Cancel names the second entry by position and id: dropping either
		// would remove the first one instead.
		cancelled := mustRPC[appwire.TurnCancelQueuedResponse](t, call, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{
			Ref: ref, ClientMutationID: "cancel", ExpectedInstanceID: id, Index: 1, ExpectedEntryID: secondID,
		})
		if cancelled.RemovedText != "queued second" || cancelled.RemovedImages != 1 || !slices.Equal(cancelled.Receipt.QueueEntryIDs, []string{secondID}) {
			t.Fatalf("cancel removed %q with %d images, receipt %+v, want the second entry", cancelled.RemovedText, cancelled.RemovedImages, cancelled.Receipt)
		}
		if q := queue(); !slices.Equal(q.IDs, []string{firstID}) {
			t.Fatalf("queue after cancel = %+v, want only the first entry", q)
		}

		drained := mustRPC[appwire.TurnDrainAsSteerResponse](t, call, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
			Ref: ref, ClientMutationID: "drain", ExpectedInstanceID: id, ExpectedQueueRevision: queue().Revision,
		})
		if !slices.Equal(drained.Receipt.QueueEntryIDs, []string{firstID}) || !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, []string{"queue-first"}) || queue().Depth != 0 {
			t.Fatalf("drain receipt %+v with queue %+v, want the first entry consumed and the queue empty", drained.Receipt, queue())
		}

		// Composer input rides the drain: with nothing queued it is all there is
		// to fold, and the drain without it has nothing to do.
		withInput := mustRPC[appwire.TurnDrainAsSteerResponse](t, call, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
			Ref: ref, ClientMutationID: "drain-input", ExpectedInstanceID: id, ExpectedQueueRevision: queue().Revision, Input: text("composer"),
		})
		if withInput.Receipt.InstanceID != id || withInput.Receipt.TurnID == "" {
			t.Fatalf("drain with composer input receipt = %+v, want a steering turn on session %s", withInput.Receipt, id)
		}
	})
}

// thread/compact/start compacts the live session's own history.
func TestServeCompactRequestCompactsTheLiveSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	scriptedServeClient(t, &deps, &scriptedProvider{name: "openai"})
	tap := tapServeEvents(&deps)

	serveRPC(t, deps, state, args, func(id, ref string, call func(string, any) (any, error)) {
		mustRPC[appwire.TurnStartResponse](t, call, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref: ref, ClientMutationID: "first-turn", ExpectedInstanceID: id,
			Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
		})
		tap.await(t, events.EventExecutionEnded)

		mustRPC[appwire.EmptyResponse](t, call, appwire.MethodThreadCompactStart, appwire.ThreadCompactStartParams{Ref: ref})
		if got := tap.await(t, events.EventContextCompaction).SessionID; got != id {
			t.Fatalf("compaction event belongs to session %q, want %q", got, id)
		}
	})
}

// The settings RPCs change the live session, and the thread the daemon serves
// reports what the session now has.
func TestServeSettingsRPCsChangeTheLiveSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)

	serveRPC(t, deps, state, args, func(id, ref string, call func(string, any) (any, error)) {
		sess := state.session(0)
		mustRPC[appwire.EmptyResponse](t, call, appwire.MethodThreadReasoningEffortSet, appwire.ThreadReasoningEffortSetParams{Ref: ref, ReasoningEffort: "low"})
		if got := sess.ReasoningEffort(); got != "low" {
			t.Fatalf("session reasoning effort = %q, want low", got)
		}
		mustRPC[appwire.EmptyResponse](t, call, appwire.MethodThreadVisionModelSet, appwire.ThreadVisionModelSetParams{Ref: ref, VisionModel: "off"})
		if got := sess.VisionModel(); got != "off" {
			t.Fatalf("session vision model = %q, want off", got)
		}
		const name = "fixture-session-name"
		mustRPC[appwire.EmptyResponse](t, call, appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: ref, Name: name})
		if got := sess.Meta().Name; got != name {
			t.Fatalf("session name = %q, want %q", got, name)
		}
		source := state.srv.envelopeSource
		effort, _, _, _ := source.ReasoningInfo()
		if effort != "low" || source.VisionModel() != "off" || source.SessionMeta().Name != name {
			t.Fatalf("envelope reports effort %q, vision model %q, name %q", effort, source.VisionModel(), source.SessionMeta().Name)
		}
	})
}

// The notes, URL and goal RPCs act on the live session.
func TestServeNotesURLsAndGoalRPCsActOnTheLiveSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	adapter, release := holdServeTurn(&deps)
	stateDir := args[slices.Index(args, "--state-dir")+1]

	serveRPC(t, deps, state, args, func(id, ref string, call func(string, any) (any, error)) {
		defer release()
		sess := state.session(0)
		// A note wakes the session with a turn of its own, so the held turn
		// comes first.
		startHeldTurn(t, adapter, call, id, ref)

		const note = "fixture-human-note"
		saved := mustRPC[appwire.NotesHumanSetResponse](t, call, appwire.MethodNotesHumanSet, appwire.NotesHumanSetParams{
			Ref: ref, ClientMutationID: "note", ExpectedInstanceID: id, Note: note,
		})
		durable, present, err := agent.ReadCanonicalHumanNote(stateDir, id)
		if err != nil || !present || saved.Note != note || durable != note {
			t.Fatalf("note: response %q, durable %q (present %v, err %v), want %q", saved.Note, durable, present, err, note)
		}

		added, err := sess.AddSessionURLForTest("https://example.invalid/fixture", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		mustRPC[appwire.UrlsRemoveResponse](t, call, appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
			Ref: ref, ClientMutationID: "url-remove", ExpectedInstanceID: id, ID: added.ID,
		})
		if urls := sess.SessionURLsForTest(); len(urls) != 0 {
			t.Fatalf("session URLs after removal = %+v, want none", urls)
		}

		// A goal set while a turn runs waits for that turn; a blank objective
		// clears it.
		const objective = "fixture-goal-objective"
		mustRPC[appwire.GoalSetResponse](t, call, appwire.MethodGoalSet, appwire.GoalSetParams{Ref: ref, Objective: objective})
		if _, _, ok := sess.GoalStatus(); !ok || sess.Meta().Goal == nil || sess.Meta().Goal.Objective != objective {
			t.Fatalf("goal after setting = %+v, want objective %q", sess.Meta().Goal, objective)
		}
		mustRPC[appwire.GoalSetResponse](t, call, appwire.MethodGoalSet, appwire.GoalSetParams{Ref: ref, Objective: " "})
		if _, _, ok := sess.GoalStatus(); ok {
			t.Fatalf("goal after clearing = %+v, want none", sess.Meta().Goal)
		}
	})
}

func scriptedTaskListCall(id string, args map[string]any) llm.ToolCallData {
	raw, _ := json.Marshal(args)
	return llm.ToolCallData{ID: id, Name: "task_list", Arguments: raw, Type: "function"}
}

// The task and job RPCs read the live session's task list and job journal: the
// list the model built, the aggregate the thread reports, and one job's record
// and output.
func TestServeTaskAndJobRPCsReadTheLiveSession(t *testing.T) {
	const jobOutput = "JOB-OUTPUT-8c41d2"
	deps, state, args := newClearServeDeps(t)
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return scriptedToolCalls(
				scriptedTaskListCall("add_tasks", map[string]any{"add": []map[string]any{
					{"type": "implement", "description": "first fixture task", "prompt": "p"},
					{"type": "implement", "description": "second fixture task", "prompt": "p"},
				}}),
				scriptedTaskListCall("start_first", map[string]any{"update": []map[string]any{{"id": 1, "status": "in_progress"}}}),
				scriptedShellCall("print_output", "printf %s "+jobOutput, "background"),
			)
		},
		func(llm.Request) llm.Response { return scriptedCommunicate("done") },
	}}
	scriptedServeClient(t, &deps, adapter)
	tap := tapServeEvents(&deps)

	serveRPC(t, deps, state, args, func(id, ref string, call func(string, any) (any, error)) {
		mustRPC[appwire.TurnStartResponse](t, call, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref: ref, ClientMutationID: "plan", ExpectedInstanceID: id,
			Input: []appwire.InputItem{{Type: "text", Text: "plan the work"}},
		})
		tap.await(t, events.EventJobFinished)
		tap.await(t, events.EventExecutionEnded)

		tasks := mustRPC[appwire.TaskListResponse](t, call, appwire.MethodEvenerTasksList, appwire.TaskListParams{Ref: ref}).Data
		if len(tasks) != 2 || tasks[0].Description != "first fixture task" || tasks[0].Status != appwire.TaskInProgress || tasks[1].Description != "second fixture task" || tasks[1].Status != appwire.TaskOpen {
			t.Fatalf("tasks = %+v, want the model's two tasks with the first in progress", tasks)
		}
		aggregate := state.srv.envelopeSource.TaskAggregate()
		if aggregate == nil || aggregate.Total != 2 || aggregate.Done != 0 || aggregate.Remaining != 2 || aggregate.Current == nil || aggregate.Current.Description != "first fixture task" {
			t.Fatalf("task aggregate = %+v, want two remaining tasks with the first current", aggregate)
		}

		tree := mustRPC[appwire.JobsListResponse](t, call, appwire.MethodEvenerJobsList, appwire.JobsListParams{Ref: ref}).Data.(appwire.JobActivityTree)
		if len(tree.Root.Entries) != 1 || tree.Root.Entries[0].Job == nil {
			t.Fatalf("job tree = %+v, want the one background job", tree.Root)
		}
		jobID := tree.Root.Entries[0].Job.JobID
		got := mustRPC[appwire.JobsGetResponse](t, call, appwire.MethodEvenerJobsGet, appwire.JobsGetParams{Ref: ref, JobID: jobID}).Data
		if got.JobID != jobID || got.OwnerSessionID != id || !got.Terminal {
			t.Fatalf("job = %+v, want the finished job %s owned by %s", got, jobID, id)
		}
		page := mustRPC[appwire.JobsOutputResponse](t, call, appwire.MethodEvenerJobsOutput, appwire.JobsOutputParams{Ref: ref, JobID: jobID}).Data
		if page.Data != jobOutput {
			t.Fatalf("job output page = %+v, want the command's output", page)
		}
		if _, err := call(appwire.MethodEvenerJobsGet, appwire.JobsGetParams{Ref: ref, JobID: "no-such-job"}); err == nil {
			t.Fatal("jobs/get answered for a job the session does not have")
		}
	})
}

// A jobs request names the workspace the daemon serves, in any of its spellings;
// a ref for another session, another source or no ref at all is told apart from
// it.
func TestServeJobsListRefusesRefsThatAreNotItsWorkspace(t *testing.T) {
	deps, state, args := newClearServeDeps(t)

	serveRPC(t, deps, state, args, func(id, ref string, _ func(string, any) (any, error)) {
		for _, tc := range []struct {
			name    string
			ref     string
			wantErr appwire.ErrorInfo
		}{
			{name: "another session", ref: appwire.LocalRef("another-session").String(), wantErr: appwire.ErrorSessionUnavailable},
			{name: "another source", ref: appwire.Ref{SourceID: "remote", ThreadID: id}.String(), wantErr: appwire.ErrorSessionUnavailable},
			{name: "not a ref", ref: "not a ref", wantErr: appwire.ErrorInvalidParams},
		} {
			_, err := state.srv.jobs(t.Context(), appwire.JobsListParams{Ref: tc.ref})
			wire, isWire := errors.AsType[appwire.WireError](err)
			data, _ := appwire.DecodedErrorData(wire.Data)
			if !isWire || data.EvenerErrorInfo != tc.wantErr {
				t.Errorf("%s: jobs for %q = %v, want a %s refusal", tc.name, tc.ref, err, tc.wantErr)
			}
		}
		for _, ref := range []string{"", ref} {
			data, err := state.srv.jobs(t.Context(), appwire.JobsListParams{Ref: ref})
			tree, ok := data.(appwire.JobActivityTree)
			if err != nil || !ok || tree.Root.SessionID != id {
				t.Errorf("jobs for %q = %+v, %v, want the live session's tree", ref, data, err)
			}
		}
	})
}

// fixedTasksSampling is the session as the envelope sees it: a task list and
// nothing else.
type fixedTasksSampling struct {
	agent.EnvelopeSampling
	tasks []taskpkg.Task
	err   error
}

func (s fixedTasksSampling) TasksWithError() ([]taskpkg.Task, error) { return s.tasks, s.err }

func TestLiveEnvelopeTaskAggregateSummarizesTheTaskList(t *testing.T) {
	aggregate := func(sample fixedTasksSampling) *appwire.TaskAggregate {
		return liveThreadEnvelopeSource{session: func() agent.EnvelopeSampling { return sample }}.TaskAggregate()
	}

	got := aggregate(fixedTasksSampling{tasks: []taskpkg.Task{
		{ID: 1, Description: "finished", Status: taskpkg.TaskDone},
		{ID: 2, Description: "first current", Status: taskpkg.TaskInProgress},
		{ID: 3, Description: "later current", Status: taskpkg.TaskInProgress},
		{ID: 4, Description: "dropped", Status: taskpkg.TaskCancelled},
		{ID: 5, Description: "not started", Status: taskpkg.TaskOpen},
	}})
	want := appwire.TaskAggregate{Total: 5, Done: 1, Cancelled: 1, Remaining: 3, Current: &appwire.TaskSummary{ID: 2, Description: "first current"}}
	if got == nil || got.Total != want.Total || got.Done != want.Done || got.Cancelled != want.Cancelled || got.Remaining != want.Remaining || got.Current == nil || *got.Current != *want.Current {
		t.Fatalf("task aggregate = %+v, want %+v", got, want)
	}

	if got := aggregate(fixedTasksSampling{tasks: []taskpkg.Task{{ID: 1, Status: taskpkg.TaskOpen}}}); got == nil || got.Current != nil {
		t.Fatalf("aggregate of tasks none in progress = %+v, want no current task", got)
	}
	// An unreadable task store is unavailable, which the wire tells apart from an
	// empty list.
	if got := aggregate(fixedTasksSampling{err: errors.New("task store unreadable")}); got != nil {
		t.Fatalf("aggregate with an unreadable store = %+v, want nil", got)
	}
	if got := aggregate(fixedTasksSampling{}); got == nil || got.Total != 0 {
		t.Fatalf("aggregate of an empty list = %+v, want zero tasks, not unavailable", got)
	}
}

// A clear whose replacement cannot be provisioned fails with the provisioning
// error and leaves the live session serving: nothing is built, closed or
// published.
func TestServeClearProvisioningFailureKeepsOldIdentity(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	deps.serveLogOut = io.Discard
	errProvision := errors.New("provisioning the replacement failed")
	provision := deps.provisionSandbox
	calls := 0
	deps.provisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
		calls++
		if calls > 1 {
			return errProvision
		}
		return provision(env, cfg, cwd)
	}

	obs := runClearAttempt(t, deps, state, args, nil)

	if !errors.Is(obs.clearErr, errProvision) {
		t.Fatalf("clear error = %v, want %v", obs.clearErr, errProvision)
	}
	if obs.currentSessionID != obs.oldSessionID || obs.statusSessionID != obs.oldSessionID || obs.threadID != obs.oldSessionID {
		t.Errorf("served session = %q, status %q, thread %q, want the old session %q", obs.currentSessionID, obs.statusSessionID, obs.threadID, obs.oldSessionID)
	}
	if obs.oldSessionState == agent.SessionClosed || obs.oldThreadClosed != 0 {
		t.Errorf("old session state %q with %d thread/closed records after a refused clear", obs.oldSessionState, obs.oldThreadClosed)
	}
	if obs.newSessionID != "" {
		t.Errorf("clear built replacement session %q before provisioning it", obs.newSessionID)
	}
	if slices.Contains(obs.steps, "replace") || slices.Contains(obs.steps, "activate") || slices.Contains(obs.steps, "rendezvous") {
		t.Errorf("clear steps = %v, want no identity moved", obs.steps)
	}
}
