package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

func TestDelegateResourceCreate_ResultMatchesCommittedSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("stop wins before attach", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		constructionErr := errors.New("construction cancelled after committed stop")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point != "new_session" {
				return nil
			}
			plan := root.delegateController.Snapshot()
			if len(plan.rows) != 1 {
				t.Fatalf("committed snapshot rows = %#v, want one delegate", plan.rows)
			}
			_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), plan.rows[0].id)
			if err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			executeDelegateCancelPlan(cancelPlan)
			return constructionErr
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "stop before attach"})
		if !errors.Is(result.Err, constructionErr) {
			t.Fatalf("create error = %v, want construction diagnostic", result.Err)
		}
		if result.Status != jobstore.Status(delegateLifecycleRunning) || result.Reason != "stopped_by_parent" || result.Resumable == nil || !*result.Resumable {
			t.Fatalf("create result = %#v, want running/stopped_by_parent/resumable while the admitted subtree stop remains open", result)
		}
	})

	t.Run("permanent postcommit closure", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		constructionErr := errors.New("permanent committed construction failure")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				return constructionErr
			}
			return nil
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "close failed start"})
		if !errors.Is(result.Err, constructionErr) {
			t.Fatalf("create error = %v, want construction diagnostic", result.Err)
		}
		if result.Status != jobstore.Status(delegateLifecycleIdle) || result.Reason != "construction_failed" || result.Resumable == nil || *result.Resumable {
			t.Fatalf("create result = %#v, want idle/construction_failed/not resumable", result)
		}
	})

	t.Run("compensating append failure", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		constructionErr := errors.New("construction failure before failed compensation")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point != "new_session" {
				return nil
			}
			if err := root.delegateController.store.Close(); err != nil {
				t.Fatalf("close delegate store: %v", err)
			}
			return constructionErr
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "retain fenced start"})
		if !errors.Is(result.Err, constructionErr) || !errors.Is(result.Err, delegatestore.ErrStoreClosed) {
			t.Fatalf("create error = %v, want construction and compensating append diagnostics", result.Err)
		}
		if result.Status != jobstore.StatusRunning || result.Reason != "" || result.Resumable == nil || !*result.Resumable {
			t.Fatalf("create result = %#v, want exact running/resumable committed snapshot", result)
		}
		root.delegateController.mu.Lock()
		live := root.delegateController.live[result.DelegateID]
		root.delegateController.mu.Unlock()
		if live == nil || !live.recoveryRequired {
			t.Fatalf("append-failed delegate live state = %#v, want recovery fence", live)
		}
	})
}

func TestDelegateResourceCreate_UsesFrozenDescriptorAfterCommit(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	adapter := newTask6FrozenDescriptorAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)

	loopDetection := false
	root.mu.Lock()
	root.cfg.ReasoningEffort = "low"
	root.cfg.UserInstructionOverride = "FROZEN USER INSTRUCTION"
	root.cfg.ShareTasksWithChildren = true
	root.cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"read_file": {MaxChars: 111, MaxLines: 7, Strategy: schema.TruncHeadTail},
	}
	root.cfg.ModelFallbacks = []string{"openai/frozen-fallback"}
	root.cfg.EnableLoopDetection = &loopDetection
	root.cfg.MCPConfigFiles = []string{"parent-only.mcp.json"}
	root.cfg.MCPInline = []string{"parent-only:inline"}
	root.cfg.testOnly.minimalSystemPrompt = false
	wantConfig := root.cfg.toSnapshot()
	wantConfig.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"read_file": wantConfig.ToolOutputLimits["read_file"],
	}
	wantConfig.ModelFallbacks = append([]string(nil), wantConfig.ModelFallbacks...)
	wantLoopDetection := *wantConfig.EnableLoopDetection
	wantConfig.EnableLoopDetection = &wantLoopDetection
	root.mu.Unlock()
	rootTaskStore := root.getOrCreateTaskStore()
	rootTasks, err := rootTaskStore.Append([]taskpkg.TaskInput{{
		Type:        taskpkg.TaskTypeVerify,
		Description: "keep the committed root task store",
		Prompt:      "FROZEN TASK PROMPT",
	}})
	if err != nil {
		t.Fatalf("append root task: %v", err)
	}
	if _, err := rootTaskStore.Update([]taskpkg.TaskUpdate{{ID: rootTasks[0].ID, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start root task: %v", err)
	}

	const (
		agentType       = "task6-frozen-reviewer"
		frozenRole      = "FROZEN ROLE PROMPT"
		frozenTask      = "FROZEN TASK PROMPT"
		frozenSkillBody = "FROZEN SKILL BODY"
		frozenUser      = "FROZEN USER INSTRUCTION"
		mutatedTask     = "MUTATED TASK PROMPT"
		mutatedSkill    = "MUTATED SKILL BODY"
		mutatedUser     = "MUTATED USER INSTRUCTION"
	)
	tools := []string{"read_file"}
	skills := []string{"task6-frozen-skill"}
	tasks := []taskpkg.TaskTemplate{{Title: "Frozen workflow", Prompt: frozenTask}}
	root.plugins.agents[agentType] = plugin.Agent{
		Name:         "frozen-reviewer",
		Description:  "Exercises committed delegate descriptors",
		Model:        "inherit",
		Tools:        tools,
		Skills:       skills,
		Tasks:        tasks,
		SystemPrompt: frozenRole,
		PluginName:   "task6-test",
	}
	frozenSkillFile := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(frozenSkillFile, []byte("---\nname: task6-frozen-skill\ndescription: frozen fixture\n---\n"+frozenSkillBody), 0o600); err != nil {
		t.Fatal(err)
	}
	mutatedSkillFile := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(mutatedSkillFile, []byte("---\nname: task6-mutated-skill\ndescription: mutated fixture\n---\n"+mutatedSkill), 0o600); err != nil {
		t.Fatal(err)
	}
	root.skills.Catalog().Entries["task6-frozen-skill"] = skill.Descriptor{CatalogName: "task6-frozen-skill", Meta: skill.SkillMeta{Name: "task6-frozen-skill", SkillFile: frozenSkillFile}}
	root.skills.Catalog().Entries["task6-mutated-skill"] = skill.Descriptor{CatalogName: "task6-mutated-skill", Meta: skill.SkillMeta{Name: "task6-mutated-skill", SkillFile: mutatedSkillFile}}
	wantConfig.MaxTurns = 500
	wantConfig.AgentName = "frozen-reviewer"
	wantConfig.ReasoningEffort = "low"
	wantConfig.MCPConfigFiles = nil
	wantConfig.ProjectMCPConfigFiles = nil
	wantConfig.MCPInline = nil
	wantConfig.Sandbox = "read-only"
	wantConfig.SandboxNet = new(true)

	resultSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"frozen": map[string]any{"type": "string"},
		},
		"required": []string{"frozen"},
	}
	originalWorkDir := root.currentEnv().WorkingDirectory()
	originalProvenance := testProvenance("task6_frozen", "wg_original")
	root.replaceActiveProvenance(originalProvenance)
	mutatedWorkDir := t.TempDir()
	mutatedProvenance := testProvenance("task6_mutated", "wg_mutated")

	var mutateOnce sync.Once
	root.delegateController.mu.Lock()
	root.delegateController.emitUpdate = func(delegateUpdatePlan) {
		mutateOnce.Do(func() {
			mutated := root.plugins.agents[agentType]
			mutated.Tools[0] = "shell"
			mutated.Skills[0] = "task6-mutated-skill"
			mutated.Tasks[0].Prompt = mutatedTask
			root.plugins.agents[agentType] = mutated
			root.skills.Catalog().Entries["task6-frozen-skill"] = skill.Descriptor{CatalogName: "task6-frozen-skill", Meta: skill.SkillMeta{Name: "task6-frozen-skill", SkillFile: mutatedSkillFile}}
			resultSchema["properties"] = map[string]any{"mutated": map[string]any{"type": "boolean"}}
			root.mu.Lock()
			root.cfg.ReasoningEffort = "high"
			root.cfg.UserInstructionOverride = mutatedUser
			root.cfg.ShareTasksWithChildren = false
			root.cfg.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 999, MaxLines: 99, Strategy: schema.TruncTail}
			root.cfg.ModelFallbacks[0] = "openai/mutated-fallback"
			*root.cfg.EnableLoopDetection = true
			root.mu.Unlock()
			root.swapEnvAndRefresh(execenv.NewLocalExecutionEnvironment(mutatedWorkDir), nil)
			root.replaceActiveProvenance(mutatedProvenance)
		})
	}
	root.delegateController.mu.Unlock()

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:         "use the committed descriptor",
		AgentType:    agentType,
		Model:        "gpt-5.2",
		WatchParent:  true,
		ResultSchema: resultSchema,
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}

	var request llm.Request
	select {
	case request = <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("provider did not receive the frozen delegate request")
	}
	adapter.releaseRun()

	aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
	descriptor := aggregate.Descriptor
	childRecord := root.subagents.get(descriptor.ChildSessionID)
	if childRecord == nil || childRecord.sess == nil {
		t.Fatalf("committed child %q is not retained", descriptor.ChildSessionID)
	}
	child := childRecord.sess

	if descriptor.AgentType != agentType || descriptor.Config.AgentName != "frozen-reviewer" || descriptor.RequestedModel != "gpt-5.2" || descriptor.ResolvedProfileID != profile.ID() || descriptor.ResolvedModel != profile.Model() {
		t.Fatalf("committed identity/model descriptor = %#v", descriptor)
	}
	if request.SessionID != descriptor.ChildSessionID || request.Model != descriptor.ResolvedModel || child.currentProfile().ID() != descriptor.ResolvedProfileID || child.currentProfile().Model() != descriptor.ResolvedModel {
		t.Fatalf("provider/child identity = session %q model %q profile %s/%s, want descriptor %#v", request.SessionID, request.Model, child.currentProfile().ID(), child.currentProfile().Model(), descriptor)
	}
	if request.ReasoningEffort == nil || *request.ReasoningEffort != "low" || child.cfg.ReasoningEffort != descriptor.Config.ReasoningEffort {
		t.Fatalf("provider/child reasoning = %#v/%q, want frozen %q", request.ReasoningEffort, child.cfg.ReasoningEffort, descriptor.Config.ReasoningEffort)
	}
	if child.cfg.AgentName != descriptor.Config.AgentName || childRecord.agentType != descriptor.AgentType {
		t.Fatalf("child agent identity = %q/%q, want %q/%q", child.cfg.AgentName, childRecord.agentType, descriptor.Config.AgentName, descriptor.AgentType)
	}

	text := requestText(request)
	for _, want := range []string{frozenRole, frozenTask, frozenSkillBody, frozenUser} {
		if !strings.Contains(text, want) {
			t.Fatalf("provider request omitted frozen prompt %q: %s", want, text)
		}
	}
	for _, forbidden := range []string{mutatedTask, mutatedSkill, mutatedUser} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("provider request used post-commit prompt %q: %s", forbidden, text)
		}
	}
	if got := child.cfg.spawn.activatedSkillBodies; !reflect.DeepEqual(got, descriptor.FrozenSkillBodies) {
		t.Fatalf("child skill bodies = %#v, want descriptor %#v", got, descriptor.FrozenSkillBodies)
	}

	wantTools := append([]string(nil), descriptor.ToolNameCeiling...)
	if child.hasDeferredToolsLocked() {
		wantTools = append(wantTools, "tool_search")
	}
	gotTools := make([]string, 0, len(request.Tools))
	for _, definition := range request.Tools {
		gotTools = append(gotTools, definition.Name)
	}
	slices.Sort(wantTools)
	slices.Sort(gotTools)
	if !reflect.DeepEqual(gotTools, wantTools) {
		t.Fatalf("provider tools = %v, want exact frozen tools %v", gotTools, wantTools)
	}
	if !child.reg.RegisteredNames()["read_file"] || child.reg.RegisteredNames()["shell"] || !child.reg.RegisteredNames()["job_watch"] {
		t.Fatalf("child registry = %v, want frozen read_file + watch_parent grant without mutated shell", child.reg.Names())
	}

	var frozenResultSchema map[string]any
	if err := json.Unmarshal(descriptor.ResultSchema, &frozenResultSchema); err != nil {
		t.Fatalf("decode committed result schema: %v", err)
	}
	if got := task6CommunicateOutputSchema(t, request); !reflect.DeepEqual(got, frozenResultSchema) {
		t.Fatalf("provider result schema = %#v, want frozen %#v", got, frozenResultSchema)
	}
	if !reflect.DeepEqual(child.cfg.spawn.communicateOutputSchema, frozenResultSchema) || child.delegationAllowance != descriptor.DelegationAllowance {
		t.Fatalf("child result/allowance = %#v/%d, want %#v/%d", child.cfg.spawn.communicateOutputSchema, child.delegationAllowance, frozenResultSchema, descriptor.DelegationAllowance)
	}
	childSandbox := delegatebox.SnapshotFromEnv(child.currentEnv())
	if child.currentEnv().WorkingDirectory() != descriptor.WorkingDir || descriptor.WorkingDir != originalWorkDir || localEnvPolicyName(child.currentEnv()) != descriptor.LocalEnvPolicy || child.cfg.spawn.isolation != descriptor.Isolation || childSandbox == nil || childSandbox.Mode != "read-only" || descriptor.Sandbox == nil || descriptor.Sandbox.Mode != "read-only" {
		t.Fatalf("child environment diverged from descriptor: cwd=%q policy=%q isolation=%q sandbox=%#v descriptor=%#v", child.currentEnv().WorkingDirectory(), localEnvPolicyName(child.currentEnv()), child.cfg.spawn.isolation, delegatebox.SnapshotFromEnv(child.currentEnv()), descriptor)
	}
	if !reflect.DeepEqual(descriptor.Provenance, originalProvenance) || !reflect.DeepEqual(child.activeCausalProvenance(), originalProvenance) {
		t.Fatalf("child provenance = %#v descriptor=%#v, want frozen %#v", child.activeCausalProvenance(), descriptor.Provenance, originalProvenance)
	}
	if !child.cfg.spawn.parentWatchGranted {
		t.Fatal("watch_parent was not passed through to the committed child")
	}
	if got := child.getOrCreateTaskStore(); got != rootTaskStore {
		t.Errorf("child task store = %p, want exact committed root store %p", got, rootTaskStore)
	}
	if got := child.Meta().Config; !reflect.DeepEqual(got, descriptor.Config) {
		t.Errorf("child meta config = %#v, want committed descriptor config %#v", got, descriptor.Config)
	}
	if !reflect.DeepEqual(descriptor.Config, wantConfig) {
		t.Errorf("committed descriptor config = %#v, want effective child config %#v", descriptor.Config, wantConfig)
	}
	if got := descriptor.SharedTaskStoreOwnerSessionID; got != root.ID() {
		t.Errorf("shared task store owner = %q, want root session %q", got, root.ID())
	}
}

func TestDelegateResourceCreate_PreservesCompleteNamedAgentWorkflowAfterCommit(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	adapter := newTask6FrozenDescriptorAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)

	const agentType = "task6-complete-workflow"
	templates := []taskpkg.TaskTemplate{
		{
			Title:           "Investigate the failure",
			Prompt:          "Trace the failing behavior to its source.",
			ReasoningEffort: "high",
			Type:            string(taskpkg.TaskTypeResearch),
		},
		{
			Title:  "Preserve the insertion step",
			Prompt: "Keep this literal step when no parent task templates are supplied.",
			Type:   string(taskpkg.TaskTypeVerify),
			Insert: "parent_tasks",
		},
		{
			Title:           "Implement the correction",
			Prompt:          "Make the smallest source-level correction.",
			ReasoningEffort: "low",
			Type:            string(taskpkg.TaskTypeFix),
		},
	}
	wantTemplates := append([]taskpkg.TaskTemplate(nil), templates...)
	root.plugins.agents[agentType] = plugin.Agent{
		Name:         "complete-workflow",
		Description:  "Exercises durable named-agent workflows",
		Model:        "inherit",
		Tools:        []string{"read_file"},
		Tasks:        templates,
		SystemPrompt: "Follow the complete workflow.",
		PluginName:   "task6-test",
	}

	var mutateOnce sync.Once
	root.delegateController.mu.Lock()
	root.delegateController.emitUpdate = func(delegateUpdatePlan) {
		mutateOnce.Do(func() {
			mutated := root.plugins.agents[agentType]
			for i := range mutated.Tasks {
				mutated.Tasks[i] = taskpkg.TaskTemplate{
					Title:           "MUTATED TITLE",
					Prompt:          "MUTATED PROMPT",
					ReasoningEffort: "medium",
					Type:            string(taskpkg.TaskTypeImplement),
					Insert:          "mutated_insert",
				}
			}
			root.plugins.agents[agentType] = mutated
		})
	}
	root.delegateController.mu.Unlock()

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:      "run the complete committed workflow",
		AgentType: agentType,
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	select {
	case <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("provider did not receive the named-agent workflow request")
	}
	adapter.releaseRun()

	descriptor := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID).Descriptor
	if !reflect.DeepEqual(descriptor.TaskTemplates, wantTemplates) {
		t.Fatalf("committed task templates = %#v, want %#v", descriptor.TaskTemplates, wantTemplates)
	}
	childRecord := root.subagents.get(descriptor.ChildSessionID)
	if childRecord == nil || childRecord.sess == nil {
		t.Fatalf("committed child %q is not retained", descriptor.ChildSessionID)
	}
	got := childRecord.sess.getOrCreateTaskStore().View()
	if len(got) != len(wantTemplates) {
		t.Fatalf("child workflow task count = %d, want %d: %#v", len(got), len(wantTemplates), got)
	}
	for i, want := range wantTemplates {
		wantStatus := taskpkg.TaskOpen
		if i == 0 {
			wantStatus = taskpkg.TaskInProgress
		}
		if got[i].ID != i+1 || got[i].Description != want.Title || got[i].Prompt != want.Prompt || got[i].ReasoningEffort != want.ReasoningEffort || got[i].Type != taskpkg.TaskType(want.Type) || got[i].Insert != want.Insert || got[i].Status != wantStatus {
			t.Errorf("child workflow task %d = %#v, want id=%d title=%q prompt=%q reasoning=%q type=%q insert=%q status=%q", i, got[i], i+1, want.Title, want.Prompt, want.ReasoningEffort, want.Type, want.Insert, wantStatus)
		}
	}
}

func TestDelegateResourceCreate_ToolCapabilityCeiling(t *testing.T) {
	t.Parallel()
	requestToolNames := func(request llm.Request) map[string]bool {
		names := make(map[string]bool, len(request.Tools))
		for _, definition := range request.Tools {
			names[definition.Name] = true
		}
		return names
	}

	t.Run("parent runtime-only tool is not required from child", func(t *testing.T) {
		root, client, _ := newDelegateResourceBootstrapSession(t)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		const runtimeOnlyTool = "mcp__task6__runtime_only"
		root.registerTool(runtimeOnlyTool, "exists only on the live parent", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
			return nil, nil
		})

		result := root.createDelegate(context.Background(), delegateArgs{
			Task: "construct below the committed capability ceiling",
		})
		if result.Err != nil {
			t.Fatalf("createDelegate with parent runtime-only tool: %v", result.Err)
		}
		var request llm.Request
		select {
		case request = <-adapter.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("provider did not receive the capability-ceiling request")
		}
		adapter.releaseRun()

		descriptor := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID).Descriptor
		if !hasString(descriptor.ToolNameCeiling, runtimeOnlyTool) {
			t.Fatalf("committed ceiling = %v, want parent-authorized runtime-only tool", descriptor.ToolNameCeiling)
		}
		child := root.subagents.get(descriptor.ChildSessionID)
		if child == nil || child.sess == nil {
			t.Fatalf("committed child %q is not retained", descriptor.ChildSessionID)
		}
		if child.sess.reg.RegisteredNames()[runtimeOnlyTool] || requestToolNames(request)[runtimeOnlyTool] {
			t.Fatalf("parent runtime-only tool reached child/provider: child=%v provider=%v", child.sess.reg.Names(), requestToolNames(request))
		}
	})

	t.Run("named policy survives post-commit parent registry mutation", func(t *testing.T) {
		root, client, _ := newDelegateResourceBootstrapSession(t)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		const agentType = "task6-tool-ceiling-agent"
		root.plugins.agents[agentType] = plugin.Agent{
			Name:         "tool-ceiling-agent",
			Description:  "Freezes an explicit named-agent policy",
			Model:        "inherit",
			Tools:        []string{"read_file"},
			SystemPrompt: "Use only the committed tools.",
			PluginName:   "task6-test",
		}
		var mutateOnce sync.Once
		root.delegateController.mu.Lock()
		root.delegateController.emitUpdate = func(delegateUpdatePlan) {
			mutateOnce.Do(func() {
				mutated := root.plugins.agents[agentType]
				mutated.Tools[0] = "shell"
				root.plugins.agents[agentType] = mutated
				root.reg.Remove("read_file")
			})
		}
		root.delegateController.mu.Unlock()

		result := root.createDelegate(context.Background(), delegateArgs{
			Task:      "retain the committed named-agent policy",
			AgentType: agentType,
		})
		if result.Err != nil {
			t.Fatalf("createDelegate after parent registry mutation: %v", result.Err)
		}
		var request llm.Request
		select {
		case request = <-adapter.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("provider did not receive the frozen named-policy request")
		}
		adapter.releaseRun()

		descriptor := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID).Descriptor
		if !hasString(descriptor.ToolNameCeiling, "read_file") || hasString(descriptor.ToolNameCeiling, "shell") {
			t.Fatalf("committed named-agent ceiling = %v, want read_file without shell", descriptor.ToolNameCeiling)
		}
		child := root.subagents.get(descriptor.ChildSessionID)
		if child == nil || child.sess == nil {
			t.Fatalf("committed child %q is not retained", descriptor.ChildSessionID)
		}
		childTools := child.sess.reg.RegisteredNames()
		providerTools := requestToolNames(request)
		if !childTools["read_file"] || !providerTools["read_file"] || childTools["shell"] || providerTools["shell"] {
			t.Fatalf("post-commit mutation changed named policy: child=%v provider=%v", child.sess.reg.Names(), providerTools)
		}
	})

	t.Run("recovery core tool absent from parent cannot reappear", func(t *testing.T) {
		root, client, _ := newDelegateResourceBootstrapSession(t)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)
		root.reg.Remove("read_transcript")

		result := root.createDelegate(context.Background(), delegateArgs{
			Task: "do not regain the parent-removed recovery reader",
		})
		if result.Err != nil {
			t.Fatalf("createDelegate without parent recovery reader: %v", result.Err)
		}
		var request llm.Request
		select {
		case request = <-adapter.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("provider did not receive the parent-restricted request")
		}
		adapter.releaseRun()

		descriptor := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID).Descriptor
		if hasString(descriptor.ToolNameCeiling, "read_transcript") {
			t.Fatalf("committed ceiling regained parent-removed recovery reader: %v", descriptor.ToolNameCeiling)
		}
		child := root.subagents.get(descriptor.ChildSessionID)
		if child == nil || child.sess == nil {
			t.Fatalf("committed child %q is not retained", descriptor.ChildSessionID)
		}
		if child.sess.reg.RegisteredNames()["read_transcript"] || requestToolNames(request)["read_transcript"] {
			t.Fatalf("parent-removed recovery reader reappeared: child=%v provider=%v", child.sess.reg.Names(), requestToolNames(request))
		}
	})
}

func TestDelegateResourceCreate_RestoredRootStartsNewChildWithStartupHooks(t *testing.T) {
	t.Parallel()
	const (
		startupMarker = "TASK6 STARTUP CHILD HOOK"
		resumeMarker  = "TASK6 RESUME CHILD HOOK"
	)
	pluginDir := makePluginDir(t, "task6-child-start-kind")
	hooksDir := filepath.Join(pluginDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"hooks": {
			"SessionStart": [
				{"matcher": "startup", "hooks": [{"type": "command", "command": "echo TASK6 STARTUP CHILD HOOK"}]},
				{"matcher": "resume", "hooks": [{"type": "command", "command": "echo TASK6 RESUME CHILD HOOK"}]}
			]
		}
	}`
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	workspace := t.TempDir()
	client := llm.NewClient()
	adapter := newTask6FrozenDescriptorAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	seed, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		PluginDirs:       []string{pluginDir},
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := seed.Meta()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	seed.Close()

	root := restoreSession(
		t,
		stateDir,
		meta,
		withRestoreClient(client),
		withRestoreProfile(profile),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(workspace)),
		withRestoreConfig(RestoreSessionConfig{
			ForceRealIO: true,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
			},
		}),
	)
	if got := root.cfg.SessionStartKind; got != plugin.SessionStartKindResume {
		t.Fatalf("restored root SessionStartKind = %q, want resume", got)
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "start a new child from the restored root",
		DelegationAllowance: new(0),
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}

	var request llm.Request
	select {
	case request = <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("provider did not receive the new child's request")
	}
	adapter.releaseRun()

	text := requestText(request)
	if !strings.Contains(text, startupMarker) {
		t.Fatalf("new child provider request omitted startup hook marker: %s", text)
	}
	if strings.Contains(text, resumeMarker) {
		t.Fatalf("new child provider request included restored-root resume hook marker: %s", text)
	}
}

func TestDelegateResourceCreate_PostCommitFailureRemainsInspectableAfterRestart(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	wantErr := errors.New("injected permanent child construction failure")
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return wantErr
		}
		return nil
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "remain inspectable",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want construction failure", result.Err)
	}
	meta := root.Meta()
	if err := schema.SaveSessionMeta(root.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	stateDir := root.stateDir
	workspace := root.currentEnv().WorkingDirectory()
	root.Close()

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer restored.Close()
	aggregate := delegateAggregateSnapshot(t, restored.delegateController, result.DelegateID)
	if aggregate.Phase != delegatestore.PhaseClosed || aggregate.Resumable || aggregate.NotResumableReason != "construction_failed" {
		t.Fatalf("restored failed delegate = %#v, want inspectable closed aggregate", aggregate)
	}
}

func TestDelegateResourceCreate_MissingRestoreInputsCloseResumabilityBeforeCleanup(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	descriptor := task6DelegateDescriptor("missing restore transcript")
	descriptor.Isolation = "worktree"
	reservation, err := root.delegateController.ReserveCreate(rootDelegateActor(root.ID()), descriptor)
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	if err := os.MkdirAll(reservation.worktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinelPath := filepath.Join(reservation.worktreePath, "retained-artifact")
	if err := os.WriteFile(sentinelPath, []byte("retain"), 0o600); err != nil {
		t.Fatal(err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	meta := root.Meta()
	if err := schema.SaveSessionMeta(root.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	stateDir := root.stateDir
	workspace := root.currentEnv().WorkingDirectory()
	// This boundary models process loss, not a graceful shutdown. A graceful
	// Close now durably stops committed generations and therefore waits for the
	// construction owner that a crash fixture intentionally does not retain.
	root.discardRestoredCandidate()

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer restored.Close()
	aggregate := delegateAggregateSnapshot(t, restored.delegateController, started.lease.delegateID)
	if aggregate.Phase != delegatestore.PhaseClosed || aggregate.Resumable || aggregate.NotResumableReason != notResumableMissingChildSessionMeta {
		t.Fatalf("missing-input aggregate = %#v, want closed/%s", aggregate, notResumableMissingChildSessionMeta)
	}
	if got, err := os.ReadFile(sentinelPath); err != nil || string(got) != "retain" {
		t.Fatalf("artifact was cleaned before durable resumability closure: bytes=%q err=%v", got, err)
	}
}

func TestDelegateResourceCreate_ResumabilityAppendFailureDestroysNothing(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantErr := errors.New("injected permanent child construction failure")
	var artifactPath string
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point != "new_session" {
			return nil
		}
		root.delegateController.mu.Lock()
		for _, aggregate := range root.delegateController.durable {
			if aggregate != nil && aggregate.CurrentRunOpen {
				artifactPath = schema.SessionTranscriptPath(root.stateDir, aggregate.Descriptor.ChildSessionID)
				break
			}
		}
		root.delegateController.mu.Unlock()
		if artifactPath != "" {
			if err := os.MkdirAll(filepath.Dir(artifactPath), 0o700); err != nil {
				t.Fatalf("create artifact parent: %v", err)
			}
			if err := os.WriteFile(artifactPath, []byte("retained exact artifact"), 0o600); err != nil {
				t.Fatalf("create artifact: %v", err)
			}
		}
		if err := root.delegateController.store.Close(); err != nil {
			t.Fatalf("close delegate store: %v", err)
		}
		return wantErr
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "retain after append failure",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) || !errors.Is(result.Err, delegatestore.ErrStoreClosed) {
		t.Fatalf("createDelegate error = %v, want construction and closure-append failures", result.Err)
	}
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[result.DelegateID]
	live := root.delegateController.live[result.DelegateID]
	turnsInUse := root.delegateController.turnsInUse
	root.delegateController.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen {
		t.Fatalf("append-failed aggregate = %#v, want exact running generation retained", aggregate)
	}
	if live == nil || live.binding == nil || !live.recoveryRequired || turnsInUse != 1 {
		t.Fatalf("append-failed live state = %#v capacity=%d, want fenced binding and retained capacity", live, turnsInUse)
	}
	if got, err := os.ReadFile(artifactPath); err != nil || string(got) != "retained exact artifact" {
		t.Fatalf("append failure destroyed exact artifact: bytes=%q err=%v", got, err)
	}
}

func TestDelegateResourceCreate_StopBeforeAttachDisposesUnadoptedSession(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "stop before parent attach")
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	result := runtime.failCommittedStart(started, isolation, prepared, true, context.Canceled, "construction_failed")
	if result.DelegateID != started.lease.delegateID {
		t.Fatalf("failed create delegate ID = %q, want %q", result.DelegateID, started.lease.delegateID)
	}
	if got := root.subagents.get(prepared.sub.id); got != nil {
		t.Fatalf("stop-winning unadopted child was inserted into parent manager: result_err=%v disposition=%d child=%#v", result.Err, committedStartFailureDisposition(result.Err), got)
	}
	if got := prepared.sub.sess.State(); got != SessionClosed {
		t.Fatalf("stop-winning unadopted child state = %q, want %q", got, SessionClosed)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID)
	if !aggregate.Resumable || aggregate.CurrentRunOpen {
		t.Fatalf("stop-winning delegate = %#v, want settled with durable resumability retained", aggregate)
	}
	root.delegateController.mu.Lock()
	live := root.delegateController.live[started.lease.delegateID]
	var resident *Session
	if live != nil {
		resident = live.runtime
	}
	root.delegateController.mu.Unlock()
	if resident != nil {
		t.Errorf("stop-winning delegate retained runtime %p in state %q, want no closed controller runtime", resident, resident.State())
	}

	if _, err := root.delegateController.Reconcile(emptyDelegateReconcileEvidence(root.delegateController)); err != nil {
		t.Fatalf("complete stop: %v", err)
	}
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart replacement: %v", err)
	}
	replacementStart, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart replacement: %v", err)
	}
	replacement := newTestSession(t)
	if err := root.delegateController.AttachRuntime(replacementStart.lease, replacement); err != nil {
		t.Fatalf("AttachRuntime replacement after stopped-start cleanup: %v", err)
	}
	t.Cleanup(func() {
		if _, err := root.delegateController.FailCommittedRestart(replacementStart.lease, delegatePermanentStartFailure(errors.New("test complete"), "test_cleanup")); err != nil {
			t.Errorf("settle replacement start: %v", err)
		}
	})
}

func TestDelegateResourceCreate_StopSettlementTransfersRuntimeBeforeUpdateEmission(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "stop settlement runtime transfer")
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	updateEntered := make(chan struct{})
	releaseUpdate := make(chan struct{})
	var updateOnce sync.Once
	root.delegateController.mu.Lock()
	root.delegateController.emitUpdate = func(delegateUpdatePlan) {
		updateOnce.Do(func() { close(updateEntered) })
		<-releaseUpdate
	}
	root.delegateController.mu.Unlock()

	constructionErr := errors.New("construction failed after controller attachment")
	resultCh := make(chan delegateResult, 1)
	go func() {
		resultCh <- runtime.failCommittedStart(started, isolation, prepared, true, constructionErr, "construction_failed")
	}()
	<-updateEntered

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseUpdate) })
	}
	t.Cleanup(release)

	root.delegateController.mu.Lock()
	live := root.delegateController.live[started.lease.delegateID]
	var resident *Session
	if live != nil {
		resident = live.runtime
	}
	root.delegateController.mu.Unlock()
	if resident != nil {
		t.Errorf("controller retained stopped unadopted runtime %p before update emission, want close ownership already transferred", resident)
	}

	_, reconcileErr := root.delegateController.Reconcile(emptyDelegateReconcileEvidence(root.delegateController))
	var reserveErr, commitErr, attachErr error
	var replacement *Session
	if reconcileErr == nil {
		var reservation *delegateStartReservation
		reservation, reserveErr = root.delegateController.ReserveStart(rootDelegateActor(root.ID()), started.lease.delegateID)
		if reserveErr == nil {
			var replacementStart delegateStartCommit
			replacementStart, commitErr = root.delegateController.CommitStart(reservation)
			if commitErr == nil {
				replacement = newTestSession(t)
				attachErr = root.delegateController.AttachRuntime(replacementStart.lease, replacement)
				if attachErr == nil {
					t.Cleanup(func() {
						if _, err := root.delegateController.FailCommittedRestart(replacementStart.lease, delegatePermanentStartFailure(errors.New("test complete"), "test_cleanup")); err != nil {
							t.Errorf("settle replacement start: %v", err)
						}
					})
				}
			}
		}
	}
	release()
	result := <-resultCh

	if reconcileErr != nil {
		t.Errorf("complete stop while cleanup blocked: %v", reconcileErr)
	}
	if reserveErr != nil {
		t.Errorf("ReserveStart replacement while cleanup blocked: %v", reserveErr)
	}
	if commitErr != nil {
		t.Errorf("CommitStart replacement while cleanup blocked: %v", commitErr)
	}
	if attachErr != nil {
		t.Errorf("AttachRuntime replacement while cleanup blocked: %v", attachErr)
	}
	if replacement == nil && reconcileErr == nil && reserveErr == nil && commitErr == nil {
		t.Error("replacement runtime was not constructed")
	}
	if !errors.Is(result.Err, constructionErr) {
		t.Errorf("failed create error = %v, want %v", result.Err, constructionErr)
	}
	if got := prepared.sub.sess.State(); got != SessionClosed {
		t.Errorf("stop-winning unadopted child state = %q after cleanup, want %q", got, SessionClosed)
	}
}

func TestDelegateResourceCreate_CloseAfterDrainRefusesFailedStartRetention(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "close after manager drain")
	root.subagents.drainForClose()
	if err := root.delegateController.store.Close(); err != nil {
		t.Fatalf("close delegate store: %v", err)
	}

	constructionErr := errors.New("construction failed after controller attachment")
	result := runtime.failCommittedStart(started, isolation, prepared, true, constructionErr, "construction_failed")
	if !errors.Is(result.Err, constructionErr) || !errors.Is(result.Err, delegatestore.ErrStoreClosed) {
		t.Fatalf("failed create error = %v, want construction and append failures", result.Err)
	}
	if got := root.subagents.get(prepared.sub.id); got != nil {
		t.Fatalf("late failed-start retention escaped the close drain: %#v", got)
	}
	if got := prepared.sub.sess.State(); got != SessionClosed {
		t.Fatalf("late failed-start candidate state = %q, want %q", got, SessionClosed)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID)
	root.delegateController.mu.Lock()
	live := root.delegateController.live[started.lease.delegateID]
	root.delegateController.mu.Unlock()
	if aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen || !aggregate.Resumable || live == nil || !live.recoveryRequired {
		t.Fatalf("append-failed delegate = aggregate %#v live %#v, want fenced exact generation", aggregate, live)
	}
	for _, path := range []string{
		started.transcriptPath,
		schema.SessionMetaPath(root.stateDir, prepared.sub.id),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("durable isolation artifact %s was not retained: %v", path, err)
		}
	}
}

func prepareCommittedUnadoptedDelegate(t *testing.T, root *Session, task string) (delegateRuntime, delegateStartCommit, delegateIsolation, *preparedSubagentRun) {
	t.Helper()
	return prepareCommittedDelegate(t, root, delegateArgs{Task: task, DelegationAllowance: new(0)})
}

// prepareStableChild builds a delegate child the way create does (describe,
// reserve, commit, construct, attach, admit the start input) and stops before
// launch, so a test can inspect the child session a real delegate would run,
// and that child can delegate in turn. Disposal is registered with t.Cleanup.
func prepareStableChild(t *testing.T, root *Session, args delegateArgs) *preparedSubagentRun {
	t.Helper()
	return prepareStableChildOnLane(t, root, args, committedDelegateLane{})
}

// prepareStableChildOnLane is prepareStableChild with the child's environment
// placed by lane.
func prepareStableChildOnLane(t *testing.T, root *Session, args delegateArgs, lane committedDelegateLane) *preparedSubagentRun {
	t.Helper()
	_, started, _, prepared, err := buildCommittedDelegate(root, args, lane)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.disposeUnadopted)
	t.Cleanup(func() { endUnlaunchedDelegate(root, started) })
	claim, err := root.delegateController.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput: %v", err)
	}
	if _, err := root.delegateController.CompleteStartInput(claim, true, delegateFinish{}); err != nil {
		t.Fatalf("CompleteStartInput: %v", err)
	}
	return prepared
}

// endUnlaunchedDelegate ends the open generation of a delegate that was built
// but never launched. A root that closes with a generation still open waits out
// its stop drain.
func endUnlaunchedDelegate(root *Session, started delegateStartCommit) {
	_, _ = root.delegateController.FinishGeneration(started.lease, delegatePermanentStartFailure(errors.New("test teardown"), "test_teardown"))
}

// delegateActorForTest is the actor a create from owner would act as: the
// root for a root session, the owning delegate's live lease for a delegate
// that delegates in turn.
func delegateActorForTest(owner *Session) (delegateActor, error) {
	if owner.owningDelegateID == "" {
		return rootDelegateActor(owner.delegateRootSessionID), nil
	}
	controller := owner.delegateController
	controller.mu.Lock()
	defer controller.mu.Unlock()
	live := controller.live[owner.owningDelegateID]
	if live == nil || live.binding == nil {
		return delegateActor{}, fmt.Errorf("delegate %q has no live generation binding to act as", owner.owningDelegateID)
	}
	lease := live.binding.Lease()
	return delegateActor{lease: &lease}, nil
}

func prepareCommittedDelegate(t *testing.T, root *Session, args delegateArgs) (delegateRuntime, delegateStartCommit, delegateIsolation, *preparedSubagentRun) {
	t.Helper()
	runtime, started, isolation, prepared, err := buildCommittedDelegate(root, args, committedDelegateLane{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.disposeUnadopted)
	t.Cleanup(func() { endUnlaunchedDelegate(root, started) })
	return runtime, started, isolation, prepared
}

// committedDelegateLane puts a test delegate's environment on a plain
// directory under a chosen sandbox policy, standing in for the isolation
// step's worktree so the environment preparation runs without cutting a git
// lane. The zero value takes the real isolation step.
type committedDelegateLane struct {
	dir     string
	sandbox *sandbox.SandboxPolicy
}

// buildCommittedDelegate is prepareCommittedDelegate without the testing.T
// calls that need the test goroutine: it returns the first stage's error, and
// leaves disposing the prepared run to the caller.
func buildCommittedDelegate(root *Session, args delegateArgs, lane committedDelegateLane) (delegateRuntime, delegateStartCommit, delegateIsolation, *preparedSubagentRun, error) {
	runtime := delegateRuntime{owner: root}
	ctx := context.Background()
	if args.DelegationAllowance == nil {
		root.mu.Lock()
		args.DelegationAllowance = new(defaultDelegateGrant(root.delegationAllowance))
		root.mu.Unlock()
	}
	selection, err := root.selectSubagentModel(ctx, args.Model, args.AgentType)
	if err != nil {
		return runtime, delegateStartCommit{}, delegateIsolation{}, nil, fmt.Errorf("selectSubagentModel: %w", err)
	}
	toolNameCeiling, _ := root.delegateEffectiveToolNameCeiling(context.Background(), selection, args, "")
	requestedSandbox := lane.sandbox
	if requestedSandbox == nil {
		requestedSandbox, err = root.requestedDelegateSandbox(args, toolNameCeiling)
		if err != nil {
			return runtime, delegateStartCommit{}, delegateIsolation{}, nil, fmt.Errorf("requestedDelegateSandbox: %w", err)
		}
	}
	descriptor, project, err := runtime.describe(ctx, args, args.Task, "", requestedSandbox, selection, toolNameCeiling)
	if err != nil {
		return runtime, delegateStartCommit{}, delegateIsolation{}, nil, fmt.Errorf("describe delegate: %w", err)
	}
	if lane.dir != "" {
		descriptor.WorkingDir = lane.dir
	}
	actor, err := delegateActorForTest(root)
	if err != nil {
		return runtime, delegateStartCommit{}, delegateIsolation{}, nil, err
	}
	reservation, err := root.delegateController.ReserveCreate(actor, descriptor)
	if err != nil {
		return runtime, delegateStartCommit{}, delegateIsolation{}, nil, fmt.Errorf("ReserveCreate: %w", err)
	}
	var isolation delegateIsolation
	if lane.dir != "" {
		env, ownsFresh, envErr := root.prepareSubagentEnvironmentFor(lane.dir, requestedSandbox, reservation.descriptor.ChildSessionID, "")
		isolation, err = delegateIsolation{env: env, ownsFreshEnv: ownsFresh}, envErr
	} else {
		isolation, err = runtime.prepareIsolation(ctx, reservation, project, requestedSandbox)
	}
	if err != nil {
		return runtime, delegateStartCommit{}, delegateIsolation{}, nil, fmt.Errorf("prepareIsolation: %w", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		return runtime, delegateStartCommit{}, isolation, nil, fmt.Errorf("CommitStart: %w", err)
	}
	prepared, err := runtime.construct(ctx, args, selection, started, isolation)
	if err != nil {
		return runtime, started, isolation, nil, fmt.Errorf("construct: %w", err)
	}
	if err := root.delegateController.AttachRuntime(started.lease, prepared.sub.sess); err != nil {
		prepared.disposeUnadopted()
		return runtime, started, isolation, nil, fmt.Errorf("AttachRuntime: %w", err)
	}
	return runtime, started, isolation, prepared, nil
}

func TestDelegateResourceCreate_DescendantEventCallbackSurvivesSpawnConfig(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	observed := make(chan events.SessionEvent, 1)
	var callbackMu sync.Mutex
	targetSessionID := ""
	root.SetDescendantEventFunc(func(event events.SessionEvent) {
		callbackMu.Lock()
		target := targetSessionID
		callbackMu.Unlock()
		warning, ok := event.Data.(events.WarningData)
		if event.Kind == events.EventWarning && event.SessionID == target && ok && warning.Message == "task6 descendant sentinel" {
			observed <- event
		}
	})
	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "preserve descendant callback",
		DelegationAllowance: new(0),
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("tracked child count = %d, want 1", len(children))
	}
	child := children[0]
	if child.descendantEvent == nil {
		t.Fatal("child lost root descendant-event callback")
	}
	callbackMu.Lock()
	targetSessionID = child.ID()
	callbackMu.Unlock()
	want := events.SessionEvent{Kind: events.EventWarning, SessionID: child.ID(), Data: events.WarningData{Message: "task6 descendant sentinel"}}
	child.descendantEvent(want)
	select {
	case got := <-observed:
		if got.Kind != want.Kind || got.SessionID != want.SessionID {
			t.Fatalf("descendant callback event = %#v, want %#v", got, want)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("descendant callback did not receive child event")
	}
}

func TestDelegateResourceCreate_ChildTranscriptIsPreseededBeforeRun(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workspace := t.TempDir()
	adapter := newTask6TranscriptBarrierAdapter()
	t.Cleanup(adapter.releaseRun)
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)

	const task = "preseed this exact task"
	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                task,
		DelegationAllowance: new(0),
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	var childID string
	select {
	case childID = <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("provider was not reached")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), filepath.Join(stateDir, "", schema.SessionsSubdir, childID+".transcript.jsonl"), "")
	if err != nil {
		t.Fatalf("read child transcript at provider boundary: %v", err)
	}
	matches := 0
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == task {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("child transcript at provider boundary has %d exact user inputs, want 1: %#v", matches, entries)
	}
	adapter.releaseRun()
}

func TestDelegateResourceCreate_InputTranscriptAppendRunsAfterControllerUnlock(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	adapter := newTask6TranscriptBarrierAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)

	observerCalls := 0
	controllerUnlocked := false
	root.cfg.testOnly.delegateInitialInputAppend = func(*Session) {
		observerCalls++
		controllerUnlocked = root.delegateController.mu.TryLock()
		if controllerUnlocked {
			root.delegateController.mu.Unlock()
		}
	}

	const task = "registered input persists outside controller lock"
	result := executeTask6RegisteredDelegate(context.Background(), t, root, task, 0)
	var providerChildID string
	select {
	case providerChildID = <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("provider was not reached after registered stable create")
	}
	if observerCalls != 1 {
		t.Fatalf("initial input append observer calls = %d, want 1 real boundary", observerCalls)
	}
	if !controllerUnlocked {
		t.Fatal("real initial transcript append boundary ran while the delegate controller mutex was held")
	}
	childID, _ := result["child_session_id"].(string)
	if providerChildID != childID {
		t.Fatalf("provider child = %q, want registered child %q", providerChildID, childID)
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), filepath.Join(root.stateDir, "", schema.SessionsSubdir, childID+".transcript.jsonl"), "")
	if err != nil {
		t.Fatalf("read real child transcript at provider boundary: %v", err)
	}
	matches := 0
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == task {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("real child transcript at provider boundary has %d exact user inputs, want 1: %#v", matches, entries)
	}
	adapter.releaseRun()
}

func TestDelegateResourceCreate_RegisteredToolReturnsOnlyDelegateIdentity(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	result := executeTask6RegisteredDelegate(context.Background(), t, root, "registered stable identity", 0)

	delegateID, _ := result["delegate_id"].(string)
	if err := identifier.ValidateDelegateID(delegateID); err != nil {
		t.Fatalf("registered delegate_id = %q: %v", delegateID, err)
	}
	childSessionID, _ := result["child_session_id"].(string)
	if err := identifier.ValidateSessionID(childSessionID); err != nil {
		t.Fatalf("registered child_session_id = %q: %v", childSessionID, err)
	}
	if transcriptRef, _ := result["transcript_ref"].(string); transcriptRef != bucketref.RefFor("", childSessionID) {
		t.Fatalf("registered transcript_ref = %q, want child transcript reference", transcriptRef)
	}
	if got := result["type"]; got != "delegate" {
		t.Fatalf("registered type = %#v, want delegate", got)
	}
	for _, forbidden := range []string{
		"job_id", "started_job_id", "latest_job_id", "current_job_id", "activation_job_id",
		"output", "truncated", "structured_result", "running_in_background", "timed_out",
	} {
		if value, exists := result[forbidden]; exists {
			t.Fatalf("registered create returned activation field %q=%#v", forbidden, value)
		}
	}
}

func TestDelegateResourceCreate_RegisteredSchemaOmitsCreationMaxWait(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	for _, tc := range []struct {
		name        string
		wantMaxWait bool
	}{
		{name: "delegate", wantMaxWait: false},
		{name: "delegate_send", wantMaxWait: true},
		{name: "job_stop", wantMaxWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registered := root.reg.Get(tc.name)
			if registered == nil {
				t.Fatalf("registered %s tool is absent", tc.name)
			}
			properties, ok := registered.Definition.Parameters["properties"].(map[string]any)
			if !ok {
				t.Fatalf("registered %s properties = %T, want map[string]any", tc.name, registered.Definition.Parameters["properties"])
			}
			_, gotMaxWait := properties["max_wait_ms"]
			if gotMaxWait != tc.wantMaxWait {
				t.Fatalf("registered %s max_wait_ms presence = %t, want %t", tc.name, gotMaxWait, tc.wantMaxWait)
			}
		})
	}
}

func TestDelegateResourceCreate_RegisteredRejectsCreationMaxWait(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	provider := newTask6TranscriptBarrierAdapter()
	client.Register(provider)
	t.Cleanup(provider.releaseRun)

	constructionReached := ""
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			constructionReached = point
		}
		return nil
	}
	storePath := delegateResourceStorePath(root.stateDir, root.ID())
	storeBefore, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"prompt":      "reject creation wait",
		"max_wait_ms": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := root.reg.ExecuteCall(context.Background(), root.currentEnv(), llm.ToolCallData{
		ID:        "task6-reject-creation-wait",
		Name:      "delegate",
		Arguments: raw,
	})
	if !call.IsError {
		t.Errorf("registered delegate accepted creation max_wait_ms: %#v", call)
	}
	const registryRejectionPrefix = "tool args schema validation failed:"
	if !strings.HasPrefix(call.Output, registryRejectionPrefix) {
		t.Errorf("registered delegate rejection = %q, want prefix %q", call.Output, registryRejectionPrefix)
	}
	for _, evidence := range []string{"additionalProperties", "max_wait_ms"} {
		if !strings.Contains(call.Output, evidence) {
			t.Errorf("registered delegate rejection = %q, want schema evidence %q", call.Output, evidence)
		}
	}
	if !call.IsError {
		select {
		case childID := <-provider.entered:
			t.Errorf("registered delegate reached provider for child %q", childID)
		case <-time.After(5 * time.Second):
			t.Error("registered delegate admitted creation max_wait_ms but did not reach the provider sentinel")
		}
	} else {
		select {
		case childID := <-provider.entered:
			t.Errorf("registered delegate schema rejection reached provider for child %q", childID)
		default:
		}
	}
	if constructionReached != "" {
		t.Errorf("registered delegate schema rejection reached child construction at %q", constructionReached)
	}
	storeAfter, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storeAfter, storeBefore) {
		t.Errorf("delegate store bytes changed after registered schema rejection: before=%d bytes after=%d bytes", len(storeBefore), len(storeAfter))
	}
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	if len(root.delegateController.durable) != 0 || len(root.delegateController.reservations) != 0 || len(root.delegateController.live) != 0 {
		t.Fatalf("rejected creation wait mutated controller: durable=%d reservations=%d live=%d", len(root.delegateController.durable), len(root.delegateController.reservations), len(root.delegateController.live))
	}
}

func TestDelegateResourceCreate_RegisteredToolUsesRootController(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantID := identifier.MustNewDelegateID()
	root.delegateController.mu.Lock()
	root.delegateController.newDelegateID = func() string { return wantID }
	root.delegateController.mu.Unlock()

	result := executeTask6RegisteredDelegate(context.Background(), t, root, "registered root controller", 0)
	if got, _ := result["delegate_id"].(string); got != wantID {
		t.Fatalf("registered delegate_id = %q, want controller-minted %q", got, wantID)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, wantID)
	if aggregate.Descriptor.OwnerSessionID != root.ID() {
		t.Fatalf("registered owner session = %q, want root %q", aggregate.Descriptor.OwnerSessionID, root.ID())
	}
	for _, record := range root.jobManager.listing().List(jobview.Filter{IncludeNested: true}) {
		if string(record.Type) == jobstore.DelegateResourceType {
			t.Fatalf("registered stable create wrote delegate JobRecord %#v", record)
		}
	}
}

func TestDelegateResourceCreate_RegisteredNestedCreateUsesCurrentLease(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	adapter := newTask6TranscriptBarrierAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)

	parentResult := executeTask6RegisteredDelegate(context.Background(), t, root, "registered parent", 1)
	parentID, _ := parentResult["delegate_id"].(string)
	parentChildID, _ := parentResult["child_session_id"].(string)
	parent := root.subagents.get(parentChildID)
	if parent == nil || parent.sess == nil {
		t.Fatalf("registered parent child session %q is not retained", parentChildID)
	}
	// A nested create is admitted against the parent's exact open generation, so
	// the fixture holds that generation open by parking the parent's run at its
	// provider boundary. A run allowed to settle retires the binding, and any
	// lease sampled from it is stale by construction.
	select {
	case <-adapter.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("registered parent run did not reach the provider boundary")
	}
	parent.mu.Lock()
	parentDone := parent.done
	parent.mu.Unlock()

	root.delegateController.mu.Lock()
	parentLive := root.delegateController.live[parentID]
	if parentLive == nil || parentLive.binding == nil {
		root.delegateController.mu.Unlock()
		t.Fatalf("registered parent %q has no live generation binding", parentID)
	}
	parentLease := parentLive.binding.Lease()
	root.delegateController.mu.Unlock()
	leaseContext := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, parentLease)
	childResult := executeTask6RegisteredDelegate(leaseContext, t, parent.sess, "registered nested child", 0)
	childID, _ := childResult["delegate_id"].(string)

	aggregate := delegateAggregateSnapshot(t, root.delegateController, childID)
	if aggregate.Descriptor.ParentDelegateID != parentID {
		t.Fatalf("nested parent delegate = %q, want current lease owner %q", aggregate.Descriptor.ParentDelegateID, parentID)
	}
	if aggregate.Descriptor.OwnerSessionID != root.ID() {
		t.Fatalf("nested owner session = %q, want root %q", aggregate.Descriptor.OwnerSessionID, root.ID())
	}

	// The same lease stops being current the moment its run settles, and the
	// controller must refuse it: an admission that ignored the generation would
	// spawn this nested child anyway.
	adapter.releaseRun()
	select {
	case <-parentDone:
	case <-time.After(30 * time.Second):
		t.Fatal("registered parent run did not settle after release")
	}
	refused := task6RegisteredDelegateCall(leaseContext, t, parent.sess, "registered nested child past its lease", 0)
	if !refused.IsError || !errors.Is(refused.Err, errDelegateStaleLease) {
		t.Fatalf("nested create with a settled generation's lease = error %v, want errDelegateStaleLease", refused.Err)
	}
}

func task6RegisteredDelegateCall(ctx context.Context, t *testing.T, session *Session, task string, allowance int) tooldefs.ExecResult {
	t.Helper()
	arguments := map[string]any{"prompt": task}
	if allowance != 0 {
		arguments["delegation_allowance"] = allowance
	}
	raw, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return session.reg.ExecuteCall(ctx, session.currentEnv(), llm.ToolCallData{
		ID:        "task6-registered-" + strings.ReplaceAll(task, " ", "-"),
		Name:      "delegate",
		Arguments: raw,
	})
}

func executeTask6RegisteredDelegate(ctx context.Context, t *testing.T, session *Session, task string, allowance int) map[string]any {
	t.Helper()
	call := task6RegisteredDelegateCall(ctx, t, session, task, allowance)
	if call.IsError {
		t.Fatalf("registered delegate returned error: %s", call.Output)
	}
	var result map[string]any
	if err := json.Unmarshal(toolResultJSON(call), &result); err != nil {
		t.Fatalf("decode registered delegate output %q: %v", call.Output, err)
	}
	return result
}

func task6DelegateDescriptor(task string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		Task:              task,
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		ToolNameCeiling:   []string{"communicate"},
		Resumable:         true,
	}
}

func delegateAggregateSnapshot(t *testing.T, controller *delegateTreeController, delegateID string) delegatestore.Aggregate {
	t.Helper()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	aggregate := controller.durable[delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %q is absent from stable controller", delegateID)
	}
	return *aggregate
}

type task6TranscriptBarrierAdapter struct {
	entered     chan string
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newTask6TranscriptBarrierAdapter() *task6TranscriptBarrierAdapter {
	return &task6TranscriptBarrierAdapter{
		entered: make(chan string, 1),
		release: make(chan struct{}),
	}
}

func (a *task6TranscriptBarrierAdapter) Name() string { return "openai" }

func (a *task6TranscriptBarrierAdapter) Complete(ctx context.Context, request llm.Request) (llm.Response, error) {
	a.enteredOnce.Do(func() { a.entered <- request.SessionID })
	select {
	case <-a.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{Provider: "openai", Model: request.Model, Message: llm.Assistant("done")}, nil
}

func (a *task6TranscriptBarrierAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *task6TranscriptBarrierAdapter) releaseRun() {
	a.releaseOnce.Do(func() { close(a.release) })
}

type task6FrozenDescriptorAdapter struct {
	entered     chan llm.Request
	release     chan struct{}
	releaseOnce sync.Once
}

func newTask6FrozenDescriptorAdapter() *task6FrozenDescriptorAdapter {
	return &task6FrozenDescriptorAdapter{
		entered: make(chan llm.Request, 1),
		release: make(chan struct{}),
	}
}

func (a *task6FrozenDescriptorAdapter) Name() string { return "openai" }

func (a *task6FrozenDescriptorAdapter) Complete(ctx context.Context, request llm.Request) (llm.Response, error) {
	select {
	case a.entered <- request:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	select {
	case <-a.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{Provider: "openai", Model: request.Model, Message: llm.Assistant("done")}, nil
}

func (a *task6FrozenDescriptorAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *task6FrozenDescriptorAdapter) releaseRun() {
	a.releaseOnce.Do(func() { close(a.release) })
}

func task6CommunicateOutputSchema(t *testing.T, request llm.Request) any {
	t.Helper()
	for _, definition := range request.Tools {
		if definition.Name != "communicate" {
			continue
		}
		properties, ok := definition.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("communicate properties = %T, want map[string]any", definition.Parameters["properties"])
		}
		return properties["output"]
	}
	t.Fatal("provider request omitted communicate tool")
	return nil
}

// TestDelegate_PerDelegateSandboxEnforced verifies that a delegate under
// an OFF parent that requests its own restricted box gets an environment enforced
// at its lane.
func TestDelegate_PerDelegateSandboxEnforced(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts) // parent env is off

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	// Persisted snapshot reflects the requested box.
	if prepared.sandboxSnapshot == nil || prepared.sandboxSnapshot.Mode != "restricted" {
		t.Fatalf("prepared snapshot must reflect the requested restricted box, got %+v", prepared.sandboxSnapshot)
	}
	if prepared.sandboxSnapshot.Network == nil || !*prepared.sandboxSnapshot.Network {
		t.Errorf("prepared snapshot must persist net on, got %+v", prepared.sandboxSnapshot.Network)
	}

	// The live child env is enforced restricted, anchored at its own lane.
	le, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if le.Sandbox == nil || !le.Sandbox.Enforced() || le.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child env must be enforced restricted, got %+v", le.Sandbox)
	}
	if le.Sandbox.Git.WorktreeRoot != lane {
		t.Errorf("child box must anchor at the lane %q, got %q", lane, le.Sandbox.Git.WorktreeRoot)
	}
	if le.Wrapper == nil {
		t.Error("an enforced child box must provision a kernel wrapper")
	}

}

// TestDelegate_TerminalFinishCapturesScratchPath proves kata tpb0's
// scratch-path wiring against a real sandboxed env: buildDelegateFinish reads
// the delegate's own SessionScratchDir into the terminal packet metadata, the
// same absolute path the sandboxed child actually has as $EVENER_SCRATCH_DIR.
func TestDelegate_TerminalFinishCapturesScratchPath(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts)

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	le, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok || le.Wrapper == nil {
		t.Fatal("sandboxed child env must have a kernel wrapper with a scratch dir")
	}
	wantScratch := le.SessionScratchDir()
	if wantScratch == "" {
		t.Fatal("sandboxed child env reports no scratch dir")
	}

	metadata := decodeDelegatePacketMetadata(t, *prepared.sub.buildDelegateFinish("", context.Canceled, nil).packet)
	if got := metadata["scratch_path"]; got != wantScratch {
		t.Fatalf("terminal metadata[scratch_path] = %#v, want %q", got, wantScratch)
	}
}

// TestDelegate_PerDelegateSandboxOverridesSandboxedParent: a tighter
// per-delegate box (restricted) OVERRIDES a looser sandboxed parent (workspace-write
// + an out-of-lane extra writable root). The child is restricted and the parent's
// extra writable root does NOT leak onto it — the delegate's box is a pure function
// of ITS OWN policy.
func TestDelegate_PerDelegateSandboxOverridesSandboxedParent(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts)
	parentExtra := sbxSandboxedParent(t, s, facts, lane) // parent is workspace-write + extra root

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	le := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if le.Sandbox == nil || le.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child must be restricted (tighter than the workspace-write parent), got %+v", le.Sandbox)
	}
	if slices.Contains(le.Sandbox.FileTool.WriteRoots, parentExtra) {
		t.Errorf("the parent's extra writable root %q leaked onto the delegate: %v", parentExtra, le.Sandbox.FileTool.WriteRoots)
	}
	if prepared.sandboxSnapshot == nil || prepared.sandboxSnapshot.Mode != "restricted" {
		t.Errorf("persisted snapshot must be the delegate's restricted box, not the parent's: %+v", prepared.sandboxSnapshot)
	}
}

// TestCreateDelegate_SandboxFloorRefusedEarly: a delegate that requests a LOOSER box
// than its parent is refused with a legible invalid_request error, and the refusal
// happens BEFORE minting any IDs (no delegate id is returned).
func TestCreateDelegate_SandboxFloorRefusedEarly(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts)
	sbxSetParentMode(t, s, facts, lane, sandbox.ModeRestricted) // parent restricted

	res := s.createDelegate(context.Background(), delegateArgs{Task: "do work", Sandbox: "workspace-write"})
	if res.Err == nil {
		t.Fatal("a looser delegate box under a restricted parent must be refused")
	}
	if !strings.Contains(res.Err.Error(), "invalid_request:") {
		t.Errorf("refusal must be an invalid_request error, got %v", res.Err)
	}
	if !strings.Contains(res.Err.Error(), "not at least as confining") {
		t.Errorf("refusal must explain the confinement failure, got %v", res.Err)
	}
	if res.DelegateID != "" {
		t.Errorf("floor refusal must not mint a delegate id, got %q", res.DelegateID)
	}
}

// TestSandboxPromptLine: an unsandboxed env sources no workspace sandbox line; a
// sandboxed env sources the mode + network line.
func TestSandboxPromptLine(t *testing.T) {
	t.Parallel()
	if line := sandboxPromptLine(newSession(t).currentEnv()); line != "" {
		t.Errorf("an unsandboxed env must have no sandbox line, got %q", line)
	}

	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts)
	sbxSetParentMode(t, s, facts, lane, sandbox.ModeRestricted) // net on
	if got, want := sandboxPromptLine(s.currentEnv()), "restricted (network on) — fixed for this session"; got != want {
		t.Errorf("sandboxed env line = %q, want %q", got, want)
	}
}

// TestSandboxPromptLineIncludesScratchDir: kata g8q6 — once EnableSandbox has
// provisioned a real kernel wrapper (Wrapper != nil), the workspace section
// must also tell the model where its scratch directory is. The model's file
// tools have no other way to discover it: a spawned shell command learns it
// through $EVENER_SCRATCH_DIR (agent/sandbox/env_floor.go), but the model's
// own write_file/read_file calls never see process environment variables.
// sbxSetParentMode (used by TestSandboxPromptLine above) deliberately builds an
// env with no Wrapper "so a createDelegate floor test can run under a concrete
// parent box" — this test instead exercises the real EnableSandbox path so a
// Wrapper (and its real, on-disk scratch dir) exists.
func TestSandboxPromptLineIncludesScratchDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host := sbxOverlayBwrapFacts(t.TempDir())
	local := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite})

	got := sandboxPromptLine(local)
	if !strings.Contains(got, "workspace-write (network on) — fixed for this session") {
		t.Fatalf("sandbox prompt line lost the mode/network text: %q", got)
	}
	scratch := local.Wrapper.ScratchDir()
	if scratch == "" {
		t.Fatal("EnableSandbox must provision a session scratch dir")
	}
	if !strings.Contains(got, scratch) {
		t.Fatalf("sandbox prompt line must name the scratch directory so the model can find it: got %q, want it to contain %q", got, scratch)
	}
}

func TestSandboxPromptLineReadOnlyDelegateScratchGuidance(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	net := true
	host := sbxOverlayBwrapFacts(t.TempDir())
	local := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly, Network: &net})

	got := sandboxPromptLine(local)
	if !strings.Contains(got, "read-only (network on) — fixed for this session") {
		t.Fatalf("read-only prompt line lost the mode/network text: %q", got)
	}
	scratch := local.Wrapper.ScratchDir()
	if scratch == "" {
		t.Fatal("EnableSandbox must provision a session scratch dir")
	}
	if !strings.Contains(got, scratch) {
		t.Fatalf("read-only prompt line must name the scratch directory: got %q, want it to contain %q", got, scratch)
	}
	if !strings.Contains(got, "$"+envvars.TmpDir.Name) {
		t.Fatalf("read-only prompt line must name the other writable directory: %q", got)
	}

	// A read-only box also states where writes are allowed, which names $TMPDIR
	// again; a writable box names it only as a directory that exists.
	other := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net})
	tmpVar := "$" + envvars.TmpDir.Name
	writableLine := sandboxPromptLine(other)
	if strings.Count(got, tmpVar) <= strings.Count(writableLine, tmpVar) {
		t.Fatalf("read-only prompt line must add a write boundary naming %s:\nread-only: %q\nwritable: %q", tmpVar, got, writableLine)
	}
}

// sbxSandboxPromptEnv resolves policy on host for root and enables a real
// sandbox wrapper and scratch directory on a fresh local environment.
func sbxSandboxPromptEnv(t *testing.T, host sandbox.HostFacts, root string, policy sandbox.SandboxPolicy) *execenv.LocalExecutionEnvironment {
	t.Helper()
	rp, err := sandbox.Resolve(policy, host, root)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	local := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(func() { local.Cleanup(); local.DisposeSandboxScratch() })
	if err := local.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	return local
}

func TestReadOnlyDelegateDumbModelWritesOnlyToPromptNamedScratch(t *testing.T) {
	// The absolute path the prompt gives alongside the scratch variable.
	namedScratch := regexp.MustCompile(regexp.QuoteMeta("$"+envvars.EVENERScratchDir.Name) + `[^\n]*?: (/[^\n]+?)\.(?:\s|$)`)

	root := t.TempDir()
	sbxIsolatedTmpDir(t)
	host := sbxOverlayBwrapFacts(t.TempDir())
	var chosenPath string
	var sawGuidance bool
	childFinished := make(chan struct{}, 1)
	childClient := llm.NewClient()
	childAdapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			prompt.WriteString(msg.Text())
			prompt.WriteByte('\n')
		}
		promptText := prompt.String()
		// This intentionally literal model has no recovery strategy: without
		// the scratch path, it tries the obvious relative path in the
		// worktree and the real read-only file tool must reject it.
		chosenPath = "dumb-report.md"
		if match := namedScratch.FindStringSubmatch(promptText); match != nil {
			sawGuidance = true
			chosenPath = filepath.Join(match[1], "dumb-report.md")
		}

		args, _ := json.Marshal(map[string]string{
			"file_path": chosenPath,
			"content":   "the literal delegate wrote this report\n",
		})
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "write_scratch_report",
			Name:      "write_file",
			Arguments: args,
			Type:      "function",
		})
	}, func(req llm.Request) llm.Response {
		childFinished <- struct{}{}
		return communicateWithDefaultOutput("wrote the report")
	})
	childClient.Register(childAdapter)
	registerTestSessionNamer(childClient)

	parent := newSession(t, withClient(delegateTestClient(func(req llm.Request) llm.Response {
		return communicateWithDefaultOutput("parent done")
	})), withDir(root), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			childClientFactory: func() *llm.Client {
				return childClient
			},
			sandboxProber: sandboxtest.FakeProber{Facts: host},
		},
	}))
	eventsDone := make(chan struct{})
	go func() {
		for range parent.Events() {
		}
		close(eventsDone)
	}()
	t.Cleanup(func() {
		parent.Close()
		<-eventsDone
	})

	net := true
	ctx := tripwireCtx(t)
	res := parent.createDelegate(ctx, delegateArgs{
		Task:       "write a tiny report in the only writable location available to you",
		Sandbox:    "read-only",
		SandboxNet: &net,
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	waitForTestSignal(t, childFinished, "read-only delegate completion")
	if !sawGuidance {
		t.Fatal("the literal delegate did not find the scratch directory in its system prompt")
	}
	if filepath.Base(chosenPath) != "dumb-report.md" || !filepath.IsAbs(chosenPath) {
		t.Fatalf("literal delegate chose %q, want an absolute scratch report path", chosenPath)
	}
	contents, err := os.ReadFile(chosenPath)
	if err != nil {
		t.Fatalf("read delegate scratch report %q: %v", chosenPath, err)
	}
	if string(contents) != "the literal delegate wrote this report\n" {
		t.Fatalf("scratch report contents = %q", contents)
	}
	if _, err := os.Stat(filepath.Join(root, "dumb-report.md")); !os.IsNotExist(err) {
		t.Fatalf("literal delegate unexpectedly wrote in the read-only worktree: err=%v", err)
	}
	if len(childAdapter.Requests()) < 2 {
		t.Fatalf("child model made %d requests, want a write turn followed by communicate", len(childAdapter.Requests()))
	}
}

// TestCreateDelegate_ResultEchoesSandboxBox: an enforced delegate echoes its box
// (mode + network) in the delegate result so the parent can verify the child's
// actual confinement; an unsandboxed delegate omits the key.
func TestCreateDelegate_ResultEchoesSandboxBox(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	c := delegateTestClient(func(req llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	s := sbxDelegateSessionAt(t, facts, c, lane, "sbx-echo-*", nil)

	res := s.createDelegate(context.Background(), delegateArgs{
		Task:       "do sandboxed work",
		Sandbox:    "restricted",
		SandboxNet: new(false),
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	if res.Sandbox == nil || res.Sandbox.Mode != "restricted" || res.Sandbox.Network {
		t.Fatalf("result must echo the enforced box {restricted, net off}, got %+v", res.Sandbox)
	}

	out, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:     res.DelegateID,
		ChildSessionID: res.ChildSessionID,
		Type:           res.Type,
		Status:         string(res.Status),
		Reason:         res.Reason,
		Resumable:      res.Resumable,
		TranscriptRef:  res.TranscriptRef,
		Sandbox:        res.Sandbox,
	}, 30000)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(out, `"sandbox":{"mode":"restricted","network":false}`) {
		t.Errorf("marshaled result must include the sandbox object, got %s", out)
	}

	// An unsandboxed result omits the key entirely.
	out, err = marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:     res.DelegateID,
		ChildSessionID: res.ChildSessionID,
		Type:           res.Type,
		Status:         string(res.Status),
		Reason:         res.Reason,
		Resumable:      res.Resumable,
		TranscriptRef:  res.TranscriptRef,
	}, 30000)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(out, `"sandbox"`) {
		t.Errorf("unsandboxed delegate must omit the sandbox key, got %s", out)
	}
}

// TestDelegate_PerDelegateSandboxWithoutIsolationDoesNotMutateParent: a
// delegate may request its own box WITHOUT isolation="worktree" (empty workingDir),
// which shares the parent's working dir. The per-delegate EnableSandbox mutates its
// env IN PLACE, so the clone-before-mutate guard is containment-critical: without it
// EnableSandbox would sandbox (or re-box) the SHARED parent env mid-session. Assert
// the child gets the requested box AND the parent env is untouched.
func TestDelegate_PerDelegateSandboxWithoutIsolationDoesNotMutateParent(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	// Root the OFF parent session at a real worktree so the child's restricted box
	// (resolved at the shared working dir, since workingDir=="") anchors there.
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-noiso-*", nil)

	parentEnv := s.currentEnv()
	parentLocal, ok := parentEnv.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("parent env must be a LocalExecutionEnvironment")
	}
	if parentLocal.Sandbox != nil || parentLocal.Wrapper != nil {
		t.Fatal("parent must start unsandboxed (off)")
	}

	// No isolation lane: a per-delegate sandbox on the parent's shared working dir.
	prepared := prepareStableChild(t, s, delegateArgs{Task: "child task", Sandbox: "restricted", SandboxNet: new(true), DelegationAllowance: new(0)})

	// (a) The child env is enforced with the REQUESTED box.
	childLocal, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if childLocal.Sandbox == nil || !childLocal.Sandbox.Enforced() || childLocal.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child env must be enforced restricted, got %+v", childLocal.Sandbox)
	}

	// (b) The SHARED parent env is UNCHANGED — same instance, still unsandboxed.
	if s.currentEnv() != parentEnv {
		t.Error("parent env identity changed after a no-isolation per-delegate sandbox spawn")
	}
	if parentLocal.Sandbox != nil || parentLocal.Wrapper != nil {
		t.Errorf("per-delegate sandbox mutated the shared parent env: Sandbox=%v Wrapper=%v", parentLocal.Sandbox, parentLocal.Wrapper)
	}
	// The child must be a distinct env instance (clone-before-mutate), not the parent.
	if childLocal == parentLocal {
		t.Error("child env must be a clone of the parent, not the shared parent instance")
	}
}

// TestCreateDelegate_SandboxNetWithoutModeRefusedEarly: setting sandbox_net alone
// under an unsandboxed parent is refused with a legible error (not silently
// dropped), before any IDs are minted.
func TestCreateDelegate_SandboxNetWithoutModeRefusedEarly(t *testing.T) {
	t.Parallel()
	_, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSession(t, facts) // parent env is off

	res := s.createDelegate(context.Background(), delegateArgs{Task: "do work", SandboxNet: new(false)})
	if res.Err == nil {
		t.Fatal("sandbox_net without a mode under an unsandboxed parent must be refused")
	}
	if !strings.Contains(res.Err.Error(), "invalid_request:") || !strings.Contains(res.Err.Error(), "requires a sandbox mode") {
		t.Errorf("refusal must explain sandbox_net requires a sandbox mode, got %v", res.Err)
	}
	if res.DelegateID != "" {
		t.Errorf("refusal must not mint a delegate id, got %q", res.DelegateID)
	}
}

func unsandboxedDelegateParent(t *testing.T) *Session {
	t.Helper()
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
	return s
}

func requirePrepareFault(t *testing.T, point, dir string, policy *sandbox.SandboxPolicy) {
	t.Helper()
	s := unsandboxedDelegateParent(t)
	fault := errors.New(point)
	var reached bool
	s.cfg.testOnly.subagentPrepareFault = func(step string) error {
		if step == point {
			reached = true
			return fault
		}
		return nil
	}
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, policy)
	if !reached || err == nil || env != nil || ownsFresh {
		t.Fatalf("prepare at %s: reached=%v env=%T ownsFresh=%v err=%v", point, reached, env, ownsFresh, err)
	}
	// The two environment type checks reject an unsupported operation outright.
	// Re-rooting, resolving and enabling instead wrap the underlying cause.
	if point != "working_dir_env" && point != "sandbox_env" && !errors.Is(err, fault) {
		t.Fatalf("prepare at %s lost its cause: %v", point, err)
	}
}

func TestPrepareSubagentEnvironment(t *testing.T) {
	t.Parallel()
	faultCases := []struct {
		name  string
		point string
		dir   func(t *testing.T) string
		box   *sandbox.SandboxPolicy
	}{
		{name: "working_dir_env_fault", point: "working_dir_env", dir: func(t *testing.T) string { return "/some/dir" }},
		{name: "sandbox_reroot_fault", point: "sandbox_reroot", dir: func(t *testing.T) string { return t.TempDir() }},
		{name: "sandbox_env_fault", point: "sandbox_env", box: &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}},
		{name: "sandbox_resolve_fault", point: "sandbox_resolve", box: &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}},
		{name: "sandbox_enable_fault", point: "sandbox_enable", box: &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}},
	}
	for _, tc := range faultCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := ""
			if tc.dir != nil {
				dir = tc.dir(t)
			}
			requirePrepareFault(t, tc.point, dir, tc.box)
		})
	}
	t.Run("no_working_dir_no_sandbox", func(t *testing.T) {
		t.Parallel()
		s := unsandboxedDelegateParent(t)
		env, ownsFresh, err := s.prepareSubagentEnvironment("", nil)
		if err != nil || env == nil || env != s.currentEnv() || ownsFresh {
			t.Fatalf("inherit: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
		}
	})
	t.Run("working_dir_success", func(t *testing.T) {
		t.Parallel()
		s := unsandboxedDelegateParent(t)
		dir := realTempDirForTest(t)
		env, ownsFresh, err := s.prepareSubagentEnvironment(dir, nil)
		if err != nil || env == nil || env == s.currentEnv() || !ownsFresh {
			t.Fatalf("re-root: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
		}
		if got := env.WorkingDirectory(); got != dir {
			t.Fatalf("delegate working directory = %q, want %q", got, dir)
		}
	})
}

// A delegate, with or without its own box, whose working directory leads into
// another repository is refused, including one inside the parent's workspace that
// is now a link.
func TestDelegateRefusesAWorkingDirectoryInAnotherRepository(t *testing.T) {
	lane, facts := sbxBwrapDelegateLane(t)
	otherLane, _ := sbxLane(t)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	link := filepath.Join(lane, "delegate-dir")
	if err := os.Symlink(otherLane, link); err != nil {
		t.Fatal(err)
	}
	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, dir := range []string{otherLane, link} {
		for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
			_, _, err := parent.prepareSubagentEnvironment(dir, requested)
			if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
				t.Errorf("delegate at %s (own box %v) was not refused: %v", dir, requested != nil, err)
			}
		}
	}
	if _, _, err := parent.prepareSubagentEnvironment(lane, own); err != nil {
		t.Errorf("a delegate in the parent's own worktree was refused: %v", err)
	}
}

// A delegate in a workspace whose .git is a link, with or without its own box,
// is refused once the link leads to another repository in the workspace, and
// accepted again when the identical link is back.
func TestDelegateRefusesAChangedGitLink(t *testing.T) {
	work, home := testfs.CanonicalTempDir(t), t.TempDir()
	sbxGit(t, work, "init", "-q", "second")
	sbxGit(t, work, "init", "-q", "real")
	link := filepath.Join(work, ".git")
	relink := func(target string) {
		t.Helper()
		if err := os.RemoveAll(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	relink("real/.git")
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, work)

	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
		relink("second/.git")
		_, _, err := parent.prepareSubagentEnvironment(work, requested)
		if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
			t.Errorf("a delegate (own box %v) adopted the changed link: %v", requested != nil, err)
		}
		relink("real/.git")
		if _, _, err := parent.prepareSubagentEnvironment(work, requested); err != nil {
			t.Errorf("a delegate (own box %v) was refused with the recorded link back: %v", requested != nil, err)
		}
	}
}

// A cold delegate restore whose saved working directory is now a link into
// another repository is refused, and nothing is written there.
func TestDelegateRestoreRefusesAWorkingDirectoryThatIsNowALink(t *testing.T) {
	lane, facts := sbxBwrapDelegateLane(t)
	otherLane, _ := sbxLane(t)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	workdir := filepath.Join(lane, "delegate-dir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	childID := identifier.MustNewSessionID()
	descriptor := sbxColdRestoreDescriptor(childID, parent.id, parent.id, "work in the delegate directory", workdir, schema.ConfigSnapshot{AgentName: "subagent"})
	saveColdRestorableChild(t, parent.stateDir, schema.SessionMeta{}, childID, parent.id, descriptor.Task, workdir, 1)

	if err := os.Remove(workdir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherLane, workdir); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, otherLane)
	_, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: descriptor,
	})
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("a restore into another repository was not refused: %v", err)
	}
	if after := dirNames(t, otherLane); !slices.Equal(before, after) {
		t.Errorf("the refused restore wrote into the other repository: %v -> %v", before, after)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// grantsToolchain reports whether a policy admits dir as a read root of its
// own.
func grantsToolchain(rp *sandbox.ResolvedPolicy, dir string) bool {
	if rp == nil {
		return false
	}
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rp.Spawned.ReadRoots, func(root string) bool {
		got, err := os.Stat(root)
		return err == nil && os.SameFile(got, want)
	})
}

// A Go toolchain the parent session keeps inside its own worktree is admitted
// with that worktree. A delegate started in another worktree with an explicit
// sandbox must not receive it as a read root of its own: the parent can write
// that tree, so a task there could replace the toolchain with a link and have
// the delegate read wherever the link leads. A toolchain outside every
// worktree is granted as usual.
func TestExplicitDelegateSandboxLeavesTheParentWorktreeToolchainBehind(t *testing.T) {
	main := t.TempDir()
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA := main + "-a"
	laneB := main + "-b"
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)

	delegate := func(toolchain string) *sandbox.ResolvedPolicy {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		facts := sbxBwrapFacts(t.TempDir())
		facts.GoRoot = toolchain
		net := true
		env := execenv.NewLocalExecutionEnvironment(laneA)
		env.Sandbox = sbxResolve(t, facts, laneA, sandbox.ModeRestricted)
		t.Cleanup(env.Cleanup)
		s := &Session{cfg: SessionConfig{
			Sandbox:    sandbox.ModeRestricted.String(),
			SandboxNet: &net,
			testOnly:   testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
		}, env: env}

		child, owns, err := s.prepareSubagentEnvironmentFor(laneB, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net}, "", "")
		if err != nil {
			t.Fatalf("prepare the delegate environment: %v", err)
		}
		if !owns {
			t.Fatal("the delegate must own a fresh environment")
		}
		local, ok := child.(*execenv.LocalExecutionEnvironment)
		if !ok {
			t.Fatalf("delegate environment is %T, want a local execution environment", child)
		}
		t.Cleanup(local.Cleanup)
		return local.Sandbox
	}

	if rp := delegate(filepath.Join(laneA, "vendor", "go")); grantsToolchain(rp, filepath.Join(laneA, "vendor", "go")) {
		t.Errorf("a toolchain inside the parent's worktree became a read root of the delegate's: %v", rp.Spawned.ReadRoots)
	}
	outside := filepath.Join(t.TempDir(), "sdk", "go")
	if rp := delegate(outside); !grantsToolchain(rp, outside) {
		t.Errorf("a toolchain outside every worktree was not granted to the delegate: %v", rp.Spawned.ReadRoots)
	}
}

// sbxMintScratchEnv runs a command in raw's local environment so it mints its
// session scratch, returning that environment and scratch directory.
func sbxMintScratchEnv(t *testing.T, raw execenv.ExecutionEnvironment) (*execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	env, ok := raw.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("env = %T, want a local environment", raw)
	}
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	scratch := env.SessionScratchDir()
	return env, scratch
}

// sbxChildSession builds the minimal child session the disposal tests create
// on their environment, without registering cleanup: the caller owns disposal.
func sbxChildSession(t *testing.T, client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, what string) *Session {
	t.Helper()
	sess, err := NewSession(client, profile, env, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession %s: %v", what, err)
	}
	return sess
}

// sbxColdRestoreDescriptor builds the committed descriptor a cold delegate
// restore reads.
func sbxColdRestoreDescriptor(childID, ownerID, visibleID, task, workdir string, config schema.ConfigSnapshot) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     bucketref.RefFor("", childID),
		OwnerSessionID:    ownerID,
		VisibleSessionID:  visibleID,
		Task:              task,
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        workdir,
		LocalEnvPolicy:    "default",
		Config:            config,
		Resumable:         true,
	}
}

// A candidate does not always OWN what it holds: prepareSubagentEnvironment
// hands back the parent's environment untouched when the delegate needs neither
// a working-dir re-root nor a box of its own. close() already guards its scratch
// handoff on the child's ownsEnv for exactly that reason, and the discard path
// has to make the same distinction — otherwise aborting one candidate deletes the
// scratch dir out from under the live parent still working in it.
func TestDiscardRestoredCandidateLeavesASharedEnvironmentAlone(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, sharedScratch := sbxMintScratchEnv(t, parent.currentEnv())
	if sharedScratch == "" {
		t.Fatal("the parent minted no session scratch, so there is nothing to protect")
	}

	// A candidate on the parent's own environment, exactly as a delegate with no
	// working dir and no per-delegate box gets one.
	candidate := sbxChildSession(t, client, parent.currentProfile(), shared, "on the parent's environment")

	candidate.discardRestoredCandidate()

	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("discarding a candidate on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
	if got := shared.SessionScratchDir(); got != sharedScratch {
		t.Errorf("parent scratch = %q after the discard, want the one it is still using %q", got, sharedScratch)
	}
}

// A grandchild restore runs as the CHILD owner, and a child never runs
// prepareRetainedScratch — so the failed restore settles with no pool, the
// exact state the round-11 nil-pool dispose branch was written for. But the
// environment it fails on can be the live parent's shared one, not a fresh
// one this restore created: the caller's mintedScratch gate only proves the
// environment held no SCRATCH at adoption time, while the parent's
// world-usable TMPDIR directory — provisioned long before this restore and
// still serving the parent's spawned children — is something
// DisposeSessionScratch also removes, breaking removeUnsandboxedTmpLocked's
// own rule that a live env keeps its container. The settle must leave the
// shared environment alone entirely — its container by that rule, and since
// round 51 its scratch too: the empty-snapshot record cannot attribute what
// stands there, so the construction's own mint now stays with the live parent
// that owns it.
func TestRestoreIdleFailureOnASharedEnvKeepsTheParentTempContainer(t *testing.T) {
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	root, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()

	// The child owner: its own working directory gives it a private plain
	// unsandboxed environment (the write-capable ceiling keeps the restore off
	// the read-only floor), and being a child it owns no retained-scratch pool.
	childID := identifier.MustNewSessionID()
	childWorkspace := t.TempDir()
	childConfig := meta.Config.Clone()
	childConfig.AgentName = "subagent"
	childDescriptor := sbxColdRestoreDescriptor(childID, meta.ID, meta.ID, "own the grandchild's restore", childWorkspace, childConfig)
	saveColdRestorableChild(t, stateDir, meta, childID, meta.ID, childDescriptor.Task, childWorkspace, 1)
	childSub, _, err := (delegateRuntime{owner: root}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: childDescriptor,
	})
	if err != nil {
		t.Fatalf("restore the child owner: %v", err)
	}
	defer childSub.sess.discardRestoredCandidate()
	parent := childSub.sess
	parentEnv, ok := parent.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("child owner env = %T, want a local environment", parent.env)
	}
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the child owner's environment scratchless before the grandchild restore, got %q", dir)
	}

	// The parent's environment has already served commands, so it holds the
	// world-usable TMPDIR directory every spawned child receives. The scratch
	// that first command minted is then dropped — DisposeUnsandboxedScratch's
	// own contract keeps the container and its lease — so the grandchild's
	// restore enters against a scratchless environment that nonetheless holds
	// a live container: exactly the live-parent shape.
	probe, err := parentEnv.ExecCommand(context.Background(), `printf %s "$TMPDIR"`, 5000, "", nil)
	if err != nil {
		t.Fatalf("probe the parent's TMPDIR: %v", err)
	}
	containerDir := strings.TrimSpace(probe.Stdout)
	if containerDir == "" {
		t.Fatal("fixture expected the parent environment to hold a TMPDIR directory")
	}
	parentEnv.DisposeUnsandboxedScratch()
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the parent environment scratchless before the grandchild restore, got %q", dir)
	}

	// The grandchild is committed against the child owner with the SAME
	// working directory, which is what routes its restore onto the parent's
	// live shared environment instead of building a fresh one.
	grandchildID := identifier.MustNewSessionID()
	grandchildConfig := meta.Config.Clone()
	grandchildConfig.AgentName = "subagent"
	grandchildDescriptor := sbxColdRestoreDescriptor(grandchildID, childID, childID, "fail construction on the shared environment", childWorkspace, grandchildConfig)
	saveColdRestorableChild(t, stateDir, meta, grandchildID, childID, grandchildDescriptor.Task, childWorkspace, 2)
	// The snapshot only runs commands in a repo, and running commands is what
	// mints the shared environment's scratch.
	sbxGit(t, childWorkspace, "init", "-q")
	scratchBase := sbxIsolatedTmpDir(t)
	boom := errors.New("grandchild construction failed")
	parent.cfg.testOnly.skipGitSnapshot = false
	parent.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	if _, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: grandchildDescriptor,
	}); !errors.Is(err, boom) {
		t.Fatalf("restoreIdle error = %v, want %v", err, boom)
	}

	// The grandchild's construction minted a fresh scratch on the shared
	// environment — and on a shared environment that mint cannot be told
	// apart from a concurrent actor's, so it stays with the live parent that
	// owns it: the environment reuses it on its next command, and its close
	// releases the lease for the sweeper to collect.
	if dirs := sandboxScratchDirs(t, scratchBase); len(dirs) != 1 {
		t.Errorf("failed grandchild restore left %v scratch dirs; the shared env must keep exactly the one mint it holds", dirs)
	}
	if dir := parentEnv.SessionScratchDir(); dir == "" {
		t.Fatal("the shared environment lost the minted scratch it owns")
	}
	// The parent's container is NOT this restore's to remove: the live parent
	// and its already-spawned children still point at it as TMPDIR.
	if _, err := os.Stat(containerDir); err != nil {
		t.Errorf("the failed grandchild restore destroyed the live parent's TMPDIR directory %q: %v", containerDir, err)
	}
}

// disposeUnadoptedSubagentSession is the create-path twin of
// discardRestoredCandidate, and the two have to make the same two decisions:
// drop BOTH scratch dirs of an environment built for the child (Close only
// releases the unsandboxed one's lease and keeps the directory), and leave a
// shared environment alone, since it belongs to the live parent.
func TestDisposeUnadoptedSubagentSessionDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	owned := newSession(t, withClient(client), withDir(t.TempDir()))
	_, ownedScratch := sbxMintScratchEnv(t, owned.currentEnv())
	if ownedScratch == "" {
		t.Fatal("the child env minted no session scratch, so there is nothing to dispose")
	}

	owned.ownsEnv = true
	disposeUnadoptedSubagentSession(owned)

	if got := owned.State(); got != SessionClosed {
		t.Errorf("unadopted child state = %q, want %q", got, SessionClosed)
	}
	if _, err := os.Stat(ownedScratch); !os.IsNotExist(err) {
		t.Errorf("unadopted child retained its scratch %s: stat err = %v", ownedScratch, err)
	}

	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, sharedScratch := sbxMintScratchEnv(t, parent.currentEnv())
	// Counting Cleanup is how the second decision is observable: Cleanup is what
	// releases the environment's live scratch leases and signals the processes it
	// tracks, and on a shared environment both belong to the live parent.
	counted := &cleanupCountingEnv{ExecutionEnvironment: shared}
	sharing := sbxChildSession(t, client, parent.currentProfile(), counted, "on the parent's environment")

	disposeUnadoptedSubagentSession(sharing)

	if got := sharing.State(); got != SessionClosed {
		t.Errorf("child sharing the parent's environment was left %q, want %q", got, SessionClosed)
	}
	if got := counted.count(); got != 0 {
		t.Errorf("unadopted child ran Cleanup %d time(s) on the parent's environment, releasing the parent's live scratch lease and signalling the processes it tracks", got)
	}
	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("disposing a child on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
}

// A stable delegate's construction hands prepareSubagentRunFromSelection an
// environment the isolation step already prepared, so the spawn's own rollback
// deliberately leaves that environment alone and delegateIsolation.cleanup is
// what rolls it back. The construction it wraps runs the child's git snapshot, which mints an
// unsandboxed environment's scratch, so this rollback has to drop both dirs too.
func TestDelegateIsolationCleanupDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	owner := newSession(t, withClient(client), withDir(t.TempDir()))
	fresh, scratch := sbxMintScratchEnv(t, owner.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(t.TempDir()))
	if scratch == "" {
		t.Fatal("the isolated env minted no session scratch, so there is nothing to dispose")
	}

	// No worktree path: this is the plain re-rooted/boxed lane, whose rollback is
	// only the environment.
	delegateIsolation{env: fresh, ownsFreshEnv: true}.cleanup(owner, "")

	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("delegate isolation rollback retained scratch %s: stat err = %v", scratch, err)
	}
}

// Worktree re-entry (a resume of a session that was working in a worktree)
// REPLACES the session's environment with a clone rooted in that worktree, and
// initSessionState's snapshot then mints THAT clone's scratch, named after the
// session. A restore that fails after re-entry keeps that named scratch for the
// next resume and leaves no disposable scratch behind.
func TestWorktreeReentryRestoreFailureKeepsOnlyTheNamedScratch(t *testing.T) {
	lane, _ := sbxLane(t)
	launchDir := t.TempDir()
	stateDir := t.TempDir()
	meta := artifactRestoreMeta(t)
	meta.WorktreePath = lane
	meta.WorktreeRestoreRoot = launchDir

	scratchBase := sbxIsolatedTmpDir(t)
	boom := errors.New("restore failed after the snapshot")
	cfg := artifactRestoreConfig(t, stateDir)
	// Production's snapshot path, so the re-entered environment mints its scratch
	// before the fault fails the restore after it.
	cfg.testOnly.skipGitSnapshot = false
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	launchEnv := execenv.NewLocalExecutionEnvironment(launchDir)
	if _, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), launchEnv, meta, cfg); !errors.Is(err, boom) {
		t.Fatalf("restore error = %v, want %v", err, boom)
	}
	// The launch environment belongs to the caller, whose own failure path
	// disposes it (run.go, serve.go, restoreIdle); everything left after that is
	// the restore's own.
	_ = launchEnv.DisposeSessionScratch()

	want := filepath.Join("scratch", meta.ID, meta.ID)
	if left := sandboxScratchDirs(t, scratchBase); !slices.Equal(left, []string{want}) {
		t.Errorf("failed worktree re-entry restore left scratch %v, want only the session's named %s", left, want)
	}
}

// A fresh WithWorkingDirectory clone SHARES the parent's process table -- the
// runningPIDs map is copied by pointer -- so Cleanup on a child's OWN clone
// signals the parent's in-flight tools, not just the child's. An unadopted child
// therefore never runs its environment's Cleanup at all: it closes the session
// and disposes the scratch it owns, and every tracked process stays with the
// environment that tracks it.
func TestDisposeUnadoptedSubagentSessionLeavesTheParentsProcessesAlone(t *testing.T) {
	dir := t.TempDir()
	parentEnv := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(parentEnv.Cleanup)
	handle, err := parentEnv.StreamCommand(context.Background(), "sleep 30", dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(exited)
	}()

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	child := sbxChildSession(t, client, NewOpenAIProfile("gpt-5.2"), parentEnv.WithWorkingDirectory(t.TempDir()), "on a fresh clone")

	child.ownsEnv = true
	disposeUnadoptedSubagentSession(child)

	// No bound needed: a Cleanup that reached this process would have signalled
	// it, waited out the termination grace and killed it, all before the dispose
	// call returned — so its exit is already visible here if it happened at all.
	select {
	case <-exited:
		t.Fatalf("disposing an unadopted child ended the parent's in-flight process %d", handle.Pid)
	default:
	}
	// The other half: the process is still the parent's to end, so it never left
	// the environment that tracks it. Awaiting the real exit rather than a bound;
	// a cleanup that never ends it hangs until the package deadline, which is the
	// same failure with a clearer report.
	parentEnv.Cleanup()
	<-exited
}

// TestDegradedDelegateSpawnFailureReleasesItsScratchLease: the degraded box
// provisions a scratch dir like any other per-delegate sandbox, so a spawn that
// fails after provisioning must release it. The scratch holds a flock lease
// until it is retained or cleaned, and the crashed-scratch sweeper only
// reclaims candidates whose lease it can acquire — so a leaked lease survives
// the sweeper for the daemon's whole uptime. Driven through the real abort path
// (a nil child client fails NewSession after the environment is prepared). Not
// parallel: it isolates TMPDIR to observe the scratch base.
func TestDegradedDelegateSpawnFailureReleasesItsScratchLease(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, home := sbxLane(t)
	facts := sbxNoBackendFacts(home)
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-degrade-leak-*", func() *llm.Client { return nil })

	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	// A read-only agent type derives the degraded box on its own.
	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", AgentType: "explorer"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("degraded delegate scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure: when a
// per-delegate sandbox EnableSandbox's a fresh env and the spawn then fails at
// NewSession, the provisioned scratch dir must release its lease, not leak it. A nil child
// client (via childClientFactory) forces NewSession to fail AFTER EnableSandbox. Not
// parallel: it isolates TMPDIR to observe the sandbox scratch base.
func TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-leak-*", func() *llm.Client { return nil })

	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", Sandbox: "restricted"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	// The failed start keeps its stable identity, so its named scratch stays
	// in the root's tree for the archive; what must not outlive the failure
	// is the lease that keeps the crashed-scratch sweeper away from it.
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("per-delegate sandbox scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// A per-delegate-sandbox delegate owns a fresh env whose EnableSandbox mints its
// scratch in the root's tree. Closing an unarchived parent keeps that scratch.
// Not parallel: isolates TMPDIR to observe the scratch base.
func TestParentCloseKeepsPerDelegateSandboxScratch(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, facts := sbxBwrapDelegateLane(t)
	c := delegateTestClient(func(req llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	s := sbxDelegateSessionAt(t, facts, c, lane, "sbx-close-*", nil)

	res := s.createDelegate(context.Background(), delegateArgs{
		Task:    "do sandboxed work",
		Sandbox: "restricted",
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	// The sandboxed child provisioned a scratch dir named in the parent's tree.
	got := sandboxScratchDirs(t, isolated)
	if len(got) == 0 {
		t.Fatalf("expected a per-delegate sandbox scratch dir after spawn, found none in %s", isolated)
	}
	tree := filepath.Join("scratch", s.id) + string(filepath.Separator)
	for _, dir := range got {
		if !strings.HasPrefix(dir, tree) {
			t.Errorf("delegate scratch %s is outside the root's tree %s", dir, tree)
		}
	}

	// Closing an unarchived parent keeps the child's scratch: only archiving the
	// root removes the tree.
	s.Close()
	if left := sandboxScratchDirs(t, isolated); !slices.Equal(left, got) {
		t.Errorf("parent close changed the per-delegate scratch: before %v, after %v", got, left)
	}
}

// heldJobEnvironment stands in for the process launcher: its one streamed
// command runs until releaseJob or a Signal, then reports a fixed output. No
// host process exists, so nothing outside a synctest bubble keeps it busy.
type heldJobEnvironment struct {
	execenv.ExecutionEnvironment
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	signaled    chan struct{}
	signalOnce  sync.Once
}

func newHeldJobEnvironment(dir string) *heldJobEnvironment {
	return &heldJobEnvironment{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
		started:              make(chan struct{}),
		release:              make(chan struct{}),
		signaled:             make(chan struct{}),
	}
}

func (e *heldJobEnvironment) releaseJob() {
	e.releaseOnce.Do(func() { close(e.release) })
}

func (e *heldJobEnvironment) StreamCommand(_ context.Context, _, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	close(e.started)
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			_, _ = out.Write([]byte("child shell complete"))
			return 0, nil
		},
		Signal: func() {
			e.signalOnce.Do(func() { close(e.signaled) })
			e.releaseJob()
		},
	}, nil
}

type ownedJobDrainClock struct {
	clock.Clock
	drainEntered chan struct{}
	drainOnce    sync.Once
	onDrainStop  func()
}

type ownedJobDrainTicker struct {
	clock.Ticker
	onStop func()
}

func (t *ownedJobDrainTicker) Stop() {
	if t.onStop != nil {
		t.onStop()
	}
	t.Ticker.Stop()
}

func (t *ownedJobDrainTicker) Reset(d time.Duration) { t.Ticker.Reset(d) }

func newOwnedJobDrainClock() *ownedJobDrainClock {
	return &ownedJobDrainClock{
		Clock:        clock.Real(),
		drainEntered: make(chan struct{}),
	}
}

func (c *ownedJobDrainClock) NewTicker(d time.Duration) clock.Ticker {
	ticker := c.Clock.NewTicker(d)
	if d == drainRecheckInterval {
		c.drainOnce.Do(func() { close(c.drainEntered) })
		return &ownedJobDrainTicker{
			Ticker: ticker,
			onStop: func() {
				if c.onDrainStop != nil {
					c.onDrainStop()
				}
			},
		}
	}
	return ticker
}

type ownedJobDrainFixture struct {
	parent       *Session
	child        *subagent
	env          *heldJobEnvironment
	adapter      *fakeAdapter
	shellHandled chan struct{}
	freshHandled chan struct{}
	drainClock   *ownedJobDrainClock
	result       delegateResult
	shellJobID   string
	runDone      <-chan struct{}
	// releaseParked unblocks a park hook built by
	// newOwnedJobDrainFixtureWithParkedHook. The caller runs it once the
	// fixture and any watch the hook needs are in place.
	releaseParked func()
}

func newOwnedJobDrainFixture(t *testing.T) *ownedJobDrainFixture {
	t.Helper()
	return newOwnedJobDrainFixtureWithParkedHook(t, nil)
}

// newOwnedJobDrainFixtureWithParkedHook builds the same fixture with a
// jobTreeDrainParked hook installed on the parent at creation, so the hook is
// inherited by the child's own drain. A test uses it to place work at an exact
// point inside the child's drain instead of racing its recheck ticker; a nil
// hook is the plain fixture.
//
// The child reaches its drain's park before this function returns, so a hook
// that needs the fixture or a watch installed afterwards would fire too early.
// Such a hook selects on ready and cancelled (t.Context().Done()): ready closes
// once the fixture and watch are in place, and cancelled closes before any
// t.Cleanup (including parent.Close) runs so a setup failure unblocks the hook
// without firing into a nil fixture.
func newOwnedJobDrainFixtureWithParkedHook(t *testing.T, parked func(*Session, <-chan struct{}, <-chan struct{})) *ownedJobDrainFixture {
	t.Helper()
	ready := make(chan struct{})
	var readyOnce sync.Once
	idleReported := make(chan struct{})
	shellHandled := make(chan struct{})
	freshHandled := make(chan struct{})
	drainClock := newOwnedJobDrainClock()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "owned-shell",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"owned shell","mode":"background"}`),
			Type:      "function",
		})
	}, func(llm.Request) llm.Response {
		close(idleReported)
		return agenttest.FinalResponse("waiting for owned shell")
	}, func(llm.Request) llm.Response {
		close(shellHandled)
		return agenttest.FinalResponse("owned shell handled")
	}, func(llm.Request) llm.Response {
		close(freshHandled)
		return agenttest.FinalResponse("fresh notification handled")
	})
	client := llm.NewClient()
	client.Register(adapter)
	env := newHeldJobEnvironment(t.TempDir())
	var parkedHook func(*Session)
	if parked != nil {
		parkedHook = func(s *Session) {
			parked(s, ready, t.Context().Done())
		}
	}
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            drainClock,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			jobTreeDrainParked:  parkedHook,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { parent.Close() })
	t.Cleanup(env.releaseJob)

	result := parent.createDelegate(context.Background(), delegateArgs{
		Task: "run an owned background shell",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}

	select {
	case <-env.started:
	case <-time.After(30 * time.Second):
		t.Fatal("child shell did not start")
	}
	select {
	case <-idleReported:
	case <-time.After(30 * time.Second):
		t.Fatal("child did not report its interim result")
	}
	select {
	case <-drainClock.drainEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("subagent did not enter its owned job-tree drain")
	}

	shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
	child.mu.Lock()
	runDone := child.done
	child.mu.Unlock()

	return &ownedJobDrainFixture{
		parent:        parent,
		child:         child,
		env:           env,
		adapter:       adapter,
		shellHandled:  shellHandled,
		freshHandled:  freshHandled,
		drainClock:    drainClock,
		result:        result,
		shellJobID:    shellJobID,
		runDone:       runDone,
		releaseParked: func() { readyOnce.Do(func() { close(ready) }) },
	}
}

func liveOwnedShellJobID(t *testing.T, manager *jobManager) string {
	t.Helper()
	manager.mu.Lock()
	defer manager.mu.Unlock()
	var shellJobID string
	for jobID, run := range manager.runs.All() {
		if run == nil || run.Rec == nil || run.Rec.Type != jobstore.JobShell {
			continue
		}
		if shellJobID != "" {
			t.Fatalf("multiple live child-owned shell jobs: %q and %q", shellJobID, jobID)
		}
		shellJobID = jobID
	}
	if shellJobID == "" {
		t.Fatal("registered child has no live owned shell job")
	}
	return shellJobID
}

func loadDelegateTerminalPacket(t *testing.T, owner *Session, delegateID string) delegatestore.TerminalPacket {
	t.Helper()
	events, err := owner.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load stable delegate events: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID != delegateID || events[i].TerminalPrepared == nil {
			continue
		}
		value := delegatetree.CloneTerminalPacket(events[i].TerminalPrepared.Packet)
		packet = &value
	}
	if packet == nil {
		t.Fatalf("stable delegate %s has no canonical terminal packet", delegateID)
	}
	return *packet
}

func TestSubagentDrainRestoresParentDriveCallbackForFreshChildNotification(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")

	if err := armOwnedJobDrainAttention(fixture.child.sess, "delegate:fresh-child-job", "fresh-child-job"); err != nil {
		t.Fatalf("arm fresh child attention: %v", err)
	}
	select {
	case <-fixture.freshHandled:
	case <-time.After(30 * time.Second):
		t.Fatal("fresh child notification did not reach the restored parent drive callback")
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("provider requests = %d, want exactly one fresh notification turn after the drained run", len(requests))
	}
	if !requestsContain(requests[3:], "fresh-child-job") {
		t.Fatalf("fresh notification request did not contain the child job: %+v", requests[3:])
	}
}

// Attention armed at drain return reaches the model in the drain's own
// continuation turn, alongside the owned shell's completion, and that turn
// consumes it: no post-drain drive turn shows the model the same item again
// (#3725). The restored parent drive itself is pinned by
// TestSubagentDrainRestoresParentDriveCallbackForFreshChildNotification.
func TestSubagentAttentionArmedAtDrainReturnIsConsumedByTheContinuation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newOwnedJobDrainFixture(t)
		var armOnce sync.Once
		fixture.drainClock.onDrainStop = func() {
			armOnce.Do(func() {
				if err := armOwnedJobDrainAttention(fixture.child.sess, "delegate:restore-order-job", "restore-order-job"); err != nil {
					t.Errorf("arm drain-return attention: %v", err)
				}
			})
		}
		fixture.env.releaseJob()
		waitForOwnedJobDrainGeneration(t, fixture.child, fixture.shellHandled, "drain-return continuation")
		requests := fixture.adapter.Requests()
		if len(requests) < 3 || !requestsContain(requests[2:3], "restore-order-job") {
			t.Fatalf("drain-return continuation requests = %d, want request 3 to present the attention armed at drain return", len(requests))
		}
		requireChildAttentionSettled(t, fixture.child, fixture.adapter.Requests, 3)
	})
}

func TestSubagentOwnedJobDrainAcceptsStableSteeringWithoutBlockingNotifications(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	fixture.child.mu.Lock()
	finalizing := fixture.child.finalizing
	running := fixture.child.running
	fixture.child.mu.Unlock()
	if !running || !finalizing {
		t.Fatalf("active drain state = running %v finalizing %v, want running finalization gate", running, finalizing)
	}

	plain := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "plain send during owned-job drain", 0).result
	if plain.Err != nil || plain.Action != "steered" {
		t.Fatalf("plain delegate_send during owned-job drain = %+v, want durable steer", plain)
	}
	second := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "second send during owned-job drain", 0).result
	if second.Err != nil || second.Action != "steered" {
		t.Fatalf("second delegate_send during owned-job drain = %+v, want durable steer", second)
	}
	if queue := fixture.child.sess.SteeringQueueSnapshot(); len(queue) != 0 {
		t.Fatalf("legacy steering queue during stable owned-job drain = %+v, want empty", queue)
	}

	fixture.releaseAndWait(t)
	requests := fixture.adapter.Requests()
	// Both accepted steers and the owned shell's completion notification must be
	// consumed. Their exact order and turn count are NOT pinned (#2796): when no
	// notification is already queued the parked run consumes the steering in its
	// own continuation turn; when the completion has already been queued it
	// rides that same acceptance turn. Either way nothing is lost and the
	// completion is not blocked behind the steering.
	for _, want := range []string{"child shell complete", "plain send during owned-job drain", "second send during owned-job drain"} {
		if !requestsContain(requests[2:], want) {
			t.Fatalf("stable drain/steering requests = count %d, missing %q", len(requests), want)
		}
	}
	rec := loadShellRecord(t, fixture.child.sess.jobManager, fixture.shellJobID)
	if rec.Status != jobstore.StatusCompleted {
		t.Fatalf("child-owned shell record = status %s reason %q, want completed", rec.Status, rec.Reason)
	}
	aggregate := delegateAggregateSnapshot(t, fixture.parent.delegateController, fixture.result.DelegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("stable delegate aggregate = %#v, want completed outcome", aggregate)
	}
	fixture.child.mu.Lock()
	finalizing = fixture.child.finalizing
	fixture.child.mu.Unlock()
	if finalizing {
		t.Fatal("finalization gate remained set after owned-job drain published terminal state")
	}
}

func TestSubagentDrainReturnHandoffPreservesStableSteeringBeforeTerminalPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requireDrainReturnHandoffMergesSteering(t, newOwnedJobDrainFixture(t))
	})
}

// TestSubagentDrainReturnHandoffNoPhantomTurnInFinalizationWindow is #243's
// CI flake made deterministic: it holds armFinalizedJob's
// NotifyPending→NotifyDelivered window open across multiple drain recheck
// passes, so the drain loop's own kick → rematerializeDurablePendings provably
// runs against the transiently-NotifyPending shell record with an empty
// in-memory queue. The pre-#237 rematerialize re-enqueued that record, and the
// drain ran a phantom notification turn BEFORE the handoff sends landed — the
// phantom stole the continuation's slot (CI observed 12 provider requests with
// none of the accepted sends in it). With the running-map skip the drain
// cannot see the mid-finalization record at all, and the handoff below must
// merge every accepted send exactly as in the unperturbed test.
func TestSubagentDrainReturnHandoffNoPhantomTurnInFinalizationWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newOwnedJobDrainFixture(t)
		// Hold the window open until the drain loop's own recheck has provably run
		// rematerializeDurablePendings inside it: windowHeld blocks the
		// finalization goroutine between the NotifyPending append and the
		// NotifyDelivered transition, and the rematerialize-load hook — wired to
		// the drain's 250ms recheck kick — proves the pass happened rather than
		// assuming it from wall time.
		windowHeld := make(chan struct{})
		recheckSawWindow := make(chan struct{})
		releaseWindow := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseWindow) }) })
		var pendingOnce, recheckOnce sync.Once
		fixture.child.sess.jobManager.testOnlyAfterNotifyPendingAppend = func(string) {
			pendingOnce.Do(func() {
				close(windowHeld)
				<-releaseWindow
			})
		}
		fixture.child.sess.jobManager.mu.Lock()
		fixture.child.sess.jobManager.testOnlyAfterRematerializeDurableLoad = func() {
			select {
			case <-windowHeld:
				recheckOnce.Do(func() { close(recheckSawWindow) })
			default:
			}
		}
		fixture.child.sess.jobManager.mu.Unlock()
		go func() {
			select {
			case <-recheckSawWindow:
				releaseOnce.Do(func() { close(releaseWindow) })
			case <-time.After(30 * time.Second):
			}
		}()
		requireDrainReturnHandoffMergesSteering(t, fixture)
	})
}

func requireDrainReturnHandoffMergesSteering(t *testing.T, fixture *ownedJobDrainFixture) {
	t.Helper()
	type handoffResult struct {
		finalizing bool
		running    bool
		resume     sendMessageResult
		plain      sendMessageResult
		second     sendMessageResult
		queue      []SteeringEntry
		pending    int
	}
	handoffDone := make(chan handoffResult, 1)
	var handoffOnce sync.Once
	fixture.drainClock.onDrainStop = func() {
		handoffOnce.Do(func() {
			fixture.child.mu.Lock()
			finalizing := fixture.child.finalizing
			running := fixture.child.running
			fixture.child.mu.Unlock()
			runtime := delegateRuntime{owner: fixture.parent}
			resume := runtime.send(context.Background(), fixture.result.DelegateID, "resume during drain return", 0).result
			plain := runtime.send(context.Background(), fixture.result.DelegateID, "plain send during drain return", 0).result
			second := runtime.send(context.Background(), fixture.result.DelegateID, "second send during drain return", 0).result
			handoffDone <- handoffResult{
				finalizing: finalizing,
				running:    running,
				resume:     resume,
				plain:      plain,
				second:     second,
				queue:      fixture.child.sess.SteeringQueueSnapshot(),
				pending:    fixture.child.sess.peekNotifications(),
			}
		})
	}

	fixture.env.releaseJob()
	var got handoffResult
	select {
	case got = <-handoffDone:
	case <-time.After(30 * time.Second):
		t.Fatal("subagent did not reach the drain-return handoff")
	}
	if !got.running || !got.finalizing {
		t.Fatalf("drain-return state = running %v finalizing %v, want running finalization gate", got.running, got.finalizing)
	}
	if got.resume.Err != nil || got.resume.Action != "steered" {
		t.Fatalf("first stable send during drain return = %+v, want durable steer", got.resume)
	}
	if got.plain.Err != nil || got.plain.Action != "steered" {
		t.Fatalf("plain delegate_send during drain return = %+v, want durable steer", got.plain)
	}
	if got.second.Err != nil || got.second.Action != "steered" {
		t.Fatalf("second delegate_send during drain return = %+v, want durable steer", got.second)
	}
	if len(got.queue) != 0 {
		t.Fatalf("steering queue after drain-return sends = %+v, want empty", got.queue)
	}
	if got.pending != 0 {
		t.Fatalf("notifications during drain-return sends = %d, want none", got.pending)
	}

	select {
	case <-fixture.runDone:
	case <-time.After(30 * time.Second):
		t.Fatal("delegate did not publish terminal state after drain return")
	}
	waitForOwnedJobDrainGeneration(t, fixture.child, fixture.shellHandled, "drain-return continuation")
	requests := fixture.adapter.Requests()
	resumeSeen := len(requests) >= 3 && requestsContain(requests[2:3], "resume during drain return")
	plainSeen := len(requests) >= 3 && requestsContain(requests[2:3], "plain send during drain return")
	secondSeen := len(requests) >= 3 && requestsContain(requests[2:3], "second send during drain return")
	if len(requests) != 3 || !resumeSeen || !plainSeen || !secondSeen {
		t.Fatalf("drain-return stable steering requests = count %d resume %t plain %t second %t, want one continuation containing all accepted sends", len(requests), resumeSeen, plainSeen, secondSeen)
	}
	// The continuation consumed the owned shell's completion attention its
	// requests carried, so no attention generation follows to show the
	// model that completion again (#3725).
	requireChildAttentionSettled(t, fixture.child, fixture.adapter.Requests, 3)
}

func TestDelegateControllerBeginModelRequestBindsPendingEntriesOnce(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	for _, message := range []string{"first", "second"} {
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", message); err != nil {
			t.Fatalf("Steer(%q): %v", message, err)
		}
	}

	history, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	if got := []string{history[0].Text(), history[1].Text()}; !reflect.DeepEqual(got, []string{parentMessageAttribution + "first", parentMessageAttribution + "second"}) {
		t.Fatalf("bound history = %#v", got)
	}
	c.mu.Lock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		c.mu.Unlock()
		t.Fatalf("pending steers after bind = %#v", got)
	}
	c.mu.Unlock()
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("second BeginModelRequest: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		t.Fatalf("already-bound steers re-entered pending state: %#v", got)
	}
}

func TestDelegateControllerBoundSteeringRequiresReport(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	attachDelegateSteerRuntime(t, c, lease.delegateID, afero.NewMemMapFs())
	c.mu.Lock()
	evidence := c.live[lease.delegateID].binding.evidence
	c.mu.Unlock()
	if evidence == nil {
		t.Fatal("CommitStart retained no generation evidence")
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "inspect this"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("complete model request: %v", err)
	}
	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot: %v", err)
	}
	if snapshot.requirement != children.ReportRequired {
		t.Fatalf("bound steering requirement = %v, want report-required", snapshot.requirement)
	}
	c.mu.Lock()
	retained := c.live[lease.delegateID].binding.evidence
	c.mu.Unlock()
	if retained != evidence {
		t.Fatalf("bound steering replaced generation evidence: before=%p after=%p", evidence, retained)
	}
}

func TestDelegateControllerBoundSteeringLegacyBindingWithoutEvidenceDoesNotPanic(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunningWithoutEvidence(t, c, "dlg_target", "")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "legacy steering"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	history, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("complete legacy model request: %v", err)
	}
	if len(history) != 1 || history[0].Text() != parentMessageAttribution+"legacy steering" {
		t.Fatalf("legacy bound history = %#v, want projected steering", history)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live[lease.delegateID].binding.evidence != nil {
		t.Fatal("legacy model binding synthesized production completion evidence")
	}
	if len(c.live[lease.delegateID].pendingSteers) != 0 {
		t.Fatalf("legacy bound steering remained pending: %#v", c.live[lease.delegateID].pendingSteers)
	}
}

func TestDelegateControllerBeginModelRequestProjectsInFlightSteersAfterResponseOnce(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	initial := schema.NewTurn(schema.TurnUserInput, llm.User("initial"))
	initial.StableTurnID = "turn_initial"
	runtime.recordTurn(initial, initial)
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("initial BeginModelRequest: %v", err)
	}

	requestInFlight := make(chan struct{})
	releaseResponse := make(chan struct{})
	responseRecorded := make(chan struct{})
	go func() {
		close(requestInFlight)
		<-releaseResponse
		response := schema.NewTurn(schema.TurnAssistant, llm.Assistant("in-flight response"))
		response.StableTurnID = "turn_response"
		runtime.recordTurn(response, response)
		close(responseRecorded)
	}()
	<-requestInFlight

	for _, message := range []string{"first steer", "second steer"} {
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", message); err != nil {
			t.Fatalf("Steer(%q): %v", message, err)
		}
	}
	close(releaseResponse)
	<-responseRecorded

	raw := runtime.delegateModelHistorySnapshot()
	if len(raw) != 4 {
		t.Fatalf("durable chronological history length = %d, want 4: %#v", len(raw), raw)
	}
	if got := []schema.TurnKind{raw[0].Kind, raw[1].Kind, raw[2].Kind, raw[3].Kind}; !reflect.DeepEqual(got, []schema.TurnKind{
		schema.TurnUserInput,
		schema.TurnSteering,
		schema.TurnSteering,
		schema.TurnAssistant,
	}) {
		t.Fatalf("durable chronological history kinds = %#v", got)
	}
	steerIDs := []string{raw[1].StableTurnID, raw[2].StableTurnID}
	if steerIDs[0] == "" || steerIDs[1] == "" || steerIDs[0] == steerIDs[1] {
		t.Fatalf("durable steer IDs = %#v, want distinct stable IDs", steerIDs)
	}

	request, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next BeginModelRequest: %v", err)
	}
	got := make([]string, len(request))
	for i := range request {
		got[i] = request[i].Text()
	}
	want := []string{"initial", "in-flight response", parentMessageAttribution + "first steer", parentMessageAttribution + "second steer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("next request history = %#v, want %#v", got, want)
	}
	for _, steer := range want[2:] {
		count := 0
		for _, message := range got {
			if message == steer {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("next request contains %q %d times, want exactly once", steer, count)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if pending := c.live["dlg_target"].pendingSteers; len(pending) != 0 {
		t.Fatalf("bound in-flight steers remain pending: %#v", pending)
	}
}
