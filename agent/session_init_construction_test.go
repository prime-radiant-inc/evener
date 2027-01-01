package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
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
