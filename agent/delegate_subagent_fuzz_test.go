//go:build evenerfuzz

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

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
