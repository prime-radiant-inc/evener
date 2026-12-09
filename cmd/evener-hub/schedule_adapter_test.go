package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// scheduleScriptedProvider is a deterministic LLM provider adapter for hub
// schedule adapter and RPC tests. Every non-namer model call invokes handler.
type scheduleScriptedProvider struct {
	name    string
	mu      sync.Mutex
	calls   []llm.Request
	handler func(ctx context.Context, callIndex int, req llm.Request) (llm.Response, error)
}

func (p *scheduleScriptedProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return "openai"
}

func (p *scheduleScriptedProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (p *scheduleScriptedProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	// Background session namer calls carry no tools; answer deterministically
	// without counting them as session turn requests.
	if len(req.Tools) == 0 {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: `{"name":"Scheduled Test"}`}},
			},
		}, nil
	}
	p.mu.Lock()
	idx := len(p.calls)
	p.calls = append(p.calls, req)
	fn := p.handler
	p.mu.Unlock()
	if fn == nil {
		return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
	}
	return fn(ctx, idx, req)
}

func (p *scheduleScriptedProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *scheduleScriptedProvider) userTexts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, req := range p.calls {
		for _, msg := range req.Messages {
			if msg.Role != llm.RoleUser {
				continue
			}
			for _, part := range msg.Content {
				if part.Kind == llm.ContentText && part.Text != "" {
					out = append(out, part.Text)
				}
			}
		}
	}
	return out
}

// scheduleDaemonEnvelopeSource mirrors cmd/evener/serve_status.go's live
// envelope source over a real agent.Session so Thread.Evener reports real
// AskPending, PendingQuestion, AwaitingAnswer, and PendingEscalations.
type scheduleDaemonEnvelopeSource struct {
	mu          sync.RWMutex
	sess        *agent.Session
	escalations []appwire.SandboxEscalationRequested
}

func (s *scheduleDaemonEnvelopeSource) current() *agent.Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sess
}

func (s *scheduleDaemonEnvelopeSource) setSession(sess *agent.Session) {
	s.mu.Lock()
	s.sess = sess
	s.mu.Unlock()
}

func (s *scheduleDaemonEnvelopeSource) setEscalations(cards []appwire.SandboxEscalationRequested) {
	s.mu.Lock()
	s.escalations = slices.Clone(cards)
	s.mu.Unlock()
}

func (s *scheduleDaemonEnvelopeSource) LatestExecutionTurnID() string {
	return s.current().LatestExecutionTurnID()
}

func (s *scheduleDaemonEnvelopeSource) ContextStatus() (daemonserver.ContextMetrics, float64) {
	return daemonserver.ContextMetrics{}, 0
}

func (s *scheduleDaemonEnvelopeSource) DetailedStatus() daemonserver.DetailedStatus {
	return daemonserver.DetailedStatus{}
}

func (s *scheduleDaemonEnvelopeSource) ClientMutationProjection() (appwire.QueueState, []appwire.PendingMutation) {
	return s.current().ClientMutationProjection()
}

func (s *scheduleDaemonEnvelopeSource) TaskAggregate() *appwire.TaskAggregate { return nil }

func (s *scheduleDaemonEnvelopeSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return 0, nil, 0
}

func (s *scheduleDaemonEnvelopeSource) FailedToolCalls() (int, bool) { return 0, false }

func (s *scheduleDaemonEnvelopeSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.current().PendingAskSnapshot()
}

func (s *scheduleDaemonEnvelopeSource) AwaitingAnswerState() (bool, string) {
	return s.current().AwaitingAnswerState()
}

func (s *scheduleDaemonEnvelopeSource) RestingFailure() *appwire.ThreadFailure {
	return s.current().RestingFailure()
}

func (s *scheduleDaemonEnvelopeSource) PendingEscalations() []appwire.SandboxEscalationRequested {
	s.mu.RLock()
	extra := slices.Clone(s.escalations)
	s.mu.RUnlock()
	if len(extra) > 0 {
		return extra
	}
	return nil
}

func (s *scheduleDaemonEnvelopeSource) ReasoningInfo() (string, []string, bool, string) {
	return "", nil, false, ""
}

func (s *scheduleDaemonEnvelopeSource) VisionModel() string { return "" }

func (s *scheduleDaemonEnvelopeSource) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }

// scheduleTestDaemon runs a real agent.Session inside a real daemonserver.Server
// served over httptest.Server, executing StartTurn and Interrupt mutations via
// ProcessClientMutationStart just like `evener serve`.
type scheduleTestDaemon struct {
	t           *testing.T
	ref         string
	stateDir    string
	workDir     string
	provider    *scheduleScriptedProvider
	daemon      *daemonserver.Server
	httpSrv     *httptest.Server
	envelope    *scheduleDaemonEnvelopeSource
	entry       rendezvous.Entry
	startCalls  atomic.Int32
	startAsUsed atomic.Int32
	interrupts  atomic.Int32

	closeOnce  sync.Once
	mu         sync.Mutex
	sess       *agent.Session
	cancelTurn context.CancelFunc
	turnDone   chan struct{}
	wake       chan struct{}
	stopLoop   context.CancelFunc
	loopDone   chan struct{}
}

func newScheduleTestDaemon(t *testing.T, stateDir, workDir string, nonInteractive bool, prov *scheduleScriptedProvider) *scheduleTestDaemon {
	t.Helper()
	if prov == nil {
		prov = &scheduleScriptedProvider{}
	}
	sess := newScheduleTestSession(t, stateDir, workDir, nonInteractive, prov)
	return wrapScheduleTestDaemon(t, stateDir, workDir, prov, sess)
}

func wrapScheduleTestDaemon(t *testing.T, stateDir, workDir string, prov *scheduleScriptedProvider, sess *agent.Session) *scheduleTestDaemon {
	t.Helper()
	ref := appwire.LocalRef(sess.ID()).String()
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "schedule-test-token"})
	identity, err := daemonserver.PrepareAppIdentityForRef("local", sess.ID(), ref, sess.TranscriptPath())
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef: %v", err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	daemon.UpdateSessionInfo(sess.ID(), "openai/gpt-5.2", "openai")
	if sess.HasPendingAsk() {
		daemon.SetState("awaiting")
	} else {
		daemon.SetState("idle")
	}
	daemon.SetWorkingDir(workDir)

	env := &scheduleDaemonEnvelopeSource{sess: sess}
	daemon.SetThreadEnvelopeSource(env)
	daemon.RefreshThreadEnvelope()
	daemon.WireTranscriptHistory(sess)
	sess.SetExecutionStartedFunc(daemon.SetProcessingTurn)

	loopCtx, stopLoop := context.WithCancel(context.Background())
	td := &scheduleTestDaemon{
		t:        t,
		ref:      ref,
		stateDir: stateDir,
		workDir:  workDir,
		provider: prov,
		daemon:   daemon,
		envelope: env,
		sess:     sess,
		wake:     make(chan struct{}, 8),
		stopLoop: stopLoop,
		loopDone: make(chan struct{}),
	}

	daemon.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{
		Start: func(params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			td.startCalls.Add(1)
			resp, err := td.currentSession().AcceptClientMutationStart(params)
			if err == nil {
				td.signalWake()
			}
			return resp, err
		},
		StartAs: func(params appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
			td.startCalls.Add(1)
			td.startAsUsed.Add(1)
			resp, err := td.currentSession().AcceptClientMutationStartAs(params, actor)
			if err == nil {
				td.signalWake()
			}
			return resp, err
		},
		Interrupt: func(waitCtx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			td.interrupts.Add(1)
			return td.currentSession().InterruptClientMutation(waitCtx, params, td.cancelAndWaitRunner)
		},
	})
	daemon.SetClientMutationStatusFunc(func(ids []string) []appwire.MutationReceipt {
		return td.currentSession().ClientMutationStatus(ids)
	})

	httpSrv := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	td.httpSrv = httpSrv
	td.entry = rendezvous.Entry{
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     httpSrv.URL,
		SourceID:     appwire.LocalSourceID,
		ThreadID:     sess.ID(),
		SessionID:    sess.ID(),
		WorkspaceRef: ref,
		InstanceID:   sess.ID(),
		HubToken:     "schedule-test-token",
		WorkingDir:   workDir,
		StateDir:     stateDir,
	}

	go td.runServeLoop(loopCtx)

	t.Cleanup(func() {
		td.close()
	})
	return td
}

func newScheduleTestSession(t *testing.T, stateDir, workDir string, nonInteractive bool, prov *scheduleScriptedProvider) *agent.Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(prov)
	sess, err := agent.NewSession(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		agent.SessionConfig{
			StateDir:       stateDir,
			Sandbox:        "off",
			NonInteractive: nonInteractive,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		},
	)
	if err != nil {
		t.Fatalf("agent.NewSession: %v", err)
	}
	return sess
}

func (d *scheduleTestDaemon) currentSession() *agent.Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sess
}

func (d *scheduleTestDaemon) signalWake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *scheduleTestDaemon) cancelAndWaitRunner() {
	d.mu.Lock()
	cancel := d.cancelTurn
	done := d.turnDone
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (d *scheduleTestDaemon) runServeLoop(ctx context.Context) {
	defer close(d.loopDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			for {
				if ctx.Err() != nil {
					return
				}
				sess := d.currentSession()
				turnCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				d.mu.Lock()
				d.cancelTurn = cancel
				d.turnDone = done
				d.mu.Unlock()

				_, processed, _ := sess.ProcessClientMutationStart(turnCtx, func(_ string, phase agent.ClientMutationStartPhase) {
					if phase == agent.ClientMutationStartClaimed {
						d.daemon.SetProcessing(true)
					}
				})
				cancel()
				close(done)
				d.mu.Lock()
				d.cancelTurn = nil
				d.turnDone = nil
				d.mu.Unlock()
				d.daemon.SetProcessing(false)
				if sess.HasPendingAsk() {
					d.daemon.SetState("awaiting")
				} else {
					d.daemon.SetState("idle")
				}
				d.daemon.RefreshThreadEnvelope()
				if !processed {
					break
				}
			}
		}
	}
}

// replaceInstance simulates thread/clear replacing the session instance behind
// the same workspace ref while keeping the old session saved on disk.
func (d *scheduleTestDaemon) replaceInstance(t *testing.T) *agent.Session {
	t.Helper()
	prev := d.currentSession()
	prev.Close()
	next := newScheduleTestSession(t, d.stateDir, d.workDir, false, d.provider)
	d.mu.Lock()
	d.sess = next
	d.mu.Unlock()
	d.envelope.setSession(next)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", next.ID(), d.ref, next.TranscriptPath())
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef(replacement): %v", err)
	}
	d.daemon.ReplaceAppIdentity(identity, nil)
	d.daemon.UpdateSessionInfo(next.ID(), "openai/gpt-5.2", "openai")
	d.daemon.SetState("idle")
	d.daemon.RefreshThreadEnvelope()
	d.daemon.WireTranscriptHistory(next)
	next.SetExecutionStartedFunc(d.daemon.SetProcessingTurn)
	d.entry.ThreadID = next.ID()
	d.entry.SessionID = next.ID()
	d.entry.InstanceID = next.ID()
	return next
}

func (d *scheduleTestDaemon) close() {
	d.closeOnce.Do(func() {
		d.stopLoop()
		d.cancelAndWaitRunner()
		<-d.loopDone
		d.daemon.Close()
		d.httpSrv.CloseClientConnections()
		d.httpSrv.Close()
		d.currentSession().Close()
	})
}

// scheduleTestSpawner implements hubcore.Spawner in-process: each Spawn creates
// a real scheduleTestDaemon backed by the scripted provider and adds it to the
// hub's live entries so hubThreadStart runs the full spawn -> read -> turn 1
// pipeline end-to-end without exec'ing an external binary.
type scheduleTestSpawner struct {
	t        *testing.T
	stateDir string
	provider *scheduleScriptedProvider

	mu       sync.Mutex
	requests []hubcore.SpawnRequest
	daemons  []*scheduleTestDaemon
	onSpawn  func(ctx context.Context, req hubcore.SpawnRequest) error
}

func (s *scheduleTestSpawner) Spawn(ctx context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	hook := s.onSpawn
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return rendezvous.Entry{}, err
		}
	}
	nonInteractive := req.Resolved.Effective.NonInteractive != nil && *req.Resolved.Effective.NonInteractive
	td := newScheduleTestDaemon(s.t, s.stateDir, req.WorkingDir, nonInteractive, s.provider)
	s.mu.Lock()
	s.daemons = append(s.daemons, td)
	s.mu.Unlock()
	return td.entry, nil
}

func (s *scheduleTestSpawner) Resume(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
	stateDir := req.StateDir
	if stateDir == "" {
		stateDir = s.stateDir
	}
	meta, err := schema.LoadSessionMeta(stateDir, req.SessionID)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	workDir := req.WorkingDir
	if workDir == "" {
		workDir = meta.EnvInfo.WorkingDir
	}
	client := llm.NewClient()
	client.Register(s.provider)
	restored, err := agent.RestoreSessionFromMetaWithConfig(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		meta,
		agent.RestoreSessionConfig{
			StateDir: stateDir,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		},
	)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	td := wrapScheduleTestDaemon(s.t, stateDir, workDir, s.provider, restored)
	s.mu.Lock()
	s.daemons = append(s.daemons, td)
	s.mu.Unlock()
	return td.entry, nil
}

func (s *scheduleTestSpawner) stopDaemon(sessionID string) {
	s.mu.Lock()
	var target *scheduleTestDaemon
	kept := s.daemons[:0]
	for _, d := range s.daemons {
		if d.entry.SessionID == sessionID || d.entry.ThreadID == sessionID {
			target = d
			continue
		}
		kept = append(kept, d)
	}
	s.daemons = kept
	s.mu.Unlock()
	if target != nil {
		target.close()
	}
}

func (s *scheduleTestSpawner) findDaemon(sessionID string) *scheduleTestDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.daemons {
		if d.entry.SessionID == sessionID || d.entry.ThreadID == sessionID {
			return d
		}
	}
	return nil
}

func (s *scheduleTestSpawner) localEntries() []appsource.LocalDaemonEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]appsource.LocalDaemonEntry, 0, len(s.daemons))
	for _, d := range s.daemons {
		out = append(out, appsource.LocalDaemonEntry{
			Entry:     d.entry,
			SessionID: d.entry.SessionID,
		})
	}
	return out
}

func (s *scheduleTestSpawner) recordedRequests() []hubcore.SpawnRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *scheduleTestSpawner) addExistingDaemon(d *scheduleTestDaemon) {
	s.mu.Lock()
	s.daemons = append(s.daemons, d)
	s.mu.Unlock()
}

type countingReadSource struct {
	*appsource.LocalDaemonSource
	reads atomic.Int32
}

func (s *countingReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.reads.Add(1)
	return s.LocalDaemonSource.ReadThread(ctx, params)
}

type scheduleAdapterFixture struct {
	root       string
	stateDir   string
	workDir    string
	launchRoot string
	provider   *scheduleScriptedProvider
	spawner    *scheduleTestSpawner
	source     *appsource.LocalDaemonSource
	sources    *appsource.Registry
	cfg        hubcore.WebConfig
	server     *appserver.Server
	relays     *hubRelay
	operations *sessionOperations
	adapter    *hubScheduleAdapter
}

func newScheduleAdapterFixture(t *testing.T, prov *scheduleScriptedProvider) *scheduleAdapterFixture {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "proj-sched-0123456789")
	workDir := filepath.Join(root, "work")
	launchRoot := filepath.Join(root, "launch-config")
	hubStateRoot := filepath.Join(root, "hub-state")
	for _, dir := range []string{stateDir, workDir, launchRoot, hubStateRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if prov == nil {
		prov = &scheduleScriptedProvider{}
	}
	spawner := &scheduleTestSpawner{t: t, stateDir: stateDir, provider: prov}
	localSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, spawner.localEntries, &http.Client{})
	sources := appsource.NewRegistry()
	sources.Add(localSrc)

	creationStore, err := hubcore.NewCreationStore(hubStateRoot)
	if err != nil {
		t.Fatalf("NewCreationStore: %v", err)
	}
	archiveStore := hubcore.NewArchiveStore(filepath.Join(hubStateRoot, "archive.db"))
	t.Cleanup(func() { _ = archiveStore.Close() })
	past := hubcore.NewPastIndex(filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{
		HubStateRoot:     hubStateRoot,
		LaunchConfigRoot: launchRoot,
		StateDir:         filepath.Join(root, "projects"),
		Past:             past,
		Archive:          archiveStore,
		Spawner:          spawner,
		CreationStore:    creationStore,
	}
	srv := appserver.NewServer(appserver.ServerConfig{})
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	relays := newHubRelay(srv, cfg, sources)
	ops := &sessionOperations{cfg: cfg, sources: sources, relays: relays, server: srv}
	adapter := newHubScheduleAdapter(cfg, sources, relays, ops, nil)

	return &scheduleAdapterFixture{
		root:       root,
		stateDir:   stateDir,
		workDir:    workDir,
		launchRoot: launchRoot,
		provider:   prov,
		spawner:    spawner,
		source:     localSrc,
		sources:    sources,
		cfg:        cfg,
		server:     srv,
		relays:     relays,
		operations: ops,
		adapter:    adapter,
	}
}

func TestAdapter_CreateSendsInputOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnSeen := make(chan struct{}, 16)
	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
			select {
			case turnSeen <- struct{}{}:
			default:
			}
			return activityRelayTool("communicate", map[string]any{"message": "done", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)

	// Configure a global launch.toml with sandbox = "workspace-write" so we can
	// verify omitting Sandbox inherits it while setting Sandbox overrides it.
	if err := os.WriteFile(filepath.Join(f.launchRoot, "launch.toml"), []byte("sandbox = \"workspace-write\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mutExplicit := schedule.ClientMutationID("job-explicit", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), 1)
	res, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID:            "job-explicit",
		Model:            "openai/gpt-5.2",
		Effort:           "high",
		CWD:              f.workDir,
		Input:            "SCHEDULE-CREATE-TURN-1-TOKEN",
		Sandbox:          schedule.SandboxReadOnly,
		NonInteractive:   true,
		ClientMutationID: mutExplicit,
	})
	if err != nil {
		t.Fatalf("CreateSession(explicit sandbox): %v", err)
	}
	if res.Ref == "" || res.SessionID == "" || res.InstanceID == "" || res.TurnID == "" {
		t.Fatalf("CreateSession result missing identity fields: %+v", res)
	}

	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("initial turn did not reach scripted provider")
	}

	// Wait for turn 1 to settle so any erroneous duplicate start would also arrive.
	testwait.Until(t, "turn 1 completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, res.Ref, res.SessionID, res.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})

	if got := prov.callCount(); got != 1 {
		t.Fatalf("scripted provider calls = %d, want 1 (input must be sent once inside create)", got)
	}
	if texts := prov.userTexts(); !slices.Contains(texts, "SCHEDULE-CREATE-TURN-1-TOKEN") {
		t.Fatalf("provider user texts = %v, want initial prompt token", texts)
	}

	reqs := f.spawner.recordedRequests()
	if len(reqs) != 1 {
		t.Fatalf("spawn requests = %d, want 1", len(reqs))
	}
	if reqs[0].Resolved.Effective.NonInteractive == nil || !*reqs[0].Resolved.Effective.NonInteractive {
		t.Fatalf("NonInteractive = %v, want true", reqs[0].Resolved.Effective.NonInteractive)
	}
	if reqs[0].Resolved.Effective.Sandbox != schedule.SandboxReadOnly {
		t.Fatalf("Sandbox = %q, want %q", reqs[0].Resolved.Effective.Sandbox, schedule.SandboxReadOnly)
	}
	if reqs[0].Resolved.Effective.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want high", reqs[0].Resolved.Effective.ReasoningEffort)
	}

	// Verify LookupCreated adopts the persisted CreationStore entry.
	created, found, err := f.adapter.LookupCreated(ctx, mutExplicit)
	if err != nil || !found {
		t.Fatalf("LookupCreated(%q) = (%+v, %v, %v), want found", mutExplicit, created, found, err)
	}
	if created.Ref != res.Ref || created.SessionID != res.SessionID || created.InstanceID != res.InstanceID || created.TurnID != res.TurnID {
		t.Fatalf("LookupCreated = %+v, want %+v", created, res)
	}

	// Omitting Sandbox must omit LaunchOverrides so launch.toml's sandbox survives.
	mutInherit := schedule.ClientMutationID("job-inherit", time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC), 1)
	res2, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID:            "job-inherit",
		Model:            "openai/gpt-5.2",
		CWD:              f.workDir,
		Input:            "SCHEDULE-INHERIT-SANDBOX-TOKEN",
		Sandbox:          "",
		NonInteractive:   true,
		ClientMutationID: mutInherit,
	})
	if err != nil {
		t.Fatalf("CreateSession(inherited sandbox): %v", err)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("second create turn did not reach scripted provider")
	}
	testwait.Until(t, "second turn completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, res2.Ref, res2.SessionID, res2.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	reqs = f.spawner.recordedRequests()
	if len(reqs) != 2 {
		t.Fatalf("spawn requests = %d, want 2", len(reqs))
	}
	if reqs[1].Resolved.Effective.Sandbox != "workspace-write" {
		t.Fatalf("inherited Sandbox = %q, want workspace-write from launch.toml", reqs[1].Resolved.Effective.Sandbox)
	}
}

func TestAdapter_StartTurnRequiresInstanceID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnSeen := make(chan struct{}, 8)
	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
			select {
			case turnSeen <- struct{}{}:
			default:
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)

	// Empty or whitespace ExpectedInstanceID must be refused without sending any RPC.
	for _, blank := range []string{"", "   "} {
		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                daemon.ref,
			ExpectedInstanceID: blank,
			ClientMutationID:   "mut-blank-" + strconv.Itoa(len(blank)),
			Input:              "MUST-NOT-REACH-DAEMON",
		})
		if !errors.Is(err, schedule.ErrMutationRejected) {
			t.Fatalf("StartTurn(ExpectedInstanceID=%q) err = %v, want ErrMutationRejected", blank, err)
		}
	}
	if got := daemon.startCalls.Load(); got != 0 {
		t.Fatalf("daemon startCalls = %d, want 0 when ExpectedInstanceID is empty", got)
	}
	if got := prov.callCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 when ExpectedInstanceID is empty", got)
	}

	// Reading target supplies the live ExpectedInstanceID, and StartTurn sends ManagerProof == nil.
	target, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil || !target.Exists || target.InstanceID == "" {
		t.Fatalf("ReadTarget = (%+v, %v), want existing target with instance ID", target, err)
	}
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: target.InstanceID,
		ClientMutationID:   "mut-valid-instance",
		Input:              "SEND-WITH-INSTANCE-TOKEN",
		Repair:             true,
	})
	if err != nil {
		t.Fatalf("StartTurn with instance ID: %v", err)
	}
	if res.TurnID == "" || res.InstanceID != target.InstanceID {
		t.Fatalf("StartTurn result = %+v, want TurnID and InstanceID=%q", res, target.InstanceID)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("StartTurn prompt did not reach scripted provider")
	}
	if got := daemon.startCalls.Load(); got != 1 {
		t.Fatalf("daemon startCalls = %d, want 1", got)
	}
	if got := daemon.startAsUsed.Load(); got != 0 {
		t.Fatalf("daemon startAsUsed = %d, want 0 (ManagerProof must be nil)", got)
	}
}

func TestAdapter_TargetPendingQuestionIsBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Scripted provider invokes ask_user on turn 1 so the real agent.Session
	// enters the AskPending state with no active turn running.
	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				args, _ := json.Marshal(map[string]any{
					"questions": []any{
						map[string]any{
							"question": "Proceed with deployment?",
							"options": []any{
								map[string]any{"label": "Yes", "description": "Continue"},
								map[string]any{"label": "No", "description": "Stop"},
							},
						},
					},
				})
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call_ask_sched_1",
								Name:      "ask_user",
								Arguments: args,
							},
						}},
					},
				}, nil
			}
			return activityRelayTool("communicate", map[string]any{"message": "unexpected", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
	f.spawner.addExistingDaemon(daemon)

	// Trigger turn 1 so the real session rests on ask_user.
	target0, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil || !target0.Exists || target0.Busy {
		t.Fatalf("initial ReadTarget = (%+v, %v), want idle existing target", target0, err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: target0.InstanceID,
		ClientMutationID:   "mut-trigger-ask",
		Input:              "ask me something",
	}); err != nil {
		t.Fatalf("trigger ask turn: %v", err)
	}

	testwait.Until(t, "session enters pending ask_user state", func() bool {
		return daemon.currentSession().HasPendingAsk()
	})
	daemon.daemon.RefreshThreadEnvelope()

	target, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("ReadTarget(pending question): %v", err)
	}
	if !target.Exists || !target.Busy || target.InstanceID != daemon.entry.InstanceID || target.Cwd != f.workDir {
		t.Fatalf("ReadTarget(pending question) = %+v, want Exists=true Busy=true InstanceID=%q Cwd=%q", target, daemon.entry.InstanceID, f.workDir)
	}

	// Verify Loop.Tick targeting this session keeps the run pending and never
	// answers the pending question.
	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	jobTOML := fmt.Sprintf(`
name = "Ask Guard"
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "DO-NOT-ANSWER-ASK"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref)
	jobPath := filepath.Join(schedDir, "askguard.toml")
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	callsBefore := daemon.startCalls.Load()
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	js := st.Jobs["askguard"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		t.Fatalf("job state after tick on pending question = %+v, want active_run status=pending", js)
	}
	if got := daemon.startCalls.Load(); got != callsBefore {
		t.Fatalf("daemon startCalls grew from %d to %d while ask_user was pending", callsBefore, got)
	}

	// Also verify live escalation makes ReadTarget report Busy == true on an idle session.
	escDaemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, &scheduleScriptedProvider{})
	f.spawner.addExistingDaemon(escDaemon)
	escDaemon.envelope.setEscalations([]appwire.SandboxEscalationRequested{{
		EscalationID: "esc-1",
		Tool:         "write_file",
		DeniedPath:   filepath.Join(f.workDir, "outside.txt"),
	}})
	escDaemon.daemon.RefreshThreadEnvelope()
	escTarget, err := f.adapter.ReadTarget(ctx, escDaemon.ref)
	if err != nil || !escTarget.Exists || !escTarget.Busy {
		t.Fatalf("ReadTarget(pending escalation) = (%+v, %v), want Exists=true Busy=true", escTarget, err)
	}
}

func TestAdapter_StaleInstanceRetriesReadOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnSeen := make(chan struct{}, 8)
	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
			select {
			case turnSeen <- struct{}{}:
			default:
			}
			return activityRelayTool("communicate", map[string]any{"message": "after clear", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	countingSrc := &countingReadSource{LocalDaemonSource: f.source}
	f.sources.Add(countingSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources

	staleInstanceID := daemon.entry.InstanceID
	// Replace the instance behind the same ref (exact thread/clear transition).
	replacement := daemon.replaceInstance(t)
	newInstanceID := replacement.ID()
	if newInstanceID == staleInstanceID {
		t.Fatalf("replacement instance ID %q collided with stale ID", newInstanceID)
	}

	readsBefore := countingSrc.reads.Load()
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: staleInstanceID,
		ClientMutationID:   "mut-after-clear",
		Input:              "AFTER-CLEAR-TOKEN",
	})
	if err != nil {
		t.Fatalf("StartTurn with stale instance should retry once after read: %v", err)
	}
	if res.InstanceID != newInstanceID || res.TurnID == "" {
		t.Fatalf("StartTurn result = %+v, want InstanceID=%q and non-empty TurnID", res, newInstanceID)
	}
	// Atomic RequireIdle removes the redundant pre-start ReadThread; only the
	// 1 stale-instance re-read runs.
	if readsDelta := countingSrc.reads.Load() - readsBefore; readsDelta != 1 {
		t.Fatalf("ReadThread calls during stale-instance retry = %d, want 1 (single stale-instance re-read)", readsDelta)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("retried turn did not reach scripted provider")
	}

	// Subtest: when the daemon continues rejecting stale instance (never changes),
	// StartTurn reads at most once and returns ErrMutationRejected without looping.
	t.Run("bounded_to_one_reread_when_instance_unchanged", func(t *testing.T) {
		staleServer := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "schedule-test-token"})
		staleRef := "local:always-stale"
		id, err := daemonserver.PrepareAppIdentityForRef("local", "inst-fixed", staleRef, "")
		if err != nil {
			t.Fatal(err)
		}
		staleServer.ReplaceAppIdentity(id, nil)
		staleServer.SetState("idle")
		staleServer.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{
			Start: func(params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
				return appwire.TurnStartResponse{}, appwire.MutationNotAccepted(params.ClientMutationID, "thread instance is stale")
			},
		})
		staleHTTP := httptest.NewServer(http.HandlerFunc(staleServer.AppServer().ServeWebSocket))
		t.Cleanup(func() {
			staleServer.Close()
			staleHTTP.CloseClientConnections()
			staleHTTP.Close()
		})
		staleEntry := rendezvous.Entry{
			Protocol: appwire.ProtocolVersion, Endpoint: staleHTTP.URL, SourceID: "local",
			ThreadID: "inst-fixed", SessionID: "inst-fixed", WorkspaceRef: staleRef,
			InstanceID: "inst-fixed", HubToken: "schedule-test-token",
		}
		staleSrc := &countingReadSource{
			LocalDaemonSource: appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: staleEntry, SessionID: "inst-fixed"}}
			}, staleHTTP.Client()),
		}
		staleSources := appsource.NewRegistry()
		staleSources.Add(staleSrc)
		staleSrv := appserver.NewServer(appserver.ServerConfig{})
		t.Cleanup(func() { _ = staleSrv.Shutdown(context.Background()) })
		staleRelays := newHubRelay(staleSrv, f.cfg, staleSources)
		staleOps := &sessionOperations{cfg: f.cfg, sources: staleSources, relays: staleRelays, server: staleSrv}
		staleAdapter := newHubScheduleAdapter(f.cfg, staleSources, staleRelays, staleOps, nil)

		_, err = staleAdapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                staleRef,
			ExpectedInstanceID: "inst-old",
			ClientMutationID:   "mut-always-stale",
			Input:              "STILL-STALE",
		})
		if !errors.Is(err, schedule.ErrMutationRejected) {
			t.Fatalf("StartTurn(always stale) err = %v, want ErrMutationRejected", err)
		}
		// 1 stale-instance re-read (bounded, no loop; atomic RequireIdle avoids a pre-start read).
		if got := staleSrc.reads.Load(); got != 1 {
			t.Fatalf("read count on repeated stale rejection = %d, want 1 (single bounded re-read)", got)
		}
	})
}

func TestAdapter_PollTurnUsesSessionIDAfterClear(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnDone := make(chan struct{}, 1)
	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
			defer func() {
				select {
				case turnDone <- struct{}{}:
				default:
				}
			}()
			return activityRelayTool("communicate", map[string]any{"message": "completed before clear", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)

	origSessionID := daemon.entry.SessionID
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: origSessionID,
		ClientMutationID:   "mut-before-clear",
		Input:              "BEFORE-CLEAR-TURN",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	select {
	case <-turnDone:
	case <-ctx.Done():
		t.Fatal("turn did not finish")
	}
	testwait.Until(t, "turn settles in live daemon", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})

	// Replace the session under the same ref (simulating thread/clear) and
	// refresh the past index so the original session is in saved history.
	daemon.replaceInstance(t)
	if _, err := f.cfg.Past.Rebuild(); err != nil {
		t.Fatalf("Past.Rebuild: %v", err)
	}

	rs, err := f.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
	if err != nil {
		t.Fatalf("PollTurn after thread/clear: %v", err)
	}
	if rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn after thread/clear = %+v, want Status=%q", rs, schedule.StatusSucceeded)
	}
}

func TestAdapter_InterruptRequiresInstanceID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnEntered := make(chan struct{}, 4)
	holdReplacement := make(chan struct{})
	var releaseReplacement atomic.Bool
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, _ int, _ llm.Request) (llm.Response, error) {
			select {
			case turnEntered <- struct{}{}:
			default:
			}
			if releaseReplacement.Load() {
				select {
				case <-holdReplacement:
					return activityRelayTool("communicate", map[string]any{"message": "replacement survived", "next": "send_and_end_turn"}), nil
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			<-callCtx.Done()
			return llm.Response{}, callCtx.Err()
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	countingSrc := &countingReadSource{LocalDaemonSource: f.source}
	f.sources.Add(countingSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources

	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID:   "mut-interrupt-start",
		Input:              "LONG-RUNNING-TURN",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("turn did not reach scripted provider")
	}

	// Empty/whitespace instanceID must be rejected before any ReadThread or InterruptTurn RPC.
	readsBeforeBlank := countingSrc.reads.Load()
	for _, blank := range []string{"", "   "} {
		if err := f.adapter.Interrupt(ctx, daemon.ref, blank, "mut-interrupt-blank-"+strconv.Itoa(len(blank))); !errors.Is(err, schedule.ErrMutationRejected) {
			t.Fatalf("Interrupt(instanceID=%q) err = %v, want ErrMutationRejected", blank, err)
		}
	}
	if got := countingSrc.reads.Load() - readsBeforeBlank; got != 0 {
		t.Fatalf("Interrupt(blank) issued %d ReadThread calls, want 0", got)
	}
	if got := daemon.interrupts.Load(); got != 0 {
		t.Fatalf("Interrupt(blank) issued %d InterruptTurn calls, want 0", got)
	}

	// Matching pinned instanceID interrupts the running turn cleanly.
	if err := f.adapter.Interrupt(ctx, daemon.ref, res.InstanceID, "mut-interrupt-1"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if got := daemon.interrupts.Load(); got != 1 {
		t.Fatalf("daemon interrupts = %d, want 1", got)
	}
	testwait.Until(t, "interrupted turn settles", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, res.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusInterrupted
	})

	// Stale instanceID after thread/clear must return ErrInterruptConflict without
	// re-reading or interrupting the replacement session's unrelated turn.
	staleInstanceID := res.InstanceID
	releaseReplacement.Store(true)
	replacement := daemon.replaceInstance(t)
	replRes, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: replacement.ID(),
		ClientMutationID:   "mut-replacement-turn",
		Input:              "USER-TURN-ON-REPLACEMENT",
	})
	if err != nil {
		t.Fatalf("StartTurn(replacement): %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("replacement turn did not reach scripted provider")
	}

	readsBeforeStale := countingSrc.reads.Load()
	interruptsBeforeStale := daemon.interrupts.Load()
	if err := f.adapter.Interrupt(ctx, daemon.ref, staleInstanceID, "mut-interrupt-stale"); !errors.Is(err, schedule.ErrInterruptConflict) {
		t.Fatalf("Interrupt(stale instance) err = %v, want ErrInterruptConflict", err)
	}
	if got := countingSrc.reads.Load() - readsBeforeStale; got != 0 {
		t.Fatalf("Interrupt(stale instance) issued %d ReadThread calls, want 0", got)
	}
	if got := daemon.interrupts.Load() - interruptsBeforeStale; got != 0 {
		t.Fatalf("Interrupt(stale instance) reached daemon handler %d times, want 0 (must reject at instance fence)", got)
	}

	// Replacement session's unrelated turn must still be alive and complete cleanly.
	close(holdReplacement)
	testwait.Until(t, "replacement turn completes unharmed", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, replacement.ID(), replRes.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})

	if err := f.adapter.Interrupt(ctx, "local:missing-session", "inst-missing", "mut-interrupt-missing"); !errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("Interrupt(missing) err = %v, want ErrTargetMissing", err)
	}
}

func TestAdapter_ClassifyStartTurnUnknownConflictStaysUncertain(t *testing.T) {
	unknownConflict := appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: "turn outcome unknown",
		Data: appwire.ErrorData{
			EvenerErrorInfo: appwire.ErrorConflict,
			MutationOutcome: appwire.MutationOutcomeUnknown,
		},
	}
	got := classifyScheduleStartTurnError(hubcore.WebConfig{}, "local:sess-1", unknownConflict)
	if errors.Is(got, schedule.ErrMutationRejected) || errors.Is(got, schedule.ErrTargetBusy) || errors.Is(got, schedule.ErrTargetMissing) {
		t.Fatalf("classifyScheduleStartTurnError(CodeConflict + MutationOutcomeUnknown) = %v, want unwrapped uncertain error", got)
	}
}

type pagedLiveTurnsSource struct {
	appsource.Source
	id         string
	readResp   appwire.ThreadReadResponse
	turnPages  map[string]appwire.ThreadTurnsListResponse
	listCalled atomic.Int32
}

func (s *pagedLiveTurnsSource) ID() string { return s.id }

func (s *pagedLiveTurnsSource) ReadThread(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	return s.readResp, nil
}

func (s *pagedLiveTurnsSource) ListTurns(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	s.listCalled.Add(1)
	if page, ok := s.turnPages[params.Cursor]; ok {
		return page, nil
	}
	return appwire.ThreadTurnsListResponse{}, nil
}

func TestAdapter_PollTurnUnknownTurnOnAliveDaemonDoesNotWedge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("idle_daemon_unknown_turn_settles_interrupted", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, f.provider)
		f.spawner.addExistingDaemon(daemon)

		rs, err := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, "turn-never-journaled")
		if err != nil {
			t.Fatalf("PollTurn(unknown turn on idle daemon): %v", err)
		}
		if rs.Status != schedule.StatusInterrupted || rs.DaemonDead {
			t.Fatalf("PollTurn = %+v, want Status=%q DaemonDead=false", rs, schedule.StatusInterrupted)
		}

		// Confirm Loop.Tick immediately settles the orphaned active_run without waiting for max_run.
		schedDir := filepath.Join(f.root, "schedules-wedge")
		if err := os.MkdirAll(schedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		f.adapter.now = func() time.Time { return now }
		store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
		jobTOML := fmt.Sprintf(`
name = "Wedge Guard"
cron = "0 11 * * *"
timezone = "UTC"
session = %q
prompt = "test"
max_run = "45m"
created_at = "2026-12-07T09:00:00Z"
`, daemon.ref)
		if err := os.WriteFile(filepath.Join(schedDir, "wedge.toml"), []byte(jobTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"wedge": {
					LastSlot: now,
					ActiveRun: &schedule.Run{
						RunID:      "run_orphan",
						Slot:       now,
						Status:     schedule.StatusRunning,
						Ref:        daemon.ref,
						SessionID:  daemon.entry.SessionID,
						InstanceID: daemon.entry.InstanceID,
						TurnID:     "turn-never-journaled",
						StartedAt:  now,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		loop := schedule.NewLoop(schedDir, store, f.adapter)
		if err := loop.Tick(ctx); err != nil {
			t.Fatalf("loop.Tick: %v", err)
		}
		st, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		js := st.Jobs["wedge"]
		if js == nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusInterrupted {
			t.Fatalf("job state after tick = %+v, want ActiveRun=nil and interrupted terminal run", js)
		}
	})

	t.Run("active_daemon_running_different_turn_settles_interrupted", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		other := &pagedLiveTurnsSource{
			id: appwire.LocalSourceID,
			readResp: appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:        "sess-active",
					SessionID: "sess-active",
					Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
					Evener:    appwire.EvenerThread{Ref: "local:sess-active", InstanceID: "sess-active", ActiveTurnID: "turn-other"},
					Turns:     []appwire.Turn{{ID: "turn-other", Status: appwire.TurnStatusInProgress}},
				},
			},
		}
		f.sources.Add(other)
		rs, err := f.adapter.PollTurn(ctx, "local:sess-active", "sess-active", "turn-gone")
		if err != nil {
			t.Fatalf("PollTurn(different active turn): %v", err)
		}
		if rs.Status != schedule.StatusInterrupted || rs.DaemonDead {
			t.Fatalf("PollTurn(different active turn) = %+v, want Status=%q DaemonDead=false", rs, schedule.StatusInterrupted)
		}
	})

	t.Run("paged_live_thread_pages_backward_before_concluding", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		paged := &pagedLiveTurnsSource{
			id: appwire.LocalSourceID,
			readResp: appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:        "sess-paged",
					SessionID: "sess-paged",
					Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
					Evener:    appwire.EvenerThread{Ref: "local:sess-paged", InstanceID: "sess-paged"},
					Turns:     []appwire.Turn{{ID: "turn-newest", Status: appwire.TurnStatusCompleted}},
				},
				OlderCursor: "cur-1",
			},
			turnPages: map[string]appwire.ThreadTurnsListResponse{
				"cur-1": {
					Data:       []appwire.Turn{{ID: "turn-older", Status: appwire.TurnStatusCompleted}},
					NextCursor: "",
				},
			},
		}
		f.sources.Add(paged)

		rs, err := f.adapter.PollTurn(ctx, "local:sess-paged", "sess-paged", "turn-older")
		if err != nil {
			t.Fatalf("PollTurn(older turn on paged live thread): %v", err)
		}
		if rs.Status != schedule.StatusSucceeded || rs.DaemonDead {
			t.Fatalf("PollTurn(older turn) = %+v, want Status=%q DaemonDead=false", rs, schedule.StatusSucceeded)
		}
		if paged.listCalled.Load() != 1 {
			t.Fatalf("ListTurns calls = %d, want 1", paged.listCalled.Load())
		}

		// When backward paging exhausts NextCursor=="" without finding the turn, settle interrupted.
		rsMissing, err := f.adapter.PollTurn(ctx, "local:sess-paged", "sess-paged", "turn-absent")
		if err != nil {
			t.Fatalf("PollTurn(absent turn on paged live thread): %v", err)
		}
		if rsMissing.Status != schedule.StatusInterrupted || rsMissing.DaemonDead {
			t.Fatalf("PollTurn(absent turn) = %+v, want Status=%q DaemonDead=false", rsMissing, schedule.StatusInterrupted)
		}
	})
}

func TestAdapter_LookupCreatedReadsRecordDirectly(t *testing.T) {
	f := newScheduleAdapterFixture(t, nil)
	hash, err := hubcore.CreationPayloadHash(appwire.ThreadStartParams{CWD: f.workDir, Model: "openai/gpt-5.2"})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := f.cfg.CreationStore.Acquire(t.Context(), "mut-direct", hash, true, "turn-init")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.CreationStore.CommitSpawned("mut-direct", "local:sess-direct", "sess-direct", "inst-direct"); err != nil {
		t.Fatal(err)
	}
	if err := f.cfg.CreationStore.CommitCompleted("mut-direct", appwire.ThreadStartResponse{
		Thread: appwire.Thread{
			ID:        "sess-direct",
			SessionID: "sess-direct",
			Evener:    appwire.EvenerThread{Ref: "local:sess-direct", InstanceID: "inst-direct"},
		},
		Turn: appwire.Turn{ID: "turn-direct", Status: appwire.TurnStatusInProgress},
	}); err != nil {
		t.Fatal(err)
	}
	f.cfg.CreationStore.ReleaseOwner(acq.Owner, appwire.ThreadStartResponse{}, nil)

	got, found, err := f.adapter.LookupCreated(t.Context(), "mut-direct")
	if err != nil || !found {
		t.Fatalf("LookupCreated = (%+v, %v, %v), want found", got, found, err)
	}
	if got.Ref != "local:sess-direct" || got.SessionID != "sess-direct" || got.InstanceID != "inst-direct" || got.TurnID != "turn-direct" {
		t.Fatalf("LookupCreated = %+v, want exact snapshot fields", got)
	}
}

func TestScheduleAdapter_ReadTargetActiveTurnIDAndLookupTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	turnEntered := make(chan struct{})
	turnRelease := make(chan struct{})
	var once sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(ctx context.Context, callIndex int, req llm.Request) (llm.Response, error) {
			if callIndex == 1 {
				once.Do(func() { close(turnEntered) })
				select {
				case <-turnRelease:
				case <-ctx.Done():
					return llm.Response{}, ctx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "done", "next": "send_and_end_turn"}), nil
		},
	}

	f := newScheduleAdapterFixture(t, prov)

	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID:            "job-lookup",
		Model:            "openai/gpt-5.2",
		CWD:              f.workDir,
		Input:            "turn-1",
		NonInteractive:   true,
		ClientMutationID: schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), 1),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	testwait.Until(t, "turn 1 completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, created.Ref, created.SessionID, created.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})

	// Idle session reports empty ActiveTurnID (wait for RefreshThreadEnvelope's cache clear).
	var idleTarget schedule.Target
	testwait.Until(t, "ReadTarget reports empty ActiveTurnID after turn 1 completes", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, created.Ref)
		if readErr != nil || !tgt.Exists || tgt.ActiveTurnID != "" {
			return false
		}
		idleTarget = tgt
		return true
	})

	// Unknown mutation id resolves not-found via LookupTurn.
	unknownMutID := schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC), 1)
	if got, found, err := f.adapter.LookupTurn(ctx, created.Ref, unknownMutID); err != nil || found {
		t.Fatalf("LookupTurn(unknown) = (%+v, %v, %v), want not found", got, found, err)
	}

	// Start turn 2 (blocked in provider) and verify both ReadTarget.ActiveTurnID
	// and LookupTurn(mut2) report turn 2's identity.
	mut2 := schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), 1)
	started, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                created.Ref,
		ExpectedInstanceID: idleTarget.InstanceID,
		ClientMutationID:   mut2,
		Input:              "turn-2",
	})
	if err != nil {
		t.Fatalf("StartTurn(turn 2): %v", err)
	}
	defer close(turnRelease)

	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("turn 2 did not reach provider")
	}

	testwait.Until(t, "ReadTarget reports turn 2 ActiveTurnID", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, created.Ref)
		return readErr == nil && tgt.ActiveTurnID == started.TurnID
	})

	lookedUp, found, err := f.adapter.LookupTurn(ctx, created.Ref, mut2)
	if err != nil || !found {
		t.Fatalf("LookupTurn(mut2) = (%+v, %v, %v), want found", lookedUp, found, err)
	}
	if lookedUp.TurnID != started.TurnID || lookedUp.SessionID != started.SessionID {
		t.Fatalf("LookupTurn(mut2) = %+v, want TurnID=%q SessionID=%q", lookedUp, started.TurnID, started.SessionID)
	}
}

func TestScheduleAdapter_ColdTargetRestoringAskStaysPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				args, _ := json.Marshal(map[string]any{
					"questions": []any{
						map[string]any{
							"question": "Approve release?",
							"options": []any{
								map[string]any{"label": "Yes", "description": "Ship"},
								map[string]any{"label": "No", "description": "Hold"},
							},
						},
					},
				})
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call_cold_ask_1",
								Name:      "ask_user",
								Arguments: args,
							},
						}},
					},
				}, nil
			}
			return activityRelayTool("communicate", map[string]any{"message": "should-never-run", "next": "send_and_end_turn"}), nil
		},
	}

	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
	f.spawner.addExistingDaemon(daemon)
	targetRef := daemon.ref
	sessionID := daemon.entry.SessionID

	// Trigger turn 1 so the session rests on ask_user, then stop its daemon so it is cold.
	t0, err := f.adapter.ReadTarget(ctx, targetRef)
	if err != nil || !t0.Exists || t0.Busy {
		t.Fatalf("initial ReadTarget = (%+v, %v), want idle existing", t0, err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                targetRef,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-cold-ask-setup",
		Input:              "ask user a question",
	}); err != nil {
		t.Fatalf("setup StartTurn: %v", err)
	}
	testwait.Until(t, "session finishes ask_user turn and rests awaiting answer", func() bool {
		if !daemon.currentSession().HasPendingAsk() {
			return false
		}
		daemon.mu.Lock()
		inFlight := daemon.turnDone != nil
		daemon.mu.Unlock()
		if inFlight {
			return false
		}
		tgt, readErr := f.adapter.ReadTarget(ctx, targetRef)
		return readErr == nil && tgt.Busy && tgt.ActiveTurnID == ""
	})
	f.spawner.stopDaemon(sessionID)
	f.cfg.Past.RefreshOne(sessionID)

	// Saved read on a cold session reports Exists=true and Busy=false (AskPending
	// is only rebuilt when the session restores).
	coldTarget, err := f.adapter.ReadTarget(ctx, targetRef)
	if err != nil || !coldTarget.Exists {
		t.Fatalf("cold ReadTarget = (%+v, %v), want existing", coldTarget, err)
	}

	// Drive a scheduled fire via Loop.Tick: StartTurn must resume without input,
	// re-check ReadTarget on the restored daemon, see Busy=true, and keep the run
	// pending without answering the user's question.
	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	jobPath := filepath.Join(schedDir, "cold-ask.toml")
	jobTOML := fmt.Sprintf(`
name = "Cold Ask Guard"
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "SCHEDULED-PROMPT-MUST-NOT-ANSWER-ASK"
created_at = "2026-12-07T08:58:00Z"
`, targetRef)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	js := st.Jobs["cold-ask"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		var active any
		if js != nil && js.ActiveRun != nil {
			active = *js.ActiveRun
		}
		t.Fatalf("job state after tick on cold ask = %+v (active_run=%+v), want active_run status=pending", js, active)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (scheduled prompt must not answer restored ask_user)", got)
	}
	resumedDaemon := f.spawner.findDaemon(sessionID)
	if resumedDaemon == nil || !resumedDaemon.currentSession().HasPendingAsk() {
		t.Fatalf("restored session lost pending ask_user state")
	}

	// Re-stop the daemon so it is cold again, and verify RunNow gets ErrTargetBusy
	// without answering the question.
	f.spawner.stopDaemon(sessionID)
	f.cfg.Past.RefreshOne(sessionID)
	def, err := schedule.LoadDefinition(jobPath)
	if err != nil {
		t.Fatalf("LoadDefinition: %v", err)
	}
	// Clear active_run to test RunNow's direct StartTurn busy refusal on a cold ask target.
	js.ActiveRun = nil
	if err := store.Save(st); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	if _, err := loop.RunNow(ctx, def); !errors.Is(err, schedule.ErrTargetBusy) {
		t.Fatalf("RunNow on cold ask target = %v, want ErrTargetBusy", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls after RunNow = %d, want 1", got)
	}
}

func TestScheduleAdapter_ArchivedStickyTargetDeliversWithoutUnarchiving(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{}
	f := newScheduleAdapterFixture(t, prov)

	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	slot1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	slot2 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	now := slot1.Add(time.Second)
	f.adapter.now = func() time.Time { return now }

	jobPath := filepath.Join(schedDir, "archived-sticky.toml")
	jobTOML := fmt.Sprintf(`
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = %q
prompt = "ARCHIVED-STICKY-TURN-TOKEN"
created_at = "2026-12-07T07:00:00Z"
`, f.workDir)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	// Fire 1 creates sticky session and completes.
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("fire 1 tick: %v", err)
	}
	st, _ := store.Load()
	js := st.Jobs["archived-sticky"]
	if js == nil || js.ActiveRun == nil || js.TargetSession == "" {
		t.Fatalf("after fire 1: js = %+v", js)
	}
	sessID := js.ActiveRun.SessionID
	testwait.Until(t, "fire 1 completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, js.TargetSession, sessID, js.ActiveRun.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	now = slot1.Add(30 * time.Second)
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("settle 1 tick: %v", err)
	}

	// Archive the sticky session and stop its daemon so it is cold + archived.
	if err := f.cfg.Archive.Set("", string(appwire.ArchiveTargetSession), sessID, true, now); err != nil {
		t.Fatalf("Archive.Set: %v", err)
	}
	f.spawner.stopDaemon(sessID)
	f.cfg.Past.RefreshOne(sessID)

	// Fire 2 cold-resumes the archived sticky session, delivers turn 2, and leaves it archived.
	now = slot2.Add(time.Second)
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("fire 2 tick on archived sticky: %v", err)
	}
	st, _ = store.Load()
	js = st.Jobs["archived-sticky"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusRunning {
		t.Fatalf("after fire 2: js = %+v, want running", js)
	}
	testwait.Until(t, "fire 2 completes on archived sticky session", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, js.TargetSession, sessID, js.ActiveRun.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	assertSessionArchived(t, f.cfg.Archive, sessID, true)
}

func TestScheduleAdapter_ArchivedCreatorRepairDeliveredWithoutUnarchiving(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{}
	f := newScheduleAdapterFixture(t, prov)

	// Create creator session, complete one turn, archive it, and stop its daemon.
	creator, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID:            "creator-setup",
		Model:            "openai/gpt-5.2",
		CWD:              f.workDir,
		Input:            "creator-init",
		NonInteractive:   true,
		ClientMutationID: "mut-creator-init",
	})
	if err != nil {
		t.Fatalf("CreateSession(creator): %v", err)
	}
	testwait.Until(t, "creator init turn completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, creator.Ref, creator.SessionID, creator.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	if err := f.cfg.Archive.Set("", string(appwire.ArchiveTargetSession), creator.SessionID, true, time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Archive.Set(creator): %v", err)
	}
	f.spawner.stopDaemon(creator.SessionID)
	f.cfg.Past.RefreshOne(creator.SessionID)

	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	now := slot.Add(time.Second)
	f.adapter.now = func() time.Time { return now }

	// Explicit missing target fails synchronously on each fire; start at fail_streak=4
	// so one fire hits streak=5 and triggers repair to the cold/archived creator.
	jobPath := filepath.Join(schedDir, "repair-archived.toml")
	jobTOML := fmt.Sprintf(`
cron = "0 * * * *"
timezone = "UTC"
session = "local:missing-target-sess"
prompt = "fail-to-repair"
created_by = "model:%s"
created_at = "2026-12-07T07:00:00Z"
`, creator.Ref)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	if err := store.Save(schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"repair-archived": {
				LastSlot:   anchor,
				FailStreak: 4,
			},
		},
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	loop := schedule.NewLoop(schedDir, store, f.adapter)
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("Tick triggering repair: %v", err)
	}

	st, _ := store.Load()
	js := st.Jobs["repair-archived"]
	if js == nil || js.PausedBy != schedule.PausedByFailStreak || js.RepairSentAt.IsZero() || js.RepairError != "" || js.RepairsTotal != 1 {
		t.Fatalf("repair state = %+v, want paused_by=fail_streak, repair sent, empty error, repairs_total=1", js)
	}
	testwait.Until(t, "repair turn reaches scripted provider", func() bool {
		return prov.callCount() >= 2
	})
	assertSessionArchived(t, f.cfg.Archive, creator.SessionID, true)
}

func TestScheduleAdapter_ParkedQueueIsBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnEntered := make(chan struct{})
	turnRelease := make(chan struct{})
	var once sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(ctx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				once.Do(func() { close(turnEntered) })
				select {
				case <-turnRelease:
				case <-ctx.Done():
					return llm.Response{}, ctx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
	f.spawner.addExistingDaemon(daemon)
	defer close(turnRelease)

	// Start turn 1, queue a user follow-up while it runs, then Stop (interrupt)
	// so the session rests with a parked queue (status=idle, Queue.Depth=1).
	t0, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("initial ReadTarget: %v", err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-park-turn1",
		Input:              "long turn",
	}); err != nil {
		t.Fatalf("StartTurn(1): %v", err)
	}
	<-turnEntered

	if _, err := daemon.currentSession().AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-parked-user-followup",
		Input:              []appwire.InputItem{{Type: "text", Text: "PARKED-USER-FOLLOWUP"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if err := f.adapter.Interrupt(ctx, daemon.ref, t0.InstanceID, "mut-stop-park"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	testwait.Until(t, "session rests idle with parked queue", func() bool {
		q, _ := daemon.currentSession().ClientMutationProjection()
		daemon.daemon.RefreshThreadEnvelope()
		tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
		return readErr == nil && q.Depth == 1 && tgt.ActiveTurnID == ""
	})

	// ReadTarget must treat a resting parked queue (Queue.Depth > 0) as Busy.
	parkedTarget, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("ReadTarget(parked queue): %v", err)
	}
	if !parkedTarget.Exists || !parkedTarget.Busy {
		t.Fatalf("ReadTarget(parked queue) = %+v, want Exists=true Busy=true", parkedTarget)
	}

	// Loop.Tick targeting this session must keep the run pending without calling StartTurn.
	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	jobPath := filepath.Join(schedDir, "parked-queue.toml")
	jobTOML := fmt.Sprintf(`
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "MUST-NOT-RELEASE-PARKED-QUEUE"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	callsBefore := daemon.startCalls.Load()
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	if got := daemon.startCalls.Load(); got != callsBefore {
		t.Fatalf("StartTurn called on parked queue: calls %d -> %d", callsBefore, got)
	}
	st, _ := store.Load()
	js := st.Jobs["parked-queue"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		t.Fatalf("job state on parked queue = %+v, want active_run status=pending", js)
	}
	q, _ := daemon.currentSession().ClientMutationProjection()
	if q.Depth != 1 {
		t.Fatalf("parked queue depth = %d, want 1 (must remain parked)", q.Depth)
	}
}

func TestScheduleAdapter_ClassifyCreateErrors(t *testing.T) {
	// Non-conflict definitive launch/parameter refusals map to ErrLaunchRejected
	// so the loop fails immediately instead of spinning for the whole grace window.
	badModelErr := appwire.InvalidParams("unknown model").NotAccepted("mut-bad-model")
	if got := classifyScheduleCreateError(badModelErr); !errors.Is(got, schedule.ErrLaunchRejected) {
		t.Errorf("classifyScheduleCreateError(InvalidParams NotAccepted) = %v, want ErrLaunchRejected", got)
	}
	badCWDErr := appwire.HubLaunchError("cwd does not exist").NotAccepted("mut-bad-cwd")
	if got := classifyScheduleCreateError(badCWDErr); !errors.Is(got, schedule.ErrLaunchRejected) {
		t.Errorf("classifyScheduleCreateError(HubLaunchError NotAccepted) = %v, want ErrLaunchRejected", got)
	}

	// Conflict payload-hash collisions remain retryable with a new attempt id (ErrMutationRejected).
	conflictErr := appwire.Conflict("payload hash mismatch").NotAccepted("mut-conflict")
	if got := classifyScheduleCreateError(conflictErr); !errors.Is(got, schedule.ErrMutationRejected) {
		t.Errorf("classifyScheduleCreateError(Conflict) = %v, want ErrMutationRejected", got)
	}

	// Typed MutationUnknown maps to ErrMutationUnknown so createAndStart checks
	// LookupCreated and adopts or interrupts instead of wedging for 6h.
	unknownErr := appwire.MutationUnknown("mut-unknown", "lost response")
	if got := classifyScheduleCreateError(unknownErr); !errors.Is(got, schedule.ErrMutationUnknown) {
		t.Errorf("classifyScheduleCreateError(MutationUnknown) = %v, want ErrMutationUnknown", got)
	}

	// Spawned-state partial error (MutationOutcomeUnknown WITHOUT
	// RetryDispositionBlocked, as produced by keyedThreadStartPartialError) must
	// stay unclassified so the loop replays the same ClientMutationID to finish Turn 1.
	spawnedPartialErr := keyedThreadStartPartialError(
		appwire.MutationUnknown("mut-spawned", "turn 1 reply lost"),
		"mut-spawned",
		"local:sess-spawned",
		"inst-spawned",
	)
	if got := classifyScheduleCreateError(spawnedPartialErr); errors.Is(got, schedule.ErrMutationUnknown) || errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrMutationRejected) {
		t.Errorf("classifyScheduleCreateError(spawned partial unknown without blocked) = %v, want unwrapped replayable error", got)
	}

	// Plain transport error stays unwrapped (replay same mutation id).
	plainErr := errors.New("eof")
	if got := classifyScheduleCreateError(plainErr); errors.Is(got, schedule.ErrMutationUnknown) || errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrMutationRejected) {
		t.Errorf("classifyScheduleCreateError(plain eof) = %v, want unwrapped transport error", got)
	}

	// Pre-spawn ctx cancellation wrapped in NotAccepted (as startRefused does)
	// must stay unclassified so shutdown never records StatusFailed.
	_, canceledStartErr := startRefused(launchRefusal(context.Canceled), "mut-ctx-cancel")
	if got := classifyScheduleCreateError(canceledStartErr); errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrMutationRejected) {
		t.Errorf("classifyScheduleCreateError(startRefused ctx.Canceled) = %v, want unwrapped", got)
	}
	_, deadlineStartErr := startRefused(launchRefusal(context.DeadlineExceeded), "mut-ctx-deadline")
	if got := classifyScheduleCreateError(deadlineStartErr); errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrMutationRejected) {
		t.Errorf("classifyScheduleCreateError(startRefused ctx.DeadlineExceeded) = %v, want unwrapped", got)
	}
}

type faultReadSource struct {
	*appsource.LocalDaemonSource
	mu      sync.Mutex
	readErr error
}

func (s *faultReadSource) setReadErr(err error) {
	s.mu.Lock()
	s.readErr = err
	s.mu.Unlock()
}

func (s *faultReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.mu.Lock()
	err := s.readErr
	s.mu.Unlock()
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return s.LocalDaemonSource.ReadThread(ctx, params)
}

func TestScheduleAdapter_PollTurnLiveReadErrorDoesNotClaimDaemonDead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turn2Entered := make(chan struct{})
	turn2Release := make(chan struct{})
	var once sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 1 {
				once.Do(func() { close(turn2Entered) })
				select {
				case <-turn2Release:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}

	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	faultSrc := &faultReadSource{LocalDaemonSource: f.source}
	f.sources.Add(faultSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources
	defer close(turn2Release)

	// Complete turn 1 so the session exists in Past with terminal history for turn 1.
	t1, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID:   "mut-poll-b1-t1",
		Input:              "turn 1",
	})
	if err != nil {
		t.Fatalf("StartTurn(1): %v", err)
	}
	testwait.Until(t, "turn 1 completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t1.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	testwait.Until(t, "daemon idle before turn 2", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
		return readErr == nil && !tgt.Busy && tgt.ActiveTurnID == ""
	})
	f.cfg.Past.RefreshOne(daemon.entry.SessionID)

	// Start turn 2 and hold it in flight.
	t2, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID:   "mut-poll-b1-t2",
		Input:              "turn 2",
	})
	if err != nil {
		t.Fatalf("StartTurn(2): %v", err)
	}
	<-turn2Entered

	// Case 1: transient live-read error while session exists in Past must NOT claim DaemonDead.
	transientErr := appwire.SessionUnavailable("local daemon unavailable: connection reset")
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); pollErr == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(transient live err) = (%+v, %v), want error and DaemonDead=false", rs, pollErr)
	}

	// Case 2: context.Canceled on live read while session exists in Past must NOT claim DaemonDead.
	faultSrc.setReadErr(context.Canceled)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); !errors.Is(pollErr, context.Canceled) || rs.DaemonDead {
		t.Fatalf("PollTurn(ctx.Canceled) = (%+v, %v), want context.Canceled and DaemonDead=false", rs, pollErr)
	}

	// Case 3: transient live-read error for turn 1 (which HAS saved terminal history) DOES settle.
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t1.TurnID); pollErr != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn(saved terminal turn on live err) = (%+v, %v), want StatusSucceeded", rs, pollErr)
	}

	// Case 4: genuinely dead local daemon (no live entry, saved session exists, turn 2 not terminal)
	// reports DaemonDead=true rather than ErrTargetMissing.
	faultSrc.setReadErr(nil)
	f.spawner.stopDaemon(daemon.entry.SessionID)
	f.cfg.Past.RefreshOne(daemon.entry.SessionID)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, "turn-unrecorded-dead"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(dead local daemon, unrecorded turn) = (%+v, %v), want DaemonDead=true, nil err", rs, pollErr)
	}
}

func TestScheduleAdapter_ConfiguredPeerUnreachableDefersNotTargetMissing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hosts, err := hostreg.New([]hostreg.Host{{Name: "peer-a", SSH: "peer-a.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}

	f := newScheduleAdapterFixture(t, nil)
	f.cfg.RemoteHostRegistry = hosts
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg

	// Configured host "peer-a" has no appsource registered yet (e.g. startup
	// reconnect window): ReadTarget, PollTurn, Interrupt, and LookupTurn must
	// classify ErrSourceNotFound as a transient transport error, never missing.
	const configuredRef = "peer-a:sess-remote-1"
	if tgt, readErr := f.adapter.ReadTarget(ctx, configuredRef); readErr == nil || errors.Is(readErr, schedule.ErrTargetMissing) || tgt.Exists {
		t.Fatalf("ReadTarget(configured unreachable peer) = (%+v, %v), want non-missing transport error", tgt, readErr)
	}
	if rs, pollErr := f.adapter.PollTurn(ctx, configuredRef, "sess-remote-1", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(configured unreachable peer) = (%+v, %v), want non-missing transport error", rs, pollErr)
	}
	if intErr := f.adapter.Interrupt(ctx, configuredRef, "inst-1", "mut-peer-int"); intErr == nil || errors.Is(intErr, schedule.ErrTargetMissing) {
		t.Fatalf("Interrupt(configured unreachable peer) = %v, want non-missing transport error", intErr)
	}
	if _, found, lookupErr := f.adapter.LookupTurn(ctx, configuredRef, "mut-peer-1"); lookupErr == nil || errors.Is(lookupErr, schedule.ErrTargetMissing) || found {
		t.Fatalf("LookupTurn(configured unreachable peer) = (found=%v, err=%v), want non-missing transport error", found, lookupErr)
	}

	// Unconfigured host "ghost" classifies as target-missing.
	const unconfiguredRef = "ghost:sess-remote-2"
	if tgt, readErr := f.adapter.ReadTarget(ctx, unconfiguredRef); readErr != nil || tgt.Exists {
		t.Fatalf("ReadTarget(unconfigured host) = (%+v, %v), want Exists=false, nil", tgt, readErr)
	}
	if _, pollErr := f.adapter.PollTurn(ctx, unconfiguredRef, "sess-remote-2", "turn_m1"); !errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(unconfigured host) = %v, want ErrTargetMissing", pollErr)
	}
	if _, _, lookupErr := f.adapter.LookupTurn(ctx, unconfiguredRef, "mut-ghost-1"); !errors.Is(lookupErr, schedule.ErrTargetMissing) {
		t.Fatalf("LookupTurn(unconfigured host) = %v, want ErrTargetMissing", lookupErr)
	}

	// Once "peer-a" is removed from the live host registry, it classifies as missing.
	if err := hosts.Remove("peer-a"); err != nil {
		t.Fatalf("hosts.Remove: %v", err)
	}
	if tgt, readErr := f.adapter.ReadTarget(ctx, configuredRef); readErr != nil || tgt.Exists {
		t.Fatalf("ReadTarget(removed host) = (%+v, %v), want Exists=false, nil", tgt, readErr)
	}
	if _, pollErr := f.adapter.PollTurn(ctx, configuredRef, "sess-remote-1", "turn_m1"); !errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(removed host) = %v, want ErrTargetMissing", pollErr)
	}

	// Static RemoteHosts fallback when RemoteHostRegistry is nil.
	f.cfg.RemoteHostRegistry = nil
	f.cfg.RemoteHosts = []hostreg.Host{{Name: "peer-static", SSH: "peer-static.example"}}
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg
	if _, pollErr := f.adapter.PollTurn(ctx, "peer-static:sess-3", "sess-3", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(static RemoteHosts peer) = %v, want non-missing transport error", pollErr)
	}
}

func TestScheduleAdapter_ParkedSteerIsBusy(t *testing.T) {
	// Unit coverage across all three steering methods: non-incorporated steering
	// on an otherwise idle thread (Queue.Depth == 0) must classify as busy.
	for _, method := range []string{
		appwire.MethodTurnSteer,
		appwire.MethodTurnPromoteQueuedAsSteer,
		appwire.MethodTurnDrainAsSteer,
		appwire.MethodNotesHumanSet,
	} {
		resting := appwire.Thread{
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener: appwire.EvenerThread{
				PendingMutations: []appwire.PendingMutation{{
					ClientMutationID: "mut-parked-steer",
					Method:           method,
					ExecutionState:   "accepted",
				}},
			},
		}
		if !isScheduleThreadBusy(resting) {
			t.Errorf("isScheduleThreadBusy(method=%q state=accepted) = false, want true", method)
		}
		incorporated := resting
		incorporated.Evener.PendingMutations = []appwire.PendingMutation{{
			ClientMutationID: "mut-inc-steer",
			Method:           method,
			ExecutionState:   "incorporated",
		}}
		if isScheduleThreadBusy(incorporated) {
			t.Errorf("isScheduleThreadBusy(method=%q state=incorporated) = true, want false", method)
		}
	}

	// End-to-end real session fixture: Stop while turn 1 runs with a pending
	// steer leaves Queue.Depth == 0 and a parked steer in PendingMutations;
	// ReadTarget must report Busy=true and Loop.Tick must keep the run pending.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnEntered := make(chan struct{})
	turnRelease := make(chan struct{})
	var once sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				once.Do(func() { close(turnEntered) })
				select {
				case <-turnRelease:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
	f.spawner.addExistingDaemon(daemon)
	defer close(turnRelease)

	t0, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("initial ReadTarget: %v", err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-steer-turn1",
		Input:              "long turn",
	}); err != nil {
		t.Fatalf("StartTurn(1): %v", err)
	}
	<-turnEntered

	if _, err := daemon.currentSession().AcceptClientMutationSteer(appwire.TurnSteerParams{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-parked-steer-1",
		Input:              []appwire.InputItem{{Type: "text", Text: "PARKED-STEER-INPUT"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if err := f.adapter.Interrupt(ctx, daemon.ref, t0.InstanceID, "mut-stop-steer"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	testwait.Until(t, "session rests idle with parked steer", func() bool {
		q, pending := daemon.currentSession().ClientMutationProjection()
		daemon.daemon.RefreshThreadEnvelope()
		tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
		hasSteer := false
		for _, p := range pending {
			if p.Method == appwire.MethodTurnSteer && p.ExecutionState != "incorporated" {
				hasSteer = true
			}
		}
		return readErr == nil && q.Depth == 0 && hasSteer && tgt.ActiveTurnID == ""
	})

	parkedTarget, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("ReadTarget(parked steer): %v", err)
	}
	if !parkedTarget.Exists || !parkedTarget.Busy {
		t.Fatalf("ReadTarget(parked steer) = %+v, want Exists=true Busy=true", parkedTarget)
	}

	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	jobPath := filepath.Join(schedDir, "parked-steer.toml")
	jobTOML := fmt.Sprintf(`
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "MUST-NOT-CLEAR-PARKED-STEER"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	callsBefore := daemon.startCalls.Load()
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	if got := daemon.startCalls.Load(); got != callsBefore {
		t.Fatalf("StartTurn called on parked steer: calls %d -> %d", callsBefore, got)
	}
	st, _ := store.Load()
	js := st.Jobs["parked-steer"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		t.Fatalf("job state on parked steer = %+v, want active_run status=pending", js)
	}
}

func scheduleAskUserResponse(callID, question string) llm.Response {
	args, _ := json.Marshal(map[string]any{
		"questions": []any{
			map[string]any{
				"question": question,
				"options": []any{
					map[string]any{"label": "Yes", "description": "Go"},
					map[string]any{"label": "No", "description": "Stop"},
				},
			},
		},
	})
	return llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        callID,
					Name:      "ask_user",
					Arguments: args,
				},
			}},
		},
	}
}

func TestScheduleAdapter_ClassifyStartTurnErrors(t *testing.T) {
	cfg := hubcore.WebConfig{}
	const localRef = "local:sess-start-classify"
	const remoteRef = "peer-1:sess-start-classify"

	withJournaledCause := func(w appwire.WireError, mutID string) appwire.WireError {
		w = w.NotAccepted(mutID)
		data, _ := appwire.ErrorDataOf(w.Data)
		data.Cause = appwire.JournaledRejectionCause
		w.Data = data
		return w
	}

	cases := []struct {
		name string
		ref  string
		err  error
		want error // nil means must remain unwrapped/transient
	}{
		{"hub_launch_error", localRef, appwire.HubLaunchError("expired credentials"), schedule.ErrLaunchRejected},
		{"provider_unavailable", localRef, appwire.WireError{Code: appwire.CodeUnavailable, Message: "provider unavailable", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorProviderUnavailable}}, schedule.ErrLaunchRejected},
		{"invalid_params", localRef, appwire.InvalidParams("invalid input"), schedule.ErrLaunchRejected},
		{"invalid_request", localRef, appwire.WireError{Code: appwire.CodeInvalidRequest, Message: "invalid request"}, schedule.ErrLaunchRejected},
		{"not_accepted_non_conflict", localRef, appwire.InternalError("refused").NotAccepted("mut-refused"), schedule.ErrLaunchRejected},
		{"typed_budget_exhausted", localRef, withJournaledCause(appwire.BudgetExhausted("max_turns exhausted at limit 25"), "mut-budget"), schedule.ErrLaunchRejected},
		{"legacy_budget_exhausted_bare", localRef, appwire.Conflict("max_turns exhausted at limit 10"), schedule.ErrLaunchRejected},
		{"legacy_budget_exhausted_journaled", localRef, withJournaledCause(appwire.Conflict("max_turns exhausted at limit 25"), "mut-max-turns"), schedule.ErrLaunchRejected},
		{"acp_owner_disconnected", remoteRef, appwire.Unavailable("ACP owner disconnected; resume the thread explicitly"), schedule.ErrLaunchRejected},
		{"acp_archive_readonly", remoteRef, appwire.Unavailable("saved ACP history is read-only; explicitly resume the owning harness to continue"), schedule.ErrLaunchRejected},
		{"typed_target_busy", localRef, withJournaledCause(appwire.TargetBusy("target session is busy"), "mut-busy"), schedule.ErrTargetBusy},
		{"active_turn_conflict", localRef, appwire.Conflict("turn is already active"), schedule.ErrTargetBusy},
		{"interrupt_pending_bare", localRef, appwire.Conflict("turn interrupt is pending"), schedule.ErrTargetBusy},
		{"interrupt_pending_journaled", localRef, withJournaledCause(appwire.Conflict("turn interrupt is pending"), "mut-int-pending"), schedule.ErrTargetBusy},
		{"payload_hash_conflict", localRef, appwire.Conflict("payload hash mismatch"), schedule.ErrMutationRejected},
		{"resource_not_found", remoteRef, appwire.ResourceNotFound("session not found: peer-1:sess-start-classify"), schedule.ErrTargetMissing},
		{"remote_clean_dead_session_stays_transient", remoteRef, appwire.SessionUnavailable("thread not found: sess-start-classify"), nil},
		{"local_eof_transient", localRef, appwire.SessionUnavailable("local daemon unavailable: eof"), nil},
		{"peer_disconnected", remoteRef, appwire.Unavailable("peer disconnected"), nil},
		{"lifecycle_preparing", localRef, appwire.LifecycleUnavailable("preparing"), nil},
		{"backpressure", localRef, appwire.BackpressureRefusal("mut-bp", "queue saturated"), nil},
		{"hard_cap", localRef, appwire.HardCapRefusal("mut-hc", "queue full"), nil},
		{"canceled_wrapped", localRef, causedWireError{wire: appwire.HubLaunchError("canceled").NotAccepted("mut-cancel"), cause: context.Canceled}, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyScheduleStartTurnError(cfg, tc.ref, tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("classifyScheduleStartTurnError = %v, want %v", got, tc.want)
				}
				return
			}
			for _, sentinel := range []error{schedule.ErrLaunchRejected, schedule.ErrTargetBusy, schedule.ErrMutationRejected, schedule.ErrTargetMissing} {
				if errors.Is(got, sentinel) {
					t.Fatalf("transient error mapped to %v (%v), want unclassified", sentinel, got)
				}
			}
		})
	}
}

func TestScheduleAdapter_RemoteDaemonRestartRequiredDefersWithoutAttemptChurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	restartWire := appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: "Session restart required: daemon uses an incompatible protocol.",
		Data:    appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, Cause: "daemonRestartRequired"},
	}

	// 1. Bare wire Conflict carrying Cause: "daemonRestartRequired" defers raw
	// (neither ErrMutationRejected nor ErrLaunchRejected nor ErrTargetBusy).
	got := classifyScheduleStartTurnError(hubcore.WebConfig{}, "peer-rr:sess-rr", restartWire)
	if errors.Is(got, schedule.ErrMutationRejected) || errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrTargetBusy) {
		t.Fatalf("classifyScheduleStartTurnError(remote daemonRestartRequired) = %v, want raw deferred error", got)
	}
	if !isDaemonRestartRequiredError(got) {
		t.Fatalf("classifyScheduleStartTurnError(remote daemonRestartRequired) lost cause: %v", got)
	}

	// 2. Local twin wrapped in sessionRecoveryAdmissionError stays ErrLaunchRejected.
	localErr := sessionRecoveryAdmissionError{restartWire}
	if gotLocal := classifyScheduleStartTurnError(hubcore.WebConfig{}, "local:sess-rr", localErr); !errors.Is(gotLocal, schedule.ErrLaunchRejected) {
		t.Fatalf("classifyScheduleStartTurnError(local sessionRecoveryAdmissionError) = %v, want ErrLaunchRejected", gotLocal)
	}

	// 3. End-to-end remote StartTurn on a ThreadStatusRestartRequired target:
	// forwards Automatic: true on MethodThreadResume and defers raw on refusal.
	var resumeSawAutomatic atomic.Bool
	var resumeCalls atomic.Int32
	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-restart-req", Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	readReply := func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{
			BootGeneration: appwire.DaemonlessBootGeneration,
			Thread: appwire.Thread{
				ID:        "sess-rr",
				SessionID: "sess-rr",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusRestartRequired},
				Evener:    appwire.EvenerThread{Ref: "local:sess-rr"},
			},
		}, nil
	}
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadRead, readReply)
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodEvenerThreadMetadataRead, readReply)
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadResume, func(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
		resumeCalls.Add(1)
		resumeSawAutomatic.Store(params.Automatic)
		return appwire.ThreadResumeResponse{}, restartWire
	})
	var startSawRequireIdle atomic.Bool
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		startSawRequireIdle.Store(params.RequireIdle)
		return appwire.TurnStartResponse{}, restartWire
	})
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	f := newScheduleAdapterFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer-rr", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	f.sources.Add(remoteSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources

	_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                "peer-rr:sess-rr",
		ExpectedInstanceID: "sess-rr",
		ClientMutationID:   "mut-rr-1",
		Input:              "scheduled ping",
	})
	if err == nil || errors.Is(err, schedule.ErrMutationRejected) || errors.Is(err, schedule.ErrLaunchRejected) || errors.Is(err, schedule.ErrTargetBusy) {
		t.Fatalf("StartTurn(remote restartRequired) = %v, want raw deferred error", err)
	}
	if !isDaemonRestartRequiredError(err) || !startSawRequireIdle.Load() {
		t.Fatalf("StartTurn err=%v (restartRequired=%v) remote MethodTurnStart requireIdle=%v, want restartRequired + true", err, isDaemonRestartRequiredError(err), startSawRequireIdle.Load())
	}
}

func TestScheduleAdapter_InterruptConflictMapsToErrInterruptConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	f := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	f.spawner.addExistingDaemon(daemon)

	// Interrupting an idle (quiesced) daemon journals Conflict("session is not
	// processing"); adapter.Interrupt must map it to schedule.ErrInterruptConflict
	// both on first call and on journaled replay.
	if err := f.adapter.Interrupt(ctx, daemon.ref, daemon.entry.InstanceID, "mut-idle-cancel"); !errors.Is(err, schedule.ErrInterruptConflict) {
		t.Fatalf("Interrupt(idle first call) = %v, want ErrInterruptConflict", err)
	}
	if err := f.adapter.Interrupt(ctx, daemon.ref, daemon.entry.InstanceID, "mut-idle-cancel"); !errors.Is(err, schedule.ErrInterruptConflict) {
		t.Fatalf("Interrupt(idle journaled replay) = %v, want ErrInterruptConflict", err)
	}
}

func TestScheduleAdapter_LookupCreatedResolvesInitialTurnMutationID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	f := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	f.spawner.addExistingDaemon(daemon)

	// Land Turn 1 under an initial turn mutation ID on the live daemon, and seed
	// CreationStore with CommitSpawned only (simulating a hub crash after Turn 1
	// landed but before CommitCompleted wrote TurnSnapshot).
	const initTurnMutID = "mut-init-turn-crash-1"
	turnRes, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID:   initTurnMutID,
		Input:              "initial turn before hub crash",
	})
	if err != nil {
		t.Fatalf("StartTurn(initial): %v", err)
	}

	hash, err := hubcore.CreationPayloadHash(appwire.ThreadStartParams{CWD: f.workDir, Model: "openai/gpt-5.2"})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := f.cfg.CreationStore.Acquire(ctx, "mut-create-landed", hash, true, initTurnMutID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.CreationStore.CommitSpawned("mut-create-landed", daemon.ref, daemon.entry.SessionID, daemon.entry.InstanceID); err != nil {
		t.Fatal(err)
	}
	f.cfg.CreationStore.ReleaseOwner(acq.Owner, appwire.ThreadStartResponse{}, nil)

	got, found, err := f.adapter.LookupCreated(ctx, "mut-create-landed")
	if err != nil || !found {
		t.Fatalf("LookupCreated(landed initial turn) = (%+v, %v, %v), want found with TurnID=%q", got, found, err, turnRes.TurnID)
	}
	if got.TurnID != turnRes.TurnID {
		t.Fatalf("LookupCreated TurnID = %q, want %q", got.TurnID, turnRes.TurnID)
	}

	// Turnless record whose InitialTurnMutationID never landed still returns TurnID=="".
	acq2, err := f.cfg.CreationStore.Acquire(ctx, "mut-create-noturn", hash, true, "mut-init-never-landed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.CreationStore.CommitSpawned("mut-create-noturn", daemon.ref, daemon.entry.SessionID, daemon.entry.InstanceID); err != nil {
		t.Fatal(err)
	}
	f.cfg.CreationStore.ReleaseOwner(acq2.Owner, appwire.ThreadStartResponse{}, nil)

	gotNoTurn, found, err := f.adapter.LookupCreated(ctx, "mut-create-noturn")
	if err != nil || !found || gotNoTurn.TurnID != "" {
		t.Fatalf("LookupCreated(unlanded initial turn) = (%+v, %v, %v), want found with empty TurnID", gotNoTurn, found, err)
	}

	// Non-ErrTargetMissing LookupTurn error (configured unreachable peer) must propagate.
	hosts, err := hostreg.New([]hostreg.Host{{Name: "peer-lookup", SSH: "peer-lookup.example"}})
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.RemoteHostRegistry = hosts
	f.adapter.cfg = f.cfg
	acq3, err := f.cfg.CreationStore.Acquire(ctx, "mut-create-peer-err", hash, true, "mut-init-peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.CreationStore.CommitSpawned("mut-create-peer-err", "peer-lookup:sess-r", "sess-r", "inst-r"); err != nil {
		t.Fatal(err)
	}
	f.cfg.CreationStore.ReleaseOwner(acq3.Owner, appwire.ThreadStartResponse{}, nil)

	if _, _, err := f.adapter.LookupCreated(ctx, "mut-create-peer-err"); err == nil || errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("LookupCreated(unreachable peer lookup err) = %v, want non-ErrTargetMissing error", err)
	}
}

func TestScheduleAdapter_PollTurnSessionlessDeadErrorRequiresRosterAbsence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const sessionID = "02wMz5Txv5aIxgf9yVdd0N"
	const ref = "local:" + sessionID

	// Subcase 1: fresh session not in Past, LocalDaemonSource returns
	// isDeadSessionError, and Roster has an unconfirmed claim (discovery error).
	// PollTurn must defer (return non-ErrTargetMissing error), never settle.
	f := newScheduleAdapterFixture(t, nil)
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "424242.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	incompleteRoster := hubcore.NewRoster(runDir, nil).SetProcessAlive(func(int) bool { return true })
	incompleteRoster.Refresh()
	f.cfg.Roster = incompleteRoster
	f.adapter.cfg = f.cfg

	if rs, err := f.adapter.PollTurn(ctx, ref, sessionID, "turn_m1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(sessionless, incomplete roster) = (%+v, %v), want deferred non-target-missing error", rs, err)
	}

	// Subcase 2: incompatible live owner in Roster (route miss, not absence).
	incompatibleRoster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: 4242, Protocol: "evener-appwire-v4", ThreadID: sessionID, SessionID: sessionID},
		SessionID: sessionID,
		Status:    appwire.ThreadStatusRestartRequired,
	})
	f.cfg.Roster = incompatibleRoster
	f.adapter.cfg = f.cfg

	if rs, err := f.adapter.PollTurn(ctx, ref, sessionID, "turn_m1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(sessionless, incompatible owner) = (%+v, %v), want deferred non-target-missing error", rs, err)
	}

	// Subcase 3: Roster confirms absence on sessionless target -> ErrTargetMissing.
	absentRoster := hubcore.NewRoster("", nil)
	f.cfg.Roster = absentRoster
	f.adapter.cfg = f.cfg

	if _, err := f.adapter.PollTurn(ctx, ref, sessionID, "turn_m1"); !errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(sessionless, confirmed absence) = %v, want ErrTargetMissing", err)
	}

	// Subcase 4: session in Past + Roster confirms absence -> DaemonDead=true.
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	savedID := daemon.entry.SessionID
	savedRef := daemon.ref
	daemon.close()
	f.cfg.Past.RefreshOne(savedID)
	if rs, err := f.adapter.PollTurn(ctx, savedRef, savedID, "turn-unrecorded"); err != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(saved session, confirmed absence) = (%+v, %v), want DaemonDead=true, nil err", rs, err)
	}
}

func TestScheduleAdapter_ParkedHumanNoteIsBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	turnEntered := make(chan struct{})
	turnRelease := make(chan struct{})
	var once sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				once.Do(func() { close(turnEntered) })
				select {
				case <-turnRelease:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
	f.spawner.addExistingDaemon(daemon)
	defer close(turnRelease)

	t0, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("initial ReadTarget: %v", err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   "mut-note-turn1",
		Input:              "long turn",
	}); err != nil {
		t.Fatalf("StartTurn(1): %v", err)
	}
	<-turnEntered

	if _, err := daemon.currentSession().SetHumanNote("mut-parked-note-1", "hold release until review"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if err := f.adapter.Interrupt(ctx, daemon.ref, t0.InstanceID, "mut-stop-note"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	testwait.Until(t, "session rests idle with parked human note", func() bool {
		q, pending := daemon.currentSession().ClientMutationProjection()
		daemon.daemon.RefreshThreadEnvelope()
		tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
		hasNote := false
		for _, p := range pending {
			if p.Method == appwire.MethodNotesHumanSet && p.ExecutionState != "incorporated" {
				hasNote = true
			}
		}
		return readErr == nil && q.Depth == 0 && hasNote && tgt.ActiveTurnID == ""
	})

	parkedTarget, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("ReadTarget(parked human note): %v", err)
	}
	if !parkedTarget.Exists || !parkedTarget.Busy {
		t.Fatalf("ReadTarget(parked human note) = %+v, want Exists=true Busy=true", parkedTarget)
	}

	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	jobPath := filepath.Join(schedDir, "parked-note.toml")
	jobTOML := fmt.Sprintf(`
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "MUST-NOT-DELIVER-PARKED-NOTE"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}

	callsBefore := daemon.startCalls.Load()
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	if got := daemon.startCalls.Load(); got != callsBefore {
		t.Fatalf("StartTurn called on parked human note: calls %d -> %d", callsBefore, got)
	}
	st, _ := store.Load()
	js := st.Jobs["parked-note"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		t.Fatalf("job state on parked human note = %+v, want active_run status=pending", js)
	}
}

func TestScheduleAdapter_RemotePollTurnAfterThreadClearReadsOriginalPast(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Set up a real remote hub serving a live daemon, run Turn 1 to completion,
	// then thread/clear (replaceInstance) so the workspace ref points to a new
	// live session while the original session lives only in the remote's Past store.
	remote := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, true, nil)
	remote.spawner.addExistingDaemon(daemon)
	origSessionID := daemon.entry.SessionID

	res, err := remote.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: origSessionID,
		ClientMutationID:   "mut-remote-before-clear",
		Input:              "REMOTE-BEFORE-CLEAR",
	})
	if err != nil {
		t.Fatalf("remote StartTurn: %v", err)
	}
	testwait.Until(t, "remote turn 1 settles before clear", func() bool {
		rs, pollErr := remote.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})

	daemon.replaceInstance(t)
	if _, err := remote.cfg.Past.Rebuild(); err != nil {
		t.Fatalf("remote Past.Rebuild: %v", err)
	}

	recSrc := &recordingLocalReadSource{LocalDaemonSource: remote.source}
	remote.sources.Add(recSrc)
	remoteAppSrv := newHubAppServer(remote.cfg, remote.sources)
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteAppSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	// Wire controller hub with a real RemoteHubSource pointing to the remote hub.
	controller := newScheduleAdapterFixture(t, nil)
	remoteSource := appsource.NewRemoteHubSource("peer-clear", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSource.SetHostOnline(func() bool { return true })
	controller.sources.Add(remoteSource)

	remoteRef := "peer-clear:" + origSessionID
	rs, err := controller.adapter.PollTurn(ctx, remoteRef, origSessionID, res.TurnID)
	if err != nil {
		t.Fatalf("controller PollTurn after remote thread/clear: %v", err)
	}
	if rs.Status != schedule.StatusSucceeded || !rs.DaemonDead {
		t.Fatalf("controller PollTurn after remote thread/clear = %+v, want Status=%q DaemonDead=true", rs, schedule.StatusSucceeded)
	}
	reads := recSrc.recorded()
	if len(reads) != 2 {
		t.Fatalf("remote thread/read calls = %d (%+v), want 2", len(reads), reads)
	}
	if reads[1].params.Ref != "" || reads[1].params.ThreadID != origSessionID || !isDeadSessionError(reads[1].err) {
		t.Fatalf("fallback remote read = {Ref:%q ThreadID:%q err:%v}, want Ref=\"\" ThreadID=%q and live-route miss (direct Past fallback)", reads[1].params.Ref, reads[1].params.ThreadID, reads[1].err, origSessionID)
	}
}

type recordedLocalRead struct {
	params appwire.ThreadReadParams
	err    error
}

type recordingLocalReadSource struct {
	*appsource.LocalDaemonSource
	mu    sync.Mutex
	reads []recordedLocalRead
}

func (s *recordingLocalReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	resp, err := s.LocalDaemonSource.ReadThread(ctx, params)
	s.mu.Lock()
	s.reads = append(s.reads, recordedLocalRead{params: params, err: err})
	s.mu.Unlock()
	return resp, err
}

func (s *recordingLocalReadSource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	ref, err := s.LocalDaemonSource.ResolveRelaySession(params)
	s.mu.Lock()
	s.reads = append(s.reads, recordedLocalRead{params: params, err: err})
	s.mu.Unlock()
	return ref, err
}

func (s *recordingLocalReadSource) ResolveRelaySessionWithAdmission(params appwire.ThreadReadParams) (appwire.Ref, string, error) {
	ref, key, err := s.LocalDaemonSource.ResolveRelaySessionWithAdmission(params)
	s.mu.Lock()
	s.reads = append(s.reads, recordedLocalRead{params: params, err: err})
	s.mu.Unlock()
	return ref, key, err
}

func (s *recordingLocalReadSource) recorded() []recordedLocalRead {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reads)
}

type remoteScriptedReadSource struct {
	appsource.Source
	id       string
	readFunc func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
}

func (s *remoteScriptedReadSource) ID() string { return s.id }

func (s *remoteScriptedReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	return s.readFunc(ctx, params)
}

func TestScheduleAdapter_PollTurnRemoteDeadSessionNotWedgedByLocalRoster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hosts, err := hostreg.New([]hostreg.Host{
		{Name: "peer-nb1", SSH: "peer-nb1.example"},
		{Name: "peer-down", SSH: "peer-down.example"},
	})
	if err != nil {
		t.Fatal(err)
	}

	f := newScheduleAdapterFixture(t, nil)
	f.cfg.RemoteHostRegistry = hosts
	f.cfg.Roster = hubcore.NewRoster("", nil) // non-nil local roster, as in production
	f.adapter.cfg = f.cfg

	f.sources.Add(&remoteScriptedReadSource{
		id: "peer-nb1",
		readFunc: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			switch params.Ref {
			case "peer-nb1:sess-gone":
				return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("thread not found: sess-gone")
			case "peer-nb1:sess-saved":
				return appwire.ThreadReadResponse{
					BootGeneration: appwire.DaemonlessBootGeneration,
					Thread: appwire.Thread{
						ID:        "sess-saved",
						SessionID: "sess-saved",
						Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
						Evener:    appwire.EvenerThread{Ref: "peer-nb1:sess-saved"},
					},
				}, nil
			default:
				return appwire.ThreadReadResponse{}, appwire.Unavailable("unexpected ref")
			}
		},
	})

	// 1. Sessionless remote target whose reachable peer returns thread-not-found
	// must settle with ErrTargetMissing even when cfg.Roster != nil.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-nb1:sess-gone", "sess-gone", "turn_m1"); !errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(remote dead sessionless with Roster!=nil) = (%+v, %v), want ErrTargetMissing", rs, pollErr)
	}

	// 2. Saved remote target (daemonless/closed from remote Past) settles DaemonDead=true.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-nb1:sess-saved", "sess-saved", "turn-unrecorded"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(remote saved daemonless with Roster!=nil) = (%+v, %v), want DaemonDead=true, nil err", rs, pollErr)
	}

	// 3. Unreachable configured remote peer (ErrSourceNotFound) still defers.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-down:sess-down", "sess-down", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(unreachable configured peer with Roster!=nil) = (%+v, %v), want deferred transport error", rs, pollErr)
	}

	// 4. Local sessionless target with incomplete Roster discovery still defers.
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "424242.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	incompleteRoster := hubcore.NewRoster(runDir, nil).SetProcessAlive(func(int) bool { return true })
	incompleteRoster.Refresh()
	f.cfg.Roster = incompleteRoster
	f.adapter.cfg = f.cfg
	if rs, pollErr := f.adapter.PollTurn(ctx, "local:sess-local-unconfirmed", "sess-local-unconfirmed", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(local sessionless, incomplete roster) = (%+v, %v), want deferred error", rs, pollErr)
	}
}

type staleOnceLocalSource struct {
	*appsource.LocalDaemonSource
	once    sync.Once
	onStale func()
}

func (s *staleOnceLocalSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	triggered := false
	s.once.Do(func() {
		triggered = true
		if s.onStale != nil {
			s.onStale()
		}
	})
	if triggered {
		return appwire.TurnStartResponse{}, appwire.Conflict("thread instance is stale").NotAccepted(params.ClientMutationID)
	}
	return s.LocalDaemonSource.StartTurn(ctx, params)
}

type remoteStaleColdSource struct {
	appsource.Source
	id          string
	readCount   atomic.Int32
	startCount  atomic.Int32
	resumeCount atomic.Int32
}

func (s *remoteStaleColdSource) ID() string { return s.id }

func (s *remoteStaleColdSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	ch := make(chan appwire.Notification)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (s *remoteStaleColdSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.readCount.Add(1)
	if s.startCount.Load() == 0 {
		// Initial remote check + prepareRelay before first StartTurn: live idle target.
		return appwire.ThreadReadResponse{
			BootGeneration: "live-1",
			Thread: appwire.Thread{
				ID:        "sess-rc",
				SessionID: "sess-rc",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-old"},
			},
		}, nil
	}
	if s.resumeCount.Load() == 0 {
		// After stale StartTurn, before ResumeThread: replacement session is cold (saved read shows Busy=false).
		return appwire.ThreadReadResponse{
			BootGeneration: appwire.DaemonlessBootGeneration,
			Thread: appwire.Thread{
				ID:        "sess-rc2",
				SessionID: "sess-rc2",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
				Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-new"},
			},
		}, nil
	}
	// Post-resume live read: restored session is resting on ask_user (Busy=true).
	return appwire.ThreadReadResponse{
		BootGeneration: "live-2",
		Thread: appwire.Thread{
			ID:        "sess-rc2",
			SessionID: "sess-rc2",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-new", AskPending: true},
		},
	}, nil
}

func (s *remoteStaleColdSource) StartTurn(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	n := s.startCount.Add(1)
	if n == 1 {
		return appwire.TurnStartResponse{}, appwire.Conflict("thread instance is stale").NotAccepted(params.ClientMutationID)
	}
	if !params.RequireIdle {
		return appwire.TurnStartResponse{}, errors.New("StartTurn retry must carry RequireIdle=true")
	}
	// Remote peer enforces RequireIdle atomically after auto-resuming the cold replacement.
	return appwire.TurnStartResponse{}, appwire.TargetBusy("target session is busy").NotAccepted(params.ClientMutationID)
}

func (s *remoteStaleColdSource) ResumeThread(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	s.resumeCount.Add(1)
	return appwire.ThreadResumeResponse{
		Thread: appwire.Thread{
			ID:        "sess-rc2",
			SessionID: "sess-rc2",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-new", AskPending: true},
		},
	}, nil
}

func TestScheduleAdapter_StaleRetryResumesColdAndInterruptNeverMisclassifiesSavedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	t.Run("local_cold_sticky_at_stale_retry_resumes_instead_of_recreating", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
		f.spawner.addExistingDaemon(daemon)
		origID := daemon.entry.SessionID
		origRef := daemon.ref

		// Complete turn 1 so the session is persisted in Past.
		t1, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                origRef,
			ExpectedInstanceID: origID,
			ClientMutationID:   "mut-stale-t1",
			Input:              "turn 1",
		})
		if err != nil {
			t.Fatalf("StartTurn(1): %v", err)
		}
		testwait.Until(t, "turn 1 completes", func() bool {
			rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, t1.TurnID)
			return pollErr == nil && rs.Status == schedule.StatusSucceeded
		})
		testwait.Until(t, "daemon idle", func() bool {
			tgt, readErr := f.adapter.ReadTarget(ctx, origRef)
			return readErr == nil && !tgt.Busy && tgt.ActiveTurnID == ""
		})
		f.cfg.Past.RefreshOne(origID)

		// First StartTurn returns stale-instance AND stops the daemon so the
		// target is cold (still in Past) when the stale-retry path runs.
		staleSrc := &staleOnceLocalSource{
			LocalDaemonSource: f.source,
			onStale: func() {
				f.spawner.stopDaemon(origID)
				f.cfg.Past.RefreshOne(origID)
			},
		}
		f.sources.Add(staleSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                origRef,
			ExpectedInstanceID: "stale-old-instance",
			ClientMutationID:   "mut-stale-t2",
			Input:              "turn 2 after cold stale retry",
		})
		if err != nil {
			t.Fatalf("StartTurn(local cold at stale retry) err = %v, want resumed success (not ErrTargetMissing)", err)
		}
		if res.SessionID != origID || res.TurnID == "" {
			t.Fatalf("StartTurn result = %+v, want resumed session %q with TurnID", res, origID)
		}
	})

	t.Run("remote_cold_at_stale_retry_resumes_without_input_and_checks_busy", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc := &remoteStaleColdSource{id: "peer-stale-cold"}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-stale-cold:sess-rc",
			ExpectedInstanceID: "inst-old",
			ClientMutationID:   "mut-remote-stale",
			Input:              "PROMPT-MUST-NOT-BE-FORWARDED-BEFORE-RESUME",
		})
		if !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("StartTurn(remote cold ask at stale retry) = %v, want ErrTargetBusy", err)
		}
		if got := remoteSrc.startCount.Load(); got != 2 {
			t.Fatalf("StartTurn calls = %d, want 2 (initial stale + single refreshed RequireIdle retry)", got)
		}
	})

	t.Run("dead_local_session_in_past_not_target_missing_on_start_or_interrupt", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
		origID := daemon.entry.SessionID
		origRef := daemon.ref
		daemon.close()
		f.cfg.Past.RefreshOne(origID)

		deadErr := appwire.SessionUnavailable("thread not found: " + origID)
		if got := classifyScheduleStartTurnError(f.cfg, origRef, deadErr); errors.Is(got, schedule.ErrTargetMissing) {
			t.Fatalf("classifyScheduleStartTurnError(dead local in Past) = %v, want non-ErrTargetMissing", got)
		}
		if got := f.adapter.Interrupt(ctx, origRef, origID, "mut-int-dead-past"); !errors.Is(got, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(dead local in Past) = %v, want ErrInterruptConflict (poll saved history, not target_missing)", got)
		}
		// Truly missing session still maps to ErrTargetMissing.
		if got := f.adapter.Interrupt(ctx, "local:truly-gone", "inst-gone", "mut-int-gone"); !errors.Is(got, schedule.ErrTargetMissing) {
			t.Fatalf("Interrupt(truly missing) = %v, want ErrTargetMissing", got)
		}
	})
}

func TestScheduleAdapter_PollSavedTurnPropagatesRetryableIndexErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	f := newScheduleAdapterFixture(t, nil)
	f.cfg.Roster = hubcore.NewRoster("", nil)
	f.adapter.cfg = f.cfg

	// Complete Turn 1 on a real local daemon, then stop it so it lives only in Past.
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	f.spawner.addExistingDaemon(daemon)
	origID := daemon.entry.SessionID
	origRef := daemon.ref
	t1, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                origRef,
		ExpectedInstanceID: origID,
		ClientMutationID:   "mut-index-err-t1",
		Input:              "completed before exit",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	testwait.Until(t, "turn 1 completes before daemon exits", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, t1.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	testwait.Until(t, "daemon idle before stop", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, origRef)
		return readErr == nil && !tgt.Busy && tgt.ActiveTurnID == ""
	})
	f.spawner.stopDaemon(origID)
	f.cfg.Past.RefreshOne(origID)

	// Wire a real Loop with the completed run still marked StatusRunning.
	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	f.adapter.now = func() time.Time { return now }
	jobPath := filepath.Join(schedDir, "index-err-job.toml")
	jobTOML := fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "hello"
created_at = "2026-12-07T08:00:00Z"
`, origRef)
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	if err := store.Save(schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"index-err-job": {
				LastSlot: anchor,
				ActiveRun: &schedule.Run{
					RunID:      "run_index_err_1",
					Slot:       anchor,
					Status:     schedule.StatusRunning,
					Ref:        origRef,
					SessionID:  origID,
					InstanceID: origID,
					TurnID:     t1.TurnID,
					Attempt:    1,
					StartedAt:  anchor,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	loop := schedule.NewLoop(schedDir, store, f.adapter)

	// 1. Retryable TranscriptIndexRebuilding error on saved read must defer
	// (no DaemonDead, no interrupted terminal record).
	var injectErr atomic.Pointer[error]
	rebuildingErr := error(appwire.TranscriptIndexRebuilding())
	injectErr.Store(&rebuildingErr)
	f.adapter.readSavedOwned = func(rctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams, entry hubcore.PastEntry, opts func(*transcriptWindowPackOptions)) (appwire.ThreadReadResponse, bool, error) {
		if p := injectErr.Load(); p != nil {
			return appwire.ThreadReadResponse{}, false, *p
		}
		return pastEntryItemReadResponseOwned(rctx, cfg, params, entry, opts)
	}

	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("Tick 1 (rebuilding): %v", err)
	}
	st, _ := store.Load()
	js := st.Jobs["index-err-job"]
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusRunning || len(js.Runs) != 0 || js.FailStreak != 0 {
		t.Fatalf("after TranscriptIndexRebuilding tick: js = %+v, want ActiveRun still running, 0 runs, streak=0", js)
	}

	// 2. Once rebuild completes, next Tick reads saved history and records StatusSucceeded.
	injectErr.Store(nil)
	now = now.Add(time.Minute)
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("Tick 2 (after rebuild): %v", err)
	}
	st, _ = store.Load()
	js = st.Jobs["index-err-job"]
	if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusSucceeded || js.FailStreak != 0 {
		t.Fatalf("after rebuild complete tick: js = %+v, want succeeded, streak=0", js)
	}

	// 3. Permanently failed history (TranscriptHistoryFailed) keeps DaemonDead=true treatment.
	permErr := error(appwire.TranscriptHistoryFailed(0))
	injectErr.Store(&permErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, t1.TurnID); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(TranscriptHistoryFailed) = (%+v, %v), want DaemonDead=true, nil err", rs, pollErr)
	}

	// 4. Roster-confirmed local absence with clean saved read missing the turn still settles DaemonDead=true.
	injectErr.Store(nil)
	if rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, "turn-absent"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(absent turn, confirmed absence) = (%+v, %v), want DaemonDead=true, nil err", rs, pollErr)
	}

	// 5. A canceled live read must preserve context.Canceled rather than
	// surfacing a concurrent TranscriptIndexLocked error from Past.
	lockedErr := error(appwire.TranscriptIndexLocked())
	injectErr.Store(&lockedErr)
	faultSrc := &faultReadSource{LocalDaemonSource: f.source}
	faultSrc.setReadErr(context.Canceled)
	f.sources.Add(faultSrc)
	f.adapter.sources = f.sources
	if rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, t1.TurnID); !errors.Is(pollErr, context.Canceled) || rs.DaemonDead {
		t.Fatalf("PollTurn(ctx.Canceled + TranscriptIndexLocked) = (%+v, %v), want context.Canceled and DaemonDead=false", rs, pollErr)
	}
}

type remoteInterruptTestSource struct {
	appsource.Source
	id          string
	onRead      func(appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
	onInterrupt func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error)
}

func (s *remoteInterruptTestSource) ID() string { return s.id }

func (s *remoteInterruptTestSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.onRead != nil {
		return s.onRead(params)
	}
	return appwire.ThreadReadResponse{}, errors.New("unexpected ReadThread")
}

func (s *remoteInterruptTestSource) InterruptTurn(_ context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	if s.onInterrupt != nil {
		return s.onInterrupt(params)
	}
	return appwire.TurnInterruptResponse{}, errors.New("unexpected InterruptTurn")
}

func TestScheduleAdapter_RemoteDeadInterruptPollsSavedOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	t.Run("cold_saved_remote_at_max_run_polls_saved_outcome", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		ref := "peer-nb3:sess-mr"
		var interrupted atomic.Bool
		remoteSrc := &remoteInterruptTestSource{
			id: "peer-nb3",
			onRead: func(params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				if !interrupted.Load() {
					// Before Interrupt: initial PollTurn and ReadTarget see the turn active.
					return appwire.ThreadReadResponse{
						BootGeneration: "live-1",
						Thread: appwire.Thread{
							ID:        "sess-mr",
							SessionID: "sess-mr",
							Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
							Evener:    appwire.EvenerThread{Ref: ref, InstanceID: "inst-mr", ActiveTurnID: "turn-mr"},
							Turns:     []appwire.Turn{{ID: "turn-mr", Status: appwire.TurnStatusInProgress}},
						},
					}, nil
				}
				// After Interrupt returned dead-session: remote Past serves the completed turn.
				return appwire.ThreadReadResponse{
					BootGeneration: appwire.DaemonlessBootGeneration,
					Thread: appwire.Thread{
						ID:        "sess-mr",
						SessionID: "sess-mr",
						Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
						Evener:    appwire.EvenerThread{Ref: ref, InstanceID: "inst-mr"},
						Turns:     []appwire.Turn{{ID: "turn-mr", Status: appwire.TurnStatusCompleted}},
					},
				}, nil
			},
			onInterrupt: func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				interrupted.Store(true)
				return appwire.TurnInterruptResponse{}, appwire.SessionUnavailable("thread not found: sess-mr")
			},
		}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		schedDir := filepath.Join(f.root, "schedules")
		if err := os.MkdirAll(schedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		now := slot.Add(2 * time.Hour) // past 1h max_run
		f.adapter.now = func() time.Time { return now }
		jobPath := filepath.Join(schedDir, "nb3-maxrun.toml")
		jobTOML := fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "go"
max_run = "1h"
created_at = "2026-12-07T07:00:00Z"
`, ref)
		if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
		if err := store.Save(schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"nb3-maxrun": {
					LastSlot: slot,
					ActiveRun: &schedule.Run{
						RunID:      "run_nb3_mr",
						Slot:       slot,
						Status:     schedule.StatusRunning,
						Ref:        ref,
						SessionID:  "sess-mr",
						InstanceID: "inst-mr",
						TurnID:     "turn-mr",
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		loop := schedule.NewLoop(schedDir, store, f.adapter)
		if err := loop.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		st, _ := store.Load()
		js := st.Jobs["nb3-maxrun"]
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusSucceeded || js.Runs[0].Reason != "" || js.FailStreak != 0 {
			t.Fatalf("nb3-maxrun state = %+v, want succeeded with empty reason and streak=0", js)
		}
	})

	t.Run("cold_saved_remote_at_cancel_polls_saved_outcome", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		ref := "peer-nb3:sess-del"
		var interrupted atomic.Bool
		remoteSrc := &remoteInterruptTestSource{
			id: "peer-nb3",
			onRead: func(params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				if !interrupted.Load() {
					return appwire.ThreadReadResponse{
						BootGeneration: "live-1",
						Thread: appwire.Thread{
							ID:        "sess-del",
							SessionID: "sess-del",
							Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
							Evener:    appwire.EvenerThread{Ref: ref, InstanceID: "inst-del", ActiveTurnID: "turn-del"},
							Turns:     []appwire.Turn{{ID: "turn-del", Status: appwire.TurnStatusInProgress}},
						},
					}, nil
				}
				return appwire.ThreadReadResponse{
					BootGeneration: appwire.DaemonlessBootGeneration,
					Thread: appwire.Thread{
						ID:        "sess-del",
						SessionID: "sess-del",
						Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
						Evener:    appwire.EvenerThread{Ref: ref, InstanceID: "inst-del"},
						Turns:     []appwire.Turn{{ID: "turn-del", Status: appwire.TurnStatusCompleted}},
					},
				}, nil
			},
			onInterrupt: func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				interrupted.Store(true)
				return appwire.TurnInterruptResponse{}, appwire.SessionUnavailable("thread not found: sess-del")
			},
		}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		schedDir := filepath.Join(f.root, "schedules")
		if err := os.MkdirAll(schedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		f.adapter.now = func() time.Time { return slot.Add(time.Minute) }
		store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
		if err := store.Save(schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"nb3-del": {
					LastSlot: slot,
					ActiveRun: &schedule.Run{
						RunID:      "run_nb3_del",
						Slot:       slot,
						Status:     schedule.StatusRunning,
						Ref:        ref,
						SessionID:  "sess-del",
						InstanceID: "inst-del",
						TurnID:     "turn-del",
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		loop := schedule.NewLoop(schedDir, store, f.adapter)
		if err := loop.Cancel(ctx, "nb3-del"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		st, _ := store.Load()
		js := st.Jobs["nb3-del"]
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusSucceeded {
			t.Fatalf("nb3-del state after Cancel = %+v, want succeeded outcome preserved (not cancelled)", js)
		}
	})

	t.Run("unreachable_remote_defers_and_deleted_remote_returns_target_missing", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		f.cfg.RemoteHosts = []hostreg.Host{{Name: "peer-down"}}
		f.adapter.cfg = f.cfg

		// Disconnected configured peer -> raw error (neither ErrTargetMissing nor ErrInterruptConflict).
		if err := f.adapter.Interrupt(ctx, "peer-down:sess-1", "inst-1", "mut-unreach-1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(disconnected configured peer) = %v, want raw deferrable error", err)
		}

		// Connected peer returning transport error -> raw deferrable error.
		transportErr := errors.New("dial tcp: connection reset")
		downSrc := &remoteInterruptTestSource{
			id: "peer-down",
			onInterrupt: func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				return appwire.TurnInterruptResponse{}, transportErr
			},
		}
		f.sources.Add(downSrc)
		if err := f.adapter.Interrupt(ctx, "peer-down:sess-1", "inst-1", "mut-unreach-2"); !errors.Is(err, transportErr) || errors.Is(err, schedule.ErrTargetMissing) || errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(remote transport error) = %v, want raw transportErr", err)
		}

		// Truly deleted remote target (typed TargetDeleted and ResourceNotFound) -> ErrTargetMissing.
		delErr := appwire.WireError{
			Code:    appwire.CodeInvalidParams,
			Message: "target deleted",
			Data:    appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeTargetDeleted},
		}
		delSrc := &remoteInterruptTestSource{
			id: "peer-del",
			onInterrupt: func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				return appwire.TurnInterruptResponse{}, delErr
			},
		}
		f.sources.Add(delSrc)
		if err := f.adapter.Interrupt(ctx, "peer-del:sess-gone", "inst-gone", "mut-del-1"); !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("Interrupt(remote TargetDeleted) = %v, want ErrTargetMissing", err)
		}
		delSrc.onInterrupt = func(appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			return appwire.TurnInterruptResponse{}, appwire.ResourceNotFound("session gone")
		}
		if err := f.adapter.Interrupt(ctx, "peer-del:sess-gone", "inst-gone", "mut-del-2"); !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("Interrupt(remote ResourceNotFound) = %v, want ErrTargetMissing", err)
		}
	})
}

type remotePostResumeColdSource struct {
	appsource.Source
	id          string
	resumeCount atomic.Int32
	startCount  atomic.Int32
}

func (s *remotePostResumeColdSource) ID() string { return s.id }

func (s *remotePostResumeColdSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	ch := make(chan appwire.Notification)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (s *remotePostResumeColdSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	// Always answers with a daemonless saved projection (even after ResumeThread).
	return appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-pr",
			SessionID: "sess-pr",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-pr"},
		},
	}, nil
}

func (s *remotePostResumeColdSource) ResumeThread(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	s.resumeCount.Add(1)
	return appwire.ThreadResumeResponse{
		Thread: appwire.Thread{
			ID:        "sess-pr",
			SessionID: "sess-pr",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-pr"},
		},
	}, nil
}

func (s *remotePostResumeColdSource) StartTurn(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	s.startCount.Add(1)
	if !params.RequireIdle {
		return appwire.TurnStartResponse{}, errors.New("StartTurn must carry RequireIdle=true")
	}
	// Simulate a remote peer whose daemon exited cleanly during RequireIdle start:
	// bare isDeadSessionError must stay retryable (NOT ErrTargetMissing).
	return appwire.TurnStartResponse{}, appwire.SessionUnavailable("thread not found: sess-pr")
}

func TestScheduleAdapter_SavedFallbackNeverDefeatsBusyGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	t.Run("live_ask_resting_local_transient_read_error_defers_without_answering_ask", func(t *testing.T) {
		prov := &scheduleScriptedProvider{
			handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
				if callIndex == 0 {
					args, _ := json.Marshal(map[string]any{
						"questions": []any{
							map[string]any{
								"question": "Proceed?",
								"options": []any{
									map[string]any{"label": "Yes", "description": "Go"},
									map[string]any{"label": "No", "description": "Stop"},
								},
							},
						},
					})
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID:        "call_busy_ask",
									Name:      "ask_user",
									Arguments: args,
								},
							}},
						},
					}, nil
				}
				return activityRelayTool("communicate", map[string]any{"message": "must-not-run", "next": "send_and_end_turn"}), nil
			},
		}

		f := newScheduleAdapterFixture(t, prov)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
		f.spawner.addExistingDaemon(daemon)
		targetRef := daemon.ref
		sessionID := daemon.entry.SessionID

		t0, err := f.adapter.ReadTarget(ctx, targetRef)
		if err != nil || !t0.Exists || t0.Busy {
			t.Fatalf("initial ReadTarget = (%+v, %v), want idle", t0, err)
		}
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: t0.InstanceID,
			ClientMutationID:   "mut-busy-ask-setup",
			Input:              "ask user",
		}); err != nil {
			t.Fatalf("setup StartTurn: %v", err)
		}
		testwait.Until(t, "session rests on ask_user", func() bool {
			if !daemon.currentSession().HasPendingAsk() {
				return false
			}
			daemon.mu.Lock()
			inFlight := daemon.turnDone != nil
			daemon.mu.Unlock()
			if inFlight {
				return false
			}
			tgt, readErr := f.adapter.ReadTarget(ctx, targetRef)
			return readErr == nil && tgt.Busy && tgt.ActiveTurnID == ""
		})
		// Index in Past so readCore WOULD fall back to saved history when LiveOnly=false.
		f.cfg.Past.RefreshOne(sessionID)

		// Inject transient live-read error while daemon is LIVE and resting on ask_user.
		faultSrc := &faultReadSource{LocalDaemonSource: f.source}
		faultSrc.setReadErr(appwire.SessionUnavailable("local daemon unavailable: connection reset"))
		f.sources.Add(faultSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		if tgt, readErr := f.adapter.ReadTarget(ctx, targetRef); readErr == nil {
			t.Fatalf("ReadTarget(live ask + transient read err) = (%+v, nil), want error (must not serve saved fallback as idle)", tgt)
		}

		// Full Loop tick must defer without sending input into the ask.
		schedDir := filepath.Join(f.root, "schedules")
		if err := os.MkdirAll(schedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		f.adapter.now = func() time.Time { return slot.Add(time.Minute) }
		jobTOML := fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "SCHEDULED-PROMPT-MUST-NOT-ANSWER-ASK"
created_at = "2026-12-07T07:00:00Z"
`, targetRef)
		jobPath := filepath.Join(schedDir, "busy-ask-job.toml")
		if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		anchor := slot.Add(-time.Hour)
		if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
			t.Fatal(err)
		}
		store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
		loop := schedule.NewLoop(schedDir, store, f.adapter)
		if err := loop.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if got := prov.callCount(); got != 1 {
			t.Fatalf("provider calls = %d, want 1 (scheduled prompt must not answer ask_user)", got)
		}
		if !daemon.currentSession().HasPendingAsk() {
			t.Fatal("pending ask_user was answered despite transient live read error")
		}
		st, _ := store.Load()
		if js := st.Jobs["busy-ask-job"]; js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusClaimed {
			t.Fatalf("busy-ask-job state = %+v, want deferred StatusClaimed", js)
		}
	})

	t.Run("remote_post_resume_daemonless_fallback_refuses_to_send_input", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc := &remotePostResumeColdSource{id: "peer-clean-exit"}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-clean-exit:sess-pr",
			ExpectedInstanceID: "inst-pr",
			ClientMutationID:   "mut-clean-exit",
			Input:              "MUST-NOT-SEND-ON-DAEMONLESS-POST-RESUME",
		})
		if err == nil {
			t.Fatal("StartTurn(remote clean exit) = nil, want retryable error")
		}
		if errors.Is(err, schedule.ErrTargetMissing) || errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("StartTurn(remote clean exit) err = %v, want transient/retryable error (not ErrTargetMissing)", err)
		}
		if got := remoteSrc.startCount.Load(); got != 1 {
			t.Fatalf("StartTurn calls = %d, want 1", got)
		}
	})

	t.Run("genuinely_cold_local_idle_target_still_resumes_and_delivers", func(t *testing.T) {
		prov := &scheduleScriptedProvider{}
		f := newScheduleAdapterFixture(t, prov)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
		f.spawner.addExistingDaemon(daemon)
		targetRef := daemon.ref
		sessionID := daemon.entry.SessionID
		f.spawner.stopDaemon(sessionID)
		f.cfg.Past.RefreshOne(sessionID)

		tgt, err := f.adapter.ReadTarget(ctx, targetRef)
		if err != nil || !tgt.Exists || tgt.Busy {
			t.Fatalf("ReadTarget(cold local) = (%+v, %v), want Exists=true Busy=false", tgt, err)
		}
		res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: tgt.InstanceID,
			ClientMutationID:   "mut-cold-resume-ok",
			Input:              "cold resume ok",
		})
		if err != nil || res.TurnID == "" {
			t.Fatalf("StartTurn(cold local) = (%+v, %v), want resumed turn", res, err)
		}
	})
}

func TestScheduleAdapter_ReadTargetGatesUnconfirmedLocalDeadSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	const sessionID = "02wMz5Txv5aIxgf9yVdd9Z"
	const ref = "local:" + sessionID

	f := newScheduleAdapterFixture(t, nil)
	// Stage a live unconfirmed rendezvous claim so Roster.Refresh succeeds
	// (no refreshErr) while len(Unconfirmed) == 1 makes rosterEstablishesAbsence
	// false and readCore returns raw isDeadSessionError when Past has no entry.
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID:       1007,
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://127.0.0.1:1/rpc",
		SessionID: "unrelated-unconfirmed",
		ThreadID:  "unrelated-unconfirmed",
	})
	incompleteRoster := liveClaimRoster(runDir, &fakeProber{shouldFail: true})
	incompleteRoster.Refresh()
	if len(incompleteRoster.UnconfirmedEntries()) != 1 {
		t.Fatalf("UnconfirmedEntries = %d, want 1", len(incompleteRoster.UnconfirmedEntries()))
	}
	f.cfg.StateDir = ""
	f.cfg.Roster = incompleteRoster
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg

	// 1. Unconfirmed roster scan + no Past entry -> ReadTarget must defer (error),
	// never returning Exists:false.
	if tgt, err := f.adapter.ReadTarget(ctx, ref); err == nil {
		t.Fatalf("ReadTarget(unconfirmed roster, no Past) = (%+v, nil), want deferrable error", tgt)
	}

	// End-to-end: a sticky job must NOT recreate or abandon TargetSession on a roster blip.
	schedDir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	anchor := slot.Add(-time.Hour)
	f.adapter.now = func() time.Time { return slot.Add(time.Minute) }
	jobPath := filepath.Join(schedDir, "unconfirmed-sticky.toml")
	jobTOML := `
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "go"
created_at = "2026-12-07T07:00:00Z"
`
	if err := os.WriteFile(jobPath, []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(jobPath, anchor, anchor); err != nil {
		t.Fatal(err)
	}
	store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	if err := store.Save(schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"unconfirmed-sticky": {LastSlot: anchor, TargetSession: ref},
		},
	}); err != nil {
		t.Fatal(err)
	}
	loop := schedule.NewLoop(schedDir, store, f.adapter)
	if err := loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(sticky with unconfirmed roster): %v", err)
	}
	st, _ := store.Load()
	if js := st.Jobs["unconfirmed-sticky"]; js == nil || js.TargetSession != ref || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusClaimed || js.ActiveRun.TargetRecreated {
		t.Fatalf("unconfirmed-sticky after unconfirmed roster blip = %+v, want TargetSession=%q and deferred StatusClaimed without recreation", js, ref)
	}

	// 2. Roster-confirmed absence + no Past entry -> Exists: false, nil err.
	f.cfg.Roster = hubcore.NewRoster("", nil)
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg
	tgt, err := f.adapter.ReadTarget(ctx, ref)
	if err != nil || tgt.Exists {
		t.Fatalf("ReadTarget(confirmed absence) = (%+v, %v), want Exists=false, nil err", tgt, err)
	}
}

type deepHistorySource struct {
	appsource.Source
	id                 string
	outlineUnsupported bool
	activeTurnID       string
	deepTurnID         string
	deepTurnStatus     string
	totalFullPages     int
	sawOutlineView     atomic.Bool
	sawOutlineLimit    atomic.Int32
	listCalls          atomic.Int32
	interruptCalls     atomic.Int32
}

func (s *deepHistorySource) ID() string { return s.id }

func (s *deepHistorySource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if params.ItemsView == appwire.ItemsViewOutline {
		s.sawOutlineView.Store(true)
		s.sawOutlineLimit.Store(int32(params.ItemLimit))
		if s.outlineUnsupported {
			return appwire.ThreadReadResponse{}, appwire.OutlineUnsupported()
		}
		turns := []appwire.Turn{{ID: "turn-newest", Status: appwire.TurnStatusCompleted}}
		if s.deepTurnID != "" {
			turns = append(turns, appwire.Turn{ID: s.deepTurnID, Status: s.deepTurnStatus})
		}
		return appwire.ThreadReadResponse{
			BootGeneration: "live-deep",
			Thread: appwire.Thread{
				ID:        "sess-deep",
				SessionID: "sess-deep",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-deep", ActiveTurnID: s.activeTurnID},
				Turns:     turns,
			},
		}, nil
	}
	// Legacy full view: only newest 40-item page is returned, older pages behind cursor.
	older := ""
	if s.totalFullPages > 0 {
		older = "page-1"
	}
	return appwire.ThreadReadResponse{
		BootGeneration: "live-deep",
		OlderCursor:    older,
		Thread: appwire.Thread{
			ID:        "sess-deep",
			SessionID: "sess-deep",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-deep", ActiveTurnID: s.activeTurnID},
			Turns:     []appwire.Turn{{ID: "turn-newest", Status: appwire.TurnStatusCompleted}},
		},
	}, nil
}

func (s *deepHistorySource) ListTurns(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	n := int(s.listCalls.Add(1))
	next := ""
	if n < s.totalFullPages {
		next = fmt.Sprintf("page-%d", n+1)
	}
	turns := []appwire.Turn{{ID: fmt.Sprintf("turn-filler-%d", n), Status: appwire.TurnStatusCompleted}}
	if n == s.totalFullPages && s.deepTurnID != "" {
		turns = append(turns, appwire.Turn{ID: s.deepTurnID, Status: s.deepTurnStatus})
	}
	return appwire.ThreadTurnsListResponse{Data: turns, NextCursor: next}, nil
}

func (s *deepHistorySource) InterruptTurn(_ context.Context, _ appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	s.interruptCalls.Add(1)
	return appwire.TurnInterruptResponse{}, nil
}

func TestScheduleAdapter_PollTurnDeepHistoryAndPaginationCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("buried_turn_beyond_20_full_pages_settles_via_outline_view", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		src := &deepHistorySource{
			id:             "peer-deep-out",
			deepTurnID:     "turn-deep-completed",
			deepTurnStatus: appwire.TurnStatusCompleted,
			totalFullPages: 25, // beyond old 20-page full-view cap
		}
		f.sources.Add(src)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		rs, err := f.adapter.PollTurn(ctx, "peer-deep-out:sess-deep", "sess-deep", "turn-deep-completed")
		if err != nil {
			t.Fatalf("PollTurn(deep turn): %v", err)
		}
		if rs.Status != schedule.StatusSucceeded {
			t.Fatalf("PollTurn(deep turn) = %+v, want StatusSucceeded", rs)
		}
		if !src.sawOutlineView.Load() || src.sawOutlineLimit.Load() != appwire.OutlineTranscriptItemPageLimit {
			t.Fatalf("outline request = (view=%v, limit=%d), want (true, %d)", src.sawOutlineView.Load(), src.sawOutlineLimit.Load(), appwire.OutlineTranscriptItemPageLimit)
		}
	})

	t.Run("non_active_turn_past_pagination_cap_settles_instead_of_wedging_running", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		src := &deepHistorySource{
			id:                 "peer-deep-cap",
			outlineUnsupported: true,
			deepTurnID:         "turn-way-too-old",
			deepTurnStatus:     appwire.TurnStatusCompleted,
			totalFullPages:     30, // beyond maxSavedTurnPollPages even on fallback
		}
		f.sources.Add(src)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		rs, err := f.adapter.PollTurn(ctx, "peer-deep-cap:sess-deep", "sess-deep", "turn-way-too-old")
		if err != nil {
			t.Fatalf("PollTurn(past cap): %v", err)
		}
		if rs.Status == schedule.StatusRunning {
			t.Fatalf("PollTurn(non-active turn past cap) = %+v, must settle instead of returning StatusRunning", rs)
		}
		if rs.Status != schedule.StatusInterrupted {
			t.Fatalf("PollTurn(non-active turn past cap) = %+v, want StatusInterrupted", rs)
		}
	})

	t.Run("genuinely_active_turn_still_reports_running_and_max_run_interrupts", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		src := &deepHistorySource{
			id:             "peer-deep-live",
			activeTurnID:   "turn-still-active",
			totalFullPages: 25,
		}
		f.sources.Add(src)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		rs, err := f.adapter.PollTurn(ctx, "peer-deep-live:sess-deep", "sess-deep", "turn-still-active")
		if err != nil || rs.Status != schedule.StatusRunning || rs.DaemonDead {
			t.Fatalf("PollTurn(active turn) = (%+v, %v), want StatusRunning, DaemonDead=false", rs, err)
		}
		if got := src.listCalls.Load(); got != 0 {
			t.Fatalf("ListTurns calls for active turn = %d, want 0", got)
		}

		// Past max_run, Loop interrupts the genuinely active turn.
		schedDir := filepath.Join(f.root, "schedules")
		if err := os.MkdirAll(schedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		f.adapter.now = func() time.Time { return slot.Add(2 * time.Hour) }
		jobTOML := `
cron = "0 8 * * *"
timezone = "UTC"
session = "peer-deep-live:sess-deep"
prompt = "go"
max_run = "1h"
created_at = "2026-12-07T07:00:00Z"
`
		if err := os.WriteFile(filepath.Join(schedDir, "deep-live-job.toml"), []byte(jobTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		store := schedule.NewStore(filepath.Join(schedDir, "state.json"))
		if err := store.Save(schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"deep-live-job": {
					LastSlot: slot,
					ActiveRun: &schedule.Run{
						RunID:      "run_deep_live",
						Slot:       slot,
						Status:     schedule.StatusRunning,
						Ref:        "peer-deep-live:sess-deep",
						SessionID:  "sess-deep",
						InstanceID: "inst-deep",
						TurnID:     "turn-still-active",
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		loop := schedule.NewLoop(schedDir, store, f.adapter)
		if err := loop.Tick(ctx); err != nil {
			t.Fatalf("Tick(max_run active): %v", err)
		}
		if got := src.interruptCalls.Load(); got != 1 {
			t.Fatalf("InterruptTurn calls past max_run = %d, want 1", got)
		}
	})
}

func TestScheduleAdapter_ReadTargetRejectsUnconfirmedColdFallbackAfterRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	sessionID := daemon.entry.SessionID
	targetRef := daemon.ref
	// Stop daemon and index in Past so readCore(LiveOnly=false) serves a saved cold projection.
	f.spawner.stopDaemon(sessionID)
	f.cfg.Past.RefreshOne(sessionID)

	// Stale roster starts empty (appears absent during LiveOnly:true probe).
	// During the LiveOnly:false re-read's roster refresh, a malformed claim
	// appears (OwnershipError != nil, so absence is now unconfirmed while
	// readCore still serves the saved cold projection via isDaemonDiscoveryError).
	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, nil).SetProcessAlive(func(int) bool { return true })
	roster.Refresh()
	f.cfg.StateDir = ""
	f.cfg.Roster = roster
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg

	prevRefresh := hubRosterRefresh
	var refreshCalls atomic.Int32
	hubRosterRefresh = func(rctx context.Context, r *hubcore.Roster) error {
		if refreshCalls.Add(1) == 1 {
			// First refresh happens inside the LiveOnly:false re-read: inject a
			// malformed claim so Roster records OwnershipError != nil.
			_ = os.WriteFile(filepath.Join(runDir, "99999.json"), []byte("{"), 0o600)
			_ = r.RefreshAndWait(rctx)
			return nil
		}
		return prevRefresh(rctx, r)
	}
	t.Cleanup(func() { hubRosterRefresh = prevRefresh })

	if tgt, err := f.adapter.ReadTarget(ctx, targetRef); err == nil {
		t.Fatalf("ReadTarget(cold fallback with unconfirmed absence after refresh) = (%+v, nil), want deferrable error (refreshCalls=%d, ownershipErr=%v, unconfirmed=%d)", tgt, refreshCalls.Load(), roster.OwnershipError(), len(roster.UnconfirmedEntries()))
	}
	if roster.OwnershipError() == nil {
		t.Fatal("test setup did not trigger Roster OwnershipError during LiveOnly:false refresh")
	}

	// When roster confirms absence (clean runDir), ReadTarget still serves the true cold projection.
	hubRosterRefresh = prevRefresh
	_ = os.Remove(filepath.Join(runDir, "99999.json"))
	roster.Refresh()
	tgt, err := f.adapter.ReadTarget(ctx, targetRef)
	if err != nil || !tgt.Exists || tgt.Busy {
		t.Fatalf("ReadTarget(confirmed daemonless cold session) = (%+v, %v), want Exists=true Busy=false", tgt, err)
	}
}

func TestScheduleAdapter_StartTurnReverifiesLocalLiveBusyBeforeSendingInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	t.Run("local_live_ask_resting_refused_by_StartTurn_even_with_valid_instance_id", func(t *testing.T) {
		prov := &scheduleScriptedProvider{
			handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
				if callIndex == 0 {
					args, _ := json.Marshal(map[string]any{
						"questions": []any{
							map[string]any{
								"question": "Approve?",
								"options": []any{
									map[string]any{"label": "Yes", "description": "Approve"},
									map[string]any{"label": "No", "description": "Deny"},
								},
							},
						},
					})
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID:        "call_local_live_ask",
									Name:      "ask_user",
									Arguments: args,
								},
							}},
						},
					}, nil
				}
				return activityRelayTool("communicate", map[string]any{"message": "must-not-run", "next": "send_and_end_turn"}), nil
			},
		}

		f := newScheduleAdapterFixture(t, prov)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
		f.spawner.addExistingDaemon(daemon)
		targetRef := daemon.ref

		t0, err := f.adapter.ReadTarget(ctx, targetRef)
		if err != nil || !t0.Exists || t0.Busy {
			t.Fatalf("initial ReadTarget = (%+v, %v), want idle", t0, err)
		}
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: t0.InstanceID,
			ClientMutationID:   "mut-local-live-setup",
			Input:              "ask user",
		}); err != nil {
			t.Fatalf("setup StartTurn: %v", err)
		}
		testwait.Until(t, "local session rests on ask_user", func() bool {
			if !daemon.currentSession().HasPendingAsk() {
				return false
			}
			daemon.mu.Lock()
			inFlight := daemon.turnDone != nil
			daemon.mu.Unlock()
			if inFlight {
				return false
			}
			tgt, readErr := f.adapter.ReadTarget(ctx, targetRef)
			return readErr == nil && tgt.Busy && tgt.ActiveTurnID == ""
		})

		// Simulate a stale/idle-looking loop ReadTarget calling StartTurn directly
		// with the valid live InstanceID: StartTurn must re-verify live state and
		// refuse with ErrTargetBusy without delivering input into the ask.
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: t0.InstanceID,
			ClientMutationID:   "mut-local-live-blocked",
			Input:              "MUST-NOT-ANSWER-ASK",
		}); !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("StartTurn(local live ask-resting) = %v, want ErrTargetBusy", err)
		}
		if got := prov.callCount(); got != 1 {
			t.Fatalf("provider calls = %d, want 1 (ask must remain unanswered)", got)
		}
		if !daemon.currentSession().HasPendingAsk() {
			t.Fatal("pending ask_user was answered by StartTurn")
		}

		// Also when StartTurn's live read transiently errors, StartTurn defers
		// without delivering input.
		faultSrc := &faultReadSource{LocalDaemonSource: f.source}
		faultSrc.setReadErr(appwire.SessionUnavailable("local daemon unavailable: connection reset"))
		f.sources.Add(faultSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: t0.InstanceID,
			ClientMutationID:   "mut-local-live-defer",
			Input:              "MUST-NOT-ANSWER-ON-READ-ERR",
		}); err == nil {
			t.Fatal("StartTurn(local transient read error) = nil, want deferrable error")
		}
		if got := prov.callCount(); got != 1 || !daemon.currentSession().HasPendingAsk() {
			t.Fatalf("after transient read err: calls=%d hasAsk=%v, want 1/true", prov.callCount(), daemon.currentSession().HasPendingAsk())
		}
	})

	t.Run("genuinely_idle_local_session_still_starts", func(t *testing.T) {
		prov := &scheduleScriptedProvider{}
		f := newScheduleAdapterFixture(t, prov)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
		f.spawner.addExistingDaemon(daemon)

		tgt, err := f.adapter.ReadTarget(ctx, daemon.ref)
		if err != nil || !tgt.Exists || tgt.Busy {
			t.Fatalf("ReadTarget(idle) = (%+v, %v), want idle", tgt, err)
		}
		res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                daemon.ref,
			ExpectedInstanceID: tgt.InstanceID,
			ClientMutationID:   "mut-local-live-ok",
			Input:              "hello idle local",
		})
		if err != nil || res.TurnID == "" {
			t.Fatalf("StartTurn(idle local) = (%+v, %v), want running turn", res, err)
		}
	})
}

func TestScheduleAdapter_RemotePollTurnDefersOnUnconfirmedServingFacts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var reply appwire.ThreadHistoryReadResponse
	var olderPeer bool

	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-serving-facts", Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if olderPeer {
			return appwire.ThreadHistoryReadResponse{}, appwire.MethodNotFound(appwire.MethodThreadHistoryRead)
		}
		return reply, nil
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		return reply.ThreadReadResponse, nil
	})
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	f := newScheduleAdapterFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer-w1", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	f.sources.Add(remoteSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources

	const ref = "peer-w1:sess-w1"

	// 1. Remote hub fell back to saved history after a transient live-read error
	// (FallbackReason: "live-read-failed") and the turn is not terminal yet -> MUST defer.
	mu.Lock()
	reply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-w1",
			SessionID: "sess-w1",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-w1", InstanceID: "inst-w1"},
			Turns:     []appwire.Turn{{ID: "turn-w1", Status: appwire.TurnStatusInProgress}},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom:     "saved-index",
			FallbackReason: "live-read-failed",
			AsOf:           "2026-12-08T17:00:00Z",
		},
	})
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-w1", "turn-w1"); err == nil || rs.DaemonDead || rs.Status == schedule.StatusInterrupted {
		t.Fatalf("PollTurn(remote live-read-failed non-terminal) = (%+v, %v), want retryable error (defer)", rs, err)
	}

	// 2. Same FallbackReason: "live-read-failed", but saved history carries a terminal
	// outcome -> MUST settle with that terminal outcome.
	mu.Lock()
	reply.Thread.Turns = []appwire.Turn{{ID: "turn-w1", Status: appwire.TurnStatusCompleted}}
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-w1", "turn-w1"); err != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn(remote live-read-failed terminal saved) = (%+v, %v), want StatusSucceeded", rs, err)
	}

	// 3. Sessionless ThreadStatusRestartRequired (BootGeneration "", no turns) -> MUST defer,
	// never fall through to bottom StatusInterrupted.
	mu.Lock()
	reply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: "",
		Thread: appwire.Thread{
			ID:        "sess-w1",
			SessionID: "sess-w1",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusRestartRequired},
			Evener:    appwire.EvenerThread{Ref: "local:sess-w1"},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom: "live-daemon",
			AsOf:       "2026-12-08T17:00:00Z",
		},
	})
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-w1", "turn-w1"); err == nil || rs.DaemonDead || rs.Status == schedule.StatusInterrupted {
		t.Fatalf("PollTurn(remote restart-required) = (%+v, %v), want retryable error (defer)", rs, err)
	}

	// 4. Roster-confirmed archived remote session (FallbackReason == "") -> settles DaemonDead:true.
	mu.Lock()
	reply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-w1",
			SessionID: "sess-w1",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-w1"},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom: "saved-index",
			AsOf:       "2026-12-08T17:00:00Z",
		},
	})
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-w1", "turn-w1"); err != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(remote confirmed archived) = (%+v, %v), want DaemonDead=true, nil err", rs, err)
	}

	// 5. Older remote peer without MethodThreadHistoryRead (ServingFactsUnavailableReason: "older-source")
	// with daemonless projection and no terminal turn -> MUST defer.
	mu.Lock()
	olderPeer = true
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-w1", "turn-w1"); err == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(older remote peer daemonless non-terminal) = (%+v, %v), want retryable error (defer)", rs, err)
	}
}

type remoteResumeRequiredSource struct {
	appsource.Source
	id             string
	resumeRequired bool
	resumeCount    atomic.Int32
	startCount     atomic.Int32
}

func (s *remoteResumeRequiredSource) ID() string { return s.id }

func (s *remoteResumeRequiredSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	ch := make(chan appwire.Notification)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (s *remoteResumeRequiredSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.resumeCount.Load() > 0 {
		return appwire.ThreadReadResponse{
			BootGeneration: "live-resumed",
			Thread: appwire.Thread{
				ID:        "sess-fs",
				SessionID: "sess-fs",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-live-resumed"},
			},
		}, nil
	}
	return appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-fs",
			SessionID: "sess-fs",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener: appwire.EvenerThread{
				Ref:            params.Ref,
				InstanceID:     "sess-fs",
				ResumeRequired: s.resumeRequired,
			},
		},
	}, nil
}

func (s *remoteResumeRequiredSource) ResumeThread(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	s.resumeCount.Add(1)
	return appwire.ThreadResumeResponse{
		Thread: appwire.Thread{
			ID:        "sess-fs",
			SessionID: "sess-fs",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:    appwire.EvenerThread{Ref: params.Ref, InstanceID: "inst-live-resumed"},
		},
	}, nil
}

func (s *remoteResumeRequiredSource) StartTurn(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	s.startCount.Add(1)
	if !params.RequireIdle {
		return appwire.TurnStartResponse{}, errors.New("StartTurn must carry RequireIdle=true")
	}
	if s.resumeRequired {
		return appwire.TurnStartResponse{}, appwire.Unavailable("session recovery requires a fresh explicit thread/resume request")
	}
	return appwire.TurnStartResponse{
		Turn:    appwire.Turn{ID: "turn-after-resume", Status: appwire.TurnStatusInProgress},
		Receipt: appwire.MutationReceipt{ThreadID: "sess-fs", InstanceID: "inst-live-resumed", TurnID: "turn-after-resume", ClientMutationID: params.ClientMutationID},
	}, nil
}

func TestScheduleAdapter_StartTurnRefusesResumeRequiredFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("remote_force_stopped_surfaces_ResumeRequired_on_ReadTarget_and_refuses_StartTurn", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc := &remoteResumeRequiredSource{id: "peer-fs-fence", resumeRequired: true}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		target, readErr := f.adapter.ReadTarget(ctx, "peer-fs-fence:sess-fs")
		if readErr != nil || !target.Exists || !target.ResumeRequired {
			t.Fatalf("ReadTarget(remote ResumeRequired) = (%+v, %v), want Exists=true ResumeRequired=true", target, readErr)
		}
		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-fs-fence:sess-fs",
			ExpectedInstanceID: "sess-fs",
			ClientMutationID:   "mut-remote-fs-fence",
			Input:              "MUST-NOT-CLEAR-FORCE-STOP",
		})
		if !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("StartTurn(remote ResumeRequired) = %v, want ErrLaunchRejected", err)
		}
		if got := remoteSrc.resumeCount.Load(); got != 0 {
			t.Fatalf("ResumeThread calls on force-stopped remote = %d, want 0", got)
		}
	})

	t.Run("ordinary_cold_remote_without_fence_still_starts_with_RequireIdle", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc := &remoteResumeRequiredSource{id: "peer-fs-ok", resumeRequired: false}
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-fs-ok:sess-fs",
			ExpectedInstanceID: "sess-fs",
			ClientMutationID:   "mut-remote-fs-ok",
			Input:              "ordinary cold prompt",
		})
		if err != nil || res.TurnID != "turn-after-resume" {
			t.Fatalf("StartTurn(ordinary cold remote) = (%+v, %v), want turn-after-resume", res, err)
		}
		if got := remoteSrc.startCount.Load(); got != 1 {
			t.Fatalf("StartTurn calls = %d, want 1", got)
		}
	})

	t.Run("local_force_stopped_refused_with_ErrLaunchRejected_before_resume", func(t *testing.T) {
		prov := &scheduleScriptedProvider{}
		f := newScheduleAdapterFixture(t, prov)
		locks := hubcore.NewResumeLocks()
		f.cfg.ResumeLocks = locks
		f.operations.cfg = f.cfg
		f.adapter.cfg = f.cfg

		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
		f.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID
		targetRef := daemon.ref
		f.spawner.stopDaemon(sessID)
		f.cfg.Past.RefreshOne(sessID)

		// Mark the session force-stopped (ResumeRequired = true).
		finish := locks.BeginForceStop([]string{sessID})
		if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
			t.Fatal(err)
		}
		if err := locks.ConfirmForceStop(sessID); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)

		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-local-force-stop",
			Input:              "MUST-NOT-CLEAR-LOCAL-FORCE-STOP",
		})
		if !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("StartTurn(local ResumeRequired) = %v, want ErrLaunchRejected", err)
		}
		// Verify the force-stop fence is still intact (never cleared by StartTurn).
		if !locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("local ResumeRequired fence was cleared by StartTurn")
		}
	})
}

func TestScheduleAdapter_ClassifyCreateTargetDeletedAndPartialCreatedRef(t *testing.T) {
	// 1. TargetDeleted on create maps to ErrTargetMissing (not raw uncertain).
	delErr := appwire.WireError{
		Code:    appwire.CodeUnavailable,
		Message: "target is being deleted",
		Data: appwire.ErrorData{
			MutationOutcome:  appwire.MutationOutcomeTargetDeleted,
			RetryDisposition: appwire.RetryDispositionNone,
		},
	}
	if got := classifyScheduleCreateError(delErr); !errors.Is(got, schedule.ErrTargetMissing) {
		t.Fatalf("classifyScheduleCreateError(TargetDeleted) = %v, want ErrTargetMissing", got)
	}

	// 2. Post-spawn partial error carrying CreatedRef with CodeConflict or
	// MutationOutcomeNotAccepted maps to ErrMutationUnknown so createAndStart
	// adopts the spawned session via LookupCreated instead of advancing Attempt
	// or failing without adoption.
	partialConflict := keyedThreadStartPartialError(
		appwire.Conflict("initial turn conflict"),
		"mut-partial-1", "local:sess-spawned-1", "inst-spawned-1",
	)
	if got := classifyScheduleCreateError(partialConflict); !errors.Is(got, schedule.ErrMutationUnknown) {
		t.Fatalf("classifyScheduleCreateError(partial Conflict with CreatedRef) = %v, want ErrMutationUnknown", got)
	}
	partialNotAccepted := keyedThreadStartPartialError(
		appwire.InvalidParams("bad initial turn").NotAccepted("mut-partial-2"),
		"mut-partial-2", "local:sess-spawned-2", "inst-spawned-2",
	)
	if got := classifyScheduleCreateError(partialNotAccepted); !errors.Is(got, schedule.ErrMutationUnknown) {
		t.Fatalf("classifyScheduleCreateError(partial NotAccepted with CreatedRef) = %v, want ErrMutationUnknown", got)
	}

	// 3. Genuine payload-hash Conflict WITHOUT CreatedRef still maps to ErrMutationRejected.
	plainConflict := appwire.Conflict("clientMutationId reused with different payload")
	if got := classifyScheduleCreateError(plainConflict); !errors.Is(got, schedule.ErrMutationRejected) {
		t.Fatalf("classifyScheduleCreateError(plain Conflict) = %v, want ErrMutationRejected", got)
	}

	// 4. Spawned-state partial error with MutationOutcomeUnknown (cleared RetryDisposition)
	// stays raw/unclassified so same-ID replay finishes Turn 1.
	spawnedUnknown := keyedThreadStartPartialError(
		appwire.WireError{
			Code:    appwire.CodeUnavailable,
			Message: "initial turn outcome unknown",
			Data: appwire.ErrorData{
				MutationOutcome:  appwire.MutationOutcomeUnknown,
				RetryDisposition: appwire.RetryDispositionBlocked,
			},
		},
		"mut-partial-unk", "local:sess-spawned-3", "inst-spawned-3",
	)
	if got := classifyScheduleCreateError(spawnedUnknown); errors.Is(got, schedule.ErrMutationUnknown) || errors.Is(got, schedule.ErrLaunchRejected) || errors.Is(got, schedule.ErrMutationRejected) {
		t.Fatalf("classifyScheduleCreateError(spawned MutationOutcomeUnknown replayable) = %v, want raw unwrapped", got)
	}
}

func TestScheduleAdapter_RemoteStartTurnHonorsForceStopFenceAndNoFoldedResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	t.Run("remote_force_stop_in_RTT_window_is_not_cleared_by_resume_or_turn_start", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{}
		remote := newScheduleAdapterFixture(t, remoteProv)
		locks := hubcore.NewResumeLocks()
		remote.cfg.ResumeLocks = locks
		remote.cfg.Roster = hubcore.NewRoster("", nil)
		remote.operations.cfg = remote.cfg
		remote.adapter.cfg = remote.cfg

		daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, true, remoteProv)
		remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID
		remote.spawner.stopDaemon(sessID)
		remote.cfg.Past.RefreshOne(sessID)

		// Force-stop the remote session (sets ResumeRequired = true).
		finish := locks.BeginForceStop([]string{sessID})
		if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
			t.Fatal(err)
		}
		if err := locks.ConfirmForceStop(sessID); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)

		remoteSrv := newHubAppServer(remote.cfg, remote.sources)
		remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
		t.Cleanup(func() {
			remoteHTTP.CloseClientConnections()
			remoteHTTP.Close()
		})
		remoteClient := dialHubRPC(t, remoteHTTP)
		t.Cleanup(func() { _ = remoteClient.Close() })
		mustInitializeHubClient(t, remoteClient)

		controller := newScheduleAdapterFixture(t, nil)
		remoteSrc := appsource.NewRemoteHubSource("peer-fs", nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		remoteSrc.SetHostOnline(func() bool { return true })
		controller.sources.Add(remoteSrc)
		controller.operations.sources = controller.sources
		controller.adapter.sources = controller.sources

		remoteRef := "peer-fs:" + sessID

		// 1a. Remote automatic resume must NOT clear the remote hub's Force-Stop fence.
		if _, err := remoteSrc.ResumeThread(ctx, appwire.ThreadResumeParams{Ref: remoteRef, Automatic: true}); !errors.Is(classifyScheduleStartTurnError(controller.cfg, remoteRef, err), schedule.ErrLaunchRejected) {
			t.Fatalf("remote automatic ResumeThread(force-stopped) = %v, want ErrLaunchRejected", err)
		}
		if !locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared by automatic ResumeThread")
		}

		// 1b. Simulate Force-Stop landing in the RTT window right before StartTurn:
		// the forwarded RequireIdle turn/start must refuse with ErrLaunchRejected without clearing the fence.
		if _, err := controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                remoteRef,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-fs",
			Input:              "MUST-NOT-CLEAR-FORCE-STOP",
		}); !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("remote StartTurn(force-stopped) = %v, want ErrLaunchRejected", err)
		}
		if !locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared by schedule StartTurn")
		}
		if got := remoteProv.callCount(); got != 0 {
			t.Fatalf("remote provider calls = %d, want 0", got)
		}

		// 1c. Interactive explicit user resume (no Automatic flag) still clears the fence and succeeds.
		if _, err := remoteSrc.ResumeThread(ctx, appwire.ThreadResumeParams{Ref: remoteRef}); err != nil {
			t.Fatalf("interactive user ResumeThread: %v", err)
		}
		if locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("interactive user ResumeThread did not clear ResumeRequired fence")
		}
	})

	t.Run("remote_cold_ask_in_RTT_window_never_folds_resume_with_input", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{
			handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
				if callIndex == 0 {
					args, _ := json.Marshal(map[string]any{
						"questions": []any{
							map[string]any{
								"question": "Ship to prod?",
								"options": []any{
									map[string]any{"label": "Yes", "description": "Ship"},
									map[string]any{"label": "No", "description": "Hold"},
								},
							},
						},
					})
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID:        "call_remote_cold_ask",
									Name:      "ask_user",
									Arguments: args,
								},
							}},
						},
					}, nil
				}
				return activityRelayTool("communicate", map[string]any{"message": "must-not-answer", "next": "send_and_end_turn"}), nil
			},
		}
		remote := newScheduleAdapterFixture(t, remoteProv)
		remote.cfg.ResumeLocks = hubcore.NewResumeLocks()
		remote.cfg.Roster = hubcore.NewRoster("", nil)
		remote.operations.cfg = remote.cfg
		remote.adapter.cfg = remote.cfg

		daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, false, remoteProv)
		remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID

		// Put session into resting ask_user state, then stop daemon so it is cold.
		t0, err := remote.adapter.ReadTarget(ctx, daemon.ref)
		if err != nil || !t0.Exists {
			t.Fatalf("remote initial ReadTarget = (%+v, %v)", t0, err)
		}
		if _, err := remote.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                daemon.ref,
			ExpectedInstanceID: t0.InstanceID,
			ClientMutationID:   "mut-remote-cold-ask-setup",
			Input:              "ask user",
		}); err != nil {
			t.Fatalf("remote setup StartTurn: %v", err)
		}
		testwait.Until(t, "remote session rests on ask_user", func() bool {
			if !daemon.currentSession().HasPendingAsk() {
				return false
			}
			daemon.mu.Lock()
			inFlight := daemon.turnDone != nil
			daemon.mu.Unlock()
			return !inFlight
		})
		remote.spawner.stopDaemon(sessID)
		remote.cfg.Past.RefreshOne(sessID)

		remoteSrv := newHubAppServer(remote.cfg, remote.sources)
		remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
		t.Cleanup(func() {
			remoteHTTP.CloseClientConnections()
			remoteHTTP.Close()
		})
		remoteClient := dialHubRPC(t, remoteHTTP)
		t.Cleanup(func() { _ = remoteClient.Close() })
		mustInitializeHubClient(t, remoteClient)

		controller := newScheduleAdapterFixture(t, nil)
		remoteSrc := appsource.NewRemoteHubSource("peer-ask", nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		remoteSrc.SetHostOnline(func() bool { return true })
		controller.sources.Add(remoteSrc)
		controller.operations.sources = controller.sources
		controller.adapter.sources = controller.sources

		remoteRef := "peer-ask:" + sessID

		// Simulate the daemon going cold in the RTT window right before StartTurn:
		// remote hub must auto-resume without delivering Input into ask_user and reject with ErrTargetBusy.
		if _, err := controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                remoteRef,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-cold-ask",
			Input:              "MUST-NOT-ANSWER-REMOTE-ASK",
		}); !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("remote StartTurn(cold ask in RTT window) = %v, want ErrTargetBusy", err)
		}
		if got := remoteProv.callCount(); got != 1 {
			t.Fatalf("remote provider calls = %d, want 1 (folded resume must not answer ask_user)", got)
		}
	})
}

type rttTransitionRemoteSource struct {
	appsource.Source
	firstReadDone    atomic.Bool
	onFirstRead      func()
	syntheticLiveRef string
	syntheticSessID  string
}

func (s *rttTransitionRemoteSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.syntheticSessID != "" && s.firstReadDone.CompareAndSwap(false, true) {
		return appwire.ThreadReadResponse{
			BootGeneration: "live-pre-rtt",
			Thread: appwire.Thread{
				ID:        s.syntheticSessID,
				SessionID: s.syntheticSessID,
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{
					Ref:        s.syntheticLiveRef,
					InstanceID: s.syntheticSessID,
				},
			},
		}, nil
	}
	resp, err := s.Source.ReadThread(ctx, params)
	if err == nil && s.onFirstRead != nil && s.firstReadDone.CompareAndSwap(false, true) {
		s.onFirstRead()
	}
	return resp, err
}

func TestScheduleAdapter_RemoteStartTurnRTTWindowColdRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	wireRemoteHub := func(t *testing.T, remote *scheduleAdapterFixture, peerID string) (*scheduleAdapterFixture, *appsource.RemoteHubSource) {
		t.Helper()
		remoteSrv := newHubAppServer(remote.cfg, remote.sources)
		remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
		t.Cleanup(func() {
			remoteHTTP.CloseClientConnections()
			remoteHTTP.Close()
		})
		remoteClient := dialHubRPC(t, remoteHTTP)
		t.Cleanup(func() { _ = remoteClient.Close() })
		mustInitializeHubClient(t, remoteClient)

		controller := newScheduleAdapterFixture(t, nil)
		remoteSrc := appsource.NewRemoteHubSource(peerID, nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		remoteSrc.SetHostOnline(func() bool { return true })
		return controller, remoteSrc
	}

	t.Run("idle_exit_in_RTT_window_resumes_and_starts", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{}
		remote := newScheduleAdapterFixture(t, remoteProv)
		remote.cfg.ResumeLocks = hubcore.NewResumeLocks()
		remote.cfg.Roster = hubcore.NewRoster("", nil)
		remote.operations.cfg = remote.cfg
		remote.adapter.cfg = remote.cfg

		daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, true, remoteProv)
		remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID

		controller, remoteSrc := wireRemoteHub(t, remote, "peer-rtt-idle")
		wrapped := &rttTransitionRemoteSource{
			Source: remoteSrc,
			onFirstRead: func() {
				remote.spawner.stopDaemon(sessID)
				remote.cfg.Past.RefreshOne(sessID)
			},
		}
		controller.sources.Add(wrapped)
		controller.operations.sources = controller.sources
		controller.adapter.sources = controller.sources

		res, err := controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-rtt-idle:" + sessID,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-rtt-idle",
			Input:              "resume after RTT idle exit",
		})
		if err != nil {
			t.Fatalf("StartTurn(remote RTT idle exit) = %v, want automatic cold-resume + start", err)
		}
		if res.TurnID == "" {
			t.Fatalf("StartTurn(remote RTT idle exit) TurnID = %q, want non-empty", res.TurnID)
		}
	})

	t.Run("force_stop_in_RTT_window_refuses_ErrLaunchRejected_and_keeps_fence", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{}
		remote := newScheduleAdapterFixture(t, remoteProv)
		locks := hubcore.NewResumeLocks()
		remote.cfg.ResumeLocks = locks
		remote.cfg.Roster = hubcore.NewRoster("", nil)
		remote.operations.cfg = remote.cfg
		remote.adapter.cfg = remote.cfg

		daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, true, remoteProv)
		remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID

		controller, remoteSrc := wireRemoteHub(t, remote, "peer-rtt-fs")
		wrapped := &rttTransitionRemoteSource{
			Source: remoteSrc,
			onFirstRead: func() {
				remote.spawner.stopDaemon(sessID)
				remote.cfg.Past.RefreshOne(sessID)
				finish := locks.BeginForceStop([]string{sessID})
				if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
					t.Errorf("PersistForceStop: %v", err)
				}
				if err := locks.ConfirmForceStop(sessID); err != nil {
					t.Errorf("ConfirmForceStop: %v", err)
				}
				finish.Finish(true)
			},
		}
		controller.sources.Add(wrapped)
		controller.operations.sources = controller.sources
		controller.adapter.sources = controller.sources

		_, err := controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-rtt-fs:" + sessID,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-rtt-fs",
			Input:              "MUST-NOT-CLEAR-FORCE-STOP",
		})
		if !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("StartTurn(remote RTT force-stop) = %v, want ErrLaunchRejected", err)
		}
		if !locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared during RTT-window recovery")
		}
	})

	t.Run("ask_user_cold_exit_in_RTT_window_returns_ErrTargetBusy_without_answering", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{
			handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
				if callIndex == 0 {
					args, _ := json.Marshal(map[string]any{
						"questions": []any{
							map[string]any{
								"question": "Deploy now?",
								"options": []any{
									map[string]any{"label": "Yes", "description": "Deploy"},
									map[string]any{"label": "No", "description": "Wait"},
								},
							},
						},
					})
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind:     llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{ID: "call_remote_rtt_ask", Name: "ask_user", Arguments: args},
							}},
						},
					}, nil
				}
				return activityRelayTool("communicate", map[string]any{"message": "must-not-answer", "next": "send_and_end_turn"}), nil
			},
		}
		remote := newScheduleAdapterFixture(t, remoteProv)
		remote.cfg.ResumeLocks = hubcore.NewResumeLocks()
		remote.cfg.Roster = hubcore.NewRoster("", nil)
		remote.operations.cfg = remote.cfg
		remote.adapter.cfg = remote.cfg

		daemon := newScheduleTestDaemon(t, remote.stateDir, remote.workDir, false, remoteProv)
		remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID
		if _, err := remote.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                daemon.ref,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-rtt-ask-setup",
			Input:              "ask user",
		}); err != nil {
			t.Fatalf("remote setup StartTurn: %v", err)
		}
		testwait.Until(t, "remote session rests on ask_user", func() bool {
			if !daemon.currentSession().HasPendingAsk() {
				return false
			}
			daemon.mu.Lock()
			inFlight := daemon.turnDone != nil
			daemon.mu.Unlock()
			return !inFlight
		})
		remote.spawner.stopDaemon(sessID)
		remote.cfg.Past.RefreshOne(sessID)

		controller, remoteSrc := wireRemoteHub(t, remote, "peer-rtt-ask")
		remoteRef := "peer-rtt-ask:" + sessID
		wrapped := &rttTransitionRemoteSource{
			Source:           remoteSrc,
			syntheticLiveRef: remoteRef,
			syntheticSessID:  sessID,
		}
		controller.sources.Add(wrapped)
		controller.operations.sources = controller.sources
		controller.adapter.sources = controller.sources

		_, err := controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                remoteRef,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-rtt-ask",
			Input:              "MUST-NOT-ANSWER-REMOTE-ASK",
		})
		if !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("StartTurn(remote RTT cold ask_user) = %v, want ErrTargetBusy", err)
		}
		if got := remoteProv.callCount(); got != 1 {
			t.Fatalf("remote provider calls = %d, want 1 (must not answer ask_user)", got)
		}
	})
}

func TestScheduleAdapter_RemotePostClearUnconfirmedFallbackNeverClaimsDaemonDead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var mu sync.Mutex
	var refReply appwire.ThreadHistoryReadResponse
	var altReply appwire.ThreadHistoryReadResponse
	var altErr error
	var altUsedHistoryRead atomic.Bool

	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-post-clear-unconfirmed", Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if p.Ref == "" && p.ThreadID == "sess-s2" {
			altUsedHistoryRead.Store(true)
			if altErr != nil {
				return appwire.ThreadHistoryReadResponse{}, altErr
			}
			return altReply, nil
		}
		return refReply, nil
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadRead, func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if p.Ref == "" && p.ThreadID == "sess-s2" {
			if altErr != nil {
				return appwire.ThreadReadResponse{}, altErr
			}
			return altReply.ThreadReadResponse, nil
		}
		return refReply.ThreadReadResponse, nil
	})
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	f := newScheduleAdapterFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer-w2p", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	f.sources.Add(remoteSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources

	const ref = "peer-w2p:sess-s1"

	// Primary read returns an unconfirmed live-read-failed fallback carrying the
	// pre-clear session S1 while the run belongs to replacement session S2.
	mu.Lock()
	refReply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-s1",
			SessionID: "sess-s1",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-s1"},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom:     "saved-index",
			FallbackReason: "live-read-failed",
			AsOf:           "2026-12-08T21:00:00Z",
		},
	})
	// Case 1: Alt read by bare ThreadID=sess-s2 succeeds against LIVE S2 running turn-s2.
	// PollTurn MUST return StatusRunning with DaemonDead=false (never DaemonDead=true).
	altReply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: "live-s2",
		Thread: appwire.Thread{
			ID:        "sess-s2",
			SessionID: "sess-s2",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
			Evener:    appwire.EvenerThread{Ref: "local:sess-s2", InstanceID: "inst-s2", ActiveTurnID: "turn-s2"},
			Turns:     []appwire.Turn{{ID: "turn-s2", Status: appwire.TurnStatusInProgress}},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom: "live-daemon",
			AsOf:       "2026-12-08T21:00:00Z",
		},
	})
	mu.Unlock()

	rs, err := f.adapter.PollTurn(ctx, ref, "sess-s2", "turn-s2")
	if err != nil || rs.Status != schedule.StatusRunning || rs.DaemonDead {
		t.Fatalf("PollTurn(post-clear fallback + live alt S2) = (%+v, %v), want StatusRunning DaemonDead=false", rs, err)
	}
	if !altUsedHistoryRead.Load() {
		t.Fatal("alt read did not request ServingFacts via MethodThreadHistoryRead")
	}

	// Case 2: Alt read also returns an unconfirmed saved fallback without terminal turn -> defer.
	mu.Lock()
	altReply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-s2",
			SessionID: "sess-s2",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-s2"},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom:     "saved-index",
			FallbackReason: "live-read-failed",
			AsOf:           "2026-12-08T21:00:00Z",
		},
	})
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-s2", "turn-s2"); err == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(unconfirmed primary + unconfirmed alt) = (%+v, %v), want retryable error (defer)", rs, err)
	}

	// Case 3: Alt read errors transiently while primary was unconfirmed -> defer.
	mu.Lock()
	altErr = appwire.Unavailable("temporary peer error")
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-s2", "turn-s2"); err == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(unconfirmed primary + transient alt err) = (%+v, %v), want error (defer)", rs, err)
	}

	// Case 4: Alt read carries terminal saved outcome -> settles StatusSucceeded.
	mu.Lock()
	altErr = nil
	altReply = appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-s2",
			SessionID: "sess-s2",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-s2"},
			Turns:     []appwire.Turn{{ID: "turn-s2", Status: appwire.TurnStatusCompleted}},
		},
		ServingFacts: &appwire.HistoryServingFacts{
			ServedFrom:     "saved-index",
			FallbackReason: "live-read-failed",
			AsOf:           "2026-12-08T21:00:00Z",
		},
	})
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-s2", "turn-s2"); err != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn(unconfirmed primary + terminal alt) = (%+v, %v), want StatusSucceeded", rs, err)
	}
}

// Older remote peers predating MethodThreadHistoryRead stamp
// ServingFactsUnavailableReason: "older-source" permanently on every response.
// A response with a live boot generation must be treated as confirmed live
// evidence (not wedged), while a cold non-terminal response must carry
// schedule.ErrLivenessUnconfirmed (distinct from current-peer FallbackReason
// and ThreadStatusRestartRequired).
func TestScheduleAdapter_RemoteOlderSourceLiveConfirmedAndColdBounded(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var reply appwire.ThreadReadResponse

	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-older-peer", Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
		return appwire.ThreadHistoryReadResponse{}, appwire.MethodNotFound(appwire.MethodThreadHistoryRead)
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		return reply, nil
	})
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	f := newScheduleAdapterFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer-stale-cold", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	f.sources.Add(remoteSrc)
	f.operations.sources = f.sources
	f.adapter.sources = f.sources
	const ref = "peer-stale-cold:sess-older"

	// 1. Live daemon answered (live boot generation, idle, turn absent past scan):
	// confirmed live — must settle StatusInterrupted, not defer forever.
	mu.Lock()
	reply = appwire.ThreadReadResponse{
		BootGeneration: "live-4",
		Thread: appwire.Thread{
			ID:        "sess-older",
			SessionID: "sess-older",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:    appwire.EvenerThread{Ref: "local:sess-older"},
		},
	}
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-older", "turn-past-cap"); err != nil || rs.Status != schedule.StatusInterrupted || rs.DaemonDead {
		t.Fatalf("PollTurn(older peer live idle absent turn) = (%+v, %v), want StatusInterrupted, DaemonDead=false, nil err", rs, err)
	}

	// 2. Cold daemonless response with non-terminal/absent turn on older peer:
	// returns ErrLivenessUnconfirmed so Loop defers within max_run and settles at max_run/Delete.
	mu.Lock()
	reply = appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-older",
			SessionID: "sess-older",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded},
			Evener:    appwire.EvenerThread{Ref: "local:sess-older"},
		},
	}
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-older", "turn-crashed"); !errors.Is(err, schedule.ErrLivenessUnconfirmed) || rs.DaemonDead {
		t.Fatalf("PollTurn(older peer cold non-terminal) = (%+v, %v), want ErrLivenessUnconfirmed, DaemonDead=false", rs, err)
	}

	// 3. ThreadStatusRestartRequired on an older peer MUST keep deferring as a
	// transient unconfirmed error (NOT ErrLivenessUnconfirmed).
	mu.Lock()
	reply = appwire.ThreadReadResponse{
		BootGeneration: appwire.DaemonlessBootGeneration,
		Thread: appwire.Thread{
			ID:        "sess-older",
			SessionID: "sess-older",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusRestartRequired},
			Evener:    appwire.EvenerThread{Ref: "local:sess-older"},
		},
	}
	mu.Unlock()
	if rs, err := f.adapter.PollTurn(ctx, ref, "sess-older", "turn-rr"); err == nil || errors.Is(err, schedule.ErrLivenessUnconfirmed) || rs.DaemonDead {
		t.Fatalf("PollTurn(older peer restartRequired) = (%+v, %v), want plain transient defer (not ErrLivenessUnconfirmed)", rs, err)
	}
}

func TestScheduleAdapter_LookupTurnLocalDeadSessionGatesOnRosterAndPostClearAltErrDefers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("local_LookupTurn_defers_when_roster_unconfirmed", func(t *testing.T) {
		const sessionID = "02wMz5Txv5aIxgf9yVdd9L"
		const ref = "local:" + sessionID

		f := newScheduleAdapterFixture(t, nil)
		runDir := t.TempDir()
		writeRendezvous(t, runDir, rendezvous.Entry{
			PID:       1009,
			Protocol:  appwire.ProtocolVersion,
			Endpoint:  "ws://127.0.0.1:1/rpc",
			SessionID: "unrelated-unconfirmed",
			ThreadID:  "unrelated-unconfirmed",
		})
		incompleteRoster := liveClaimRoster(runDir, &fakeProber{shouldFail: true})
		incompleteRoster.Refresh()
		f.cfg.StateDir = ""
		f.cfg.Roster = incompleteRoster
		f.adapter.cfg = f.cfg

		_, found, err := f.adapter.LookupTurn(ctx, ref, "mut-unconfirmed")
		if err == nil || found || errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("LookupTurn(unconfirmed roster) = (found=%v, err=%v), want deferred non-TargetMissing error", found, err)
		}
	})

	t.Run("remote_post_clear_transient_altErr_defers_instead_of_DaemonDead", func(t *testing.T) {
		remoteSrv := appserver.NewServer(appserver.ServerConfig{})
		appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
			if params.ThreadID == "sess-orig" {
				return appwire.ThreadHistoryReadResponse{}, appwire.Unavailable("transient saved-history read failure")
			}
			// Replacement session S2 is confirmed live, so liveResp is confirmed while S1 alt read fails transiently.
			return appwire.HistoryReadResponse(appwire.ThreadReadResponse{
				BootGeneration: "live-replacement",
				ServingFacts:   &appwire.HistoryServingFacts{ServedFrom: "live"},
				Thread: appwire.Thread{
					ID:        "sess-repl",
					SessionID: "sess-repl",
					Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
					Evener:    appwire.EvenerThread{Ref: "local:sess-orig", InstanceID: "sess-repl"},
				},
			}), nil
		})
		remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
		t.Cleanup(func() {
			remoteHTTP.CloseClientConnections()
			remoteHTTP.Close()
		})
		remoteClient := dialHubRPC(t, remoteHTTP)
		t.Cleanup(func() { _ = remoteClient.Close() })
		mustInitializeHubClient(t, remoteClient)

		f := newScheduleAdapterFixture(t, nil)
		remoteSrc := appsource.NewRemoteHubSource("peer-alt", nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		remoteSrc.SetHostOnline(func() bool { return true })
		f.sources.Add(remoteSrc)
		f.operations.sources = f.sources
		f.adapter.sources = f.sources

		rs, err := f.adapter.PollTurn(ctx, "peer-alt:sess-orig", "sess-orig", "turn-orig")
		if err == nil || rs.DaemonDead || errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("PollTurn(remote post-clear transient altErr) = (%+v, %v), want deferred error with DaemonDead=false", rs, err)
		}
	})
}
