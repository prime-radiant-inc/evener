package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestColdResumeRestoresAReachabilityExcludedToolOnTheChild pins that a cold
// restore judges the child against the ceiling it was BUILT with.
//
// restoreIdle hands the child only the frozen ceiling; the child's NewSession
// widens it back with effectiveChildToolCeiling from its own registrations. A
// restore that then validated those registrations against the bare frozen list
// would discard exactly the names that widening restored, so the construction
// path would re-admit a reachability-excluded name and the cold path would throw
// it away again.
//
// The fixture uses "list_dir": a normal session tool that the frozen ceiling
// excludes for reachability only, so a child honoring the bare frozen list cannot
// hold it.
func TestColdResumeRestoresAReachabilityExcludedToolOnTheChild(t *testing.T) {
	t.Parallel()

	const (
		recovered  = "list_dir"   // reachability-excluded at creation, registrable now
		roleDenied = "job_status" // never in the ceiling and never registered
		ordinary   = "read_file"  // allowed and registered
	)

	restore := func(t *testing.T, reachabilityExcluded []string) (*subagent, error) {
		t.Helper()
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.ToolNameCeiling = []string{"communicate", ordinary}
			descriptor.CeilingReachabilityExcluded = reachabilityExcluded
		})
		root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(
			fixture.client,
			fixture.profile,
			fixture.workspace,
			fixture.meta,
			fixture.stateDir,
			testConfig{},
		)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		t.Cleanup(root.Close)
		reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		settleRestartBeforeClose(t, root, started.lease)
		sub, restored, restoreErr := (delegateRuntime{owner: root}).restoreIdle(started)
		if restored && sub != nil {
			t.Cleanup(func() { sub.sess.discardRestoredCandidate() })
		}
		return sub, restoreErr
	}

	// The defect itself: the frozen ceiling excluded the name only for
	// reachability, and the child registers it now. Without the fix, restoreIdle
	// rejects the restored candidate with "exceeds the committed ceiling".
	t.Run("a reachability-excluded name survives the cold restore", func(t *testing.T) {
		sub, err := restore(t, []string{recovered})
		if err != nil {
			t.Fatalf("cold restore rejected a name the child registers and the ceiling only excluded for reachability: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		// Both surfaces the child is judged on: its own registry, and the
		// model-facing cache the Restrict call rebuilds.
		if sub.sess.reg.Get(recovered) == nil {
			t.Errorf("the child's registry lost %q, which it registers and the ceiling only excluded for reachability", recovered)
		}
		if names := sub.sess.reg.RegisteredNames(); !names[recovered] {
			t.Errorf("the child's registered names omit %q: %v", recovered, names)
		}
		if sub.sess.reg.Get(ordinary) == nil {
			t.Errorf("the cold restore dropped an ordinary tool: %v", sub.sess.reg.RegisteredNames())
		}
	})

	// The other direction, and the reason the fix is not a general loosening.
	//
	// The exclusion set production records is diff(role ceiling, kept), so a name
	// the role never allowed cannot appear in it — that is what makes "the child
	// registers it" a sound test for re-admission. What must still hold is the
	// consequence: a name outside the role ceiling stays out of the restored
	// child even though every session registers it as a core tool.
	t.Run("a role-forbidden name stays out of the restored child", func(t *testing.T) {
		sub, err := restore(t, []string{recovered})
		if err != nil {
			t.Fatalf("cold restore: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		if names := sub.sess.reg.RegisteredNames(); names[roleDenied] {
			t.Errorf("a name outside the role's ceiling survived the restore: %v", names)
		}
	})

	// A descriptor written before the field existed carries nothing, and the
	// frozen ceiling must stay exactly what it was.
	t.Run("an empty exclusion list leaves the frozen ceiling unchanged", func(t *testing.T) {
		sub, err := restore(t, nil)
		if err != nil {
			t.Fatalf("cold restore: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		if sub.sess.reg.Get(recovered) != nil {
			t.Errorf("a descriptor with no reachability exclusions somehow re-admitted %q", recovered)
		}
	})
}

// settleRestartBeforeClose ends a committed restart that the test never runs.
// Nothing else finishes its generation, so closing root would wait for it until
// the stop's whole share of the close budget is spent. Call it after
// registering root's Close: cleanups run last registered first.
func settleRestartBeforeClose(t *testing.T, root *Session, lease delegateLease) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := root.delegateController.FailCommittedRestart(lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup")); err != nil {
			t.Errorf("settle the committed restart: %v", err)
		}
	})
}

// TestLiveConstructionHandsReachabilityExclusionsToTheChild pins that the
// frozen ceiling and the reachability half travel SEPARATELY out of live
// construction, exactly as they do out of cold restore.
//
// The ceiling records two different facts and only one of them can expire. A
// role denial is authorization and never expires. A reachability exclusion is a
// fact about the workspace the ceiling was computed in, and it stops holding as
// soon as a server it named becomes discoverable. The authority on "the child
// can register this now" is the CHILD's registry, so NewSession widens the
// ceiling with effectiveChildToolCeiling against its own registrations.
//
// Live construction used to answer that question from the PARENT's registry and
// fold the answer into the ceiling it handed over. The parent can hold a tool
// the child cannot construct, so a name would enter the child's ceiling on the
// parent's evidence; the child then could not register it, and the ceiling
// promised a capability that does not exist. This replaces the earlier
// assertion that the handed-over ceiling already carried the re-admitted name:
// the name still becomes callable, but only once the child's own registry says
// it can be.
func TestLiveConstructionHandsReachabilityExclusionsToTheChild(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)

	const (
		recovered  = "svc__echo"  // CLI-only at creation, registered by the child now
		roleDenied = "job_status" // outside this role's allowance and never registered
		ordinary   = "read_file"  // allowed and registered
	)
	root := realTempDirForTest(t)
	s := &Session{env: execenv.NewLocalExecutionEnvironment(root)}
	s.setManagerOnlyTools(nil)
	s.reg = tool.NewRegistry()
	// The PARENT has the tool that was unreachable at creation, which is what its
	// own project or global layer gaining the server produces. Registration here
	// must not be what admits the name into the child's ceiling.
	for _, name := range []string{recovered, ordinary} {
		if err := s.reg.Register(regTool(llm.ToolDefinition{Name: name, Description: "fixture"})); err != nil {
			t.Fatalf("register %q: %v", name, err)
		}
	}

	frozen := &delegatestore.Descriptor{
		ToolNameCeiling:             []string{ordinary},
		CeilingReachabilityExcluded: []string{recovered},
	}
	childConfig := &SessionConfig{}
	agent := &plugin.Agent{Name: "default"}

	if _, _, _, err := s.applyChildToolPolicy(childConfig, agent, frozen, false, nil); err != nil {
		t.Fatalf("applyChildToolPolicy: %v", err)
	}
	got := childConfig.spawn.toolNameCeiling

	if slices.Contains(got, recovered) {
		t.Errorf("%q was re-admitted into the handed-over ceiling from the PARENT's registry: %v", recovered, got)
	}
	if !slices.Equal(got, frozen.ToolNameCeiling) {
		t.Errorf("handed-over ceiling = %v, want the frozen list %v unchanged", got, frozen.ToolNameCeiling)
	}
	if !slices.Equal(childConfig.spawn.ceilingReachabilityExcluded, frozen.CeilingReachabilityExcluded) {
		t.Errorf("handed-over reachability exclusions = %v, want %v", childConfig.spawn.ceilingReachabilityExcluded, frozen.CeilingReachabilityExcluded)
	}
	if slices.Contains(got, roleDenied) {
		t.Errorf("%q was never in this role's ceiling, so construction must not admit it: %v", roleDenied, got)
	}

	// The name becomes callable exactly where it should: when the CHILD's own
	// registry registers it. This is the same function NewSession and the
	// post-restore check both call.
	effective := effectiveChildToolCeiling(childConfig.spawn.toolNameCeiling, childConfig.spawn.ceilingReachabilityExcluded, s.reg)
	if !slices.Contains(effective, recovered) {
		t.Errorf("%q is registered by the child and excluded only for reachability, so the effective ceiling must carry it: %v", recovered, effective)
	}
	if slices.Contains(effective, roleDenied) {
		t.Errorf("%q is outside the role ceiling and in no registry, so no ceiling may carry it: %v", roleDenied, effective)
	}
}

// TestRestoreDelegateWithoutCarrierKeepsRootAllowance is #4442's own
// measurement: RestoreSessionFromMetaWithConfig derives the delegation
// allowance from the spawn carrier alone, and cfg.spawn is never persisted
// (json:"-"), so a session whose persisted meta says IsSubagent with an empty
// restore carrier takes the ROOT branch — the root delegation allowance
// (MaxSubagentDepth) and the `delegate` tool — while isSubagentSession()
// reports a subagent.
//
// That contradiction is what the CLI refuses instead of restoring: a bare
// `serve --resume <delegate-id>` (and `run --resume`) now fails at the entry
// (cmd/evener/resume_guard.go), so this library state is unreachable from the
// resume operations. This test pins the library behavior the entry guard keeps
// users out of; it is deliberately NOT an assertion that the state is desired.
func TestRestoreDelegateWithoutCarrierKeepsRootAllowance(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "openai", Model: "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if restored.cfg.spawn.parentSessionID != "" {
		t.Fatalf("test setup: spawn carrier %q, want the bare-resume shape", restored.cfg.spawn.parentSessionID)
	}
	if restored.delegationAllowance != 1 {
		t.Fatalf("delegationAllowance = %d, want the root MaxSubagentDepth 1", restored.delegationAllowance)
	}
	if restored.reg.Get("delegate") == nil {
		t.Fatal("delegate tool not registered: the empty carrier took the root branch")
	}
	if !restored.isSubagentSession() {
		t.Fatal("isSubagentSession() = false, want true from the persisted IsSubagent flag")
	}
}

func TestRetainedDelegateReservesSessionUntilOwnerReleases(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	logger, err := llm.NewSessionAPILogger(root.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	root.cfg.AcquireSessionOwnership = logger.ReserveSession
	adapter := newTask6FrozenDescriptorAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "finish the assigned work", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	testwait.Receive(t, "the child to reach the provider", adapter.entered)
	child := root.subagents.get(result.ChildSessionID)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	contender, err := llm.NewSessionAPILogger(root.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = contender.Close() })
	if err := contender.ReserveSession(result.ChildSessionID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
		t.Fatalf("running child ownership = %v", err)
	}
	adapter.releaseRun()
	drainDone := make(chan struct{})
	defer close(drainDone)
	go func() {
		for {
			select {
			case <-adapter.entered:
			case <-drainDone:
				return
			}
		}
	}()
	testwait.Receive(t, "the child to complete", done)
	if err := contender.ReserveSession(result.ChildSessionID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
		t.Fatalf("retained child ownership = %v", err)
	}
	root.Close()
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := contender.ReserveSession(result.ChildSessionID); err != nil {
		t.Fatalf("released child ownership = %v", err)
	}
}

func TestCovResolveStableSharedTaskStore(t *testing.T) {
	t.Parallel()
	// nil session — error.
	_, err := (*Session)(nil).resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}

	// nil controller — error.
	s := &Session{}
	_, err = s.resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil controller should return error")
	}

	// Empty ownerSessionID — error.
	s.delegateController = &delegateTreeController{}
	_, err = s.resolveStableSharedTaskStore("")
	if err == nil {
		t.Fatal("empty owner should return error")
	}
	_, err = s.resolveStableSharedTaskStore("  ")
	if err == nil {
		t.Fatal("whitespace owner should return error")
	}

	// Controller with no matching owner — error.
	_, err = s.resolveStableSharedTaskStore("owner_nonexistent")
	if err == nil || !strings.Contains(err.Error(), "not resident") {
		t.Fatalf("non-existent owner: %v", err)
	}
}
