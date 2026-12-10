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

func (f *scheduleAdapterFixture) applyCfg(fn func(*hubcore.WebConfig)) {
	fn(&f.cfg)
	f.operations.cfg = f.cfg
	f.adapter.cfg = f.cfg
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

type scheduleLoopHarness struct {
	t     *testing.T
	dir   string
	store *schedule.Store
	loop  *schedule.Loop
	now   time.Time
}

func (f *scheduleAdapterFixture) newLoop(t *testing.T, now time.Time) *scheduleLoopHarness {
	t.Helper()
	dir := filepath.Join(f.root, "schedules")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &scheduleLoopHarness{
		t:     t,
		dir:   dir,
		store: schedule.NewStore(filepath.Join(dir, "state.json")),
		now:   now,
	}
	f.adapter.now = func() time.Time { return h.now }
	h.loop = schedule.NewLoop(dir, h.store, f.adapter)
	return h
}

func (h *scheduleLoopHarness) writeJob(id, body string, anchor time.Time) string {
	h.t.Helper()
	path := filepath.Join(h.dir, id+".toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if !anchor.IsZero() {
		if err := os.Chtimes(path, anchor, anchor); err != nil {
			h.t.Fatal(err)
		}
	}
	return path
}

func (h *scheduleLoopHarness) saveJobs(jobs map[string]*schedule.JobState) {
	h.t.Helper()
	if err := h.store.Save(schedule.State{Version: schedule.StateVersion, Jobs: jobs}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *scheduleLoopHarness) loadJob(id string) *schedule.JobState {
	h.t.Helper()
	st, err := h.store.Load()
	if err != nil {
		h.t.Fatalf("store.Load: %v", err)
	}
	return st.Jobs[id]
}

func newAskOnceProvider(callID, question string) *scheduleScriptedProvider {
	return &scheduleScriptedProvider{
		handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				return scheduleAskUserResponse(callID, question), nil
			}
			return activityRelayTool("communicate", map[string]any{"message": "must-not-run", "next": "send_and_end_turn"}), nil
		},
	}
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

func startAskRestingDaemon(ctx context.Context, t *testing.T, f *scheduleAdapterFixture, mutID string) *scheduleTestDaemon {
	t.Helper()
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, f.provider)
	f.spawner.addExistingDaemon(daemon)
	t0, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil || !t0.Exists || t0.Busy {
		t.Fatalf("initial ReadTarget = (%+v, %v), want idle existing", t0, err)
	}
	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: t0.InstanceID,
		ClientMutationID:   mutID,
		Input:              "ask user",
	}); err != nil {
		t.Fatalf("setup StartTurn(%s): %v", mutID, err)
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
		daemon.daemon.RefreshThreadEnvelope()
		tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
		return readErr == nil && tgt.Busy && tgt.ActiveTurnID == ""
	})
	return daemon
}

func forceStopSession(t *testing.T, locks *hubcore.ResumeLocks, sessID string) {
	t.Helper()
	finish := locks.BeginForceStop([]string{sessID})
	if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
		t.Errorf("PersistForceStop: %v", err)
		finish.Finish(false)
		return
	}
	if err := locks.ConfirmForceStop(sessID); err != nil {
		t.Errorf("ConfirmForceStop: %v", err)
		finish.Finish(false)
		return
	}
	finish.Finish(true)
}

func newMalformedClaimRoster(t *testing.T) *hubcore.Roster {
	t.Helper()
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "424242.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := hubcore.NewRoster(runDir, nil).SetProcessAlive(func(int) bool { return true })
	r.Refresh()
	return r
}

func newUnconfirmedClaimRoster(t *testing.T, pid int) *hubcore.Roster {
	t.Helper()
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID:       pid,
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://127.0.0.1:1/rpc",
		SessionID: "unrelated-unconfirmed",
		ThreadID:  "unrelated-unconfirmed",
	})
	r := liveClaimRoster(runDir, &fakeProber{shouldFail: true})
	r.Refresh()
	if len(r.UnconfirmedEntries()) != 1 {
		t.Fatalf("UnconfirmedEntries = %d, want 1", len(r.UnconfirmedEntries()))
	}
	return r
}

func attachRemoteAppServer(t *testing.T, f *scheduleAdapterFixture, hostID string, srv *appserver.Server) *appsource.RemoteHubSource {
	t.Helper()
	remoteHTTP := httptest.NewServer(http.HandlerFunc(srv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	remoteSrc := appsource.NewRemoteHubSource(hostID, nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	f.sources.Add(remoteSrc)
	return remoteSrc
}

func attachStubRemoteHub(t *testing.T, f *scheduleAdapterFixture, hostID string, register func(*appserver.Server)) *appsource.RemoteHubSource {
	t.Helper()
	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: hostID, Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	if register != nil {
		register(remoteSrv)
	}
	return attachRemoteAppServer(t, f, hostID, remoteSrv)
}

type twoHubRemoteFixture struct {
	remote     *scheduleAdapterFixture
	controller *scheduleAdapterFixture
	locks      *hubcore.ResumeLocks
}

func newTwoHubRemoteFixture(t *testing.T, remoteProv *scheduleScriptedProvider) *twoHubRemoteFixture {
	t.Helper()
	remote := newScheduleAdapterFixture(t, remoteProv)
	locks := hubcore.NewResumeLocks()
	remote.applyCfg(func(cfg *hubcore.WebConfig) {
		cfg.ResumeLocks = locks
		cfg.Roster = hubcore.NewRoster("", nil)
	})
	return &twoHubRemoteFixture{
		remote:     remote,
		controller: newScheduleAdapterFixture(t, nil),
		locks:      locks,
	}
}

func (h *twoHubRemoteFixture) attach(t *testing.T, peerID string) *appsource.RemoteHubSource {
	t.Helper()
	remoteSrv := newHubAppServer(h.remote.cfg, h.remote.sources)
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	return attachRemoteAppServer(t, h.controller, peerID, remoteSrv)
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

func stubHistoryResp(resp appwire.ThreadReadResponse, servedFrom, fallbackReason string) appwire.ThreadHistoryReadResponse {
	resp.ServingFacts = &appwire.HistoryServingFacts{
		ServedFrom:     servedFrom,
		FallbackReason: fallbackReason,
		AsOf:           "2026-12-08T21:00:00Z",
	}
	return appwire.HistoryReadResponse(resp)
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
	f.waitTurnSucceeded(ctx, t, res.Ref, res.SessionID, res.TurnID)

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
	f.waitTurnSucceeded(ctx, t, res2.Ref, res2.SessionID, res2.TurnID)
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

	prov := newAskOnceProvider("call_ask_sched_1", "Proceed with deployment?")
	f := newScheduleAdapterFixture(t, prov)
	daemon := startAskRestingDaemon(ctx, t, f, "mut-trigger-ask")

	target, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil {
		t.Fatalf("ReadTarget(pending question): %v", err)
	}
	if !target.Exists || !target.Busy || target.InstanceID != daemon.entry.InstanceID || target.Cwd != f.workDir {
		t.Fatalf("ReadTarget(pending question) = %+v, want Exists=true Busy=true InstanceID=%q Cwd=%q", target, daemon.entry.InstanceID, f.workDir)
	}

	// Verify Loop.Tick targeting this session keeps the run pending and never
	// answers the pending question.
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	h := f.newLoop(t, now)
	h.writeJob("askguard", fmt.Sprintf(`
name = "Ask Guard"
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "DO-NOT-ANSWER-ASK"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref), anchor)

	callsBefore := daemon.startCalls.Load()
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	js := h.loadJob("askguard")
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
		sf := newScheduleAdapterFixture(t, nil)
		sf.sources.Add(staleSrc)

		_, err = sf.adapter.StartTurn(ctx, schedule.TurnInput{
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

	f := newScheduleAdapterFixture(t, nil)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, f.provider)
	f.spawner.addExistingDaemon(daemon)

	origSessionID := daemon.entry.SessionID
	res := f.startCompletedTurn(ctx, t, daemon, "mut-before-clear", "BEFORE-CLEAR-TURN")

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
	f.waitTurnSucceeded(ctx, t, daemon.ref, replacement.ID(), replRes.TurnID)

	if err := f.adapter.Interrupt(ctx, "local:missing-session", "inst-missing", "mut-interrupt-missing"); !errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("Interrupt(missing) err = %v, want ErrTargetMissing", err)
	}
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
		now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		h := f.newLoop(t, now)
		h.writeJob("wedge", fmt.Sprintf(`
name = "Wedge Guard"
cron = "0 11 * * *"
timezone = "UTC"
session = %q
prompt = "test"
max_run = "45m"
created_at = "2026-12-07T09:00:00Z"
`, daemon.ref), time.Time{})
		h.saveJobs(map[string]*schedule.JobState{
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
		})
		if err := h.loop.Tick(ctx); err != nil {
			t.Fatalf("loop.Tick: %v", err)
		}
		js := h.loadJob("wedge")
		if js == nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusInterrupted {
			t.Fatalf("job state after tick = %+v, want ActiveRun=nil and interrupted terminal run", js)
		}
	})

	t.Run("active_daemon_running_different_turn_settles_interrupted", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		resp := stubThreadReadResp("", "sess-active", "local:sess-active", "sess-active", appwire.ThreadStatusActive,
			appwire.Turn{ID: "turn-other", Status: appwire.TurnStatusInProgress})
		resp.Thread.Evener.ActiveTurnID = "turn-other"
		f.sources.Add(&scriptedSource{
			id: appwire.LocalSourceID,
			onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return resp, nil
			},
		})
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
		var listCalled atomic.Int32
		resp := stubThreadReadResp("", "sess-paged", "local:sess-paged", "sess-paged", appwire.ThreadStatusIdle,
			appwire.Turn{ID: "turn-newest", Status: appwire.TurnStatusCompleted})
		resp.OlderCursor = "cur-1"
		f.sources.Add(&scriptedSource{
			id: appwire.LocalSourceID,
			onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return resp, nil
			},
			onListTurns: func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
				listCalled.Add(1)
				if params.Cursor == "cur-1" {
					return appwire.ThreadTurnsListResponse{
						Data: []appwire.Turn{{ID: "turn-older", Status: appwire.TurnStatusCompleted}},
					}, nil
				}
				return appwire.ThreadTurnsListResponse{}, nil
			},
		})

		rs, err := f.adapter.PollTurn(ctx, "local:sess-paged", "sess-paged", "turn-older")
		if err != nil {
			t.Fatalf("PollTurn(older turn on paged live thread): %v", err)
		}
		if rs.Status != schedule.StatusSucceeded || rs.DaemonDead {
			t.Fatalf("PollTurn(older turn) = %+v, want Status=%q DaemonDead=false", rs, schedule.StatusSucceeded)
		}
		if listCalled.Load() != 1 {
			t.Fatalf("ListTurns calls = %d, want 1", listCalled.Load())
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

	prov, turnEntered, releaseTurn := newBlockingTurnProvider(1)
	defer releaseTurn()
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
	f.waitTurnSucceeded(ctx, t, created.Ref, created.SessionID, created.TurnID)

	// Idle session reports empty ActiveTurnID (wait for RefreshThreadEnvelope's cache clear).
	idleTarget := f.waitIdle(ctx, t, created.Ref)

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

	prov := newAskOnceProvider("call_cold_ask_1", "Approve release?")
	f := newScheduleAdapterFixture(t, prov)
	daemon := startAskRestingDaemon(ctx, t, f, "mut-cold-ask-setup")
	targetRef := daemon.ref
	sessionID := daemon.entry.SessionID
	f.stopAndIndexDaemon(sessionID)

	// Saved read on a cold session reports Exists=true and Busy=false (AskPending
	// is only rebuilt when the session restores).
	coldTarget, err := f.adapter.ReadTarget(ctx, targetRef)
	if err != nil || !coldTarget.Exists {
		t.Fatalf("cold ReadTarget = (%+v, %v), want existing", coldTarget, err)
	}

	// Drive a scheduled fire via Loop.Tick: StartTurn must resume without input,
	// re-check ReadTarget on the restored daemon, see Busy=true, and keep the run
	// pending without answering the user's question.
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
	h := f.newLoop(t, now)
	jobPath := h.writeJob("cold-ask", fmt.Sprintf(`
name = "Cold Ask Guard"
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "SCHEDULED-PROMPT-MUST-NOT-ANSWER-ASK"
created_at = "2026-12-07T08:58:00Z"
`, targetRef), anchor)

	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("loop.Tick: %v", err)
	}
	js := h.loadJob("cold-ask")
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
	f.stopAndIndexDaemon(sessionID)
	def, err := schedule.LoadDefinition(jobPath)
	if err != nil {
		t.Fatalf("LoadDefinition: %v", err)
	}
	// Clear active_run to test RunNow's direct StartTurn busy refusal on a cold ask target.
	js.ActiveRun = nil
	h.saveJobs(map[string]*schedule.JobState{"cold-ask": js})
	if _, err := h.loop.RunNow(ctx, def); !errors.Is(err, schedule.ErrTargetBusy) {
		t.Fatalf("RunNow on cold ask target = %v, want ErrTargetBusy", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls after RunNow = %d, want 1", got)
	}
}

func TestScheduleAdapter_ArchivedStickyTargetDeliversWithoutUnarchiving(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	f := newScheduleAdapterFixture(t, nil)
	anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	slot1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	slot2 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	h := f.newLoop(t, slot1.Add(time.Second))
	h.writeJob("archived-sticky", fmt.Sprintf(`
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = %q
prompt = "ARCHIVED-STICKY-TURN-TOKEN"
created_at = "2026-12-07T07:00:00Z"
`, f.workDir), anchor)

	// Fire 1 creates sticky session and completes.
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("fire 1 tick: %v", err)
	}
	js := h.loadJob("archived-sticky")
	if js == nil || js.ActiveRun == nil || js.TargetSession == "" {
		t.Fatalf("after fire 1: js = %+v", js)
	}
	sessID := js.ActiveRun.SessionID
	f.waitTurnSucceeded(ctx, t, js.TargetSession, sessID, js.ActiveRun.TurnID)
	h.now = slot1.Add(30 * time.Second)
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("settle 1 tick: %v", err)
	}

	// Archive the sticky session and stop its daemon so it is cold + archived.
	if err := f.cfg.Archive.Set("", string(appwire.ArchiveTargetSession), sessID, true, h.now); err != nil {
		t.Fatalf("Archive.Set: %v", err)
	}
	f.stopAndIndexDaemon(sessID)

	// Fire 2 cold-resumes the archived sticky session, delivers turn 2, and leaves it archived.
	h.now = slot2.Add(time.Second)
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("fire 2 tick on archived sticky: %v", err)
	}
	js = h.loadJob("archived-sticky")
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusRunning {
		t.Fatalf("after fire 2: js = %+v, want running", js)
	}
	f.waitTurnSucceeded(ctx, t, js.TargetSession, sessID, js.ActiveRun.TurnID)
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
	f.waitTurnSucceeded(ctx, t, creator.Ref, creator.SessionID, creator.TurnID)
	if err := f.cfg.Archive.Set("", string(appwire.ArchiveTargetSession), creator.SessionID, true, time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Archive.Set(creator): %v", err)
	}
	f.stopAndIndexDaemon(creator.SessionID)

	anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	h := f.newLoop(t, slot.Add(time.Second))

	// Explicit missing target fails synchronously on each fire; start at fail_streak=4
	// so one fire hits streak=5 and triggers repair to the cold/archived creator.
	h.writeJob("repair-archived", fmt.Sprintf(`
cron = "0 * * * *"
timezone = "UTC"
session = "local:missing-target-sess"
prompt = "fail-to-repair"
created_by = "model:%s"
created_at = "2026-12-07T07:00:00Z"
`, creator.Ref), anchor)
	h.saveJobs(map[string]*schedule.JobState{
		"repair-archived": {LastSlot: anchor, FailStreak: 4},
	})
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick triggering repair: %v", err)
	}

	js := h.loadJob("repair-archived")
	if js == nil || js.PausedBy != schedule.PausedByFailStreak || js.RepairSentAt.IsZero() || js.RepairError != "" || js.RepairsTotal != 1 {
		t.Fatalf("repair state = %+v, want paused_by=fail_streak, repair sent, empty error, repairs_total=1", js)
	}
	testwait.Until(t, "repair turn reaches scripted provider", func() bool {
		return prov.callCount() >= 2
	})
	assertSessionArchived(t, f.cfg.Archive, creator.SessionID, true)
}

func TestScheduleAdapter_ParkedMutationsAreBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("isScheduleThreadBusy_pending_methods", func(t *testing.T) {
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
	})

	hasPendingMethod := func(pending []appwire.PendingMutation, method string) bool {
		for _, p := range pending {
			if p.Method == method && p.ExecutionState != "incorporated" {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name       string
		jobID      string
		park       func(t *testing.T, daemon *scheduleTestDaemon, instID string)
		isParked   func(q appwire.QueueState, pending []appwire.PendingMutation) bool
		postAssert func(t *testing.T, daemon *scheduleTestDaemon)
	}{
		{
			name:  "queue",
			jobID: "parked-queue",
			park: func(t *testing.T, daemon *scheduleTestDaemon, instID string) {
				if _, err := daemon.currentSession().AcceptClientMutationQueue(appwire.TurnQueueParams{
					Ref:                daemon.ref,
					ExpectedInstanceID: instID,
					ClientMutationID:   "mut-parked-user-followup",
					Input:              []appwire.InputItem{{Type: "text", Text: "PARKED-USER-FOLLOWUP"}},
				}); err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
			},
			isParked: func(q appwire.QueueState, _ []appwire.PendingMutation) bool {
				return q.Depth == 1
			},
			postAssert: func(t *testing.T, daemon *scheduleTestDaemon) {
				q, _ := daemon.currentSession().ClientMutationProjection()
				if q.Depth != 1 {
					t.Fatalf("parked queue depth = %d, want 1 (must remain parked)", q.Depth)
				}
			},
		},
		{
			name:  "steer",
			jobID: "parked-steer",
			park: func(t *testing.T, daemon *scheduleTestDaemon, instID string) {
				if _, err := daemon.currentSession().AcceptClientMutationSteer(appwire.TurnSteerParams{
					Ref:                daemon.ref,
					ExpectedInstanceID: instID,
					ClientMutationID:   "mut-parked-steer-1",
					Input:              []appwire.InputItem{{Type: "text", Text: "PARKED-STEER-INPUT"}},
				}); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
			},
			isParked: func(q appwire.QueueState, pending []appwire.PendingMutation) bool {
				return q.Depth == 0 && hasPendingMethod(pending, appwire.MethodTurnSteer)
			},
		},
		{
			name:  "human_note",
			jobID: "parked-note",
			park: func(t *testing.T, daemon *scheduleTestDaemon, _ string) {
				if _, err := daemon.currentSession().SetHumanNote("mut-parked-note-1", "hold release until review"); err != nil {
					t.Fatalf("SetHumanNote: %v", err)
				}
			},
			isParked: func(q appwire.QueueState, pending []appwire.PendingMutation) bool {
				return q.Depth == 0 && hasPendingMethod(pending, appwire.MethodNotesHumanSet)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov, turnEntered, releaseTurn := newBlockingTurnProvider(0)
			defer releaseTurn()
			f := newScheduleAdapterFixture(t, prov)
			daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, false, prov)
			f.spawner.addExistingDaemon(daemon)

			t0, err := f.adapter.ReadTarget(ctx, daemon.ref)
			if err != nil {
				t.Fatalf("initial ReadTarget: %v", err)
			}
			if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
				Ref:                daemon.ref,
				ExpectedInstanceID: t0.InstanceID,
				ClientMutationID:   "mut-park-" + tc.name + "-turn1",
				Input:              "long turn",
			}); err != nil {
				t.Fatalf("StartTurn(1): %v", err)
			}
			<-turnEntered

			tc.park(t, daemon, t0.InstanceID)
			if err := f.adapter.Interrupt(ctx, daemon.ref, t0.InstanceID, "mut-stop-"+tc.name); err != nil {
				t.Fatalf("Interrupt: %v", err)
			}
			testwait.Until(t, "session rests idle with parked "+tc.name, func() bool {
				q, pending := daemon.currentSession().ClientMutationProjection()
				daemon.daemon.RefreshThreadEnvelope()
				tgt, readErr := f.adapter.ReadTarget(ctx, daemon.ref)
				return readErr == nil && tc.isParked(q, pending) && tgt.ActiveTurnID == ""
			})

			parkedTarget, err := f.adapter.ReadTarget(ctx, daemon.ref)
			if err != nil {
				t.Fatalf("ReadTarget(parked %s): %v", tc.name, err)
			}
			if !parkedTarget.Exists || !parkedTarget.Busy {
				t.Fatalf("ReadTarget(parked %s) = %+v, want Exists=true Busy=true", tc.name, parkedTarget)
			}

			now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
			anchor := time.Date(2026, 12, 7, 8, 58, 0, 0, time.UTC)
			h := f.newLoop(t, now)
			h.writeJob(tc.jobID, fmt.Sprintf(`
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "MUST-NOT-RELEASE-PARKED"
created_at = "2026-12-07T08:58:00Z"
`, daemon.ref), anchor)

			callsBefore := daemon.startCalls.Load()
			if err := h.loop.Tick(ctx); err != nil {
				t.Fatalf("loop.Tick: %v", err)
			}
			if got := daemon.startCalls.Load(); got != callsBefore {
				t.Fatalf("StartTurn called on parked %s: calls %d -> %d", tc.name, callsBefore, got)
			}
			js := h.loadJob(tc.jobID)
			if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
				t.Fatalf("job state on parked %s = %+v, want active_run status=pending", tc.name, js)
			}
			if tc.postAssert != nil {
				tc.postAssert(t, daemon)
			}
		})
	}
}

func TestScheduleAdapter_ClassifyCreateErrors(t *testing.T) {
	_, canceledStartErr := startRefused(launchRefusal(context.Canceled), "mut-ctx-cancel")
	_, deadlineStartErr := startRefused(launchRefusal(context.DeadlineExceeded), "mut-ctx-deadline")

	cases := []struct {
		name string
		err  error
		want error // nil means must remain unclassified/replayable
	}{
		{"invalid_params_not_accepted", appwire.InvalidParams("unknown model").NotAccepted("mut-bad-model"), schedule.ErrLaunchRejected},
		{"hub_launch_error_not_accepted", appwire.HubLaunchError("cwd does not exist").NotAccepted("mut-bad-cwd"), schedule.ErrLaunchRejected},
		{"conflict_not_accepted", appwire.Conflict("payload hash mismatch").NotAccepted("mut-conflict"), schedule.ErrMutationRejected},
		{"plain_conflict_without_created_ref", appwire.Conflict("clientMutationId reused with different payload"), schedule.ErrMutationRejected},
		{"mutation_unknown", appwire.MutationUnknown("mut-unknown", "lost response"), schedule.ErrMutationUnknown},
		{"target_deleted", appwire.WireError{
			Code:    appwire.CodeUnavailable,
			Message: "target is being deleted",
			Data:    appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeTargetDeleted, RetryDisposition: appwire.RetryDispositionNone},
		}, schedule.ErrTargetMissing},
		{"partial_conflict_with_created_ref", keyedThreadStartPartialError(
			appwire.Conflict("initial turn conflict"), "mut-partial-1", "local:sess-spawned-1", "inst-spawned-1",
		), schedule.ErrMutationUnknown},
		{"partial_not_accepted_with_created_ref", keyedThreadStartPartialError(
			appwire.InvalidParams("bad initial turn").NotAccepted("mut-partial-2"), "mut-partial-2", "local:sess-spawned-2", "inst-spawned-2",
		), schedule.ErrMutationUnknown},
		{"spawned_partial_unknown_replayable", keyedThreadStartPartialError(
			appwire.MutationUnknown("mut-spawned", "turn 1 reply lost"), "mut-spawned", "local:sess-spawned", "inst-spawned",
		), nil},
		{"spawned_partial_unknown_blocked_cleared", keyedThreadStartPartialError(
			appwire.WireError{
				Code:    appwire.CodeUnavailable,
				Message: "initial turn outcome unknown",
				Data:    appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeUnknown, RetryDisposition: appwire.RetryDispositionBlocked},
			}, "mut-partial-unk", "local:sess-spawned-3", "inst-spawned-3",
		), nil},
		{"plain_transport_eof", errors.New("eof"), nil},
		{"start_refused_canceled", canceledStartErr, nil},
		{"start_refused_deadline", deadlineStartErr, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyScheduleCreateError(tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("classifyScheduleCreateError = %v, want %v", got, tc.want)
				}
				return
			}
			for _, sentinel := range []error{schedule.ErrMutationUnknown, schedule.ErrLaunchRejected, schedule.ErrMutationRejected, schedule.ErrTargetMissing} {
				if errors.Is(got, sentinel) {
					t.Fatalf("replayable error mapped to %v (%v), want unwrapped", sentinel, got)
				}
			}
		})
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

	prov, turn2Entered, releaseTurn2 := newBlockingTurnProvider(1)
	defer releaseTurn2()
	f := newScheduleAdapterFixture(t, prov)
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	faultSrc := &faultReadSource{LocalDaemonSource: f.source}
	f.sources.Add(faultSrc)

	// Complete turn 1 so the session exists in Past with terminal history for turn 1.
	t1 := f.startCompletedTurn(ctx, t, daemon, "mut-poll-t1", "turn 1")
	f.cfg.Past.RefreshOne(daemon.entry.SessionID)

	// Start turn 2 and hold it in flight.
	t2, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID:   "mut-poll-t2",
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
	f.stopAndIndexDaemon(daemon.entry.SessionID)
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
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.RemoteHostRegistry = hosts })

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
	f.applyCfg(func(cfg *hubcore.WebConfig) {
		cfg.RemoteHostRegistry = nil
		cfg.RemoteHosts = []hostreg.Host{{Name: "peer-static", SSH: "peer-static.example"}}
	})
	if _, pollErr := f.adapter.PollTurn(ctx, "peer-static:sess-3", "sess-3", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(static RemoteHosts peer) = %v, want non-missing transport error", pollErr)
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
		{"unknown_conflict_stays_uncertain", localRef, appwire.WireError{
			Code:    appwire.CodeConflict,
			Message: "turn outcome unknown",
			Data:    appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, MutationOutcome: appwire.MutationOutcomeUnknown},
		}, nil},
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
	// forwards RequireIdle on MethodTurnStart and defers raw on refusal.
	var startSawRequireIdle atomic.Bool
	f := newScheduleAdapterFixture(t, nil)
	readReply := func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-rr", "local:sess-rr", "", appwire.ThreadStatusRestartRequired), nil
	}
	attachStubRemoteHub(t, f, "peer-rr", func(srv *appserver.Server) {
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, readReply)
		appserver.HandleTyped(srv.Router(), appwire.MethodEvenerThreadMetadataRead, readReply)
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadResume, func(_ context.Context, _ appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
			return appwire.ThreadResumeResponse{}, restartWire
		})
		appserver.HandleTyped(srv.Router(), appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			startSawRequireIdle.Store(params.RequireIdle)
			return appwire.TurnStartResponse{}, restartWire
		})
	})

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
	f.seedSpawnedCreation(ctx, t, "mut-create-landed", hash, initTurnMutID, daemon.ref, daemon.entry.SessionID, daemon.entry.InstanceID)

	got, found, err := f.adapter.LookupCreated(ctx, "mut-create-landed")
	if err != nil || !found {
		t.Fatalf("LookupCreated(landed initial turn) = (%+v, %v, %v), want found with TurnID=%q", got, found, err, turnRes.TurnID)
	}
	if got.TurnID != turnRes.TurnID {
		t.Fatalf("LookupCreated TurnID = %q, want %q", got.TurnID, turnRes.TurnID)
	}

	// Turnless record whose InitialTurnMutationID never landed still returns TurnID=="".
	f.seedSpawnedCreation(ctx, t, "mut-create-noturn", hash, "mut-init-never-landed", daemon.ref, daemon.entry.SessionID, daemon.entry.InstanceID)

	gotNoTurn, found, err := f.adapter.LookupCreated(ctx, "mut-create-noturn")
	if err != nil || !found || gotNoTurn.TurnID != "" {
		t.Fatalf("LookupCreated(unlanded initial turn) = (%+v, %v, %v), want found with empty TurnID", gotNoTurn, found, err)
	}

	// Non-ErrTargetMissing LookupTurn error (configured unreachable peer) must propagate.
	hosts, err := hostreg.New([]hostreg.Host{{Name: "peer-lookup", SSH: "peer-lookup.example"}})
	if err != nil {
		t.Fatal(err)
	}
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.RemoteHostRegistry = hosts })
	f.seedSpawnedCreation(ctx, t, "mut-create-peer-err", hash, "mut-init-peer", "peer-lookup:sess-r", "sess-r", "inst-r")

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
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = newMalformedClaimRoster(t) })

	if rs, err := f.adapter.PollTurn(ctx, ref, sessionID, "turn_m1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(sessionless, incomplete roster) = (%+v, %v), want deferred non-target-missing error", rs, err)
	}

	// Subcase 2: incompatible live owner in Roster (route miss, not absence).
	incompatibleRoster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: 4242, Protocol: "evener-appwire-v4", ThreadID: sessionID, SessionID: sessionID},
		SessionID: sessionID,
		Status:    appwire.ThreadStatusRestartRequired,
	})
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = incompatibleRoster })

	if rs, err := f.adapter.PollTurn(ctx, ref, sessionID, "turn_m1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(sessionless, incompatible owner) = (%+v, %v), want deferred non-target-missing error", rs, err)
	}

	// Subcase 3: Roster confirms absence on sessionless target -> ErrTargetMissing.
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = hubcore.NewRoster("", nil) })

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

	res := remote.startCompletedTurn(ctx, t, daemon, "mut-remote-before-clear", "REMOTE-BEFORE-CLEAR")

	daemon.replaceInstance(t)
	if _, err := remote.cfg.Past.Rebuild(); err != nil {
		t.Fatalf("remote Past.Rebuild: %v", err)
	}

	recSrc := &recordingLocalReadSource{LocalDaemonSource: remote.source}
	remote.sources.Add(recSrc)
	remoteSrv := newHubAppServer(remote.cfg, remote.sources)
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	controller := newScheduleAdapterFixture(t, nil)
	attachRemoteAppServer(t, controller, "peer-clear", remoteSrv)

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

func (s *recordingLocalReadSource) record(params appwire.ThreadReadParams, err error) {
	s.mu.Lock()
	s.reads = append(s.reads, recordedLocalRead{params: params, err: err})
	s.mu.Unlock()
}

func (s *recordingLocalReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	resp, err := s.LocalDaemonSource.ReadThread(ctx, params)
	s.record(params, err)
	return resp, err
}

func (s *recordingLocalReadSource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	ref, err := s.LocalDaemonSource.ResolveRelaySession(params)
	s.record(params, err)
	return ref, err
}

func (s *recordingLocalReadSource) ResolveRelaySessionWithAdmission(params appwire.ThreadReadParams) (appwire.Ref, string, error) {
	ref, key, err := s.LocalDaemonSource.ResolveRelaySessionWithAdmission(params)
	s.record(params, err)
	return ref, key, err
}

func (s *recordingLocalReadSource) recorded() []recordedLocalRead {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reads)
}

func TestScheduleAdapter_PollTurnRemoteDeadSessionNotWedgedByLocalRoster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hosts, err := hostreg.New([]hostreg.Host{
		{Name: "peer-dead", SSH: "peer-dead.example"},
		{Name: "peer-down", SSH: "peer-down.example"},
	})
	if err != nil {
		t.Fatal(err)
	}

	f := newScheduleAdapterFixture(t, nil)
	f.applyCfg(func(cfg *hubcore.WebConfig) {
		cfg.RemoteHostRegistry = hosts
		cfg.Roster = hubcore.NewRoster("", nil) // non-nil local roster, as in production
	})

	f.sources.Add(&scriptedSource{
		id: "peer-dead",
		onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			switch params.Ref {
			case "peer-dead:sess-gone":
				return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("thread not found: sess-gone")
			case "peer-dead:sess-saved":
				return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-saved", "peer-dead:sess-saved", "", appwire.ThreadStatusClosed), nil
			default:
				return appwire.ThreadReadResponse{}, appwire.Unavailable("unexpected ref")
			}
		},
	})

	// 1. Sessionless remote target whose reachable peer returns thread-not-found
	// must settle with ErrTargetMissing even when cfg.Roster != nil.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-dead:sess-gone", "sess-gone", "turn_m1"); !errors.Is(pollErr, schedule.ErrTargetMissing) {
		t.Fatalf("PollTurn(remote dead sessionless with Roster!=nil) = (%+v, %v), want ErrTargetMissing", rs, pollErr)
	}

	// 2. Saved remote target (daemonless/closed from remote Past) settles DaemonDead=true.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-dead:sess-saved", "sess-saved", "turn-unrecorded"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(remote saved daemonless with Roster!=nil) = (%+v, %v), want DaemonDead=true, nil err", rs, pollErr)
	}

	// 3. Unreachable configured remote peer (ErrSourceNotFound) still defers.
	if rs, pollErr := f.adapter.PollTurn(ctx, "peer-down:sess-down", "sess-down", "turn_m1"); pollErr == nil || errors.Is(pollErr, schedule.ErrTargetMissing) || rs.DaemonDead {
		t.Fatalf("PollTurn(unreachable configured peer with Roster!=nil) = (%+v, %v), want deferred transport error", rs, pollErr)
	}

	// 4. Local sessionless target with incomplete Roster discovery still defers.
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = newMalformedClaimRoster(t) })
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
		f.startCompletedTurn(ctx, t, daemon, "mut-stale-t1", "turn 1")
		f.cfg.Past.RefreshOne(origID)

		// First StartTurn returns stale-instance AND stops the daemon so the
		// target is cold (still in Past) when the stale-retry path runs.
		f.sources.Add(&staleOnceLocalSource{
			LocalDaemonSource: f.source,
			onStale:           func() { f.stopAndIndexDaemon(origID) },
		})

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
		var startCount, resumeCount atomic.Int32
		f.sources.Add(&scriptedSource{
			id: "peer-stale-cold",
			onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				if startCount.Load() == 0 {
					return stubThreadReadResp("live-1", "sess-rc", params.Ref, "inst-old", appwire.ThreadStatusIdle), nil
				}
				if resumeCount.Load() == 0 {
					return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-rc2", params.Ref, "inst-new", appwire.ThreadStatusClosed), nil
				}
				resp := stubThreadReadResp("live-2", "sess-rc2", params.Ref, "inst-new", appwire.ThreadStatusAwaiting)
				resp.Thread.Evener.AskPending = true
				return resp, nil
			},
			onStart: func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
				if startCount.Add(1) == 1 {
					return appwire.TurnStartResponse{}, appwire.Conflict("thread instance is stale").NotAccepted(params.ClientMutationID)
				}
				if !params.RequireIdle {
					return appwire.TurnStartResponse{}, errors.New("StartTurn retry must carry RequireIdle=true")
				}
				return appwire.TurnStartResponse{}, appwire.TargetBusy("target session is busy").NotAccepted(params.ClientMutationID)
			},
			onResume: func(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
				resumeCount.Add(1)
				resp := stubThreadReadResp("", "sess-rc2", params.Ref, "inst-new", appwire.ThreadStatusAwaiting)
				resp.Thread.Evener.AskPending = true
				return appwire.ThreadResumeResponse{Thread: resp.Thread}, nil
			},
		})

		_, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-stale-cold:sess-rc",
			ExpectedInstanceID: "inst-old",
			ClientMutationID:   "mut-remote-stale",
			Input:              "PROMPT-MUST-NOT-BE-FORWARDED-BEFORE-RESUME",
		})
		if !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("StartTurn(remote cold ask at stale retry) = %v, want ErrTargetBusy", err)
		}
		if got := startCount.Load(); got != 2 {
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
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = hubcore.NewRoster("", nil) })

	// Complete Turn 1 on a real local daemon, then stop it so it lives only in Past.
	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, nil)
	f.spawner.addExistingDaemon(daemon)
	origID := daemon.entry.SessionID
	origRef := daemon.ref
	t1 := f.startCompletedTurn(ctx, t, daemon, "mut-index-err-t1", "completed before exit")
	f.stopAndIndexDaemon(origID)

	// Wire a real Loop with the completed run still marked StatusRunning.
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	h := f.newLoop(t, now)
	h.writeJob("index-err-job", fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "hello"
created_at = "2026-12-07T08:00:00Z"
`, origRef), anchor)
	h.saveJobs(map[string]*schedule.JobState{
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
	})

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

	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick 1 (rebuilding): %v", err)
	}
	js := h.loadJob("index-err-job")
	if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusRunning || len(js.Runs) != 0 || js.FailStreak != 0 {
		t.Fatalf("after TranscriptIndexRebuilding tick: js = %+v, want ActiveRun still running, 0 runs, streak=0", js)
	}

	// 2. Once rebuild completes, next Tick reads saved history and records StatusSucceeded.
	injectErr.Store(nil)
	h.now = h.now.Add(time.Minute)
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick 2 (after rebuild): %v", err)
	}
	js = h.loadJob("index-err-job")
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
	if rs, pollErr := f.adapter.PollTurn(ctx, origRef, origID, t1.TurnID); !errors.Is(pollErr, context.Canceled) || rs.DaemonDead {
		t.Fatalf("PollTurn(ctx.Canceled + TranscriptIndexLocked) = (%+v, %v), want context.Canceled and DaemonDead=false", rs, pollErr)
	}
}

func TestScheduleAdapter_RemoteDeadInterruptPollsSavedOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	savedCases := []struct {
		name       string
		jobID      string
		sessID     string
		instID     string
		turnID     string
		nowOffset  time.Duration
		writeJob   bool
		trigger    func(ctx context.Context, h *scheduleLoopHarness) error
		assertMore func(t *testing.T, js *schedule.JobState)
	}{
		{
			name:      "cold_saved_remote_at_max_run_polls_saved_outcome",
			jobID:     "remote-maxrun",
			sessID:    "sess-mr",
			instID:    "inst-mr",
			turnID:    "turn-mr",
			nowOffset: 2 * time.Hour, // past 1h max_run
			writeJob:  true,
			trigger:   func(ctx context.Context, h *scheduleLoopHarness) error { return h.loop.Tick(ctx) },
			assertMore: func(t *testing.T, js *schedule.JobState) {
				if js.Runs[0].Reason != "" || js.FailStreak != 0 {
					t.Fatalf("remote-maxrun state = %+v, want empty reason and streak=0", js)
				}
			},
		},
		{
			name:      "cold_saved_remote_at_cancel_polls_saved_outcome",
			jobID:     "remote-del",
			sessID:    "sess-del",
			instID:    "inst-del",
			turnID:    "turn-del",
			nowOffset: time.Minute,
			trigger:   func(ctx context.Context, h *scheduleLoopHarness) error { return h.loop.Cancel(ctx, "remote-del") },
		},
	}

	for _, tc := range savedCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduleAdapterFixture(t, nil)
			ref := "peer-maxrun:" + tc.sessID
			var interrupted atomic.Bool
			f.sources.Add(&scriptedSource{
				id: "peer-maxrun",
				onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					if !interrupted.Load() {
						resp := stubThreadReadResp("live-1", tc.sessID, ref, tc.instID, appwire.ThreadStatusActive,
							appwire.Turn{ID: tc.turnID, Status: appwire.TurnStatusInProgress})
						resp.Thread.Evener.ActiveTurnID = tc.turnID
						return resp, nil
					}
					return stubThreadReadResp(appwire.DaemonlessBootGeneration, tc.sessID, ref, tc.instID, appwire.ThreadStatusClosed,
						appwire.Turn{ID: tc.turnID, Status: appwire.TurnStatusCompleted}), nil
				},
				onInterrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
					interrupted.Store(true)
					return appwire.TurnInterruptResponse{}, appwire.SessionUnavailable("thread not found: " + tc.sessID)
				},
			})

			slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
			h := f.newLoop(t, slot.Add(tc.nowOffset))
			if tc.writeJob {
				h.writeJob(tc.jobID, fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "go"
max_run = "1h"
created_at = "2026-12-07T07:00:00Z"
`, ref), time.Time{})
			}
			h.saveJobs(map[string]*schedule.JobState{
				tc.jobID: {
					LastSlot: slot,
					ActiveRun: &schedule.Run{
						RunID:      "run_" + tc.jobID,
						Slot:       slot,
						Status:     schedule.StatusRunning,
						Ref:        ref,
						SessionID:  tc.sessID,
						InstanceID: tc.instID,
						TurnID:     tc.turnID,
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			})

			if err := tc.trigger(ctx, h); err != nil {
				t.Fatalf("trigger: %v", err)
			}
			js := h.loadJob(tc.jobID)
			if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusSucceeded {
				t.Fatalf("%s state = %+v, want succeeded outcome preserved", tc.jobID, js)
			}
			if tc.assertMore != nil {
				tc.assertMore(t, js)
			}
		})
	}

	t.Run("unreachable_remote_defers_and_deleted_remote_returns_target_missing", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.RemoteHosts = []hostreg.Host{{Name: "peer-down"}} })

		// Disconnected configured peer -> raw error (neither ErrTargetMissing nor ErrInterruptConflict).
		if err := f.adapter.Interrupt(ctx, "peer-down:sess-1", "inst-1", "mut-unreach-1"); err == nil || errors.Is(err, schedule.ErrTargetMissing) || errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(disconnected configured peer) = %v, want raw deferrable error", err)
		}

		// Connected peer returning transport error -> raw deferrable error.
		transportErr := errors.New("dial tcp: connection reset")
		f.sources.Add(&scriptedSource{
			id: "peer-down",
			onInterrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				return appwire.TurnInterruptResponse{}, transportErr
			},
		})
		if err := f.adapter.Interrupt(ctx, "peer-down:sess-1", "inst-1", "mut-unreach-2"); !errors.Is(err, transportErr) || errors.Is(err, schedule.ErrTargetMissing) || errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(remote transport error) = %v, want raw transportErr", err)
		}

		// Truly deleted remote target (typed TargetDeleted and ResourceNotFound) -> ErrTargetMissing.
		delErr := appwire.WireError{
			Code:    appwire.CodeInvalidParams,
			Message: "target deleted",
			Data:    appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeTargetDeleted},
		}
		delSrc := &scriptedSource{
			id: "peer-del",
			onInterrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				return appwire.TurnInterruptResponse{}, delErr
			},
		}
		f.sources.Add(delSrc)
		if err := f.adapter.Interrupt(ctx, "peer-del:sess-gone", "inst-gone", "mut-del-1"); !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("Interrupt(remote TargetDeleted) = %v, want ErrTargetMissing", err)
		}
		delSrc.onInterrupt = func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			return appwire.TurnInterruptResponse{}, appwire.ResourceNotFound("session gone")
		}
		if err := f.adapter.Interrupt(ctx, "peer-del:sess-gone", "inst-gone", "mut-del-2"); !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("Interrupt(remote ResourceNotFound) = %v, want ErrTargetMissing", err)
		}
	})
}

func TestScheduleAdapter_SavedFallbackNeverDefeatsBusyGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	t.Run("live_ask_resting_local_transient_read_error_defers_without_answering_ask", func(t *testing.T) {
		prov := newAskOnceProvider("call_busy_ask", "Proceed?")
		f := newScheduleAdapterFixture(t, prov)
		daemon := startAskRestingDaemon(ctx, t, f, "mut-busy-ask-setup")
		targetRef := daemon.ref
		sessionID := daemon.entry.SessionID

		// Index in Past so readCore WOULD fall back to saved history when LiveOnly=false.
		f.cfg.Past.RefreshOne(sessionID)

		// Inject transient live-read error while daemon is LIVE and resting on ask_user.
		faultSrc := &faultReadSource{LocalDaemonSource: f.source}
		faultSrc.setReadErr(appwire.SessionUnavailable("local daemon unavailable: connection reset"))
		f.sources.Add(faultSrc)

		if tgt, readErr := f.adapter.ReadTarget(ctx, targetRef); readErr == nil {
			t.Fatalf("ReadTarget(live ask + transient read err) = (%+v, nil), want error (must not serve saved fallback as idle)", tgt)
		}

		// Full Loop tick must defer without sending input into the ask.
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		h := f.newLoop(t, slot.Add(time.Minute))
		h.writeJob("busy-ask-job", fmt.Sprintf(`
cron = "0 8 * * *"
timezone = "UTC"
session = %q
prompt = "SCHEDULED-PROMPT-MUST-NOT-ANSWER-ASK"
created_at = "2026-12-07T07:00:00Z"
`, targetRef), slot.Add(-time.Hour))
		if err := h.loop.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if got := prov.callCount(); got != 1 {
			t.Fatalf("provider calls = %d, want 1 (scheduled prompt must not answer ask_user)", got)
		}
		if !daemon.currentSession().HasPendingAsk() {
			t.Fatal("pending ask_user was answered despite transient live read error")
		}
		if js := h.loadJob("busy-ask-job"); js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusClaimed {
			t.Fatalf("busy-ask-job state = %+v, want deferred StatusClaimed", js)
		}
	})

	t.Run("remote_post_resume_daemonless_fallback_refuses_to_send_input", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		var startCount atomic.Int32
		f.sources.Add(&scriptedSource{
			id: "peer-clean-exit",
			onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-pr", params.Ref, "inst-pr", appwire.ThreadStatusNotLoaded), nil
			},
			onResume: func(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
				resp := stubThreadReadResp("", "sess-pr", params.Ref, "inst-pr", appwire.ThreadStatusNotLoaded)
				return appwire.ThreadResumeResponse{Thread: resp.Thread}, nil
			},
			onStart: func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
				startCount.Add(1)
				if !params.RequireIdle {
					return appwire.TurnStartResponse{}, errors.New("StartTurn must carry RequireIdle=true")
				}
				// Simulate a remote peer whose daemon exited cleanly during RequireIdle start:
				// bare isDeadSessionError must stay retryable (NOT ErrTargetMissing).
				return appwire.TurnStartResponse{}, appwire.SessionUnavailable("thread not found: sess-pr")
			},
		})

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
		if got := startCount.Load(); got != 1 {
			t.Fatalf("StartTurn calls = %d, want 1", got)
		}
	})

	t.Run("genuinely_cold_local_idle_target_still_resumes_and_delivers", func(t *testing.T) {
		prov := &scheduleScriptedProvider{}
		f := newScheduleAdapterFixture(t, prov)
		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
		f.spawner.addExistingDaemon(daemon)
		targetRef := daemon.ref
		f.stopAndIndexDaemon(daemon.entry.SessionID)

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
	f.applyCfg(func(cfg *hubcore.WebConfig) {
		cfg.StateDir = ""
		cfg.Roster = newUnconfirmedClaimRoster(t, 1007)
	})

	// 1. Unconfirmed roster scan + no Past entry -> ReadTarget must defer (error),
	// never returning Exists:false.
	if tgt, err := f.adapter.ReadTarget(ctx, ref); err == nil {
		t.Fatalf("ReadTarget(unconfirmed roster, no Past) = (%+v, nil), want deferrable error", tgt)
	}

	// End-to-end: a sticky job must NOT recreate or abandon TargetSession on a roster blip.
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	anchor := slot.Add(-time.Hour)
	h := f.newLoop(t, slot.Add(time.Minute))
	h.writeJob("unconfirmed-sticky", `
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "go"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
	h.saveJobs(map[string]*schedule.JobState{
		"unconfirmed-sticky": {LastSlot: anchor, TargetSession: ref},
	})
	if err := h.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(sticky with unconfirmed roster): %v", err)
	}
	if js := h.loadJob("unconfirmed-sticky"); js == nil || js.TargetSession != ref || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusClaimed || js.ActiveRun.TargetRecreated {
		t.Fatalf("unconfirmed-sticky after unconfirmed roster blip = %+v, want TargetSession=%q and deferred StatusClaimed without recreation", js, ref)
	}

	// 2. Roster-confirmed absence + no Past entry -> Exists: false, nil err.
	f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.Roster = hubcore.NewRoster("", nil) })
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
	turns := []appwire.Turn{{ID: "turn-newest", Status: appwire.TurnStatusCompleted}}
	if params.ItemsView == appwire.ItemsViewOutline {
		s.sawOutlineView.Store(true)
		s.sawOutlineLimit.Store(int32(params.ItemLimit))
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
	// Legacy full view: only newest 40-item page is returned, older pages behind cursor.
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

		rs, err := f.adapter.PollTurn(ctx, "peer-deep-live:sess-deep", "sess-deep", "turn-still-active")
		if err != nil || rs.Status != schedule.StatusRunning || rs.DaemonDead {
			t.Fatalf("PollTurn(active turn) = (%+v, %v), want StatusRunning, DaemonDead=false", rs, err)
		}
		if got := src.listCalls.Load(); got != 0 {
			t.Fatalf("ListTurns calls for active turn = %d, want 0", got)
		}

		// Past max_run, Loop interrupts the genuinely active turn.
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		h := f.newLoop(t, slot.Add(2*time.Hour))
		h.writeJob("deep-live-job", `
cron = "0 8 * * *"
timezone = "UTC"
session = "peer-deep-live:sess-deep"
prompt = "go"
max_run = "1h"
created_at = "2026-12-07T07:00:00Z"
`, time.Time{})
		h.saveJobs(map[string]*schedule.JobState{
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
		})
		if err := h.loop.Tick(ctx); err != nil {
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
	f.stopAndIndexDaemon(sessionID)

	// Stale roster starts empty (appears absent during LiveOnly:true probe).
	// During the LiveOnly:false re-read's roster refresh, a malformed claim
	// appears (OwnershipError != nil, so absence is now unconfirmed while
	// readCore still serves the saved cold projection via isDaemonDiscoveryError).
	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, nil).SetProcessAlive(func(int) bool { return true })
	roster.Refresh()
	f.applyCfg(func(cfg *hubcore.WebConfig) {
		cfg.StateDir = ""
		cfg.Roster = roster
	})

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
		prov := newAskOnceProvider("call_local_live_ask", "Approve?")
		f := newScheduleAdapterFixture(t, prov)
		daemon := startAskRestingDaemon(ctx, t, f, "mut-local-live-setup")
		targetRef := daemon.ref
		instID := daemon.entry.InstanceID

		// Simulate a stale/idle-looking loop ReadTarget calling StartTurn directly
		// with the valid live InstanceID: StartTurn must re-verify live state and
		// refuse with ErrTargetBusy without delivering input into the ask.
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: instID,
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
		if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                targetRef,
			ExpectedInstanceID: instID,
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

	f := newScheduleAdapterFixture(t, nil)
	attachStubRemoteHub(t, f, "peer-facts", func(srv *appserver.Server) {
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			if olderPeer {
				return appwire.ThreadHistoryReadResponse{}, appwire.MethodNotFound(appwire.MethodThreadHistoryRead)
			}
			return reply, nil
		})
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			return reply.ThreadReadResponse, nil
		})
	})

	const ref = "peer-facts:sess-facts"

	cases := []struct {
		name      string
		reply     appwire.ThreadHistoryReadResponse
		olderPeer bool
		check     func(t *testing.T, rs schedule.RunStatus, err error)
	}{
		{
			name: "live_read_failed_non_terminal_defers",
			reply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-facts", "local:sess-facts", "inst-facts", appwire.ThreadStatusNotLoaded,
					appwire.Turn{ID: "turn-facts", Status: appwire.TurnStatusInProgress}),
				"saved-index", "live-read-failed",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || rs.DaemonDead || rs.Status == schedule.StatusInterrupted {
					t.Fatalf("PollTurn = (%+v, %v), want retryable error (defer)", rs, err)
				}
			},
		},
		{
			name: "live_read_failed_terminal_saved_settles",
			reply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-facts", "local:sess-facts", "inst-facts", appwire.ThreadStatusNotLoaded,
					appwire.Turn{ID: "turn-facts", Status: appwire.TurnStatusCompleted}),
				"saved-index", "live-read-failed",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err != nil || rs.Status != schedule.StatusSucceeded {
					t.Fatalf("PollTurn = (%+v, %v), want StatusSucceeded", rs, err)
				}
			},
		},
		{
			name: "sessionless_restart_required_defers",
			reply: stubHistoryResp(
				stubThreadReadResp("", "sess-facts", "local:sess-facts", "", appwire.ThreadStatusRestartRequired),
				"live-daemon", "",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || rs.DaemonDead || rs.Status == schedule.StatusInterrupted {
					t.Fatalf("PollTurn = (%+v, %v), want retryable error (defer)", rs, err)
				}
			},
		},
		{
			name: "confirmed_archived_settles_daemon_dead",
			reply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-facts", "local:sess-facts", "", appwire.ThreadStatusNotLoaded),
				"saved-index", "",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err != nil || !rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want DaemonDead=true, nil err", rs, err)
				}
			},
		},
		{
			name:      "older_peer_daemonless_non_terminal_defers",
			olderPeer: true,
			reply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-facts", "local:sess-facts", "", appwire.ThreadStatusNotLoaded),
				"saved-index", "",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want retryable error (defer)", rs, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			reply = tc.reply
			olderPeer = tc.olderPeer
			mu.Unlock()
			rs, err := f.adapter.PollTurn(ctx, ref, "sess-facts", "turn-facts")
			tc.check(t, rs, err)
		})
	}
}

func TestScheduleAdapter_StartTurnRefusesResumeRequiredFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	newRemoteResumeSource := func(id string, resumeRequired bool) (*scriptedSource, *atomic.Int32, *atomic.Int32) {
		var resumeCount, startCount atomic.Int32
		src := &scriptedSource{
			id: id,
			onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				if resumeCount.Load() > 0 {
					return stubThreadReadResp("live-resumed", "sess-fs", params.Ref, "inst-live-resumed", appwire.ThreadStatusIdle), nil
				}
				resp := stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-fs", params.Ref, "sess-fs", appwire.ThreadStatusNotLoaded)
				resp.Thread.Evener.ResumeRequired = resumeRequired
				return resp, nil
			},
			onResume: func(_ context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
				resumeCount.Add(1)
				resp := stubThreadReadResp("", "sess-fs", params.Ref, "inst-live-resumed", appwire.ThreadStatusIdle)
				return appwire.ThreadResumeResponse{Thread: resp.Thread}, nil
			},
			onStart: func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
				startCount.Add(1)
				if !params.RequireIdle {
					return appwire.TurnStartResponse{}, errors.New("StartTurn must carry RequireIdle=true")
				}
				if resumeRequired {
					return appwire.TurnStartResponse{}, appwire.Unavailable("session recovery requires a fresh explicit thread/resume request")
				}
				return appwire.TurnStartResponse{
					Turn:    appwire.Turn{ID: "turn-after-resume", Status: appwire.TurnStatusInProgress},
					Receipt: appwire.MutationReceipt{ThreadID: "sess-fs", InstanceID: "inst-live-resumed", TurnID: "turn-after-resume", ClientMutationID: params.ClientMutationID},
				}, nil
			},
		}
		return src, &resumeCount, &startCount
	}

	t.Run("remote_force_stopped_surfaces_ResumeRequired_on_ReadTarget_and_refuses_StartTurn", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc, resumeCount, _ := newRemoteResumeSource("peer-fs-fence", true)
		f.sources.Add(remoteSrc)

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
		if got := resumeCount.Load(); got != 0 {
			t.Fatalf("ResumeThread calls on force-stopped remote = %d, want 0", got)
		}
	})

	t.Run("ordinary_cold_remote_without_fence_still_starts_with_RequireIdle", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		remoteSrc, _, startCount := newRemoteResumeSource("peer-fs-ok", false)
		f.sources.Add(remoteSrc)

		res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-fs-ok:sess-fs",
			ExpectedInstanceID: "sess-fs",
			ClientMutationID:   "mut-remote-fs-ok",
			Input:              "ordinary cold prompt",
		})
		if err != nil || res.TurnID != "turn-after-resume" {
			t.Fatalf("StartTurn(ordinary cold remote) = (%+v, %v), want turn-after-resume", res, err)
		}
		if got := startCount.Load(); got != 1 {
			t.Fatalf("StartTurn calls = %d, want 1", got)
		}
	})

	t.Run("local_force_stopped_refused_with_ErrLaunchRejected_before_resume", func(t *testing.T) {
		prov := &scheduleScriptedProvider{}
		f := newScheduleAdapterFixture(t, prov)
		locks := hubcore.NewResumeLocks()
		f.applyCfg(func(cfg *hubcore.WebConfig) { cfg.ResumeLocks = locks })

		daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
		f.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID
		targetRef := daemon.ref
		f.stopAndIndexDaemon(sessID)
		forceStopSession(t, locks, sessID)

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

func TestScheduleAdapter_RemoteStartTurnHonorsForceStopFenceAndNoFoldedResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	t.Run("remote_force_stop_in_RTT_window_is_not_cleared_by_resume_or_turn_start", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{}
		h := newTwoHubRemoteFixture(t, remoteProv)
		daemon := newScheduleTestDaemon(t, h.remote.stateDir, h.remote.workDir, true, remoteProv)
		h.remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID
		h.remote.stopAndIndexDaemon(sessID)
		forceStopSession(t, h.locks, sessID)

		remoteSrc := h.attach(t, "peer-fs")
		remoteRef := "peer-fs:" + sessID

		// 1a. Remote automatic resume must NOT clear the remote hub's Force-Stop fence.
		if _, err := remoteSrc.ResumeThread(ctx, appwire.ThreadResumeParams{Ref: remoteRef, Automatic: true}); !errors.Is(classifyScheduleStartTurnError(h.controller.cfg, remoteRef, err), schedule.ErrLaunchRejected) {
			t.Fatalf("remote automatic ResumeThread(force-stopped) = %v, want ErrLaunchRejected", err)
		}
		if !h.locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared by automatic ResumeThread")
		}

		// 1b. Simulate Force-Stop landing in the RTT window right before StartTurn:
		// the forwarded RequireIdle turn/start must refuse with ErrLaunchRejected without clearing the fence.
		if _, err := h.controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                remoteRef,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-fs",
			Input:              "MUST-NOT-CLEAR-FORCE-STOP",
		}); !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("remote StartTurn(force-stopped) = %v, want ErrLaunchRejected", err)
		}
		if !h.locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared by schedule StartTurn")
		}
		if got := remoteProv.callCount(); got != 0 {
			t.Fatalf("remote provider calls = %d, want 0", got)
		}

		// 1c. Interactive explicit user resume (no Automatic flag) still clears the fence and succeeds.
		if _, err := remoteSrc.ResumeThread(ctx, appwire.ThreadResumeParams{Ref: remoteRef}); err != nil {
			t.Fatalf("interactive user ResumeThread: %v", err)
		}
		if h.locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("interactive user ResumeThread did not clear ResumeRequired fence")
		}
	})

	t.Run("remote_cold_ask_in_RTT_window_never_folds_resume_with_input", func(t *testing.T) {
		remoteProv := newAskOnceProvider("call_remote_cold_ask", "Ship to prod?")
		h := newTwoHubRemoteFixture(t, remoteProv)
		daemon := startAskRestingDaemon(ctx, t, h.remote, "mut-remote-cold-ask-setup")
		sessID := daemon.entry.SessionID
		h.remote.stopAndIndexDaemon(sessID)
		h.attach(t, "peer-ask")
		remoteRef := "peer-ask:" + sessID

		// Simulate the daemon going cold in the RTT window right before StartTurn:
		// remote hub must auto-resume without delivering Input into ask_user and reject with ErrTargetBusy.
		if _, err := h.controller.adapter.StartTurn(ctx, schedule.TurnInput{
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
		return stubThreadReadResp("live-pre-rtt", s.syntheticSessID, s.syntheticLiveRef, s.syntheticSessID, appwire.ThreadStatusIdle), nil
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

	t.Run("idle_exit_in_RTT_window_resumes_and_starts", func(t *testing.T) {
		remoteProv := &scheduleScriptedProvider{}
		h := newTwoHubRemoteFixture(t, remoteProv)
		daemon := newScheduleTestDaemon(t, h.remote.stateDir, h.remote.workDir, true, remoteProv)
		h.remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID

		remoteSrc := h.attach(t, "peer-rtt-idle")
		h.controller.sources.Add(&rttTransitionRemoteSource{
			Source:      remoteSrc,
			onFirstRead: func() { h.remote.stopAndIndexDaemon(sessID) },
		})

		res, err := h.controller.adapter.StartTurn(ctx, schedule.TurnInput{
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
		h := newTwoHubRemoteFixture(t, remoteProv)
		daemon := newScheduleTestDaemon(t, h.remote.stateDir, h.remote.workDir, true, remoteProv)
		h.remote.spawner.addExistingDaemon(daemon)
		sessID := daemon.entry.SessionID

		remoteSrc := h.attach(t, "peer-rtt-fs")
		h.controller.sources.Add(&rttTransitionRemoteSource{
			Source: remoteSrc,
			onFirstRead: func() {
				h.remote.stopAndIndexDaemon(sessID)
				forceStopSession(t, h.locks, sessID)
			},
		})

		_, err := h.controller.adapter.StartTurn(ctx, schedule.TurnInput{
			Ref:                "peer-rtt-fs:" + sessID,
			ExpectedInstanceID: sessID,
			ClientMutationID:   "mut-remote-rtt-fs",
			Input:              "MUST-NOT-CLEAR-FORCE-STOP",
		})
		if !errors.Is(err, schedule.ErrLaunchRejected) {
			t.Fatalf("StartTurn(remote RTT force-stop) = %v, want ErrLaunchRejected", err)
		}
		if !h.locks.RecoveryState(sessID).ResumeRequired {
			t.Fatal("remote Force-Stop ResumeRequired fence was cleared during RTT-window recovery")
		}
	})

	t.Run("ask_user_cold_exit_in_RTT_window_returns_ErrTargetBusy_without_answering", func(t *testing.T) {
		remoteProv := newAskOnceProvider("call_remote_rtt_ask", "Deploy now?")
		h := newTwoHubRemoteFixture(t, remoteProv)
		daemon := startAskRestingDaemon(ctx, t, h.remote, "mut-remote-rtt-ask-setup")
		sessID := daemon.entry.SessionID
		h.remote.stopAndIndexDaemon(sessID)

		remoteSrc := h.attach(t, "peer-rtt-ask")
		remoteRef := "peer-rtt-ask:" + sessID
		h.controller.sources.Add(&rttTransitionRemoteSource{
			Source:           remoteSrc,
			syntheticLiveRef: remoteRef,
			syntheticSessID:  sessID,
		})

		_, err := h.controller.adapter.StartTurn(ctx, schedule.TurnInput{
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

	f := newScheduleAdapterFixture(t, nil)
	attachStubRemoteHub(t, f, "peer-post-clear", func(srv *appserver.Server) {
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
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
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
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
	})

	const ref = "peer-post-clear:sess-s1"

	// Primary read returns an unconfirmed live-read-failed fallback carrying the
	// pre-clear session S1 while the run belongs to replacement session S2.
	refReply = stubHistoryResp(
		stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-s1", "local:sess-s1", "", appwire.ThreadStatusNotLoaded),
		"saved-index", "live-read-failed",
	)

	liveS2 := stubThreadReadResp("live-s2", "sess-s2", "local:sess-s2", "inst-s2", appwire.ThreadStatusActive,
		appwire.Turn{ID: "turn-s2", Status: appwire.TurnStatusInProgress})
	liveS2.Thread.Evener.ActiveTurnID = "turn-s2"

	cases := []struct {
		name     string
		altReply appwire.ThreadHistoryReadResponse
		altErr   error
		check    func(t *testing.T, rs schedule.RunStatus, err error)
	}{
		{
			name:     "live_alt_S2_reports_running",
			altReply: stubHistoryResp(liveS2, "live-daemon", ""),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err != nil || rs.Status != schedule.StatusRunning || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want StatusRunning DaemonDead=false", rs, err)
				}
				if !altUsedHistoryRead.Load() {
					t.Fatal("alt read did not request ServingFacts via MethodThreadHistoryRead")
				}
			},
		},
		{
			name: "unconfirmed_alt_defers",
			altReply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-s2", "local:sess-s2", "", appwire.ThreadStatusNotLoaded),
				"saved-index", "live-read-failed",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want retryable error (defer)", rs, err)
				}
			},
		},
		{
			name:   "transient_alt_err_defers",
			altErr: appwire.Unavailable("temporary peer error"),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want error (defer)", rs, err)
				}
			},
		},
		{
			name: "terminal_alt_settles_succeeded",
			altReply: stubHistoryResp(
				stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-s2", "local:sess-s2", "", appwire.ThreadStatusNotLoaded,
					appwire.Turn{ID: "turn-s2", Status: appwire.TurnStatusCompleted}),
				"saved-index", "live-read-failed",
			),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err != nil || rs.Status != schedule.StatusSucceeded {
					t.Fatalf("PollTurn = (%+v, %v), want StatusSucceeded", rs, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			altReply = tc.altReply
			altErr = tc.altErr
			mu.Unlock()
			rs, err := f.adapter.PollTurn(ctx, ref, "sess-s2", "turn-s2")
			tc.check(t, rs, err)
		})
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

	f := newScheduleAdapterFixture(t, nil)
	attachStubRemoteHub(t, f, "peer-older", func(srv *appserver.Server) {
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
			return appwire.ThreadHistoryReadResponse{}, appwire.MethodNotFound(appwire.MethodThreadHistoryRead)
		})
		appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			return reply, nil
		})
	})
	const ref = "peer-older:sess-older"

	cases := []struct {
		name   string
		turnID string
		reply  appwire.ThreadReadResponse
		check  func(t *testing.T, rs schedule.RunStatus, err error)
	}{
		{
			name:   "live_idle_absent_turn_settles_interrupted",
			turnID: "turn-past-cap",
			reply:  stubThreadReadResp("live-4", "sess-older", "local:sess-older", "", appwire.ThreadStatusIdle),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err != nil || rs.Status != schedule.StatusInterrupted || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want StatusInterrupted, DaemonDead=false, nil err", rs, err)
				}
			},
		},
		{
			name:   "cold_non_terminal_returns_ErrLivenessUnconfirmed",
			turnID: "turn-crashed",
			reply:  stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-older", "local:sess-older", "", appwire.ThreadStatusNotLoaded),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if !errors.Is(err, schedule.ErrLivenessUnconfirmed) || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want ErrLivenessUnconfirmed, DaemonDead=false", rs, err)
				}
			},
		},
		{
			name:   "restart_required_defers_without_ErrLivenessUnconfirmed",
			turnID: "turn-rr",
			reply:  stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-older", "local:sess-older", "", appwire.ThreadStatusRestartRequired),
			check: func(t *testing.T, rs schedule.RunStatus, err error) {
				if err == nil || errors.Is(err, schedule.ErrLivenessUnconfirmed) || rs.DaemonDead {
					t.Fatalf("PollTurn = (%+v, %v), want plain transient defer (not ErrLivenessUnconfirmed)", rs, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			reply = tc.reply
			mu.Unlock()
			rs, err := f.adapter.PollTurn(ctx, ref, "sess-older", tc.turnID)
			tc.check(t, rs, err)
		})
	}
}

func TestScheduleAdapter_LookupTurnLocalDeadSessionGatesOnRosterAndPostClearAltErrDefers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("local_LookupTurn_defers_when_roster_unconfirmed", func(t *testing.T) {
		const sessionID = "02wMz5Txv5aIxgf9yVdd9L"
		const ref = "local:" + sessionID

		f := newScheduleAdapterFixture(t, nil)
		f.applyCfg(func(cfg *hubcore.WebConfig) {
			cfg.StateDir = ""
			cfg.Roster = newUnconfirmedClaimRoster(t, 1009)
		})

		_, found, err := f.adapter.LookupTurn(ctx, ref, "mut-unconfirmed")
		if err == nil || found || errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("LookupTurn(unconfirmed roster) = (found=%v, err=%v), want deferred non-TargetMissing error", found, err)
		}
	})

	t.Run("remote_post_clear_transient_altErr_defers_instead_of_DaemonDead", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		attachStubRemoteHub(t, f, "peer-alt", func(srv *appserver.Server) {
			appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
				if params.ThreadID == "sess-orig" {
					return appwire.ThreadHistoryReadResponse{}, appwire.Unavailable("transient saved-history read failure")
				}
				// Replacement session S2 is confirmed live, so liveResp is confirmed while S1 alt read fails transiently.
				return stubHistoryResp(
					stubThreadReadResp("live-replacement", "sess-repl", "local:sess-orig", "sess-repl", appwire.ThreadStatusIdle),
					"live", "",
				), nil
			})
		})

		rs, err := f.adapter.PollTurn(ctx, "peer-alt:sess-orig", "sess-orig", "turn-orig")
		if err == nil || rs.DaemonDead || errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("PollTurn(remote post-clear transient altErr) = (%+v, %v), want deferred error with DaemonDead=false", rs, err)
		}
	})
}

func TestScheduleAdapter_RemoteDeletionMissingPostClearPagingAndACPUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("hubMutationStatus_enforces_deletion_fence", func(t *testing.T) {
		const sessionID = "02wMz5Txv5aIxgf9yVdd9M"
		const ref = "local:" + sessionID

		f := newScheduleAdapterFixture(t, nil)
		deletions, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewDeletionStore: %v", err)
		}
		if _, err := deletions.Begin("deleted-proj-0123456789", []hubcore.DeletionTarget{{Ref: ref, ThreadID: sessionID}}); err != nil {
			t.Fatalf("deletions.Begin: %v", err)
		}
		f.applyCfg(func(cfg *hubcore.WebConfig) {
			cfg.DeletionStore = deletions
		})

		_, err = hubMutationStatus(ctx, f.cfg, f.sources, appwire.MutationStatusParams{
			Ref:               ref,
			ClientMutationIDs: []string{"mut-deleted-1"},
		})
		if !isTargetDeletedError(err) {
			t.Fatalf("hubMutationStatus(deleted target) = %v, want ErrorTargetDeleted", err)
		}
	})

	t.Run("remote_LookupTurn_maps_dead_session_error_to_ErrTargetMissing", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		attachStubRemoteHub(t, f, "peer-miss", func(srv *appserver.Server) {
			appserver.HandleTyped(srv.Router(), appwire.MethodEvenerMutationStatus, func(_ context.Context, _ appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
				return appwire.MutationStatusResponse{}, appwire.SessionUnavailable(threadNotFoundMessagePrefix + "sess-gone")
			})
		})

		_, found, err := f.adapter.LookupTurn(ctx, "peer-miss:sess-gone", "mut-missing")
		if found || !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("LookupTurn(remote dead session) = (found=%v, err=%v), want found=false, ErrTargetMissing", found, err)
		}
	})

	t.Run("remote_post_clear_PollTurn_paginates_older_pages_with_outline_and_bare_thread_id", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		var sawAltOutline bool
		var sawListBareThread bool
		remoteSrv := appserver.NewServer(appserver.ServerConfig{
			ServerName: "peer-page",
			Version:    "test",
			SourceID:   "local",
			Features:   appwire.FeatureSet{HistoryOutlineV1: true},
		})
		t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
		appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
			if params.ThreadID == "sess-orig" {
				if params.Ref != "" {
					t.Errorf("alt ReadThread Ref = %q, want empty", params.Ref)
				}
				if params.ItemsView == appwire.ItemsViewOutline {
					sawAltOutline = true
				}
				resp := stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-orig", "local:sess-orig", "sess-orig", appwire.ThreadStatusClosed)
				resp.OlderCursor = "alt-page-2"
				return stubHistoryResp(resp, "saved", ""), nil
			}
			return stubHistoryResp(
				stubThreadReadResp("live-repl", "sess-repl", "local:sess-orig", "sess-repl", appwire.ThreadStatusIdle),
				"live", "",
			), nil
		})
		appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadTurnsList, func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
			if params.Ref == "" && params.ThreadID == "sess-orig" && params.Cursor == "alt-page-2" {
				sawListBareThread = true
			}
			return appwire.ThreadTurnsListResponse{
				Data: []appwire.Turn{{ID: "turn-old", Status: appwire.TurnStatusCompleted}},
			}, nil
		})
		attachRemoteAppServer(t, f, "peer-page", remoteSrv)

		rs, err := f.adapter.PollTurn(ctx, "peer-page:sess-orig", "sess-orig", "turn-old")
		if err != nil || rs.Status != schedule.StatusSucceeded || !rs.DaemonDead {
			t.Fatalf("PollTurn(remote post-clear paged) = (%+v, %v), want StatusSucceeded + DaemonDead=true", rs, err)
		}
		if !sawAltOutline {
			t.Fatal("alt ReadThread did not request ItemsViewOutline")
		}
		if !sawListBareThread {
			t.Fatal("alt ListTurns did not paginate with empty Ref and bare ThreadID")
		}
	})

	t.Run("remote_post_clear_PollTurn_treats_dead_alt_as_absent_when_confirmed", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		attachStubRemoteHub(t, f, "peer-dead-alt", func(srv *appserver.Server) {
			appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
				if params.ThreadID == "sess-orig" {
					return appwire.ThreadHistoryReadResponse{}, appwire.SessionUnavailable(threadNotFoundMessagePrefix + "sess-orig")
				}
				return stubHistoryResp(
					stubThreadReadResp("live-repl", "sess-repl", "local:sess-orig", "sess-repl", appwire.ThreadStatusIdle),
					"live", "",
				), nil
			})
		})

		rs, err := f.adapter.PollTurn(ctx, "peer-dead-alt:sess-orig", "sess-orig", "turn-orig")
		if err != nil || !rs.DaemonDead || rs.Status != "" {
			t.Fatalf("PollTurn(remote post-clear dead alt) = (%+v, %v), want DaemonDead=true, empty Status, nil err", rs, err)
		}
	})

	t.Run("StartTurn_maps_unavailable_ACP_harness_to_ErrLaunchRejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "not_accepted_acp_unavailable",
				err:  appwire.Unavailable("the ACP harness is unavailable; saved history is readable").NotAccepted("mut-acp-1"),
			},
			{
				name: "legacy_bare_acp_unavailable",
				err:  appwire.Unavailable("the ACP harness is unavailable; saved history is readable"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := classifyScheduleStartTurnError(hubcore.WebConfig{}, "local:sess-acp", tc.err)
				if !errors.Is(got, schedule.ErrLaunchRejected) {
					t.Fatalf("classifyScheduleStartTurnError(%s) = %v, want ErrLaunchRejected", tc.name, got)
				}
			})
		}
	})
}

func TestScheduleAdapter_RemoteServingFactsColdPostClearAndTargetedTurnWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	t.Run("remote_ReadTarget_rejects_live_read_fallback_and_restart_required", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			resp    appwire.ThreadHistoryReadResponse
			wantErr bool
		}{
			{
				name: "live_read_failed_fallback",
				resp: stubHistoryResp(
					stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-r1", "local:sess-r1", "sess-r1", appwire.ThreadStatusNotLoaded),
					"saved-index", "live-read-failed",
				),
				wantErr: true,
			},
			{
				name: "restart_required",
				resp: stubHistoryResp(
					stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-r1", "local:sess-r1", "sess-r1", appwire.ThreadStatusRestartRequired),
					"saved-index", "",
				),
				wantErr: true,
			},
			{
				name: "clean_archived_saved_succeeds",
				resp: stubHistoryResp(
					stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-r1", "local:sess-r1", "sess-r1", appwire.ThreadStatusNotLoaded),
					"saved-index", "",
				),
				wantErr: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newScheduleAdapterFixture(t, nil)
				attachStubRemoteHub(t, f, "peer-sf", func(srv *appserver.Server) {
					appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
						return appwire.ThreadReadResponse{Thread: tc.resp.Thread, BootGeneration: tc.resp.BootGeneration}, nil
					})
					appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
						return tc.resp, nil
					})
				})

				target, err := f.adapter.ReadTarget(ctx, "peer-sf:sess-r1")
				if tc.wantErr {
					if err == nil {
						t.Fatalf("ReadTarget(%s) = (%+v, nil), want retryable error", tc.name, target)
					}
					return
				}
				if err != nil || !target.Exists {
					t.Fatalf("ReadTarget(%s) = (%+v, %v), want Exists=true, nil err", tc.name, target, err)
				}
			})
		}
	})

	t.Run("cold_local_post_clear_unindexed_S1_resolves_S2_in_ReadTarget_and_RequireIdle", func(t *testing.T) {
		const origID = "02wMz5Txv1C3Hut0M8GCeD"
		const replID = "02wMz5Txv1C3Hut0M8GCeE"
		root := t.TempDir()
		stateDir := filepath.Join(root, "projects", "project-clear-0000000001")
		// Only replacement S2 is indexed in Past; pre-clear S1 had no turns.
		writeColdMutationSession(t, stateDir, replID, "cm_repl_1")
		locks := hubcore.NewResumeLocks()
		recordResumeRedirect(t, locks, origID, replID)

		f := newScheduleAdapterFixture(t, nil)
		f.applyCfg(func(cfg *hubcore.WebConfig) {
			cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
			cfg.ResumeLocks = locks
		})

		target, err := f.adapter.ReadTarget(ctx, "local:"+origID)
		if err != nil {
			t.Fatalf("ReadTarget(cold post-clear S1->S2): %v", err)
		}
		if !target.Exists {
			t.Fatal("ReadTarget(cold post-clear S1->S2).Exists = false, want true via S2 redirect")
		}

		missing, missingErr := requireIdleMissingTargetError(ctx, f.cfg, appwire.TurnStartParams{
			Ref:         "local:" + origID,
			RequireIdle: true,
		}, appwire.SessionUnavailable(threadNotFoundMessagePrefix+origID))
		if missing || missingErr != nil {
			t.Fatalf("requireIdleMissingTargetError(cold post-clear S1->S2) = (%v, %v), want (false, nil)", missing, missingErr)
		}
	})

	t.Run("PollTurn_uses_targeted_TurnWindow_after_20_page_cap_instead_of_fabricating_interrupted", func(t *testing.T) {
		f := newScheduleAdapterFixture(t, nil)
		var sawWindowLookup bool
		attachStubRemoteHub(t, f, "peer-deep", func(srv *appserver.Server) {
			appserver.HandleTyped(srv.Router(), appwire.MethodThreadHistoryRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
				resp := stubThreadReadResp("live-deep", "sess-deep", "local:sess-deep", "sess-deep", appwire.ThreadStatusIdle)
				resp.OlderCursor = "page-1"
				return stubHistoryResp(resp, "live", ""), nil
			})
			appserver.HandleTyped(srv.Router(), appwire.MethodThreadTurnsList, func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
				if params.TurnWindow != nil && params.TurnWindow.Turn == "turn-ancient" {
					sawWindowLookup = true
					return appwire.ThreadTurnsListResponse{
						Data: []appwire.Turn{{ID: "turn-ancient", Status: appwire.TurnStatusCompleted}},
					}, nil
				}
				// Keep advancing past maxSavedTurnPollPages without containing turn-ancient.
				return appwire.ThreadTurnsListResponse{
					Data:       []appwire.Turn{{ID: "turn-other-" + params.Cursor, Status: appwire.TurnStatusCompleted}},
					NextCursor: params.Cursor + "-next",
				}, nil
			})
		})

		rs, err := f.adapter.PollTurn(ctx, "peer-deep:sess-deep", "sess-deep", "turn-ancient")
		if err != nil || rs.Status != schedule.StatusSucceeded {
			t.Fatalf("PollTurn(beyond 20 pages) = (%+v, %v), want StatusSucceeded via TurnWindow", rs, err)
		}
		if !sawWindowLookup {
			t.Fatal("PollTurn did not issue targeted TurnWindow lookup after hitting page cap")
		}
	})
}
