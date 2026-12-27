package agent

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"

	// registryClientAt's live instances dispatch over the real Responses
	// protocol at an httptest server, which needs it registered.
	_ "primeradiant.com/evener/llm/providers/responses"
)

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
	// TRIPWIRE: scripted in-process adapter, no real I/O; the 30-second
	// ceiling only fires on a genuine hang, not on scheduler contention
	// under a loaded suite. Cancel is registered with t.Cleanup, so the
	// context lives for the whole test exactly as a deferred cancel would.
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

func requestContainsUserMarker(req llm.Request, marker string) bool {
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleUser && strings.Contains(msg.Text(), marker) {
			return true
		}
	}
	return false
}

func conversationRequestContains(req llm.Request, sentinel string) bool {
	for _, message := range req.Messages {
		if message.Role == llm.RoleUser && strings.Contains(message.Text(), sentinel) {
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

// frozenTestTime is the canonical fixed instant for tests that need a
// deterministic job-manager clock. It matches the long-standing
// time.Unix(1000, 0) constant the hand-rolled `jm.now = ...` patches used, so
// freezeClock is a drop-in for them.
var frozenTestTime = time.Unix(1000, 0).UTC()

// freezeClock pins a job manager's clock to frozenTestTime and returns it, so
// timestamps are deterministic without re-rolling the now seam by hand. Call it
// before the job manager begins concurrent work (same point the manual
// assignment sat), since jm.now is read from manager goroutines.
func freezeClock(jm *jobManager) time.Time {
	jm.now = func() time.Time { return frozenTestTime }
	return frozenTestTime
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

// seedTestTranscript creates the JSONL transcript file for meta in stateDir
// and writes turns verbatim so restore tests exercise the real decode path.
func seedTestTranscript(t *testing.T, stateDir string, meta schema.SessionMeta, turns ...schema.Turn) {
	t.Helper()
	tpath := schema.SessionTranscriptPath(stateDir, meta.ID)
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID: meta.ID,
		CreatedAt: meta.CreatedAt,
		ProfileID: meta.ProfileID,
		Model:     meta.Model,
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	recordTestTranscriptTurns(t, tw, turns)
}

func recordTestTranscriptTurns(t *testing.T, tw *transcript.Writer, turns []schema.Turn) {
	t.Helper()
	for i, turn := range turns {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceVerbatim}); err != nil {
			_ = tw.Close()
			t.Fatalf("record transcript turn %d (%s): %v", i, turn.Kind, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close transcript writer: %v", err)
	}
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
