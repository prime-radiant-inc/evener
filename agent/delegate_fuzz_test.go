//go:build evenerfuzz

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/aliascheck"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// FuzzAgentClonesShareNoMutableState holds this package's hand-written deep
// copies to one rule: the copy shares no mutable memory with its original.
//
// These functions exist because the values they copy are handed to callers that
// mutate them — a snapshot taken for persistence while the live session keeps
// running, a record projected for one reader while another advances it. Each
// names its pointers, slices and maps explicitly and copies the rest by
// assignment, so adding a field and forgetting its line leaves the two sharing
// memory. Nothing fails at that moment: the copy is still equal to its original,
// still round-trips, still serialises. The bug surfaces later as one holder's
// write appearing in another's value, with nothing pointing back here.
//
// Grouping them is deliberate. The rule is identical for all of them and the
// oracle is structural (see fuzz/aliascheck), so a clone function added to this
// package can be listed here in four lines and needs no oracle of its own.
func FuzzAgentClonesShareNoMutableState(f *testing.F) {
	f.Add(uint8(0))
	f.Add(uint8(3))
	f.Add(uint8(6))

	f.Fuzz(func(t *testing.T, variant uint8) {
		depth := int(variant%4) + 2

		for _, tc := range []struct {
			name string
			// run populates a fresh zero value to depth, copies it, and returns
			// both for comparison.
			run func(depth int) (original, copied any)
			// normalizes marks a copy that deliberately does not round-trip:
			// cloneDelegateStartDescriptor routes provenance through
			// provenance.Clone, which nils an empty value by design, so equality
			// is the wrong assertion for it. Aliasing is still checked.
			normalizes bool
		}{
			{name: "client mutation record", run: func(d int) (any, any) {
				var v mutationstore.Record
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, mutationstore.CloneRecord(v)
			}},
			{name: "client mutation preconditions", run: func(d int) (any, any) {
				var v mutationstore.Preconditions
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, mutationstore.ClonePreconditions(v)
			}},
			{name: "delegate terminal packet", run: func(d int) (any, any) {
				var v delegatestore.TerminalPacket
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, delegatetree.CloneTerminalPacket(v)
			}},
			{name: "watch event filter", run: func(d int) (any, any) {
				var v watch.EventFilter
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, *watch.CloneEventFilter(&v)
			}},
			{name: "watch send args", run: func(d int) (any, any) {
				var v watch.Send
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, *watch.CloneSend(&v)
			}},
			{name: "client mutation snapshot", normalizes: true, run: func(d int) (any, any) {
				// mutationstore.CloneInput rebuilds with make(len), turning a nil
				// input slice into an empty one.
				var v mutationstore.Snapshot
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, mutationstore.CloneSnapshot(v)
			}},
			{name: "delegate start descriptor", normalizes: true, run: func(d int) (any, any) {
				var v delegatestore.Descriptor
				aliascheck.Populate(reflect.ValueOf(&v).Elem(), d)
				return v, cloneDelegateStartDescriptor(v)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				original, copied := tc.run(depth)
				if !tc.normalizes && !reflect.DeepEqual(original, copied) {
					t.Fatalf("%s: copy is not equal to its original", tc.name)
				}
				if shared := aliascheck.FindSharedStorage(
					reflect.ValueOf(original), reflect.ValueOf(copied), tc.name); shared != "" {
					t.Fatal(shared)
				}
			})
		}
	})
}

func FuzzDelegateConversationTransitions(f *testing.F) {
	f.Add([]byte{0, 2, 3, 4, 6, 8, 0, 2, 5, 6, 8})
	f.Add([]byte{1, 2, 3, 7, 9, 10, 6, 11})
	f.Add([]byte{0, 2, 3, 3, 4, 6, 8, 8})
	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 64 {
			program = program[:64]
		}
		c, _ := newDelegateControllerTestHarness(t, 2, 1)
		seedDelegateControllerIdle(t, c, "dlg_fuzz", "")
		fs := afero.NewMemMapFs()
		writer, err := transcript.NewWriterWithFS(fs, "/delegate.jsonl", transcript.Header{SessionID: "child-dlg_fuzz"})
		if err != nil {
			t.Fatalf("NewWriterWithFS: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		runtime := &Session{}
		runtime.attachTranscript(writer, nil)
		receiver := newFakeDelegateDeliveryReceiver()
		acceptedSteers := make(map[string]bool)
		boundSteers := make(map[string]bool)
		var deliveryPlans []delegateDeliveryPlan
		stopRequested := false

		for step, operation := range program {
			switch operation % 12 {
			case 0:
				if c.durable["dlg_fuzz"].Phase != delegatestore.PhaseIdle || c.durable["dlg_fuzz"].PendingStopSeq != 0 {
					break
				}
				reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_fuzz")
				if err != nil {
					break
				}
				if operation&0x80 != 0 {
					_, _ = c.RegisterInlineWaiter(reservation)
				}
				started, err := c.CommitStart(reservation)
				if err != nil {
					break
				}
				if c.AttachRuntime(started.lease, runtime) == nil {
					_, _ = c.AdmitStartInput(started.lease, func() error { return nil })
				}

			case 1:
				lease, ok := firstDelegateControllerBinding(c, true)
				if !ok {
					break
				}
				before := delegateConversationHistoryIDs(runtime)
				if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, fmt.Sprintf("steer-%d-%d", step, operation)); err == nil {
					after := delegateConversationHistoryIDs(runtime)
					if len(after) != len(before)+1 {
						t.Fatalf("accepted steer history grew from %d to %d", len(before), len(after))
					}
					acceptedSteers[after[len(after)-1]] = true
				}

			case 2:
				lease, ok := firstDelegateControllerBinding(c, true)
				if !ok {
					break
				}
				pending := delegateConversationPendingSteers(c, lease.delegateID)
				if _, err := completeDelegateModelRequest(c, lease); err == nil {
					present := delegateConversationHistoryIDSet(runtime)
					for _, id := range pending {
						if !present[id] {
							continue
						}
						if boundSteers[id] {
							t.Fatalf("steer %s bound twice", id)
						}
						boundSteers[id] = true
					}
				}

			case 3:
				if lease, ok := firstDelegateControllerBinding(c, true); ok {
					_, _, _ = c.prepareSettlementForTest(lease, nil)
				}

			case 4:
				if lease, ok := firstDelegateControllerBinding(c, true); ok {
					packet := delegateControllerReportedPacket(fmt.Sprintf("report-%d", step))
					_, _, _ = c.prepareSettlementForTest(lease, &packet)
				}

			case 5, 6:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					finish := delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "fuzz_finish"}
					if operation%12 == 5 {
						finish.outcome = delegatestore.OutcomeCompleted
					}
					if plans, err := c.FinishGeneration(lease, finish); err == nil {
						deliveryPlans = append(deliveryPlans, plans.deliveries...)
					}
				}

			case 7:
				stale := delegateLease{delegateID: "dlg_fuzz", generation: c.durable["dlg_fuzz"].Generation + 1}
				before := cloneDelegateControllerState(t, c.durable)
				plans, err := c.FinishGeneration(stale, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "stale"})
				if err != nil || len(plans.updates) != 0 || !reflect.DeepEqual(before, c.durable) {
					t.Fatalf("stale finish mutated state: err=%v plans=%#v", err, plans)
				}

			case 8:
				if len(deliveryPlans) == 0 {
					deliveryPlans = append(deliveryPlans, c.ReplayDeliveries()...)
				}
				if len(deliveryPlans) == 0 {
					break
				}
				plan := deliveryPlans[0]
				deliveryPlans = deliveryPlans[1:]
				if plan.waiter == nil {
					plans, _ := deliverDelegatePacket(plan, receiver)
					deliveryPlans = append(deliveryPlans, plans.deliveries...)
					break
				}
				_, _ = deliverDelegatePacket(plan, nil)
				resolution := <-plan.waiter.resolution
				if resolution.commit != nil {
					plans, _ := resolution.commit.Complete(operation&1 == 0)
					deliveryPlans = append(deliveryPlans, plans.deliveries...)
				}

			case 9:
				if waiter := delegateConversationFirstWaiter(c); waiter != nil {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					if resolution := c.waitForDelegateInline(ctx, waiter); !resolution.fallback {
						t.Fatalf("unclaimed waiter timeout = %#v", resolution)
					}
				}

			case 10:
				if !stopRequested {
					appendDelegateControllerStopRequest(t, c, "dlg_fuzz")
					stopRequested = true
				}

			case 11:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					_ = c.BeginTool(lease)
				}
			}

			assertDelegateConversationInvariants(t, c, runtime, acceptedSteers, stopRequested)
		}
	})
}

func assertDelegateConversationInvariants(t *testing.T, c *delegateTreeController, runtime *Session, acceptedSteers map[string]bool, stopRequested bool) {
	t.Helper()
	historyIDs := delegateConversationHistoryIDSet(runtime)
	for id := range acceptedSteers {
		if !historyIDs[id] {
			t.Fatalf("accepted steer %s disappeared from the conversation", id)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable["dlg_fuzz"]
	if aggregate.Phase == delegatestore.PhaseSettling && aggregate.PreparedTerminal == nil {
		t.Fatal("durable settling has no prepared terminal")
	}
	if aggregate.Phase != delegatestore.PhaseSettling && aggregate.Phase != delegatestore.PhaseStopping && aggregate.PreparedTerminal != nil {
		t.Fatalf("phase %s retained prepared terminal", aggregate.Phase)
	}
	if stopRequested && aggregate.PendingStopSeq != 0 && aggregate.Phase != delegatestore.PhaseStopping && aggregate.Phase != delegatestore.PhaseClosed {
		t.Fatalf("stop precedence regressed to phase %s", aggregate.Phase)
	}
	for _, delivery := range aggregate.PendingDeliveries {
		if err := pendingDeliveryIDShapeError(aggregate.DelegateID, delivery); err != nil {
			t.Fatal(err)
		}
	}
	if live := c.live["dlg_fuzz"]; live != nil {
		for generation, waiter := range live.waiters {
			if waiter == nil || waiter.generation != generation {
				t.Fatalf("waiter key %d does not match %#v", generation, waiter)
			}
		}
	}
	if aggregate.LatestOutcome != nil && string(aggregate.LatestOutcome.Status) == string(delegatestore.DispositionCompletedNoAction) {
		t.Fatalf("private disposition leaked as public outcome: %#v", aggregate.LatestOutcome)
	}
}

func delegateConversationHistoryIDs(runtime *Session) []string {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	ids := make([]string, 0, len(runtime.history))
	for _, turn := range runtime.history {
		if turn.StableTurnID != "" {
			ids = append(ids, turn.StableTurnID)
		}
	}
	return ids
}

func delegateConversationHistoryIDSet(runtime *Session) map[string]bool {
	ids := delegateConversationHistoryIDs(runtime)
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func delegateConversationPendingSteers(c *delegateTreeController, delegateID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[delegateID]
	if live == nil {
		return nil
	}
	ids := make([]string, 0, len(live.pendingSteers))
	for _, pending := range live.pendingSteers {
		ids = append(ids, pending.entryID)
	}
	return ids
}

func delegateConversationFirstWaiter(c *delegateTreeController) *delegateInlineWaiter {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live["dlg_fuzz"]
	if live == nil {
		return nil
	}
	for _, waiter := range live.waiters {
		return waiter
	}
	return nil
}

// FuzzSubagentPolicyProgram exercises the policy decisions that surround a real
// prepare/spawn. The child runs through a scripted provider and a deny-all
// execution environment, so no provider, network, or process boundary is used.
func FuzzSubagentPolicyProgram(f *testing.F) {
	for _, seed := range []byte{0, 1, 2, 3, 4, 5, 6} {
		f.Add([]byte{seed})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		selector := byte(0)
		if len(data) > 0 {
			selector = data[0] % 7
		}
		assertSubagentPolicyHelpers(t, selector)

		var parentEnv execenv.ExecutionEnvironment = &agenttest.DenyEnv{WorkDir: t.TempDir()}
		workspace := ""
		var sandboxProbers []sandbox.Prober
		if selector == 1 {
			workspace = t.TempDir()
			parentEnv = execenv.NewLocalExecutionEnvironment(workspace)
			sandboxProbers = []sandbox.Prober{bwrapCapableProber(workspace)}
		}
		parent := safzNewParent(t, agenttest.NewFakeClock(), 2, []int{0}, parentEnv, sandboxProbers...)
		args := delegateArgs{Task: "inspect policy", ReasoningEffort: "low"}
		wantRejected := false

		switch selector {
		case 0:
			// Default child and its inherited delegation policy.
		case 1:
			args.AgentType = "safz_tools"
		case 2:
			args.AgentType = "safz_alltools"
		case 3:
			args.AgentType = "unknown-policy-agent"
			wantRejected = true
		case 4:
			parent.mu.Lock()
			parent.delegationAllowance = 0
			parent.mu.Unlock()
			wantRejected = true
		case 5:
			args.DelegationAllowance = new(0)
			args.WatchParent = true
		case 6:
			args.ResultSchema = map[string]any{"type": "object", "required": []any{"result"}}
		}

		result := parent.createDelegate(context.Background(), args)
		if wantRejected {
			if result.Err == nil {
				t.Fatalf("selector %d: create succeeded, want a rejection", selector)
			}
			turns, _ := parent.delegateController.admittedTurns()
			drives := parent.delegateController.admittedDrives()
			if turns != 0 || drives != 0 {
				t.Fatalf("selector %d: rejected create leaked %d turn slots (%d jobs, %d drives)", selector, turns+drives, turns, drives)
			}
			return
		}
		if result.Err != nil {
			t.Fatalf("selector %d: createDelegate: %v", selector, result.Err)
		}
		if result.ChildSessionID == "" {
			t.Fatalf("selector %d: create result has no child session: %+v", selector, result)
		}
		sub := parent.getSub(result.ChildSessionID)
		if sub == nil || sub.sess == nil {
			t.Fatalf("selector %d: created child %q was not tracked", selector, result.ChildSessionID)
		}
		if sub.sess.reg.Get("ask_user") != nil {
			t.Fatalf("selector %d: child received protected ask_user tool", selector)
		}
		if selector == 1 {
			childEnv, ok := sub.sess.env.(*execenv.LocalExecutionEnvironment)
			if !ok || childEnv.Sandbox == nil || !childEnv.Sandbox.Enforced() || childEnv.Sandbox.Mode != sandbox.ModeReadOnly {
				t.Fatalf("selector %d: child environment = %#v, want enforced read-only sandbox", selector, sub.sess.env)
			}
			for _, name := range []string{"read_file", "grep", "task_list"} {
				if sub.sess.reg.Get(name) == nil {
					t.Fatalf("explicit-tool child missing %q", name)
				}
			}
			if sub.sess.reg.Get("delegate") != nil {
				t.Fatal("explicit-tool child received delegate outside its allow-list")
			}
		}
		safzWaitDone(t, sub)
	})
}

func assertSubagentPolicyHelpers(t *testing.T, selector byte) {
	t.Helper()
	// job_watch is available to subagents; only delegation is root-only job
	// control under the current policy.
	if got := removeRootOnlySubagentTools([]string{"read_file", "delegate", "job_watch"}); len(got) != 2 || got[0] != "read_file" || got[1] != "job_watch" {
		t.Fatalf("root-only removal = %v, want [read_file job_watch]", got)
	}
	if got := removeStrings([]string{"a", "b"}, nil); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("nil removal changed input: %v", got)
	}

	policyCases := []struct {
		agent       *plugin.Agent
		canDelegate bool
		wantAll     bool
		wantAllow   []string
		wantDeny    bool
	}{
		{agent: &plugin.Agent{AllTools: true}, wantAll: true},
		// task_list, compact_context, use_skill, and the job-supervision tools
		// ride along on every explicit allow-list: none is an opt-in capability
		// (commits cec0b9bb5, "fix(subagents): compact_context in the default
		// surface"; #1427, "delegates keep use_skill so skill-directed briefs
		// work"; and #2645, "subagents keep their own-job supervision tools").
		{agent: &plugin.Agent{Tools: []string{"read_file"}}, wantAllow: []string{"read_file", "task_list", "compact_context", "use_skill", "job_list", "job_status", "job_stop", "job_watch"}},
		// A can-delegate untyped child keeps delegate and job_watch but still
		// denies the tools no subagent may hold (#6080).
		{canDelegate: true, wantDeny: true},
		{wantDeny: true},
	}
	pc := policyCases[int(selector)%len(policyCases)]
	all, allowed, denied := baseSubagentToolPolicy(pc.agent, pc.canDelegate)
	if all != pc.wantAll || strings.Join(allowed, ",") != strings.Join(pc.wantAllow, ",") || (len(denied) > 0) != pc.wantDeny {
		t.Fatalf("base policy = all:%v allow:%v deny:%v", all, allowed, denied)
	}
	if pc.canDelegate && !pc.wantAll {
		for _, name := range protectedGrantTools() {
			if !hasString(denied, name) {
				t.Fatalf("can-delegate policy does not deny protected tool %q: %v", name, denied)
			}
		}
	}
	frozen := frozenSubagentToolNames(all, allowed, denied)
	if all && (len(frozen) != 1 || frozen[0] != "*") {
		t.Fatalf("all-tools frozen policy = %v", frozen)
	}

	local := execenv.NewLocalExecutionEnvironment(t.TempDir())
	for _, row := range []struct {
		policy execenv.EnvVarPolicy
		name   string
	}{
		{execenv.EnvPolicyAll, "all"},
		{execenv.EnvPolicyNone, "none"},
		{execenv.EnvPolicyCoreOnly, "core_only"},
		{execenv.EnvPolicyDefault, "default"},
	} {
		local.EnvPolicy = row.policy
		if got := localEnvPolicyName(local); got != row.name {
			t.Fatalf("localEnvPolicyName(%v) = %q, want %q", row.policy, got, row.name)
		}
	}

	unmarshalable := make(chan int)
	cloned := cloneMap(map[string]any{"channel": unmarshalable})
	if cloned["channel"] != unmarshalable {
		t.Fatal("cloneMap marshal fallback did not preserve shallow value")
	}
	if _, err := (delegatestore.Descriptor{FrozenSkillBodies: []string{"orphan"}}).RestoreFrozenSkillBodies(); err == nil {
		t.Fatal("orphan frozen skill body was accepted")
	}
	if _, err := (delegatestore.Descriptor{FrozenSkillNames: []string{"skill"}}).RestoreFrozenSkillBodies(); err == nil {
		t.Fatal("missing frozen skill body was accepted")
	}
	if _, err := (delegatestore.Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"body"}}).RestoreFrozenSkillBodies(); err == nil {
		t.Fatal("misaligned frozen skill descriptor was accepted")
	}
	if _, err := (delegatestore.Descriptor{FrozenSkillNames: []string{"skill"}, FrozenSkillBodies: []string{"  "}}).RestoreFrozenSkillBodies(); err == nil {
		t.Fatal("blank frozen skill body was accepted")
	}
}

type safzEnumerableAdapter struct {
	*agenttest.ScriptedAdapter
	models []registry.Model
}

func (a *safzEnumerableAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	return append([]registry.Model(nil), a.models...), nil
}

// safzResolveProfile is the parent's cross-provider resolver. A "prefix/model"
// ref that the base profile treats as a provider switch reaches this; refs
// carrying "boom" error (driving the resolve-error branch), any other resolves
// (driving the cross-provider WithCommunicateOverridesFrom branch).
func safzResolveProfile(ref string) (*provider.Profile, error) {
	if strings.Contains(ref, "boom") {
		return nil, fmt.Errorf("safz resolve error for %q", ref)
	}
	return NewOpenAIProfile("gpt-5"), nil
}

// safzSkillBody is the on-disk SKILL.md a parent registers so the agent-skill
// population branch (a skill with a non-empty body -> frozen skill
// descriptor) is reachable; without a real body no frozen skill is built
// and the branch is skipped.
const safzSkillBody = `---
name: safz-skill
description: a fuzz skill
---

The safz fuzz skill body, exercising frozen-skill population and restore.
`

// safzRegisterAgents installs a spread of plugin agent shapes so a fuzzed
// agent_type exercises every branch of the agent-config lookup: all-tools, an
// explicit tool allow-list, a custom (non-builtin) system prompt, a builtin
// prompt, a model override, and a tasked agent. Called on a freshly built parent
// before any concurrent use, so the direct map write is race-free.
func safzRegisterAgents(sess *Session) {
	add := func(a plugin.Agent) { sess.plugins.agents[a.Name] = a }
	add(plugin.Agent{Name: "safz_alltools", AllTools: true, PluginName: "safz"})
	add(plugin.Agent{Name: "safz_tools", Tools: []string{"read_file", "grep"}, PluginName: "safz"})
	add(plugin.Agent{Name: "safz_prompt", SystemPrompt: "custom role prompt", PluginName: "safz", Description: "d"})
	add(plugin.Agent{Name: "safz_builtinprompt", SystemPrompt: "builtin role prompt", PluginName: "builtin"})
	add(plugin.Agent{Name: "safz_model", Model: "gpt-5.3", SystemPrompt: "model agent", PluginName: "safz"})
	add(plugin.Agent{Name: "safz_badmodel", Model: "no_such_model_zzz", SystemPrompt: "bad model agent", PluginName: "safz"})
	add(plugin.Agent{Name: "safz_crossmodel", Model: "anthropic/claude-x", SystemPrompt: "cross model agent", PluginName: "safz"})
	add(plugin.Agent{Name: "safz_crossbad", Model: "anthropic/boom", SystemPrompt: "cross bad model agent", PluginName: "safz"})
	add(plugin.Agent{Name: "safz_tasks", PluginName: "safz", Tasks: []taskpkg.TaskTemplate{{Title: "t1", Prompt: "do step 1"}}})
	add(plugin.Agent{Name: "safz_skilled", SystemPrompt: "skilled role prompt", PluginName: "safz", Skills: []string{"safz-skill"}})
}

// safzRegisterSkill writes a real SKILL.md and registers it on the parent so a
// skilled agent's Skills resolve to a non-empty body (the map write happens on a
// freshly built parent before any concurrent use, so it is race-free).
func safzRegisterSkill(t *testing.T, sess *Session) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(path, []byte(safzSkillBody), 0o600); err != nil {
		t.Fatalf("safzRegisterSkill: write skill: %v", err)
	}
	sess.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{"safz-skill": {CatalogName: "safz-skill", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "safz-skill", SkillFile: path}}}}, nil)
}

// safzNewParent builds a parent Session wired for offline subagent orchestration:
// a scripted parent adapter, a per-child scripted adapter (via the childClient
// factory seam), an injected fake clock, and an event drain so a spawning run
// never blocks on emit. env selects the execution environment (a Local env when
// the target needs the working_dir override + env-policy branches; a DenyEnv when
// a child actually runs, so no real process/disk is ever touched).
func safzNewParent(t *testing.T, clk *agenttest.FakeClock, maxDepth int, childScript []int, env execenv.ExecutionEnvironment, sandboxProbers ...sandbox.Prober) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&safzEnumerableAdapter{
		ScriptedAdapter: &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
			return agenttest.FinalResponse("parent")
		}},
		models: []registry.Model{{ID: "gpt-5"}, {ID: "gpt-5.2"}, {ID: "gpt-5.3"}},
	})
	cfg := SessionConfig{
		MaxSubagentDepth:      maxDepth,
		StateDir:              t.TempDir(),
		clock:                 clk,
		MaxToolRoundsPerInput: 6,
		LLMSleep:              func(context.Context, time.Duration) error { return nil },
		ResolveProfile:        safzResolveProfile,
	}
	if len(sandboxProbers) != 0 {
		cfg.testOnly.sandboxProber = sandboxProbers[0]
	}
	cfg.testOnly.childClientFactory = func() *llm.Client {
		cc := llm.NewClient()
		cc.Register(&safzEnumerableAdapter{
			ScriptedAdapter: &agenttest.ScriptedAdapter{Provider: "openai", Responder: newChildResponder(childScript)},
			models:          []registry.Model{{ID: "gpt-5"}, {ID: "gpt-5.2"}, {ID: "gpt-5.3"}},
		})
		registerTestSessionNamer(cc)
		return cc
	}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("safzNewParent: NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	t.Cleanup(func() {
		sess.Close()
		<-drainDone
	})
	safzRegisterAgents(sess)
	safzRegisterSkill(t, sess)
	return sess
}

// safzWaitDone blocks until the subagent's initial run finalizes (goes idle).
func safzWaitDone(t *testing.T, sub *subagent) {
	t.Helper()
	<-sub.done
}

func FuzzDelegateControllerTransitions(f *testing.F) {
	f.Add([]byte{0, 2, 3, 4, 5, 6, 2, 3, 4, 5})
	f.Add([]byte{0, 1, 0, 2, 3, 4, 5, 8, 9})
	f.Add([]byte{0, 2, 3, 4, 5, 7, 2, 5})
	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 64 {
			program = program[:64]
		}
		c, _ := newDelegateControllerTestHarness(t, 3, 2)
		seenGeneration := make(map[string]uint64)
		closed := make(map[string]bool)
		runtimes := make(map[string]*Session)

		for _, operation := range program {
			switch operation % 10 {
			case 0:
				_, _ = c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
			case 1:
				if reservation := firstDelegateControllerReservation(c); reservation != nil {
					_ = c.AbortStart(reservation)
				}
			case 2:
				if reservation := firstDelegateControllerReservation(c); reservation != nil {
					_, _ = c.CommitStart(reservation)
				}
			case 3:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					runtime := &Session{}
					if c.AttachRuntime(lease, runtime) == nil {
						runtimes[lease.delegateID] = runtime
					}
				}
			case 4:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					_, _ = c.AdmitStartInput(lease, func() error { return nil })
				}
			case 5:
				if lease, ok := firstDelegateControllerBinding(c, true); ok {
					_, _ = c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "fuzz_finish"})
				}
			case 6:
				if id := firstDelegateControllerIdle(c, false); id != "" {
					_, _ = c.ReserveStart(rootDelegateActor("root-session"), id)
				}
			case 7:
				if id := firstDelegateControllerIdle(c, false); id != "" && runtimes[id] != nil {
					_, _ = c.ReserveAttention(runtimes[id], "attention-fuzz")
				}
			case 8:
				if id := firstDelegateControllerIdle(c, false); id != "" {
					c.mu.Lock()
					_, _ = c.appendLocked(delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         id,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "fuzz_closed"},
					})
					c.mu.Unlock()
				}
			case 9:
				if id := firstDelegateControllerIdle(c, true); id != "" {
					if _, err := c.ReserveStart(rootDelegateActor("root-session"), id); err == nil {
						t.Fatalf("closed delegate %s reopened", id)
					}
				}
			}
			assertDelegateControllerFuzzInvariants(t, c, seenGeneration, closed)
		}
	})
}

func firstDelegateControllerReservation(c *delegateTreeController) *delegateStartReservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	tokens := make([]uint64, 0, len(c.reservations))
	for token := range c.reservations {
		tokens = append(tokens, token)
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i] < tokens[j] })
	if len(tokens) == 0 {
		return nil
	}
	return c.reservations[tokens[0]].receipt
}

func firstDelegateControllerBinding(c *delegateTreeController, requireReady bool) (delegateLease, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := delegateControllerSortedIDs(c.durable)
	for _, id := range ids {
		live := c.live[id]
		if live == nil || live.binding == nil || requireReady && !live.binding.Ready() {
			continue
		}
		return live.binding.Lease(), true
	}
	return delegateLease{}, false
}

func firstDelegateControllerIdle(c *delegateTreeController, closed bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range delegateControllerSortedIDs(c.durable) {
		aggregate := c.durable[id]
		if closed && aggregate.Phase == delegatestore.PhaseClosed && !aggregate.Resumable {
			return id
		}
		if !closed && aggregate.Phase == delegatestore.PhaseIdle && aggregate.Resumable {
			return id
		}
	}
	return ""
}

func delegateControllerSortedIDs(state delegatestore.State) []string {
	ids := make([]string, 0, len(state))
	for id := range state {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func assertDelegateControllerFuzzInvariants(t *testing.T, c *delegateTreeController, seenGeneration map[string]uint64, closed map[string]bool) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()

	wantTurns, wantDrives := 0, 0
	for _, reservation := range c.reservations {
		if reservation.capacityKind == delegateDriveCapacity {
			wantDrives++
		} else {
			wantTurns++
		}
	}
	for id, aggregate := range c.durable {
		if aggregate.Generation < seenGeneration[id] {
			t.Fatalf("delegate %s generation regressed from %d to %d", id, seenGeneration[id], aggregate.Generation)
		}
		seenGeneration[id] = aggregate.Generation
		if closed[id] && aggregate.Resumable {
			t.Fatalf("delegate %s reopened resumability", id)
		}
		if !aggregate.Resumable {
			closed[id] = true
		}
		live := c.live[id]
		if live != nil && live.binding != nil {
			if !aggregate.CurrentRunOpen || live.binding.Lease().delegateID != id || live.binding.Lease().generation != aggregate.Generation {
				t.Fatalf("delegate %s binding %#v does not match durable aggregate %#v", id, live.binding, aggregate)
			}
			if aggregate.Trigger == delegatestore.TriggerAttention {
				wantDrives++
			} else {
				wantTurns++
			}
		}
		for _, delivery := range aggregate.PendingDeliveries {
			if err := pendingDeliveryIDShapeError(id, delivery); err != nil {
				t.Fatalf("delegate %s used non-deterministic durable correlation: %v", id, err)
			}
		}
	}
	if c.turnsInUse != wantTurns || c.drivesInUse != wantDrives {
		t.Fatalf("capacity = (%d,%d), reservations+bindings = (%d,%d)", c.turnsInUse, c.drivesInUse, wantTurns, wantDrives)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load persisted events: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold persisted events: %v", err)
	}
	if !reflect.DeepEqual(folded, c.durable) {
		t.Fatalf("persisted fold differs from c.durable:\n got %#v\nwant %#v", folded, c.durable)
	}
}

// pendingDeliveryIDShapeError reports a pending delivery whose id is not the
// deterministic one its packet kind names: <id>/delivery/<generation> for a
// generation's report, <id>/update/<journal seq> for an update.
func pendingDeliveryIDShapeError(delegateID string, delivery delegatestore.PendingDelivery) error {
	if delivery.Packet.Kind == delegatestore.PacketUpdate {
		seqText, found := strings.CutPrefix(delivery.DeliveryID, delegateID+"/update/")
		seq, err := strconv.ParseUint(seqText, 10, 64)
		if !found || err != nil || seq == 0 || delegatestore.UpdateDeliveryID(delegateID, seq) != delivery.DeliveryID {
			return fmt.Errorf("update delivery ID %q, want %s/update/<seq>", delivery.DeliveryID, delegateID)
		}
		return nil
	}
	if want := delegatetree.DeliveryID(delegateID, delivery.Generation); delivery.DeliveryID != want {
		return fmt.Errorf("delivery ID %q, want %q", delivery.DeliveryID, want)
	}
	return nil
}

func FuzzDelegateRestartEquivalence(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{1, 0, 3, 2, 1})
	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 32 {
			program = program[:32]
		}
		uninterrupted, _ := newDelegateControllerTestHarness(t, 4, 2)
		restarting, path := newDelegateControllerTestHarness(t, 4, 2)
		seedRestartFuzzHistory(t, uninterrupted, program)
		seedRestartFuzzHistory(t, restarting, program)
		seedDelegateShellStoreAt(t, filepath.Join(jobsDir(uninterrupted.stateDir, "child-dlg_child"), "jobs.jsonl"))
		seedDelegateShellStoreAt(t, filepath.Join(jobsDir(restarting.stateDir, "child-dlg_child"), "jobs.jsonl"))

		// Process-local delivery claims and receipts do not survive a process
		// boundary. The uninterrupted comparison drops the same evidence while
		// the restarted controller proves it is absent after reopen.
		uninterrupted.mu.Lock()
		uninterrupted.deliveries = make(map[uint64]*delegateDeliveryAdmission)
		uninterrupted.deliveryClaims = make(map[string]*delegateDeliveryClaim)
		uninterrupted.evidenceVersion++
		uninterrupted.mu.Unlock()
		restarted := reopenDelegateController(t, restarting, path)

		reconcileRestartFuzzToQuiescence(t, uninterrupted)
		reconcileRestartFuzzToQuiescence(t, restarted)
		if !reflect.DeepEqual(uninterrupted.durable, restarted.durable) {
			t.Fatalf("restart state differs:\nuninterrupted=%#v\nrestarted=%#v", uninterrupted.durable, restarted.durable)
		}
		if len(restarted.live) != 0 {
			t.Fatalf("restart constructed runtime/provider state: %#v", restarted.live)
		}
		for name, controller := range map[string]*delegateTreeController{"uninterrupted": uninterrupted, "restarted": restarted} {
			shell, err := delegatetree.CollectShellRuntimeLossEvidence(filepath.Join(jobsDir(controller.stateDir, "child-dlg_child"), "jobs.jsonl"))
			if err != nil {
				t.Fatalf("%s collect repaired shell: %v", name, err)
			}
			if len(shell.RunningJobIDs) != 0 || len(shell.PendingNotification) != 0 {
				t.Fatalf("%s shell evidence survived quiescence: %#v", name, shell)
			}
		}
		completedMembers := completedDelegateStopMembers(t, restarted)
		for senderID, aggregate := range restarted.durable {
			for _, delivery := range aggregate.PendingDeliveries {
				if _, covered := completedMembers[delivery.OwnerDelegateID]; covered {
					t.Fatalf("covered-owner delivery survived completion: sender=%s owner=%s", senderID, delivery.OwnerDelegateID)
				}
			}
		}
	})
}

func reconcileRestartFuzzToQuiescence(t *testing.T, c *delegateTreeController) {
	t.Helper()
	for cycle := 0; cycle < 32; cycle++ {
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
		if err != nil {
			t.Fatalf("cycle %d collect evidence: %v", cycle, err)
		}
		plans, err := c.Reconcile(evidence)
		if err != nil {
			t.Fatalf("cycle %d Reconcile: %v", cycle, err)
		}
		for _, plan := range plans.shellRepairs {
			if err := executeDelegateShellRepair(plan, c.now()); err != nil {
				t.Fatalf("cycle %d shell repair: %v", cycle, err)
			}
		}
		for _, plan := range plans.attention {
			if err := c.executeDelegateAttentionCleanup(plan); err != nil {
				t.Fatalf("cycle %d attention cleanup: %v", cycle, err)
			}
		}
		if c.stop == nil && len(plans.shellRepairs) == 0 && len(plans.attention) == 0 {
			return
		}
	}
	t.Fatal("reconciliation did not reach quiescence in 32 monotonic cycles")
}

func completedDelegateStopMembers(t *testing.T, c *delegateTreeController) map[string]struct{} {
	t.Helper()
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load completed stop events: %v", err)
	}
	targetID := ""
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateSubtreeStopCompleted && event.SubtreeStopCompleted != nil {
			targetID = event.DelegateID
		}
	}
	if targetID == "" {
		t.Fatal("restart fuzz did not complete its durable stop")
	}
	members := map[string]struct{}{targetID: {}}
	for changed := true; changed; {
		changed = false
		for id, aggregate := range c.durable {
			if aggregate == nil {
				continue
			}
			if _, included := members[id]; included {
				continue
			}
			if _, parentIncluded := members[aggregate.Descriptor.ParentDelegateID]; parentIncluded {
				members[id] = struct{}{}
				changed = true
			}
		}
	}
	return members
}

func seedRestartFuzzHistory(t *testing.T, c *delegateTreeController, program []byte) {
	t.Helper()
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	for step, operation := range program {
		switch operation % 4 {
		case 0:
			aggregate := c.durable["dlg_child"]
			if aggregate.Phase == delegatestore.PhaseIdle && aggregate.PendingStopSeq == 0 {
				seedDelegateControllerDelivery(t, c, "dlg_child")
			}
		case 1:
			aggregate := c.durable["dlg_parent"]
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 {
				continue
			}
			c.mu.Lock()
			_, err := c.appendLocked(delegateControllerRunStartedEvent("dlg_parent", aggregate.Generation+1, delegatestore.TriggerOwnerInput, c.now()))
			c.mu.Unlock()
			if err != nil {
				t.Fatalf("step %d seed running parent: %v", step, err)
			}
		case 2:
			aggregate := c.durable["dlg_child"]
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 {
				continue
			}
			lease := delegateLease{delegateID: "dlg_child", generation: aggregate.Generation + 1}
			packet := delegateControllerReportedPacket("prepared")
			c.mu.Lock()
			_, err := c.appendLocked(
				delegateControllerRunStartedEvent(lease.delegateID, lease.generation, delegatestore.TriggerOwnerInput, c.now()),
				delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: lease.delegateID, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: lease.generation, Packet: packet}},
			)
			c.mu.Unlock()
			if err != nil {
				t.Fatalf("step %d seed prepared child: %v", step, err)
			}
		case 3:
			if c.stop == nil {
				_, _, _, _ = c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
			}
		}
	}
	if c.stop == nil {
		if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent"); err != nil {
			t.Fatalf("final StopSubtree: %v", err)
		}
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load seeded history: %v", err)
	}
	_, c.reconcileOrder = delegatestore.RecoverRuns(events, c.durable, leaseForRun)
}

// FuzzDelegateSandboxPolicyProgram drives the delegate sandbox floor and its
// durable snapshot boundary. The restore probe provisions a local wrapper
// from fixture host facts without launching a sandboxed process.
//
// Oracles:
//   - valid delegate policies are never less confining than their parent;
//   - network access cannot be escalated; and
//   - snapshots round-trip without aliasing mutable policy inputs.
func FuzzDelegateSandboxPolicyProgram(f *testing.F) {
	for _, seed := range []struct {
		program []byte
		mode    string
		path    string
	}{
		{[]byte{0, 0, 0, 0, 0}, "", "policy"},
		{[]byte{1, 1, 1, 1, 1}, "off", "/opt/secret"},
		{[]byte{2, 2, 2, 2, 2}, "read-only", "relative"},
		{[]byte{3, 3, 3, 3, 3}, "workspace-write", "~/cache"},
		{[]byte{4, 4, 4, 4, 4}, "restricted", "/srv/build"},
		{[]byte{5, 5, 5, 5, 5}, "mistyped", ""},
		{[]byte{0, 0, 0, 1, 2}, "", "net-only-off-parent"},
		{[]byte{1, 0, 0, 1, 2}, "", "net-only-sandboxed-parent"},
		{[]byte{0, 0, 1, 1, 3}, "off", "off-with-net"},
		{[]byte{0, 0, 1, 0, 3}, "off", "off-inherit"},
		{[]byte{3, 1, 4, 2, 1}, "restricted", "network-escalation"},
	} {
		f.Add(seed.program, seed.mode, seed.path)
	}

	f.Fuzz(func(t *testing.T, program []byte, suppliedMode, path string) {
		byteAt := func(index int) byte {
			if index < len(program) {
				return program[index]
			}
			return 0
		}
		allModes := sandbox.AllModes()
		parent := allModes[int(byteAt(0))%len(allModes)]
		parentNet := byteAt(1)&1 == 0
		requestMode := delegateSandboxRequestMode(byteAt(2), suppliedMode)
		requestNet := delegateSandboxRequestNet(byteAt(3))

		first, firstErr := delegatebox.Resolve(requestMode, requestNet, parent, parentNet)
		second, secondErr := delegatebox.Resolve(requestMode, requestNet, parent, parentNet)
		if (firstErr == nil) != (secondErr == nil) || !delegateSandboxPolicyEqual(first, second) {
			t.Fatalf("delegate sandbox decision was not deterministic: (%+v, %v) then (%+v, %v)", first, firstErr, second, secondErr)
		}
		if firstErr != nil {
			if refusal, ok := errors.AsType[*delegatebox.RequestError](firstErr); !ok || refusal.Class != "invalid_request" || len(refusal.InvalidParameters) == 0 {
				t.Fatalf("invalid sandbox request returned %T: %v", firstErr, firstErr)
			}
		} else if first != nil {
			if !first.Mode.AtLeastAsConfining(parent) {
				t.Fatalf("delegate mode %s escalates parent mode %s", first.Mode, parent)
			}
			if first.Network == nil {
				t.Fatal("non-off delegate policy omitted concrete network decision")
			}
			if !parentNet && *first.Network {
				t.Fatal("delegate escalated a network-off parent")
			}
			if len(first.DenylistAdd) != 0 || len(first.DenylistRemove) != 0 || len(first.ExtraReadRoots) != 0 || len(first.ExtraWritableRoots) != 0 {
				t.Fatalf("delegate policy unexpectedly originated non-mode inputs: %+v", first)
			}
		}
		if strings.TrimSpace(requestMode) == "" && requestNet == nil && (firstErr != nil || first != nil) {
			t.Fatalf("absent sandbox request = (%+v, %v), want inherit", first, firstErr)
		}

		// The recovery hint must enumerate exactly the non-escalating modes.
		allowed := delegatebox.AllowedModes(parent)
		for _, name := range allowed {
			mode, err := sandbox.ParseMode(name)
			if err != nil || !mode.AtLeastAsConfining(parent) {
				t.Fatalf("allowed mode %q is not valid under %s", name, parent)
			}
		}
		for _, mode := range allModes {
			contains := slices.Contains(allowed, mode.String())
			if contains != mode.AtLeastAsConfining(parent) {
				t.Fatalf("allowed mode set %q disagrees for %s under %s", allowed, mode, parent)
			}
		}

		delegateSandboxSnapshotContract(t, byteAt(4), path)
		delegateSandboxParentContract(t, parent, parentNet)
	})
}

func delegateSandboxRequestMode(selector byte, supplied string) string {
	switch selector % 6 {
	case 0:
		return ""
	case 1:
		return "off"
	case 2:
		return "read-only"
	case 3:
		return "workspace-write"
	case 4:
		return "restricted"
	default:
		return strings.TrimSpace(supplied)
	}
}

func delegateSandboxRequestNet(selector byte) *bool {
	switch selector % 3 {
	case 0:
		return nil
	case 1:
		value := false
		return &value
	default:
		value := true
		return &value
	}
}

func delegateSandboxPolicyEqual(a, b *sandbox.SandboxPolicy) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Mode != b.Mode || (a.Network == nil) != (b.Network == nil) {
		return false
	}
	return a.Network == nil || *a.Network == *b.Network
}

func delegateSandboxSnapshotContract(t *testing.T, selector byte, path string) {
	t.Helper()
	path = strings.TrimSpace(path)
	if path == "" {
		path = "policy"
	}
	if len(path) > 120 {
		path = path[:120]
	}
	modes := sandbox.AllModes()
	value := selector&1 == 0
	input := sandbox.SandboxPolicy{
		Mode:               modes[int(selector)%len(modes)],
		Network:            &value,
		DenylistAdd:        []string{path},
		DenylistRemove:     []string{"remove-" + path},
		ExtraWritableRoots: []string{"write-" + path},
		ExtraReadRoots:     []string{"read-" + path},
	}
	snap := delegatebox.Snapshot(&input)
	if input.Mode == sandbox.ModeOff {
		if snap != nil {
			t.Fatalf("off policy produced durable snapshot: %+v", snap)
		}
		return
	}
	if snap == nil {
		t.Fatal("sandboxed policy lost its snapshot")
	}
	if snap.Mode != input.Mode.String() || snap.Network == nil || *snap.Network != value {
		t.Fatalf("snapshot lost mode or network: %+v", snap)
	}
	if !slices.Equal(snap.DenylistAdd, input.DenylistAdd) || !slices.Equal(snap.DenylistRemove, input.DenylistRemove) || !slices.Equal(snap.ExtraWritableRoots, input.ExtraWritableRoots) || !slices.Equal(snap.ExtraReadRoots, input.ExtraReadRoots) {
		t.Fatalf("snapshot lost policy axes: %+v", snap)
	}
	input.DenylistAdd[0] = "mutated-input"
	if snap.DenylistAdd[0] == "mutated-input" {
		t.Fatal("snapshot aliases policy input")
	}
	restored := delegatebox.PolicyFromSnapshot(snap)
	if restored == nil || restored.Mode != input.Mode || restored.Network == nil || *restored.Network != value {
		t.Fatalf("snapshot did not round-trip: policy=%+v", restored)
	}
	if delegatebox.PolicyFromSnapshot(nil) != nil {
		t.Fatal("nil snapshot was accepted")
	}
	if delegatebox.PolicyFromSnapshot(&delegatestore.SandboxSnapshot{Mode: "not-a-mode"}) != nil {
		t.Fatal("invalid snapshot mode was accepted")
	}
}

func delegateSandboxParentContract(t *testing.T, mode sandbox.Mode, network bool) {
	t.Helper()
	plain := &Session{env: &agenttest.DenyEnv{}}
	if got := delegatebox.Parent(plain.currentEnv()); got.Mode != sandbox.ModeOff || !got.Network {
		t.Fatalf("non-local parent sandbox = %+v, want off/on", got)
	}
	local := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if snap := delegatebox.SnapshotFromEnv(local); snap != nil {
		t.Fatalf("unsandboxed local env produced snapshot: %+v", snap)
	}
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: mode, Network: network}
	session := &Session{env: local}
	wantNetwork := network
	if mode == sandbox.ModeOff {
		wantNetwork = true
	}
	if got := delegatebox.Parent(session.currentEnv()); got.Mode != mode || got.Network != wantNetwork {
		t.Fatalf("local parent sandbox = %+v, want (%s,%v)", got, mode, wantNetwork)
	}
	if _, err := provisionRestoredSandbox(SessionConfig{}, &agenttest.DenyEnv{}); err != nil {
		t.Fatalf("off sandbox restore returned error: %v", err)
	}
	if _, err := provisionRestoredSandbox(SessionConfig{Sandbox: "restricted"}, &agenttest.DenyEnv{}); err == nil {
		t.Fatal("non-local sandbox restore was accepted")
	}
	delegateSandboxProvisionContract(t)
}

func delegateSandboxProvisionContract(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("create synthetic git dir: %v", err)
	}
	local := execenv.NewLocalExecutionEnvironment(root)
	defer local.Cleanup()
	cfg := SessionConfig{Sandbox: "restricted"}
	cfg.testOnly.sandboxProber = sandboxtest.FakeProber{Facts: sandbox.HostFacts{
		OS:               "linux",
		Home:             t.TempDir(),
		BwrapPath:        "/fixture/bwrap",
		BwrapCapable:     true,
		OverlaySupported: true,
	}}
	if _, err := provisionRestoredSandbox(cfg, local); err != nil {
		t.Fatalf("provision restored sandbox: %v", err)
	}
	if local.Sandbox == nil || !local.Sandbox.Enforced() || local.Wrapper == nil {
		t.Fatalf("sandbox provision did not install full policy: sandbox=%v wrapper=%v", local.Sandbox, local.Wrapper)
	}
	snap := delegatebox.SnapshotFromEnv(local)
	if snap == nil || snap.Mode != sandbox.ModeRestricted.String() {
		t.Fatalf("sandbox env snapshot = %+v, want restricted policy", snap)
	}
	badResolve := SessionConfig{Sandbox: "mistyped"}
	badResolve.testOnly.sandboxProber = cfg.testOnly.sandboxProber
	if _, err := provisionRestoredSandbox(badResolve, execenv.NewLocalExecutionEnvironment(root)); err == nil {
		t.Fatal("invalid persisted sandbox mode was accepted")
	}
	badWrapper := SessionConfig{Sandbox: "restricted"}
	badWrapper.testOnly.sandboxProber = sandboxtest.FakeProber{Facts: sandbox.HostFacts{
		OS: "linux", Home: t.TempDir(), BwrapPath: "relative/bwrap", BwrapCapable: true,
	}}
	if _, err := provisionRestoredSandbox(badWrapper, execenv.NewLocalExecutionEnvironment(root)); err == nil {
		t.Fatal("relative sandbox backend path was accepted")
	}
}
