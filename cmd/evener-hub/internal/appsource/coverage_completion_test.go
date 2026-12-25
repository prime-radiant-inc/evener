package appsource

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// localDaemonRPCCase is one source call and the daemon method it must reach.
// The daemon must receive exactly the params the caller passed, so a dropped or
// swapped ref, thread id, mutation id, job id, name or text shows up as a
// difference. A case's params give every identifying field a distinct value.
type localDaemonRPCCase struct {
	name   string
	method string
	params any
	// register installs a handler that records the params the daemon receives.
	register func(app *appserver.Server, record func(method string, params any))
	invoke   func(ctx context.Context, source *LocalDaemonSource) error
}

// localDaemonRPC builds a case for a call whose params are P.
func localDaemonRPC[P any](name, method string, params P, call func(ctx context.Context, source *LocalDaemonSource, params P) error) localDaemonRPCCase {
	return localDaemonRPCCase{
		name:   name,
		method: method,
		params: params,
		register: func(app *appserver.Server, record func(string, any)) {
			appserver.HandleTyped(app.Router(), method, func(_ context.Context, received P) (map[string]any, error) {
				record(method, received)
				return map[string]any{}, nil
			})
		},
		invoke: func(ctx context.Context, source *LocalDaemonSource) error {
			return call(ctx, source, params)
		},
	}
}

// TestLocalDaemonSourceRPCSurface covers the session calls the source forwards
// to a daemon. Job listing and job lookup forward their ref, continuation and
// job id in TestLocalDaemonSourceJobsOverAppWire.
func TestLocalDaemonSourceRPCSurface(t *testing.T) {
	const (
		ref      = "local:thread"
		threadID = "thread"
		instance = "session"
	)
	askRevision := uint64(7)
	cases := []localDaemonRPCCase{
		localDaemonRPC("ListTurns", appwire.MethodThreadTurnsList, appwire.ThreadTurnsListParams{Ref: ref, ThreadID: threadID, Cursor: "cursor-1"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadTurnsListParams) error {
			_, err := s.ListTurns(ctx, p)
			return err
		}),
		localDaemonRPC("StartTurn", appwire.MethodTurnStart, appwire.TurnStartParams{Ref: ref, ThreadID: threadID, ClientMutationID: "mutation-start", ExpectedInstanceID: instance, ExpectedAskRevision: &askRevision, ExpectedAskBootGeneration: "boot-1", Input: []appwire.InputItem{{Type: "text", Text: "start text"}}}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnStartParams) error {
			_, err := s.StartTurn(ctx, p)
			return err
		}),
		localDaemonRPC("SteerTurn", appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: ref, ThreadID: threadID, ClientMutationID: "mutation-steer", ExpectedInstanceID: instance, ExpectedAskRevision: &askRevision, ExpectedAskBootGeneration: "boot-1", Input: []appwire.InputItem{{Type: "text", Text: "steer text"}}}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnSteerParams) error {
			_, err := s.SteerTurn(ctx, p)
			return err
		}),
		localDaemonRPC("ResolveSandboxEscalation", appwire.MethodEvenerSandboxEscalationResolve, appwire.SandboxEscalationResolveParams{Ref: ref, ThreadID: threadID, EscalationID: "esc-1", Approve: true}, func(ctx context.Context, s *LocalDaemonSource, p appwire.SandboxEscalationResolveParams) error {
			return s.ResolveSandboxEscalation(ctx, p)
		}),
		localDaemonRPC("InterruptTurn", appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: ref, ThreadID: threadID, ClientMutationID: "mutation-interrupt", ExpectedInstanceID: instance}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnInterruptParams) error {
			_, err := s.InterruptTurn(ctx, p)
			return err
		}),
		localDaemonRPC("QueueTurn", appwire.MethodTurnQueue, appwire.TurnQueueParams{Ref: ref, ClientMutationID: "mutation-queue", ExpectedInstanceID: instance, ExpectedAskRevision: &askRevision, ExpectedAskBootGeneration: "boot-1", Input: []appwire.InputItem{{Type: "text", Text: "queue text"}}}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnQueueParams) error {
			_, err := s.QueueTurn(ctx, p)
			return err
		}),
		localDaemonRPC("DrainAsSteer", appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{Ref: ref, ClientMutationID: "mutation-drain", ExpectedInstanceID: instance, ExpectedQueueRevision: 3, Input: []appwire.InputItem{{Type: "text", Text: "drain text"}}}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnDrainAsSteerParams) error {
			_, err := s.DrainAsSteer(ctx, p)
			return err
		}),
		localDaemonRPC("PromoteQueuedAsSteer", appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{Ref: ref, Index: 2, ClientMutationID: "mutation-promote", ExpectedInstanceID: instance, ExpectedEntryID: "entry-1"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnPromoteQueuedAsSteerParams) error {
			_, err := s.PromoteQueuedAsSteer(ctx, p)
			return err
		}),
		localDaemonRPC("CancelQueued", appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{Ref: ref, Index: 2, ClientMutationID: "mutation-cancel", ExpectedInstanceID: instance, ExpectedEntryID: "entry-1"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TurnCancelQueuedParams) error {
			_, err := s.CancelQueued(ctx, p)
			return err
		}),
		localDaemonRPC("CompactThread", appwire.MethodThreadCompactStart, appwire.ThreadCompactStartParams{Ref: ref}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadCompactStartParams) error {
			return s.CompactThread(ctx, p)
		}),
		localDaemonRPC("ShutdownThread", appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadShutdownParams) error {
			return s.ShutdownThread(ctx, p)
		}),
		localDaemonRPC("SetThreadModel", appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{Ref: ref, ModelProvider: "provider-1", Model: "model-1"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadModelSetParams) error {
			return s.SetThreadModel(ctx, p)
		}),
		localDaemonRPC("SetThreadReasoningEffort", appwire.MethodThreadReasoningEffortSet, appwire.ThreadReasoningEffortSetParams{Ref: ref, ReasoningEffort: "high"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadReasoningEffortSetParams) error {
			return s.SetThreadReasoningEffort(ctx, p)
		}),
		localDaemonRPC("SetThreadName", appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: ref, Name: "renamed"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadNameSetParams) error {
			return s.SetThreadName(ctx, p)
		}),
		localDaemonRPC("GoalSet", appwire.MethodGoalSet, appwire.GoalSetParams{Ref: ref, Objective: "ship it"}, func(ctx context.Context, s *LocalDaemonSource, p appwire.GoalSetParams) error {
			_, err := s.GoalSet(ctx, p)
			return err
		}),
		localDaemonRPC("ClearThread", appwire.MethodThreadClear, appwire.ThreadClearParams{Ref: ref, ClientMutationID: "mutation-clear", ExpectedInstanceID: instance}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ThreadClearParams) error {
			_, err := s.ClearThread(ctx, p)
			return err
		}),
		localDaemonRPC("ListModels", appwire.MethodModelList, appwire.ModelListParams{Harness: "harness-1", CWD: "/work", Refresh: true, IncludeDisabled: true}, func(ctx context.Context, s *LocalDaemonSource, p appwire.ModelListParams) error {
			_, err := s.ListModels(ctx, p)
			return err
		}),
		localDaemonRPC("ListTasks", appwire.MethodEvenerTasksList, appwire.TaskListParams{Ref: ref}, func(ctx context.Context, s *LocalDaemonSource, p appwire.TaskListParams) error {
			_, err := s.ListTasks(ctx, p)
			return err
		}),
		localDaemonRPC("JobOutput", appwire.MethodEvenerJobsOutput, appwire.JobsOutputParams{Ref: ref, JobID: "job_1", MaxBytes: 512}, func(ctx context.Context, s *LocalDaemonSource, p appwire.JobsOutputParams) error {
			_, err := s.JobOutput(ctx, p)
			return err
		}),
	}

	app := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	var mu sync.Mutex
	received := map[string][]any{}
	record := func(method string, params any) {
		mu.Lock()
		defer mu.Unlock()
		received[method] = append(received[method], params)
	}
	for _, tc := range cases {
		tc.register(app, record)
	}
	server := httptest.NewServer(http.HandlerFunc(app.ServeWebSocket))
	t.Cleanup(server.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(server.URL, "http"), SourceID: "local", ThreadID: threadID, SessionID: instance, WorkspaceRef: ref, InstanceID: instance}
	source := NewLocalDaemonSourceWithEntries("", func() []LocalDaemonEntry { return []LocalDaemonEntry{{Entry: entry}} }, server.Client())

	if source.ID() != "local" {
		t.Fatalf("ID = %q", source.ID())
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.invoke(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if got := received[tc.method]; len(got) != 1 || !reflect.DeepEqual(got[0], tc.params) {
				t.Fatalf("daemon received %#v for %s, want exactly %#v", got, tc.method, tc.params)
			}
		})
	}
}

func TestLocalDaemonErrorMappingRemainingBranches(t *testing.T) {
	for _, err := range []error{errors.New("I/O TIMEOUT"), appwire.InternalError("failed to get reader"), appwire.InternalError("semantic failure")} {
		if got := localDaemonCallError(err); got == nil {
			t.Fatalf("mapped %v to nil", err)
		}
	}
	if got := localDaemonInitializeError(io.EOF); got == nil {
		t.Fatal("initialize EOF mapped nil")
	}
	if got := localDaemonSubscribeReadError(io.EOF); got == nil {
		t.Fatal("subscribe EOF mapped nil")
	}
}

// localRefRejectionKind says what a call reports when its ref names no entry.
type localRefRejectionKind int

const (
	// refRejectionPlain refuses a missing ref with a session-unavailable wire
	// error and no mutation outcome. StartTurn is here: it carries a mutation
	// id but returns the raw entry error without marking it not accepted.
	refRejectionPlain localRefRejectionKind = iota
	// refRejectionMutation refuses a missing ref as a terminal not-accepted
	// mutation carrying the caller's mutation id.
	refRejectionMutation
)

func TestLocalDaemonSourceRejectsUnknownReferenceAcrossRPCSurface(t *testing.T) {
	const mutationID = "mutation-ref-rejection"
	ctx := context.Background()
	calls := []struct {
		name string
		kind localRefRejectionKind
		call func(s *LocalDaemonSource, ref string) error
	}{
		{"read", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref})
			return err
		}},
		{"turns", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.ListTurns(ctx, appwire.ThreadTurnsListParams{Ref: ref})
			return err
		}},
		{"start turn", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.StartTurn(ctx, appwire.TurnStartParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"steer", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.SteerTurn(ctx, appwire.TurnSteerParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"resolve", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.ResolveSandboxEscalation(ctx, appwire.SandboxEscalationResolveParams{Ref: ref})
		}},
		{"interrupt", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.InterruptTurn(ctx, appwire.TurnInterruptParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"queue", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.QueueTurn(ctx, appwire.TurnQueueParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"drain", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.DrainAsSteer(ctx, appwire.TurnDrainAsSteerParams{ClientMutationID: mutationID, ExpectedQueueRevision: 0, Ref: ref})
			return err
		}},
		{"promote queued", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.PromoteQueuedAsSteer(ctx, appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"cancel queued", refRejectionMutation, func(s *LocalDaemonSource, ref string) error {
			_, err := s.CancelQueued(ctx, appwire.TurnCancelQueuedParams{ClientMutationID: mutationID, Ref: ref})
			return err
		}},
		{"compact", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.CompactThread(ctx, appwire.ThreadCompactStartParams{Ref: ref})
		}},
		{"shutdown", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.ShutdownThread(ctx, appwire.ThreadShutdownParams{Ref: ref})
		}},
		{"model", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.SetThreadModel(ctx, appwire.ThreadModelSetParams{Ref: ref})
		}},
		{"effort", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.SetThreadReasoningEffort(ctx, appwire.ThreadReasoningEffortSetParams{Ref: ref})
		}},
		{"name", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			return s.SetThreadName(ctx, appwire.ThreadNameSetParams{Ref: ref})
		}},
		{"goal", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.GoalSet(ctx, appwire.GoalSetParams{Ref: ref})
			return err
		}},
		{"clear", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.ClearThread(ctx, appwire.ThreadClearParams{Ref: ref, ClientMutationID: "clear-mutation", ExpectedInstanceID: "session"})
			return err
		}},
		{"tasks", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.ListTasks(ctx, appwire.TaskListParams{Ref: ref})
			return err
		}},
		{"jobs", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.ListJobs(ctx, appwire.JobsListParams{Ref: ref})
			return err
		}},
		{"jobOutput", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.JobOutput(ctx, appwire.JobsOutputParams{Ref: ref, JobID: "job_1"})
			return err
		}},
		{"jobGet", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.JobGet(ctx, appwire.JobsGetParams{Ref: ref, JobID: "job_1"})
			return err
		}},
		{"subscribe", refRejectionPlain, func(s *LocalDaemonSource, ref string) error {
			_, err := s.SubscribeThread(ctx, appwire.ThreadReadParams{Ref: ref})
			return err
		}},
	}
	refs := []struct {
		name, ref string
		missing   bool
		foreign   bool
	}{
		{name: "missing", ref: "local:missing", missing: true},
		{name: "malformed", ref: "not-a-valid-ref"},
		{name: "foreign", ref: "remote:present", foreign: true},
	}
	for _, tc := range calls {
		for _, rc := range refs {
			t.Run(tc.name+"/"+rc.name, func(t *testing.T) {
				var dials atomic.Int32
				daemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dials.Add(1) }))
				t.Cleanup(daemon.Close)
				s := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
					return []LocalDaemonEntry{{Entry: rendezvous.Entry{
						Protocol:  appwire.ProtocolVersion,
						Endpoint:  "ws" + strings.TrimPrefix(daemon.URL, "http"),
						SourceID:  "local",
						ThreadID:  "present",
						SessionID: "present",
					}}}
				}, daemon.Client())

				err := tc.call(s, rc.ref)

				if err == nil {
					t.Fatal("ref accepted")
				}
				if got := dials.Load(); got != 0 {
					t.Fatalf("a rejected ref dialed the daemon %d times", got)
				}
				if got := errors.Is(err, ErrSourceNotFound); got != rc.foreign {
					t.Fatalf("errors.Is(ErrSourceNotFound) = %v, want %v (error %T)", got, rc.foreign, err)
				}
				var wire appwire.WireError
				isWire := errors.As(err, &wire)
				if isWire != rc.missing {
					t.Fatalf("errors.As(WireError) = %v, want %v (error %T)", isWire, rc.missing, err)
				}
				if !rc.missing {
					return
				}
				data, ok := wire.Data.(appwire.ErrorData)
				if !ok || data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
					t.Fatalf("wire error = %#v, want session unavailable", wire)
				}
				if tc.kind == refRejectionMutation {
					if data.ClientMutationID != mutationID ||
						data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
						data.RetryDisposition != appwire.RetryDispositionNone {
						t.Fatalf("wire error = %#v, want terminal rejection for %q", wire, mutationID)
					}
					return
				}
				if data.ClientMutationID != "" || data.MutationOutcome != "" {
					t.Fatalf("wire error = %#v, want no mutation outcome", wire)
				}
			})
		}
	}
}

func TestLocalDaemonSourceWithoutEntriesFeedListsNothingAndRejectsRefs(t *testing.T) {
	s := NewLocalDaemonSource("local", nil, nil)
	resp, err := s.ListThreads(context.Background(), appwire.ThreadListParams{})
	if err != nil || len(resp.Data) != 0 {
		t.Fatalf("ListThreads = %+v, %v, want no threads", resp, err)
	}
	if _, err := s.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "local:missing"}); err == nil {
		t.Fatal("a source with no entries accepted a ref")
	}
}

func TestLocalDaemonFilteringAndRegistryInvalidRef(t *testing.T) {
	s := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{
			{Entry: rendezvous.Entry{Protocol: "wrong", Endpoint: "ws://x", ThreadID: "a"}},
			{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, ThreadID: "b"}},
			{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://x"}},
			{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://x", ThreadID: "c", SourceID: "other"}},
			{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://x", ThreadID: "ok"}},
		}
	}, nil)
	if got := s.liveEntries(); len(got) != 1 {
		t.Fatalf("live entries = %+v", got)
	}
	if _, err := NewRegistry().SourceForRef("bad"); err == nil {
		t.Fatal("invalid registry ref accepted")
	}
}
