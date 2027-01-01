package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// constructionFacts is the field state NewSession and
// RestoreSessionFromMetaWithConfig must leave identical for the same spawn
// carrier: delegation allowance, tree counters, activity clock and job manager
// wiring. Live pointers are compared by identity or presence, never by value.
type constructionFacts struct {
	delegationAllowance int
	treeLimit           int64
	driveLimit          int64
	cfgMirrorsTree      bool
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
		treeLimit:           counterLimit(s.treeCounter),
		driveLimit:          counterLimit(s.driveCounter),
		cfgMirrorsTree:      s.cfg.spawn.treeCounter == s.treeCounter,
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
	_, _, _, limit := c.Occupancy()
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
		if !fresh.hasActivityClock || !fresh.cfgMirrorsTree || !fresh.cfgMirrorsDrive || !fresh.cfgMirrorsClock {
			t.Fatalf("root session did not mint and mirror its counters: %+v", fresh)
		}
	})

	t.Run("child session inherits the carrier", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		tree, drive := supervision.NewTreeCounter(3), supervision.NewTreeCounter(2)
		clk := supervision.NewJobActivityClock("01PARENTCONSTRUCT00000001")
		spawn := spawnConfig{
			parentSessionID:     "01PARENTCONSTRUCT00000001",
			parentDelegateID:    "delegate-1",
			delegationAllowance: 2,
			treeCounter:         tree,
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
		fresh, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: stateDir, testOnly: hooks, spawn: newSpawn})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(fresh.Close)
		meta := schema.SessionMeta{ID: "01CHILDRESTORE00000000001", ProfileID: "openai", Model: "gpt-5.2", Config: (SessionConfig{}).toSnapshot()}
		restored, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir, testOnly: hooks, spawn: spawn})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(restored.Close)
		for name, s := range map[string]*Session{"new": fresh, "restored": restored} {
			if s.treeCounter != tree || s.driveCounter != drive || s.jobActivityClock != clk || s.delegationAllowance != 2 {
				t.Fatalf("%s child did not inherit the carrier: allowance=%d", name, s.delegationAllowance)
			}
		}
		if !equalFacts(factsOf(fresh), factsOf(restored)) {
			t.Fatalf("child construction differs:\nnew      %+v\nrestored %+v", factsOf(fresh), factsOf(restored))
		}
	})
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
