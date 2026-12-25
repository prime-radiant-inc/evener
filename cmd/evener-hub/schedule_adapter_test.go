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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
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
		return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
	}
	return fn(ctx, idx, req)
}

func (p *scheduleScriptedProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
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

func (s *scheduleDaemonEnvelopeSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.current().ClientMutationProjectionSnapshot()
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
	t          *testing.T
	ref        string
	stateDir   string
	workDir    string
	provider   *scheduleScriptedProvider
	daemon     *daemonserver.Server
	httpSrv    *httptest.Server
	envelope   *scheduleDaemonEnvelopeSource
	entry      rendezvous.Entry
	startCalls atomic.Int32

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
	return wrapScheduleTestDaemon(t, stateDir, workDir, prov, newScheduleTestSession(t, stateDir, workDir, "", nonInteractive, prov))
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
	daemon.SetState("idle")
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
	td.bridgeEvents(sess)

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
			resp, err := td.currentSession().AcceptClientMutationStartAs(params, actor)
			if err == nil {
				td.signalWake()
			}
			return resp, err
		},
		Interrupt: func(waitCtx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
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

func newScheduleTestSession(t *testing.T, stateDir, workDir, sessionID string, nonInteractive bool, prov *scheduleScriptedProvider) *agent.Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(prov)
	sess, err := agent.NewSession(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		agent.SessionConfig{
			SessionID:      sessionID,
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
				d.daemon.SetProcessing(false)
				d.daemon.SetState("idle")
				d.daemon.RefreshThreadEnvelope()
				// Publish the idle projection before the runner-done barrier
				// opens, matching production: an interrupt's wait must not
				// acknowledge until the daemon can answer as idle.
				close(done)
				d.mu.Lock()
				d.cancelTurn = nil
				d.turnDone = nil
				d.mu.Unlock()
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
	d.currentSession().Close()
	next := newScheduleTestSession(t, d.stateDir, d.workDir, "", false, d.provider)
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
	d.bridgeEvents(next)
	d.entry.ThreadID = next.ID()
	d.entry.SessionID = next.ID()
	d.entry.InstanceID = next.ID()
	return next
}

func (d *scheduleTestDaemon) bridgeEvents(sess *agent.Session) {
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		daemonserver.BridgeEvent(d.daemon, ev, nil)
	}, func() {})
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

	// runDir, when set, is where each daemon registers itself.
	runDir string
	// onSpawn, when set, answers a Spawn in place of run.
	onSpawn func(req hubcore.SpawnRequest) (rendezvous.Entry, error)

	mu       sync.Mutex
	requests []hubcore.SpawnRequest
	resumed  []string
	daemons  []*scheduleTestDaemon
}

func (s *scheduleTestSpawner) Spawn(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if s.onSpawn != nil {
		return s.onSpawn(req)
	}
	return s.run(req), nil
}

// run starts the daemon req asks for and registers it.
func (s *scheduleTestSpawner) run(req hubcore.SpawnRequest) rendezvous.Entry {
	nonInteractive := req.Resolved.Effective.NonInteractive != nil && *req.Resolved.Effective.NonInteractive
	sess := newScheduleTestSession(s.t, s.stateDir, req.WorkingDir, req.SessionID, nonInteractive, s.provider)
	td := wrapScheduleTestDaemon(s.t, s.stateDir, req.WorkingDir, s.provider, sess)
	s.addExistingDaemon(td)
	return td.entry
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
	s.resumed = append(s.resumed, req.SessionID)
	s.mu.Unlock()
	s.addExistingDaemon(td)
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
		if s.runDir != "" {
			_ = os.Remove(rendezvous.ArtifactPath(s.runDir, target.entry.PID))
		}
	}
}

func (s *scheduleTestSpawner) localEntries() []appsource.LocalDaemonEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]appsource.LocalDaemonEntry, 0, len(s.daemons))
	for _, d := range s.daemons {
		out = append(out, appsource.LocalDaemonEntry{Entry: d.entry, SessionID: d.entry.SessionID})
	}
	return out
}

func (s *scheduleTestSpawner) recordedRequests() []hubcore.SpawnRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *scheduleTestSpawner) addExistingDaemon(d *scheduleTestDaemon) {
	if s.runDir != "" {
		d.entry.PID = os.Getpid()
		writeRendezvous(s.t, s.runDir, d.entry)
	}
	s.mu.Lock()
	s.daemons = append(s.daemons, d)
	s.mu.Unlock()
}

// scheduleRPCWebFixture is the one hub fixture shared by the adapter, RPC, and
// integration schedule tests: a real WebServer wired to an in-process local
// source backed by scheduleTestSpawner.
type scheduleRPCWebFixture struct {
	hubStateRoot string
	workDir      string
	launchRoot   string
	spawner      *scheduleTestSpawner
	localSource  *appsource.LocalDaemonSource
	web          *WebServer
	dial         func() *appwire.Client
	client       *appwire.Client
	adapter      *hubScheduleAdapter
	service      *schedule.Service
}

func newScheduleRPCWebFixture(t *testing.T, prov *scheduleScriptedProvider) *scheduleRPCWebFixture {
	t.Helper()
	return newScheduleRPCWebFixtureAt(t, t.TempDir(), &scheduleTestSpawner{provider: prov})
}

// newScheduleRPCWebFixtureAt starts a hub over the state in root. A second hub
// over the same root is that hub after a restart.
func newScheduleRPCWebFixtureAt(t *testing.T, root string, spawner *scheduleTestSpawner) *scheduleRPCWebFixture {
	t.Helper()
	f := &scheduleRPCWebFixture{
		spawner:      spawner,
		hubStateRoot: filepath.Join(root, "hub"),
		workDir:      filepath.Join(root, "work"),
		launchRoot:   filepath.Join(root, "launch"),
	}
	stateDir := filepath.Join(root, "projects", "proj-rpc-0123456789")
	runDir := filepath.Join(root, "run")
	for _, dir := range []string{f.hubStateRoot, stateDir, f.workDir, f.launchRoot, runDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	spawner.t, spawner.stateDir = t, stateDir
	if spawner.provider == nil {
		spawner.provider = &scheduleScriptedProvider{}
	}
	localSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, f.spawner.localEntries, &http.Client{})
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	cfg := hubcore.WebConfig{
		HubID:            "hub-schedule-test",
		HubStateRoot:     f.hubStateRoot,
		LaunchConfigRoot: f.launchRoot,
		RunDir:           spawner.runDir,
		StateDir:         filepath.Join(root, "projects"),
		Past:             hubcore.NewPastIndex(filepath.Join(root, "projects", "*")),
		Roster:           roster,
		Spawner:          f.spawner,
	}
	// Wire our in-process local source into the hub server built by NewWebServer.
	srv, w := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(srv.Close)
	w.sources.Add(localSrc)
	f.web, f.adapter, f.service, f.localSource = w, w.schedules.adapter, w.schedules.service, localSrc
	f.dial = func() *appwire.Client {
		t.Helper()
		c := dialHubRPCInitialized(t, srv)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	f.client = f.dial()
	return f
}

func (f *scheduleRPCWebFixture) schedDir() string { return filepath.Join(f.hubStateRoot, "schedules") }

// writeJob writes a schedule definition TOML file under the fixture's schedules dir.
func (f *scheduleRPCWebFixture) writeJob(t *testing.T, id, toml string) {
	t.Helper()
	dir := f.schedDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
}

// scheduleBoundedContext gives one wait or test phase fresh time up to the
// shared testwait ceiling, rooted in t.Context so an earlier per-test timeout
// cannot shorten it. A wait creates it once so every poll sees only the time
// left until that wait's absolute deadline.
func scheduleBoundedContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(t.Context(), testwait.Budget(t))
}

func (f *scheduleRPCWebFixture) waitTurnSucceeded(t *testing.T, ref, sessionID, turnID string) {
	t.Helper()
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "turn "+turnID+" completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(waitCtx, ref, sessionID, turnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
}

func (f *scheduleRPCWebFixture) waitIdle(t *testing.T, ref string) schedule.Target {
	t.Helper()
	var idle schedule.Target
	var lastObserved string
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.UntilSeen(t, "target "+ref+" becomes idle", func() (bool, string) {
		tgt, readErr := f.adapter.ReadTarget(waitCtx, ref)
		if readErr == nil && tgt.Exists && !tgt.Busy && tgt.ActiveTurnID == "" {
			idle = tgt
			return true, ""
		}
		seen := fmt.Sprintf("ctxErr=%v readErr=%v exists=%v busy=%v activeTurn=%q pending=%v resumeRequired=%v target=%+v",
			waitCtx.Err(), readErr, tgt.Exists, tgt.Busy, tgt.ActiveTurnID, tgt.PendingTurnIDs, tgt.ResumeRequired, tgt)
		if readErr == nil {
			lastObserved = seen
		} else if lastObserved != "" {
			seen += " lastObserved=" + lastObserved
		}
		return false, seen
	})
	return idle
}

func (f *scheduleRPCWebFixture) startCompletedTurn(t *testing.T, daemon *scheduleTestDaemon, mutID, input string) schedule.TurnResult {
	t.Helper()
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	sessionID := daemon.entry.SessionID
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   mutID,
		Input:              input,
	})
	if err != nil {
		t.Fatalf("StartTurn(%s): %v", mutID, err)
	}
	f.waitTurnSucceeded(t, daemon.ref, sessionID, res.TurnID)
	f.waitIdle(t, daemon.ref)
	return res
}

// addDaemon starts a real scripted daemon under the fixture's local source and
// registers it with the spawner so the hub sees it as a live entry.
func (f *scheduleRPCWebFixture) addDaemon(t *testing.T, nonInteractive bool, prov *scheduleScriptedProvider) *scheduleTestDaemon {
	t.Helper()
	daemon := newScheduleTestDaemon(t, f.spawner.stateDir, f.workDir, nonInteractive, prov)
	f.spawner.addExistingDaemon(daemon)
	return daemon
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
			return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	return prov, entered, func() { releaseOnce.Do(func() { close(releaseCh) }) }
}

// scriptedSource answers source RPCs from test-supplied functions.
type scriptedSource struct {
	appsource.Source
	id               string
	onRead           func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
	onListTurns      func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error)
	onStart          func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error)
	onInterrupt      func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error)
	onMutationStatus func(context.Context, appwire.MutationStatusParams) (appwire.MutationStatusResponse, error)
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

func (s *scriptedSource) InterruptTurn(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	if s.onInterrupt != nil {
		return s.onInterrupt(ctx, params)
	}
	return appwire.TurnInterruptResponse{}, errors.New("unexpected InterruptTurn")
}

func (s *scriptedSource) MutationStatus(ctx context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	if s.onMutationStatus != nil {
		return s.onMutationStatus(ctx, params)
	}
	return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{}}, nil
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
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	turnSeen := make(chan struct{}, 16)
	prov := &scheduleScriptedProvider{handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
		select {
		case turnSeen <- struct{}{}:
		default:
		}
		return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleRPCWebFixture(t, prov)
	if err := os.WriteFile(filepath.Join(f.launchRoot, "launch.toml"), []byte("sandbox = \"workspace-write\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mutID := schedule.ClientMutationID("job-explicit", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), "CREATE-TURN-1-TOKEN")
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
	cancel()
	f.waitTurnSucceeded(t, res.Ref, res.SessionID, res.TurnID)
	if got := prov.callCount(); got != 1 {
		t.Fatalf("scripted provider calls = %d, want 1 (input must be sent once inside create)", got)
	}
	reqs := f.spawner.recordedRequests()
	if len(reqs) != 1 {
		t.Fatalf("spawn requests = %d, want 1", len(reqs))
	}
	eff := reqs[0].Resolved.Effective
	if eff.NonInteractive == nil || !*eff.NonInteractive || eff.Sandbox != schedule.SandboxReadOnly || eff.ReasoningEffort != "high" {
		t.Fatalf("spawn knobs = %+v, want NonInteractive=true Sandbox=%q Effort=high", eff, schedule.SandboxReadOnly)
	}

	// Omitting Sandbox must omit LaunchOverrides so launch.toml's sandbox survives.
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	mutInherit := schedule.ClientMutationID("job-inherit", time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC), "INHERIT-SANDBOX-TOKEN")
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
	cancel()
	f.waitTurnSucceeded(t, res2.Ref, res2.SessionID, res2.TurnID)
	reqs = f.spawner.recordedRequests()
	if len(reqs) != 2 || reqs[1].Resolved.Effective.Sandbox != "workspace-write" {
		t.Fatalf("spawn requests = %d sandbox = %q, want inherited workspace-write", len(reqs), reqs[1].Resolved.Effective.Sandbox)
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
		return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleRPCWebFixture(t, prov)
	daemon := f.addDaemon(t, true, prov)

	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: "   ", ClientMutationID: "mut-blank", Input: "MUST-NOT-REACH-DAEMON",
	}); !errors.Is(err, schedule.ErrLaunchRejected) {
		t.Fatalf("StartTurn(blank ExpectedInstanceID) err = %v, want ErrLaunchRejected", err)
	}
	if got := daemon.startCalls.Load(); got != 0 {
		t.Fatalf("daemon startCalls = %d, want 0 when ExpectedInstanceID is empty", got)
	}

	target, err := f.adapter.ReadTarget(ctx, daemon.ref)
	if err != nil || !target.Exists || target.InstanceID == "" {
		t.Fatalf("ReadTarget = (%+v, %v), want existing target with instance ID", target, err)
	}
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: target.InstanceID, ClientMutationID: "mut-valid-instance", Input: "SEND-WITH-INSTANCE-TOKEN",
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
}

func TestScheduleAdapter_ReadTargetReportsBusyTurn(t *testing.T) {
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	prov, turnEntered, releaseTurn := newBlockingTurnProvider(1)
	defer releaseTurn()
	f := newScheduleRPCWebFixture(t, prov)

	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-busy", Model: "openai/gpt-5.2", CWD: f.workDir, Input: "turn-1", NonInteractive: true,
		ClientMutationID: schedule.ClientMutationID("job-busy", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), "turn-1"),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	f.waitTurnSucceeded(t, created.Ref, created.SessionID, created.TurnID)
	idle := f.waitIdle(t, created.Ref)

	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	started, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: created.Ref, ExpectedInstanceID: idle.InstanceID,
		ClientMutationID: schedule.ClientMutationID("job-busy", time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), "turn-2"), Input: "turn-2",
	})
	if err != nil {
		t.Fatalf("StartTurn(turn 2): %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("turn 2 did not reach provider")
	}
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "ReadTarget reports turn 2 ActiveTurnID", func() bool {
		tgt, readErr := f.adapter.ReadTarget(waitCtx, created.Ref)
		return readErr == nil && tgt.ActiveTurnID == started.TurnID && tgt.Busy
	})
}

func TestScheduleAdapter_PollTurnMidRunClearReportsDaemonDead(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, true, f.spawner.provider)
	origSessionID := daemon.entry.SessionID
	res := f.startCompletedTurn(t, daemon, "mut-before-clear", "BEFORE-CLEAR-TURN")

	daemon.replaceInstance(t)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	rs, err := f.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
	if err != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn after mid-run thread/clear = (%+v, %v), want DaemonDead=true", rs, err)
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
	prov, turn2Entered, releaseTurn2 := newBlockingTurnProvider(1)
	defer releaseTurn2()
	f := newScheduleRPCWebFixture(t, prov)
	daemon := f.addDaemon(t, true, prov)
	faultSrc := &faultReadSource{LocalDaemonSource: f.localSource}
	f.web.sources.Add(faultSrc)

	t1 := f.startCompletedTurn(t, daemon, "mut-poll-t1", "turn 1")
	f.web.cfg.Past.RefreshOne(daemon.entry.SessionID)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	t2, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID: "mut-poll-t2", Input: "turn 2",
	})
	if err != nil {
		t.Fatalf("StartTurn(2): %v", err)
	}
	<-turn2Entered
	// Drain the daemon's history writer so saved reads won't race its index lock.
	// Server.Close leaves the route registered and turn 2 blocked in the provider.
	daemon.daemon.Close()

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
	f.spawner.stopDaemon(daemon.entry.SessionID)
	f.web.cfg.Past.RefreshOne(daemon.entry.SessionID)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, "turn-unrecorded-dead"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(dead local daemon) = (%+v, %v), want DaemonDead=true", rs, pollErr)
	}
}

func TestScheduleAdapter_PollTurnReadsOutlineAndBoundsScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newScheduleRPCWebFixture(t, nil)
	var sawOutline atomic.Bool
	src := &scriptedSource{id: "peer-deep",
		onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			sawOutline.Store(params.ItemsView == appwire.ItemsViewOutline)
			resp := stubThreadReadResp("live-deep", "sess-deep", params.Ref, "inst-deep", appwire.ThreadStatusIdle,
				appwire.Turn{ID: "turn-newest", Status: appwire.TurnStatusCompleted})
			resp.OlderCursor = "page-1"
			return resp, nil
		},
		onListTurns: func(_ context.Context, _ appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
			return appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{ID: "turn-deep", Status: appwire.TurnStatusCompleted}}}, nil
		},
	}
	f.web.sources.Add(src)
	rs, err := f.adapter.PollTurn(ctx, "peer-deep:sess-deep", "sess-deep", "turn-deep")
	if err != nil || rs.Status != schedule.StatusSucceeded || !sawOutline.Load() {
		t.Fatalf("PollTurn(buried turn) = (%+v, %v) outline=%v, want StatusSucceeded via outline view", rs, err, sawOutline.Load())
	}
	// A live miss beyond both the latest page and the window settles instead of wedging.
	if rs, err := f.adapter.PollTurn(ctx, "peer-deep:sess-deep", "sess-deep", "turn-unknown"); err != nil || rs.Status != schedule.StatusInterrupted {
		t.Fatalf("PollTurn(unfindable turn) = (%+v, %v), want StatusInterrupted", rs, err)
	}
}

func TestScheduleAdapter_RemoteReadTargetDefersOnUnconfirmedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleRPCWebFixture(t, nil)
	var restart atomic.Bool
	f.web.sources.Add(&scriptedSource{id: "peer-unconfirmed", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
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
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, true, nil)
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
		name string
		err  error
		want error
	}{
		{"hub_launch_error", appwire.HubLaunchError("expired credentials"), schedule.ErrLaunchRejected},
		{"provider_unavailable", appwire.WireError{Code: appwire.CodeUnavailable, Message: "provider unavailable", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorProviderUnavailable}}, schedule.ErrLaunchRejected},
		{"invalid_params", appwire.InvalidParams("invalid input"), schedule.ErrLaunchRejected},
		{"not_accepted_non_conflict", appwire.InternalError("refused").NotAccepted("mut-refused"), schedule.ErrLaunchRejected},
		{"journaled_rejection", withJournaledCause(appwire.InvalidParams("max_turns exhausted at limit 25"), "mut-budget"), schedule.ErrLaunchRejected},
		{"acp_owner_disconnected", appwire.Unavailable("ACP owner disconnected; resume the thread explicitly"), schedule.ErrLaunchRejected},
		{"typed_target_busy", withJournaledCause(appwire.TargetBusy("target session is busy"), "mut-busy"), schedule.ErrTargetBusy},
		{"legacy_active_conflict_maps_busy", appwire.Conflict("turn is already active"), schedule.ErrTargetBusy},
		{"resource_not_found", appwire.ResourceNotFound("session not found: peer-1:sess-start-classify"), schedule.ErrTargetMissing},
		{"start_unknown_outcome_stays_retryable", appwire.WireError{Code: appwire.CodeConflict, Message: "turn outcome unknown", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, MutationOutcome: appwire.MutationOutcomeUnknown}}, nil},
		{"remote_dead_session_stays_transient", appwire.SessionUnavailable("thread not found: sess-start-classify"), nil},
		{"unserved_session_stays_retryable", unservedMutationError("mut-unserved", errors.New("resume: launch lock closed")), nil},
		{"peer_disconnected_stays_transient", appwire.Unavailable("peer disconnected"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyScheduleTurnError(tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("classifyScheduleTurnError = %v, want %v", got, tc.want)
				}
				return
			}
			for _, sentinel := range []error{schedule.ErrLaunchRejected, schedule.ErrTargetBusy, schedule.ErrTargetMissing} {
				if errors.Is(got, sentinel) {
					t.Fatalf("transient error mapped to %v (%v), want unclassified", sentinel, got)
				}
			}
		})
	}
	if got := classifyScheduleTurnError(context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyScheduleTurnError(context.Canceled) = %v, want context.Canceled", got)
	}
}

func TestScheduleAdapter_LookupAcceptedStartUsesMutationStatus(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	var got appwire.MutationStatusParams
	f.web.sources.Add(&scriptedSource{
		id: "peer-pre",
		onMutationStatus: func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
			got = params
			return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{{
				ClientMutationID: "sched-retry:accepted",
				Disposition:      appwire.MutationDispositionApplied,
				ThreadID:         "sess-1",
				InstanceID:       "inst-1",
				TurnID:           "turn-accepted",
			}}}, nil
		},
	})

	result, found, err := f.adapter.LookupAcceptedStart(t.Context(), "peer-pre:sess-1", []string{"sched-retry:accepted", "sched:base"})
	if err != nil || !found {
		t.Fatalf("LookupAcceptedStart = (%+v, %v, %v), want accepted start", result, found, err)
	}
	if result.TurnID != "turn-accepted" || result.SessionID != "sess-1" || result.InstanceID != "inst-1" {
		t.Fatalf("LookupAcceptedStart result = %+v", result)
	}
	if got.Ref != "peer-pre:sess-1" || !slices.Equal(got.ClientMutationIDs, []string{"sched-retry:accepted", "sched:base"}) {
		t.Fatalf("mutation status params = %+v", got)
	}

	result, found, err = f.adapter.LookupAcceptedStart(t.Context(), "peer-pre:sess-1", []string{"sched:missing"})
	if err != nil || found {
		t.Fatalf("LookupAcceptedStart(missing) = (%+v, %v, %v), want not found", result, found, err)
	}
}

func TestSchedulePendingPreUpgradeDaemonUsesUnusedStartIDAfterInterrupt(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := newScheduleRPCWebFixture(t, nil)
	clock := &scheduleIntegrationClock{now: t0}
	f.adapter.now = clock.Now

	const sessionID = "sess-1"
	const ref = "peer-pre:" + sessionID
	originalID := schedule.ClientMutationID("pre", t0, "PRE-UPGRADE-TOKEN")
	var (
		mu             sync.Mutex
		approvalHolds  = true
		activeTurnID   string
		startIDs       []string
		rejected       = map[string]bool{}
		interruptCalls int
	)
	f.web.sources.Add(&scriptedSource{
		id: "peer-pre",
		onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			resp := stubThreadReadResp("live-boot", sessionID, ref, "inst-1", appwire.ThreadStatusActive)
			if approvalHolds {
				resp.Thread.Evener.PendingEscalations = []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}}
				return resp, nil
			}
			if activeTurnID != "" {
				resp.Thread.Evener.ActiveTurnID = activeTurnID
				return resp, nil
			}
			resp.Thread.Status.Type = appwire.ThreadStatusIdle
			return resp, nil
		},
		onInterrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			interruptCalls++
			activeTurnID = ""
			return appwire.TurnInterruptResponse{}, nil
		},
		onStart: func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			startIDs = append(startIDs, params.ClientMutationID)
			if params.ClientMutationID == originalID || rejected[params.ClientMutationID] {
				rejected[params.ClientMutationID] = true
				return appwire.TurnStartResponse{}, appwire.TargetBusy("target session is busy")
			}
			activeTurnID = "turn-scheduled"
			return appwire.TurnStartResponse{
				Turn:    appwire.Turn{ID: "turn-scheduled", Status: appwire.TurnStatusInProgress},
				Receipt: appwire.MutationReceipt{ClientMutationID: params.ClientMutationID, ThreadID: sessionID, InstanceID: "inst-1"},
			}, nil
		},
		onMutationStatus: func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			// Pre-upgrade daemon journaled durable rejections; status omits
			// rejected and unknown IDs and has no accepted start to report.
			_ = params
			return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{}}, nil
		},
	})

	jobPath := filepath.Join(f.schedDir(), "pre.toml")
	f.writeJob(t, "pre", fmt.Sprintf(`name = "Pre"
enabled = true
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "PRE-UPGRADE-TOKEN"
grace = "1h"
max_run = "45m"
created_at = %q
created_by = "user"
`, ref, t0.Add(-48*time.Hour).Format(time.RFC3339)))
	oldMtime := t0.Add(-48 * time.Hour)
	if err := os.Chtimes(jobPath, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	st, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Jobs["pre"] == nil || st.Jobs["pre"].Pending == nil || st.Jobs["pre"].Pending.Reason != schedule.ReasonTargetBusy {
		t.Fatalf("state after approval wait = %+v, want pending target_busy", st.Jobs["pre"])
	}

	mu.Lock()
	approvalHolds = false
	activeTurnID = "turn-human"
	mu.Unlock()
	clock.Set(t0.Add(time.Minute))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("second tick: %v", err)
	}

	st, err = f.web.schedules.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	js := st.Jobs["pre"]
	if js == nil || js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.TurnID != "turn-scheduled" {
		t.Fatalf("state after interrupt = %+v, want delivered scheduled run", js)
	}
	mu.Lock()
	defer mu.Unlock()
	if interruptCalls != 1 || len(startIDs) != 1 {
		t.Fatalf("interrupts=%d starts=%v, want one interrupt and one post-interrupt start", interruptCalls, startIDs)
	}
	wantRetryID := schedule.RetryClientMutationID("pre", t0, "PRE-UPGRADE-TOKEN", "turn-human")
	if startIDs[0] != wantRetryID || startIDs[0] == originalID {
		t.Fatalf("start ID = %q, want unused retry ID %q", startIDs[0], wantRetryID)
	}
	if rejected[originalID] {
		t.Fatalf("original start ID %q was submitted and durably rejected", originalID)
	}
}

func TestIsScheduleThreadBusyIncludesPendingStartAndQueue(t *testing.T) {
	for _, method := range []string{appwire.MethodTurnStart, appwire.MethodTurnQueue} {
		thread := appwire.Thread{
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener: appwire.EvenerThread{
				PendingMutations: []appwire.PendingMutation{
					{ClientMutationID: "m-1", Method: method, ExecutionState: "accepted"},
				},
			},
		}
		if !isScheduleThreadBusy(thread) {
			t.Fatalf("isScheduleThreadBusy(%s accepted) = false, want true", method)
		}
	}
}

func TestScheduleThreadSignalsSeparateAwaitingHumanFromActiveTurn(t *testing.T) {
	cases := []struct {
		name           string
		thread         appwire.Thread
		wantBusy       bool
		wantAwaiting   bool
		wantActiveTurn bool
	}{
		{
			name: "ask_user pending",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
				Evener: appwire.EvenerThread{AskPending: true, PendingQuestion: &appwire.PendingQuestion{Question: "which?"}},
			},
			wantBusy: true, wantAwaiting: true,
		},
		{
			name: "awaiting answer",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{AwaitingAnswer: true, AwaitingAnswerTurnID: "turn-a"},
			},
			wantBusy: true, wantAwaiting: true,
		},
		{
			name: "running active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{ActiveTurnID: "turn-live"},
			},
			wantBusy: true, wantActiveTurn: true,
		},
		{
			name: "pending escalation blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID:       "turn-live",
					PendingEscalations: []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}},
				},
			},
			wantBusy: true,
		},
		{
			name: "pending ACP permission blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID:          "turn-live",
					PendingACPPermissions: []appwire.ACPPermission{{RequestID: "req-1"}},
				},
			},
			wantBusy: true,
		},
		{
			name: "queued input waits without interrupt",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{Queue: appwire.QueueState{Depth: 1}},
			},
			wantBusy: true,
		},
		{
			name: "queued input blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{ActiveTurnID: "turn-live", Queue: appwire.QueueState{Depth: 1}},
			},
			wantBusy: true,
		},
		{
			name: "pending steer blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "incorporated steer leaves active turn interruptable",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "incorporated", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true, wantActiveTurn: true,
		},
		{
			name: "pending start blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-start", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "a stopped start leaves the session at rest",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-start", Method: appwire.MethodTurnStart, ExecutionState: appwire.PendingMutationEnded, TurnID: "turn-stopped"},
					},
				},
			},
		},
		{
			name: "pending note blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-note", Method: appwire.MethodNotesHumanSet, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "claimed queue entry blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-claimed", Method: appwire.MethodTurnQueue, ExecutionState: "claimed", QueueEntryIDs: []string{"q-1"}},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "pending permission waits without interrupt",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{PendingACPPermissions: []appwire.ACPPermission{{RequestID: "r1"}}},
			},
			wantBusy: true,
		},
		{
			name: "idle target",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			busy, awaiting, active := scheduleThreadSignals(tc.thread)
			if busy != tc.wantBusy || awaiting != tc.wantAwaiting || active != tc.wantActiveTurn {
				t.Fatalf("signals = (busy=%v awaiting=%v active=%v), want (busy=%v awaiting=%v active=%v)",
					busy, awaiting, active, tc.wantBusy, tc.wantAwaiting, tc.wantActiveTurn)
			}
		})
	}
}

func TestTargetFromThreadReadBlocksInterruptForWaitingInputAndDecisions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*appwire.EvenerThread)
	}{
		{
			name: "sandbox escalation",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingEscalations = []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}}
			},
		},
		{
			name: "ACP permission",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingACPPermissions = []appwire.ACPPermission{{RequestID: "req-1"}}
			},
		},
		{
			name: "queued input",
			mutate: func(ev *appwire.EvenerThread) {
				ev.Queue = appwire.QueueState{Depth: 2}
			},
		},
		{
			name: "pending steer",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "pending note",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-note", Method: appwire.MethodNotesHumanSet, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "pending start",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-start", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "claimed queue entry",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-claimed", Method: appwire.MethodTurnQueue, ExecutionState: "claimed", QueueEntryIDs: []string{"q-1"}},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := stubThreadReadResp("live-boot", "sess-1", "local:sess-1", "inst-1", appwire.ThreadStatusActive)
			resp.Thread.Evener.ActiveTurnID = "turn-live"
			tc.mutate(&resp.Thread.Evener)
			target := targetFromThreadRead(resp)
			if !target.Exists || !target.Busy || target.ActiveTurn || target.ActiveTurnID != "turn-live" {
				t.Fatalf("target = %+v, want noninterruptible blocker keeping raw active turn id", target)
			}
		})
	}
}

// Input that no daemon runs waits for the next start, so it cannot hold a turn
// that would be that start. The same input under a running daemon does.
func TestTargetFromThreadReadUnfinishedInputHoldsATurnOnlyWhileADaemonRuns(t *testing.T) {
	for _, tc := range []struct {
		status   string
		wantBusy bool
	}{
		{appwire.ThreadStatusNotLoaded, false},
		{appwire.ThreadStatusClosed, false},
		{appwire.ThreadStatusIdle, true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			for name, evener := range map[string]appwire.EvenerThread{
				"queued":  {Queue: appwire.QueueState{Depth: 1}},
				"pending": {PendingMutations: []appwire.PendingMutation{{ClientMutationID: "m", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-m"}}},
			} {
				resp := stubThreadReadResp("boot", "sess-1", "local:sess-1", "inst-1", tc.status)
				resp.Thread.Evener.Queue, resp.Thread.Evener.PendingMutations = evener.Queue, evener.PendingMutations
				if target := targetFromThreadRead(resp); !target.Exists || target.Busy != tc.wantBusy || target.ActiveTurn {
					t.Errorf("%s input: target = %+v, want busy=%v", name, target, tc.wantBusy)
				}
			}
		})
	}
}

// A run whose start a Stop ended is over, also while its session still owes the
// message to the conversation: it neither counts as running nor holds the
// session.
func TestScheduleAdapter_AStoppedRunIsOverBeforeItsMessageIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		turns   []appwire.Turn
		running bool
	}{
		{name: "accepted", state: "accepted", running: true},
		{name: "ended", state: appwire.PendingMutationEnded},
		{name: "ended, its turn begun", state: appwire.PendingMutationEnded, turns: []appwire.Turn{{ID: "turn-m", Status: appwire.TurnStatusInProgress}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := stubThreadReadResp("boot", "sess-1", "peer:sess-1", "inst-1", appwire.ThreadStatusIdle)
			resp.Thread.Turns = tc.turns
			resp.Thread.Evener.PendingMutations = []appwire.PendingMutation{
				{ClientMutationID: "m", Method: appwire.MethodTurnStart, ExecutionState: tc.state, TurnID: "turn-m"},
			}
			f := newScheduleRPCWebFixture(t, nil)
			f.web.sources.Add(&scriptedSource{id: "peer", onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return resp, nil
			}})
			ctx, cancel := scheduleBoundedContext(t)
			defer cancel()
			want := schedule.StatusInterrupted
			if tc.running {
				want = schedule.StatusRunning
			}
			if rs, err := f.adapter.PollTurn(ctx, "peer:sess-1", "sess-1", "turn-m"); err != nil || rs.Status != want || rs.DaemonDead {
				t.Errorf("PollTurn = (%+v, %v), want %v", rs, err, want)
			}
			target := targetFromThreadRead(resp)
			if holds := slices.Contains(target.PendingTurnIDs, "turn-m"); holds != tc.running || target.Busy != tc.running {
				t.Errorf("target = %+v, want the run to hold the session: %v", target, tc.running)
			}
		})
	}
}

func TestScheduleAdapter_PollTurnColdRemoteCrashedAndLocalVanished(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	t.Run("cold_remote_inProgress_turn_reports_DaemonDead", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		f.web.sources.Add(&scriptedSource{id: "peer-cold", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			resp := stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-crashed", "peer-cold:sess-crashed", "sess-crashed", appwire.ThreadStatusNotLoaded)
			resp.Thread.Turns = []appwire.Turn{{ID: "turn-crashed", Status: appwire.TurnStatusInProgress}}
			resp.ServingFacts = &appwire.HistoryServingFacts{ServedFrom: "saved-index"}
			return resp, nil
		}})
		rs, err := f.adapter.PollTurn(ctx, "peer-cold:sess-crashed", "sess-crashed", "turn-crashed")
		if err != nil || !rs.DaemonDead {
			t.Fatalf("PollTurn(cold remote crashed) = (%+v, %v), want DaemonDead=true, nil err", rs, err)
		}
	})

	t.Run("vanished_local_session_without_past_returns_ErrTargetMissing", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		_, err := f.adapter.PollTurn(ctx, "local:02wMz5Txv5aIxgf9yVdd9Z", "02wMz5Txv5aIxgf9yVdd9Z", "turn-gone")
		if !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("PollTurn(vanished local) = %v, want ErrTargetMissing", err)
		}
	})

	t.Run("unattached_configured_remote_host_returns_Unavailable_not_missing", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		f.adapter.cfg.RemoteHosts = []hostreg.Host{{Name: "peer-offline"}}
		tgt, err := f.adapter.ReadTarget(ctx, "peer-offline:sess-1")
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || tgt.Exists {
			t.Fatalf("ReadTarget(unregistered configured host) = (%+v, %v), want CodeUnavailable, Exists=false", tgt, err)
		}

		// Also cover a registered-but-unattached RemoteHubSource returning
		// remoteHubUnavailable("peer-offline", "").
		f.web.sources.Add(&scriptedSource{id: "peer-offline", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("remote hub unavailable: peer-offline")
		}})
		tgt2, err2 := f.adapter.ReadTarget(ctx, "peer-offline:sess-1")
		var wire2 appwire.WireError
		if !errors.As(err2, &wire2) || wire2.Code != appwire.CodeUnavailable || tgt2.Exists {
			t.Fatalf("ReadTarget(registered unattached host) = (%+v, %v), want CodeUnavailable, Exists=false", tgt2, err2)
		}
		if data, ok := typedWireErrorData(err2); !ok || data.EvenerErrorInfo != appwire.ErrorActionUnavailable {
			t.Fatalf("registered unattached host ErrorData = %+v (ok=%v), want ErrorActionUnavailable (reclassified from SessionUnavailable)", data, ok)
		}
	})
}

func TestScheduleAdapter_StartTurnLeavesUnwatchedDaemonSubscribersZero(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, false, f.spawner.provider)

	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 0 {
		t.Fatalf("initial daemon SubscriberCount(%q) = %d, want 0", daemon.ref, got)
	}

	// Scheduled RequireIdle start on an unwatched interactive session must leave
	// the daemon's subscriber count at zero so escalation never waits on a phantom viewer.
	f.startCompletedTurn(t, daemon, "sched-unwatched-1", "run without viewer")
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 0 {
		t.Fatalf("daemon SubscriberCount(%q) after unwatched RequireIdle StartTurn = %d, want 0", daemon.ref, got)
	}

	// A genuine viewer subscription stays active across a subsequent scheduled StartTurn.
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	var readResp appwire.ThreadReadResponse
	if err := f.client.Request(ctx, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: daemon.ref, Subscribe: true}, &readResp); err != nil {
		t.Fatalf("viewer thread/read Subscribe: %v", err)
	}
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 1 {
		t.Fatalf("daemon SubscriberCount(%q) with viewer = %d, want 1", daemon.ref, got)
	}
	f.startCompletedTurn(t, daemon, "sched-watched-2", "run with viewer")
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 1 {
		t.Fatalf("daemon SubscriberCount(%q) after watched RequireIdle StartTurn = %d, want 1", daemon.ref, got)
	}
}
