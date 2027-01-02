package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// constructionFacts is the field state NewSession and
// RestoreSessionFromMetaWithConfig must leave identical for the same spawn
// carrier: delegation allowance, drive counter, resolved turn limit, activity
// clock and job manager wiring. Live pointers are compared by identity or
// presence, never by value.
type constructionFacts struct {
	delegationAllowance int
	turnLimit           int64
	driveLimit          int64
	cfgMirrorsDrive     bool
	hasActivityClock    bool
	cfgMirrorsClock     bool
	parentDelegateID    string
	jobHooks            map[string]bool
}

func factsOf(s *Session) constructionFacts {
	jm := s.jobManager
	var tree watch.Tree
	if s.delegateController != nil {
		tree = s.delegateController
	}
	return constructionFacts{
		delegationAllowance: s.delegationAllowance,
		turnLimit:           int64(s.cfg.MaxConcurrentDelegateTurns),
		driveLimit:          counterLimit(s.driveCounter),
		cfgMirrorsDrive:     s.cfg.spawn.driveCounter == s.driveCounter,
		hasActivityClock:    s.jobActivityClock != nil,
		cfgMirrorsClock:     s.cfg.spawn.jobActivityClock == s.jobActivityClock,
		parentDelegateID:    jm.parentDelegateID,
		jobHooks: map[string]bool{
			"forward":            jm.forward != nil,
			"enqueue":            jm.enqueue != nil,
			"consume":            jm.consume != nil,
			"holdWake":           jm.holdWake != nil,
			"notifySystem":       jm.notifySystem != nil,
			"wake":               jm.wake != nil,
			"emit":               jm.emit != nil,
			"currentProvenance":  jm.currentProvenance != nil,
			"clock":              jm.clock != nil,
			"now":                jm.now != nil,
			"delegateController": jm.watchTree == tree,
		},
	}
}

func counterLimit(c *supervision.TreeCounter) int64 {
	_, limit := c.Occupancy()
	return limit
}

func equalFacts(a, b constructionFacts) bool { return reflect.DeepEqual(a, b) }

func TestNewSessionAndRestoreAgreeOnSharedConstruction(t *testing.T) {
	t.Parallel()
	hooks := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
	newClient := func() *llm.Client {
		client := llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
		return client
	}
	rootFacts := func(t *testing.T) (constructionFacts, constructionFacts) {
		stateDir := t.TempDir()
		fresh, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: stateDir, testOnly: hooks})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(fresh.Close)
		meta := schema.SessionMeta{ID: "01RESTORECONSTRUCTROOT0001", ProfileID: "openai", Model: "gpt-5.2", Config: (SessionConfig{}).toSnapshot()}
		restored, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir, testOnly: hooks})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(restored.Close)
		for _, s := range []*Session{fresh, restored} {
			// The controller attaches after both constructors wire the manager.
			c := retirementEvidenceController(t, s)
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("claim %s: %+v, %v", s.ID(), state, err)
			}
			request := watch.Request{Target: watch.Caller, Source: "self", Events: []string{"communicate"}}
			if _, err := s.jobManager.configureWatch(request); !errors.Is(err, ErrRetirementUnavailable) {
				t.Fatalf("watch behind claim on %s: %v", s.ID(), err)
			}
			if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			registered, err := s.jobManager.configureWatch(request)
			if err != nil {
				t.Fatal(err)
			}
			requireSessionActivityInvalidation(t, s.Events(), s.ID(), s.ID(), appwire.SessionActivityResourceWatches)
			if _, err := s.jobManager.clearWatchByID(registered.WatchID); err != nil {
				t.Fatal(err)
			}
			assertRetirementEvidenceEligible(t, c)
		}
		return factsOf(fresh), factsOf(restored)
	}

	t.Run("root session mints the tree counters", func(t *testing.T) {
		t.Parallel()
		fresh, restored := rootFacts(t)
		if !equalFacts(fresh, restored) {
			t.Fatalf("root construction differs:\nnew      %+v\nrestored %+v", fresh, restored)
		}
		if !fresh.hasActivityClock || !fresh.cfgMirrorsDrive || !fresh.cfgMirrorsClock || fresh.turnLimit != defaultMaxConcurrentDelegateTurns {
			t.Fatalf("root session did not mint and mirror its counter and turn limit: %+v", fresh)
		}
	})

	t.Run("child session inherits the carrier", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		drive := supervision.NewTreeCounter(2)
		clk := supervision.NewJobActivityClock("01PARENTCONSTRUCT00000001")
		spawn := spawnConfig{
			parentSessionID:     "01PARENTCONSTRUCT00000001",
			parentDelegateID:    "delegate-1",
			delegationAllowance: 2,
			driveCounter:        drive,
			jobActivityClock:    clk,
			forwardJobEvent:     func(jobstore.Event) error { return nil },
		}
		newSpawn := spawn
		childID, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		newSpawn.sessionID = childID
		fresh, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: stateDir, MaxConcurrentDelegateTurns: 3, testOnly: hooks, spawn: newSpawn})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(fresh.Close)
		meta := schema.SessionMeta{ID: "01CHILDRESTORE00000000001", ProfileID: "openai", Model: "gpt-5.2", Config: (SessionConfig{MaxConcurrentDelegateTurns: 3}).toSnapshot()}
		restored, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir, testOnly: hooks, spawn: spawn})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(restored.Close)
		for name, s := range map[string]*Session{"new": fresh, "restored": restored} {
			if s.driveCounter != drive || s.jobActivityClock != clk || s.delegationAllowance != 2 || s.cfg.MaxConcurrentDelegateTurns != 3 {
				t.Fatalf("%s child did not inherit the carrier: allowance=%d", name, s.delegationAllowance)
			}
		}
		if !equalFacts(factsOf(fresh), factsOf(restored)) {
			t.Fatalf("child construction differs:\nnew      %+v\nrestored %+v", factsOf(fresh), factsOf(restored))
		}
	})
}

// The transcript writer cannot be created until initSessionState has run: its
// header carries the rendered system prompt and the agent's starting task list,
// neither of which exists until plugins, skills and tools are loaded. SessionStart
// hooks run inside that same window, so a session has a period during which turns
// are produced and there is nowhere to put them.
//
// transcript.Writer.Append is nil-safe by design — a session with no state
// directory must be able to write without every call site nil-checking — which
// means a write into that window returns nil and vanishes. Kata qm9y lost every
// SessionStart hook exit that way with a green suite; kata d4es is the hazard
// itself. These tests pin the gate that makes the window safe for any writer,
// not just the one that discovered it.

// detachTranscriptWriter reproduces the construction window: the writer has
// not been attached yet.
func detachTranscriptWriter(sess *Session) *transcript.Writer {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	w := sess.transcript
	sess.transcript = nil
	sess.recorder = conversation.Recorder{}
	return w
}

// A turn recorded before the writer exists must reach the file once it does.
// recordTurn is the path four of the six transcript call sites funnel through,
// so gating it is what stops the next construction-time writer repeating qm9y.
func TestTurnRecordedBeforeTranscriptWriterExistsReachesTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir, MaxSubagentDepth: 1}))
	drainSessionEvents(sess)
	tpath := sess.TranscriptPath()

	w := detachTranscriptWriter(sess)

	sess.recordTurn(
		schema.NewTurn(schema.TurnSteering, llm.User("written before the writer existed")),
		schema.NewTurn(schema.TurnSteering, llm.User("written before the writer existed")),
	)

	// The writer arrives, exactly as session_init.go attaches it.
	sess.attachTranscript(w, nil)
	sess.Close()

	var found int
	for _, k := range transcriptTurnKinds(t, tpath) {
		if k == schema.TurnSteering {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("STEERING entries in transcript: got %d, want 1 — a turn recorded before the writer existed was dropped", found)
	}
}

// The durable variant is the same window with a stronger promise, so it has to
// be gated too. Its returned error stays nil: a held turn has not failed.
func TestDurableTurnRecordedBeforeTranscriptWriterExistsReachesTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir, MaxSubagentDepth: 1}))
	drainSessionEvents(sess)
	tpath := sess.TranscriptPath()

	w := detachTranscriptWriter(sess)

	// A non-owner durable write (recorded-or-nil): pre-attach it is held, then
	// flushed at attachTranscript. (A durability OWNER uses the synced door,
	// which refuses a held turn — see TestSyncedWriteRefusesAHeldPreAttachTurn —
	// because a held turn is neither recorded nor synced.)
	msg := llm.User("held")
	if err := sess.appendTurnWithDurableTranscriptMessage(schema.TurnSteering, msg, msg); err != nil {
		t.Fatalf("durable append before the writer exists: %v, want nil", err)
	}
	sess.attachTranscript(w, nil)
	sess.Close()

	var found int
	for _, k := range transcriptTurnKinds(t, tpath) {
		if k == schema.TurnSteering {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("STEERING entries in transcript: got %d, want 1 — a durable turn recorded before the writer existed was dropped", found)
	}
}

// The reverse risk. A session with no state directory never gets a writer, and
// a session whose writer failed to open never gets one either — both are
// legitimate, permanent nil, and by far the common case (the whole agent suite
// runs that way). Holding turns for a sink that will never exist would grow the
// slice for the session's lifetime, so readiness, not the writer's presence, has
// to be what releases the gate.
func TestTurnsAreNotHeldOnceTheSessionKnowsItHasNoTranscript(t *testing.T) {
	t.Parallel()
	// No StateDir: attachTranscript is still reached, with a nil writer.
	sess := newSession(t)
	drainSessionEvents(sess)
	if sess.transcript != nil {
		t.Fatalf("session without a state directory has a transcript writer")
	}
	for range 32 {
		sess.recordTurn(
			schema.NewTurn(schema.TurnSteering, llm.User("no sink")),
			schema.NewTurn(schema.TurnSteering, llm.User("no sink")),
		)
	}
	sess.mu.Lock()
	ready := sess.recorder.Ready()
	held := sess.recorder.Attach()
	sess.mu.Unlock()
	if !ready {
		t.Fatal("a session with no state directory never became transcript-ready; turns would accumulate for its lifetime")
	}
	if len(held) != 0 {
		t.Fatalf("held turns: got %d, want 0 — turns are being buffered for a sink that will never exist", len(held))
	}
}

// attachTranscript is the single readiness transition, so it must tolerate the
// nil writer that a failed transcript.NewWriter leaves behind without losing the
// hold on subsequent writes.
func TestAttachTranscriptWithNilWriterDrainsWithoutPanic(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	detachTranscriptWriter(sess)
	sess.mu.Lock()
	sess.recorder.Hold(schema.NewTurn(schema.TurnSteering, llm.User("orphan")), false)
	sess.mu.Unlock()

	sess.attachTranscript(nil, nil)

	sess.mu.Lock()
	held := sess.recorder.Attach()
	sess.mu.Unlock()
	if len(held) != 0 {
		t.Fatalf("held turns after attaching a nil writer: got %d, want 0", len(held))
	}
}

func TestRestorePropagatesMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	stateDir := t.TempDir()
	storeRoot := t.TempDir()
	meta := schema.SessionMeta{ID: "01RESTOREMCPOAUTHROOT001", ProfileID: "openai", Model: "gpt-5.2", Config: (SessionConfig{}).toSnapshot()}
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir:          stateDir,
		MCPOAuthStoreRoot: storeRoot,
		testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)
	if restored.cfg.MCPOAuthStoreRoot != storeRoot {
		t.Fatalf("restored MCPOAuthStoreRoot = %q, want %q", restored.cfg.MCPOAuthStoreRoot, storeRoot)
	}
}

// NewSession refuses a missing client, profile, or execution environment, and
// returns no session when it does.
func TestNewSessionRejectsMissingCollaborators(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	for name, args := range map[string]struct {
		client  *llm.Client
		profile *provider.Profile
		env     execenv.ExecutionEnvironment
	}{
		"no client":      {nil, profile, env},
		"no profile":     {client, nil, env},
		"no environment": {client, profile, nil},
		"nothing":        {nil, nil, nil},
	} {
		sess, err := NewSession(args.client, args.profile, args.env, SessionConfig{})
		if err == nil || sess != nil {
			t.Errorf("%s: NewSession = (%v, %v), want an error and no session", name, sess, err)
		}
	}
}

// Session-start hook bookkeeping on a nil session does nothing and reports no
// pending work, so a caller holding no session cannot fault or run a hook.
func TestNilSessionSessionStartHookBookkeepingIsInert(t *testing.T) {
	t.Parallel()
	var s *Session
	s.deferSessionStartHooks(plugin.SessionStartKindStartup)
	if _, _, have, run := s.pendingSessionStartForUserTurn(context.Background()); have || run {
		t.Fatal("a nil session returned pending session-start work")
	}
	if _, ok := s.beginPendingSessionStartHooksForRestoreSideEffects(); ok {
		t.Fatal("a nil session began a pending restore hook")
	}
	s.finishPendingSessionStartHooksForRestoreSideEffects(plugin.SessionStartKindStartup, hooks.RunResult{})
	if got := s.runSessionStartHooksWithContext(context.Background(), plugin.SessionStartKindStartup); len(got.ModelContext)+len(got.UserMessages) != 0 {
		t.Fatal("a nil session ran session-start hooks")
	}
	s.logPluginLoadDiag(plugin.Instance{})
	s.logSessionStartHookDispatch(plugin.SessionStartKindStartup, 1)
	if err := s.runDeferredRestoreSideEffects(); err != nil {
		t.Fatalf("a nil session ran restore side effects: %v", err)
	}
}

// A value JSON cannot encode is kept by the shallow copy rather than lost.
func TestCloneMapKeepsValuesJSONCannotEncode(t *testing.T) {
	t.Parallel()
	got := cloneMap(map[string]any{"unencodable": func() {}})
	if got["unencodable"] == nil {
		t.Fatal("cloneMap lost a value JSON cannot encode")
	}
}

// restoreSideEffectFaultPoints are the steps that settle a resumed session's
// jobs, watches and notifications. A resume runs them inline, or a caller that
// deferred them runs them later through runDeferredRestoreSideEffects.
var restoreSideEffectFaultPoints = []string{
	"reconcile_lost_jobs",
	"recover_terminal",
	"watch_end_notices",
	"retry_watch_sends",
	"arm_notifications",
	"recover_notifications",
}

func failInitAt(want string, err error) func(string) error {
	return func(point string) error {
		if point == want {
			return err
		}
		return nil
	}
}

// restoreWithInitFault resumes a session that has no transcript yet.
func restoreWithInitFault(t *testing.T, deferSideEffects bool, fault func(string) error) (*Session, error) {
	t.Helper()
	return restoreWithInitFaultState(t, t.TempDir(), deferSideEffects, fault)
}

func restoreWithInitFaultState(t *testing.T, stateDir string, deferSideEffects bool, fault func(string) error) (*Session, error) {
	t.Helper()
	client := w3init_restoreClient()
	meta := schema.SessionMeta{
		ID:        jobtest.OwnerSessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
			StateDir:                stateDir,
			deferRestoreSideEffects: deferSideEffects,
			testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true, sessionInitFault: fault},
		})
	if sess != nil {
		t.Cleanup(sess.Close)
	}
	return sess, err
}

// A failed start step stops the session from starting: a session missing its
// job manager, agents, plugins or tools is never handed to the caller.
func TestNewSession_StartStepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"new_job_manager", "builtin_agents", "init_plugins", "register_core_tools", "register_minimal_tools"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			client := w3init_restoreClient()
			sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
				MaxSubagentDepth: 1,
				testOnly: testConfig{
					skipGitSnapshot:             true,
					minimalWorktreeToolRegistry: point == "register_minimal_tools",
					sessionInitFault:            failInitAt(point, injected),
				},
			})
			if sess != nil {
				t.Cleanup(sess.Close)
			}
			if !errors.Is(err, injected) || sess != nil {
				t.Fatalf("NewSession = (%p, %v), want no session and the injected fault", sess, err)
			}
		})
	}
}

// TestTranscriptCreateFailedWarningRidesAfterSessionStart (kata et0x) asserts
// that a transcript-create failure during NewSession no longer jumps the
// SESSION_START envelope. Before the fix this warning was emitted via a bare
// s.emit call at the point of failure — strictly before
// s.emitSessionStartEnvelope ran later in the same function — making it the
// one construction-time diagnostic a client could see before being told the
// session had started at all. It is now buffered into
// pendingTranscriptWarnings and flushed by emitSessionStartEnvelope, same as
// the pre-existing plugin/hook/MCP buffers.
//
// Mirrors mcp_integration_test.go's TestMCPWarningFlush_NewSession
// (same fault-injection-then-drain-then-assert-order shape), forcing the
// transcript.NewWriter failure via the sessionInitFault("new_transcript")
// test seam, and asserts the WARNING's position on the stream.
func TestTranscriptCreateFailedWarningRidesAfterSessionStart(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{}
	cfg.StateDir = t.TempDir()
	cfg.testOnly.sessionInitFault = failInitAt("new_transcript", errors.New("injected transcript create fault"))

	sess, err := NewSession(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession must survive a transcript-create failure (fail-open), got: %v", err)
	}

	evs := transcriptWarningOrderingDrainAll(t, sess)
	sessionStartIdx := -1
	warningIdx := -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok && strings.Contains(w.Message, "transcript create failed") && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatalf("no SESSION_START event found; got %d events", len(evs))
	}
	if warningIdx == -1 {
		t.Fatalf(`no "transcript create failed" WARNING event found; got %+v`, evs)
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("transcript-create-failed WARNING event (index %d) did not arrive after SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

// A resume that cannot create its transcript, or cannot settle its jobs and
// notifications, fails closed instead of running untracked.
func TestRestoreSession_StepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range append([]string{"restore_new_transcript"}, restoreSideEffectFaultPoints...) {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			sess, err := restoreWithInitFault(t, false, failInitAt(point, injected))
			if !errors.Is(err, injected) || sess != nil {
				t.Fatalf("restore = (%p, %v), want no session and the injected fault", sess, err)
			}
		})
	}
}

func TestRunDeferredRestoreSideEffects_StepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range restoreSideEffectFaultPoints {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			sess, err := restoreWithInitFault(t, true, failInitAt(point, injected))
			if err != nil {
				t.Fatalf("restore with deferred side effects: %v", err)
			}
			if err := sess.runDeferredRestoreSideEffects(); !errors.Is(err, injected) {
				t.Fatalf("deferred side effects = %v, want the injected fault", err)
			}
		})
	}
}

// A session with no job manager has no restore side effects to settle, and a
// nil session has nothing to run.
func TestRunDeferredRestoreSideEffects_NothingToSettleIsNoError(t *testing.T) {
	t.Parallel()
	var nilSession *Session
	if err := nilSession.runDeferredRestoreSideEffects(); err != nil {
		t.Fatalf("nil session: %v", err)
	}
	if err := (&Session{}).runDeferredRestoreSideEffects(); err != nil {
		t.Fatalf("session without a job manager: %v", err)
	}
}

// Restored watch invalidations are published by the manager before reconcile
// can fail, in one batch, and the lost records remain for the later notices.
func TestRunDeferredRestoreSideEffects_PublishesRestoredWatchesBeforeReconcileError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	freezeClock(original)
	for range 3 {
		rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "FAIL"}); err != nil {
			t.Fatal(err)
		}
	}
	crashJobManager(t, original)
	var sess *Session
	var atReconcile []string
	injected := errors.New("injected reconcile_lost_jobs")
	sess, err = restoreWithInitFaultState(t, stateDir, true, func(point string) error {
		if point == "reconcile_lost_jobs" {
			if sess != nil {
				for _, invalidation := range drainSessionWatchInvalidations(sess) {
					atReconcile = append(atReconcile, invalidation.SessionID)
				}
			}
			return injected
		}
		return nil
	})
	if err != nil {
		t.Fatalf("restore with deferred side effects: %v", err)
	}
	if err := sess.runDeferredRestoreSideEffects(); !errors.Is(err, injected) {
		t.Fatalf("deferred side effects = %v, want the injected fault", err)
	}
	if len(atReconcile) != 1 || atReconcile[0] != jobtest.OwnerSessionID {
		t.Fatalf("watch invalidations at reconcile = %v, want one for %s published before the fault", atReconcile, jobtest.OwnerSessionID)
	}
	if remaining := drainSessionWatchInvalidations(sess); len(remaining) != 0 {
		t.Fatalf("watch invalidations after the reconcile fault = %+v, want none beyond the publication at reconcile", remaining)
	}
	if got := len(sess.jobManager.watchesLostAtRestore); got != 3 {
		t.Fatalf("lost watch records after publication = %d, want 3 kept for later notices", got)
	}
}

// TestChildRegistryKeepsDelegateWithAllowance verifies seam 3 (spec §1): the
// registry strip at child init is gated on delegationAllowance, not depth.
//
// Positive case: a child with delegationAllowance > 0 retains delegate and
// job_watch in its registry.
//
// Negative case: a child with delegationAllowance == 0 has delegate stripped
// while job_watch stays — watching is not delegation, so a leaf keeps it.
func TestChildRegistryKeepsDelegateWithAllowance(t *testing.T) {
	t.Parallel()
	t.Run("allowance>0 retains delegate and job_watch", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})

		cfg := SessionConfig{
			StateDir: dir,
		}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 1
		cfg.testOnly.metaFS = afero.NewMemMapFs()

		child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer child.Close()

		for _, toolName := range []string{"delegate", "job_watch"} {
			if child.reg.Get(toolName) == nil {
				t.Errorf("child with delegationAllowance=1: registry is missing %q (strip should not have run)", toolName)
			}
		}
	})

	t.Run("allowance==0 strips delegate but keeps job_watch", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})

		cfg := SessionConfig{
			StateDir: dir,
		}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 0 // leaf child — delegation strip must still run
		cfg.testOnly.metaFS = afero.NewMemMapFs()

		child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer child.Close()

		if child.reg.Get("delegate") != nil {
			t.Error("child with delegationAllowance=0: registry still contains delegate (strip should have run)")
		}
		if child.reg.Get("job_watch") == nil {
			t.Error("child with delegationAllowance=0: registry is missing job_watch — a session that can run jobs must be able to watch its own jobs")
		}
	})
}

// TestNewSessionCanonicalizesRelativeStateDir pins the path contract of a
// relative --state-dir: attachment paths recorded into transcripts name an
// absolute location, and the model's file tools resolve paths against their
// own working directory, so the session must anchor a relative state dir to
// the process working directory once, at construction — writes and announced
// paths then resolve identically no matter who reads them back. No
// t.Parallel: chdir is process-global.
func TestNewSessionCanonicalizesRelativeStateDir(t *testing.T) {
	work := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore Chdir: %v", err)
		}
	})

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: "state"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	want := filepath.Join(schematest.ResolvedPath(t, work), "state")
	if sess.stateDir != want {
		t.Fatalf("session stateDir=%q, want %q (a relative StateDir must resolve against the process working directory at construction)", sess.stateDir, want)
	}
}

// TestNewSessionResolvesSymlinkedStateDirToPhysicalPath: a state dir reached
// through a symlink keeps that component in an Abs-only resolution, and the
// sandbox's file tools refuse symlinked ancestors on some hosts (macOS's
// /tmp, /var), which would turn an announced attachment path into a
// deterministic refusal. The anchored state dir must be the physical path.
func TestNewSessionResolvesSymlinkedStateDirToPhysicalPath(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	physical := filepath.Join(work, "real-state")
	if err := os.Mkdir(physical, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	link := filepath.Join(work, "link-state")
	if err := os.Symlink(physical, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: link})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	if sess.stateDir != schematest.ResolvedPath(t, physical) {
		t.Fatalf("session stateDir=%q, want the physical path %q (a symlinked StateDir must resolve at construction)", sess.stateDir, physical)
	}
}

// TestRestoreSessionCanonicalizesRelativeStateDir pins the restore-side half
// of the same contract: `evener serve --resume` threads a --state-dir
// through RestoreSessionFromMetaWithConfig, and a restored session must carry
// the same absolute anchor the original session recorded, so state paths
// written before the restart and reads after it agree. The setup uses an
// absolute state dir, so only the restore path exercises the relative form.
// No t.Parallel: chdir is process-global.
func TestRestoreSessionCanonicalizesRelativeStateDir(t *testing.T) {
	work := t.TempDir()
	stateDir := filepath.Join(work, "state")
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(work), SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	id := sess.ID()
	sess.Close()

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore Chdir: %v", err)
		}
	})

	meta, err := schema.LoadSessionMeta("state", id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(work), meta, RestoreSessionConfig{StateDir: "state"})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if restored.stateDir != schematest.ResolvedPath(t, stateDir) {
		t.Fatalf("restored stateDir=%q, want %q (a relative restore StateDir must resolve against the process working directory at construction)", restored.stateDir, stateDir)
	}
}

// TestLeafDelegateWatchesItsOwnJobsOnly: a session that can run jobs can watch
// them, at any depth — job_watch is not delegation, and stripping it left a
// leaf delegate unable to wait on its own background work. What stays closed
// is everything the root-only strip was actually protecting, which each watch
// SOURCE enforces itself: `parent` requires delegate(watch_parent=true), and a
// concrete job id must be owned by the watching session.
func TestLeafDelegateWatchesItsOwnJobsOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{
		StateDir: dir,
	}
	cfg.spawn.depth = 1
	cfg.spawn.parentSessionID = "parent-session"
	cfg.spawn.delegationAllowance = 0 // leaf: no watch_parent grant
	cfg.testOnly.metaFS = afero.NewMemMapFs()

	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer child.Close()

	shellRes := child.reg.ExecuteCall(context.Background(), child.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("leaf shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil || shellOut.JobID == "" {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	t.Cleanup(func() {
		_, _ = child.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, child.jobManager, shellOut.JobID)
	})

	ownRes := child.reg.ExecuteCall(context.Background(), child.env, llm.ToolCallData{
		ID:        "watch-own",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + shellOut.JobID + `","progress_interval_ms":120000}`),
	})
	if ownRes.IsError {
		t.Fatalf("leaf delegate must be able to watch its own job, got error: %s", ownRes.Output)
	}

	parentRes := child.reg.ExecuteCall(context.Background(), child.env, llm.ToolCallData{
		ID:        "watch-parent",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"parent","events":["communicate"]}`),
	})
	if !parentRes.IsError {
		t.Fatalf("leaf delegate without watch_parent must not watch its parent, got: %s", parentRes.Output)
	}
}

// w3init_failInitEnv wraps a real execution environment but forces Initialize to
// fail, exercising the env-initialize guard in NewSession and
// RestoreSessionFromMetaWithConfig. All other interface methods are promoted from
// the embedded value, so the wrapper is only ever exercised at Initialize.
type w3init_failInitEnv struct {
	execenv.ExecutionEnvironment
}

func (w3init_failInitEnv) Initialize() error { return errors.New("w3init boom initialize") }

// w3init_restoreClient builds a client with the default openai fake adapter.
func w3init_restoreClient() *llm.Client {
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return c
}

// w3init_badToolStrategy is a context strategy whose Tools() advertises a tool
// with an empty (invalid) name, so the registry rejects it. It drives the
// strategy-tool registration error arm in NewSession.
type w3init_badToolStrategy struct{}

func (w3init_badToolStrategy) Name() string { return "w3init-bad-tool" }

func (w3init_badToolStrategy) Tools() []tool.RegisteredTool {
	return []tool.RegisteredTool{{
		Definition: llm.ToolDefinition{Name: ""},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}}
}

func (w3init_badToolStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return nil
}

func (w3init_badToolStrategy) AfterAction(context.Context, []schema.Turn, *llm.Client) error {
	return nil
}

// TestNewSession_NilArgGuards covers the nil client/profile/env guards.
func TestNewSession_NilArgGuards(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	if _, err := NewSession(nil, profile, env, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "llm client is nil") {
		t.Fatalf("nil client err = %v", err)
	}
	if _, err := NewSession(client, nil, env, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "profile is nil") {
		t.Fatalf("nil profile err = %v", err)
	}
	if _, err := NewSession(client, profile, nil, SessionConfig{}); err == nil || !strings.Contains(err.Error(), "execution environment is nil") {
		t.Fatalf("nil env err = %v", err)
	}
}

// TestNewSession_InvalidReasoningEffort covers the reasoning_effort
// vocabulary guard: an unknown level fails NewSession before any session
// state is created, naming the bad value and the vocabulary.
func TestNewSession_InvalidReasoningEffort(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	sess, err := NewSession(client, profile, env, SessionConfig{ReasoningEffort: "ultra"})
	if err == nil {
		t.Fatalf("NewSession(reasoning_effort=ultra) err = nil, want error")
	}
	if !strings.Contains(err.Error(), "ultra") {
		t.Fatalf("err = %v, want it to name the invalid value %q", err, "ultra")
	}
	for _, lvl := range llm.ReasoningEffortVocabulary() {
		if !strings.Contains(err.Error(), lvl) {
			t.Fatalf("err = %v, want it to name vocabulary level %q", err, lvl)
		}
	}
	if sess != nil {
		t.Fatalf("NewSession(reasoning_effort=ultra) returned a non-nil session, want nil")
	}
}

// TestNewSession_EnvInitializeError covers the env.Initialize failure arm.
func TestNewSession_EnvInitializeError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	env := w3init_failInitEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}

	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{})
	if err == nil || !strings.Contains(err.Error(), "env initialize") {
		t.Fatalf("err = %v, want env initialize error", err)
	}
}

// TestNewSession_StrategyToolRegisterError covers the arm where a context
// strategy advertises a tool the registry rejects.
func TestNewSession_StrategyToolRegisterError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: w3init_badToolStrategy{}},
	}
	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err == nil || !strings.Contains(err.Error(), "register strategy tool") {
		t.Fatalf("err = %v, want register strategy tool error", err)
	}
}

// TestNewSession_SystemPromptFileReadError covers the initSessionState arm
// that reads a system prompt override file for a root (depth 0) session.
func TestNewSession_SystemPromptFileReadError(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	missing := filepath.Join(t.TempDir(), "does-not-exist.md")
	cfg := SessionConfig{MaxSubagentDepth: 1, SystemPromptFile: missing}

	_, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err == nil || !strings.Contains(err.Error(), "reading system prompt override") {
		t.Fatalf("err = %v, want system prompt override read error", err)
	}
}

// TestS2Cov_RestoreSession_NilArgGuards covers the nil client/profile/env guards
// in RestoreSessionFromMetaWithConfig.
func TestS2Cov_RestoreSession_NilArgGuards(t *testing.T) {
	t.Parallel()
	client := w3init_restoreClient()
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	meta := schema.SessionMeta{ID: "01RESTOREGUARD0000000001", ProfileID: "openai", Model: "gpt-5.2"}

	if _, err := RestoreSessionFromMetaWithConfig(nil, profile, env, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "llm client is nil") {
		t.Fatalf("nil client err = %v", err)
	}
	if _, err := RestoreSessionFromMetaWithConfig(client, nil, env, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "profile is nil") {
		t.Fatalf("nil profile err = %v", err)
	}
	if _, err := RestoreSessionFromMetaWithConfig(client, profile, nil, meta, RestoreSessionConfig{}); err == nil || !strings.Contains(err.Error(), "execution environment is nil") {
		t.Fatalf("nil env err = %v", err)
	}
}

// TestW3Init_Restore_RejectsUnsafeMetaID is a kata 1gc4 sibling site:
// RestoreSessionFromMetaWithConfig takes meta from the caller, not from a
// load it performs itself, and joins meta.ID into a transcript path further
// down (both the fresh-transcript-create and the resume-transcript-open
// arms) before anything else in this function would validate it. A
// traversal-shaped ID must be refused up front rather than reaching either
// join.
func TestW3Init_Restore_RejectsUnsafeMetaID(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	meta := schema.SessionMeta{ID: "../escaped", ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{StateDir: t.TempDir()})
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("RestoreSessionFromMetaWithConfig(meta.ID=%q) error = %v, want schema.ErrInvalidSessionID", meta.ID, err)
	}
}

// TestW3Init_Restore_EnvInitializeError covers the env.Initialize failure arm of
// RestoreSessionFromMetaWithConfig.
func TestW3Init_Restore_EnvInitializeError(t *testing.T) {
	t.Parallel()
	env := w3init_failInitEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}
	meta := schema.SessionMeta{ID: "01W3RESTOREENVINIT0000001", ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{})
	if err == nil || !strings.Contains(err.Error(), "env initialize") {
		t.Fatalf("err = %v, want env initialize error", err)
	}
}

// TestW3Init_Restore_CorruptJobJournalFailsRestore proves a corrupt job journal
// fails the restore before either resource authority opens it.
func TestW3Init_Restore_CorruptJobJournalFailsRestore(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTOREJOBMGR00000001"
	path := s1cov_writeJobLog(t, stateDir, id)
	s1cov_corruptJobLog(t, path)
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil {
		t.Fatal("restore of a corrupt job journal succeeded")
	}
}

// TestW3Init_Restore_InitSessionStateError covers the initSessionState failure arm
// via a persisted system-prompt override pointing at a missing file.
func TestW3Init_Restore_InitSessionStateError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTOREINITSTATE00001"
	missing := filepath.Join(t.TempDir(), "missing-prompt.md")
	snap := SessionConfig{SystemPromptFile: missing}.toSnapshot()
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil || !strings.Contains(err.Error(), "reading system prompt override") {
		t.Fatalf("err = %v, want system prompt override read error", err)
	}
}

// TestW3Init_Restore_SelectStrategyError covers the strategy-selection failure arm
// via an unknown persisted context strategy.
func TestW3Init_Restore_SelectStrategyError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3RESTORESTRATEGY000001"
	snap := SessionConfig{ContextStrategy: "w3init-bogus-strategy"}.toSnapshot()
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	_, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil || !strings.Contains(err.Error(), "unknown context strategy") {
		t.Fatalf("err = %v, want unknown context strategy error", err)
	}
}

// A persisted cache-read count of zero means the provider reported none, which
// the usage record keeps as nil rather than a pointer to zero.
func TestCacheReadPtr_ZeroIsUnreported(t *testing.T) {
	t.Parallel()
	if got := cacheReadPtr(0); got != nil {
		t.Fatalf("cacheReadPtr(0) = %d, want nil", *got)
	}
	got := cacheReadPtr(7)
	if got == nil || *got != 7 {
		t.Fatalf("cacheReadPtr(7) = %v, want a pointer to 7", got)
	}
}

func queuedSessionStart(t *testing.T, session *Session) events.SessionStartData {
	t.Helper()
	var event events.SessionEvent
	select {
	case event = <-session.Events():
	default:
		t.Fatal("missing session start")
	}
	if event.Kind != events.EventSessionStart {
		t.Fatalf("first queued event = %s, want %s", event.Kind, events.EventSessionStart)
	}
	data, ok := event.Data.(events.SessionStartData)
	if !ok {
		t.Fatalf("SessionStart payload type = %T", event.Data)
	}
	return data
}

// The caller owns Close so it can control the order of fresh and restored sessions.
func restoreForSessionStart(t *testing.T, dir string, meta schema.SessionMeta, cfg RestoreSessionConfig) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}

// SessionStart names the sandbox request the session started under, so a
// subagent's thread can report its own access (S15).
func TestSessionStartNamesTheSandboxRequest(t *testing.T) {
	networkOff := false
	dir := t.TempDir()
	session := newSession(t, withDir(dir), withConfig(SessionConfig{
		NonInteractive: true,
		StateDir:       dir,
		Sandbox:        "read-only",
		SandboxNet:     &networkOff,
		testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	start := queuedSessionStart(t, session)
	if start.Sandbox != "read-only" || start.SandboxNet == nil || *start.SandboxNet {
		t.Fatalf("SessionStart sandbox = %q network %v, want read-only with the network off", start.Sandbox, start.SandboxNet)
	}
}

func TestSessionStartCarriesInstalledEnvironment(t *testing.T) {
	sess := newSession(t, withStateDir(t.TempDir()))
	assertStart := func(s *Session, restored bool) {
		t.Helper()
		start := queuedSessionStart(t, s)
		if start.WorkingDir != s.currentEnv().WorkingDirectory() || start.WorkingDir == "" || start.Restored != restored {
			t.Fatalf("start %+v differs from installed environment %q", start, s.currentEnv().WorkingDirectory())
		}
	}
	assertStart(sess, false)
	meta := sess.Meta()
	stateDir := sess.StateDir()
	sess.Close()
	// Restore into a different actual environment. Persisted launch metadata
	// must not supply the seed, even when the identity belongs to a child.
	meta.IsSubagent = true
	installed := t.TempDir()
	restored := restoreForSessionStart(t, installed, meta,
		RestoreSessionConfig{StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true}})
	defer restored.Close()
	if restored.currentEnv().WorkingDirectory() != installed || installed == meta.EnvInfo.WorkingDir {
		t.Fatal("restore fixture did not install a different actual environment")
	}
	assertStart(restored, true)
}

func TestSubagentSessionStartCarriesAvailableTools(t *testing.T) {
	session := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
		spawn:            spawnConfig{parentSessionID: "parent-session"},
	}))
	start := queuedSessionStart(t, session)

	want := session.DetailedStatus().Tools
	got := make(map[string]string, len(start.Tools))
	for _, tool := range start.Tools {
		if tool.Name == "" || tool.Source == "" {
			t.Fatalf("session start tool = %+v, want name and source", tool)
		}
		if _, dup := got[tool.Name]; dup {
			t.Fatalf("session start tool %q listed twice: %+v", tool.Name, start.Tools)
		}
		got[tool.Name] = tool.Source
		if session.coreToolNames[tool.Name] && tool.Source != "core" {
			t.Fatalf("core tool %q source = %q, want core", tool.Name, tool.Source)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("session start tools = %d, want %d: %+v", len(got), len(want), start.Tools)
	}
	for _, tool := range want {
		if got[tool.Name] != tool.Source {
			t.Fatalf("session start tool %q source = %q, want %q", tool.Name, got[tool.Name], tool.Source)
		}
	}
	if _, ok := got["update_goal"]; ok {
		t.Fatal("session start listed update_goal without a configured goal")
	}
	if _, ok := got["read_file"]; !ok {
		t.Fatal("session start missing read_file")
	}
}

func TestRestoredSubagentSessionStartCarriesRegisteredTools(t *testing.T) {
	dir := t.TempDir()
	meta := schema.SessionMeta{
		ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "openai", Model: "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored := restoreForSessionStart(t, dir, meta, RestoreSessionConfig{})
	t.Cleanup(restored.Close)
	start := queuedSessionStart(t, restored)
	if len(start.Tools) == 0 {
		t.Fatalf("restored subagent session start tools = %+v, want its inventory", start.Tools)
	}
}

func TestRootSessionStartOmitsToolInventory(t *testing.T) {
	session := newSession(t)
	start := queuedSessionStart(t, session)
	if start.Tools != nil {
		t.Fatalf("root session start tools = %+v, want nil; roots read the envelope", start.Tools)
	}
}

func TestRootSessionStartSeedsPostTemplateCurrentTask(t *testing.T) {
	dir := t.TempDir()
	session := newSession(t,
		withDir(dir),
		withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
			AgentName:      "coordinator",
			NonInteractive: true,
			StateDir:       dir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		})),
	)

	start := queuedSessionStart(t, session)
	if start.CurrentWork == nil || start.CurrentWork.Tasks == nil || start.CurrentWork.Tasks.Current == nil {
		t.Fatalf("SessionStart CurrentWork = %+v, want populated current task", start.CurrentWork)
	}
	want := coordinatorWorkflowAgentForTest(t, "coordinator").Tasks[0].Title
	if got := start.CurrentWork.Tasks.Current.Description; got != want {
		t.Fatalf("SessionStart current task = %q, want the role's first task %q", got, want)
	}
	if start.TaskStoreOwnerSessionID != session.id {
		t.Fatalf("SessionStart owner = %q, want root %q", start.TaskStoreOwnerSessionID, session.id)
	}
	if start.TaskPublicationRevision == 0 {
		t.Fatal("SessionStart publication revision = 0, want new-producer revision")
	}
	if start.TaskPublicationEpoch == 0 {
		t.Fatal("SessionStart publication epoch = 0, want TaskStore incarnation")
	}
}

func TestSessionStartGoalSeedUsesStructuredMetaAndExplicitClear(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		Goal: &schema.GoalSnapshot{
			Objective:  "Ship structured focus state",
			Status:     "active",
			Iterations: 3,
		},
	}
	restored := restoreForSessionStart(t, t.TempDir(), meta, RestoreSessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	defer restored.Close()
	restoredStart := queuedSessionStart(t, restored)
	if restoredStart.CurrentWork == nil || restoredStart.CurrentWork.Goal == nil {
		t.Fatalf("restored CurrentWork = %+v, want structured goal", restoredStart.CurrentWork)
	}
	goal := restoredStart.CurrentWork.Goal
	if goal.Objective != meta.Goal.Objective || goal.Status != meta.Goal.Status || goal.Iterations != meta.Goal.Iterations {
		t.Fatalf("goal seed = %+v, want %+v", goal, meta.Goal)
	}

	fresh := newTestSession(t)
	freshStart := queuedSessionStart(t, fresh)
	if freshStart.CurrentWork == nil || freshStart.CurrentWork.Goal != nil {
		t.Fatalf("fresh CurrentWork = %+v, want present seed with explicit nil goal", freshStart.CurrentWork)
	}
}

// TestSessionEnd_EmitsOncePerInputOnEveryPath pins the emit-once rule for the
// end-of-input announcement: across every path an input can leave through, the
// stream carries exactly the expected SESSION_END reasons, and a Close after the
// input announced its end adds none.
func TestSessionEnd_EmitsOncePerInputOnEveryPath(t *testing.T) {
	t.Parallel()
	final := func(text string) func(llm.Request) llm.Response {
		return func(llm.Request) llm.Response { return agenttest.FinalResponse(text) }
	}
	blocked := make(chan struct{}) // closed by the blocking adapter when its call starts
	cases := []struct {
		name  string
		setup func(c *llm.Client) SessionConfig
		drive func(t *testing.T, s *Session)
		want  []string
	}{
		{
			name: "clean settle",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("done")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "two sequential inputs",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("one"), final("two")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				for _, in := range []string{"first", "second"} {
					if _, err := s.ProcessInput(tripwireCtx(t), in, nil); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"input_complete", "input_complete"},
		},
		{
			name: "queued follow-up drained by the same call",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("one"), final("two")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if err := s.Enqueue(context.Background(), "queued"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ProcessInput(tripwireCtx(t), "first", nil); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "empty notification is a no-op",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&fakeAdapter{name: "openai"})
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatal(err)
				}
			},
			want: nil,
		},
		{
			name: "empty notification then a queued user turn",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("queued reply")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if err := s.Enqueue(context.Background(), "queued"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "provider failure",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&streamingAdapter{name: "openai", streamErr: llm.ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)})
				policy := llm.RetryPolicy{MaxRetries: 0}
				return SessionConfig{LLMRetryPolicy: &policy}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(tripwireCtx(t), "hi", nil); err == nil {
					t.Fatal("expected provider failure")
				}
			},
			want: []string{"turn_failed"},
		},
		{
			name: "interrupted turn",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&blockingAdapter{name: "openai", blocked: blocked})
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				turnCtx, cancelTurn := context.WithCancel(tripwireCtx(t))
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = s.ProcessInput(turnCtx, "hello", nil)
				}()
				<-blocked
				cancelTurn()
				<-done
			},
			want: []string{"interrupted"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := llm.NewClient()
			cfg := tc.setup(c)
			s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
			if err != nil {
				t.Fatal(err)
			}
			collect := drainEvents(s)
			tc.drive(t, s)
			s.Close()
			var got []string
			for _, ev := range collect() {
				if d, ok := ev.Data.(events.SessionEndData); ok && ev.Kind == events.EventSessionEnd {
					got = append(got, d.Reason)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("session end reasons = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("session end reasons = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// sessionStartHookDispatchEntry returns the single session_start_hooks advisory
// written by a session's SessionStart dispatch.
func sessionStartHookDispatchEntry(t *testing.T, stateDir, sessionID string) sessionlog.SessionLogEntry {
	t.Helper()
	log := mustNewSessionLog(t, schema.SessionLogPath(stateDir, sessionID))
	var found []sessionlog.SessionLogEntry
	for _, e := range log.Entries() {
		if e.Action == "session_start_hooks" {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("session_start_hooks entries = %d, want 1; log: %+v", len(found), log.Entries())
	}
	return found[0]
}

// The re-injection detector must not count the HOOK_COMPLETED turns produced by
// the very dispatch it is judging. Those turns land in s.history through the
// runner's HookEnd callback before RunSessionStartFor returns, so a detector
// that counts raw history sees prior history on a session that has none — and
// tags outcome=failure on every fresh session that runs a SessionStart hook,
// which is most of them. That dilution is the whole complaint (kata 6p54): a
// failure tag that fires on the ordinary case cannot grep out of the noise.
func TestSessionStartDispatchOnFreshSessionIsNotFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:   dir,
		PluginDirs: []string{hookPluginDir(t, "echo FRESH_SESSION_CONTEXT")},
		testOnly:   testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)
	defer sess.Close()

	entry := sessionStartHookDispatchEntry(t, dir, sess.ID())
	// Guard against a vacuous pass: a dispatch that delivered nothing could
	// never trip the detector, so the silence would prove nothing.
	if !strings.Contains(entry.Summary, "delivered=1 ") {
		t.Fatalf("summary = %q, want delivered=1 followed by a delimiter — the hook must actually deliver context for this test to mean anything", entry.Summary)
	}
	if !strings.Contains(entry.Summary, "historyTurns=0 ") {
		t.Errorf("summary = %q, want historyTurns=0 followed by a delimiter — the dispatch's own HOOK_COMPLETED turns are not prior history", entry.Summary)
	}
	if entry.Outcome != "success" {
		t.Errorf("outcome = %q, want success on a fresh session; failures = %v", entry.Outcome, entry.Failures)
	}
	if len(entry.Failures) != 0 {
		t.Errorf("failures = %v, want none on a fresh session", entry.Failures)
	}
}

// The other half of the detector's contract: it must still fire on the anomaly
// it exists to catch — a dispatch delivering context to a session that already
// carries real conversation. Restoring with prior history and a resume-matched
// SessionStart hook reproduces exactly that.
func TestSessionStartDispatchIntoRestoredHistoryIsFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client := llm.NewClient()
	client.Register(adapter)

	meta := schema.SessionMeta{
		ID:        "01KREINJECTIONDETECTOR00000",
		ProfileID: "test",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{PluginDirs: []string{newResumeHookPluginDir(t)}},
		TurnCount: 1,
	}
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("prior assistant answer")),
	)
	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{
			StateDir: stateDir,
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	drainSessionEvents(sess)
	defer sess.Close()

	// Resume SessionStart hooks are deferred until the first user turn.
	if _, err := sess.ProcessInput(t.Context(), "current user task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	entry := sessionStartHookDispatchEntry(t, stateDir, sess.ID())
	if entry.Outcome != "failure" {
		t.Fatalf("outcome = %q, want failure — context delivered into a session with prior history is the anomaly; summary = %q", entry.Outcome, entry.Summary)
	}
	if !strings.Contains(entry.Summary, "historyTurns=2 ") {
		t.Errorf("summary = %q, want historyTurns=2 followed by a delimiter — the two restored conversation turns", entry.Summary)
	}
	if len(entry.Failures) != 1 || !strings.Contains(entry.Failures[0], "re-injected") {
		t.Errorf("failures = %v, want one re-injection diagnostic", entry.Failures)
	}
}

// Restoring a session with no conversation still persists the current
// environment before the deferred resume hook runs. That environment record is
// setup context, not prior conversation, so it must not make the hook dispatch
// look like a reinjection.
func TestSessionStartDispatchAfterEmptyRestoreIsNotFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client := llm.NewClient()
	client.Register(adapter)

	meta := schema.SessionMeta{
		ID:        "01KREINJECTIONEMPTYRESTORE0",
		ProfileID: "test",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{PluginDirs: []string{newResumeHookPluginDir(t)}},
	}
	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	drainSessionEvents(sess)
	defer sess.Close()

	if _, err := sess.ProcessInput(t.Context(), "first user task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	haveEnvironment := false
	haveResumeHookContext := false
	for _, item := range data.Entries {
		if item.Turn.Kind == schema.TurnEnvironment {
			haveEnvironment = true
		}
		if strings.Contains(item.Turn.Message.Text(), "RESUME_HOOK_CONTEXT") {
			haveResumeHookContext = true
		}
	}
	if !haveEnvironment {
		t.Fatal("restored empty session did not durably record its environment context")
	}
	if !haveResumeHookContext {
		t.Fatal("resume hook context was not durably delivered")
	}

	entry := sessionStartHookDispatchEntry(t, stateDir, sess.ID())
	if entry.Outcome != "success" {
		t.Fatalf("outcome = %q, want success on an empty restored session; summary = %q; failures = %v", entry.Outcome, entry.Summary, entry.Failures)
	}
	if len(entry.Failures) != 0 {
		t.Fatalf("failures = %v, want none on an empty restored session", entry.Failures)
	}
	if !strings.Contains(entry.Summary, "historyTurns=0 ") {
		t.Fatalf("summary = %q, want historyTurns=0 followed by a delimiter", entry.Summary)
	}
}

// A restored session carrying shared notes projects them as a NOTES_CONTEXT
// turn at the start of its first user turn — before the deferred resume hook
// runs. That snapshot is harness context, not something the user or the model
// said, so it must not make the hook's dispatch look like a reinjection into a
// session with prior history.
func TestSessionStartDispatchOnNotesContextOnlyHistoryIsNotFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client := llm.NewClient()
	client.Register(adapter)

	meta := schema.SessionMeta{
		ID:        "01KREINJECTIONNOTESONLY00",
		ProfileID: "test",
		Model:     "gpt-5.2",
		// A restored note makes the first user turn project a NOTES_CONTEXT
		// turn before the deferred resume hook is drained.
		AgentNote: "restored shared note",
		Config:    schema.ConfigSnapshot{PluginDirs: []string{newResumeHookPluginDir(t)}},
	}
	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	drainSessionEvents(sess)
	defer sess.Close()

	// Resume SessionStart hooks are deferred until the first user turn.
	if _, err := sess.ProcessInput(t.Context(), "first user task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	entry := sessionStartHookDispatchEntry(t, stateDir, sess.ID())
	// Guard against a vacuous pass: a dispatch that delivered nothing could
	// never trip the detector, so the silence would prove nothing.
	if strings.Contains(entry.Summary, "delivered=0 ") {
		t.Fatalf("summary = %q — the resume hook delivered nothing, so this dispatch could not trip the detector", entry.Summary)
	}
	if !strings.Contains(entry.Summary, "historyTurns=0 ") {
		t.Fatalf("summary = %q, want historyTurns=0 followed by a delimiter — the projected notes snapshot is not prior conversation", entry.Summary)
	}
	if entry.Outcome != "success" {
		t.Fatalf("outcome = %q, want success — a projected NOTES_CONTEXT turn is not prior conversation; summary = %q; failures = %v", entry.Outcome, entry.Summary, entry.Failures)
	}
	if len(entry.Failures) != 0 {
		t.Fatalf("failures = %v, want none for a notes-context-only session", entry.Failures)
	}
}

// A restored session whose only history is a harness memory projection must not
// look like prior conversation to the re-injection detector. The projected
// MEMORY_CONTEXT turn is harness news, not something the user or the model said,
// so a resume dispatch delivering hook context into a memory-only history is not
// a re-injection.
func TestSessionStartDispatchOnMemoryContextOnlyHistoryIsNotFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()

	// The real producer appends the boundary's memory news as one MEMORY_CONTEXT
	// turn. Guard against a vacuous pass: a session with no projection could
	// never trip the detector, so its silence would prove nothing.
	before := memoryContextCount(s)
	s.appendMemoryContext([]memoryContextSection{func() string { return "memory news" }})
	if got := memoryContextCount(s); got != before+1 {
		t.Fatalf("memory contexts = %d, want %d — the projection must land for this test to mean anything", got, before+1)
	}

	s.logSessionStartHookDispatch(plugin.SessionStartKindStartup, 1)
	entry := sessionStartHookDispatchEntry(t, s.stateDir, s.ID())
	if entry.Outcome != "success" {
		t.Fatalf("outcome = %q, want success — a harness memory projection is not prior conversation; failures = %v", entry.Outcome, entry.Failures)
	}
	if len(entry.Failures) != 0 {
		t.Fatalf("failures = %v, want none for a memory-context-only session", entry.Failures)
	}
	if turns, _ := s.conversationSignals(); turns != 0 {
		t.Fatalf("conversation turns = %d, want 0 — the memory projection must not count as conversation", turns)
	}
}

// The other half of the detector's contract: a real user/assistant exchange
// still counts, so excluding memory context cannot silently widen into excluding
// conversation.
func TestSessionStartDispatchOnRealHistoryStillFlaggedAsReinjection(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()
	s.appendTurn(schema.TurnUserInput, llm.User("prior user task"))
	s.appendTurn(schema.TurnAssistant, llm.Assistant("prior assistant answer"))

	s.logSessionStartHookDispatch(plugin.SessionStartKindStartup, 1)
	entry := sessionStartHookDispatchEntry(t, s.stateDir, s.ID())
	if entry.Outcome != "failure" {
		t.Fatalf("outcome = %q, want failure — a real user/assistant exchange is prior conversation; failures = %v", entry.Outcome, entry.Failures)
	}
	if turns, _ := s.conversationSignals(); turns != 2 {
		t.Fatalf("conversation turns = %d, want 2", turns)
	}
	if len(entry.Failures) != 1 {
		t.Fatalf("failures = %v, want one re-injection diagnostic", entry.Failures)
	}
}

// TestNewSessionReusesLauncherListing pins the launch path's single fetch: the
// launcher has already listed the instance and resolved the model, so session
// construction must use that listing for its metadata and membership checks.
// A second fetch could return empty and clear the live rows the resolve
// applied, rejecting a model the provider serves.
func TestNewSessionReusesLauncherListing(t *testing.T) {
	const protocolID = "test-proto-agent-startup-listing"
	proto := stagedCodexProtocol(protocolID)

	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-plan" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	// The launcher's initial resolve applied this listing.
	r.ApplyLive("codex-plan", []registry.Model{{ID: "gpt-reserve"}})
	profile, err := provider.Resolve(r, "codex-plan/gpt-reserve")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	res, err := r.Resolve("codex-plan/gpt-reserve")
	if err != nil {
		t.Fatalf("resolve row: %v", err)
	}
	primed := &StartupModelListing{
		Instance: "codex-plan",
		Listing:  llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{res}},
	}

	sess := newSession(t,
		withClient(client),
		withProfile(profile),
		withConfig(SessionConfig{
			MaxSubagentDepth:    1,
			StartupModelListing: primed,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	if got := proto.callCount("codex-plan"); got != 0 {
		t.Fatalf("session startup listed the instance %d times, want the launcher listing reused", got)
	}
	if got := sess.currentProfile(); got.Model() != "gpt-reserve" {
		t.Fatalf("session model = %q, want gpt-reserve", got.Model())
	}
}

// TestStartupListingOmitsCuratedCheapModel pins the cheap half of the
// account-owned roster rule: a curated cheap model the live roster omits uses
// the session model, while an explicit cheap override stays exactly as the
// user set it.
func TestStartupListingOmitsCuratedCheapModel(t *testing.T) {
	const cfg = `
[providers.work]
base = "github-copilot"
default_model = "gpt-5.6-sol"
cheap_model = "claude-haiku-5.5"
`
	cfgPath := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithConfigPath(cfgPath), registry.WithStateRoot(t.TempDir()),
		registry.WithOffline(true), registry.WithoutCache(),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	r.ApplyLiveListing("work", registry.LiveListing{Rows: []registry.Model{{ID: "gpt-5.6-sol"}}, Authoritative: true})
	profile, err := provider.Resolve(r, "work/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	if got := profile.CheapModel(); got != "gpt-5.6-sol" {
		t.Fatalf("cheap model = %q, want the session model the roster lists", got)
	}
	if got := provider.WithCheapModel(profile, "claude-haiku-5.5").CheapModel(); got != "claude-haiku-5.5" {
		t.Fatalf("explicit cheap override = %q, want it unchanged", got)
	}
	// A provider whose roster is not authoritative keeps its curated cheap
	// model even when the live rows do not list it.
	r.ApplyLive("work", []registry.Model{{ID: "gpt-5.6-sol"}})
	profile, err = provider.Resolve(r, "work/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	if got := profile.CheapModel(); got != "claude-haiku-5.5" {
		t.Fatalf("non-authoritative cheap model = %q, want the curated one", got)
	}
}

// listingBudgetAdapter records the deadline a live model listing ran under and
// answers with the roster the test wants the switch to prime.
type listingBudgetAdapter struct {
	name   string
	models []registry.Model
	budget time.Duration
	listed bool
}

func (a *listingBudgetAdapter) Name() string { return a.name }

func (a *listingBudgetAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, nil
}

func (a *listingBudgetAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

func (a *listingBudgetAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	a.listed = true
	if deadline, ok := ctx.Deadline(); ok {
		a.budget = time.Until(deadline)
	}
	return append([]registry.Model(nil), a.models...), nil
}

// TestPrimeCodexRosterUsesSharedListingBudget pins the shared model switch's
// roster preflight to the one 8-second listing budget.
func TestPrimeCodexRosterUsesSharedListingBudget(t *testing.T) {
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-home":   {Base: "openai-codex"},
			"codex-target": {Base: "openai-codex"},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	target := &listingBudgetAdapter{name: "codex-target", models: []registry.Model{{ID: "gpt-reserve"}}}
	client.Register(target)
	for _, inst := range r.Instances() {
		if inst.Name != "codex-target" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-home/gpt-5.6")
	if err != nil {
		t.Fatalf("home profile: %v", err)
	}

	sess := &Session{client: client, profile: profile, id: "listing-budget"}
	synctest.Test(t, func(t *testing.T) {
		instance, listing := sess.primeCodexRoster("codex-target/gpt-reserve")
		if instance != "codex-target" || listing == nil {
			t.Fatalf("primeCodexRoster = %q, %v; want the target instance and its listing", instance, listing)
		}
		if !target.listed {
			t.Fatal("the target's live roster was never listed")
		}
		if target.budget != 8*time.Second {
			t.Fatalf("roster listing budget = %s, want the shared 8s listing budget", target.budget)
		}
	})
}

// A Manager tool invoked before its runtime-private binding lands waits for
// the binding rather than failing immediately.
func TestManagerWatchCreateWaitsForHubBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
		updates := make(chan appwire.SessionWatchUpdate, 1)
		updates <- rosterUpdate(1, true, rosterEntry("local:worker", "new"))
		client := &managerSetupCancelClient{
			view:     appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
			watchCtx: make(chan context.Context, 1),
			updates:  updates,
		}
		done := make(chan tool.ExecResult, 1)
		go func() {
			done <- root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
				ID: "watch", Name: "job_watch",
				Arguments: json.RawMessage(`{"operation":"create","hub":{"scope":"top_level"},"intent":"Watching the roster"}`),
			})
		}()
		// Parked on the binding, not already refused: the binding then lands.
		synctest.Wait()
		root.SetHubClient(client)
		synctest.Wait()
		if res := <-done; res.IsError {
			t.Fatalf("Manager watch create refused while the binding was still being installed: %+v", res)
		}
	})
}

// The ordinary runtime must reject a forged Manager extension at execution,
// even when a caller bypasses the advertised schema.
func TestManagerAdmissionOrdinaryForgedDiscovery(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter()
	adapter.script("root", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "forged-discovery", Name: "job_list", Arguments: json.RawMessage(`{"hub":{"mode":"discovery"}}`), Type: "function"})
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	root := newMessagingRoot(t, adapter, nil)
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatal(err)
	}
	requests := adapter.waitForRequests(t, "root", 2)
	for _, def := range requests[0].Tools {
		if def.Name == "job_list" {
			if _, present := def.Parameters["properties"].(map[string]any)["hub"]; present {
				t.Fatal("ordinary request exposes Manager arguments")
			}
		}
	}
	result, err := jobListTool(root, map[string]any{"hub": map[string]any{"mode": "discovery"}}, jobToolResultDefaultMaxChar)
	if err == nil {
		t.Fatalf("forged Manager discovery executed as ordinary job_list: %+v", result)
	}
	ordinary := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "ordinary", Name: "job_list", Arguments: json.RawMessage(`{}`)})
	if ordinary.IsError {
		t.Fatalf("ordinary job_list failed: %+v", ordinary)
	}
}

type managerStateForUnit struct {
	enabled    atomic.Bool
	stateCalls atomic.Int32
	err        error
}

type managerInputForUnit struct {
	managerStateForUnit
	requests []appwire.SessionOperationRequest
}

func (c *managerInputForUnit) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, request)
	if request.Start != nil {
		return appwire.SessionOperationResponse{Start: &appwire.TurnStartResponse{Receipt: appwire.MutationReceipt{ClientMutationID: request.Start.ClientMutationID}}}, nil
	}
	return appwire.SessionOperationResponse{Control: &appwire.SessionControlResponse{Actor: appwire.SessionActor{Kind: "manager", ManagerRef: "local:manager"}}}, nil
}

func TestManagerInputToolUsesBoundTypedOperations(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerInputForUnit{}
	root.SetHubClient(client)
	ctx := t.Context()
	call := func(name, args string) {
		t.Helper()
		result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: name, Name: name, Arguments: json.RawMessage(args)})
		if result.IsError {
			t.Fatalf("%s refused implemented Manager action: %+v", name, result)
		}
	}
	call("delegate_send", `{"to":"local:worker","input_mode":"start","content":"reply","client_mutation_id":"reply-1","expected_instance_id":"instance-1","intent":"Answering the worker question"}`)
	if len(client.requests) != 1 || client.requests[0].Start == nil || client.requests[0].Start.ClientMutationID != "reply-1" || client.requests[0].Start.ManagerProof != nil || len(client.requests[0].Start.Input) != 1 || client.requests[0].Start.Input[0].Text != "reply" {
		t.Fatalf("input tool did not forward typed request: %+v", client.requests)
	}
	call("session_control", `{"action":"approval","arguments":{"ref":"local:worker","escalationId":"esc-1","approve":false},"intent":"Denying the pending sandbox request"}`)
	if len(client.requests) != 2 || client.requests[1].Control == nil || client.requests[1].Control.Approval == nil || client.requests[1].Control.Approval.EscalationID != "esc-1" || client.requests[1].Control.Approval.Approve {
		t.Fatalf("approval tool did not forward typed decision: %+v", client.requests)
	}
	for _, forged := range []struct{ name, args string }{
		{"session_control", `{"action":"approval","arguments":{"ref":"local:worker","escalationId":"esc-1","approve":true},"actor":{"kind":"human"}}`},
		{"delegate_send", `{"to":"local:worker","input_mode":"start","content":1,"client_mutation_id":"reply-2","expected_instance_id":"instance-1"}`},
	} {
		result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "forged", Name: forged.name, Arguments: json.RawMessage(forged.args)})
		if !result.IsError || len(client.requests) != 2 {
			t.Fatalf("forged Manager argument reached hub: %+v, requests=%+v", result, client.requests)
		}
	}
}

// A hub refusal on a Manager tool must surface as a tool error carrying the
// hub's message.
func TestManagerHubErrorReachesToolResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
		args string
		err  string
	}{
		{"input", "delegate_send", `{"to":"local:worker","input_mode":"start","content":"reply","client_mutation_id":"reply-1","expected_instance_id":"instance-1","intent":"Answering the worker question"}`, "hub refused start: session crashed"},
		{"stop", "job_stop", `{"hub":{"mode":"job","arguments":{"ref":"local:worker","jobId":"job_1"}},"intent":"Stopping the worker job"}`, "hub refused stop: job already closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			root.SetHubClient(&managerStateForUnit{err: errors.New(tc.err)})
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
				ID:        "hub-refused-" + tc.name,
				Name:      tc.tool,
				Arguments: json.RawMessage(tc.args),
			})
			if !result.IsError {
				t.Fatalf("hub error was not reported as a tool error: %+v", result)
			}
			if !strings.Contains(result.Output, tc.err) {
				t.Fatalf("tool output omitted the hub error: %q", result.Output)
			}
		})
	}
}

// A session started without Manager never exposes Manager tools, even when a
// hub client is bound.
func TestOrdinarySessionNeverGainsManagerTools(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	client := &managerInputForUnit{}
	root.SetHubClient(client)
	if root.reg.Get("session_control") != nil {
		t.Fatal("ordinary session registered Manager tools")
	}
	if result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "ordinary", Name: "delegate_send", Arguments: json.RawMessage(`{"to":"local:worker","content":"reply","intent":"Answering a worker question"}`)}); !result.IsError {
		t.Fatal("ordinary session forwarded hub input")
	}
}

func TestManagerModeKeepsRunningAndIdleOwnedDelegateSend(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.meta.Config.Manager = enabled
			entered, release := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					close(entered)
					<-release
					return agenttest.FinalResponse("first result")
				},
				func(llm.Request) llm.Response { return agenttest.FinalResponse("steering consumed") },
				func(llm.Request) llm.Response { return agenttest.FinalResponse("idle follow-up consumed") },
			})
			root := restoreSupervisionRoot(t, fixture, nil)
			state := &managerStateForUnit{}
			root.SetHubClient(state)
			start := (delegateRuntime{owner: root}).send(t.Context(), fixture.delegateID, "initial", 0)
			if start.result.Err != nil || start.result.Action != "started" {
				t.Fatalf("start owned delegate: %+v", start.result)
			}
			testwait.Receive(t, "the owned delegate to reach running state", entered)
			send := func(message string) {
				t.Helper()
				args, err := json.Marshal(map[string]any{"to": fixture.delegateID, "content": message})
				if err != nil {
					t.Fatal(err)
				}
				result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: message, Name: "delegate_send", Arguments: args})
				if result.IsError {
					t.Fatalf("owned delegate_send %q with Manager=%v: %+v", message, enabled, result)
				}
			}
			send("while running")
			close(release)
			waitForStableSupervisionRun(t, root, fixture.childID)
			before := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).Generation
			send("while idle")
			if after := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).Generation; after != before+1 {
				t.Fatalf("idle delegate_send generation = %d, want %d", after, before+1)
			}
			waitForStableSupervisionRun(t, root, fixture.childID)
			if !requestsContain(fixture.adapter.Requests(), "while running") || !requestsContain(fixture.adapter.Requests(), "while idle") {
				t.Fatal("owned running or idle delegate did not consume ordinary message")
			}
		})
	}
}

func (c *managerStateForUnit) State(context.Context) (appwire.ManagerView, error) {
	c.stateCalls.Add(1)
	if c.err != nil {
		return appwire.ManagerView{}, c.err
	}
	return appwire.ManagerView{Manager: c.enabled.Load()}, nil
}
func (c *managerStateForUnit) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if c.err != nil {
		return appwire.SessionOperationResponse{}, c.err
	}
	return appwire.SessionOperationResponse{}, errors.New("unit fixture does not implement hub operations")
}
func (*managerStateForUnit) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("unit fixture does not implement observations")
}

// TestManagerToolsComeFromSessionConfigNotHubState pins that Manager tool
// exposure comes from SessionConfig.Manager without reading hub state.
func TestManagerToolsComeFromSessionConfigNotHubState(t *testing.T) {
	for _, tc := range []struct{ manager, wantTool bool }{{true, true}, {false, false}} {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = tc.manager })
		client := &managerStateForUnit{err: errors.New("no state read may gate Manager tools")}
		root.SetHubClient(client)
		for _, name := range []string{"session_control", "schedule"} {
			if got := root.reg.Get(name); (got != nil) != tc.wantTool {
				t.Fatalf("Manager=%v: %s registered = %v, want %v", tc.manager, name, got != nil, tc.wantTool)
			}
		}
		if client.stateCalls.Load() != 0 {
			t.Fatal("Manager tool availability read hub state")
		}
	}
}

func TestManagerRequestActualPolicyMatrix(t *testing.T) {
	for _, name := range []string{"job_list", "job_status"} {
		for _, mode := range []string{"present", "absent", "denied", "allowlist", "zero-allowance"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				build := func(manager bool) (*Session, *messagingAdapter) {
					adapter := newMessagingAdapter()
					adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("capture") })
					root := newManagerPromptRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = manager })
					root.mu.Lock()
					switch mode {
					case "absent":
						// Drop the snapshot so Compose re-snapshots without this tool.
						root.hub.SetEnabled(false)
						root.composeHubToolsLocked()
						root.reg.Remove(name)
						root.hub.SetEnabled(manager)
					case "denied":
						root.cfg.spawn.deniedToolNames = []string{name}
						root.reg.Remove(name)
					case "allowlist":
						root.cfg.spawn.allowedToolNames = []string{"communicate"}
						root.reg.Remove(name)
					case "zero-allowance":
						root.delegationAllowance = 0
						root.reg.Remove("delegate")
					}
					root.rebuildToolDefsCache()
					root.mu.Unlock()
					root.SetHubClient(&managerStateForUnit{})
					return root, adapter
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				for _, manager := range []bool{false, true} {
					root, adapter := build(manager)
					if _, err := root.ProcessInput(ctx, "capture request", nil); err != nil {
						t.Fatal(err)
					}
					if manager && (mode == "denied" || mode == "allowlist" || mode == "absent") {
						args := json.RawMessage(`{}`)
						if mode != "absent" {
							if name == "job_list" {
								args = json.RawMessage(`{"hub":{"mode":"discovery"}}`)
							} else {
								args = json.RawMessage(`{"hub":{"ref":"local:a"}}`)
							}
						}
						if result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "policy-execution", Name: name, Arguments: args}); !result.IsError {
							t.Fatalf("unavailable branch executed: %+v", result)
						}
					}
					req := adapter.waitForRequests(t, "root", 1)[0]
					var control *llm.ToolDefinition
					for _, definition := range req.Tools {
						if definition.Name == "session_control" {
							controlDefinition := definition
							control = &controlDefinition
						}
					}
					if (control != nil) != (manager && mode != "allowlist") {
						t.Fatalf("manager=%v: session_control exposure = %v", manager, control != nil)
					}
					if control != nil {
						props := control.Parameters["properties"].(map[string]any)
						actions := props["action"].(map[string]any)["enum"]
						encoded, _ := json.Marshal(actions)
						if string(encoded) != `["approval","resume","fork","clear","model","vision_model","reasoning_effort","compact","drain_queue","promote_queued","cancel_queued","rename","goal","human_notes","remove_url","archive","delete","pin","unpin","seen"]` {
							t.Fatalf("session_control actions differ from the twenty implemented owners: %s", encoded)
						}
					}
					var found *llm.ToolDefinition
					for _, def := range req.Tools {
						if def.Name == name {
							foundDefinition := def
							found = &foundDefinition
						}
					}
					denied := mode == "denied" || mode == "allowlist"
					expected := !denied && (mode != "absent" || manager)
					if (found != nil) != expected {
						t.Fatalf("manager=%v, exposed=%v want %v", manager, found != nil, expected)
					}
					if found != nil {
						_, hub := found.Parameters["properties"].(map[string]any)["hub"]
						if hub != manager {
							t.Fatalf("manager=%v hub=%v", manager, hub)
						}
					}
					if mode == "zero-allowance" && manager {
						for _, def := range req.Tools {
							if def.Name == "delegate" {
								t.Fatal("Manager granted ordinary delegation")
							}
						}
					}
					// Execution still rejects a forged Manager branch: an ordinary
					// session never executes hub arguments, and a Manager session
					// never executes the ordinary branch of a denied tool.
					call := llm.ToolCallData{ID: "forged-branch", Name: name, Arguments: json.RawMessage(`{"hub":{"mode":"discovery","ref":"local:a"}}`)}
					if manager {
						result := root.reg.ExecuteCall(ctx, root.currentEnv(), call)
						if !result.IsError && denied {
							t.Fatal("denied Manager branch executed")
						}
					} else if result := root.reg.ExecuteCall(ctx, root.currentEnv(), call); !result.IsError {
						t.Fatal("stale Manager call executed on an ordinary session")
					}
				}
			})
		}
	}
}

// These are composition/execution unit tests. The hub package separately
// proves actual provider requests and tool reads over real authenticated sockets.
func TestManagerRequestCompositionMatrix(t *testing.T) {
	for _, name := range []string{"job_list", "job_status"} {
		for _, mode := range []string{"present", "absent", "denied", "allowlist", "ceiling", "profile-omitted", "zero-allowance"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				root := newSession(t, withConfig(SessionConfig{Manager: true}))
				baseline := newSession(t).reg.Get(name)
				root.mu.Lock()
				switch mode {
				case "absent":
					// Drop the snapshot so Compose re-snapshots without this tool.
					root.hub.SetEnabled(false)
					root.composeHubToolsLocked()
					root.reg.Remove(name)
					root.hub.SetEnabled(true)
				case "denied":
					root.cfg.spawn.deniedToolNames = []string{name}
					root.reg.Remove(name)
				case "allowlist":
					root.cfg.spawn.allowedToolNames = []string{"communicate"}
					root.reg.Remove(name)
				case "ceiling":
					root.cfg.spawn.toolNameCeiling = []string{"communicate"}
					root.reg.Remove(name)
				case "profile-omitted":
					root.profile = &provider.Profile{}
				case "zero-allowance":
					root.delegationAllowance = 0
					root.reg.Remove("delegate")
				}
				root.rebuildToolDefsCache()
				root.mu.Unlock()
				registered := root.reg.Get(name)
				denied := mode == "denied" || mode == "allowlist" || mode == "ceiling"
				if denied {
					if registered != nil {
						t.Fatal("explicitly denied tool was restored")
					}
					if _, err := root.hub.InvokeRead(t.Context(), sessionHubHost{s: root}, name, map[string]any{"hub": map[string]any{"mode": "discovery", "ref": "local:a"}}); err == nil {
						t.Fatal("denied execution accepted")
					}
					for _, def := range root.ToolDefinitions() {
						if def.Name == name {
							t.Fatal("denied tool exposed")
						}
					}
				} else {
					if registered == nil {
						t.Fatal("Manager tool missing")
					}
					hub := map[string]any{"mode": "discovery"}
					ordinary := map[string]any{}
					mixed := map[string]any{"hub": hub, "limit": 1}
					if name == "job_status" {
						hub = map[string]any{"ref": "local:a"}
						ordinary["job_id"] = "job_test"
						mixed = map[string]any{"hub": hub, "job_id": "job_test"}
					}
					if err := registered.Schema.Validate(map[string]any{"hub": hub}); err != nil {
						t.Fatalf("Manager schema: %v", err)
					}
					if err := registered.Schema.Validate(mixed); err == nil {
						t.Fatal("schema accepts mixed arguments")
					}
					onlyManager := mode == "absent" || mode == "profile-omitted"
					if err := registered.Schema.Validate(ordinary); (err != nil) != onlyManager {
						t.Fatalf("ordinary schema, mode %s: %v", mode, err)
					}
					if onlyManager {
						if _, err := registered.Exec(t.Context(), root.currentEnv(), ordinary); err == nil {
							t.Fatal("synthetic registration grants ordinary execution")
						}
					}
					if mode == "zero-allowance" && root.reg.Get("delegate") != nil {
						t.Fatal("Manager granted ordinary delegation")
					}
				}
				// The ordinary twin carries the mode's policy consequences without
				// the start flag: no synthetic registration for Manager-only tools,
				// and the shared tools keep their ordinary schema and limit.
				ordinaryRoot := newSession(t)
				ordinaryRoot.mu.Lock()
				switch mode {
				case "denied":
					ordinaryRoot.cfg.spawn.deniedToolNames = []string{name}
					ordinaryRoot.reg.Remove(name)
				case "allowlist":
					ordinaryRoot.cfg.spawn.allowedToolNames = []string{"communicate"}
					ordinaryRoot.reg.Remove(name)
				case "ceiling":
					ordinaryRoot.cfg.spawn.toolNameCeiling = []string{"communicate"}
					ordinaryRoot.reg.Remove(name)
				}
				ordinaryRoot.rebuildToolDefsCache()
				ordinaryRoot.mu.Unlock()
				after := ordinaryRoot.reg.Get(name)
				if denied {
					if after != nil {
						t.Fatal("policy-removed tool survived on an ordinary session")
					}
				} else {
					// Absent mode removed the tool only from the Manager root; an
					// ordinary session keeps the ordinary registration.
					if after == nil {
						t.Fatal("ordinary registration removed")
					}
					if _, ok := after.Definition.Parameters["properties"].(map[string]any)["hub"]; ok {
						t.Fatal("Manager schema on an ordinary session")
					}
					if after.Limit != baseline.Limit {
						t.Fatal("ordinary output limit changed")
					}
				}
			})
		}
	}
}

type peersHubClient struct {
	messages []appwire.SessionMessageRequest
	inputs   []appwire.SessionOperationRequest
}

func (*peersHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}
func (*peersHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unexpected watch")
}

func (c *peersHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if m := request.Message; m != nil {
		c.messages = append(c.messages, *m)
		return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: m.ClientMutationID}}, nil
	}
	if request.Start != nil || request.Queue != nil || request.Steer != nil {
		c.inputs = append(c.inputs, request)
		return appwire.SessionOperationResponse{}, nil
	}
	return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected operation")
}

func peerMessagingSession(t *testing.T, change func(*SessionConfig)) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.PeerMessaging = true
	if change != nil {
		change(&cfg)
	}
	return newSession(t, withConfig(cfg))
}

func peerMessagingHub(t *testing.T, change func(*SessionConfig)) (*Session, *peersHubClient) {
	t.Helper()
	s := peerMessagingSession(t, change)
	hub := &peersHubClient{}
	s.SetHubClient(hub)
	return s, hub
}

func callDelegateSend(s *Session, args string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "send", Name: "delegate_send", Arguments: json.RawMessage(args)})
}

// The model learns the argument from the full definition tool_search returns,
// so that definition decides whether the feature exists for a session.
func TestJobListOffersPeersOnlyToEligibleSessions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*SessionConfig)
		want   bool
	}{
		"switch on":  {nil, true},
		"switch off": {func(c *SessionConfig) { c.PeerMessaging = false }, false},
		"manager":    {func(c *SessionConfig) { c.Manager = true }, true},
		"delegate":   {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := peerMessagingSession(t, tc.change)
			s.mu.Lock()
			def, deferred := s.deferredToolDefinitionLocked("job_list")
			s.mu.Unlock()
			if !deferred {
				def = s.reg.Get("job_list").Definition
			}
			properties, _ := def.Parameters["properties"].(map[string]any)
			if _, got := properties["peers"]; got != tc.want {
				t.Fatalf("job_list offers peers = %v, want %v", got, tc.want)
			}
		})
	}
}

// Argument repair drops properties a schema lacks, which would answer a peers
// call with the caller's own jobs.
func TestJobListRefusesPeersWhenUnavailable(t *testing.T) {
	t.Parallel()
	s := peerMessagingSession(t, func(cfg *SessionConfig) { cfg.PeerMessaging = false })
	call := llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(`{"peers":{},"intent":"Looking around"}`)}
	if got := toolexec.PrepareToolCall(call, s.reg.Get("job_list"), []string{"job_list"}, "job_list", "communicate", ""); got.Err == nil && got.PrevalErr == "" {
		t.Fatalf("the call was repaired to %s", got.Call.Arguments)
	}
}

// A session that may create no delegates, and one driven by an external
// harness, still have peers to message.
func TestDelegateSendReachesPeerFromEveryTopLevelSession(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*SessionConfig){
		"ordinary":        nil,
		"project manager": func(c *SessionConfig) { c.Manager, c.ProjectManager = true, true },
		"delegation off":  func(c *SessionConfig) { c.DisableSubagents = true },
		"harness":         func(c *SessionConfig) { c.ToolsOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, hub := peerMessagingHub(t, change)
			s.replaceActiveProvenance(provenance.WithSessionMessage(nil, "local:asker", "m1"))

			call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
			if call.IsError {
				t.Fatalf("delegate_send to a peer: %s", call.Output)
			}
			if len(hub.messages) != 1 {
				t.Fatalf("messages = %+v", hub.messages)
			}
			got := hub.messages[0]
			if got.Ref != "local:other" || got.Text != "hello" || got.ClientMutationID == "" || provenance.SessionMessages(got.Provenance) != 1 {
				t.Fatalf("message = %+v", got)
			}
			var receipt appwire.SessionMessageResponse
			if err := json.Unmarshal([]byte(call.Output), &receipt); err != nil || receipt.Delivery != appwire.SessionMessageWoken {
				t.Fatalf("receipt = %+v, %v", receipt, err)
			}
		})
	}
}

// A top-level Manager session with peer messaging on, after its Manager hub binding composes the tool, can reply
// to a peer ref through the registered delegate_send without an input_mode, can still message its own child, and
// an explicit Manager input keeps its route; a subagent has none of these.
func TestTopLevelManagerHasPeerSendWhenPeerMessagingOn(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, func(c *SessionConfig) { c.Manager = true })

	first := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
	if first.IsError {
		t.Fatalf("delegate_send to a peer: %s", first.Output)
	}
	var receipt appwire.SessionMessageResponse
	if err := json.Unmarshal([]byte(first.Output), &receipt); err != nil || receipt.MessageID == "" {
		t.Fatalf("receipt = %q, %v, want the message's ID", first.Output, err)
	}
	retry := callDelegateSend(s, fmt.Sprintf(`{"to":"local:other","retryMessageId":%q}`, receipt.MessageID))
	if retry.IsError {
		t.Fatalf("delegate_send retry to a peer: %s", retry.Output)
	}
	if len(hub.messages) != 2 || hub.messages[0].Ref != "local:other" || hub.messages[0].Text != "hello" || hub.messages[1].ClientMutationID != receipt.MessageID || hub.messages[1].Text != "" {
		t.Fatalf("messages = %+v, want the reply to the peer and its retry under ID %q", hub.messages, receipt.MessageID)
	}
	if len(hub.inputs) != 0 {
		t.Fatalf("a plain reply reached the Manager input route: %+v", hub.inputs)
	}

	if call := callDelegateSend(s, `{"to":"local:other","input_mode":"steer","content":"reply","client_mutation_id":"input-1","expected_instance_id":"instance-1"}`); call.IsError {
		t.Fatalf("delegate_send Manager input: %s", call.Output)
	}
	if len(hub.inputs) != 1 || hub.inputs[0].Steer == nil || hub.inputs[0].Steer.Ref != "local:other" || hub.inputs[0].Steer.ClientMutationID != "input-1" || len(hub.messages) != 2 {
		t.Fatalf("inputs = %+v, messages = %+v, want one steer to the peer and no further message", hub.inputs, hub.messages)
	}

	// With peer messaging off a peer ref stays Manager input, which the hub
	// refuses without its input fields, and a subagent cannot message a peer.
	off := peerMessagingSession(t, func(c *SessionConfig) { c.Manager, c.PeerMessaging = true, false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 2 {
		t.Fatalf("a Manager with peer messaging off sent a peer message: error %v, messages %+v", call.IsError, hub.messages)
	}
	subagent := peerMessagingSession(t, func(c *SessionConfig) { c.spawn.parentSessionID = "parent" })
	subagent.SetHubClient(hub)
	if call := callDelegateSend(subagent, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 2 || len(hub.inputs) != 1 {
		t.Fatalf("a subagent reached the hub: error %v, messages %+v, inputs %+v", call.IsError, hub.messages, hub.inputs)
	}

	// A child of the same Manager session still receives its send through the
	// delegate runtime.
	fixture := newColdDelegateFixture(t, "")
	fixture.meta.Config.Manager = true
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.FinalResponse("first result")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("steering consumed") },
	})
	root := restoreSupervisionRoot(t, fixture, nil, func(restore *RestoreSessionConfig) { restore.PeerMessaging = true })
	childHub := &peersHubClient{}
	root.SetHubClient(childHub)
	start := (delegateRuntime{owner: root}).send(t.Context(), fixture.delegateID, "initial", 0)
	if start.result.Err != nil || start.result.Action != "started" {
		t.Fatalf("start owned delegate: %+v", start.result)
	}
	testwait.Receive(t, "the owned delegate to reach running state", entered)
	args, err := json.Marshal(map[string]any{"to": fixture.delegateID, "content": "from the Manager"})
	if err != nil {
		t.Fatal(err)
	}
	if result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "child", Name: "delegate_send", Arguments: args}); result.IsError {
		t.Fatalf("owned delegate_send: %+v", result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !requestsContain(fixture.adapter.Requests(), "from the Manager") {
		t.Fatal("the owned delegate did not consume the Manager's message")
	}
	if len(childHub.messages) != 0 || len(childHub.inputs) != 0 {
		t.Fatalf("a child send reached the hub: messages %+v, inputs %+v", childHub.messages, childHub.inputs)
	}
}

func TestHarnessSessionOffersDelegateSendOnlyForPeers(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		s := peerMessagingSession(t, func(c *SessionConfig) { c.ToolsOnly, c.PeerMessaging = true, on })
		got := slices.ContainsFunc(s.ExternalToolDefinitions(), func(d llm.ToolDefinition) bool { return d.Name == "delegate_send" })
		if got != on {
			t.Errorf("peer messaging %v: delegate_send offered = %v", on, got)
		}
	}
}

// A delegate ID stays with the delegate runtime, and a peer's answer arrives
// as its own message, so waiting for one is refused.
func TestDelegateSendKeepsDelegateAndPeerFormsApart(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	for _, args := range []string{
		`{"to":"dlg_missing","content":"hello"}`,
		`{"to":"local:other","content":"hello","max_wait_ms":1000}`,
	} {
		if call := callDelegateSend(s, args); !call.IsError {
			t.Errorf("%s succeeded: %s", args, call.Output)
		}
	}
	if len(hub.messages) != 0 {
		t.Fatalf("messages = %+v", hub.messages)
	}

	off := peerMessagingSession(t, func(c *SessionConfig) { c.PeerMessaging = false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 0 {
		t.Fatalf("a session with peer messaging off sent %+v", hub.messages)
	}
}

// In a session with native delegates, `project` is a peer target: the send
// reaches the hub, not the delegate lookup. With peer messaging off it stays
// with the lookup, like a delegate ID.
func TestDelegateSendRoutesProjectToPeerPath(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	if call := callDelegateSend(s, `{"to":"project","content":"hello"}`); call.IsError {
		t.Fatalf("delegate_send to the project: %s", call.Output)
	}
	if len(hub.messages) != 1 || !hub.messages[0].ToProject {
		t.Fatalf("messages = %+v, want one project send", hub.messages)
	}

	off := peerMessagingSession(t, func(c *SessionConfig) { c.PeerMessaging = false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"project","content":"hello"}`); !call.IsError || len(hub.messages) != 1 {
		t.Fatalf("a session with peer messaging off sent %+v", hub.messages)
	}
}

// startSessionHubClient scripts only the hub boundary; everything below it is
// the real session, tool registry, and execution code.
type startSessionHubClient struct {
	spawns []appwire.SessionSpawnRequest
	create *appwire.ThreadStartResponse
}

func (*startSessionHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}
func (*startSessionHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidParams("unexpected watch")
}

func (c *startSessionHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if request.Spawn == nil {
		return appwire.SessionOperationResponse{}, appwire.InvalidParams("unexpected operation")
	}
	c.spawns = append(c.spawns, *request.Spawn)
	create := c.create
	if create == nil {
		create = &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
			Ref: "local:new-session", InstanceID: "new-instance",
		}}}
	}
	return appwire.SessionOperationResponse{Create: create}, nil
}

func newStartSessionTestSession(t *testing.T, change func(*SessionConfig)) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.SessionSpawning = true
	if change != nil {
		change(&cfg)
	}
	return newSession(t, withConfig(cfg))
}

func TestStartSessionOffersTaskOnlyAndReturnsCanonicalLink(t *testing.T) {
	t.Parallel()
	hub := &startSessionHubClient{create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
		Ref: "local:child-session", InstanceID: "child-instance",
	}}}}
	root := newStartSessionTestSession(t, nil)
	root.SetHubClient(hub)
	if root.cfg.Manager || root.peerMessagingEnabled() {
		t.Fatal("fixture must be a spawning-only root")
	}

	def, ok := findToolDef(root.ToolDefinitions(), startSessionToolName)
	if !ok {
		t.Fatal("start_session unavailable")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	if _, ok := props["task"]; !ok || len(props) != 1 {
		t.Fatalf("start_session properties = %v", props)
	}

	call := func(id, args string) tool.ExecResult {
		t.Helper()
		return root.reg.ExecuteCall(t.Context(), root.env, llm.ToolCallData{ID: id, Name: startSessionToolName, Arguments: json.RawMessage(args)})
	}
	first := call("start-1", `{"task":"build the thing"}`)
	if first.IsError {
		t.Fatalf("start_session failed: %s", first.Output)
	}
	if !strings.Contains(first.Output, "(session:local:child-session)") {
		t.Fatalf("start_session result = %q, want canonical session link", first.Output)
	}
	second := call("start-2", `{"task":"build another thing"}`)
	if second.IsError {
		t.Fatalf("second start_session failed: %s", second.Output)
	}
	if len(hub.spawns) != 2 {
		t.Fatalf("spawn calls = %d, want 2", len(hub.spawns))
	}
	if hub.spawns[0].Task != "build the thing" || hub.spawns[1].Task != "build another thing" {
		t.Fatalf("spawn tasks = %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == "" || hub.spawns[1].ClientMutationID == "" {
		t.Fatalf("missing generated mutation ids: %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == hub.spawns[1].ClientMutationID {
		t.Fatalf("separate calls reused mutation id %q", hub.spawns[0].ClientMutationID)
	}

	before := len(hub.spawns)
	for _, args := range []string{
		`{"task":"forged","client_mutation_id":"forged-id"}`,
		`{"task":"   "}`,
	} {
		if got := call("invalid-"+args, args); !got.IsError {
			t.Fatalf("invalid start_session args accepted: %s", args)
		}
	}
	if len(hub.spawns) != before {
		t.Fatalf("invalid calls reached hub: spawns = %+v", hub.spawns[before:])
	}
}

func requireStartSessionAccess(t *testing.T, root *Session, task string, want bool) {
	t.Helper()
	hub := &startSessionHubClient{}
	root.SetHubClient(hub)
	if _, got := findToolDef(root.ToolDefinitions(), startSessionToolName); got != want {
		t.Fatalf("advertised start_session = %v, want %v", got, want)
	}
	_, err := root.hub.StartSession(t.Context(), sessionHubHost{s: root}, startSessionToolName, map[string]any{"task": task})
	if (err == nil) != want {
		t.Fatalf("execution error = %v, want success %v", err, want)
	}
	if want && len(hub.spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
	}
	if !want && len(hub.spawns) != 0 {
		t.Fatalf("unauthorized session reached hub: %+v", hub.spawns)
	}
}

func TestStartSessionToolRequiresSpawningGrantAndRoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*SessionConfig)
		want   bool
	}{
		"root spawning":  {nil, true},
		"root off":       {func(c *SessionConfig) { c.SessionSpawning = false }, false},
		"manager only":   {func(c *SessionConfig) { c.SessionSpawning = false; c.Manager = true }, false},
		"subagent":       {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
		"denied":         {func(c *SessionConfig) { c.spawn.deniedToolNames = []string{startSessionToolName} }, false},
		"allowlist miss": {func(c *SessionConfig) { c.spawn.allowedToolNames = []string{"communicate"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, tc.change)
			if got := root.reg.Get(startSessionToolName) != nil; got != tc.want {
				t.Fatalf("registry start_session = %v, want %v", got, tc.want)
			}
			requireStartSessionAccess(t, root, "work", tc.want)
		})
	}
}

func TestStartSessionDoesNotDependOnDelegationManagerOrPeers(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*SessionConfig){
		"spawning only":       nil,
		"manager also":        func(c *SessionConfig) { c.Manager = true },
		"project manager":     func(c *SessionConfig) { c.Manager, c.ProjectManager = true, true },
		"peer messaging also": func(c *SessionConfig) { c.PeerMessaging = true },
		"delegation disabled": func(c *SessionConfig) { c.DisableSubagents = true },
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, change)
			requireStartSessionAccess(t, root, "independent", true)
		})
	}
}

func TestStartSessionPromptSectionGatedByRootGrant(t *testing.T) {
	t.Parallel()
	root := newManagerPromptRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.SessionSpawning = true
	})
	if !strings.Contains(root.SystemPrompt(), startSessionToolName) {
		t.Fatal("spawning root prompt does not mention start_session")
	}
	withoutGrant := newManagerPromptRoot(t, newMessagingAdapter(), nil)
	if strings.Contains(withoutGrant.SystemPrompt(), startSessionToolName) {
		t.Fatal("non-spawning root prompt mentions start_session")
	}

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	defer prepared.disposeUnadopted()
	if strings.Contains(prepared.sub.sess.SystemPrompt(), startSessionToolName) {
		t.Fatal("subagent prompt mentions start_session")
	}
}

func TestSpawningGrantClearedForForkAsideAndPromptInheritance(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parent := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = stateDir
		cfg.ForceRealIO = true
		cfg.testOnly.minimalSystemPrompt = false
	})
	parent.appendTurn(schema.TurnUserInput, llm.User("fork me"))
	parentID := parent.ID()
	parent.Close()
	parentMeta := mustSessionMetaForTest(t, stateDir, parentID)
	if !parentMeta.Config.SessionSpawning || sessionHeader(t, stateDir, parentID).SystemPrompt == "" {
		t.Fatal("expected a saved spawning parent with a launch prompt")
	}

	forkID, err := ForkSession(stateDir, parentID, 1, "edited", "")
	if err != nil {
		t.Fatal(err)
	}
	asideID, err := AsideSessionWithConfig(stateDir, parentID, parentMeta.Config.Clone())
	if err != nil {
		t.Fatal(err)
	}
	for kind, id := range map[string]string{"fork": forkID, "aside": asideID} {
		if mustSessionMetaForTest(t, stateDir, id).Config.SessionSpawning {
			t.Errorf("%s inherited the spawning grant", kind)
		}
		if sessionHeader(t, stateDir, id).SystemPrompt != "" {
			t.Errorf("%s inherited the spawning parent's prompt", kind)
		}
	}
}

func TestSpawningGrantClearedForSubagentsAndDelegates(t *testing.T) {
	t.Parallel()
	root := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = t.TempDir()
		cfg.MaxSubagentDepth = 3
	})

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	child := prepared.sub.sess
	if child.cfg.SessionSpawning {
		t.Fatal("subagent inherited the spawning grant")
	}
	if child.reg.Get(startSessionToolName) != nil {
		t.Fatal("subagent registered start_session")
	}
	prepared.disposeUnadopted()

	args := delegateArgs{Task: "delegate work", DelegationAllowance: new(0)}
	selection, err := root.selectSubagentModel(t.Context(), args.Model, args.AgentType)
	if err != nil {
		t.Fatal(err)
	}
	ceiling, _ := root.delegateEffectiveToolNameCeiling(t.Context(), selection, args, "")
	descriptor, _, err := (delegateRuntime{owner: root}).describe(t.Context(), args, args.Task, "", nil, selection, ceiling)
	if err != nil {
		t.Fatalf("describe delegate: %v", err)
	}
	if descriptor.Config.SessionSpawning {
		t.Fatal("delegate descriptor inherited the spawning grant")
	}
	if descriptor.Config.Manager {
		t.Fatal("delegate descriptor inherited the Manager role")
	}
}

func benchClient() *llm.Client {
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return c
}

// BenchmarkNewSession measures full session construction against a real local
// execution environment (the path that forks git rev-parse and compiles tool
// schemas). forceRealIO opts this benchmark out of the test-binary-wide
// no-fsync default (testSpeedIO in session_init.go): its subject IS real
// construction I/O cost, including the jobstore/transcript/installation-ID
// fsyncs every other test in this package is now exempted from.
func BenchmarkNewSession(b *testing.B) {
	c := benchClient()
	prof := provider.NewOpenAIProfile("gpt-5.2")
	for b.Loop() {
		dir := b.TempDir()
		stateDir := b.TempDir()
		sess, err := NewSession(c, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         stateDir,
			testOnly:         testConfig{forceRealIO: true},
		})
		if err != nil {
			b.Fatalf("NewSession: %v", err)
		}
		sess.Close()
	}
}

// BenchmarkGitRootOrEmpty measures one git-root lookup via the real env (the
// per-fork cost paid ~4x per session today).
func BenchmarkGitRootOrEmpty(b *testing.B) {
	dir := b.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	for b.Loop() {
		_ = execenv.GitRootOrEmpty(env, dir)
	}
}

func BenchmarkProfileToolRegistry(b *testing.B) {
	prof := provider.NewOpenAIProfile("gpt-5.2")
	for b.Loop() {
		if _, err := toolcatalog.NewProfileToolRegistry(prof); err != nil {
			b.Fatal(err)
		}
	}
}
