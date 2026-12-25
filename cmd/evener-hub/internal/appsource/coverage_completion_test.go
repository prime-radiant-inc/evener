package appsource

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

func TestLocalDaemonSourceRPCSurface(t *testing.T) {
	app := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(app.Router(), appwire.MethodThreadTurnsList, func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		return appwire.ThreadTurnsListResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodTurnStart, func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		return appwire.TurnStartResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodTurnSteer, emptyHandler[appwire.TurnSteerParams])
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerSandboxEscalationResolve, emptyHandler[appwire.SandboxEscalationResolveParams])
	appserver.HandleTyped(app.Router(), appwire.MethodTurnInterrupt, emptyHandler[appwire.TurnInterruptParams])
	appserver.HandleTyped(app.Router(), appwire.MethodTurnQueue, emptyHandler[appwire.TurnQueueParams])
	appserver.HandleTyped(app.Router(), appwire.MethodTurnDrainAsSteer, emptyHandler[appwire.TurnDrainAsSteerParams])
	appserver.HandleTyped(app.Router(), appwire.MethodThreadCompactStart, emptyHandler[appwire.ThreadCompactStartParams])
	appserver.HandleTyped(app.Router(), appwire.MethodThreadShutdown, emptyHandler[appwire.ThreadShutdownParams])
	appserver.HandleTyped(app.Router(), appwire.MethodThreadModelSet, emptyHandler[appwire.ThreadModelSetParams])
	appserver.HandleTyped(app.Router(), appwire.MethodThreadReasoningEffortSet, emptyHandler[appwire.ThreadReasoningEffortSetParams])
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerThreadNameSet, emptyHandler[appwire.ThreadNameSetParams])
	appserver.HandleTyped(app.Router(), appwire.MethodGoalSet, func(context.Context, appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
		return appwire.GoalSetResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodThreadClear, func(context.Context, appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
		return appwire.ThreadClearResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodModelList, func(context.Context, appwire.ModelListParams) (appwire.ModelListResponse, error) {
		return appwire.ModelListResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerTasksList, func(context.Context, appwire.TaskListParams) (appwire.TaskListResponse, error) {
		return appwire.TaskListResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerJobsList, func(context.Context, appwire.JobsListParams) (appwire.JobsListResponse, error) {
		return appwire.JobsListResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerJobsOutput, func(context.Context, appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
		return appwire.JobsOutputResponse{}, nil
	})
	appserver.HandleTyped(app.Router(), appwire.MethodEvenerJobsGet, func(context.Context, appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
		return appwire.JobsGetResponse{}, nil
	})
	server := httptest.NewServer(http.HandlerFunc(app.ServeWebSocket))
	t.Cleanup(server.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(server.URL, "http"), SourceID: "local", ThreadID: "thread", SessionID: "session", WorkspaceRef: "local:thread", InstanceID: "session"}
	source := NewLocalDaemonSourceWithEntries("", func() []LocalDaemonEntry { return []LocalDaemonEntry{{Entry: entry}} }, server.Client())
	ctx := context.Background()
	ref := "local:thread"

	if source.ID() != "local" {
		t.Fatalf("ID = %q", source.ID())
	}
	if _, err := source.ListTurns(ctx, appwire.ThreadTurnsListParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.StartTurn(ctx, appwire.TurnStartParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "session", Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.SteerTurn(ctx, appwire.TurnSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "session", Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.ResolveSandboxEscalation(ctx, appwire.SandboxEscalationResolveParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.InterruptTurn(ctx, appwire.TurnInterruptParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "session", Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.QueueTurn(ctx, appwire.TurnQueueParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "session", Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.DrainAsSteer(ctx, appwire.TurnDrainAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "session", ExpectedQueueRevision: 0, Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.CompactThread(ctx, appwire.ThreadCompactStartParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.ShutdownThread(ctx, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.SetThreadModel(ctx, appwire.ThreadModelSetParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.SetThreadReasoningEffort(ctx, appwire.ThreadReasoningEffortSetParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := source.SetThreadName(ctx, appwire.ThreadNameSetParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.GoalSet(ctx, appwire.GoalSetParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ClearThread(ctx, appwire.ThreadClearParams{Ref: ref, ClientMutationID: "clear-mutation", ExpectedInstanceID: "session"}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ListModels(ctx, appwire.ModelListParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ListTasks(ctx, appwire.TaskListParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ListJobs(ctx, appwire.JobsListParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.JobOutput(ctx, appwire.JobsOutputParams{Ref: ref, JobID: "job_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.JobGet(ctx, appwire.JobsGetParams{Ref: ref, JobID: "job_1"}); err != nil {
		t.Fatal(err)
	}
}

func emptyHandler[T any](context.Context, T) (appwire.EmptyResponse, error) {
	return appwire.EmptyResponse{}, nil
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
