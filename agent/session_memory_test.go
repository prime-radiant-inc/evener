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
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/memorypages"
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

func TestMemoryContextProjection(t *testing.T) {
	t.Parallel()
	root, history := t.TempDir(), t.TempDir()
	const opaque = "opaque-projection-76"
	memorySeedPage(t, root, "memory", "fact.md", opaque)
	s := newSession(t, withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root}), withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("complete") }))
	if _, err := s.ProcessInput(context.Background(), "opaque-input-77", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	w, entries, err := transcript.OpenWriterForSession(transcriptPath(s.stateDir, s.id), s.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	seen := false
	for i, entry := range entries {
		if entry.Turn.Kind != schema.TurnMemoryContext {
			continue
		}
		seen = true
		if entry.Turn.Message.Role != llm.RoleUser || !entry.Turn.Message.Content[0].Machinery {
			t.Fatalf("source=%+v", entry.Turn.Message)
		}
		items, _ := apptranscript.ProjectTurnParts("memory-turn", i, entry.Turn, apptranscript.NewToolCallRegistry(), nil, nil)
		t.Run("app", func(t *testing.T) {
			if len(items) != 1 || items[0].Type != "systemMessage" || items[0].ID != fmt.Sprintf("item_memory_context_%d", i) || !strings.Contains(items[0].Text, opaque) {
				t.Fatalf("projection=%+v", items)
			}
		})
		t.Run("CLI", func(t *testing.T) {
			cli := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
			if !strings.Contains(cli, fmt.Sprintf("## Turn %d — Memory context", i)) {
				t.Fatal("CLI lost memory context display identity")
			}
			full := i
			exact := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{ExpandTurn: &full})
			if !strings.Contains(exact, opaque) {
				t.Fatal("CLI exact expansion lost persisted memory data")
			}
		})
	}
	if !seen {
		t.Fatal("no persisted memory context")
	}
}

// memoryScopeSections decodes a memory-context message and returns its
// sections for scope; ok is false when text is not a memory-context message.
func memoryScopeSections(text, scope string) (sections []apptranscript.MemoryContextSection, ok bool) {
	all, ok := apptranscript.ParseMemoryContext(text)
	for _, section := range all {
		if section.Scope == scope {
			sections = append(sections, section)
		}
	}
	return sections, ok
}

// memoryIndexSectionOf returns scope's index observation in a memory-context
// message, if it has one.
func memoryIndexSectionOf(text, scope string) (apptranscript.MemoryContextDisplay, bool) {
	sections, _ := memoryScopeSections(text, scope)
	for _, section := range sections {
		if section.Index != nil {
			return *section.Index, true
		}
	}
	return apptranscript.MemoryContextDisplay{}, false
}

// Decode only core framing and quoted opaque data, never use steering prose as
// an oracle. Change and page sections are skipped: this returns the latest
// full index observation of scope.
func memoryRequestIndex(t *testing.T, req llm.Request, scope string) (string, string, bool) {
	t.Helper()
	var latest *apptranscript.MemoryContextDisplay
	for _, msg := range req.Messages {
		section, ok := memoryIndexSectionOf(msg.Text(), scope)
		if !ok {
			continue
		}
		if msg.Role != llm.RoleUser {
			t.Fatalf("scope %s role=%s", scope, msg.Role)
		}
		latest = &section
	}
	if latest == nil {
		return "", "", false
	}
	return latest.State, latest.Content, latest.Truncated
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

func TestMemoryScopeRootRecovery(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			root := t.TempDir()
			dirs := map[string]string{"personal": "memory", "project": "projects/fixture-project/memory"}
			paths := map[string]string{
				"personal": memorySeedPage(t, root, dirs["personal"], "fact.md", "opaque-personal-before-701"),
				"project":  memorySeedPage(t, root, dirs["project"], "fact.md", "opaque-project-before-702"),
			}
			other := "personal"
			if scope == other {
				other = "project"
			}
			wantState, wantBody := "current", memoryExpectedIndex(t, root, dirs[scope])
			wantRead := "opaque-" + scope + "-before-701"
			if scope == "project" {
				wantRead = "opaque-project-before-702"
			}
			healthy := memoryExpectedIndex(t, root, dirs[other])
			step := func(req llm.Request) llm.Response {
				state, body, _ := memoryRequestIndex(t, req, scope)
				t.Logf("%s state=%s body=%q want=%s %q", scope, state, body, wantState, wantBody)
				if state != wantState || body != wantBody {
					t.Fatalf("restored scope not visible: state=%s body=%q want=%s %q", state, body, wantState, wantBody)
				}
				state, body, _ = memoryRequestIndex(t, req, other)
				if state != "current" || body != healthy {
					t.Fatalf("healthy scope=%s %q", state, body)
				}
				return agenttest.FinalResponse("ordinary work completed")
			}
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}), withSteps(append(slices.Repeat([]func(llm.Request) llm.Response{step}, 4), func(req llm.Request) llm.Response {
				step(req)
				return memoryCallResponse("memory_read", map[string]any{"scope": scope, "file_path": "fact.md"})
			}, func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "memory_read", wantRead)
				return agenttest.FinalResponse("restored native read completed")
			})...))
			run := func() {
				t.Helper()
				if _, err := s.ProcessInput(context.Background(), "opaque-recovery-input-703", nil); err != nil {
					t.Fatal(err)
				}
			}
			run()
			path := paths[scope]
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "missing", ""
			run()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			wantRead = "opaque-recovered-704"
			if err := os.WriteFile(path, []byte(wantRead), 0o600); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "current", memoryExpectedIndex(t, root, dirs[scope])
			run()
			result, err := s.execMemoryRead(context.Background(), s.env, map[string]any{"scope": scope, "file_path": "fact.md"})
			if err != nil || !strings.Contains(fmt.Sprint(result), wantRead) {
				t.Fatalf("native recovered read=%v err=%v", result, err)
			}
			outside := t.TempDir()
			outsidePage := filepath.Join(outside, "fact.md")
			if err := os.WriteFile(outsidePage, []byte("opaque-outside-705"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, remove := range []string{path, filepath.Dir(path)} {
				if err := os.Remove(remove); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "unavailable", ""
			run()
			for _, name := range []string{"memory_read", "memory_write", "memory_delete"} {
				args := map[string]any{"scope": scope, "file_path": "fact.md"}
				if name == "memory_write" {
					args["when"], args["content"] = "w", "bad"
				}
				if res := memoryExec(t, s, name, args); !res.IsError {
					t.Fatalf("symlink replacement accepted %s", name)
				}
			}
			if got, err := os.ReadFile(outsidePage); err != nil || string(got) != "opaque-outside-705" {
				t.Fatalf("outside bytes=%q err=%v", got, err)
			}
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			wantRead = "opaque-after-symlink-706"
			if err := os.WriteFile(path, []byte(wantRead), 0o600); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "current", memoryExpectedIndex(t, root, dirs[scope])
			run()
		})
	}
}

func TestMemoryScopeRootRecoveryDeleteLease(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-delete-713")
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
	env, err := s.openMemoryEnvironment("personal")
	if err != nil {
		t.Fatal(err)
	}
	if result := memoryExec(t, s, "memory_delete", map[string]any{"scope": "personal", "file_path": "fact.md"}); result.IsError {
		t.Fatal(result.Output)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("deleted file remains: %v", err)
	}
	s.Close()
	if !reflect.ValueOf(env).Elem().FieldByName("sbfs").IsNil() {
		t.Fatal("native delete did not drain its environment lease")
	}
	s.memoryMu.Lock()
	remaining := len(s.memoryEnvUsers)
	s.memoryMu.Unlock()
	if remaining != 0 {
		t.Fatalf("native delete left lease entries=%d", remaining)
	}
}

func TestMemoryScopeRootRecoveryRetirement(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"read", "index_read"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			path := memorySeedPage(t, root, "memory", "fact.md", "opaque-admitted-old-711")
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var armed atomic.Bool
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
				if scope == "personal" && op == operation && armed.CompareAndSwap(true, false) {
					close(started)
					<-release
				}
				return nil
			}}}))
			old, err := s.openMemoryEnvironment("personal")
			if err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			type observation struct {
				body string
				err  error
			}
			done := make(chan observation, 1)
			go func() {
				if operation == "index_read" {
					p := s.readMemoryIndex("personal")
					if p.Status != "current" {
						done <- observation{err: fmt.Errorf("index status=%s", p.Status)}
						return
					}
					done <- observation{body: p.Content}
					return
				}
				result, err := s.execMemoryRead(context.Background(), s.env, map[string]any{"scope": "personal", "file_path": "fact.md"})
				done <- observation{body: fmt.Sprint(result), err: err}
			}()
			<-started
			if err := os.Rename(filepath.Dir(path), filepath.Dir(path)+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("opaque-replacement-712"), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := s.execMemoryRead(context.Background(), s.env, map[string]any{"scope": "personal", "file_path": "fact.md"})
			if err != nil || !strings.Contains(fmt.Sprint(result), "opaque-replacement-712") {
				t.Fatalf("replacement read=%v err=%v", result, err)
			}
			closed := make(chan struct{})
			go func() { s.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				unblock()
				<-closed
				t.Fatal("Close waited for admitted memory operation")
			}
			unblock()
			observed := <-done
			if observed.err != nil || !strings.Contains(observed.body, "opaque-admitted-old-711") || strings.Contains(observed.body, "opaque-replacement-712") {
				t.Fatalf("admitted operation lost original authority: %+v", observed)
			}
			if !reflect.ValueOf(old).Elem().FieldByName("sbfs").IsNil() {
				t.Fatal("replaced environment was not retired after its last admitted operation")
			}
			s.memoryMu.Lock()
			remaining := len(s.memoryEnvUsers) + len(s.memoryRoots) + len(s.memoryEnvs) + len(s.memoryIndexReaders)
			s.memoryMu.Unlock()
			if remaining != 0 {
				t.Fatalf("memory lifetime entries after drain=%d", remaining)
			}
		})
	}
}

func TestMemoryContextTransitions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-first-18")
	memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-project-19")
	var fault atomic.Bool
	wantState, wantBody := "current", memoryExpectedIndex(t, root, "memory")
	wantProjectState, wantProjectBody := "current", memoryExpectedIndex(t, root, "projects/fixture-project/memory")
	step := func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != wantState || body != wantBody {
			t.Fatalf("personal state=%s body=%q want=%s %q", state, body, wantState, wantBody)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != wantProjectState || body != wantProjectBody {
			t.Fatalf("project state=%s body=%q want=%s %q", state, body, wantProjectState, wantProjectBody)
		}
		return agenttest.FinalResponse("ordinary result")
	}
	steps := make([]func(llm.Request) llm.Response, 9)
	for i := range steps {
		steps[i] = step
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, MemoryProjectID: "fixture-project", testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
		if scope == "personal" && op == "index_read" && fault.Load() {
			return os.ErrPermission
		}
		return nil
	}}}), withSteps(steps...))
	run := func(want int) {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "opaque-input", nil); err != nil {
			t.Fatal(err)
		}
		if got := memoryContextCount(s); got != want {
			t.Fatalf("memory turns=%d want=%d", got, want)
		}
	}
	run(1)
	run(1)
	// Both scopes' indexes arrive in one message. Another session's page
	// changes, an emptied page included, arrive as change sections; the
	// latest full index observation stays the first one.
	if err := os.WriteFile(path, []byte("opaque-second-28"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(2)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run(3)
	wantState, wantBody = "missing", ""
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run(4)
	wantState = "unavailable"
	fault.Store(true)
	run(5)
	fault.Store(false)
	if err := os.WriteFile(path, []byte("opaque-recovered-38"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantState, wantBody = "current", memoryExpectedIndex(t, root, "memory")
	run(6)
	// Revocation happens on the owner loop between requests, never in a worker.
	s.cfg.MemoryProjectID = ""
	// Not asserted here: keeps the prompt consistent with the revoked binding.
	refreshModelFacingCaches(s)
	wantProjectState, wantProjectBody = "revoked", ""
	run(7)
	s.reg.Remove("memory_read")
	// Not asserted here: keeps tool definitions and prompt consistent with the revoked tool.
	refreshModelFacingCaches(s)
	wantState, wantBody = "revoked", ""
	run(8)
	s.Close()
	writer, entries, err := transcript.OpenWriterForSession(transcriptPath(s.stateDir, s.id), s.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	contexts, original := 0, false
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnMemoryContext {
			contexts++
			original = original || strings.Contains(entry.Turn.Message.Text(), "opaque-first-18")
		}
	}
	if contexts != 8 || !original {
		t.Fatalf("durable contexts=%d original preserved=%t", contexts, original)
	}
}

func TestMemoryContextLifecycle(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-before-fold-48")
	memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-project-fold-49")
	// Topic/log are real fixture files whose opaque bytes must not be preloaded:
	// the index carries their names and log.md's description, never their bodies.
	pages := map[string]string{"topic": "opaque-not-preloaded-406", "log.md": "---\ndescription: opaque-log-description\n---\nopaque-not-preloaded-406"}
	for name, body := range pages {
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wantPersonal, wantProject := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, "projects/fixture-project/memory")
	s := newScriptedSummaryCompactSession(t, "memory-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-fold-58")}
	}, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: "fixture-project"}))
	assertIndexes := func(req llm.Request) llm.Response {
		for _, msg := range req.Messages {
			if strings.Contains(msg.Text(), "opaque-not-preloaded-406") {
				t.Fatal("topic/log preloaded")
			}
		}
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != wantPersonal {
			t.Fatalf("root index=%s %q", state, body)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != "current" || body != wantProject {
			t.Fatalf("root project index=%s %q", state, body)
		}
		return agenttest.FinalResponse("root observed indexes")
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(assertIndexes, 2)...))
	if _, err := s.ProcessInput(context.Background(), "startup", nil); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-old-68"), llm.User("opaque-old-68"))
	}
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.history) >= 14 {
		t.Fatal("history did not fold")
	}
	if _, err := s.ProcessInput(context.Background(), "after fold", nil); err != nil {
		t.Fatal(err)
	}
	if memoryContextCount(s) != 1 {
		t.Fatalf("post-fold contexts=%d, want both indexes in one", memoryContextCount(s))
	}
	s.Close()
	if err := os.WriteFile(path, []byte("opaque-restored-78"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantRestored := memoryExpectedIndex(t, root, "memory")
	meta, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != wantRestored {
			t.Fatalf("restored state=%s body=%q", state, body)
		}
		return agenttest.FinalResponse("restored result")
	}))
	if _, err := r.ProcessInput(context.Background(), "resume", nil); err != nil {
		t.Fatal(err)
	}
	r.Close()
	meta, err = schema.LoadSessionMeta(history, r.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fact.md", "topic", "log.md"} {
		if err := os.Remove(filepath.Join(filepath.Dir(path), name)); err != nil {
			t.Fatal(err)
		}
	}
	r2, err := RestoreSessionFromMetaWithConfig(r.client, r.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	r2.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "missing" || body != "" {
			t.Fatalf("restore after deletion state=%s body=%q", state, body)
		}
		return agenttest.FinalResponse("missing index observed")
	}))
	if _, err := r2.ProcessInput(context.Background(), "resume missing", nil); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryContextLifecycleDelegate(t *testing.T) {
	t.Parallel()
	workspace, project := memoryGitFixture(t)
	root, history := t.TempDir(), t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-child-start-401")
	memorySeedPage(t, root, filepath.Join("projects", project.ID, "memory"), "fact.md", "opaque-child-project-402")
	want, wantProject := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, filepath.Join("projects", project.ID, "memory"))
	step := func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != want {
			t.Fatalf("child personal=%s %q want=%q", state, body, want)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != "current" || body != wantProject {
			t.Fatalf("child project=%s %q", state, body)
		}
		return agenttest.FinalResponse("child observed indexes")
	}
	s := newScriptedSummaryCompactSession(t, "memory-child-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-child-summary-403")}
	}, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project, MaxSubagentDepth: 2, AcquireSessionOwnership: func(string) error { return nil }, testOnly: testConfig{disableDelegateIdleRelease: true}}))
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(step, 2)...))
	res := s.createDelegate(context.Background(), delegateArgs{Task: "fixture enabled child", AgentType: "explorer", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	child := memoryWaitChild(t, s, res.ChildSessionID)
	for range 12 {
		child.sess.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-child-old-404"), llm.User("opaque-child-old-404"))
	}
	if err := child.sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(child.sess.history) >= 14 {
		t.Fatal("child history did not fold")
	}
	if _, err := child.sess.ProcessInput(context.Background(), "after child fold", nil); err != nil {
		t.Fatal(err)
	}
	if memoryContextCount(child.sess) != 1 {
		t.Fatalf("child post-fold contexts=%d, want both indexes in one", memoryContextCount(child.sess))
	}
	if !child.sess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("child did not retire")
	}
	oldSession := child.sess
	if err := os.WriteFile(path, []byte("opaque-child-cold-405"), 0o600); err != nil {
		t.Fatal(err)
	}
	want = memoryExpectedIndex(t, root, "memory")
	s.client.Register(newFakeAdapter("openai", step))
	sent := (delegateRuntime{owner: s}).send(context.Background(), res.DelegateID, "cold child recall", 0).result
	if sent.Err != nil {
		t.Fatal(sent.Err)
	}
	cold := memoryWaitChild(t, s, res.ChildSessionID)
	if cold.sess == oldSession {
		t.Fatal("child reused retired runtime")
	}
}

func TestMemoryContextForkInvalidation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "changed", "read-revoked"} {
		t.Run(mode, func(t *testing.T) {
			workspace, project := memoryGitFixture(t)
			root, history := t.TempDir(), t.TempDir()
			dirs := map[string]string{"personal": "memory", "project": filepath.Join("projects", project.ID, "memory")}
			paths := []string{
				memorySeedPage(t, root, dirs["personal"], "fact.md", "opaque-parent-personal-601"),
				memorySeedPage(t, root, dirs["project"], "fact.md", "opaque-parent-project-602"),
			}
			requests := make(chan llm.Request, 2)
			step := func(req llm.Request) llm.Response {
				requests <- req
				return agenttest.FinalResponse("fixture completed")
			}
			var indexReads atomic.Int32
			s := newSession(t, withDir(workspace), withConfig(SessionConfig{
				StateDir: history, MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project,
				MaxSubagentDepth: 2, AcquireSessionOwnership: func(string) error { return nil },
				testOnly: testConfig{disableDelegateIdleRelease: true, memoryBeforeIO: func(_, op string) error {
					if op == "index_read" {
						indexReads.Add(1)
					}
					return nil
				}},
			}), withSteps(slices.Repeat([]func(llm.Request) llm.Response{step}, 2)...))
			if _, err := s.ProcessInput(context.Background(), "parent observes indexes", nil); err != nil {
				t.Fatal(err)
			}
			parentReq := <-requests
			var original string
			for _, msg := range parentReq.Messages {
				_, personal := memoryIndexSectionOf(msg.Text(), "personal")
				_, project := memoryIndexSectionOf(msg.Text(), "project")
				if personal && project {
					original = msg.Text()
				}
			}
			if original == "" {
				t.Fatal("parent did not observe both indexes in one message")
			}
			parentBefore, err := os.ReadFile(transcriptPath(s.stateDir, s.id))
			if err != nil {
				t.Fatal(err)
			}
			wantState, wantBody := "missing", map[string]string{}
			switch mode {
			case "missing":
				for _, path := range paths {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			case "changed":
				wantState = "current"
				for _, path := range paths {
					if err := os.WriteFile(path, []byte("opaque-forked-change-603"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				for scope, dir := range dirs {
					wantBody[scope] = memoryExpectedIndex(t, root, dir)
				}
			case "read-revoked":
				wantState = "revoked"
				s.reg.Remove("memory_read")
			}
			readsBeforeFork := indexReads.Load()
			res := s.createDelegate(context.Background(), delegateArgs{Task: "forked memory fixture", AgentType: "explorer", ForkContext: true, DelegationAllowance: new(0)})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			child := memoryWaitChild(t, s, res.ChildSessionID)
			var childReq llm.Request
			select {
			case childReq = <-requests:
			default:
				t.Fatal("forked child did not reach the model request")
			}
			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(child.sess.stateDir, child.sess.id), "")
			if err != nil {
				t.Fatal(err)
			}
			var observations []string
			for _, msg := range childReq.Messages {
				if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
					observations = append(observations, msg.Text())
				}
			}
			if len(observations) != 2 || observations[0] != original {
				t.Fatalf("forked child carries %d memory contexts, want the inherited one unchanged and one current", len(observations))
			}
			for _, scope := range []string{"personal", "project"} {
				state, body, _ := memoryRequestIndex(t, childReq, scope)
				if state != wantState || body != wantBody[scope] {
					t.Errorf("forked %s latest=%s %q want=%s %q", scope, state, body, wantState, wantBody[scope])
				}
			}
			var recorded []string
			for _, entry := range data.Entries {
				if entry.Turn.Kind == schema.TurnMemoryContext {
					recorded = append(recorded, entry.Turn.Message.Text())
				}
			}
			if !slices.Equal(recorded, observations) {
				t.Error("child transcript did not preserve the inherited observation and append its current state")
			}
			if mode == "read-revoked" && (child.sess.reg.Get("memory_read") != nil || indexReads.Load() != readsBeforeFork) {
				t.Error("forked child regained revoked memory_read or performed index I/O")
			}
			parentAfter, err := os.ReadFile(transcriptPath(s.stateDir, s.id))
			if err != nil || !bytes.HasPrefix(parentAfter, parentBefore) {
				t.Fatalf("parent transcript prefix changed: %v", err)
			}
		})
	}
}

func TestMemoryStorageWaitAndRecovery(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"setup", "index_read"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			memorySeedPage(t, root, "memory", "fact.md", "opaque-stalled-98")
			memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-healthy-99")
			wantStalled, wantHealthy := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, "projects/fixture-project/memory")
			clk := agenttest.NewFakeClock()
			started, release := make(chan struct{}), make(chan struct{})
			healthyStarted := make(chan struct{}, 1)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var reads atomic.Int32
			var indexReads atomic.Int32
			cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project", clock: clk, testOnly: testConfig{memoryRealBudget: true, memoryBeforeIO: func(scope, op string) error {
				if scope == "project" && op == "index_read" {
					healthyStarted <- struct{}{}
				}
				if scope == "personal" && op == "index_read" {
					indexReads.Add(1)
				}
				if scope == "personal" && op == operation && reads.Add(1) == 1 {
					close(started)
					<-release
				}
				return nil
			}}}
			want := "unavailable"
			step := func(req llm.Request) llm.Response {
				state, body, _ := memoryRequestIndex(t, req, "personal")
				if state != want || (want == "unavailable" && body != "") || (want == "current" && body != wantStalled) {
					t.Errorf("personal state=%s body=%q want=%s", state, body, want)
				}
				_, healthy, _ := memoryRequestIndex(t, req, "project")
				if healthy != wantHealthy {
					t.Errorf("healthy=%q", healthy)
				}
				return agenttest.FinalResponse("ordinary work finished")
			}
			s := newSession(t, withConfig(cfg), withSteps(slices.Repeat([]func(llm.Request) llm.Response{step}, 4)...))
			for i := range 3 {
				done := make(chan error, 1)
				go func() { _, err := s.ProcessInput(context.Background(), "continue", nil); done <- err }()
				if i == 0 {
					<-started
				}
				<-healthyStarted
				s.memoryMu.Lock()
				healthyFlight := s.memoryFlightOf("project")
				s.memoryMu.Unlock()
				<-healthyFlight.Done
				armed := make(chan struct{})
				go func() { clk.BlockUntil(1); close(armed) }()
				select {
				case <-armed:
				case <-time.After(3 * time.Second):
					unblock()
					<-done
					t.Fatal("refresh never armed finite wait")
				}
				clk.Advance(250 * time.Millisecond)
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					unblock()
					<-done
					t.Fatal("ordinary request froze")
				}
				if reads.Load() != 1 {
					t.Fatalf("overlapping %s reads=%d", operation, reads.Load())
				}
			}
			// The completion barrier is the actual flight, not the pre-read hook.
			s.memoryMu.Lock()
			flight := s.memoryFlightOf("personal")
			s.memoryMu.Unlock()
			unblock()
			<-flight.Done
			// The late read completed, so recovery publishes it rather than
			// reading again.
			want = "current"
			if _, err := s.ProcessInput(context.Background(), "recover", nil); err != nil {
				t.Fatal(err)
			}
			if indexReads.Load() != 1 {
				t.Fatalf("recovery index reads=%d, want the late read published without another", indexReads.Load())
			}
		})
	}
}

func TestMemoryStorageSharedWaitAndClose(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"shared-deadline", "cancel", "close-setup", "close-index_read"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			memorySeedPage(t, root, "memory", "fact.md", "opaque-held-personal-501")
			memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-held-project-502")
			wantPersonal, wantProject := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, "projects/fixture-project/memory")
			clk := agenttest.NewFakeClock()
			started := make(chan string, 2)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			operation := "index_read"
			if mode == "close-setup" {
				operation = "setup"
			}
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project", clock: clk, testOnly: testConfig{memoryRealBudget: true, memoryBeforeIO: func(scope, op string) error {
				if op == operation {
					started <- scope
					<-release
				}
				return nil
			}}}))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { s.maybeAppendMemoryContext(ctx, true); close(done) }()
			<-started
			<-started
			s.memoryMu.Lock()
			personal, project := s.memoryFlightOf("personal"), s.memoryFlightOf("project")
			var heldEnvs []*execenv.LocalExecutionEnvironment
			if mode == "close-index_read" {
				for _, env := range s.memoryEnvs {
					heldEnvs = append(heldEnvs, env)
					t.Cleanup(env.Cleanup)
				}
			}
			s.memoryMu.Unlock()
			switch mode {
			case "shared-deadline":
				clk.Advance(250 * time.Millisecond)
			case "cancel":
				cancel()
			default:
				closed := make(chan struct{})
				go func() { s.Close(); close(closed) }()
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					unblock()
					<-closed
					t.Fatal("Close waited for filesystem read")
				}
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				unblock()
				<-done
				t.Fatal("boundary exceeded shared budget")
			}
			want := 1
			if strings.HasPrefix(mode, "close-") {
				want = 0
			}
			if got := memoryContextCount(s); got != want {
				t.Fatalf("contexts=%d want=%d", got, want)
			}
			unblock()
			<-personal.Done
			<-project.Done
			if got := memoryContextCount(s); got != want {
				t.Fatalf("worker appended late context=%d", got)
			}
			if strings.HasPrefix(mode, "close-") {
				s.memoryMu.Lock()
				remaining := len(s.memoryEnvs) + len(s.memoryEnvFlights) + len(s.memoryIndexReaders)
				s.memoryMu.Unlock()
				if remaining != 0 {
					t.Fatalf("late environment leaked=%d", remaining)
				}
			}
			if mode == "close-index_read" {
				if personal.Projection.Status != "current" || personal.Projection.Content != wantPersonal || project.Projection.Status != "current" || project.Projection.Content != wantProject {
					t.Fatal("Close interrupted an admitted read instead of leaving it responsible for retirement")
				}
				if len(heldEnvs) != 2 {
					t.Fatalf("paused reader environments=%d want=2", len(heldEnvs))
				}
				for _, env := range heldEnvs {
					// After Close and both completion barriers, no operation can
					// mutate this layer. Inspect the real cache without adding an
					// execenv API or mistaking an empty session map for retirement.
					if !reflect.ValueOf(env).Elem().FieldByName("sbfs").IsNil() {
						t.Errorf("late reader left a confined layer cached for %s", env.WorkingDirectory())
					}
				}
			}
		})
	}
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

// memoryExpectedIndex is the rendered index of the scope directory dir,
// relative to the state root, as the session would project it, read straight
// from disk.
func memoryExpectedIndex(t *testing.T, root, dir string) string {
	t.Helper()
	content, _, _ := memorypages.ProjectIndex(memoryListedPages(t, root, dir), memorypages.ProjectionCap)
	return content
}

// memoryListedPages lists the pages of the scope directory dir, relative to
// the state root, straight from disk.
func memoryListedPages(t *testing.T, root, dir string) []memorypages.Page {
	t.Helper()
	env, err := execenv.NewConfinedFileEnvironment(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	pages, err := memorypages.ListPagesCtx(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return pages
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
			for range 12 {
				s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-historical-37"), llm.User("opaque-historical-37"))
			}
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

func TestMemoryIndexProjection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	wiki := filepath.Join(root, "memory")
	if err := os.MkdirAll(wiki, 0o700); err != nil {
		t.Fatal(err)
	}
	// The shown page sorts first; the long page's line does not fit the
	// projection, so none of its bytes may appear, even cut.
	shown := memorySeedPage(t, root, "memory", "a.md", "opaque-shown-48")
	long := memorySeedPage(t, root, "memory", "b.md", strings.Repeat("x", 8184)+"opaque-"+"三"+"opaque-cut-49")
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}), withSteps(func(req llm.Request) llm.Response {
		found := 0
		for _, msg := range req.Messages {
			if _, ok := memoryIndexSectionOf(msg.Text(), "personal"); ok {
				found++
				if msg.Role != llm.RoleUser || !utf8.ValidString(msg.Text()) {
					t.Fatalf("invalid projection=%+v", msg)
				}
				if !strings.Contains(msg.Text(), "opaque-shown-48") || strings.Contains(msg.Text(), "opaque-cut-49") || strings.Contains(msg.Text(), "三") {
					t.Fatal("index byte boundary not honored")
				}
			}
		}
		if found != 1 {
			t.Fatalf("personal contexts=%d", found)
		}
		return agenttest.FinalResponse("seen")
	}))
	if _, err := s.ProcessInput(context.Background(), "continue", nil); err != nil {
		t.Fatal(err)
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	count := func() int {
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
	if n := count(); n != 1 {
		t.Fatalf("unchanged contexts=%d", n)
	}
	// Emptying a known page is a content change, delivered as a change
	// block; a scope with no pages is still projected as missing.
	if err := os.WriteFile(shown, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	if n := count(); n != 2 {
		t.Fatalf("empty transition contexts=%d", n)
	}
	for _, path := range []string{shown, long} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	if n := count(); n != 3 {
		t.Fatalf("missing transition contexts=%d", n)
	}
}

// Catches classifying setup/pre-read ENOENT as an absent index and hiding recovery.
func TestMemoryAutomaticSetupRecovery(t *testing.T) {
	t.Parallel()
	for _, failingScope := range []string{"personal", "project"} {
		for _, operation := range []string{"setup", "index_read", "missing_index"} {
			t.Run(failingScope+"/"+operation, func(t *testing.T) {
				root := t.TempDir()
				dirs := map[string]string{"personal": "memory", "project": "projects/fixture-project/memory"}
				descriptions := map[string]string{"personal": "opaque-personal-retry-47", "project": "opaque-project-retry-93"}
				bodies := map[string]string{}
				for scope, dir := range dirs {
					if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
						t.Fatal(err)
					}
					if scope != failingScope || operation != "missing_index" {
						memorySeedPage(t, root, dir, "fact.md", descriptions[scope])
						bodies[scope] = memoryExpectedIndex(t, root, dir)
					}
				}
				fault := true
				cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}
				cfg.testOnly.memoryBeforeIO = func(scope, op string) error {
					if fault && scope == failingScope && op == operation {
						return fmt.Errorf("fixture %s fault: %w", op, os.ErrNotExist)
					}
					return nil
				}
				assertRequest := func(req llm.Request, wantState string) llm.Response {
					t.Helper()
					for _, scope := range []string{"personal", "project"} {
						gotState, got, _ := memoryRequestIndex(t, req, scope)
						state, body := "current", bodies[scope]
						if scope == failingScope {
							state = wantState
							if state != "current" {
								body = ""
							}
						}
						if gotState != state || got != body {
							t.Fatalf("%s latest index=(%q, %q), want (%q, %q)", scope, gotState, got, state, body)
						}
					}
					return agenttest.FinalResponse("seen")
				}
				initialState := "unavailable"
				if operation == "missing_index" {
					initialState = ""
				}
				steps := []func(llm.Request) llm.Response{
					func(req llm.Request) llm.Response { return assertRequest(req, initialState) },
					func(req llm.Request) llm.Response { return assertRequest(req, "current") },
				}
				if operation == "index_read" {
					// Historical current data must not remain the latest claim during a new fault.
					steps = append(steps,
						func(req llm.Request) llm.Response { return assertRequest(req, "unavailable") },
						func(req llm.Request) llm.Response { return assertRequest(req, "current") },
					)
				}
				s := newSession(t, withConfig(cfg), withSteps(steps...))
				if _, err := s.ProcessInput(context.Background(), "read indexes", nil); err != nil {
					t.Fatal(err)
				}
				if operation == "missing_index" {
					if _, err := os.Stat(filepath.Join(root, dirs[failingScope], "MEMORY.md")); !os.IsNotExist(err) {
						t.Fatalf("automatic index creation: %v", err)
					}
					memorySeedPage(t, root, dirs[failingScope], "fact.md", descriptions[failingScope])
					bodies[failingScope] = memoryExpectedIndex(t, root, dirs[failingScope])
				}
				fault = false
				if _, err := s.ProcessInput(context.Background(), "retry indexes", nil); err != nil {
					t.Fatal(err)
				}
				if operation == "index_read" {
					fault = true
					if _, err := s.ProcessInput(context.Background(), "read during new fault", nil); err != nil {
						t.Fatal(err)
					}
					fault = false
					if _, err := s.ProcessInput(context.Background(), "retry again", nil); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestMemorySetupRecoveryAndScopeIsolation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fail := true
	cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}
	cfg.testOnly.memoryBeforeIO = func(scope, operation string) error {
		if fail && scope == "project" && operation == "setup" {
			return errors.New("fixture fault")
		}
		return nil
	}
	s := newSession(t, withConfig(cfg))
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "data", "when": "w", "content": "opaque-project-89"}); !res.IsError {
		t.Fatal("fault not surfaced")
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "data", "when": "w", "content": "opaque-personal-23"}); res.IsError {
		t.Fatal(res.Output)
	}
	fail = false
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "data", "when": "w", "content": "opaque-project-89"}); res.IsError {
		t.Fatal(res.Output)
	}
	other := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "other-project"}))
	if res := memoryExec(t, other, "memory_read", map[string]any{"scope": "project", "file_path": "data"}); !res.IsError {
		t.Fatal("project binding crossed")
	}
	if res := memoryExec(t, other, "memory_read", map[string]any{"scope": "personal", "file_path": "data"}); res.IsError || !strings.Contains(res.Output, "opaque-personal-23") {
		t.Fatalf("personal=%+v", res)
	}
	personalOnly := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
	if res := memoryExec(t, personalOnly, "memory_read", map[string]any{"scope": "personal", "file_path": "data"}); res.IsError {
		t.Fatal(res.Output)
	}
	if res := memoryExec(t, personalOnly, "memory_read", map[string]any{"scope": "project", "file_path": "data"}); !res.IsError {
		t.Fatal("unbound project accepted")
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
