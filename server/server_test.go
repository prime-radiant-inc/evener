package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
)

func TestSubmitPushesEntry(t *testing.T) {
	cases := []struct {
		name   string
		submit func(*Server)
		verify func(*testing.T, InputMessage)
	}{
		{
			name:   "notification",
			submit: func(srv *Server) { srv.SubmitNotification() },
			verify: func(t *testing.T, msg InputMessage) {
				if msg.Kind != agent.EntryNotification || msg.Text != "" {
					t.Fatalf("got %v %q, want an empty notification entry", msg.Kind, msg.Text)
				}
			},
		},
		{
			name:   "continuation",
			submit: func(srv *Server) { srv.SubmitContinuation("session-1", "continue") },
			verify: func(t *testing.T, msg InputMessage) {
				if msg.Kind != agent.EntryGoalContinuation || msg.Text != "continue" || msg.SessionID != "session-1" {
					t.Fatalf("got %v %q %q, want continuation for session-1", msg.Kind, msg.Text, msg.SessionID)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			tc.submit(srv)
			select {
			case msg := <-srv.InputCh():
				tc.verify(t, msg)
			case <-time.After(time.Second):
				t.Fatal("submit did not push an input message")
			}
		})
	}
}

func TestSubmitDoesNotBlockOnAFullChannel(t *testing.T) {
	cases := []struct {
		name    string
		fill    func(*Server)
		submit  func(*Server)
		timeout time.Duration
		fatal   string
	}{
		{
			name:    "notification",
			fill:    func(srv *Server) { srv.SubmitNotification() },
			submit:  func(srv *Server) { srv.SubmitNotification() },
			timeout: time.Second,
			fatal:   "SubmitNotification blocked on full channel",
		},
		{
			name:    "continuation",
			fill:    func(srv *Server) { srv.SubmitContinuation("session-1", "first") },
			submit:  func(srv *Server) { srv.SubmitContinuation("session-1", "second") },
			timeout: time.Second,
			fatal:   "SubmitContinuation blocked on full channel",
		},
		{
			name:    "queued input",
			fill:    func(srv *Server) { srv.SubmitContinuation("session-1", "keep the slot busy") },
			submit:  func(srv *Server) { srv.SubmitPendingUserInput("session-under-full-slot") },
			timeout: 10 * time.Second,
			fatal:   "SubmitPendingUserInput blocked on a full channel; it runs on the AppWire request handler goroutine and must not",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			tc.fill(srv)
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.submit(srv)
			}()
			select {
			case <-done:
			case <-time.After(tc.timeout):
				t.Fatal(tc.fatal)
			}
		})
	}
}

func TestSubmitNotification_PushesEntryNotification(t *testing.T) {
	srv := NewServer(ServerConfig{})
	srv.SubmitNotification()
	select {
	case msg := <-srv.InputCh():
		if msg.Kind != agent.EntryNotification {
			t.Errorf("Kind: got %v, want EntryNotification", msg.Kind)
		}
		if msg.Text != "" {
			t.Errorf("Text: got %q, want empty", msg.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout: SubmitNotification did not deliver a message")
	}
}

func TestSubmitNotification_DropIfFull(t *testing.T) {
	srv := NewServer(ServerConfig{})
	// Fill the 1-slot buffer.
	srv.SubmitNotification()
	// Second call must not block even though the channel is full.
	done := make(chan struct{})
	go func() {
		srv.SubmitNotification()
		close(done)
	}()
	select {
	case <-done:
		// expected: returned without blocking
	case <-time.After(time.Second):
		t.Fatal("SubmitNotification blocked on full channel")
	}
}

func TestSubmitContinuation(t *testing.T) {
	srv := NewServer(ServerConfig{})
	srv.SubmitContinuation("session-1", "continue")
	select {
	case msg := <-srv.InputCh():
		if msg.Kind != agent.EntryGoalContinuation {
			t.Errorf("Kind: got %v, want EntryGoalContinuation", msg.Kind)
		}
		if msg.Text != "continue" {
			t.Errorf("Text: got %q, want continue", msg.Text)
		}
		if msg.SessionID != "session-1" {
			t.Errorf("SessionID: got %q, want session-1", msg.SessionID)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout: SubmitContinuation did not deliver a message")
	}
}

func TestSubmitContinuation_DropIfFull(t *testing.T) {
	srv := NewServer(ServerConfig{})
	// Fill the 1-slot buffer.
	srv.SubmitContinuation("session-1", "first")
	// Second call must not block even though the channel is full.
	done := make(chan struct{})
	go func() {
		srv.SubmitContinuation("session-1", "second")
		close(done)
	}()
	select {
	case <-done:
		// expected: returned without blocking
	case <-time.After(time.Second):
		t.Fatal("SubmitContinuation blocked on full channel")
	}
}

func TestServerAppWireThreadList(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.ThreadListResponse](t, conn, appwire.MethodThreadList, appwire.ThreadListParams{})
	if len(out.Data) != 1 {
		t.Fatalf("thread/list data: got %d threads, want 1", len(out.Data))
	}
	thread := out.Data[0]
	if thread.ID != "th_1" {
		t.Errorf("thread ID: got %q, want th_1", thread.ID)
	}
	if thread.Source != "local" {
		t.Errorf("thread Source: got %q, want local", thread.Source)
	}
	if thread.Evener.Ref != "local:th_1" {
		t.Errorf("thread Evener.Ref: got %q, want local:th_1", thread.Evener.Ref)
	}
}

func TestServerAppWireTasksList(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetTasksFunc(func() ([]appwire.Task, error) {
		return []appwire.Task{{ID: 1}}, nil
	})

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.TaskListResponse](t, conn, appwire.MethodEvenerTasksList, appwire.TaskListParams{})
	tasks := out.Data
	if len(tasks) != 1 {
		t.Fatalf("task data: got %d tasks, want 1", len(tasks))
	}
	if tasks[0].ID != 1 {
		t.Errorf("task id: got %v, want 1", tasks[0].ID)
	}
}

func TestServerAppWireTasksListAvailability(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func() ([]appwire.Task, error)
		want string
	}{
		{name: "no reader", want: "null"},
		{name: "unavailable", read: func() ([]appwire.Task, error) { return nil, nil }, want: "null"},
		{name: "empty authoritative list", read: func() ([]appwire.Task, error) { return []appwire.Task{}, nil }, want: "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			srv.SetTasksFunc(tc.read)
			conn := newAppWireTestConn(t, srv)
			response := appWireCall[appwire.TaskListResponse](t, conn, appwire.MethodEvenerTasksList, appwire.TaskListParams{})
			data, err := json.Marshal(response.Data)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Fatalf("task data = %s, want %s", data, tc.want)
			}
		})
	}
}

func TestHandleAppJobsListNilFunc(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.JobsListResponse](t, conn, appwire.MethodEvenerJobsList, appwire.JobsListParams{})
	if out.Data != nil {
		t.Errorf("data: got %+v, want nil", out.Data)
	}
}

func TestHandleAppJobsList(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobsFunc(func(_ context.Context, got appwire.JobsListParams) (any, error) {
		if got.Ref != "local:root" || got.Continuation != "next" {
			t.Fatalf("params=%+v", got)
		}
		return appwire.JobActivityTree{Root: appwire.JobActivitySession{SessionID: "root", Ref: "local:root"}}, nil
	})

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.JobsListResponse](t, conn, appwire.MethodEvenerJobsList, appwire.JobsListParams{Ref: "local:root", Continuation: "next"})
	tree, ok := out.Data.(appwire.JobActivityTree)
	if !ok {
		t.Fatalf("jobs data type=%T, want appwire.JobActivityTree", out.Data)
	}
	if tree.Root.SessionID != "root" || tree.Root.Ref != "local:root" {
		t.Fatalf("tree=%+v", tree)
	}
}

// A jobs source that cannot read its store answers the wire with a failure,
// not with the empty list a job-less session answers: "no jobs ran" and "I
// can't tell you what ran" must not arrive as the same response.
func TestServerAppWireJobsListSourceError(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobsFunc(func(context.Context, appwire.JobsListParams) (any, error) {
		return nil, errors.New("jobstore: parse event line 3: unexpected end of JSON input")
	})

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodEvenerJobsList, appwire.JobsListParams{})
	if !strings.Contains(werr.Message, "parse event line 3") {
		t.Errorf("error message: %+v", werr)
	}
}

// Both jobs verbs report the same structured error when the backend cannot
// serve them: missing functions are unavailable, missing jobs are invalid
// params naming the job.
func TestHandleAppJobsErrorResponses(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		params     any
		install    func(*Server)
		wantCode   int
		wantAction appwire.ErrorInfo
		wantID     string
	}{
		{
			name:       "output unavailable",
			method:     appwire.MethodEvenerJobsOutput,
			params:     appwire.JobsOutputParams{JobID: "job_1"},
			wantCode:   appwire.CodeUnavailable,
			wantAction: appwire.ErrorActionUnavailable,
		},
		{
			name:       "get unavailable",
			method:     appwire.MethodEvenerJobsGet,
			params:     appwire.JobsGetParams{JobID: "job_1"},
			wantCode:   appwire.CodeUnavailable,
			wantAction: appwire.ErrorActionUnavailable,
		},
		{
			name:   "output not found",
			method: appwire.MethodEvenerJobsOutput,
			params: appwire.JobsOutputParams{JobID: "job_missing"},
			install: func(srv *Server) {
				srv.SetJobOutputFunc(func(string, *int64, int64) (appwire.JobOutputPage, bool, error) {
					return appwire.JobOutputPage{}, false, nil
				})
			},
			wantCode: appwire.CodeInvalidParams,
			wantID:   "job_missing",
		},
		{
			name:   "get not found",
			method: appwire.MethodEvenerJobsGet,
			params: appwire.JobsGetParams{JobID: "job_missing"},
			install: func(srv *Server) {
				srv.SetJobGetFunc(func(string) (appwire.JobActivityJob, bool, error) { return appwire.JobActivityJob{}, false, nil })
			},
			wantCode: appwire.CodeInvalidParams,
			wantID:   "job_missing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", "th_1")
			if tc.install != nil {
				tc.install(srv)
			}
			conn := newAppWireTestConn(t, srv)
			werr := appWireCallError(t, conn, tc.method, tc.params)
			if werr.Code != tc.wantCode {
				t.Errorf("error code: got %d, want %d", werr.Code, tc.wantCode)
			}
			if tc.wantAction != "" {
				data, ok := werr.Data.(appwire.ErrorData)
				if !ok {
					t.Fatalf("error data type=%T, want appwire.ErrorData", werr.Data)
				}
				if data.EvenerErrorInfo != tc.wantAction {
					t.Errorf("evenerErrorInfo: got %q, want %q", data.EvenerErrorInfo, tc.wantAction)
				}
			}
			if tc.wantID != "" && !strings.Contains(werr.Message, tc.wantID) {
				t.Errorf("error message %q does not carry the job id", werr.Message)
			}
		})
	}
}

func TestHandleAppJobsOutput(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobOutputFunc(func(jobID string, beforeBytes *int64, maxBytes int64) (appwire.JobOutputPage, bool, error) {
		if jobID != "job_1" {
			t.Errorf("jobID = %q, want job_1", jobID)
		}
		if beforeBytes == nil || *beforeBytes != 7 {
			t.Errorf("beforeBytes = %v, want 7", beforeBytes)
		}
		if maxBytes != 99 {
			t.Errorf("maxBytes = %d, want 99", maxBytes)
		}
		return agent.JobOutputPage{OffsetBytes: 5, BytesReturned: 2, TotalBytes: 7, Encoding: "utf8", Data: "hi"}, true, nil
	})

	conn := newAppWireTestConn(t, srv)
	before := int64(7)
	out := appWireCall[appwire.JobsOutputResponse](t, conn, appwire.MethodEvenerJobsOutput, appwire.JobsOutputParams{JobID: "job_1", BeforeBytes: &before, MaxBytes: 99})
	tail := out.Data
	if tail.Data != "hi" || tail.OffsetBytes != 5 || tail.BytesReturned != 2 || tail.TotalBytes != 7 || tail.RetainedStartBytes != 0 || tail.Encoding != "utf8" {
		t.Errorf("output page: got %+v, want hi at [5,7), floor 0", tail)
	}
}

func TestHandleAppJobsGetNilFunc(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodEvenerJobsGet, appwire.JobsGetParams{JobID: "job_1"})
	if werr.Code != appwire.CodeUnavailable {
		t.Errorf("error code: got %d, want %d", werr.Code, appwire.CodeUnavailable)
	}
	data, ok := werr.Data.(appwire.ErrorData)
	if !ok {
		t.Fatalf("error data type=%T, want appwire.ErrorData", werr.Data)
	}
	if data.EvenerErrorInfo != appwire.ErrorActionUnavailable {
		t.Errorf("evenerErrorInfo: got %q, want actionUnavailable", data.EvenerErrorInfo)
	}
}

func TestHandleAppJobsGetNotFound(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobGetFunc(func(string) (appwire.JobActivityJob, bool, error) { return appwire.JobActivityJob{}, false, nil })

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodEvenerJobsGet, appwire.JobsGetParams{JobID: "job_missing"})
	if werr.Code != appwire.CodeInvalidParams {
		t.Errorf("error code: got %d, want %d", werr.Code, appwire.CodeInvalidParams)
	}
	if !strings.Contains(werr.Message, "job_missing") {
		t.Errorf("error message %q does not carry the job id", werr.Message)
	}
}

func TestHandleAppJobsGet(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobGetFunc(func(jobID string) (appwire.JobActivityJob, bool, error) {
		if jobID != "job_1" {
			t.Errorf("jobID = %q, want job_1", jobID)
		}
		return agent.JobActivityJob{JobID: jobID, Command: "go test ./...", Type: "shell", Status: "running"}, true, nil
	})

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.JobsGetResponse](t, conn, appwire.MethodEvenerJobsGet, appwire.JobsGetParams{JobID: "job_1"})
	job := out.Data
	if job.JobID != "job_1" || job.Command != "go test ./..." {
		t.Errorf("job = %+v", job)
	}
}

func TestServerAppWireModelList(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetListModelsFunc(func(ctx context.Context) ([]appwire.ModelDescriptor, error) {
		return []appwire.ModelDescriptor{{Model: "gpt-4o"}}, nil
	})

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.ModelListResponse](t, conn, appwire.MethodModelList, appwire.ModelListParams{})
	if len(out.Data) != 1 {
		t.Fatalf("model/list data: got %d models, want 1", len(out.Data))
	}
	if out.Data[0].Model != "gpt-4o" {
		t.Errorf("model: got %q, want gpt-4o", out.Data[0].Model)
	}
	if out.Data[0].Provider != "" {
		t.Errorf("provider: got %q, want empty (no profile set)", out.Data[0].Provider)
	}
}

func TestServerAppWireModelListEmptyDataIsArray(t *testing.T) {
	srv := NewServer(ServerConfig{})
	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.ModelListResponse](t, conn, appwire.MethodModelList, appwire.ModelListParams{})
	if out.Data == nil {
		t.Fatal("model/list data = nil, want an empty JSON array")
	}
}

// The request context reaches the jobs source, so cancelling the request can
// stop the read.
func TestHandleAppJobsListPassesRequestContext(t *testing.T) {
	type ctxKey struct{}
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	var sawMarker bool
	srv.SetJobsFunc(func(ctx context.Context, _ appwire.JobsListParams) (any, error) {
		sawMarker = ctx.Value(ctxKey{}) != nil
		return appwire.JobActivityTree{}, nil
	})

	ctx := context.WithValue(context.Background(), ctxKey{}, true)
	conn := newAppWireTestConnContext(ctx, t, srv)
	appWireCall[appwire.JobsListResponse](t, conn, appwire.MethodEvenerJobsList, appwire.JobsListParams{})
	if !sawMarker {
		t.Fatal("jobs source did not receive the request context")
	}
}
func TestHandleAppJobsOutputNilFunc(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodEvenerJobsOutput, appwire.JobsOutputParams{JobID: "job_1"})
	if werr.Code != appwire.CodeUnavailable {
		t.Errorf("error code: got %d, want %d", werr.Code, appwire.CodeUnavailable)
	}
	data, ok := werr.Data.(appwire.ErrorData)
	if !ok {
		t.Fatalf("error data type=%T, want appwire.ErrorData", werr.Data)
	}
	if data.EvenerErrorInfo != appwire.ErrorActionUnavailable {
		t.Errorf("evenerErrorInfo: got %q, want actionUnavailable", data.EvenerErrorInfo)
	}
}

func TestHandleAppJobsOutputNotFound(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetJobOutputFunc(func(string, *int64, int64) (appwire.JobOutputPage, bool, error) {
		return appwire.JobOutputPage{}, false, nil
	})

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodEvenerJobsOutput, appwire.JobsOutputParams{JobID: "job_missing"})
	if werr.Code != appwire.CodeInvalidParams {
		t.Errorf("error code: got %d, want %d", werr.Code, appwire.CodeInvalidParams)
	}
	if !strings.Contains(werr.Message, "job_missing") {
		t.Errorf("error message %q does not carry the job id", werr.Message)
	}
}
