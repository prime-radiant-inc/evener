package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/providers/google"

	// registryClientAt's live instances dispatch over the real Responses
	// protocol at an httptest server, which needs it registered.
	_ "primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

// marshalToMap serializes an event payload to JSON and decodes it back into a
// map[string]any, so tests can assert the wire-level JSON shape (e.g. that a
// legacy key is absent) of a payload struct.
func marshalToMap(t *testing.T, data events.EventData) map[string]any {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return m
}

type fakeAdapter struct {
	name string
	// liveModels, when set, scripts the adapter's llm.LiveModelLister
	// listing; an unscripted fake cannot list models at all.
	liveModels func(ctx context.Context) ([]registry.Model, error)

	// script owns the sequence and its cursor. Every read and write goes
	// through it, so no fixture can reach the steps slice beside a drive:
	// construct one with newFakeAdapter and rescript it with setSteps.
	script agenttest.Script[func(req llm.Request) llm.Response]

	mu       sync.Mutex
	requests []llm.Request
}

// newFakeAdapter builds a scripted adapter over steps. The script owns the
// cursor and its lock, so a test cannot hand-roll a second cursor beside it.
func newFakeAdapter(name string, steps ...func(req llm.Request) llm.Response) *fakeAdapter {
	a := &fakeAdapter{name: name}
	a.script.Replace(steps)
	return a
}

func (a *fakeAdapter) Name() string { return a.name }

// LiveModels implements llm.LiveModelLister when a test scripts a listing.
func (a *fakeAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	if a.liveModels == nil {
		return nil, errors.New("fake adapter does not list models")
	}
	return a.liveModels(ctx)
}

func (a *fakeAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, req)
	step, ok := a.script.Next()
	if !ok {
		return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("done")}, nil
	}
	resp := step(req)
	// Fill required response fields best-effort.
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *fakeAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

// setSteps scripts the adapter's response sequence. A retained lane's
// background drive can call Complete while a test scripts the next turn, so
// reassignment goes through the Script's own mutex; the cursor survives it,
// which is what lets a test script a turn mid-run.
func (a *fakeAdapter) setSteps(steps []func(req llm.Request) llm.Response) {
	a.script.Replace(steps)
}

// appendSteps adds one step to the end of the script under the Script's mutex.
func (a *fakeAdapter) appendSteps(step func(req llm.Request) llm.Response) {
	a.script.Append(step)
}

// scriptLen reports the scripted turn count for fixtures that key off it.
func (a *fakeAdapter) scriptLen() int {
	return a.script.Len()
}

// cursor reports how many steps the drive has consumed for fixtures that
// diagnose a stalled provider.
func (a *fakeAdapter) cursor() int {
	return a.script.Cursor()
}

// stepAt returns the currently scripted step at index without consuming it,
// pairing with setStepAt for tests that capture a step and wrap it with extra
// assertions. It panics on an out-of-range index.
func (a *fakeAdapter) stepAt(index int) func(req llm.Request) llm.Response {
	step, ok := a.script.At(index)
	if !ok {
		panic("fakeAdapter: script index out of range")
	}
	return step
}

// setStepAt replaces the step at index under the Script's mutex, so wrapping a
// step beside a concurrent drive cannot race. It panics on an out-of-range
// index: a test addressing a position beyond its own script is a fixture bug.
func (a *fakeAdapter) setStepAt(index int, step func(req llm.Request) llm.Response) {
	if !a.script.SetAt(index, step) {
		panic("fakeAdapter: script index out of range")
	}
}

func (a *fakeAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request{}, a.requests...)
}

func textResponse(text string) llm.Response {
	return llm.Response{Message: llm.Assistant(text)}
}

type compactionEventStrategy struct {
	emitCompaction bool
}

func (s compactionEventStrategy) Name() string { return "compaction-event-test" }

func (s compactionEventStrategy) Tools() []tool.RegisteredTool { return nil }

func (s compactionEventStrategy) ManageContext(ctx context.Context, history *[]schema.Turn, sysPromptChars int, emitFn func(events.EventKind, events.EventData)) error {
	_ = ctx
	_ = history
	_ = sysPromptChars
	if s.emitCompaction {
		emitFn(events.EventContextCompaction, events.ContextCompactionData{Layer: "test"})
	}
	return nil
}

func (s compactionEventStrategy) AfterAction(ctx context.Context, history []schema.Turn, client *llm.Client) error {
	_ = ctx
	_ = history
	_ = client
	return nil
}

func countHookStarts(evs []events.SessionEvent, event plugin.HookEvent) int {
	count := 0
	for _, ev := range evs {
		if ev.Kind != events.EventHookStart {
			continue
		}
		if data, ok := ev.Data.(events.HookStartData); ok && data.Event == string(event) {
			count++
		}
	}
	return count
}

type streamingAdapter struct {
	name string

	mu             sync.Mutex
	completeCalls  int
	streamCalls    int
	requests       []llm.Request
	completeResult llm.Response
	streamErr      error
	streamScript   func(*llm.ChanStream)
}

func (a *streamingAdapter) Name() string { return a.name }

func (a *streamingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.mu.Lock()
	a.completeCalls++
	a.requests = append(a.requests, req)
	resp := a.completeResult
	a.mu.Unlock()
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *streamingAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.streamCalls++
	a.requests = append(a.requests, req)
	err := a.streamErr
	script := a.streamScript
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	_ = streamCtx
	st := llm.NewChanStream(cancel)
	go func() {
		defer st.CloseSend()
		if script != nil {
			script(st)
		}
	}()
	return st, nil
}

func (a *streamingAdapter) Counts() (completeCalls int, streamCalls int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.completeCalls, a.streamCalls
}

// fakeErrAdapter is like fakeAdapter but supports steps that return errors.
// The script lives in the shared engine: the step is read under its mutex and
// run outside it, so a blocked step never holds the script and no fixture can
// assign the slice beside a drive.
type fakeErrAdapter struct {
	name string

	script agenttest.Script[func(req llm.Request) (llm.Response, error)]

	mu       sync.Mutex
	requests []llm.Request
}

// newFakeErrAdapter builds a scripted adapter over steps. The script owns the
// cursor and its lock, so a test cannot hand-roll a second cursor beside it.
func newFakeErrAdapter(name string, steps []func(req llm.Request) (llm.Response, error)) *fakeErrAdapter {
	a := &fakeErrAdapter{name: name}
	a.script.Replace(steps)
	return a
}

func (a *fakeErrAdapter) Name() string { return a.name }

func (a *fakeErrAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	step, ok := a.script.Next()
	if !ok {
		return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("done")}, nil
	}
	resp, err := step(req)
	if err != nil {
		return resp, err
	}
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *fakeErrAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *fakeErrAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request{}, a.requests...)
}

// blockingAdapter is a test adapter whose Complete blocks until context is cancelled.
type blockingAdapter struct {
	name    string
	blocked chan struct{} // closed when LLM call starts blocking
}

func (a *blockingAdapter) Name() string { return a.name }
func (a *blockingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	close(a.blocked)
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}
func (a *blockingAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

type closeRaceAdapter struct {
	name    string
	blocked chan struct{}
	release chan struct{}
}

func (a *closeRaceAdapter) Name() string { return a.name }
func (a *closeRaceAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	close(a.blocked)
	<-a.release
	return agenttest.FinalResponse("done"), nil
}
func (a *closeRaceAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

type blockingCleanupEnv struct {
	execenv.ExecutionEnvironment
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
}

func (e *blockingCleanupEnv) Cleanup() {
	e.startedOnce.Do(func() { close(e.started) })
	<-e.release
	e.ExecutionEnvironment.Cleanup()
}

// Shared test fixtures for the agent package.
//
// Hundreds of tests need a *Session, a deterministic clock, or an injected
// persistence failure. Before this file each test hand-rolled those: the full
// llm.NewClient()/Register/NewSession/err-check/Close dance, a `jm.now = func()`
// reassignment, or a save-restore appendEvent closure. That coupled the suite to
// the exact constructor signature and seam shapes at every call site. These
// helpers centralize the vocabulary so a signature change touches one place.

// --- session construction ---

type sessionOpts struct {
	client              *llm.Client
	adapters            []llm.ProviderAdapter
	steps               []func(req llm.Request) llm.Response
	profile             *provider.Profile
	env                 execenv.ExecutionEnvironment
	dir                 string
	cfg                 SessionConfig
	cfgSet              bool
	stateDir            string
	environmentSnapshot bool
	clock               clock.Clock
}

type sessionOpt func(*sessionOpts)

// minimalTestSessionConfig is newTestSession's fixture configuration: the
// smallest deterministic session that still runs the real init path.
func minimalTestSessionConfig(t *testing.T) SessionConfig {
	t.Helper()
	return SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(t.TempDir()),
		},
	}
}

// withClock runs the session on c, keeping newSession's default config.
func withClock(c clock.Clock) sessionOpt { return func(o *sessionOpts) { o.clock = c } }

// withClient supplies a client whose main provider adapters are already
// configured. The builder may still add its dedicated session-namer adapter.
func withClient(c *llm.Client) sessionOpt { return func(o *sessionOpts) { o.client = c } }

// withSteps drives the default "openai" fake adapter's scripted responses.
func withSteps(steps ...func(req llm.Request) llm.Response) sessionOpt {
	return func(o *sessionOpts) { o.steps = steps }
}

// withAdapter registers an additional provider adapter (e.g. a second provider
// for cross-provider switch tests). Supplying any adapter suppresses the default
// openai fake.
func withAdapter(a llm.ProviderAdapter) sessionOpt {
	return func(o *sessionOpts) { o.adapters = append(o.adapters, a) }
}

func withProfile(p *provider.Profile) sessionOpt { return func(o *sessionOpts) { o.profile = p } }
func withEnv(env execenv.ExecutionEnvironment) sessionOpt {
	return func(o *sessionOpts) { o.env = env }
}
func withDir(dir string) sessionOpt { return func(o *sessionOpts) { o.dir = dir } }
func withConfig(cfg SessionConfig) sessionOpt {
	return func(o *sessionOpts) { o.cfg = cfg; o.cfgSet = true }
}

// withStateDir gives the session a durable state directory on top of whatever
// config it otherwise has, as delegate creation requires.
func withStateDir(dir string) sessionOpt { return func(o *sessionOpts) { o.stateDir = dir } }

// withEnvironmentSnapshot gives the session the environment snapshot it takes
// at launch and on each working-directory swap: the workspace's git state
// (branch, dirtiness, recent commits, origin), the per-turn git branch probe
// unless testOnly.envProbes replaces it, and the measured toolchain
// capabilities. Without it the session sees the workspace as not a repo and
// runs none of the snapshot's git or toolchain probes.
func withEnvironmentSnapshot() sessionOpt {
	return func(o *sessionOpts) { o.environmentSnapshot = true }
}

// newTestSession creates a minimal *Session backed by a no-op fakeAdapter.
// Close is registered via t.Cleanup.
func newTestSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withConfig(minimalTestSessionConfig(t)))
}

// newSession builds a *Session for tests. The zero-option form yields the
// canonical default: scripted "openai" and dedicated session-namer adapters, a
// gpt-5.2 profile explicitly routed to the latter for fast-cheap calls, a fresh
// temp workspace, SessionConfig{MaxSubagentDepth: 1}, and no environment
// snapshot (see withEnvironmentSnapshot), whatever config is supplied. Close is registered with t.Cleanup.
func newSession(t *testing.T, opts ...sessionOpt) *Session {
	t.Helper()
	var o sessionOpts
	for _, fn := range opts {
		fn(&o)
	}
	if o.client == nil {
		if len(o.adapters) == 0 {
			// The default fixture needs no registry: openai is a curated
			// implicit id, so a bare client resolves it on the embedded one.
			o.client = llm.NewClient()
			o.client.Register(newFakeAdapter("openai", o.steps...))
		} else {
			o.client = registryClient(t, nil, o.adapters...)
		}
	} else {
		for _, a := range o.adapters {
			o.client.Register(a)
		}
	}
	if o.dir == "" {
		o.dir = sharedSessionWorkspace
		if o.dir == "" {
			o.dir = t.TempDir()
		}
	}
	profile := o.profile
	if profile == nil {
		profile = NewOpenAIProfile("gpt-5.2")
	}
	if profile.ConfiguredCheapModel() == "" {
		profile = withTestSessionNamer(o.client, profile)
	}
	cfg := o.cfg
	if !o.cfgSet {
		cfg = SessionConfig{MaxSubagentDepth: 1}
		// No ambient personal doc: the default fixture points AgentsDocPath
		// at an isolated path that does not exist, so a <config
		// root>/AGENTS.md in the test environment can never leak into the
		// session's cached instruction docs. LoadUserDoc treats a missing
		// file as absent, so the path itself never needs creating. An
		// explicit cfg is the caller's own answer and is left untouched.
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	if o.stateDir != "" {
		cfg.StateDir = o.stateDir
	}
	cfg.testOnly.skipGitSnapshot = !o.environmentSnapshot
	if o.clock != nil {
		cfg.clock = o.clock
	}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	env := o.env
	if env == nil {
		env = execenv.NewLocalExecutionEnvironment(o.dir)
	}
	sess, err := NewSession(o.client, profile, env, cfg)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

type restoreOpts struct {
	client  *llm.Client
	profile *provider.Profile
	env     execenv.ExecutionEnvironment
	cfg     RestoreSessionConfig
}

type restoreOpt func(*restoreOpts)

func withRestoreClient(c *llm.Client) restoreOpt { return func(o *restoreOpts) { o.client = c } }
func withRestoreProfile(p *provider.Profile) restoreOpt {
	return func(o *restoreOpts) { o.profile = p }
}
func withRestoreEnv(env execenv.ExecutionEnvironment) restoreOpt {
	return func(o *restoreOpts) { o.env = env }
}
func withRestoreConfig(cfg RestoreSessionConfig) restoreOpt {
	return func(o *restoreOpts) { o.cfg = cfg }
}

// restoreSession restores the session meta describes from stateDir, failing
// the test on error and registering Close with t.Cleanup. Without options it
// restores with meta's model on a scripted "openai" client in a fresh temp
// workspace.
func restoreSession(t *testing.T, stateDir string, meta schema.SessionMeta, opts ...restoreOpt) *Session {
	t.Helper()
	var o restoreOpts
	for _, fn := range opts {
		fn(&o)
	}
	client := o.client
	if client == nil {
		client = llm.NewClient()
		client.Register(newFakeAdapter("openai"))
	}
	profile := o.profile
	if profile == nil {
		profile = NewOpenAIProfile(meta.Model)
	}
	env := o.env
	if env == nil {
		env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	}
	cfg := o.cfg
	cfg.StateDir = stateDir
	sess, err := RestoreSessionFromMetaWithConfig(client, profile, env, meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// restoreBareResumeSubagent restores the session that meta names with an empty
// spawn carrier: spawn is never persisted (json:"-"), so only the persisted
// meta.IsSubagent flag reports the session kind. It is the unit-level shape a
// bare `serve --resume <delegate-id>` produces today (#4196, spec §7.1), built
// by restoring from meta rather than by driving the resume command. meta
// supplies the persisted identity and config snapshot; restoreCfg configures
// the restore.
//
// It asserts the premise every caller depends on: a live spawn parent would let
// isSubagentSession() answer true from the carrier alone, and a non-zero depth
// would let the pre-#4190 `s.depth > 0` line answer true, so either would let a
// caller's check pass without exercising the persisted flag.
func restoreBareResumeSubagent(t *testing.T, meta schema.SessionMeta, restoreCfg RestoreSessionConfig) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile(meta.Model),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, restoreCfg)
	if err != nil {
		t.Fatalf("restore bare-resume subagent: %v", err)
	}
	t.Cleanup(restored.Close)
	if restored.cfg.spawn.parentSessionID != "" || restored.depth != 0 {
		t.Fatalf("test setup: restore carrier is not the bare-resume shape (spawn parent %q, depth %d)",
			restored.cfg.spawn.parentSessionID, restored.depth)
	}
	return restored
}

// registryClient builds a client whose resolutions come from the fixture
// registry extended with instances, with no user layer, no cache, and no
// environment. Supplied adapters are registered as overrides, and an adapter
// name the registry does not already know is injected as an instance so the
// profile for it resolves. Every remaining instance the registry knows (the
// credential-less implicit ones included) gets a mute fake, so no test client
// can reach a real transport.
func registryClient(t *testing.T, instances map[string]registry.Provider, adapters ...llm.ProviderAdapter) *llm.Client {
	t.Helper()
	return registryClientAt(t, "", instances, nil, adapters...)
}

// registryClientAt is registryClient with the two additions a session test that
// dispatches for real needs: stateDir holds the continuation scope secret the
// plan is keyed from, and the instances named in live keep their own transport
// instead of the mute fake, so the session reaches its httptest server.
func registryClientAt(t *testing.T, stateDir string, instances map[string]registry.Provider, live []string, adapters ...llm.ProviderAdapter) *llm.Client {
	t.Helper()
	merged := map[string]registry.Provider{}
	maps.Copy(merged, instances)
	for _, a := range adapters {
		name := a.Name()
		if _, ok := merged[name]; ok {
			continue
		}
		if _, ok := testRegistryInstances()[name]; ok {
			continue
		}
		merged[name] = adapterInstance(name)
	}
	r := testRegistry(t)
	if len(merged) > 0 {
		var err error
		if r, err = testRegistryWith(merged); err != nil {
			t.Fatalf("registryClient: %v", err)
		}
	}
	c := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateDir))
	covered := map[string]bool{}
	for _, a := range adapters {
		c.Register(a)
		covered[a.Name()] = true
	}
	for _, name := range live {
		covered[name] = true
	}
	for _, inst := range r.Instances() {
		if !covered[inst.Name] {
			c.Register(&fakeAdapter{name: inst.Name})
		}
	}
	return c
}

// resolveClientProfile resolves ref on the client's own registry, so the
// session's profile is the row that client will dispatch on.
func resolveClientProfile(t *testing.T, client *llm.Client, ref string) *provider.Profile {
	t.Helper()
	p, err := provider.Resolve(client.Registry(), ref)
	if err != nil {
		t.Fatalf("resolve %q: %v", ref, err)
	}
	return p
}

// adapterInstance is the registry entry a test adapter's name needs when it is
// not a curated id: an unreachable openai-compatible gateway, so a profile for
// it resolves and only the override ever serves it. The name rides in the host
// so a stray request names the adapter it escaped from.
func adapterInstance(name string) registry.Provider {
	return registry.Provider{
		Base: "openai-compatible", APIKey: "test",
		Transport: registry.Transport{BaseURL: "http://" + name + ".test.invalid/v1"},
	}
}

// --- turn driving ---

// tripwireCtx returns the standard turn context for scripted-adapter tests.
func tripwireCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// --- request and history text ---

func requestText(req llm.Request) string {
	parts := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		parts = append(parts, msg.Text())
	}
	return strings.Join(parts, "\n---\n")
}

func sessionHistoryText(sess *Session) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	parts := make([]string, 0, len(sess.history))
	for _, turn := range sess.history {
		parts = append(parts, turn.Message.Text())
	}
	return strings.Join(parts, "\n---\n")
}

func requireRequestContainsInOrder(t *testing.T, req llm.Request, needles ...string) {
	t.Helper()
	text := requestText(req)
	pos := 0
	for _, needle := range needles {
		i := strings.Index(text[pos:], needle)
		if i < 0 {
			t.Fatalf("request text missing %q after offset %d; text:\n%s", needle, pos, text)
		}
		pos += i + len(needle)
	}
}

func requestContainsText(req llm.Request, want string) bool {
	for _, message := range req.Messages {
		if strings.Contains(message.Text(), want) {
			return true
		}
	}
	return false
}

// requestsContain reports whether any text content part across any recorded
// request message contains every wanted substring.
func requestsContain(reqs []llm.Request, wants ...string) bool {
	for _, r := range reqs {
		for _, m := range r.Messages {
			text := m.Text()
			all := true
			for _, w := range wants {
				if !strings.Contains(text, w) {
					all = false
					break
				}
			}
			if all {
				return true
			}
		}
	}
	return false
}

// --- tool results ---

// findToolResult returns the tool result for callID in req, or nil.
func findToolResult(req llm.Request, callID string) *llm.ToolResultData {
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return part.ToolResult
			}
		}
	}
	return nil
}

func toolResultTextForCall(req llm.Request, callID string) string {
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return fmt.Sprint(part.ToolResult.Content)
			}
		}
	}
	return ""
}

// requestToolResult returns req's tool result content for callID.
func requestToolResult(req llm.Request, callID string) string {
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return fmt.Sprint(part.ToolResult.Content)
			}
		}
	}
	return ""
}

func findRequestToolResult(messages []llm.Message, callID string) *llm.ToolResultData {
	for _, message := range messages {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return part.ToolResult
			}
		}
	}
	return nil
}

func liveDelegateToolResult(req llm.Request, id string) (llm.ToolResultData, bool) {
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == id {
				return *part.ToolResult, true
			}
		}
	}
	return llm.ToolResultData{}, false
}

// --- deterministic clock ---

// freezeClock pins the manager to the same instant as a new fake clock.
// Set it before manager goroutines start reading jm.now.
func freezeClock(jm *jobManager) time.Time {
	jm.now = agenttest.ClockStart
	return jm.now()
}

// freezeClockAt pins a job manager's clock to a specific instant.
func freezeClockAt(jm *jobManager, at time.Time) {
	jm.now = func() time.Time { return at }
}

// --- persistence fault injection ---

// failAppendN makes the next n appends of the given event kind fail before the
// seam heals and delegates to the real store, exercising the durable-retry
// paths. It returns the attempt counter (incremented once per matching-kind
// append) so callers can assert the retry actually happened. Sites that assert
// on the injected error's identity keep their own closure instead.
func failAppendN(jm *jobManager, kind jobstore.EventKind, n int) *atomic.Int32 {
	var attempts atomic.Int32
	orig := jm.appendEvent
	err := fmt.Errorf("injected %s append failure", kind)
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == kind && attempts.Add(1) <= int32(n) {
			return err
		}
		return orig(e)
	}
	return &attempts
}

// drainEvents starts a goroutine that drains the session's event channel to
// prevent blocking. Returns a function that stops draining and returns all
// collected events.
func drainEvents(sess *Session) func() []events.SessionEvent {
	var evs []events.SessionEvent
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		for ev := range sess.Events() {
			mu.Lock()
			evs = append(evs, ev)
			mu.Unlock()
		}
		close(done)
	}()
	return func() []events.SessionEvent {
		<-done
		mu.Lock()
		defer mu.Unlock()
		return evs
	}
}

// drainEventsLossless collects every event without the best-effort channel's
// full-buffer drops, for tests asserting exact event counts.
func drainEventsLossless(sess *Session) func() []events.SessionEvent {
	var evs []events.SessionEvent
	var mu sync.Mutex
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		mu.Lock()
		evs = append(evs, ev)
		mu.Unlock()
	}, func() { close(done) })
	return func() []events.SessionEvent {
		<-done
		mu.Lock()
		defer mu.Unlock()
		return evs
	}
}

// drainPendingEvents takes every event the session has already published,
// without waiting for another.
func drainPendingEvents(sess *Session) []events.SessionEvent {
	var drained []events.SessionEvent
	for {
		select {
		case event := <-sess.Events():
			drained = append(drained, event)
		default:
			return drained
		}
	}
}

func captureSessionEvents(sess *Session) <-chan []events.SessionEvent {
	result := make(chan []events.SessionEvent, 1)
	go func() {
		var captured []events.SessionEvent
		for event := range sess.Events() {
			captured = append(captured, event)
		}
		result <- captured
	}()
	return result
}

// captureEvents records the session's events until stop closes the session
// and drains the channel.
func captureEvents(s *Session) (seen *[]events.SessionEvent, stop func()) {
	evs := &[]events.SessionEvent{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range s.Events() {
			*evs = append(*evs, ev)
		}
	}()
	return evs, func() { s.Close(); <-done }
}

// collectEvents drains Events() channel into a slice.
// Returns a pointer to the slice so the goroutine's appends are visible to the caller.
func collectEvents(sess *Session) (*[]events.SessionEvent, *sync.Mutex, <-chan struct{}) {
	evs := &[]events.SessionEvent{}
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		for ev := range sess.Events() {
			mu.Lock()
			*evs = append(*evs, ev)
			mu.Unlock()
		}
		close(done)
	}()
	return evs, &mu, done
}

func drainSessionEvents(sess *Session) {
	go func() {
		for range sess.Events() {
		}
	}()
}

// transcriptWarningOrderingDrainAll closes sess and returns every event on
// its stream in emission order (mirrors mcpWarningFlushDrainAll).
func transcriptWarningOrderingDrainAll(t *testing.T, sess *Session) []events.SessionEvent {
	t.Helper()
	sess.Close()
	var evs []events.SessionEvent
	for ev := range sess.Events() {
		evs = append(evs, ev)
	}
	return evs
}

// Helpers that only tests call. They are state-machine and projection seams the
// behavior tests drive directly; production reaches the same state through
// other entry points, so they live here instead of in the shipped package.

// watchSendStateLess and watchSendKeyLess are comparator assertions for the
// state-machine and fuzz harnesses. Production code uses the compare functions.
func watchSendStateLess(a, b *jobstore.WatchSendState) bool {
	return watch.CompareState(a, b) < 0
}

func watchSendKeyLess(a, b jobstore.WatchSendKey) bool {
	return watch.CompareKey(a, b) < 0
}

// recordWatchSendPending retains the pure runtime-state transition used by the
// state-machine harnesses. Production persistence uses planWatchSendPending,
// fsyncs its event, and calls commitWatchSendPendingRecord only afterward.
func (jm *jobManager) recordWatchSendPending(state jobstore.WatchSendState, d watchSendDelivery) watchSendPendingRecord {
	record := jm.planWatchSendPending(state, d)
	jm.commitWatchSendPendingRecord(record, d.allowAfterTerminalExpiry)
	return record
}

// LiveWatchesForDescendant returns the live watch rows visible to the descendant
// session sessionID, so its own thread row can carry them. Today a session's
// watches are projected only onto its own row by the daemon's status sampler;
// a subagent session's watches reached no row at all, because the root's status
// is the only one the daemon projects. This resolves the descendant through the
// manager that owns children and delegates to that child's own liveWatchStatuses,
// so isolation matches the root's: a receiver watch the child holds for an
// ancestor is filtered out here (it belongs on the ancestor's row), and a
// keyless watch the child owns never surfaces on an ancestor's projection. The
// root is not its own descendant, so a root (or unknown) session ID returns nil.
// A KNOWN descendant with no watches is a third case: it returns a NON-nil empty
// slice, because the list path must be able to tell "this descendant has no
// watches now" from "this ID is not a descendant I can see". nil therefore means
// only the root, an empty ID, or an unknown ID.
//
// This is sampled on read, not cached: watch state changes without a per-child
// app event on this daemon, so the caller re-derives it on every list/read. The
// walk itself is LiveWatchRowsForSessions', so a single-ID caller and a page
// caller can never disagree about which sessions are answerable. The page walk is
// the production entry point; this single-ID form and LiveWatchesForSession below
// are reached only from tests, which pin the page's contracts through these
// narrower seams.
func (s *Session) LiveWatchesForDescendant(sessionID string) []WatchStatusInfo {
	if s == nil || sessionID == "" || sessionID == s.ID() {
		return nil
	}
	return s.LiveWatchRowsForSessions([]string{sessionID})[sessionID]
}

// LiveWatchesForSession resolves a row's thread ID to the live watch rows that
// belong on it, so a thread LIST read can refresh watches that changed with no
// per-thread app event. It is the broader sibling of LiveWatchesForDescendant:
// that one keeps its narrower contract (the root is not its own descendant, so
// it returns nil for the root), while this one also answers for the root's own
// row, carrying every manager that holds a watch for that session -- including a
// receiver watch a descendant session holds for it.
//
// This is NOT the set Session.DetailedStatus().Watches carries, and must not be
// replaced by it: that facet is the session's own manager only, by the
// envelope-sampling contract (a sampled method may take this session's mu and
// nothing else, so it cannot reach a descendant's manager). The receiver rollup
// therefore reaches a row from the LIST path (cmd/evener/serve.go), which samples
// here. Dropping that sampling makes "watch my child's long-running job"
// invisible on both sessions' rows.
//
// An empty answer for the root is non-nil: the caller merges only a nil answer
// as "no fresh sample, leave the cached projection alone", so a non-nil empty
// slice is how a watch cleared since the last diagnostics refresh leaves the
// row. A known descendant with no watches is likewise non-nil empty, exactly as
// the root's is, so a descendant cleared since the last refresh leaves its row
// too. An unknown or empty ID stays nil (LiveWatchesForDescendant's own
// behavior).
func (s *Session) LiveWatchesForSession(sessionID string) []WatchStatusInfo {
	if s == nil || sessionID == "" {
		return nil
	}
	return s.LiveWatchRowsForSessions([]string{sessionID})[sessionID]
}

// liveWatchStatuses aggregates every live manager that can hold a config whose
// receiver is THIS session: its own manager plus the stable watch-source
// sessions (stableWatchSourceSessions), the same set the #655 stop inventory
// scans. A receiver watch on a descendant's job lives in that descendant's job
// manager with this session recorded as the receiver, so reading only
// s.jobManager made it invisible to both sessions - the exact "watch my child's
// long-running job" case this feature exists for.
func (s *Session) liveWatchStatuses() []WatchStatusInfo {
	if s == nil {
		return nil
	}
	// Answered from the same page walk the list path uses, so the two cannot
	// disagree about which rows are this session's. A known session with no
	// watches keeps the non-nil empty answer its siblings document
	// (TestLiveWatchesForSessionEmptyRootIsNotEmptyAnswer pins it for the public
	// seams): nil means "this session cannot be answered for", never "it has no
	// watches now".
	rows, ok := s.LiveWatchRowsForSessions([]string{s.ID()})[s.ID()]
	if !ok {
		return nil
	}
	return rows
}
func (s *Session) launchCompactionNamer(ctx context.Context, turn schema.Turn) {
	s.launchCompactionNamerGated(ctx, turn, naming.UngatedFoldRevision)
}

func (s *Session) nameSessionFromCompactionTurn(ctx context.Context, turn schema.Turn) error {
	return s.nameSessionFromCompactionTurnGated(ctx, turn, naming.UngatedFoldRevision)
}

func (s *Session) readMemoryIndex(scope string) memoryview.Projection {
	p, _ := s.memory.ReadScope(context.Background(), s.memoryHost(), s.memoryDeps(), scope, nil)
	return p
}

// memoryBaselineFor returns the index the session already knows for scope.
func (s *Session) memoryBaselineFor(scope string) (memoryview.Baseline, bool) {
	return s.memory.Baseline(scope)
}

// memoryFlightOf returns the scope's index read in flight, or nil.
func (s *Session) memoryFlightOf(scope string) *memoryview.IndexFlight {
	flight, _ := s.memory.Flight(scope)
	return flight
}

func (s *Session) defaultToolNamesForAgent(agent plugin.Agent) []string {
	var registered map[string]bool
	if s.reg != nil {
		registered = s.reg.RegisteredNames()
	}
	return s.providerVisibleToolNames(s.canonicalToolsForAgent(registered, agent))
}

func (jm *jobManager) setParentJobID(jobID string) {
	jm.mu.Lock()
	jm.parentJobID = jobID
	jm.mu.Unlock()
}

func delegateQuietAttentionID(lease delegateLease) string {
	return delegateQuietAttentionIDForStretch(lease, 1)
}

func (c *delegateTreeController) completionSnapshot(lease delegateLease) (delegateCompletionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	evidence, err := c.completionEvidenceLocked(lease)
	if err != nil {
		return delegateCompletionSnapshot{}, err
	}
	facts := evidence.Facts()
	return delegateCompletionSnapshot{
		requirement:  facts.Requirement,
		outcome:      facts.Outcome,
		terminalSeen: facts.TerminalSeen,
		fallback:     evidence.Fallback(),
	}, nil
}

func (c *delegateTreeController) capacityInUse() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnsInUse, c.drivesInUse
}

func (s *Session) communicateStructuredResult() (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.comm.structured, s.comm.structured != nil
}

func (c *delegateTreeController) noteDelegateAttention(delegateID, attentionID string) bool {
	if c == nil {
		return false
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return false
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noteDelegateAttentionLockedForTest(delegateID, attentionID)
}

func (c *delegateTreeController) nextIdleDelegateAttention() (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextIdleDelegateAttentionLocked()
}

func jobWatchTool(s *Session, args map[string]any, maxChars int) (any, error) {
	return jobWatchToolWithContext(context.Background(), s, args, maxChars)
}

func (s *Session) completeClientMutationInterruptedTurn(clientMutationID string) error {
	_, err := s.completeClientMutationTurnWithState(clientMutationID, "interrupted")
	return err
}

func (jm *jobManager) shellTerminal(run *job.Run, exitCode int, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	return jm.shellTerminalWithSignal(run, exitCode, "", timedOut, waitErr)
}

func (jm *jobManager) watchCount() int {
	return len(jm.watchStatusSnapshots())
}

// resolveLiveModelProfile fills profile's live model metadata (context window,
// reasoning support, etc.) from client's model listing when available.
// Fails open (returns profile unchanged) on a nil client/profile or any
// enumeration error — used by callers that don't need the enumerated list or
// fetch result; resolveLiveModelProfileValidated is the membership-checking
// counterpart used by NewSession.
func resolveLiveModelProfile(ctx context.Context, client *llm.Client, profile *provider.Profile) *provider.Profile {
	filled, _ := fillLiveModelMetadata(ctx, client, profile)
	return filled
}

// writeTranscript records a turn in the durable transcript, holding it if the
// session has not yet decided whether it has one.
func (s *Session) writeTranscript(t schema.Turn) error {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.writeTranscriptLocked(t)
}

// writeTranscriptDurable is writeTranscript with an fsync before returning.
func (s *Session) writeTranscriptDurable(t schema.Turn) error {
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		return s.writeTranscriptDurableLocked(t)
	}()
	s.surfaceTranscriptWarnings()
	return err
}

// Test shims for building provider profiles from package agent.
//
// Profile and its constructors live in agent/provider. Agent tests build
// profiles by resolving a reference on testRegistry: one hermetic registry
// carrying the curated instances the fixtures name plus the two custom shapes
// (a chat-completions gateway and spec §14.1's OpenRouter-over-Anthropic
// recipe). Loading parses the embedded catalog, so registries are memoized per
// distinct instance set — a test binary pays for each shape once.

// The profile decorators are re-exported so existing tests need not qualify
// every call.
var (
	NewOpenAIProfile = provider.NewOpenAIProfile
	WithCheapModel   = provider.WithCheapModel
	// WithCommunicateOutputSchema keeps the historical one-return shape for
	// tests that bind valid schemas; the profile API now reports an invalid
	// schema, which no test using this alias expects, so it panics instead of
	// silently dropping the bind.
	WithCommunicateOutputSchema = func(p *provider.Profile, outputSchema map[string]any) *provider.Profile {
		bound, err := provider.WithCommunicateOutputSchema(p, outputSchema)
		if err != nil {
			panic(err)
		}
		return bound
	}
	WithAllowedDecisions = provider.WithAllowedDecisions
)

// testRegistryInstances are the fixture instances. A name that matches a
// registry id inherits it, so a curated instance needs nothing but a key; a
// custom name needs a base, a transport, and a key.
func testRegistryInstances() map[string]registry.Provider {
	return map[string]registry.Provider{
		"anthropic":       {APIKey: "test"},
		"google":          {APIKey: "test"},
		"minimax":         {APIKey: "test"},
		"kimi-for-coding": {APIKey: "test"},
		"openrouter":      {APIKey: "test"},
		"ollama":          {},
		"kimi":            {Base: "moonshotai", APIKey: "test"},
		"glm":             {Base: "zai", APIKey: "test"},
		// Two openai instances under user-assigned names: the renamed-instance
		// lifecycle the integration tests drive.
		"work":  {Base: "openai", APIKey: "test"},
		"work2": {Base: "openai", APIKey: "test"},
		// A gateway speaking chat-completions behind the openai id.
		"gw": {
			Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
			APIKey: "test", Transport: registry.Transport{BaseURL: "https://gw.example.com/v1"},
			DefaultModel: "glm-5", CheapModel: "glm-5-flash",
		},
		// Spec §14.1: OpenRouter reached over the Anthropic protocol, so every
		// model it serves is an Anthropic-surface model.
		"orclaude": {
			Base: "openrouter", Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceAnthropic,
			APIKey: "test",
		},
	}
}

// testRegistryStateRoot is a path that does not exist: the fixtures must never
// read a developer's OAuth records or catalog cache, and nothing writes here.
var testRegistryStateRoot = sync.OnceValue(func() string {
	dir, err := os.MkdirTemp("", "evener-agent-registry-*")
	if err != nil {
		return filepath.Join(os.TempDir(), "evener-agent-registry-absent")
	}
	_ = os.RemoveAll(dir)
	return dir
})

var (
	testRegistryMu    sync.Mutex
	testRegistryCache = map[string]*registry.Registry{}
)

// testRegistryWith loads the fixture registry with extra instances merged in,
// memoized per distinct instance set.
func testRegistryWith(extra map[string]registry.Provider) (*registry.Registry, error) {
	instances := testRegistryInstances()
	maps.Copy(instances, extra)
	return testRegistryOf(instances)
}

func testRegistryOf(instances map[string]registry.Provider) (*registry.Registry, error) {
	key, err := json.Marshal(instances)
	if err != nil {
		return nil, err
	}
	testRegistryMu.Lock()
	defer testRegistryMu.Unlock()
	if r, ok := testRegistryCache[string(key)]; ok {
		return r, nil
	}
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(testRegistryStateRoot()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		return nil, err
	}
	testRegistryCache[string(key)] = r
	return r, nil
}

// testRegistry is the fixture registry every agent profile helper resolves on.
func testRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	r, err := testRegistryWith(nil)
	if err != nil {
		t.Fatalf("testRegistry: %v", err)
	}
	return r
}

// mustTestRegistry is testRegistry for the profile helpers, which have no
// *testing.T: a fixture registry that fails to load is a broken fixture.
func mustTestRegistry(extra map[string]registry.Provider) *registry.Registry {
	r, err := testRegistryWith(extra)
	if err != nil {
		panic("agent: test registry: " + err.Error())
	}
	return r
}

// mustTestRegistryOnly is mustTestRegistry without the fixture instances. A
// session with real I/O asks every instance it can delegate to for its models,
// and the fixtures name public endpoints.
func mustTestRegistryOnly(instances map[string]registry.Provider) *registry.Registry {
	r, err := testRegistryOf(instances)
	if err != nil {
		panic("agent: test registry: " + err.Error())
	}
	return r
}

// resolveTestProfile resolves instance/model on the fixture registry, adding
// the instance first when the fixture does not already carry it.
func resolveTestProfile(instance string, extra map[string]registry.Provider, model string) *provider.Profile {
	p, err := provider.Resolve(mustTestRegistry(extra), instance+"/"+model)
	if err != nil {
		panic("resolveTestProfile: " + err.Error())
	}
	return p
}

func newAnthropicProfile(model string) *provider.Profile {
	return resolveTestProfile("anthropic", nil, model)
}

func newGeminiProfile(model string) *provider.Profile {
	return resolveTestProfile("google", nil, model)
}

func newMiniMaxProfile(model string) *provider.Profile {
	return resolveTestProfile("minimax", nil, model)
}

func newOpenRouterAnthropicProfile(model string) *provider.Profile {
	return resolveTestProfile("orclaude", nil, model)
}

func newKimiAnthropicProfile(model string) *provider.Profile {
	return resolveTestProfile("kimi-for-coding", nil, model)
}

// newOpenAICompatProfile resolves a generic-surface, chat-completions instance
// by name. The window argument the old constructor took is gone: a row's
// window is the registry's, and withContextWindow overrides it.
func newOpenAICompatProfile(id, model string, _ int) *provider.Profile {
	return resolveTestProfile(id, openAICompatInstance(id), model)
}

// openaiInstance is the openai instance pointed at a test server, for the
// session tests that dispatch over the Responses protocol for real.
func openaiInstance(srvURL string) registry.Provider {
	return registry.Provider{Base: "openai", APIKey: "test-key", Transport: registry.Transport{BaseURL: srvURL}}
}

// openAICompatInstance is the instance an openai-compatible fixture id needs
// when the fixture registry does not already carry it: a custom gateway.
func openAICompatInstance(id string) map[string]registry.Provider {
	if _, ok := testRegistryInstances()[id]; ok {
		return nil
	}
	return map[string]registry.Provider{id: {
		Base: "openai-compatible", APIKey: "test",
		Transport: registry.Transport{BaseURL: "https://" + id + ".example.com/v1"},
	}}
}

// namedInstanceProfile resolves model on an instance called name that is
// backed by base. It is the registry-native form of a user-assigned instance
// name, which the deleted WithProviderID used to fake.
func namedInstanceProfile(name, base, model string) *provider.Profile {
	return resolveTestProfile(name, map[string]registry.Provider{name: {Base: base, APIKey: "test"}}, model)
}

// baseProviderProfile resolves model on the base provider itself, under its
// own id. It is the reference a named instance's inherited facts are measured
// against, so a catalog refresh moves both sides together.
func baseProviderProfile(base, model string) *provider.Profile {
	return resolveTestProfile(base, map[string]registry.Provider{base: {APIKey: "test"}}, model)
}

// namedOpenAIInstanceProfile is the fixture's renamed-openai instance profile:
// an instance whose name differs from the provider id behind it.
func namedOpenAIInstanceProfile(name, model string) *provider.Profile {
	return resolveTestProfile(name, nil, model)
}

// withEffortLevels returns a copy of p whose row advertises the given effort
// ladder. It stands in for what a live listing does to a profile: the registry
// merges the advertised levels and the profile rebuilds from the record.
func withEffortLevels(p *provider.Profile, levels ...string) *provider.Profile {
	res := p.Resolved()
	res.Caps.EffortValues = levels
	res.Caps.Reasoning = new(true)
	return p.WithResolved(res)
}

// withWebSearch returns a copy of p whose row does (or does not) serve
// provider-native web search.
func withWebSearch(p *provider.Profile, on bool) *provider.Profile {
	res := p.Resolved()
	res.Caps.WebSearch = new(on)
	return p.WithResolved(res)
}

// withContextWindow returns a copy of p whose record names an n-token window,
// by replacing the window in its record (provenance is left as it was).
// n <= 0 returns p unchanged.
func withContextWindow(p *provider.Profile, n int) *provider.Profile {
	if n <= 0 {
		return p
	}
	res := p.Resolved()
	res.Caps.ContextWindow = &n
	return p.WithResolved(res)
}

// testProfile builds a profile for the given instance and model, with the
// context window overridden when contextWindow > 0. The common fixture for
// context-manager, strategy, and transcript tests.
func testProfile(instance, model string, contextWindow int) *provider.Profile {
	p := resolveTestProfile(instance, nil, model)
	if contextWindow > 0 {
		p = withContextWindow(p, contextWindow)
	}
	return p
}

// toStringSlice converts a JSON-schema array field (either []string directly or
// []any after a JSON round-trip) to []string, for asserting on tool-schema
// fields in tests.
func toStringSlice(v any) []string {
	switch val := v.(type) {
	case []string:
		return val
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// testOpenAICompatProfile builds a generic-surface chat-completions profile
// with the given instance id, model, and window.
func testOpenAICompatProfile(id, model string, contextWindow int) *provider.Profile {
	p := newOpenAICompatProfile(id, model, 0)
	if contextWindow > 0 {
		p = withContextWindow(p, contextWindow)
	}
	return p
}

// mustNewSessionLog is a test helper that creates a sessionlog.SessionLog or
// fails the test.
func mustNewSessionLog(t *testing.T, path string) *sessionlog.SessionLog {
	t.Helper()
	log, err := sessionlog.NewSessionLog(path)
	if err != nil {
		t.Fatalf("NewSessionLog(%q): %v", path, err)
	}
	return log
}

// toolResultContent returns the first string tool-result content in a turn, or
// "" if none. Used by transcript assertions.
func toolResultContent(t schema.Turn) string {
	for _, p := range t.Message.Content {
		if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
			if s, ok := p.ToolResult.Content.(string); ok {
				return s
			}
		}
	}
	return ""
}

var updateWireFixtures = flag.Bool("update-wire", false,
	"rewrite the agent/testdata/*wire corpora from the current producers")

// wireFixtureStart is the instant every corpus's turns and runs start from,
// so the recorded times never depend on the clock.
var wireFixtureStart = time.Date(2026, 9, 28, 20, 0, 0, 0, time.UTC)

// checkWireFixture encodes value as a corpus and pins it to path, relative to
// the agent package: -update-wire rewrites the file, and otherwise any drift
// fails with both versions. readers names the tests to re-run after a
// regeneration.
func checkWireFixture(t *testing.T, path string, value any, readers string) {
	t.Helper()
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
	agenttest.CheckGolden(t, path, append(encoded, '\n'), *updateWireFixtures,
		fmt.Sprintf("Regenerate with `go test ./agent -run 'WireFixtures$' -update-wire`, then re-run %s.", readers))
}

// TestRoundRecorder_FallbackTrickleNeverShadowsPrimaryPartial drives the real
// chain: the primary streams a long draft before dying mid-stream, the first
// fallback trickles a few bytes before dying the same way, and the second
// fallback is rejected at open. The round's salvage must be the primary's
// draft, and the steering group must be the primary — not whichever group
// happened to fail last.
func TestRoundRecorder_FallbackTrickleNeverShadowsPrimaryPartial(t *testing.T) {
	t.Parallel()
	primaryDraft := strings.Repeat("draft ", 200)
	const trickle = "he"
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "cut off", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"fallback-c": llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil),
		},
		script: map[string]func(*llm.ChanStream){
			"primary":    streamThenFail(primaryDraft, permErr),
			"fallback-b": streamThenFail(trickle, permErr),
		},
	}
	sess := unhealthyChainSession(t, a)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err == nil {
		t.Fatal("callModelWithFallback: got nil error, want the exhausted chain's last error")
	}

	rec := sess.roundSalvageRecorder()
	if rec == nil {
		t.Fatal("currentRoundRecord = nil, want the round's recorder")
	}
	if rec.GroupCount() != 3 {
		t.Fatalf("recorded groups = %d, want 3 (primary, fallback-b, fallback-c)", rec.GroupCount())
	}
	partial, from := rec.BestSalvage()
	if from == nil || partial == nil {
		t.Fatalf("BestSalvage = (%+v, %+v), want the primary group's draft", partial, from)
	}
	if from.Model != "primary" {
		t.Fatalf("salvage group = %q, want primary", from.Model)
	}
	if partial.Text() != primaryDraft {
		t.Fatalf("salvage text = %q, want the primary's draft", partial.Text())
	}
	if g := rec.SteeringGroup(); g == nil || g.Model != "primary" {
		t.Fatalf("SteeringGroup = %+v, want the primary group", g)
	}
	if !rec.HasConsumePhaseFailure() {
		t.Fatal("HasConsumePhaseFailure = false, want true (both streaming groups died mid-stream)")
	}
	// The chain walked on to fallback-c, which was rejected at open: it ran
	// last and contributed no salvage of its own.
	if sample := rec.QuotaSample(); sample.Model != "fallback-c" {
		t.Fatalf("last group = %q, want fallback-c (rejected at open)", sample.Model)
	}

	// Settling the round persists the primary's draft, and steers with the
	// draft-reuse wording that only a substantial salvage earns. The same
	// evidence composed over the fallback's trickle instead renders the
	// fragment wording, so the persisted steering proves the salvage carried
	// the draft's bytes rather than the trickle's or the rejected group's.
	before := len(sessionHistory(sess))
	sess.settleFailedRound(err)
	hist := sessionHistory(sess)
	if len(hist) != before+2 {
		t.Fatalf("settlement persisted %v, want a salvage turn and a steering turn", settledKinds(hist[before:]))
	}
	if got := hist[before].Message.Text(); got != primaryDraft {
		t.Errorf("salvaged turn carried %d bytes, want the %d-byte primary draft", len(got), len(primaryDraft))
	}
	steering := hist[before+1].Message.Text()
	if got := model.ComposeFailureSteering(rec, err, len(primaryDraft), sess.resultToolName()); got != steering {
		t.Errorf("persisted steering = %q, want the composition over the draft's bytes: %q", steering, got)
	}
	// The draft wording does not name a size; a fragment report does. The same
	// evidence over another substantial salvage must compose the identical
	// text, while the trickle's bytes compose something else.
	if other := model.ComposeFailureSteering(rec, err, len(primaryDraft)+4096, sess.resultToolName()); other != steering {
		t.Errorf("persisted steering = %q, varies with the salvage's size, want the size-independent draft wording: %q", steering, other)
	}
	if trickleSteering := model.ComposeFailureSteering(rec, err, len(trickle), sess.resultToolName()); trickleSteering == steering {
		t.Errorf("persisted steering = %q, equals the wording for a %d-byte fragment salvage", steering, len(trickle))
	}
}

// TestRoundRecorder_EmptyRecorderSettlesNothing: a round that dies before its
// first model call — a pre-flight failure, a spawn error, a tool gate — leaves
// the recorder with zero groups. The salvage accessors must read that as
// "nothing happened" rather than indexing into an empty slice, and both
// settlement paths must persist nothing: no salvage, no steering, and above all
// no phantom assistant turn claiming the model produced output it never
// produced.
func TestRoundRecorder_EmptyRecorderSettlesNothing(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.beginRoundRecorder()

	rec := sess.roundSalvageRecorder()
	if rec == nil || rec.GroupCount() != 0 {
		t.Fatalf("recorder = %+v, want an empty one for a round that never called the model", rec)
	}
	if partial, from := rec.BestSalvage(); partial != nil || from != nil {
		t.Fatalf("BestSalvage on an empty recorder = (%+v, %+v), want (nil, nil)", partial, from)
	}
	if rec.HasConsumePhaseFailure() {
		t.Fatal("HasConsumePhaseFailure on an empty recorder = true, want false")
	}
	// A failure that never reached the provider is not a provider failure, so
	// the round is in the excluded class and settles nothing at all.
	abortErr := errors.New("round aborted before the model call")
	if got := model.ClassifySettlement(rec, abortErr, 0); got != model.SettleNone {
		t.Fatalf("ClassifySettlement on an empty recorder = %v, want SettleNone", got)
	}

	before := len(sessionHistory(sess))
	sess.settleFailedRound(abortErr)
	sess.settleInterruptedRound()

	hist := sessionHistory(sess)
	if len(hist) != before {
		t.Fatalf("settlement persisted %v on an empty recorder, want nothing", settledKinds(hist[before:]))
	}
}

// TestRoundRecorder_FreshPerRound: the recorder rides on the ROUND, so a
// multi-round turn never settles on a previous round's salvage — after two
// rounds the session holds only the second round's groups.
func TestRoundRecorder_FreshPerRound(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(shellExecCall("s1")) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	))
	drainSessionEvents(sess)

	if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	rec := sess.roundSalvageRecorder()
	if rec == nil {
		t.Fatal("currentRoundRecord = nil, want the last round's recorder")
	}
	if rec.GroupCount() != 1 {
		t.Fatalf("recorded groups = %d, want 1 (a per-turn recorder would have accumulated both rounds)", rec.GroupCount())
	}
}

// skillsLiveCredentialSource adapts the credentials store's file layer to
// registry.CredentialSource — exactly what cmdutil.StoreCredentialSource does
// for every production binary.
type skillsLiveCredentialSource struct{ store *credentials.Store }

func (s skillsLiveCredentialSource) Lookup(instance string) (string, bool) {
	if s.store == nil {
		return "", false
	}
	return s.store.Get(instance)
}

// skillsLiveCredentialsPath mirrors cmdutil.CredentialsPath (spec §10):
// EVENER_CREDENTIALS_CONFIG, else the sibling of the providers path, else the
// config root's credentials.toml. Duplicated here for the same reason
// liveeval.Paths duplicates cmdutil.ProvidersConfigPath: this eval harness
// stays free of a dependency on the cmd helper layer. Bare registry.Load()
// reads only the provider layer, so without this a key that lives only in the
// store would never reach the request.
func skillsLiveCredentialsPath(home, providersConfig string) string {
	if v, ok := envvars.EVENERCredentialsConfig.LookupEnv(); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if providersConfig != "" {
		return filepath.Join(filepath.Dir(providersConfig), "credentials.toml")
	}
	configHome := envvars.XDGConfigHome.Trimmed()
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "evener", "credentials.toml")
}

// integrationTestModel is the OpenAI model used by live integration tests.
// Codex/ChatGPT-account routes reject pinned snapshot IDs like
// "gpt-5-mini-2025-08-07" with HTTP 400, so we use the alias that's known to
// work via OAuth. Update here to retarget all live integration tests at once.
const integrationTestModel = "gpt-5.4-mini"

// intentionallyShortTimeout is the independent variable in
// TestIntegration_Timeout, not a hang guard: it must be far shorter than any
// real completion so ProcessInput is forced to return via context
// cancellation rather than success, proving the session honors ctx.
const intentionallyShortTimeout = 1 * time.Second

func skipWithoutAPIKey(t *testing.T) {
	t.Helper()
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run live agent integration tests")
	}
	if os.Getenv("OPENAI_API_KEY") == "" {
		t.Skip("OPENAI_API_KEY not set")
	}
}

func integrationSession(t *testing.T) *Session {
	t.Helper()
	client := liveRegistryClient(t)
	dir := t.TempDir()
	sess, err := NewSession(client, NewOpenAIProfile(integrationTestModel), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 20,
		MaxTurns:              5,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestIntegration_SimpleFileCreation(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	collectEvents := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "Create a file called hello.txt containing exactly 'Hello, World!' and nothing else. Do not include any extra newlines or whitespace.", nil)
	sess.Close()
	evs := collectEvents()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(sess.env.WorkingDirectory(), "hello.txt"))
	if err != nil {
		t.Fatalf("file not created: %v", err)
	}
	if strings.TrimSpace(string(data)) != "Hello, World!" {
		t.Fatalf("unexpected content: %q", string(data))
	}

	// Verify we got tool call events (the model used tools).
	var sawToolCall bool
	for _, ev := range evs {
		if ev.Kind == events.EventToolCallStart {
			sawToolCall = true
			break
		}
	}
	if !sawToolCall {
		t.Log("warning: no TOOL_CALL_START events observed (model may have responded without tools)")
	}
	t.Logf("file content: %q", string(data))
}

func TestIntegration_FileReadAndEdit(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	_ = drainEvents(sess)

	// Pre-create a file in the session's working directory.
	workDir := sess.env.WorkingDirectory()
	origContent := "The quick brown fox jumps over the lazy dog.\n"
	if err := os.WriteFile(filepath.Join(workDir, "story.txt"), []byte(origContent), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "Read the file story.txt, then edit it to replace 'fox' with 'cat'. Do not change anything else in the file.", nil)
	sess.Close()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(workDir, "story.txt"))
	if err != nil {
		t.Fatalf("reading edited file: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "cat") {
		t.Fatalf("edit not applied: %q", content)
	}
	if strings.Contains(content, "fox") {
		t.Fatalf("original text still present: %q", content)
	}
	t.Logf("edited content: %q", content)
}

func TestIntegration_ShellCommand(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	collectEvents := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := sess.ProcessInput(ctx, "Run the shell command: echo 'hello from shell'. Report the output.", nil)
	sess.Close()
	evs := collectEvents()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Verify the model called a shell tool by checking events.
	var shellCalled bool
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			// OpenAI profile maps "shell" to "exec_command"
			if d.ToolName == "shell" || d.ToolName == "exec_command" {
				shellCalled = true
				break
			}
		}
	}
	if !shellCalled {
		t.Fatalf("model did not call shell tool; output: %q", output)
	}

	// Verify the tool output contains the expected string.
	var sawHello bool
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ToolCallEndData); ok {
			if strings.Contains(d.Output, "hello from shell") {
				sawHello = true
				break
			}
		}
	}
	if !sawHello {
		t.Fatal("shell tool output did not contain 'hello from shell'")
	}
	t.Logf("output: %q", output)
}

func TestIntegration_LargeFileReadDoesNotCrash(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	_ = drainEvents(sess)

	// Create a large file (>50K chars) in the working directory.
	workDir := sess.env.WorkingDirectory()
	line := strings.Repeat("A", 100) + "\n"
	bigContent := strings.Repeat(line, 600) // ~60K chars
	if err := os.WriteFile(filepath.Join(workDir, "big.txt"), []byte(bigContent), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// The key assertion is that ProcessInput completes without crashing or
	// hanging, even though the file is very large.
	_, err := sess.ProcessInput(ctx, "Read the file big.txt and tell me how many lines it has.", nil)
	sess.Close()

	if err != nil {
		t.Fatalf("ProcessInput on large file: %v", err)
	}
	t.Log("large file read completed without crash")
}

func TestIntegration_Steering(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	collectEvents := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Queue steering before ProcessInput. The session drains steering at
	// the start of processOneInput, before the first LLM call.
	sess.Steer("IMPORTANT: Before doing anything else, create a file called steered.txt with the content 'steering works'.")

	_, err := sess.ProcessInput(ctx, "Create a file called main.txt with the content 'main task'.", nil)
	sess.Close()
	evs := collectEvents()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Verify steering was injected.
	var sawSteering bool
	for _, ev := range evs {
		if ev.Kind == events.EventSteeringInjected {
			sawSteering = true
			break
		}
	}
	if !sawSteering {
		t.Fatal("no STEERING_INJECTED event observed")
	}

	// Check that the steered file was created.
	workDir := sess.env.WorkingDirectory()
	data, err := os.ReadFile(filepath.Join(workDir, "steered.txt"))
	if err != nil {
		t.Fatalf("steered file not created: %v", err)
	}
	if !strings.Contains(string(data), "steering") {
		t.Fatalf("steered file has unexpected content: %q", string(data))
	}
	t.Logf("steered.txt content: %q", string(data))
}

func TestIntegration_Delegate(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)

	// Delegate flow needs more tool rounds: the parent calls delegate and may
	// inspect the resulting job while the delegated session uses several rounds.
	client := liveRegistryClient(t)
	dir := t.TempDir()
	sess, err := NewSession(client, NewOpenAIProfile(integrationTestModel), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 40,
		MaxTurns:              5,
	})
	if err != nil {
		t.Fatal(err)
	}
	collectEvents := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	_, err = sess.ProcessInput(ctx,
		"Use the delegate tool with the task: "+
			"'Create a file called delegate_output.txt containing exactly the text: created by delegate'. "+
			"Wait for the delegate job to finish and inspect it if needed. Do not use the task_list tool.", nil)
	sess.Close()
	evs := collectEvents()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Verify delegate was called by checking events.
	var sawDelegate bool
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			if d.ToolName == "delegate" {
				sawDelegate = true
				break
			}
		}
	}
	if !sawDelegate {
		t.Fatal("model did not call delegate tool")
	}

	// The delegate shares the parent working directory, so the file should
	// be there. Search recursively as a fallback in case the model used a
	// subdirectory.
	workDir := sess.env.WorkingDirectory()
	target := filepath.Join(workDir, "delegate_output.txt")
	data, err := os.ReadFile(target)
	if err != nil {
		// Walk the temp dir tree to find the file.
		var found string
		_ = filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil //nolint:nilerr // best-effort search: skip unreadable entries and keep walking
			}
			if info.Name() == "delegate_output.txt" {
				found = path
				return filepath.SkipAll
			}
			return nil
		})
		if found == "" {
			t.Fatalf("subagent file not created anywhere under %s", workDir)
		}
		data, err = os.ReadFile(found)
		if err != nil {
			t.Fatalf("reading found subagent file: %v", err)
		}
		t.Logf("file found at %s (not at root)", found)
	}
	if !strings.Contains(strings.ToLower(string(data)), "created by delegate") {
		t.Fatalf("unexpected delegate file content: %q", string(data))
	}
	t.Logf("delegate_output.txt content: %q", string(data))
}

func TestIntegration_Timeout(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	_ = drainEvents(sess)

	// Use a very short timeout. The LLM call won't complete in 1 second.
	ctx, cancel := context.WithTimeout(context.Background(), intentionallyShortTimeout)
	defer cancel()

	start := time.Now()
	_, err := sess.ProcessInput(ctx, "Write a detailed 5000-word essay about the history of computing.", nil)

	elapsed := time.Since(start)
	// Session is closed by ProcessInput on context cancellation.

	if err == nil {
		t.Fatal("expected error from short timeout, got nil")
	}
	if !strings.Contains(err.Error(), "context") {
		t.Fatalf("expected context error, got: %v", err)
	}
	// Verify we returned reasonably quickly (within 10 seconds of the 1s timeout).
	if elapsed > 15*time.Second {
		t.Fatalf("ProcessInput took too long after timeout: %v", elapsed)
	}
	t.Logf("timeout error after %v: %v", elapsed, err)
}

// liveRegistryClient builds the client these live tests dispatch through: the
// real registry, so the developer's environment and user layer name the
// instances exactly as a real run would.
func liveRegistryClient(t *testing.T) *llm.Client {
	t.Helper()
	r, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r))
}

// liveGoogleDefaultModel is the model the live session suite drives unless
// EVENER_LIVE_GOOGLE_MODEL names another one. gemini-3.8-flash is served by
// /interactions on both surfaces.
const liveGoogleDefaultModel = "gemini-3.8-flash"

type liveGoogleTarget struct {
	name     string
	instance string
}

func liveGoogleTargets() []liveGoogleTarget {
	return []liveGoogleTarget{
		{name: "google", instance: "google"},
		{name: "google-vertex-global", instance: "google-vertex"},
	}
}

// skipUnlessLiveGoogle is the first check of every live session test: the
// default offline suite must issue no requests even when a key is exported.
func skipUnlessLiveGoogle(t *testing.T, instance string) {
	t.Helper()
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run the live Google Interactions session suite")
	}
	switch instance {
	case "google":
		if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
			t.Skip("set GEMINI_API_KEY or GOOGLE_API_KEY to run the live google surface")
		}
	case "google-vertex":
		if os.Getenv("GOOGLE_VERTEX_PROJECT") == "" {
			t.Skip("set GOOGLE_VERTEX_PROJECT to run the live google-vertex surface")
		}
		if loc := os.Getenv("GOOGLE_VERTEX_LOCATION"); loc != "global" {
			t.Skipf("live google-vertex coverage requires GOOGLE_VERTEX_LOCATION=global, got %q", loc)
		}
	default:
		t.Fatalf("unknown live google instance %q", instance)
	}
}

func liveGoogleModel() string {
	if model := strings.TrimSpace(os.Getenv("EVENER_LIVE_GOOGLE_MODEL")); model != "" {
		return model
	}
	return liveGoogleDefaultModel
}

// liveGoogleRecorder captures the outbound /interactions request bodies a live
// session sends, without changing them.
type liveGoogleRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (r *liveGoogleRecorder) snapshot() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]byte, len(r.bodies))
	copy(out, r.bodies)
	return out
}

type liveGoogleRecordingTransport struct {
	recorder *liveGoogleRecorder
	base     http.RoundTripper
}

func (t *liveGoogleRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/interactions") && req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		t.recorder.mu.Lock()
		t.recorder.bodies = append(t.recorder.bodies, append([]byte(nil), raw...))
		t.recorder.mu.Unlock()
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func installLiveGoogleRecorder(t *testing.T, recorder *liveGoogleRecorder) {
	t.Helper()
	old := google.DefaultProtocol.Client
	google.DefaultProtocol.Client = &http.Client{
		Transport: &liveGoogleRecordingTransport{recorder: recorder, base: http.DefaultTransport},
	}
	t.Cleanup(func() { google.DefaultProtocol.Client = old })
}

// newLiveGoogleSession builds a real session on the developer's live registry.
// The session namer gets its own scripted provider so its background cheap
// call never competes with the live surface.
func newLiveGoogleSession(t *testing.T, instance string) (*Session, *provider.Profile, *liveGoogleRecorder) {
	t.Helper()
	r, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	profile, err := provider.Resolve(client.Registry(), instance+"/"+liveGoogleModel())
	if err != nil {
		t.Fatalf("resolve %s: %v", instance, err)
	}

	dir := t.TempDir()
	recorder := &liveGoogleRecorder{}
	installLiveGoogleRecorder(t, recorder)

	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	go func() {
		for range sess.Events() {
		}
	}()

	return sess, profile, recorder
}

func liveGoogleBodyHasKey(body []byte, key string) bool {
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return false
	}
	_, ok := decoded[key]
	return ok
}

func TestLiveGoogleInteractionsSessionTurnEmitsSafetySettings(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run the live Google Interactions session suite")
	}
	for _, target := range liveGoogleTargets() {
		t.Run(target.name, func(t *testing.T) {
			skipUnlessLiveGoogle(t, target.instance)
			sess, _, recorder := newLiveGoogleSession(t, target.instance)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			got, err := sess.ProcessInput(ctx, "Reply with the single word pong.", nil)
			if err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if strings.TrimSpace(got) == "" {
				t.Fatal("session turn produced no text")
			}

			bodies := recorder.snapshot()
			if len(bodies) == 0 {
				t.Fatal("session issued no /interactions request")
			}
			hasSafety := liveGoogleBodyHasKey(bodies[0], "safety_settings")
			wantSafety := target.instance == "google"
			if hasSafety != wantSafety {
				t.Fatalf("request safety_settings present = %t, want %t for %s", hasSafety, wantSafety, target.instance)
			}
		})
	}
}

func TestLiveGoogleInteractionsSettlesLegacySignedToolCallHistory(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run the live Google Interactions session suite")
	}
	for _, target := range liveGoogleTargets() {
		t.Run(target.name, func(t *testing.T) {
			skipUnlessLiveGoogle(t, target.instance)
			sess, _, _ := newLiveGoogleSession(t, target.instance)

			now := time.Now().UTC()
			sess.history = append(sess.history,
				schema.Turn{
					Kind:      schema.TurnUserInput,
					Message:   llm.User("Check the file, then answer."),
					Timestamp: now.Add(-4 * time.Minute),
				},
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:               "call_read",
							Name:             "read_file",
							Arguments:        json.RawMessage(`{"path":"a.txt"}`),
							ThoughtSignature: "legacy_sig",
						}},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "call_old_search",
							Name:      "web_search",
							Arguments: json.RawMessage(`{"query":"legacy"}`),
						}},
					}},
					Timestamp:        now.Add(-3 * time.Minute),
					ResponseProvider: target.instance,
					ResponseModel:    liveGoogleModel(),
				},
				schema.Turn{
					Kind: schema.TurnToolResults,
					Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
						{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
							ToolCallID: "call_old_search",
							Name:       "web_search",
							Content:    "legacy search result",
						}},
						{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
							ToolCallID: "call_read",
							Name:       "read_file",
							Content:    "file body",
						}},
					}},
					Timestamp: now.Add(-2 * time.Minute),
				},
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Earlier answer."},
					}},
					Timestamp:        now.Add(-time.Minute),
					ResponseProvider: target.instance,
					ResponseModel:    liveGoogleModel(),
				},
			)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			got, err := sess.ProcessInput(ctx, "Reply with the single word done.", nil)
			if err != nil {
				t.Fatalf("ProcessInput over legacy-signed history: %v", err)
			}
			if strings.TrimSpace(got) == "" {
				t.Fatal("post-upgrade turn produced no text")
			}
		})
	}
}

// scriptedInteractionResponse is one canned HTTP reply the scripted
// /interactions endpoint hands out in order.
type scriptedInteractionResponse struct {
	status      int
	contentType string
	body        string
}

// scriptedInteractions is a real httptest-backed Google endpoint. It answers
// the live model-listing probe with an empty list (so restore never leaves the
// process) and serves POSTed /interactions requests from a queue, recording
// every request body for later assertion.
type scriptedInteractions struct {
	t        *testing.T
	mu       sync.Mutex
	queue    []scriptedInteractionResponse
	requests [][]byte
}

func (s *scriptedInteractions) enqueueJSON(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, scriptedInteractionResponse{
		status:      status,
		contentType: "application/json",
		body:        body,
	})
}

func (s *scriptedInteractions) enqueueSSE(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, scriptedInteractionResponse{
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body:        body,
	})
}

func (s *scriptedInteractions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[]}`)
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("read interactions request body: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	s.mu.Lock()
	s.requests = append(s.requests, append([]byte(nil), raw...))
	next := scriptedInteractionResponse{
		status:      http.StatusInternalServerError,
		contentType: "application/json",
		body:        `{"error":{"code":500,"message":"scripted endpoint has no queued reply"}}`,
	}
	if len(s.queue) > 0 {
		next = s.queue[0]
		s.queue = s.queue[1:]
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", next.contentType)
	w.WriteHeader(next.status)
	_, _ = io.WriteString(w, next.body)
}

func (s *scriptedInteractions) requestBodies() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.requests))
	copy(out, s.requests)
	return out
}

func (s *scriptedInteractions) pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

// interactionsFunctionCallSSE scripts one completed interaction whose single
// step is a function_call, matching the SSE shape the Google transport decodes.
func interactionsFunctionCallSSE(model, interactionID, callID, name string, args map[string]any) string {
	argsJSON, err := json.Marshal(args)
	if err != nil {
		panic("marshal interactions function_call arguments: " + err.Error())
	}
	return "event: interaction.created\n" +
		`data: {"event_type":"interaction.created","interaction":{"id":"` + interactionID + `","model":"` + model + `","status":"in_progress"}}` + "\n\n" +
		"event: step.start\n" +
		`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"` + callID + `","name":"` + name + `","arguments":` + string(argsJSON) + `}}` + "\n\n" +
		"event: step.stop\n" +
		`data: {"event_type":"step.stop","index":0}` + "\n\n" +
		"event: interaction.completed\n" +
		`data: {"event_type":"interaction.completed","interaction":{"id":"` + interactionID + `","model":"` + model + `","status":"completed","steps":[{"type":"function_call","id":"` + callID + `","name":"` + name + `","arguments":` + string(argsJSON) + `}],"usage":{"total_input_tokens":20,"total_output_tokens":5,"total_tokens":25}}}` + "\n\n" +
		"event: done\ndata: [DONE]\n\n"
}

// interactionsModelOutputSSE scripts one completed interaction carrying a
// single text model_output step.
func interactionsModelOutputSSE(model, interactionID string) string {
	return "event: interaction.created\n" +
		`data: {"event_type":"interaction.created","interaction":{"id":"` + interactionID + `","model":"` + model + `","status":"in_progress"}}` + "\n\n" +
		"event: step.start\n" +
		`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n" +
		"event: step.delta\n" +
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"hel"}}` + "\n\n" +
		"event: step.delta\n" +
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"lo"}}` + "\n\n" +
		"event: step.stop\n" +
		`data: {"event_type":"step.stop","index":0}` + "\n\n" +
		"event: interaction.completed\n" +
		`data: {"event_type":"interaction.completed","interaction":{"id":"` + interactionID + `","model":"` + model + `","status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":2,"total_tokens":7}}}` + "\n\n" +
		"event: done\ndata: [DONE]\n\n"
}

const googleSignature400 = `{"error":{"code":400,"message":"Function call is missing a thought_signature.","status":"INVALID_ARGUMENT"}}`

const googleInteractionsJSON = `{"id":"int_ok","model":"gemini-3.8-flash","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"hello"}]}],"usage":{"total_input_tokens":5,"total_output_tokens":2,"total_tokens":7}}`

// interactionsSteps decodes the outbound input[] steps of a captured request
// body. The Interactions wire field is "input"; "steps" is the response side.
func interactionsSteps(t *testing.T, body []byte) []any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode interactions request: %v\nbody: %s", err, body)
	}
	steps, ok := decoded["input"].([]any)
	if !ok {
		t.Fatalf("interactions request has no input[] steps: %s", body)
	}
	return steps
}

func assertNoAdjacentUserInputs(t *testing.T, steps []any) {
	t.Helper()
	for i := 1; i < len(steps); i++ {
		if stepType(steps[i-1]) == "user_input" && stepType(steps[i]) == "user_input" {
			t.Fatalf("steps %d and %d are adjacent user_input steps: %s", i-1, i, mustJSON(t, steps))
		}
	}
}

func stepType(step any) string {
	m, _ := step.(map[string]any)
	s, _ := m["type"].(string)
	return s
}

func TestSessionGoogleInteractions_DeepMultiTurnNotificationRolloverRegression(t *testing.T) {
	dir := t.TempDir()
	script := &scriptedInteractions{t: t}
	script.enqueueSSE(interactionsFunctionCallSSE("gemini-4-carbon", "int_rollover", "call_comm", "communicate", map[string]any{
		"content": "rollover settled",
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	}))
	srv := httptest.NewServer(script)
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{
		"google": {
			Base:   "google",
			APIKey: "test",
			Transport: registry.Transport{
				BaseURL: srv.URL + "/v1beta",
			},
		},
	}, []string{"google"})
	profile := resolveClientProfile(t, client, "google/gemini-4-carbon")
	res := profile.Resolved()

	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	// The launch-time environment context is not what this regression pins:
	// suppress it so the outbound steps are exactly the seeded history plus the
	// new user prompt. appendEnvironmentContext treats a nil collector as "no
	// context to report".
	sess.envCollector = nil

	now := time.Now().UTC()
	sess.history = append(sess.history,
		schema.Turn{
			Kind:      schema.TurnUserInput,
			Message:   llm.User("original request"),
			Timestamp: now.Add(-5 * time.Minute),
		},
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
					GoogleInteraction: true,
					GoogleInstance:    profile.ID(),
					GoogleModel:       res.WireID,
					Signature:         "sig_rollover",
					Summary:           []string{"why"},
				}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:                "call_probe",
					Name:              "probe_tool",
					Arguments:         json.RawMessage(`{}`),
					GoogleInteraction: true,
					GoogleInstance:    profile.ID(),
					GoogleModel:       res.WireID,
				}},
			}},
			Timestamp: now.Add(-4 * time.Minute),
		},
		schema.Turn{
			Kind:         schema.TurnSteering,
			Message:      llm.User("<job-notification>job finished</job-notification>"),
			Timestamp:    now.Add(-3 * time.Minute),
			SteeringKind: "job_notification",
		},
		schema.Turn{
			Kind:         schema.TurnSteering,
			Message:      llm.User("<delegate-notification>delegate finished</delegate-notification>"),
			Timestamp:    now.Add(-3 * time.Minute),
			SteeringKind: "delegate_notification",
		},
		schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_probe",
					Name:       "probe_tool",
					Content:    "probe ok",
				}},
			}},
			Timestamp: now.Add(-2 * time.Minute),
		},
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
					Text: "legacy reasoning",
				}},
				{Kind: llm.ContentText, Text: "intermediate answer"},
			}},
			Timestamp: now.Add(-time.Minute),
		},
	)

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "new user prompt", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got != "rollover settled" {
		t.Fatalf("ProcessInput output = %q, want the communicate message", got)
	}
	if state := sess.State(); state != SessionIdle {
		t.Fatalf("State after settlement = %q, want %q", state, SessionIdle)
	}

	sess.Close()
	<-eventsDone

	bodies := script.requestBodies()
	if len(bodies) != 1 {
		t.Fatalf("interactions request count = %d, want 1", len(bodies))
	}
	var body map[string]any
	if err := json.Unmarshal(bodies[0], &body); err != nil {
		t.Fatalf("decode interactions request: %v", err)
	}
	if store, ok := body["store"].(bool); !ok || store {
		t.Fatalf("request store = %#v, want explicit false: %s", body["store"], bodies[0])
	}
	if model, _ := body["model"].(string); model != "gemini-4-carbon" {
		t.Fatalf("request model = %q, want gemini-4-carbon", model)
	}

	steps := interactionsSteps(t, bodies[0])
	want := []any{
		map[string]any{"type": "user_input", "content": []any{
			map[string]any{"type": "text", "text": "original request"},
		}},
		map[string]any{"type": "thought", "signature": "sig_rollover", "summary": []any{
			map[string]any{"type": "text", "text": "why"},
		}},
		map[string]any{"type": "function_call", "id": "call_probe", "name": "probe_tool", "arguments": map[string]any{}},
		map[string]any{"type": "function_result", "call_id": "call_probe", "name": "probe_tool", "result": "probe ok"},
		map[string]any{"type": "user_input", "content": []any{
			map[string]any{"type": "text", "text": "<job-notification>job finished</job-notification>"},
			map[string]any{"type": "text", "text": "<delegate-notification>delegate finished</delegate-notification>"},
		}},
		map[string]any{"type": "model_output", "content": []any{
			map[string]any{"type": "text", "text": "intermediate answer"},
		}},
		map[string]any{"type": "user_input", "content": []any{
			map[string]any{"type": "text", "text": "new user prompt"},
		}},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("outbound steps mismatch\n got: %s\nwant: %s", mustJSON(t, steps), mustJSON(t, want))
	}
	assertNoAdjacentUserInputs(t, steps)
	if pending := script.pending(); pending != 0 {
		t.Fatalf("scripted endpoint still has %d unserved replies", pending)
	}
}

func TestSessionGoogleInteractions_PreCutoverSignedToolCallRestoreAndFallback(t *testing.T) {
	dir := t.TempDir()
	const (
		sessionID = "restored-google-legacy-signed"
		model     = "gemini-3.8-flash"
	)

	transcriptPath := schema.SessionTranscriptPath(dir, sessionID)

	now := time.Now().UTC()
	legacyTurns := []schema.Turn{
		{
			Kind:      schema.TurnUserInput,
			Message:   llm.User("legacy request"),
			Timestamp: now.Add(-5 * time.Minute),
		},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{
					Query: "legacy query",
					Raw:   json.RawMessage(`{"type":"server_tool_use"}`),
				}},
				{Kind: llm.ContentText, Text: "legacy grounded answer"},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call_search",
					Name:      "web_search",
					Arguments: json.RawMessage(`{"query":"legacy"}`),
				}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:                "call_read",
					Name:              "read_file",
					Arguments:         json.RawMessage(`{"path":"a.txt"}`),
					ThoughtSignature:  "legacy_sig",
					GoogleInteraction: false,
				}},
			}},
			Timestamp:        now.Add(-4 * time.Minute),
			ResponseProvider: "google",
			ResponseModel:    model,
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_search",
					Name:       "web_search",
					Content:    "search result",
				}},
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_read",
					Name:       "read_file",
					Content:    "file body",
				}},
			}},
			Timestamp: now.Add(-3 * time.Minute),
		},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "intermediate legacy answer"},
			}},
			Timestamp:        now.Add(-2 * time.Minute),
			ResponseProvider: "google",
			ResponseModel:    model,
		},
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, ProfileID: "google", Model: model}, legacyTurns...)

	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "google",
		Model:     model,
		Config:    (SessionConfig{StateDir: dir}).toSnapshot(),
		CreatedAt: now.Add(-6 * time.Minute),
		UpdatedAt: now.Add(-time.Minute),
	}
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	before, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read transcript before restore: %v", err)
	}

	script := &scriptedInteractions{t: t}
	script.enqueueSSE(interactionsFunctionCallSSE(model, "int_restored", "call_comm", "communicate", map[string]any{
		"content": "restored turn settled",
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	}))
	srv := httptest.NewServer(script)
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{
		"google": {
			Base:   "google",
			APIKey: "test",
			Transport: registry.Transport{
				BaseURL: srv.URL + "/v1beta",
			},
		},
	}, []string{"google"})
	// The namer's background cheap-model call must not consume the scripted
	// main-provider reply, so it goes to its own scripted provider.
	profile := withTestSessionNamer(client, resolveClientProfile(t, client, "google/"+model))

	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	restored.envCollector = nil
	restoredTurns := append([]schema.Turn(nil), restored.history...)

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range restored.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Phase A: a post-upgrade turn replays the restored pre-cutover history.
	got, err := restored.ProcessInput(ctx, "post-upgrade prompt", nil)
	if err != nil {
		t.Fatalf("ProcessInput after restore: %v (requests=%d, pending=%d)", err, len(script.requestBodies()), script.pending())
	}
	if got != "restored turn settled" {
		t.Fatalf("ProcessInput output = %q, want the communicate message", got)
	}
	if state := restored.State(); state != SessionIdle {
		t.Fatalf("State after settlement = %q, want %q", state, SessionIdle)
	}

	restored.Close()
	<-eventsDone

	after, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read transcript after restore: %v", err)
	}
	if !bytes.HasPrefix(after, before) || len(after) <= len(before) {
		t.Fatalf("restored session transcript did not grow as an append-only extension:\nbefore (%d): %s\nafter (%d): %s", len(before), before, len(after), after)
	}

	bodies := script.requestBodies()
	if len(bodies) != 1 {
		t.Fatalf("phase A interactions request count = %d, want 1", len(bodies))
	}
	if bytes.Contains(bodies[0], []byte("legacy_sig")) {
		t.Fatalf("attempt 1 sent the pre-cutover signature: %s", bodies[0])
	}
	if bytes.Contains(bodies[0], []byte("server_tool_use")) || bytes.Contains(bodies[0], []byte("legacy grounded answer")) {
		t.Fatalf("attempt 1 replayed historical Grounding: %s", bodies[0])
	}
	if bytes.Contains(bodies[0], []byte(`"legacy"`)) || bytes.Contains(bodies[0], []byte("search result")) {
		t.Fatalf("attempt 1 replayed historical web_search payload: %s", bodies[0])
	}

	phaseASteps := interactionsSteps(t, bodies[0])
	if len(phaseASteps) != 8 {
		t.Fatalf("phase A steps count = %d, want 8: %s", len(phaseASteps), mustJSON(t, phaseASteps))
	}
	if !reflect.DeepEqual(phaseASteps[0], map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "legacy request"}}}) {
		t.Fatalf("phase A step[0] = %s", mustJSON(t, phaseASteps[0]))
	}
	step1, _ := phaseASteps[1].(map[string]any)
	step1Content, _ := step1["content"].([]any)
	var step1Part map[string]any
	if len(step1Content) > 0 {
		step1Part, _ = step1Content[0].(map[string]any)
	}
	step1Text, _ := step1Part["text"].(string)
	if step1["type"] != "model_output" || len(step1Content) != 1 || step1Part["type"] != "text" || strings.TrimSpace(step1Text) == "" {
		t.Fatalf("phase A step[1] expected non-empty omitted model_output text, got %s", mustJSON(t, phaseASteps[1]))
	}
	step2, _ := phaseASteps[2].(map[string]any)
	step2Args, _ := step2["arguments"].(map[string]any)
	if step2["type"] != "function_call" || step2["id"] != "call_search" || step2["name"] != "web_search" || len(step2Args) == 0 || step2Args["query"] != nil {
		t.Fatalf("phase A step[2] expected paired web_search function_call with omitted args, got %s", mustJSON(t, phaseASteps[2]))
	}
	if !reflect.DeepEqual(phaseASteps[3], map[string]any{"type": "function_call", "id": "call_read", "name": "read_file", "arguments": map[string]any{"path": "a.txt"}}) {
		t.Fatalf("phase A step[3] = %s", mustJSON(t, phaseASteps[3]))
	}
	step4, _ := phaseASteps[4].(map[string]any)
	step4Res, _ := step4["result"].(string)
	if step4["type"] != "function_result" || step4["call_id"] != "call_search" || step4["name"] != "web_search" || strings.TrimSpace(step4Res) == "" {
		t.Fatalf("phase A step[4] expected paired web_search function_result with non-empty omitted content, got %s", mustJSON(t, phaseASteps[4]))
	}
	if !reflect.DeepEqual(phaseASteps[5], map[string]any{"type": "function_result", "call_id": "call_read", "name": "read_file", "result": "file body"}) {
		t.Fatalf("phase A step[5] = %s", mustJSON(t, phaseASteps[5]))
	}
	if !reflect.DeepEqual(phaseASteps[6], map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "intermediate legacy answer"}}}) {
		t.Fatalf("phase A step[6] = %s", mustJSON(t, phaseASteps[6]))
	}
	if !reflect.DeepEqual(phaseASteps[7], map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "post-upgrade prompt"}}}) {
		t.Fatalf("phase A step[7] = %s", mustJSON(t, phaseASteps[7]))
	}
	assertNoAdjacentUserInputs(t, phaseASteps)

	// Phase B and C drive the restored history through the protocol directly so
	// the 400 fallback is the only thing under test.
	scope := replay.Scope{
		Instance:       profile.ID(),
		Model:          profile.Model(),
		WireID:         profile.Resolved().WireID,
		Protocol:       profile.Protocol(),
		Boundaries:     replay.Boundaries{InFlight: len(restoredTurns)},
		ResultToolName: restored.resultToolName(),
		ProtocolOf:     restored.instanceProtocol,
		CanonicalModel: func(m string) string {
			return restored.canonicalModelID(profile.ID(), m)
		},
	}
	baseMessages := append(replay.Expand(restoredTurns, scope), llm.User("next prompt"))

	script.enqueueJSON(http.StatusBadRequest, googleSignature400)
	script.enqueueJSON(http.StatusOK, googleInteractionsJSON)
	completeReq := llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: baseMessages}
	resp, err := client.Complete(ctx, completeReq)
	if err != nil {
		t.Fatalf("Complete after signature 400: %v", err)
	}
	if resp.Text() != "hello" {
		t.Fatalf("Complete text = %q, want hello", resp.Text())
	}

	bodies = script.requestBodies()
	if len(bodies) != 3 {
		t.Fatalf("request count after Complete = %d, want 3 (phase A plus one retry)", len(bodies))
	}
	firstAttempt := interactionsSteps(t, bodies[1])
	if !stepsContainFunc(firstAttempt, "function_call", "read_file") {
		t.Fatalf("first Complete attempt dropped the unsigned legacy tool call: %s", mustJSON(t, firstAttempt))
	}
	if bytes.Contains(bodies[1], []byte("legacy_sig")) {
		t.Fatalf("first Complete attempt sent legacy_sig: %s", bodies[1])
	}
	retrySteps := interactionsSteps(t, bodies[2])
	for _, step := range retrySteps {
		switch stepType(step) {
		case "function_call", "function_result":
			t.Fatalf("fallback retry still sent structured tool steps: %s", mustJSON(t, retrySteps))
		}
	}
	if !stepsContainTextPrefix(retrySteps, "model_output", "[historical tool call:") {
		t.Fatalf("fallback retry did not render the legacy tool call as model_output text: %s", mustJSON(t, retrySteps))
	}
	if !stepsContainTextPrefix(retrySteps, "user_input", "[historical tool result:") {
		t.Fatalf("fallback retry did not render the legacy tool result as user_input text: %s", mustJSON(t, retrySteps))
	}

	script.enqueueJSON(http.StatusBadRequest, googleSignature400)
	script.enqueueSSE(interactionsModelOutputSSE(model, "int_sse_ok"))
	stream, err := client.Stream(ctx, llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: baseMessages})
	if err != nil {
		t.Fatalf("Stream after signature 400: %v", err)
	}
	var (
		streamStarts int
		streamText   strings.Builder
		streamErr    error
	)
	for event := range stream.Events() {
		switch event.Type {
		case llm.StreamEventStreamStart:
			streamStarts++
		case llm.StreamEventTextDelta:
			streamText.WriteString(event.Delta)
		case llm.StreamEventError:
			streamErr = event.Err
		}
	}
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatalf("close stream: %v", closeErr)
	}
	if streamErr != nil {
		t.Fatalf("Stream surfaced the signature 400 instead of recovering: %v", streamErr)
	}
	if streamStarts != 1 {
		t.Fatalf("StreamEventStreamStart count = %d, want exactly 1", streamStarts)
	}
	if streamText.String() != "hello" {
		t.Fatalf("stream text = %q, want hello", streamText.String())
	}

	bodies = script.requestBodies()
	if len(bodies) != 5 {
		t.Fatalf("request count after Stream = %d, want 5", len(bodies))
	}
	streamRetrySteps := interactionsSteps(t, bodies[4])
	if !stepsContainTextPrefix(streamRetrySteps, "model_output", "[historical tool call:") {
		t.Fatalf("stream fallback retry did not render the legacy tool call as model_output text: %s", mustJSON(t, streamRetrySteps))
	}
	if pending := script.pending(); pending != 0 {
		t.Fatalf("scripted endpoint still has %d unserved replies", pending)
	}

	// Post-2xx SSE errors pass straight through protocolhttp.Stream in 1 POST without a wrapper.
	script.enqueueSSE("event: error\n" + `data: {"event_type":"error","error":{"code":"invalid_argument","message":"missing thought_signature"}}` + "\n\n")
	post2xxStream, err := client.Stream(ctx, llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: baseMessages})
	if err != nil {
		t.Fatalf("Stream open for post-2xx SSE error: %v", err)
	}
	var post2xxErr error
	for event := range post2xxStream.Events() {
		if event.Type == llm.StreamEventError {
			post2xxErr = event.Err
		}
	}
	if closeErr := post2xxStream.Close(); closeErr != nil {
		t.Fatalf("close post2xx stream: %v", closeErr)
	}
	if post2xxErr == nil {
		t.Fatal("expected post-2xx SSE error to surface")
	}
	if bodies = script.requestBodies(); len(bodies) != 6 {
		t.Fatalf("request count after post-2xx SSE error = %d, want 6 (1 POST without wrapper retry)", len(bodies))
	}

	t.Run("dormant Google delegate wakes with retired google-vertex-express fallback pruned", func(t *testing.T) {
		rDel, err := registry.Load(
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(k string) (string, bool) {
				if k == "GEMINI_API_KEY" {
					return "k-gem", true
				}
				return "", false
			}),
		)
		if err != nil {
			t.Fatalf("registry.Load: %v", err)
		}
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.ResolvedProfileID = "google"
			descriptor.ResolvedModel = "gemini-3.8-flash"
			descriptor.Config.ModelFallbacks = []string{"google-vertex-express/gemini-2.5-flash", "google/gemini-2.5-flash"}
		})
		cDel := llm.NewClient(llm.WithRegistry(rDel))
		cDel.Register(fixture.adapter)
		googleFake := newFakeAdapter("google", func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "dormant google delegate woke")
		})
		cDel.Register(googleFake)

		rootDel, err := RestoreSessionFromMetaWithConfig(cDel, fixture.profile, execenv.NewLocalExecutionEnvironment(fixture.workspace), fixture.meta, RestoreSessionConfig{
			StateDir:    fixture.stateDir,
			ForceRealIO: true,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(rDel, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(fixture.workspace)},
		})
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		defer rootDel.Close()

		outcome := (delegateRuntime{owner: rootDel}).send(ctx, fixture.delegateID, "wake up", 10_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted {
			t.Fatalf("dormant Google delegate failed to wake: %+v", outcome.result)
		}
		children := rootDel.subagents.sessions()
		if len(children) != 1 {
			t.Fatalf("woken delegate children = %d, want 1", len(children))
		}
		if !reflect.DeepEqual(children[0].cfg.ModelFallbacks, []string{"google/gemini-2.5-flash"}) {
			t.Fatalf("woken delegate ModelFallbacks = %v, want [google/gemini-2.5-flash]", children[0].cfg.ModelFallbacks)
		}
	})
}

func stepsContainFunc(steps []any, kind, name string) bool {
	for _, step := range steps {
		m, _ := step.(map[string]any)
		if m["type"] == kind && m["name"] == name {
			return true
		}
	}
	return false
}

func stepsContainTextPrefix(steps []any, kind, prefix string) bool {
	for _, step := range steps {
		m, _ := step.(map[string]any)
		if m["type"] != kind {
			continue
		}
		content, _ := m["content"].([]any)
		for _, itemAny := range content {
			item, _ := itemAny.(map[string]any)
			text, _ := item["text"].(string)
			if strings.HasPrefix(text, prefix) {
				return true
			}
		}
	}
	return false
}
