package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func memoryRequireResult(t *testing.T, req llm.Request, name, sentinel string) {
	t.Helper()
	var result *llm.ToolResultData
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			if part.ToolResult != nil {
				result = part.ToolResult
			}
		}
	}
	if result == nil || result.Name != name || result.IsError || !strings.Contains(fmt.Sprint(result.Content), sentinel) {
		t.Fatalf("result=%+v want=%s data=%q", result, name, sentinel)
	}
}

func memoryContextCount(s *Session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, turn := range s.history {
		if turn.Kind == schema.TurnMemoryContext {
			n++
		}
	}
	return n
}

func memoryCallResponse(name string, args map[string]any) llm.Response {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: "memory-test", Type: "function", Name: name, Arguments: raw})
}

// Catches dropped persisted opt-out/project binding and accidental host-root persistence.
func TestMemoryConfigRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{DisableMemory: true, MemoryProjectID: "fixture-project", MemoryStateRoot: t.TempDir()}
	raw, err := json.Marshal(cfg.toSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), cfg.MemoryStateRoot) {
		t.Fatal("runtime root persisted")
	}
	var saved schema.ConfigSnapshot
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	got := configFromSnapshot(saved)
	if !got.DisableMemory || got.MemoryProjectID != "fixture-project" || got.MemoryStateRoot != "" {
		t.Fatalf("disable=%t project=%q root=%q", got.DisableMemory, got.MemoryProjectID, got.MemoryStateRoot)
	}
	// Decode an old snapshot into a fresh value, as the real loader does.
	saved = schema.ConfigSnapshot{}
	if err := json.Unmarshal([]byte(`{}`), &saved); err != nil {
		t.Fatal(err)
	}
	old := configFromSnapshot(saved)
	if old.DisableMemory || old.MemoryProjectID != "" || old.MemoryStateRoot != "" {
		t.Fatalf("old binding=%+v", old)
	}
}

// A fixed update stamp keeps the index line stable across file writes.
func memorySeedPage(t *testing.T, root, dir, name, description string) string {
	t.Helper()
	path := filepath.Join(root, dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "---\ndescription: " + description + "\nupdated: 2026-10-01\n---\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeMemoryPage(t *testing.T, root, name, body string) string {
	t.Helper()
	path := filepath.Join(root, "memory", name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// seedMemoryIndexBaseline seeds a personal fact page whose stable description
// gives the scope a current index baseline.
func seedMemoryIndexBaseline(t *testing.T, root string) {
	t.Helper()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
}

// appendMemoryCompactionTurns appends enough turns for compaction to fold the
// history; marker is the opaque user text carried by each physical turn.
func appendMemoryCompactionTurns(s *Session, marker string) {
	for range 12 {
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User(marker), llm.User(marker))
	}
}

func memoryGitFixture(t *testing.T) (string, identifier.Project) {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace.txt"), []byte("opaque-workspace-29"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "workspace.txt"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	project, err := identifier.ResolveProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, project
}

func memoryWaitChild(t *testing.T, parent *Session, id string) *subagent {
	t.Helper()
	child := parent.subagents.get(id)
	if child == nil {
		t.Fatalf("actual child %s not constructed", id)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	return child
}

// Catches lost runtime binding on descriptor construction, delegate writes, late disabled
// overrides, restored children regaining live-parent revoked capabilities, and a
// tree saved before project memory leaving its children unbound once the parent
// adopts a binding on resume.
func TestMemoryDelegateRestore(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disabled-parent", "child-disabled", "project-adopted", "project-unresolved", "project-different", "tool-ceiling", "worktree-binding"} {
		t.Run(mode, func(t *testing.T) {
			workspace, project := memoryGitFixture(t)
			host, history := t.TempDir(), t.TempDir()
			memorySeedPage(t, host, "memory", "fact.md", "opaque-personal-72")
			memorySeedPage(t, host, filepath.Join("projects", project.ID, "memory"), "fact.md", "opaque-project-44")
			memorySeedPage(t, host, filepath.Join("projects", "different-project", "memory"), "fact.md", "opaque-different-53")
			var accesses, projectAccesses atomic.Int32
			testCfg := testConfig{sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true, memoryBeforeIO: func(scope, operation string) error {
				accesses.Add(1)
				if scope == "project" {
					projectAccesses.Add(1)
				}
				return nil
			}}
			s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: host, MemoryProjectID: project.ID, Project: project, MaxSubagentDepth: 2,
				AcquireSessionOwnership: func(string) error { return nil }, testOnly: testCfg}), withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("child finished") }))
			args := delegateArgs{Task: "fixture read-only child", AgentType: "explorer", DelegationAllowance: new(0)}
			if mode == "worktree-binding" {
				args.Isolation = "worktree"
			}
			result := s.createDelegate(context.Background(), args)
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			child := memoryWaitChild(t, s, result.ChildSessionID)
			if child.sess.cfg.MemoryStateRoot != host || child.sess.cfg.MemoryProjectID != project.ID {
				t.Fatalf("fresh child binding root=%q project=%q", child.sess.cfg.MemoryStateRoot, child.sess.cfg.MemoryProjectID)
			}
			if mode == "worktree-binding" && child.sess.currentEnv().WorkingDirectory() == workspace {
				t.Fatal("worktree delegate was not isolated")
			}
			// A delegate never writes memory; the stored file stands in for
			// memory its parent saved, which must survive every restore below.
			if res := memoryExec(t, child.sess, "memory_write", map[string]any{"scope": "project", "file_path": "child.txt", "when": "w", "content": "opaque-child-57"}); !res.IsError {
				t.Fatal("delegate wrote memory")
			}
			if err := os.WriteFile(filepath.Join(host, "projects", project.ID, "memory", "child.txt"), []byte("opaque-child-57"), 0o600); err != nil {
				t.Fatal(err)
			}
			if res := memoryExec(t, child.sess, "write_file", map[string]any{"file_path": "workspace.txt", "content": "bad"}); !res.IsError {
				t.Fatal("read-only role regained workspace tool")
			}
			if _, err := child.sess.currentEnv().WriteFile("workspace.txt", "bad"); err == nil {
				t.Fatal("memory widened workspace policy")
			}
			outside := filepath.Join(host, "projects", project.ID, "outside.md")
			if err := os.WriteFile(outside, []byte("opaque-outside-61"), 0o600); err != nil {
				t.Fatal(err)
			}
			if res := memoryExec(t, child.sess, "memory_read", map[string]any{"scope": "project", "file_path": "../outside.md"}); !res.IsError {
				t.Fatal("child memory escape permitted")
			}
			if mode == "worktree-binding" {
				// Root close deliberately disposes clean lanes. Fixture-owned dirty
				// work makes this lane retainable so the cold restore is meaningful.
				if err := os.WriteFile(filepath.Join(child.sess.currentEnv().WorkingDirectory(), "retained.txt"), []byte("opaque-retain-83"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if !child.sess.releaseIdleRuntimeAfterFinalize() {
				t.Fatal("actual idle child did not retire")
			}
			childMeta, err := schema.LoadSessionMeta(history, result.ChildSessionID)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "child-disabled":
				childMeta.Config.DisableMemory = true
			case "project-adopted":
				childMeta.Config.MemoryProjectID = ""
			}
			if err := schema.SaveSessionMeta(history, childMeta); err != nil {
				t.Fatal(err)
			}
			s.Close()
			meta, err := schema.LoadSessionMeta(history, s.id)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "project-adopted":
				meta.Config.MemoryProjectID = ""
			case "project-unresolved":
				// An unbound parent whose home cannot bind stays unbound, so its
				// child drops the binding it saved.
				meta.Config.MemoryProjectID = ""
				meta.EnvInfo.WorkingDir = "."
			case "project-different":
				meta.Config.MemoryProjectID = "different-project"
			}
			if err := schema.SaveSessionMeta(history, meta); err != nil {
				t.Fatal(err)
			}
			accesses.Store(0)
			projectAccesses.Store(0)
			r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: host, DisableMemory: mode == "disabled-parent", Project: project, AcquireSessionOwnership: func(string) error { return nil }, testOnly: testCfg})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if mode == "tool-ceiling" {
				r.reg.Remove("memory_write")
				r.reg.Remove("memory_read")
				refreshModelFacingCaches(r)
			}
			// project-adopted also spawns a fresh child, which takes the second step.
			finished := func(llm.Request) llm.Response { return agenttest.FinalResponse("restored child finished") }
			r.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(finished, 2)...))
			accesses.Store(0)
			projectAccesses.Store(0)
			send := (delegateRuntime{owner: r}).send(context.Background(), result.DelegateID, "restore older child", 0).result
			if send.Err != nil {
				t.Fatalf("actual idle restore: %+v", send)
			}
			restored := memoryWaitChild(t, r, result.ChildSessionID)
			if restored.sess == child.sess {
				t.Fatal("reused old runtime instead of cold restore")
			}
			if restored.sess.cfg.MemoryStateRoot != host {
				t.Fatalf("cold child root=%q", restored.sess.cfg.MemoryStateRoot)
			}
			switch mode {
			case "disabled-parent", "child-disabled":
				if !restored.sess.cfg.DisableMemory {
					t.Fatal("cold restore re-enabled disabled child")
				}
				if res := memoryExec(t, restored.sess, "memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"}); !res.IsError {
					t.Fatal("disabled child dispatch")
				}
				if accesses.Load() != 0 {
					t.Fatalf("disabled child native accesses=%d", accesses.Load())
				}
			case "project-adopted":
				if r.cfg.MemoryProjectID != project.ID || restored.sess.cfg.MemoryProjectID != project.ID {
					t.Fatalf("adopted parent=%q cold child=%q want %q", r.cfg.MemoryProjectID, restored.sess.cfg.MemoryProjectID, project.ID)
				}
				if res := memoryExec(t, restored.sess, "memory_read", map[string]any{"scope": "project", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-project-44") {
					t.Fatalf("cold child project read=%+v", res)
				}
				fresh := r.createDelegate(context.Background(), delegateArgs{Task: "fixture fresh child", AgentType: "explorer", DelegationAllowance: new(0)})
				if fresh.Err != nil {
					t.Fatal(fresh.Err)
				}
				if got := memoryWaitChild(t, r, fresh.ChildSessionID).sess.cfg.MemoryProjectID; got != project.ID {
					t.Fatalf("fresh child of adopted parent=%q want %q", got, project.ID)
				}
			case "project-different":
				// The child's own saved binding gives way to its parent's.
				if restored.sess.cfg.MemoryProjectID != "different-project" {
					t.Fatalf("cold child project=%q want the parent's", restored.sess.cfg.MemoryProjectID)
				}
				if res := memoryExec(t, restored.sess, "memory_read", map[string]any{"scope": "project", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-different-53") {
					t.Fatalf("cold child parent-project read=%+v", res)
				}
			case "project-unresolved":
				if r.cfg.MemoryProjectID != "" {
					t.Fatalf("parent with an unresolvable home bound %q", r.cfg.MemoryProjectID)
				}
				if restored.sess.cfg.MemoryProjectID != "" {
					t.Fatalf("cold child recovered project=%q", restored.sess.cfg.MemoryProjectID)
				}
				if res := memoryExec(t, restored.sess, "memory_read", map[string]any{"scope": "project", "file_path": "fact.md"}); !res.IsError {
					t.Fatal("revoked project dispatched")
				}
				if projectAccesses.Load() != 0 {
					t.Fatalf("old project native accesses=%d", projectAccesses.Load())
				}
				if res := memoryExec(t, restored.sess, "memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-personal-72") {
					t.Fatalf("healthy personal read=%+v", res)
				}
			case "tool-ceiling":
				for _, name := range []string{"memory_read", "memory_write"} {
					if restored.sess.reg.Get(name) != nil {
						t.Fatalf("restored child regained %s", name)
					}
				}
				if accesses.Load() != 0 {
					t.Fatalf("read ceiling allowed automatic native accesses=%d", accesses.Load())
				}
			case "worktree-binding":
				if restored.sess.cfg.MemoryProjectID != project.ID || restored.sess.currentEnv().WorkingDirectory() != child.sess.currentEnv().WorkingDirectory() {
					t.Fatalf("worktree restore identity=%q cwd=%q", restored.sess.cfg.MemoryProjectID, restored.sess.currentEnv().WorkingDirectory())
				}
			}
			bytes, err := os.ReadFile(filepath.Join(host, "projects", project.ID, "memory", "child.txt"))
			if err != nil || string(bytes) != "opaque-child-57" {
				t.Fatalf("stored child memory changed=%q err=%v", bytes, err)
			}
		})
	}
}

func TestMemoryDelegateFreshCeilings(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disabled", "parent-read-revoked", "explicit-role"} {
		t.Run(mode, func(t *testing.T) {
			workspace, project := memoryGitFixture(t)
			var calls atomic.Int32
			s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: project.ID, DisableMemory: mode == "disabled", Project: project, testOnly: testConfig{sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true, memoryBeforeIO: func(string, string) error { calls.Add(1); return nil }}}), withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("child finished") }))
			if mode == "parent-read-revoked" {
				for _, name := range nativeMemoryToolNames {
					s.reg.Remove(name)
				}
				refreshModelFacingCaches(s)
			}
			agentType := "explorer"
			if mode == "explicit-role" {
				s.pluginAgents["fixture:readonly"] = plugin.Agent{Name: "readonly", PluginName: "fixture", Model: "inherit", Tools: []string{"read_file"}}
				agentType = "fixture:readonly"
			}
			res := s.createDelegate(context.Background(), delegateArgs{Task: "fixture child", AgentType: agentType, DelegationAllowance: new(0)})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			child := memoryWaitChild(t, s, res.ChildSessionID)
			for _, name := range nativeMemoryToolNames {
				if child.sess.reg.Get(name) != nil {
					t.Fatalf("%s fresh child regained %s", mode, name)
				}
			}
			if calls.Load() != 0 {
				t.Fatalf("%s native accesses=%d", mode, calls.Load())
			}
		})
	}
}

// A delegate reports what it learned to the session that started it, which
// decides what to save: whatever its role grants, a delegate can read and
// search the scopes it inherits but never write, edit or delete a page, is
// never told to save, and never migrates a hand-written index. Its parent keeps
// every memory tool.
func TestMemoryDelegatesReadButNeverSave(t *testing.T) {
	t.Parallel()
	assertReadOnly := func(t *testing.T, child *Session) {
		t.Helper()
		defs := child.ToolDefinitions()
		for _, name := range memorySaveToolNames {
			if child.reg.Get(name) != nil || hasToolDef(defs, name) {
				t.Errorf("delegate has %s", name)
			}
		}
		for _, name := range []string{"memory_read", "memory_search"} {
			if child.reg.Get(name) == nil || !hasToolDef(defs, name) {
				t.Errorf("delegate lost %s", name)
			}
		}
		data, _ := child.buildPromptData(child.currentEnv())
		if !data.MemoryRead || data.MemorySaves || !data.IsSubagent {
			t.Errorf("delegate MemoryRead=%t MemorySaves=%t IsSubagent=%t, want delegate read guidance without save instructions", data.MemoryRead, data.MemorySaves, data.IsSubagent)
		}
	}
	for _, agentType := range []string{"explorer", "default"} {
		t.Run(agentType, func(t *testing.T) {
			t.Parallel()
			workspace, project := memoryGitFixture(t)
			root := t.TempDir()
			const legacy = "- [Cents](cents.md) — opaque-legacy-description\n"
			memorySeedPage(t, root, "memory", "fact.md", "opaque-delegate-fact-91")
			writeMemoryPage(t, root, "MEMORY.md", legacy)
			writeMemoryPage(t, root, "cents.md", "# Cents\n")
			long := "# Long\n" + strings.Repeat("opaque-long-line-93\n", 300)
			writeMemoryPage(t, root, "long.md", long)
			var childTools []llm.ToolDefinition
			s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project, testOnly: testConfig{sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}}), withSteps(func(req llm.Request) llm.Response {
				childTools = req.Tools
				return agenttest.FinalResponse("child finished")
			}))
			res := s.createDelegate(context.Background(), delegateArgs{Task: "fixture child", AgentType: agentType, DelegationAllowance: new(0)})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			child := memoryWaitChild(t, s, res.ChildSessionID)
			assertReadOnly(t, child.sess)
			if child.sess.cfg.MemoryProjectID != project.ID {
				t.Errorf("delegate project=%q, want the parent's %q", child.sess.cfg.MemoryProjectID, project.ID)
			}
			if len(childTools) == 0 {
				t.Fatal("delegate made no model request")
			}
			for _, def := range childTools {
				if slices.Contains(memorySaveToolNames, def.Name) {
					t.Errorf("delegate's model request offers saving through %s", def.Name)
				}
			}
			scope := filepath.Join(root, "memory")
			if raw, err := os.ReadFile(filepath.Join(scope, "MEMORY.md")); err != nil || string(raw) != legacy {
				t.Errorf("delegate migrated MEMORY.md=%q, %v", raw, err)
			}
			if raw, err := os.ReadFile(filepath.Join(scope, "cents.md")); err != nil || string(raw) != "# Cents\n" {
				t.Errorf("delegate migrated cents.md=%q, %v", raw, err)
			}
			for _, name := range nativeMemoryToolNames {
				if s.reg.Get(name) == nil {
					t.Errorf("parent lost %s", name)
				}
			}
			// The gardening skill fixes a long page with the save tools, so
			// only the parent's long-page note points at it.
			for _, tc := range []struct {
				who       string
				sess      *Session
				withSkill bool
			}{{"parent", s, true}, {"delegate", child.sess, false}} {
				res := memoryExec(t, tc.sess, "memory_read", map[string]any{"scope": "personal", "file_path": "long.md"})
				if res.IsError || !strings.HasSuffix(res.Output, memoryPageSizeNote(len(long), tc.withSkill)) {
					t.Errorf("%s long-page read ends %q, want the note with withSkill=%t", tc.who, res.Output[max(0, len(res.Output)-120):], tc.withSkill)
				}
			}
		})
	}
	// A bare resume of a delegate carries no spawn parent; the persisted
	// subagent flag alone keeps it read-only.
	t.Run("bare-resume", func(t *testing.T) {
		t.Parallel()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		meta := schema.SessionMeta{
			// Unpersisted sessions of one process share a state root, and each
			// removes its own work dir when it closes.
			ID:         identifier.MustNewSessionID(),
			ProfileID:  "openai",
			Model:      "gpt-5.2",
			IsSubagent: true,
			Config:     (SessionConfig{}).toSnapshot(),
		}
		restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{MemoryStateRoot: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()
		assertReadOnly(t, restored)
	})
}

// A stable delegate's persisted tool ceiling never names a save tool, so its
// descriptor and job status report only what the delegate can call.
func TestDelegateToolNameCeilingOmitsSaveTools(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
	for _, policy := range []struct {
		name     string
		allTools bool
		allowed  []string
	}{{"all-tools", true, nil}, {"listed", false, nativeMemoryToolNames}} {
		role := &plugin.Agent{AllTools: policy.allTools, Tools: policy.allowed}
		grant := newSubagentToolGrant(role, false, "", s.reg.RegisteredNames(), s.reg, s.resultToolName())
		ceiling := grant.ceiling(nil, nil)
		for _, name := range memorySaveToolNames {
			if slices.Contains(ceiling, name) {
				t.Errorf("%s ceiling names %s: %v", policy.name, name, ceiling)
			}
		}
		for _, name := range memoryReadToolNames {
			if !slices.Contains(ceiling, name) {
				t.Errorf("%s ceiling lacks %s: %v", policy.name, name, ceiling)
			}
		}
	}
}

// The parent's delegation guidance lists a role's tools; it never lists a save
// tool, because no delegate can call one.
func TestMemoryDelegateToolSummaryOmitsSaveTools(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MaxSubagentDepth: 2}))
	for _, agentType := range []string{"explorer", "default"} {
		toolNames := s.defaultToolNamesForAgent(s.pluginAgents[agentType])
		for _, name := range memorySaveToolNames {
			if slices.Contains(toolNames, name) {
				t.Errorf("%s tool names list %s: %v", agentType, name, toolNames)
			}
		}
		for _, name := range memoryReadToolNames {
			if !slices.Contains(toolNames, name) {
				t.Errorf("%s tool names lack %s: %v", agentType, name, toolNames)
			}
		}
	}
}

func TestMemoryDisableProfilePlaceholders(t *testing.T) {
	t.Parallel()
	for _, cfg := range []SessionConfig{{}, {MemoryStateRoot: t.TempDir(), DisableMemory: true}} {
		s := newSession(t, withDir(t.TempDir()), withConfig(cfg))
		// Exercise the same profile-definition registry path used by initialization,
		// including an unwired definition whose name is reserved for native memory.
		reg, err := toolcatalog.NewProfileToolRegistryForDefs([]llm.ToolDefinition{tool.MemoryDefinition(tool.DefReadFile(), "memory_read"), {Name: "memory_future", Description: "fixture placeholder", Parameters: map[string]any{"type": "object"}}})
		if err != nil {
			t.Fatal(err)
		}
		s.reg = reg
		s.filterUnavailableMemoryTools()
		if len(s.reg.RegisteredNames()) != 0 {
			t.Fatalf("unavailable profile placeholders=%v", s.reg.RegisteredNames())
		}
	}
}

func TestMemoryBindingSeparation(t *testing.T) {
	t.Parallel()
	workspaceA, projectA := memoryGitFixture(t)
	workspaceB, projectB := memoryGitFixture(t)
	if projectA.ID == projectB.ID {
		t.Fatal("distinct fixture repositories have same identity")
	}
	hostA, hostB := t.TempDir(), t.TempDir()
	for _, tc := range []struct{ workspace, host, id, body string }{{workspaceA, hostA, projectA.ID, "opaque-project-a-33"}, {workspaceB, hostA, projectB.ID, "opaque-project-b-45"}, {workspaceA, hostB, projectA.ID, "opaque-host-b-66"}} {
		s := newSession(t, withDir(tc.workspace), withConfig(SessionConfig{MemoryStateRoot: tc.host, MemoryProjectID: tc.id}))
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "fact.md", "when": "w", "content": tc.body}); res.IsError {
			t.Fatal(res.Output)
		}
		// A real command using another cwd cannot rebind the session's memory.
		if _, err := s.currentEnv().ExecCommand(context.Background(), "pwd", 1000, workspaceB, nil); err != nil {
			t.Fatal(err)
		}
		if s.cfg.MemoryProjectID != tc.id {
			t.Fatal("command cwd rebound memory")
		}
	}
	for _, tc := range []struct{ workspace, host, id, want string }{{workspaceA, hostA, projectA.ID, "opaque-project-a-33"}, {workspaceB, hostA, projectB.ID, "opaque-project-b-45"}, {workspaceA, hostB, projectA.ID, "opaque-host-b-66"}} {
		s := newSession(t, withDir(tc.workspace), withConfig(SessionConfig{MemoryStateRoot: tc.host, MemoryProjectID: tc.id}))
		if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "project", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, tc.want) {
			t.Fatalf("separate binding read=%+v want=%q", res, tc.want)
		}
	}
}

func TestMemoryDelegateFrozenBinding(t *testing.T) {
	t.Parallel()
	// The child takes its parent's binding whatever it froze, including none
	// (frozen before project memory) and one the parent no longer has.
	for _, tc := range []struct {
		frozen string
		parent SessionConfig
	}{
		{"saved", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "saved", DisableMemory: true}},
		{"saved", SessionConfig{MemoryStateRoot: t.TempDir()}},
		{"saved", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "different"}},
		{"", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "adopted"}},
	} {
		got := subagentConfigFromFrozenDescriptor(schema.ConfigSnapshot{MemoryProjectID: tc.frozen}, tc.parent)
		if got.MemoryStateRoot != tc.parent.MemoryStateRoot || got.DisableMemory != tc.parent.DisableMemory || got.MemoryProjectID != tc.parent.MemoryProjectID {
			t.Fatalf("frozen %q: root=%q disabled=%t project=%q", tc.frozen, got.MemoryStateRoot, got.DisableMemory, got.MemoryProjectID)
		}
	}
}

// Catches automatic context bypassing the effective memory_read role capability.
func TestMemoryDelegateReadCeilingNoIO(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	memorySeedPage(t, host, "memory", "fact.md", "opaque-unread-86")
	var calls atomic.Int32
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: host, spawn: spawnConfig{deniedToolNames: []string{"memory_read"}}, testOnly: testConfig{memoryBeforeIO: func(string, string) error { calls.Add(1); return nil }}}), withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ordinary work") }))
	if _, err := s.ProcessInput(context.Background(), "ordinary input", nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("read ceiling native accesses=%d", calls.Load())
	}
	// Removing read does not remove an independently allowed memory write.
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "allowed.txt", "when": "w", "content": "opaque-write-75"}); res.IsError {
		t.Fatal(res.Output)
	}
}

// Observes the existing real filesystem boundary, not just tool advertisement.
func TestMemoryDisableNoIO(t *testing.T) {
	t.Parallel()
	host, workspace := t.TempDir(), t.TempDir()
	decoy := memorySeedPage(t, host, "memory", "fact.md", "opaque-decoy-68")
	if err := os.Chmod(decoy, 0); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	cfg := SessionConfig{MemoryStateRoot: host, MemoryProjectID: "fixture-project", DisableMemory: true, StateDir: t.TempDir(), testOnly: testConfig{memoryBeforeIO: func(string, string) error { calls.Add(1); return errors.New("unexpected native filesystem access") }}}
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(func(req llm.Request) llm.Response {
		for _, def := range req.Tools {
			if strings.HasPrefix(def.Name, "memory_") {
				t.Fatalf("disabled advertised %s", def.Name)
			}
		}
		for _, msg := range req.Messages {
			if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
				t.Fatal("disabled projected index")
			}
		}
		return agenttest.FinalResponse("ordinary work")
	}))
	if res := memoryExec(t, s, "write_file", map[string]any{"file_path": "ordinary.txt", "content": "opaque-ordinary-24"}); res.IsError {
		t.Fatal(res.Output)
	}
	if _, err := s.SetHumanNote("fixture-note-op", "opaque-note-91"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "ordinary input", nil); err != nil {
		t.Fatal(err)
	}
	if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"}); !res.IsError {
		t.Fatal("disabled native dispatch accepted")
	}
	if _, err := s.openMemoryEnvironment("personal"); err == nil {
		t.Fatal("disabled environment accepted")
	}
	if calls.Load() != 0 {
		t.Fatalf("native accesses=%d", calls.Load())
	}
	if bytes, err := os.ReadFile(filepath.Join(workspace, "ordinary.txt")); err != nil || string(bytes) != "opaque-ordinary-24" {
		t.Fatalf("ordinary bytes=%q err=%v", bytes, err)
	}
	if _, err := os.Stat(filepath.Join(host, "projects")); !os.IsNotExist(err) {
		t.Fatalf("disabled project setup=%v", err)
	}
}

// Catches re-enabling persisted opt-out, late override, and lost files/history on compaction.
func TestMemoryDisableResumeAndCompaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		saved, override bool
	}{
		{"saved-omitted", true, false}, {"enabled-disable", false, true}, {"saved-false", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			path := memorySeedPage(t, root, "memory", "fact.md", "opaque-surviving-61")
			seeded, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s := newScriptedSummaryCompactSession(t, "memory-summary", func(llm.Request) llm.Response {
				return llm.Response{Message: llm.Assistant("## Progress\nopaque-summary-53")}
			}, withDir(workspace), withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "saved-project", DisableMemory: tc.saved, StateDir: history}))
			appendMemoryCompactionTurns(s, "opaque-historical-37")
			s.maybeAppendMemoryContext(context.Background(), true)
			s.Close()
			meta, err := schema.LoadSessionMeta(history, s.id)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
				StateDir: history, MemoryStateRoot: root, DisableMemory: tc.override,
				testOnly: testConfig{memoryBeforeIO: func(string, string) error { calls.Add(1); return nil }},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if !r.cfg.DisableMemory || r.cfg.MemoryStateRoot != root || r.cfg.MemoryProjectID != "saved-project" {
				t.Fatalf("restored disabled=%t root=%q project=%q", r.cfg.DisableMemory, r.cfg.MemoryStateRoot, r.cfg.MemoryProjectID)
			}
			if len(r.history) < 12 {
				t.Fatal("recorded history lost on disable")
			}
			if !tc.saved && tc.override {
				if err := r.maybeAppendEnvironmentContext(); err != nil {
					t.Fatalf("maybeAppendEnvironmentContext: %v", err)
				}
				block := lastTurnOfKind(t, r, schema.TurnEnvironment).Message.Text()
				if !strings.Contains(block, "removed tools:") || !strings.Contains(block, "removed skills: gardening-memory") {
					t.Fatalf("disabling memory on resume did not report removed tools and gardening-memory:\n%s", block)
				}
			}
			if err := r.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(r.history) >= 12 {
				t.Fatal("real compaction did not fold history")
			}
			r.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ordinary work") }))
			if _, err := r.ProcessInput(context.Background(), "ordinary input", nil); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 0 {
				t.Fatalf("disabled native accesses=%d", calls.Load())
			}
			if res := memoryExec(t, r, "memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"}); !res.IsError {
				t.Fatal("disabled dispatch allowed")
			}
			r.Close()
			saved, err := schema.LoadSessionMeta(history, r.id)
			if err != nil || !saved.Config.DisableMemory {
				t.Fatalf("effective disable not saved: %t err=%v", saved.Config.DisableMemory, err)
			}
			surviving, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(surviving, seeded) {
				t.Fatalf("surviving bytes=%q err=%v", surviving, err)
			}
			enabled := newSession(t, withDir(workspace), withConfig(SessionConfig{MemoryStateRoot: root}))
			if res := memoryExec(t, enabled, "memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-surviving-61") {
				t.Fatalf("another session read=%+v", res)
			}
			writer, entries, err := transcript.OpenWriterForSession(transcriptPath(history, r.id), r.id)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, entry := range entries {
				if strings.Contains(entry.Turn.Message.Text(), "opaque-historical-37") {
					found = true
				}
			}
			if !found {
				t.Fatal("original historical record erased")
			}
		})
	}
}

func TestLegacyBaselinelessRestoreWithDisableMemorySupersedesToolAndSkillInventory(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	_ = memorySeedPage(t, root, "memory", "fact.md", "opaque-legacy-88")

	client := llm.NewClient()
	adapter := newFakeAdapter("openai", repeatFinalResponse(16, "turn")...)
	client.Register(adapter)
	s := newSession(t, withClient(client), withDir(workspace), withConfig(SessionConfig{
		StateDir:        history,
		MemoryStateRoot: root,
		MemoryProjectID: "legacy-project",
		testOnly:        testConfig{skipGitSnapshot: true, noSyncJobStore: true, envProbes: fixedEnvProbes()},
	}))
	launchPrompt := s.cachedSystemPrompt
	if !strings.Contains(launchPrompt, "gardening-memory") || !strings.Contains(launchPrompt, "memory_write") {
		t.Fatalf("setup: expected launch prompt to mention gardening-memory and memory_write")
	}
	s.Close()

	// Plant the legacy pre-#6968 on-disk shape: saved launch prompt in header,
	// empty LaunchEnvBaseline and EnvContext.
	meta, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	meta.LaunchEnvBaseline = envctx.Snapshot{}
	meta.EnvContext = nil
	meta.EnvInfo.GitBranch = "main"
	if err := schema.SaveSessionMeta(history, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	r, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
		StateDir: history, MemoryStateRoot: root, DisableMemory: true, CommitProvenance: "off",
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true, envProbes: fixedEnvProbes()},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	if _, err := r.ProcessInput(context.Background(), "turn one", nil); err != nil {
		t.Fatalf("ProcessInput(turn one): %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 || reqs[0].Messages[0].Text() != launchPrompt {
		t.Fatalf("restored prompt mutated or unexpected request count %d", len(reqs))
	}
	envBlock := lastTurnOfKind(t, r, schema.TurnEnvironment).Message.Text()
	if strings.Contains(envBlock, "added tools:") || !strings.Contains(envBlock, "tools: ") || !strings.Contains(envBlock, "skills: ") || !strings.Contains(envBlock, "commit trailer: (disabled)") {
		t.Fatalf("expected authoritative tools:/skills: and commit trailer: (disabled):\n%s", envBlock)
	}
	for line := range strings.SplitSeq(envBlock, "\n") {
		if (strings.HasPrefix(line, "tools: ") && strings.Contains(line, "memory_write")) ||
			(strings.HasPrefix(line, "skills: ") && strings.Contains(line, "gardening-memory")) {
			t.Fatalf("disabled legacy restore still advertised memory tool or skill on %q:\n%s", line, envBlock)
		}
	}
	if _, err := r.ProcessInput(context.Background(), "turn two", nil); err != nil {
		t.Fatalf("ProcessInput(turn two): %v", err)
	}
	if got := countEnvironmentTurns(r); got != 1 {
		t.Fatalf("second turn re-emitted environment block: count=%d, want 1", got)
	}

	// Compaction folds away the first ENVIRONMENT turn; the post-compaction
	// block must still emit authoritative tools: and skills: inventory even
	// though s.launchEnvBaseline.GitBranch was populated from meta.EnvInfo.
	muteNoteElicitation(r)
	r.contextMgr.PreserveRecentTurns = 0
	if err := r.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := r.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("maybeAppendEnvironmentContext after compact: %v", err)
	}
	postCompactBlock := lastTurnOfKind(t, r, schema.TurnEnvironment).Message.Text()
	if strings.Contains(postCompactBlock, "added tools:") || !strings.Contains(postCompactBlock, "tools: ") || !strings.Contains(postCompactBlock, "skills: ") {
		t.Fatalf("post-compaction block lost authoritative tools:/skills: inventory:\n%s", postCompactBlock)
	}
	for line := range strings.SplitSeq(postCompactBlock, "\n") {
		if (strings.HasPrefix(line, "tools: ") && strings.Contains(line, "memory_write")) ||
			(strings.HasPrefix(line, "skills: ") && strings.Contains(line, "gardening-memory")) {
			t.Fatalf("post-compaction block advertised disabled memory tool or skill on %q:\n%s", line, postCompactBlock)
		}
	}
	r.Close()

	reloaded, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatalf("LoadSessionMeta(reloaded): %v", err)
	}
	r2, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workspace), reloaded, RestoreSessionConfig{
		StateDir: history, MemoryStateRoot: root, DisableMemory: true, CommitProvenance: "off",
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true, envProbes: fixedEnvProbes()},
	})
	if err != nil {
		t.Fatalf("second restore: %v", err)
	}
	defer r2.Close()
	if _, err := r2.ProcessInput(context.Background(), "turn three", nil); err != nil {
		t.Fatalf("ProcessInput(turn three): %v", err)
	}
	if got := countEnvironmentTurns(r2); got != 1 {
		t.Fatalf("second restore re-emitted authoritative inventory: count=%d, want 1", got)
	}
}

// Catches a delegate's parent binding lost to the restorer's authoritative
// metadata reload, which carries the binding the delegate saved.
func TestMemoryResumeBindingMetadataReload(t *testing.T) {
	t.Parallel()
	for _, parentID := range []string{"", "different-project"} {
		t.Run("parent-"+parentID, func(t *testing.T) {
			root, history := t.TempDir(), t.TempDir()
			memorySeedPage(t, root, "memory", "fact.md", "opaque-personal-89")
			memorySeedPage(t, root, "projects/saved-project/memory", "fact.md", "opaque-old-project-19")
			s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "saved-project", StateDir: history}))
			s.Close()
			meta, err := schema.LoadSessionMeta(history, s.id)
			if err != nil {
				t.Fatal(err)
			}
			var personal, project atomic.Int32
			r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
				StateDir: history, MemoryStateRoot: root, parentMemoryProjectID: parentID, spawn: spawnConfig{parentSessionID: "fixture-parent"},
				AcquireSessionOwnership: func(string) error { return nil },
				testOnly: testConfig{memoryBeforeIO: func(scope, operation string) error {
					if scope == "project" {
						project.Add(1)
					} else {
						personal.Add(1)
					}
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			r.maybeAppendMemoryContext(context.Background(), true)
			if r.cfg.MemoryProjectID != parentID || r.cfg.MemoryStateRoot != root {
				t.Fatalf("binding project=%q root=%q", r.cfg.MemoryProjectID, r.cfg.MemoryStateRoot)
			}
			if personal.Load() == 0 {
				t.Fatal("healthy personal scope not read")
			}
			if parentID == "" && project.Load() != 0 {
				t.Fatalf("revoked project accesses=%d", project.Load())
			}
		})
	}
}

// Catches home binding probing a home the resume environment's sandbox
// refused to re-root to.
func TestMemoryHomeBindingHonorsSandboxReroot(t *testing.T) {
	t.Parallel()
	home, project := memoryGitFixture(t)
	elsewhere, _ := memoryGitFixture(t)
	meta := schema.SessionMeta{EnvInfo: schema.EnvironmentInfo{WorkingDir: home}}
	if got := homeMemoryProjectID(execenv.NewLocalExecutionEnvironment(elsewhere), meta); got != project.ID {
		t.Fatalf("unsandboxed home binding=%q want %q", got, project.ID)
	}
	confined := execenv.NewLocalExecutionEnvironment(elsewhere)
	// An enforced policy that retains no re-root inputs is one
	// WithWorkingDirectory cannot re-anchor: the clone comes back refused.
	confined.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Backend: sandbox.BackendBwrap}
	if got := homeMemoryProjectID(confined, meta); got != "" {
		t.Fatalf("refused re-root still bound %q", got)
	}
}

// Catches a session saved without a project binding (before project memory
// shipped) staying personal-only after resume, binding the resume command's
// cwd instead of its own home, replacing a saved binding, binding while
// memory is off, binding a relative home against the process cwd, or a
// delegate resumed on its own binding itself from its home.
func TestMemoryResumeAdoptsProjectBinding(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unbound", "saved-binding", "disabled", "disabled-on-resume", "no-state-root", "relative-home", "delegate"} {
		t.Run(mode, func(t *testing.T) {
			home, project := memoryGitFixture(t)
			elsewhere, _ := memoryGitFixture(t)
			host, history := t.TempDir(), t.TempDir()
			memorySeedPage(t, host, filepath.Join("projects", project.ID, "memory"), "fact.md", "opaque-project-61")
			saved := ""
			if mode == "saved-binding" {
				saved = "saved-project"
			}
			s := newSession(t, withDir(home), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: host, MemoryProjectID: saved, DisableMemory: mode == "disabled"}))
			s.Close()
			meta, err := schema.LoadSessionMeta(history, s.id)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "relative-home":
				// A relative path names no home outside the process that wrote it.
				meta.EnvInfo.WorkingDir = "."
			case "delegate":
				meta.IsSubagent = true
			}
			// The restore reloads metadata from disk once it owns the session.
			if err := schema.SaveSessionMeta(history, meta); err != nil {
				t.Fatal(err)
			}
			root := host
			if mode == "no-state-root" {
				root = ""
			}
			// The resume runs from another project's checkout: the binding must
			// come from the session's own home, never from where it was resumed.
			r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(elsewhere), meta, RestoreSessionConfig{
				StateDir: history, MemoryStateRoot: root, DisableMemory: mode == "disabled-on-resume",
				AcquireSessionOwnership: func(string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"unbound": project.ID, "saved-binding": "saved-project"}[mode]
			if r.cfg.MemoryProjectID != want {
				t.Fatalf("resumed binding=%q want %q", r.cfg.MemoryProjectID, want)
			}
			if mode == "unbound" {
				if res := memoryExec(t, r, "memory_read", map[string]any{"scope": "project", "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-project-61") {
					t.Fatalf("adopted project read=%+v", res)
				}
			}
			r.Close()
			reloaded, err := schema.LoadSessionMeta(history, s.id)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.Config.MemoryProjectID != want {
				t.Fatalf("persisted binding=%q want %q", reloaded.Config.MemoryProjectID, want)
			}
		})
	}
}

func TestMemoryDisabledAndUnbound(t *testing.T) {
	t.Parallel()
	for _, cfg := range []SessionConfig{{}, {MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", DisableMemory: true}} {
		calls := 0
		cfg.testOnly.memoryBeforeIO = func(string, string) error { calls++; return nil }
		s := newSession(t, withConfig(cfg), withSteps(func(req llm.Request) llm.Response {
			for _, def := range req.Tools {
				if strings.HasPrefix(def.Name, "memory_") {
					t.Fatalf("advertised memory %s", def.Name)
				}
			}
			for _, msg := range req.Messages {
				if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
					t.Fatal("disabled context")
				}
			}
			return agenttest.FinalResponse("ordinary work")
		}))
		if _, err := s.ProcessInput(context.Background(), "continue", nil); err != nil {
			t.Fatal(err)
		}
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "data", "when": "w", "content": "bad"}); !res.IsError {
			t.Fatal("disabled dispatch accepted")
		}
		if _, err := s.openMemoryEnvironment("personal"); err == nil {
			t.Fatal("disabled environment accepted")
		}
		if calls != 0 {
			t.Fatalf("disabled I/O=%d", calls)
		}
		if cfg.MemoryStateRoot != "" {
			if _, err := os.Stat(filepath.Join(cfg.MemoryStateRoot, "memory")); !os.IsNotExist(err) {
				t.Fatalf("disabled setup=%v", err)
			}
		}
	}
}

func TestMemoryTeardownPreservesFiles(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"close", "without-workspace-cleanup", "retirement"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
			if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "data", "when": "w", "content": "opaque-surviving-67"}); res.IsError {
				t.Fatal(res.Output)
			}
			switch mode {
			case "close":
				s.Close()
			case "without-workspace-cleanup":
				s.close(context.Background(), closeOptions{})
			case "retirement":
				if err := s.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			s.memoryMu.Lock()
			remaining := len(s.memoryEnvs)
			s.memoryMu.Unlock()
			if remaining != 0 {
				t.Fatalf("environments=%d", remaining)
			}
			got, err := os.ReadFile(filepath.Join(root, "memory", "data"))
			if err != nil || string(got) != memoryWhenBlock+"opaque-surviving-67" {
				t.Fatalf("bytes=%q err=%v", got, err)
			}
			if _, err := s.openMemoryEnvironment("personal"); err == nil {
				t.Fatal("closed session reopened memory")
			}
		})
	}
}

// REAL git: prove the registered managed-worktree remove operation actually
// removes a linked checkout, not merely Evener's decision to request removal.
func TestMemoryPreservationWorktreeLifetime(t *testing.T) {
	t.Parallel()
	workspace, project := memoryGitFixture(t)
	root, history := t.TempDir(), t.TempDir()
	paths := []string{memorySeedPage(t, root, "memory", "fact.md", "opaque-lifetime-215"), memorySeedPage(t, root, filepath.Join("projects", project.ID, "memory"), "fact.md", "opaque-lifetime-215")}
	seeded, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project}))
	if res := memoryExec(t, s, "manage_worktree", map[string]any{"operation": "create", "name": "memory-lane"}); res.IsError {
		t.Fatal(res.Output)
	}
	lane := s.currentEnv().WorkingDirectory()
	if lane == workspace {
		t.Fatal("no linked checkout created")
	}
	if res := memoryExec(t, s, "manage_worktree", map[string]any{"operation": "remove", "name": "memory-lane", "delete_branch": true}); res.IsError {
		t.Fatal(res.Output)
	}
	if _, err := os.Stat(lane); !os.IsNotExist(err) {
		t.Fatalf("lane not removed err=%v", err)
	}
	if s.cfg.MemoryProjectID != project.ID {
		t.Fatal("worktree removal rebound project")
	}
	for _, scope := range []string{"personal", "project"} {
		if res := memoryExec(t, s, "memory_read", map[string]any{"scope": scope, "file_path": "fact.md"}); res.IsError || !strings.Contains(res.Output, "opaque-lifetime-215") {
			t.Fatalf("surviving read=%+v", res)
		}
	}
	s.Close()
	retired := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project}))
	retired.maybeAppendMemoryContext(context.Background(), true)
	if err := retired.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, seeded) {
			t.Fatalf("lifetime bytes=%q err=%v", got, err)
		}
	}
}
