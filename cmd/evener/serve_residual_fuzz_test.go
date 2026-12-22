//go:build evenerfuzz

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

type residualServeServer struct {
	*server.Server
	input          chan server.InputMessage
	escalate       func(string, bool) error
	compact        func(context.Context) error
	turns          server.RetrySafeTurnFunctions
	goal           func(string) (bool, error)
	notesHumanSet  func(outerID, note string) (appwire.NotesHumanSetResponse, error)
	urlsRemove     func(outerID, id string) (bool, error)
	envelopeSource server.ThreadEnvelopeSource
	meta           func() schema.SessionMeta
	model          func(provider, model string) error
	visionModel    func(string) error
	name           func(string) error
	effort         func(string) error
	tasks          func() ([]appwire.Task, error)
	jobs           func(context.Context, appwire.JobsListParams) (any, error)
	jobOutput      func(string, *int64, int64) (appwire.JobOutputPage, bool, error)
	jobGet         func(string) (appwire.JobActivityJob, bool, error)
	clear          func(context.Context, appwire.ThreadClearParams) error
	shutdown       func()
}

func newResidualServeServer(cfg server.ServerConfig) *residualServeServer {
	return &residualServeServer{Server: server.NewServer(cfg), input: make(chan server.InputMessage, 4)}
}

func (s *residualServeServer) InputCh() <-chan server.InputMessage { return s.input }
func (s *residualServeServer) SetSandboxEscalationResolveFunc(f func(string, bool) error) {
	s.escalate = f
}
func (s *residualServeServer) SetCompactFunc(f func(context.Context) error) { s.compact = f }
func (s *residualServeServer) SetRetrySafeTurnFunctions(functions server.RetrySafeTurnFunctions) {
	s.turns = functions
	s.Server.SetRetrySafeTurnFunctions(functions)
}
func (s *residualServeServer) SetGoalFunc(f func(string) (bool, error)) { s.goal = f }
func (s *residualServeServer) SetNotesHumanSetFunc(f func(outerID, note string) (appwire.NotesHumanSetResponse, error)) {
	s.notesHumanSet = f
}
func (s *residualServeServer) SetUrlsRemoveFunc(f func(outerID, id string) (bool, error)) {
	s.urlsRemove = f
}
func (s *residualServeServer) SetThreadEnvelopeSource(src server.ThreadEnvelopeSource) {
	s.envelopeSource = src
}
func (s *residualServeServer) RefreshThreadEnvelope() {}
func (s *residualServeServer) SetModelFunc(f func(provider, model string) error) {
	s.model = f
}
func (s *residualServeServer) SetVisionModelFunc(f func(string) error)       { s.visionModel = f }
func (s *residualServeServer) SetNameFunc(f func(string) error)              { s.name = f }
func (s *residualServeServer) SetReasoningEffortFunc(f func(string) error)   { s.effort = f }
func (s *residualServeServer) SetTasksFunc(f func() ([]appwire.Task, error)) { s.tasks = f }
func (s *residualServeServer) SetJobsFunc(f func(context.Context, appwire.JobsListParams) (any, error)) {
	s.jobs = f
}
func (s *residualServeServer) SetJobOutputFunc(f func(string, *int64, int64) (appwire.JobOutputPage, bool, error)) {
	s.jobOutput = f
}
func (s *residualServeServer) SetJobGetFunc(f func(string) (appwire.JobActivityJob, bool, error)) {
	s.jobGet = f
}
func (s *residualServeServer) SetClearFunc(f func(context.Context, appwire.ThreadClearParams) error) {
	s.clear = f
}
func (s *residualServeServer) SetShutdownFunc(f func()) { s.shutdown = f }

func exerciseResidualCallbacks(t *testing.T, s *residualServeServer, sessionID string) {
	t.Helper()
	ctx := context.Background()
	_ = s.escalate("missing", false)
	_ = s.compact(ctx)
	if _, err := s.turns.Steer(appwire.TurnSteerParams{
		ClientMutationID: "residual-steer", ExpectedInstanceID: sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.turns.Steer(appwire.TurnSteerParams{
		ClientMutationID: "residual-steer-image", ExpectedInstanceID: sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "x"}, {Type: "image", MediaType: "image/png", Data: []byte("png")}},
	}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.turns.Queue(appwire.TurnQueueParams{
		ClientMutationID: "residual-queue", ExpectedInstanceID: sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "queued"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if queued.Receipt.InstanceID != sessionID || len(queued.Receipt.QueueEntryIDs) != 1 {
		t.Fatalf("queue receipt: %+v", queued.Receipt)
	}
	receiptEntry := queued.Receipt.QueueEntryIDs[0]
	if _, err := s.turns.Queue(appwire.TurnQueueParams{
		ClientMutationID: "residual-queue-image", ExpectedInstanceID: sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "queued"}, {Type: "image", MediaType: "image/png", Data: []byte("png")}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.goal(" "); err != nil {
		t.Error(err)
	}
	_, _ = s.goal("objective")
	_, _ = s.notesHumanSet("outer-1", "note")
	_, _ = s.urlsRemove("outer-1", "u1")
	s.cancelQueuedEntry(t, sessionID, "residual-cancel", receiptEntry)
	if left, _, _ := s.envelopeSource.ClientMutationProjectionSnapshot(); left.Depth != 1 {
		t.Fatalf("queue depth after cancelling the receipt's entry = %d", left.Depth)
	}
	// The image-bearing entry the receipt did not name is what the first drain
	// folds; the second drains composer input onto an empty queue.
	s.drainQueuedInput(t, sessionID, "residual-drain", nil)
	s.drainQueuedInput(t, sessionID, "residual-drain-input", []appwire.InputItem{{Type: "text", Text: "x"}})
	// Every envelope facet now enters the daemon through one seam. Exercising
	// each method keeps the residual sweep's coverage of the live producers.
	_, _ = s.envelopeSource.ContextStatus()
	_ = s.envelopeSource.DetailedStatus()
	_, _, _ = s.envelopeSource.ClientMutationProjectionSnapshot()
	_ = s.envelopeSource.TaskAggregate()
	_, _, _ = s.envelopeSource.WorkMetrics()
	_, _ = s.envelopeSource.FailedToolCalls()
	_, _ = s.envelopeSource.PendingAskSnapshot()
	_ = s.envelopeSource.RestingFailure()
	_ = s.envelopeSource.PendingEscalations()
	_, _, _, _ = s.envelopeSource.ReasoningInfo()
	_ = s.envelopeSource.VisionModel()
	_ = s.envelopeSource.SessionMeta()
	_ = s.model("", "test2")
	_ = s.visionModel("off")
	if err := s.name("renamed"); err != nil {
		t.Error(err)
	}
	if err := s.effort("low"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.tasks()
	_, _ = s.jobs(context.Background(), appwire.JobsListParams{Ref: "local:" + sessionID})
	_, _, _ = s.jobOutput("job_1", nil, 1024)
	_, _, _ = s.jobGet("job_1")
}

// cancelQueuedEntry removes the text entry the queue receipt named and proves
// the daemon removed exactly that entry. The fixture's turn holds the serve
// loop, so the queue cannot move under the receipt between the two calls and a
// Conflict here is a real failure, not a stale snapshot to retry.
func (s *residualServeServer) cancelQueuedEntry(t *testing.T, sessionID, clientMutationID, receiptEntryID string) {
	t.Helper()
	removed, err := s.turns.Cancel(appwire.TurnCancelQueuedParams{
		ClientMutationID: clientMutationID, ExpectedInstanceID: sessionID,
		Index: 0, ExpectedEntryID: receiptEntryID,
	})
	if err != nil {
		t.Fatalf("cancel %s: %v", clientMutationID, err)
	}
	if removed.RemovedText != "queued" || removed.RemovedImages != 0 {
		t.Fatalf("cancel removed %q with %d images, want the receipt's text entry",
			removed.RemovedText, removed.RemovedImages)
	}
}

// drainQueuedInput folds every queued message into steering, carrying the queue
// revision it read (appwire.TurnDrainAsSteerParams). The fixture's turn holds the
// serve loop, so no other writer moves the queue between the read and the drain.
func (s *residualServeServer) drainQueuedInput(t *testing.T, sessionID, clientMutationID string, input []appwire.InputItem) {
	t.Helper()
	queue, _, _ := s.envelopeSource.ClientMutationProjectionSnapshot()
	drained, err := s.turns.Drain(appwire.TurnDrainAsSteerParams{
		ClientMutationID: clientMutationID, ExpectedInstanceID: sessionID,
		ExpectedQueueRevision: queue.Revision, Input: input,
	})
	if err != nil {
		t.Fatalf("drain %s: %v", clientMutationID, err)
	}
	if drained.Receipt.InstanceID != sessionID {
		t.Fatalf("drain %s receipt: %+v", clientMutationID, drained.Receipt)
	}
}

// serveDiagnostic is one parsed serve component record: its message and the
// session and instant fields every line carries.
type serveDiagnostic struct{ at, session, message string }

// parseServeDiagnostics splits captured serve output into its diagnostics. A
// line that is not shaped like a serve log line fails the test.
func parseServeDiagnostics(t *testing.T, output string) []serveDiagnostic {
	t.Helper()
	var diagnostics []serveDiagnostic
	for line := range strings.SplitSeq(strings.TrimSuffix(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		parsed := parseServeLine(t, line)
		diagnostics = append(diagnostics, serveDiagnostic{at: parsed.at, session: parsed.session, message: parsed.message})
	}
	return diagnostics
}

// assertServeDiagnostics requires exactly the diagnostics the
// callbacks_and_input fixture provokes, all belonging to the daemon's session.
// Each line is identified by the value the fixture owns — its injected error,
// context.Canceled, or the fixture listener's address — not by the production
// wording around it. A missing, extra, or foreign diagnostic fails the test.
func assertServeDiagnostics(t *testing.T, output, sessionID, listenAddr string, injected error) {
	t.Helper()
	diagnostics := parseServeDiagnostics(t, output)
	var listening, registration, turnFailure int
	for _, diagnostic := range diagnostics {
		if diagnostic.session != sessionID {
			t.Fatalf("diagnostic session = %q, want %q", diagnostic.session, sessionID)
		}
		switch {
		case strings.HasSuffix(diagnostic.message, listenAddr):
			listening++
		case strings.HasSuffix(diagnostic.message, injected.Error()):
			registration++
		case strings.HasSuffix(diagnostic.message, context.Canceled.Error()):
			turnFailure++
		default:
			t.Fatalf("unexpected serve diagnostic: %q", diagnostic.message)
		}
	}
	if listening != 1 || registration != 1 || turnFailure != 1 {
		t.Fatalf("serve diagnostics = %+v: listening=%d registration=%d turnFailure=%d, want one of each", diagnostics, listening, registration, turnFailure)
	}
}

type residualTaskEnvelopeSampling struct {
	agent.EnvelopeSampling
	tasks []taskpkg.Task
}

func (s residualTaskEnvelopeSampling) TasksWithError() ([]taskpkg.Task, error) {
	return s.tasks, nil
}

func TestLiveThreadEnvelopeTaskAggregateProjectsTaskSummary(t *testing.T) {
	sample := residualTaskEnvelopeSampling{tasks: []taskpkg.Task{
		{ID: 1, Description: "done", Status: taskpkg.TaskDone},
		{ID: 2, Description: "first current", Status: taskpkg.TaskInProgress},
		{ID: 3, Description: "later current", Status: taskpkg.TaskInProgress},
		{ID: 4, Description: "open", Status: taskpkg.TaskOpen},
	}}

	got := (liveThreadEnvelopeSource{session: func() agent.EnvelopeSampling { return sample }}).TaskAggregate()
	want := &appwire.TaskAggregate{
		Total:   4,
		Done:    1,
		Current: &appwire.TaskSummary{ID: 2, Description: "first current"},
	}
	if got == nil || got.Total != want.Total || got.Done != want.Done || got.Current == nil || *got.Current != *want.Current {
		t.Fatalf("live task aggregate = %+v, want %+v", got, want)
	}
}

func TestRunServeResidualCoverage(t *testing.T) {
	t.Run("resume success", func(t *testing.T) {
		t.Setenv("EVENER_REASONING_EFFORT", "low")
		TestServeAsk_RestoreReportsAwaitingImmediately(t)
	})
	t.Run("resume reporting and sandbox line", func(t *testing.T) {
		var out bytes.Buffer
		reportServeResume(&out, schema.SessionMeta{ID: "id", TurnCount: 2}, cmdutil.ModelRef{Provider: "openai", Model: "new"}, "openai", "old", true)
		reportServeResume(&out, schema.SessionMeta{ID: "id", TurnCount: 2}, cmdutil.ModelRef{}, "", "", false)
		printServeSandboxLine(&out, "")
		printServeSandboxLine(&out, "sandboxed")
	})
	t.Run("default subscriber count", func(t *testing.T) {
		d := defaultServeDeps()
		s := server.NewServer(server.ServerConfig{})
		if got := d.subscriberCount(s, "missing"); got != 0 {
			t.Fatalf("subscriber count = %d", got)
		}
	})
	t.Run("escalation mapping", func(t *testing.T) {
		got := mapServePendingEscalations([]events.SandboxEscalationRequestedData{{EscalationID: "e", Tool: "shell"}})
		if len(got) != 1 || got[0].EscalationID != "e" {
			t.Fatalf("mapping = %+v", got)
		}
	})
	boom := errors.New("boom")
	base := func(t *testing.T) (serveDeps, []string) { return exactServeDeps(t), exactServeArgs(t) }
	tests := []struct {
		name   string
		mutate func(*testing.T, *serveDeps, *[]string)
	}{
		{"parse error", func(_ *testing.T, d *serveDeps, a *[]string) {
			d.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
				return flag.NewFlagSet(name, flag.ContinueOnError)
			}
			*a = []string{"--bad"}
		}},
		{"help", func(_ *testing.T, d *serveDeps, a *[]string) {
			d.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
				return flag.NewFlagSet(name, flag.ContinueOnError)
			}
			*a = []string{"-h"}
		}},
		{"seed warning", func(_ *testing.T, d *serveDeps, _ *[]string) {
			d.seedMarketplaces = func(context.Context) error { return boom }
			d.listen = func(context.Context, string, string) (net.Listener, error) { return nil, boom }
		}},
		{"computed state dir", func(t *testing.T, d *serveDeps, a *[]string) {
			t.Setenv("EVENER_STATE_DIR", "")
			*a = []string{"--model", "openai/test", "--dir", t.TempDir()}
			d.listen = func(context.Context, string, string) (net.Listener, error) { return nil, boom }
		}},
		{"restore error", func(_ *testing.T, d *serveDeps, a *[]string) {
			*a = append(*a, "--resume", "id")
			d.resolveMeta = func(string, string, bool) (schema.SessionMeta, error) {
				return schema.SessionMeta{ID: "id", ProfileID: "openai", Model: "test"}, nil
			}
			d.restoreSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
				return nil, boom
			}
		}},
		{"build profile", func(_ *testing.T, d *serveDeps, _ *[]string) {
			d.buildProfile = func(context.Context, *llm.Client, cmdutil.ModelRef, string, profileLaunch) (*provider.Profile, *agent.StartupModelListing, error) {
				return nil, nil, boom
			}
		}},
		{"cheap profile", func(_ *testing.T, d *serveDeps, _ *[]string) {
			d.applyCheap = func(*provider.Profile, string, *llm.Client) (*provider.Profile, error) { return nil, boom }
		}},
		{"new session", func(_ *testing.T, d *serveDeps, _ *[]string) {
			d.newSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
				return nil, boom
			}
		}},
		{"bad sandbox", func(_ *testing.T, _ *serveDeps, a *[]string) { *a = append(*a, "--sandbox", "bad") }},
		{"sandbox provision", func(_ *testing.T, d *serveDeps, _ *[]string) {
			d.provisionSandbox = func(*execenv.LocalExecutionEnvironment, *agent.SessionConfig, string) error { return boom }
		}},
		{"bad effort", func(_ *testing.T, _ *serveDeps, a *[]string) { *a = append(*a, "--reasoning-effort", "bad") }},
		{"cpu success", func(_ *testing.T, d *serveDeps, a *[]string) {
			*a = append(*a, "--cpu-profile", "x")
			d.startCPUProfile = func(string) (func(), error) { return func() {}, nil }
			d.listen = func(context.Context, string, string) (net.Listener, error) { return nil, boom }
		}},
		{"trace success", func(_ *testing.T, d *serveDeps, a *[]string) {
			*a = append(*a, "--trace", "x")
			d.startTrace = func(string) (func(), error) { return func() {}, nil }
			d.listen = func(context.Context, string, string) (net.Listener, error) { return nil, boom }
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, args := base(t)
			tc.mutate(t, &d, &args)
			if err := runServeWithDeps(args, d); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	t.Run("callbacks and input", func(t *testing.T) {
		t.Setenv("EVENER_HUB_TOKEN", "residual-fixture-token")
		d, args := base(t)
		adapter := &shutdownBlockingAdapter{
			entered:   make(chan struct{}, 1),
			cancelled: make(chan struct{}, 1),
			release:   make(chan struct{}),
		}
		var releaseOnce sync.Once
		releaseAdapter := func() { releaseOnce.Do(func() { close(adapter.release) }) }
		t.Cleanup(releaseAdapter)
		d.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
			client := llm.NewClient()
			client.Register(adapter)
			return client, func() error { return nil }, nil
		}
		var diagnostics bytes.Buffer
		d.serveLogOut = &diagnostics
		// --verbose is part of the fixture's coverage, but its NDJSON is not a
		// diagnostic under test: keep it out of the sink the assertions read.
		d.verboseOut = io.Discard
		var captured *residualServeServer
		var sessionID string
		d.newServer = func(cfg server.ServerConfig) serveServer { captured = newResidualServeServer(cfg); return captured }
		d.bridge = func(_ serveServer, _ *agent.Session, _ func(events.SessionEvent), onDrained func()) {
			onDrained()
		}
		d.subscriberCount = func(serveServer, string) int { return 1 }
		d.observeCallbacks = func(c serveCallbackObserver) {
			sessionID = c.session.ID()
			c.notify()
			if c.subscriberCount() != 1 {
				t.Fatal("subscriber callback")
			}
			_ = c.pendingEscalations()
			c.setSession(nil)
			c.setSession(c.session)
		}
		registrationErr := errors.New("residual fixture registration rejected")
		registered := false
		d.register = func(*rvreg.Registration, string, rendezvous.Entry) error {
			registered = true
			return registrationErr
		}
		d.serveHTTP = func(*http.Server, net.Listener) error {
			// The fixture's queue calls race the session's own queued-input wake:
			// that wake claims the head into a turn without asking the client, and
			// the loop only probes for it between turns. Start the fixture's turn
			// first and wait until it holds the loop, so the queue can only move
			// when the fixture moves it, and the run has exactly one turn.
			captured.input <- server.InputMessage{Text: "hello", Kind: agent.EntryUserInput}
			close(captured.input)
			select {
			case <-adapter.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("fixture turn never reached the provider")
			}
			exerciseResidualCallbacks(t, captured, sessionID)
			data, err := captured.jobs(context.Background(), appwire.JobsListParams{Ref: "local:" + sessionID})
			if err != nil {
				t.Fatalf("jobs callback: %v", err)
			}
			tree, ok := data.(appwire.JobActivityTree)
			if !ok {
				t.Fatalf("jobs data = %#v (%T), want appwire.JobActivityTree", data, data)
			}
			if tree.Root.SessionID == "" {
				t.Fatalf("jobs tree = %+v", tree)
			}
			clearDone := make(chan error, 1)
			go func() {
				clearDone <- captured.clear(context.Background(), appwire.ThreadClearParams{Ref: "local:" + sessionID, ClientMutationID: "clear", ExpectedInstanceID: sessionID})
			}()
			select {
			case <-adapter.cancelled:
			case <-time.After(10 * time.Second):
				t.Fatal("clear did not cancel the fixture turn")
			}
			releaseAdapter()
			<-clearDone
			captured.shutdown()
			return http.ErrServerClosed
		}
		if err := runServeWithDeps(append(args, "--verbose"), d); err != nil {
			t.Fatal(err)
		}
		if captured == nil || captured.jobs == nil {
			t.Fatal("jobs callback not captured")
		}
		if _, err := captured.jobs(context.Background(), appwire.JobsListParams{Ref: "local:wrong"}); err == nil {
			t.Fatal("jobs callback accepted a ref for another local session")
		}
		if !registered {
			t.Fatal("injected rendezvous registration failure did not run")
		}
		assertServeDiagnostics(t, diagnostics.String(), sessionID, exactServeListenAddr, registrationErr)
	})

	for _, clearCase := range []struct {
		name   string
		mutate func(*serveDeps)
	}{
		{"clear provision error", func(d *serveDeps) {
			calls := 0
			d.provisionSandbox = func(*execenv.LocalExecutionEnvironment, *agent.SessionConfig, string) error {
				calls++
				if calls > 1 {
					return boom
				}
				return nil
			}
		}},
		{"clear session error", func(d *serveDeps) {
			d.newClearSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
				return nil, boom
			}
		}},
		// The daemon prepares an identity twice: once at startup, once per
		// clear. Only the clear-time one may fail here -- a startup failure
		// aborts runServe before there is a clear callback to drive.
		{"clear prepare error", func(d *serveDeps) {
			prepare := d.prepareAppIdentity
			calls := 0
			d.prepareAppIdentity = func(sourceID, threadID, ref, transcriptPath string) (server.PreparedAppIdentity, error) {
				calls++
				if calls > 1 {
					return server.PreparedAppIdentity{}, boom
				}
				return prepare(sourceID, threadID, ref, transcriptPath)
			}
		}},
		{"clear rendezvous error", func(d *serveDeps) { d.updateIdentity = func(*rvreg.Registration, string, string) error { return boom } }},
	} {
		t.Run(clearCase.name, func(t *testing.T) {
			d, args := base(t)
			var captured *residualServeServer
			d.newServer = func(cfg server.ServerConfig) serveServer { captured = newResidualServeServer(cfg); return captured }
			d.bridge = func(_ serveServer, _ *agent.Session, _ func(events.SessionEvent), onDrained func()) {
				onDrained()
			}
			clearCase.mutate(&d)
			d.serveHTTP = func(*http.Server, net.Listener) error {
				sessionID := captured.GetStatus().SessionID
				_ = captured.clear(context.Background(), appwire.ThreadClearParams{Ref: "local:" + sessionID, ClientMutationID: "clear", ExpectedInstanceID: sessionID})
				captured.shutdown()
				return http.ErrServerClosed
			}
			if err := runServeWithDeps(args, d); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("http error and environment fallbacks", func(t *testing.T) {
		t.Setenv("EVENER_STATE_DIR", t.TempDir())
		t.Setenv("EVENER_RUN_DIR", "")
		t.Setenv("EVENER_HUB_SPAWNED", "1")
		d, args := base(t)
		args = []string{"--model", "openai/test", "--dir", t.TempDir()}
		d.register = func(*rvreg.Registration, string, rendezvous.Entry) error { return boom }
		d.serveHTTP = func(*http.Server, net.Listener) error { return boom }
		if err := runServeWithDeps(args, d); !errors.Is(err, boom) {
			t.Fatalf("got %v", err)
		}
	})
}

func FuzzServeResidualCoverage(f *testing.F) {
	f.Add(uint8(0))
	f.Fuzz(func(t *testing.T, _ uint8) { TestRunServeResidualCoverage(t) })
}
