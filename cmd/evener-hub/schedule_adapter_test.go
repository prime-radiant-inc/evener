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
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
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
	mu   sync.RWMutex
	sess *agent.Session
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

func (f *scheduleAdapterFixture) stopAndIndexDaemon(sessionID string) {
	f.spawner.stopDaemon(sessionID)
	f.cfg.Past.RefreshOne(sessionID)
}

func (f *scheduleAdapterFixture) waitTurnSucceeded(ctx context.Context, t *testing.T, ref, sessionID, turnID string) {
	t.Helper()
	testwait.Until(t, "turn "+turnID+" completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, ref, sessionID, turnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
}

func (f *scheduleAdapterFixture) waitIdle(ctx context.Context, t *testing.T, ref string) schedule.Target {
	t.Helper()
	var idle schedule.Target
	testwait.Until(t, "target "+ref+" becomes idle", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, ref)
		if readErr != nil || !tgt.Exists || tgt.Busy || tgt.ActiveTurnID != "" {
			return false
		}
		idle = tgt
		return true
	})
	return idle
}

func (f *scheduleAdapterFixture) startCompletedTurn(ctx context.Context, t *testing.T, daemon *scheduleTestDaemon, mutID, input string) schedule.TurnResult {
	t.Helper()
	origID := daemon.entry.SessionID
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: origID,
		ClientMutationID:   mutID,
		Input:              input,
	})
	if err != nil {
		t.Fatalf("StartTurn(%s): %v", mutID, err)
	}
	f.waitTurnSucceeded(ctx, t, daemon.ref, origID, res.TurnID)
	f.waitIdle(ctx, t, daemon.ref)
	return res
}

func (f *scheduleAdapterFixture) seedSpawnedCreation(ctx context.Context, t *testing.T, mutID, hash, initTurnMutID, ref, sessionID, instanceID string) {
	t.Helper()
	acq, err := f.cfg.CreationStore.Acquire(ctx, mutID, hash, true, initTurnMutID)
	if err != nil {
		t.Fatalf("CreationStore.Acquire(%s): %v", mutID, err)
	}
	if _, err := f.cfg.CreationStore.CommitSpawned(mutID, ref, sessionID, instanceID); err != nil {
		t.Fatalf("CreationStore.CommitSpawned(%s): %v", mutID, err)
	}
	f.cfg.CreationStore.ReleaseOwner(acq.Owner, appwire.ThreadStartResponse{}, nil)
}

func newBlockingTurnProvider(blockCallIdx int) (*scheduleScriptedProvider, <-chan struct{}, func()) {
	entered := make(chan struct{})
	releaseCh := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == blockCallIdx {
				enterOnce.Do(func() { close(entered) })
				select {
				case <-releaseCh:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	return prov, entered, func() { releaseOnce.Do(func() { close(releaseCh) }) }
}

type scriptedSource struct {
	appsource.Source
	id          string
	onRead      func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
	onListTurns func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error)
	onStart     func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error)
	onResume    func(context.Context, appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error)
	onInterrupt func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error)
}

func (s *scriptedSource) ID() string { return s.id }

func (s *scriptedSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	ch := make(chan appwire.Notification)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (s *scriptedSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.onRead != nil {
		return s.onRead(ctx, params)
	}
	return appwire.ThreadReadResponse{}, errors.New("unexpected ReadThread")
}

func (s *scriptedSource) ListTurns(ctx context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	if s.onListTurns != nil {
		return s.onListTurns(ctx, params)
	}
	return appwire.ThreadTurnsListResponse{}, nil
}

func (s *scriptedSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	if s.onStart != nil {
		return s.onStart(ctx, params)
	}
	return appwire.TurnStartResponse{}, errors.New("unexpected StartTurn")
}

func (s *scriptedSource) ResumeThread(ctx context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	if s.onResume != nil {
		return s.onResume(ctx, params)
	}
	return appwire.ThreadResumeResponse{}, errors.New("unexpected ResumeThread")
}

func (s *scriptedSource) InterruptTurn(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	if s.onInterrupt != nil {
		return s.onInterrupt(ctx, params)
	}
	return appwire.TurnInterruptResponse{}, errors.New("unexpected InterruptTurn")
}

func stubThreadReadResp(bootGen, id, ref, instID, statusType string, turns ...appwire.Turn) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{
		BootGeneration: bootGen,
		Thread: appwire.Thread{
			ID:        id,
			SessionID: id,
			Status:    appwire.ThreadStatus{Type: statusType},
			Evener:    appwire.EvenerThread{Ref: ref, InstanceID: instID},
			Turns:     turns,
		},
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
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: callID, Name: "ask_user", Arguments: args},
			}},
		},
	}
}

func TestScheduleAdapter_CreateSendsInputOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	turnSeen := make(chan struct{}, 16)
	prov := &scheduleScriptedProvider{handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
		select {
		case turnSeen <- struct{}{}:
		default:
		}
		return activityRelayTool("communicate", map[string]any{"message": "done", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleAdapterFixture(t, prov)
	if err := os.WriteFile(filepath.Join(f.launchRoot, "launch.toml"), []byte("sandbox = \"workspace-write\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mutID := schedule.ClientMutationID("job-explicit", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), 1)
	res, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-explicit", Model: "openai/gpt-5.2", Effort: "high", CWD: f.workDir,
		Input: "CREATE-TURN-1-TOKEN", Sandbox: schedule.SandboxReadOnly, NonInteractive: true,
		ClientMutationID: mutID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if res.Ref == "" || res.SessionID == "" || res.InstanceID == "" || res.TurnID == "" {
		t.Fatalf("CreateSession result missing identity fields: %+v", res)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("initial turn did not reach scripted provider")
	}
	f.waitTurnSucceeded(ctx, t, res.Ref, res.SessionID, res.TurnID)
	if got := prov.callCount(); got != 1 {
		t.Fatalf("scripted provider calls = %d, want 1 (input must be sent once inside create)", got)
	}
	if texts := prov.userTexts(); !slices.Contains(texts, "CREATE-TURN-1-TOKEN") {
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

	created, found, err := f.adapter.LookupCreated(ctx, mutID)
	if err != nil || !found {
		t.Fatalf("LookupCreated(%q) = (%+v, %v, %v), want found", mutID, created, found, err)
	}
	if created.Ref != res.Ref || created.SessionID != res.SessionID || created.InstanceID != res.InstanceID || created.TurnID != res.TurnID {
		t.Fatalf("LookupCreated = %+v, want %+v", created, res)
	}

	// Omitting Sandbox must omit LaunchOverrides so launch.toml's sandbox survives.
	mutInherit := schedule.ClientMutationID("job-inherit", time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC), 1)
	res2, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-inherit", Model: "openai/gpt-5.2", CWD: f.workDir,
		Input: "INHERIT-SANDBOX-TOKEN", NonInteractive: true, ClientMutationID: mutInherit,
	})
	if err != nil {
		t.Fatalf("CreateSession(inherited sandbox): %v", err)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("second create turn did not reach scripted provider")
	}
	f.waitTurnSucceeded(ctx, t, res2.Ref, res2.SessionID, res2.TurnID)
	reqs = f.spawner.recordedRequests()
	if len(reqs) != 2 {
		t.Fatalf("spawn requests = %d, want 2", len(reqs))
	}
	if reqs[1].Resolved.Effective.Sandbox != "workspace-write" {
		t.Fatalf("inherited Sandbox = %q, want workspace-write from launch.toml", reqs[1].Resolved.Effective.Sandbox)
	}
}

func TestScheduleAdapter_StartTurnRequiresInstanceID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	turnSeen := make(chan struct{}, 8)
	prov := &scheduleScriptedProvider{handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
		select {
		case turnSeen <- struct{}{}:
		default:
		}
		return activityRelayTool("communicate", map[string]any{"message": "ok", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)

	for _, blank := range []string{"", "   "} {
		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref: daemon.ref, ExpectedInstanceID: blank,
			ClientMutationID: "mut-blank-" + strconv.Itoa(len(blank)), Input: "MUST-NOT-REACH-DAEMON",
		})
		if !errors.Is(err, schedule.ErrMutationRejected) {
			t.Fatalf("StartTurn(ExpectedInstanceID=%q) err = %v, want ErrMutationRejected", blank, err)
		}
	}
	if got := daemon.startCalls.Load(); got != 0 {
		t.Fatalf("daemon startCalls = %d, want 0 when ExpectedInstanceID is empty", got)
	}

	target, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil || !target.Exists || target.InstanceID == "" {
		t.Fatalf("ReadTarget = (%+v, %v), want existing target with instance ID", target, err)
	}
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: target.InstanceID,
		ClientMutationID: "mut-valid-instance", Input: "SEND-WITH-INSTANCE-TOKEN",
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
	if got := daemon.startAsUsed.Load(); got != 0 {
		t.Fatalf("daemon startAsUsed = %d, want 0 (ManagerProof must be nil)", got)
	}
}

func TestScheduleAdapter_ReadTargetBusyAndLookupTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	prov, turnEntered, releaseTurn := newBlockingTurnProvider(1)
	defer releaseTurn()
	f := newScheduleAdapterFixture(t, prov)

	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-lookup", Model: "openai/gpt-5.2", CWD: f.workDir, Input: "turn-1",
		NonInteractive:   true,
		ClientMutationID: schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), 1),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	f.waitTurnSucceeded(ctx, t, created.Ref, created.SessionID, created.TurnID)
	idleTarget := f.waitIdle(ctx, t, created.Ref)

	unknownMutID := schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC), 1)
	if got, found, err := f.adapter.LookupTurn(ctx, created.Ref, unknownMutID); err != nil || found {
		t.Fatalf("LookupTurn(unknown) = (%+v, %v, %v), want not found", got, found, err)
	}

	mut2 := schedule.ClientMutationID("job-lookup", time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), 1)
	started, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: created.Ref, ExpectedInstanceID: idleTarget.InstanceID,
		ClientMutationID: mut2, Input: "turn-2",
	})
	if err != nil {
		t.Fatalf("StartTurn(turn 2): %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("turn 2 did not reach provider")
	}
	testwait.Until(t, "ReadTarget reports turn 2 ActiveTurnID", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, created.Ref)
		return readErr == nil && tgt.ActiveTurnID == started.TurnID && tgt.Busy
	})
	lookedUp, found, err := f.adapter.LookupTurn(ctx, created.Ref, mut2)
	if err != nil || !found || lookedUp.TurnID != started.TurnID || lookedUp.SessionID != started.SessionID {
		t.Fatalf("LookupTurn(mut2) = (%+v, %v, %v), want TurnID=%q SessionID=%q", lookedUp, found, err, started.TurnID, started.SessionID)
	}
}

func TestScheduleAdapter_PollTurnUsesSessionIDAfterClear(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, f.provider)
	f.spawner.addExistingDaemon(daemon)
	origSessionID := daemon.entry.SessionID
	res := f.startCompletedTurn(ctx, t, daemon, "mut-before-clear", "BEFORE-CLEAR-TURN")

	daemon.replaceInstance(t)
	if _, err := f.cfg.Past.Rebuild(); err != nil {
		t.Fatalf("Past.Rebuild: %v", err)
	}
	rs, err := f.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
	if err != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn after thread/clear = (%+v, %v), want StatusSucceeded", rs, err)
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

func TestScheduleAdapter_PollTurnLiveReadErrorKeepsSavedOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	prov, turn2Entered, releaseTurn2 := newBlockingTurnProvider(1)
	defer releaseTurn2()
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	faultSrc := &faultReadSource{LocalDaemonSource: f.source}
	f.sources.Add(faultSrc)

	t1 := f.startCompletedTurn(ctx, t, daemon, "mut-poll-t1", "turn 1")
	f.cfg.Past.RefreshOne(daemon.entry.SessionID)

	t2, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID: "mut-poll-t2", Input: "turn 2",
	})
	if err != nil {
		t.Fatalf("StartTurn(2): %v", err)
	}
	<-turn2Entered

	transientErr := appwire.SessionUnavailable("local daemon unavailable: connection reset")
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); pollErr == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(transient live err) = (%+v, %v), want error and DaemonDead=false", rs, pollErr)
	}
	faultSrc.setReadErr(context.Canceled)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); !errors.Is(pollErr, context.Canceled) || rs.DaemonDead {
		t.Fatalf("PollTurn(ctx.Canceled) = (%+v, %v), want context.Canceled", rs, pollErr)
	}
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t1.TurnID); pollErr != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn(saved terminal turn on live err) = (%+v, %v), want StatusSucceeded", rs, pollErr)
	}
	faultSrc.setReadErr(nil)
	f.stopAndIndexDaemon(daemon.entry.SessionID)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, "turn-unrecorded-dead"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(dead local daemon) = (%+v, %v), want DaemonDead=true", rs, pollErr)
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
	listCalls          atomic.Int32
}

func (s *deepHistorySource) ID() string { return s.id }

func (s *deepHistorySource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	turns := []appwire.Turn{{ID: "turn-newest", Status: appwire.TurnStatusCompleted}}
	if params.ItemsView == appwire.ItemsViewOutline {
		s.sawOutlineView.Store(true)
		if s.outlineUnsupported {
			return appwire.ThreadReadResponse{}, appwire.OutlineUnsupported()
		}
		if s.deepTurnID != "" {
			turns = append(turns, appwire.Turn{ID: s.deepTurnID, Status: s.deepTurnStatus})
		}
		resp := stubThreadReadResp("live-deep", "sess-deep", params.Ref, "inst-deep", appwire.ThreadStatusIdle, turns...)
		resp.Thread.Evener.ActiveTurnID = s.activeTurnID
		return resp, nil
	}
	resp := stubThreadReadResp("live-deep", "sess-deep", params.Ref, "inst-deep", appwire.ThreadStatusIdle, turns...)
	resp.Thread.Evener.ActiveTurnID = s.activeTurnID
	if s.totalFullPages > 0 {
		resp.OlderCursor = "page-1"
	}
	return resp, nil
}

func (s *deepHistorySource) ListTurns(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	n := int(s.listCalls.Add(1))
	next := ""
	if n < s.totalFullPages {
		next = fmt.Sprintf("page-%d", n+1)
	}
	turns := []appwire.Turn{{ID: fmt.Sprintf("turn-filler-%d", n), Status: appwire.TurnStatusCompleted}}
	if n == s.totalFullPages && s.deepTurnID != "" && params.TurnWindow == nil {
		turns = append(turns, appwire.Turn{ID: s.deepTurnID, Status: s.deepTurnStatus})
	}
	return appwire.ThreadTurnsListResponse{Data: turns, NextCursor: next}, nil
}

func TestScheduleAdapter_PollTurnDeepHistoryAndPaginationCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("buried_turn_settles_via_outline_view", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		src := &deepHistorySource{id: "peer-deep-out", deepTurnID: "turn-deep-completed", deepTurnStatus: appwire.TurnStatusCompleted, totalFullPages: 25}
		f.sources.Add(src)
		rs, err := f.adapter.PollTurn(ctx, "peer-deep-out:sess-deep", "sess-deep", "turn-deep-completed")
		if err != nil || rs.Status != schedule.StatusSucceeded {
			t.Fatalf("PollTurn(deep turn) = (%+v, %v), want StatusSucceeded", rs, err)
		}
		if !src.sawOutlineView.Load() {
			t.Fatal("PollTurn did not request the outline view")
		}
	})

	t.Run("past_pagination_cap_settles_instead_of_wedging_running", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		src := &deepHistorySource{id: "peer-deep-cap", outlineUnsupported: true, deepTurnID: "turn-way-too-old", deepTurnStatus: appwire.TurnStatusCompleted, totalFullPages: 30}
		f.sources.Add(src)
		rs, err := f.adapter.PollTurn(ctx, "peer-deep-cap:sess-deep", "sess-deep", "turn-way-too-old")
		if err != nil || rs.Status != schedule.StatusInterrupted {
			t.Fatalf("PollTurn(past cap) = (%+v, %v), want StatusInterrupted", rs, err)
		}
	})
}

func TestScheduleAdapter_RemoteReadTargetDefersOnUnconfirmedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleAdapterFixture(t, nil)
	var restart atomic.Bool
	f.sources.Add(&scriptedSource{id: "peer-unconfirmed", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		if restart.Load() {
			return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-r", "peer-unconfirmed:sess-r", "inst-r", appwire.ThreadStatusRestartRequired), nil
		}
		resp := stubThreadReadResp("live-r", "sess-r", "peer-unconfirmed:sess-r", "inst-r", appwire.ThreadStatusIdle)
		resp.ServingFacts = &appwire.HistoryServingFacts{FallbackReason: "served saved transcript"}
		return resp, nil
	}})

	for _, wantRestart := range []bool{false, true} {
		restart.Store(wantRestart)
		tgt, err := f.adapter.ReadTarget(ctx, "peer-unconfirmed:sess-r")
		data, ok := typedWireErrorData(err)
		if err == nil || tgt.Exists || !ok || data.RetryDisposition != appwire.RetryDispositionAutomatic {
			t.Fatalf("ReadTarget(restart=%v) = (%+v, %v, data=%+v ok=%v), want retryable deferral", wantRestart, tgt, err, data, ok)
		}
	}
}

func TestScheduleAdapter_InterruptConflictMapsToErrInterruptConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	f.spawner.addExistingDaemon(daemon)
	for i := range 2 {
		if err := f.adapter.Interrupt(ctx, daemon.ref, daemon.entry.InstanceID, "mut-idle-cancel"); !errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(idle call %d) = %v, want ErrInterruptConflict", i+1, err)
		}
	}
}

func TestScheduleAdapter_ClassifyTurnErrors(t *testing.T) {
	withJournaledCause := func(w appwire.WireError, mutID string) appwire.WireError {
		w = w.NotAccepted(mutID)
		data, _ := appwire.ErrorDataOf(w.Data)
		data.Cause = appwire.JournaledRejectionCause
		w.Data = data
		return w
	}
	cases := []struct {
		name     string
		err      error
		isCreate bool
		want     error
	}{
		{"hub_launch_error", appwire.HubLaunchError("expired credentials"), false, schedule.ErrLaunchRejected},
		{"provider_unavailable", appwire.WireError{Code: appwire.CodeUnavailable, Message: "provider unavailable", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorProviderUnavailable}}, false, schedule.ErrLaunchRejected},
		{"invalid_params", appwire.InvalidParams("invalid input"), false, schedule.ErrLaunchRejected},
		{"not_accepted_non_conflict", appwire.InternalError("refused").NotAccepted("mut-refused"), false, schedule.ErrLaunchRejected},
		{"typed_budget_exhausted", withJournaledCause(appwire.BudgetExhausted("max_turns exhausted at limit 25"), "mut-budget"), false, schedule.ErrLaunchRejected},
		{"acp_owner_disconnected", appwire.Unavailable("ACP owner disconnected; resume the thread explicitly"), false, schedule.ErrLaunchRejected},
		{"typed_target_busy", withJournaledCause(appwire.TargetBusy("target session is busy"), "mut-busy"), false, schedule.ErrTargetBusy},
		{"legacy_active_conflict_maps_busy", appwire.Conflict("turn is already active"), false, schedule.ErrTargetBusy},
		{"start_unknown_outcome_stays_retryable", appwire.WireError{Code: appwire.CodeConflict, Message: "turn outcome unknown", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, MutationOutcome: appwire.MutationOutcomeUnknown}}, false, nil},
		{"create_blocked_unknown_maps_mutation_unknown", appwire.WireError{Code: appwire.CodeConflict, Message: "create outcome unknown", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, MutationOutcome: appwire.MutationOutcomeUnknown, RetryDisposition: appwire.RetryDispositionBlocked}}, true, schedule.ErrMutationUnknown},
		{"payload_hash_conflict", appwire.Conflict("payload hash mismatch"), false, schedule.ErrMutationRejected},
		{"resource_not_found", appwire.ResourceNotFound("session not found: peer-1:sess-start-classify"), false, schedule.ErrTargetMissing},
		{"remote_dead_session_stays_transient", appwire.SessionUnavailable("thread not found: sess-start-classify"), false, nil},
		{"peer_disconnected_stays_transient", appwire.Unavailable("peer disconnected"), false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyScheduleTurnError(tc.err, tc.isCreate)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("classifyScheduleTurnError = %v, want %v", got, tc.want)
				}
				return
			}
			for _, sentinel := range []error{schedule.ErrLaunchRejected, schedule.ErrTargetBusy, schedule.ErrMutationRejected, schedule.ErrTargetMissing, schedule.ErrMutationUnknown} {
				if errors.Is(got, sentinel) {
					t.Fatalf("transient error mapped to %v (%v), want unclassified", sentinel, got)
				}
			}
		})
	}
	if got := classifyScheduleTurnError(context.Canceled, false); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyScheduleTurnError(context.Canceled) = %v, want context.Canceled", got)
	}
}

func TestScheduleAdapter_LookupCreatedReadsRecord(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleAdapterFixture(t, nil)
	hash, err := hubcore.CreationPayloadHash(appwire.ThreadStartParams{CWD: f.workDir, Model: "openai/gpt-5.2"})
	if err != nil {
		t.Fatal(err)
	}
	f.seedSpawnedCreation(ctx, t, "mut-create-landed", hash, "mut-init", "local:sess-1", "sess-1", "inst-1")

	got, found, err := f.adapter.LookupCreated(ctx, "mut-create-landed")
	if err != nil || !found || got.Ref != "local:sess-1" || got.SessionID != "sess-1" || got.InstanceID != "inst-1" || got.TurnID != "" {
		t.Fatalf("LookupCreated = (%+v, %v, %v), want spawned record identity", got, found, err)
	}
	if _, found, err := f.adapter.LookupCreated(ctx, "mut-unknown"); err != nil || found {
		t.Fatalf("LookupCreated(unknown) = (found=%v, err=%v), want not found", found, err)
	}
}
