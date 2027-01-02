package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestEditFile_MultiEditSessionEndToEnd(t *testing.T) {
	t.Parallel()
	initial := "alpha\nbeta\ngamma\ndelta\n"

	t.Run("disjoint edits apply atomically via Session", func(t *testing.T) {
		t.Parallel()
		subDir := t.TempDir()
		p := filepath.Join(subDir, "file.txt")
		writeTestFile(t, p, initial)
		adapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "c1",
					Name:      "edit_file",
					Type:      "function",
					Arguments: json.RawMessage(`{"file_path":"file.txt","edits":[{"old_string":"alpha","new_string":"ALPHA"},{"old_string":"delta","new_string":"DELTA"}]}`),
				})
			},
			func(req llm.Request) llm.Response {
				for _, m := range req.Messages {
					for _, part := range m.Content {
						if part.ToolResult != nil && part.ToolResult.ToolCallID == "c1" && part.ToolResult.IsError {
							t.Fatalf("unexpected edit_file error: %v", part.ToolResult.Content)
						}
					}
				}
				return agenttest.FinalResponse("done")
			},
		)
		sess := newSession(t, withDir(subDir), withProfile(newAnthropicProfile("claude-test")), withAdapter(adapter))
		if _, err := sess.ProcessInput(context.Background(), "edit both ends", nil); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := "ALPHA\nbeta\ngamma\nDELTA\n"
		if string(got) != want {
			t.Fatalf("file = %q, want %q", got, want)
		}
	})

	t.Run("atomicity on failure leaves file unchanged", func(t *testing.T) {
		t.Parallel()
		subDir := t.TempDir()
		p := filepath.Join(subDir, "file.txt")
		writeTestFile(t, p, initial)
		var sawError bool
		adapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "c1",
					Name:      "edit_file",
					Type:      "function",
					Arguments: json.RawMessage(`{"file_path":"file.txt","edits":[{"old_string":"alpha","new_string":"ALPHA"},{"old_string":"missing","new_string":"NOPE"}]}`),
				})
			},
			func(req llm.Request) llm.Response {
				for _, m := range req.Messages {
					for _, part := range m.Content {
						if part.ToolResult != nil && part.ToolResult.ToolCallID == "c1" {
							sawError = part.ToolResult.IsError
						}
					}
				}
				return agenttest.FinalResponse("done")
			},
		)
		sess := newSession(t, withDir(subDir), withProfile(newAnthropicProfile("claude-test")), withAdapter(adapter))
		if _, err := sess.ProcessInput(context.Background(), "fail atomically", nil); err != nil {
			t.Fatal(err)
		}
		if !sawError {
			t.Fatal("expected edit_file failure when second edit misses")
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != initial {
			t.Fatalf("file mutated on failed batch: %q, want %q", got, initial)
		}
	})

	t.Run("read-before-write warning emitted once per call", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "sample.txt")
		writeTestFile(t, target, initial)
		warnCalls := 0
		deps := &toolDeps{
			readGuard: filetool.Tracker{
				TrackRead: func(string) {},
				ReadBeforeWriteWarning: func(string) string {
					warnCalls++
					return "[RBW_SENTINEL]\n"
				},
			},
		}
		reg := tool.NewRegistry()
		if err := registerFileTools(reg, deps); err != nil {
			t.Fatal(err)
		}
		env := execenv.NewLocalExecutionEnvironment(dir)
		res := reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "c1",
			Name:      "edit_file",
			Arguments: json.RawMessage(`{"file_path":"sample.txt","edits":[{"old_string":"alpha","new_string":"ALPHA"},{"old_string":"gamma","new_string":"GAMMA"}]}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Output)
		}
		if warnCalls != 1 || strings.Count(res.Output, "[RBW_SENTINEL]") != 1 {
			t.Fatalf("warnCalls=%d occurrences=%d output=%q", warnCalls, strings.Count(res.Output, "[RBW_SENTINEL]"), res.Output)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "ALPHA\nbeta\nGAMMA\ndelta\n" {
			t.Fatalf("file = %q", got)
		}
	})
}

func TestEditFile_RejectsMixedFormAndCompetingAliasesBeforeDispatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args string
	}{
		{
			name: "edits array plus top-level old_string and new_string",
			args: `{"file_path":"target.txt","edits":[{"old_string":"one","new_string":"ONE"}],"old_string":"two","new_string":"TWO"}`,
		},
		{
			name: "edits null plus top-level old_string and new_string",
			args: `{"file_path":"target.txt","edits":null,"old_string":"one","new_string":"ONE"}`,
		},
		{
			name: "competing nested aliases with different values",
			args: `{"file_path":"target.txt","edits":[{"old_string":"one","new_str":"ONE","newText":"UNO"}]}`,
		},
		{
			name: "competing top-level aliases with different values",
			args: `{"file_path":"target.txt","old_string":"one","new_str":"ONE","newText":"UNO"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			target := filepath.Join(dir, "target.txt")
			const orig = "one\ntwo\n"
			writeTestFile(t, target, orig)
			var gotResult *llm.ToolResultData
			adapter := newFakeAdapter("anthropic",
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "bad1",
						Name:      "edit_file",
						Type:      "function",
						Arguments: json.RawMessage(tc.args),
					})
				},
				func(req llm.Request) llm.Response {
					for _, m := range req.Messages {
						for _, p := range m.Content {
							if p.ToolResult != nil && p.ToolResult.ToolCallID == "bad1" {
								gotResult = p.ToolResult
							}
						}
					}
					return agenttest.FinalResponse("done")
				},
			)
			sess := newSession(t, withDir(dir), withProfile(newAnthropicProfile("claude-test")), withAdapter(adapter))
			if _, err := sess.ProcessInput(context.Background(), "attempt invalid edit", nil); err != nil {
				t.Fatal(err)
			}
			if gotResult == nil || !gotResult.IsError {
				t.Fatalf("expected validation error result, got %+v", gotResult)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != orig {
				t.Fatalf("file modified despite invalid call: %q", got)
			}
		})
	}
}

func TestEditFile_RepairedStringifiedEditsExecutesAndRendersLiveAndReopened(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	target := filepath.Join(dir, "code.txt")
	writeTestFile(t, target, "foo\nbar\nfoo\n")

	rawArgs := `{"file_path":"code.txt","edits":"[{\"old_str\":\"foo\",\"newText\":\"FOO\",\"replaceAll\":\"true\",\"notes\":\"rename\"},{\"old_text\":\"bar\",\"new_text\":\"BAR\",\"notes\":\"second\"}]"}`
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "c_repaired",
				Name:      "edit_file",
				Type:      "function",
				Arguments: json.RawMessage(rawArgs),
			})
		},
		func(req llm.Request) llm.Response {
			for _, m := range req.Messages {
				for _, p := range m.Content {
					if p.ToolResult != nil && p.ToolResult.ToolCallID == "c_repaired" && p.ToolResult.IsError {
						t.Fatalf("repaired edit failed: %v", p.ToolResult.Content)
					}
				}
			}
			return agenttest.FinalResponse("done")
		},
	)
	sess := newSession(t,
		withDir(dir),
		withStateDir(stateDir),
		withProfile(newAnthropicProfile("claude-test")),
		withAdapter(adapter),
	)
	evs, stop := captureEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "apply stringified repaired edits", nil); err != nil {
		t.Fatal(err)
	}
	stop()

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "FOO\nBAR\nFOO\n" {
		t.Fatalf("edited file = %q, want %q", got, "FOO\nBAR\nFOO\n")
	}

	var sawRepaired, sawStart, sawEnd bool
	var liveArgsJSON string
	for _, ev := range *evs {
		switch d := ev.Data.(type) {
		case events.ToolCallRepairedData:
			if d.CallID == "c_repaired" && len(d.Changes) > 0 {
				sawRepaired = true
			}
		case events.ToolCallStartData:
			if d.CallID == "c_repaired" {
				sawStart = true
				liveArgsJSON = d.ArgumentsJSON
			}
		case events.ToolCallEndData:
			if d.CallID == "c_repaired" && d.Error == "" {
				sawEnd = true
			}
		}
	}
	if !sawRepaired || !sawStart || !sawEnd {
		t.Fatalf("live events missing: repaired=%v start=%v end=%v", sawRepaired, sawStart, sawEnd)
	}
	if line := renderedToolCardLine(t, "edit_file", liveArgsJSON); !strings.Contains(line, "code.txt") {
		t.Fatalf("live edit_file card = %q, want path code.txt", line)
	}

	// Reopen persisted transcript and project through apptranscript.
	w, entries, err := transcript.OpenWriterForSession(sess.TranscriptPath(), sess.ID())
	if err != nil {
		t.Fatalf("reopen transcript: %v", err)
	}
	_ = w.Close()

	reg := apptranscript.NewToolCallRegistry()
	var sawProjectedStart, sawProjectedDone bool
	for i, entry := range entries {
		items, _ := apptranscript.ProjectTurnParts("turn_"+string(rune('0'+i)), i, entry.Turn, reg, nil, nil)
		for _, item := range items {
			if item.Type != "commandExecution" || item.CallID != "c_repaired" || item.ToolName != "edit_file" {
				continue
			}
			switch item.Status {
			case "inProgress":
				sawProjectedStart = true
				if line := renderedToolCardLine(t, "edit_file", item.ArgumentsJSON); !strings.Contains(line, "code.txt") {
					t.Fatalf("reopened edit_file card = %q, want path code.txt", line)
				}
			case "completed":
				sawProjectedDone = true
			}
		}
	}
	if !sawProjectedStart || !sawProjectedDone {
		t.Fatalf("reopened transcript projection missing items: start=%v done=%v", sawProjectedStart, sawProjectedDone)
	}
}

func TestMemoryEdit_MultiEditAndAtomicity(t *testing.T) {
	t.Parallel()

	t.Run("LF and CRLF+BOM multi-edit stamps LF and refreshes index", func(t *testing.T) {
		t.Parallel()
		s, root := newMemoryFileSession(t, SessionConfig{
			MemoryProjectID: "proj-1",
			clock:           agenttest.NewFakeClock(),
		})
		scopeDir := filepath.Join(root, "projects", "proj-1", "memory")
		if err := os.MkdirAll(scopeDir, 0o700); err != nil {
			t.Fatal(err)
		}

		// Scope confinement check: escaping path fails and writes nothing outside.
		outside := filepath.Join(root, "outside.md")
		writeInfraFile(t, outside, "keep\n", 0o600)
		if res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "project",
			"file_path": "../../../outside.md",
			"edits":     []any{map[string]any{"old_string": "keep", "new_string": "clobbered"}},
		}); !res.IsError {
			t.Fatalf("escaping path succeeded: %+v", res)
		}
		if got, _ := os.ReadFile(outside); string(got) != "keep\n" {
			t.Fatalf("outside file mutated: %q", got)
		}

		// LF page multi-edit.
		lfPage := filepath.Join(scopeDir, "lf.md")
		writeInfraFile(t, lfPage, "---\nwhen: Old LF trigger\n---\n# LF\nfirst\nmiddle\nsecond\n", 0o600)
		res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "project",
			"file_path": "lf.md",
			"edits": []any{
				map[string]any{"old_string": "Old LF trigger", "new_string": "Updated LF trigger"},
				map[string]any{"old_string": "first", "new_string": "FIRST"},
				map[string]any{"old_string": "second", "new_string": "SECOND"},
			},
		})
		if res.IsError {
			t.Fatalf("LF multi-edit failed: %s", res.Output)
		}
		gotLF, err := os.ReadFile(lfPage)
		if err != nil {
			t.Fatal(err)
		}
		wantLF := "---\nwhen: Updated LF trigger\n" + memoryOwnStamps(s) + "---\n# LF\nFIRST\nmiddle\nSECOND\n"
		if string(gotLF) != wantLF {
			t.Fatalf("LF page = %q, want %q", gotLF, wantLF)
		}

		// CRLF + BOM page multi-edit -> stamped LF output without BOM.
		crlfPage := filepath.Join(scopeDir, "crlf.md")
		crlfContent := "\xEF\xBB\xBF---\r\nwhen: Old CRLF trigger\r\n---\r\n# CRLF\r\nalpha\r\nbeta\r\n"
		writeInfraFile(t, crlfPage, crlfContent, 0o600)
		res = memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "project",
			"file_path": "crlf.md",
			"edits": []any{
				map[string]any{"old_string": "Old CRLF trigger", "new_string": "Updated CRLF trigger"},
				map[string]any{"old_string": "alpha", "new_string": "ALPHA"},
				map[string]any{"old_string": "beta", "new_string": "BETA"},
			},
		})
		if res.IsError {
			t.Fatalf("CRLF+BOM multi-edit failed: %s", res.Output)
		}
		gotCRLF, err := os.ReadFile(crlfPage)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(string(gotCRLF), "\xEF\xBB\xBF") || strings.Contains(string(gotCRLF), "\r\n") {
			t.Fatalf("stamped memory page retained BOM or CRLF: %q", gotCRLF)
		}
		wantCRLF := "---\nwhen: Updated CRLF trigger\n" + memoryOwnStamps(s) + "---\n# CRLF\nALPHA\nBETA\n"
		if string(gotCRLF) != wantCRLF {
			t.Fatalf("CRLF+BOM page = %q, want %q", gotCRLF, wantCRLF)
		}

		// Refreshed index reflects updated when lines.
		idxRes := memoryExec(t, s, "memory_read", map[string]any{"scope": "project", "file_path": "MEMORY.md"})
		if idxRes.IsError {
			t.Fatalf("MEMORY.md read failed: %s", idxRes.Output)
		}
		if !strings.Contains(idxRes.Output, "Updated LF trigger") || !strings.Contains(idxRes.Output, "Updated CRLF trigger") {
			t.Fatalf("refreshed index missing updated when lines:\n%s", idxRes.Output)
		}
	})

	t.Run("mid-write failure leaves stored page and index unchanged", func(t *testing.T) {
		t.Parallel()
		s, root := newMemoryFileSession(t, SessionConfig{clock: agenttest.NewFakeClock()})
		scopeDir := filepath.Join(root, "memory")
		subDir := filepath.Join(scopeDir, "ro")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		const orig = "---\nwhen: Original trigger\n---\n# Page\none\ntwo\n"
		pagePath := filepath.Join(subDir, "page.md")
		writeInfraFile(t, pagePath, orig, 0o600)
		// Seed baseline index before making subDir read-only.
		beforeIdx := s.readMemoryIndex("personal")
		if !strings.Contains(beforeIdx.Content, "Original trigger") {
			t.Fatalf("initial index = %q", beforeIdx.Content)
		}

		if err := os.Chmod(subDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })

		res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "ro/page.md",
			"edits": []any{
				map[string]any{"old_string": "Original trigger", "new_string": "Mutated trigger"},
				map[string]any{"old_string": "one", "new_string": "ONE"},
			},
		})
		if !res.IsError {
			t.Fatalf("expected write failure on read-only parent directory, got %+v", res)
		}
		got, err := os.ReadFile(pagePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("stored page mutated on mid-write failure: %q", got)
		}
		afterIdx := s.readMemoryIndex("personal")
		if afterIdx.Content != beforeIdx.Content {
			t.Fatalf("index changed on failed edit:\nbefore: %s\nafter:  %s", beforeIdx.Content, afterIdx.Content)
		}
	})
}

// The minimal worktree registry carries exactly the file, worktree and
// result tools a worktree-managing delegate needs, and none of the listing,
// search or shell tools; the full registry carries all of them. A listing
// tool leaking into the minimal surface would advertise a tool the delegate
// has no environment to run.
func TestMinimalWorktreeSurfaceExcludesListingAndShellTools(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withProfile(newGeminiProfile("gemini-2.5-pro")))
	minimal := tool.NewRegistry()
	if err := registerMinimalWorktreeTools(minimal, sess); err != nil {
		t.Fatalf("registerMinimalWorktreeTools: %v", err)
	}
	full := tool.NewRegistry()
	if err := registerFileTools(full, newToolDeps(sess)); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	if err := registerShellTools(full, sess, newToolDeps(sess)); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(full, sess, newToolDeps(sess)); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}

	for _, name := range []string{"read_file", "write_file", "edit_file", "manage_worktree", tool.DefaultResultToolName} {
		if minimal.Get(name) == nil {
			t.Errorf("minimal surface lacks %s", name)
		}
	}
	for _, name := range []string{"list_dir", "grep", "glob", "apply_patch", "shell"} {
		if minimal.Get(name) != nil {
			t.Errorf("minimal surface must not carry %s", name)
		}
		if full.Get(name) == nil {
			t.Errorf("full surface lacks %s", name)
		}
	}
}

// A registration rejected for a listing tool fails session construction, so a
// session is never built silently without list_dir, grep, glob or apply_patch.
func TestListingToolRegistrationFailuresReachSessionConstruction(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"list_dir", "grep", "glob", "apply_patch"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := minimalTestSessionConfig(t)
			seen := false
			cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
				if rt.Definition.Name == name {
					seen = true
					rt.Definition.Name = "invalid tool name"
				}
				return reg.Register(rt)
			}
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
			if sess != nil {
				sess.Close()
			}
			if !seen {
				t.Fatalf("registration of %q did not reach the session's registration seam", name)
			}
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
	}
}

func TestEditFile_AndApplyPatch_NeverBothAdvertisedInSession(t *testing.T) {
	t.Parallel()
	hasTool := func(defs []llm.ToolDefinition, name string) bool {
		for _, td := range defs {
			if td.Name == name {
				return true
			}
		}
		return false
	}

	t.Run("per-surface initial ToolDefinitions", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name           string
			adapter        string
			profile        *provider.Profile
			wantApplyPatch bool
			wantEditFile   bool
		}{
			{"openai", "openai", NewOpenAIProfile("gpt-5.4"), true, false},
			{"anthropic", "anthropic", newAnthropicProfile("claude-test"), false, true},
			{"google", "google", newGeminiProfile("gemini-2.5-pro"), false, true},
			{"generic-glm", "glm", newOpenAICompatProfile("glm", "glm-5", 0), false, true},
			{"generic-kimi", "kimi", newOpenAICompatProfile("kimi", "kimi-k2.5", 0), false, true},
			{"generic-ollama", "ollama", newOpenAICompatProfile("ollama", "llama3", 0), false, true},
			{"generic-deepseek", "deepseek", newOpenAICompatProfile("deepseek", "deepseek-chat", 0), false, true},
			{"generic-qwen", "qwen", newOpenAICompatProfile("qwen", "qwen3-coder", 0), false, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sess := newSession(t,
					withProfile(tc.profile),
					withAdapter(&fakeAdapter{name: tc.adapter}),
					withConfig(SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}),
				)
				defs := sess.ToolDefinitions()
				if got := hasTool(defs, "apply_patch"); got != tc.wantApplyPatch {
					t.Fatalf("%s: apply_patch advertised = %v, want %v", tc.name, got, tc.wantApplyPatch)
				}
				if got := hasTool(defs, "edit_file"); got != tc.wantEditFile {
					t.Fatalf("%s: edit_file advertised = %v, want %v", tc.name, got, tc.wantEditFile)
				}
				sess.mu.Lock()
				data, _ := sess.buildPromptData(sess.env)
				prompt, warning, _ := sess.renderSystemPrompt(sess.env)
				sess.mu.Unlock()
				if warning != "" {
					t.Fatalf("%s: renderSystemPrompt warning: %s", tc.name, warning)
				}
				if got := data.HasTool("apply_patch"); got != tc.wantApplyPatch {
					t.Fatalf("%s: prompt HasTool(apply_patch) = %v, want %v", tc.name, got, tc.wantApplyPatch)
				}
				if got := data.HasTool("edit_file"); got != tc.wantEditFile {
					t.Fatalf("%s: prompt HasTool(edit_file) = %v, want %v", tc.name, got, tc.wantEditFile)
				}
				body := operationalPromptBody(t, prompt)
				if strings.Contains(body, "`edit_file`") {
					t.Fatalf("%s: frozen operational prompt must not hardcode edit_file guidance\n%s", tc.name, body)
				}
				if tc.adapter == "openai" && !strings.Contains(body, "`apply_patch`") {
					t.Fatalf("%s: operational prompt should mention apply_patch\n%s", tc.name, body)
				}
			})
		}
	})

	t.Run("switching model flips apply_patch and edit_file without exposing both", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t,
			withProfile(NewOpenAIProfile("gpt-5.4")),
			withAdapter(&fakeAdapter{name: "openai"}),
			withAdapter(&fakeAdapter{name: "google"}),
			withAdapter(&fakeAdapter{name: "glm"}),
			withConfig(SessionConfig{
				ResolveProfile: testResolver,
				testOnly:       testConfig{skipGitSnapshot: true},
			}),
		)

		assertExclusive := func(wantApplyPatch, wantEditFile bool, phase string) {
			t.Helper()
			defs := sess.ToolDefinitions()
			gotAP := hasTool(defs, "apply_patch")
			gotEF := hasTool(defs, "edit_file")
			if gotAP && gotEF {
				t.Fatalf("%s: both apply_patch and edit_file advertised simultaneously", phase)
			}
			if gotAP != wantApplyPatch || gotEF != wantEditFile {
				t.Fatalf("%s: apply_patch=%v edit_file=%v, want apply_patch=%v edit_file=%v",
					phase, gotAP, gotEF, wantApplyPatch, wantEditFile)
			}
		}

		assertExclusive(true, false, "initial openai")
		if err := sess.SetModel("", "google/gemini-2.5-pro"); err != nil {
			t.Fatalf("SetModel(google): %v", err)
		}
		assertExclusive(false, true, "after switch to google")
		if err := sess.SetModel("", "glm/glm-5"); err != nil {
			t.Fatalf("SetModel(glm): %v", err)
		}
		assertExclusive(false, true, "after switch to generic glm")
		if err := sess.SetModel("", "openai/gpt-5.4"); err != nil {
			t.Fatalf("SetModel(openai): %v", err)
		}
		assertExclusive(true, false, "after switch back to openai")
	})

	t.Run("switching anthropic to openai leaves no stale edit_file guidance in frozen prompt", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t,
			withProfile(newAnthropicProfile("claude-test")),
			withAdapter(&fakeAdapter{name: "anthropic"}),
			withAdapter(&fakeAdapter{name: "openai"}),
			withConfig(SessionConfig{
				ResolveProfile: testResolver,
				testOnly:       testConfig{skipGitSnapshot: true},
			}),
		)
		if err := sess.SetModel("", "openai/gpt-5.4"); err != nil {
			t.Fatalf("SetModel(openai): %v", err)
		}
		defs := sess.ToolDefinitions()
		if !hasTool(defs, "apply_patch") || hasTool(defs, "edit_file") {
			t.Fatalf("after switch to openai: apply_patch=%v edit_file=%v, want true/false", hasTool(defs, "apply_patch"), hasTool(defs, "edit_file"))
		}
		sess.mu.Lock()
		frozenPrompt := sess.cachedSystemPrompt
		sess.mu.Unlock()
		body := operationalPromptBody(t, frozenPrompt)
		if strings.Contains(body, "`edit_file`") {
			t.Fatalf("frozen launch prompt still recommends edit_file after switching to openai:\n%s", body)
		}
	})
}

func execSessionTool(t *testing.T, s *Session, id, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return s.execTool(t.Context(), llm.ToolCallData{ID: id, Name: name, Arguments: raw}, "")
}

// newFileToolSession starts a session in a fresh temporary workspace and
// returns it with that directory.
func newFileToolSession(t *testing.T) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	return newSession(t, withDir(dir)), dir
}

// newMemoryFileSession starts a session with fresh state and memory roots,
// filling those into cfg and returning the memory root.
func newMemoryFileSession(t *testing.T, cfg SessionConfig) (*Session, string) {
	t.Helper()
	root := t.TempDir()
	cfg.StateDir = t.TempDir()
	cfg.MemoryStateRoot = root
	return newSession(t, withConfig(cfg)), root
}

// requirePatchMismatch asserts res is a patch mismatch error and returns the
// file state it reports.
func requirePatchMismatch(t *testing.T, res tool.ExecResult) tool.PatchFileState {
	t.Helper()
	if !res.IsError {
		t.Fatal("expected patch mismatch error")
	}
	mm, ok := errors.AsType[*tool.PatchMismatchError](res.Err)
	if !ok {
		t.Fatalf("err = %T (%v), want *tool.PatchMismatchError", res.Err, res.Err)
	}
	return mm.FileState
}

func TestWriteFileTracksReadState(t *testing.T) {
	t.Parallel()

	t.Run("new file write suppresses warning on subsequent edit and write", func(t *testing.T) {
		t.Parallel()
		s, _ := newFileToolSession(t)

		res := execSessionTool(t, s, "w1", "write_file", map[string]any{
			"file_path": "fresh.txt",
			"content":   "alpha\nbeta\n",
		})
		if res.IsError {
			t.Fatalf("write_file failed: %s", res.Output)
		}
		if s.readBeforeWriteWarning("fresh.txt") != "" {
			t.Fatalf("write_file did not track newly created file")
		}

		res = execSessionTool(t, s, "e1", "edit_file", map[string]any{
			"file_path": "fresh.txt",
			"edits":     []any{map[string]any{"old_string": "alpha", "new_string": "ALPHA"}},
		})
		if res.IsError {
			t.Fatalf("edit_file failed: %s", res.Output)
		}
		if strings.Contains(res.Output, "WARNING:") {
			t.Fatalf("unexpected unread warning on edit_file after write_file: %q", res.Output)
		}

		res = execSessionTool(t, s, "w2", "write_file", map[string]any{
			"file_path": "fresh.txt",
			"content":   "rewritten\n",
		})
		if res.IsError {
			t.Fatalf("second write_file failed: %s", res.Output)
		}
		if strings.Contains(res.Output, "WARNING:") {
			t.Fatalf("unexpected unread warning on second write_file: %q", res.Output)
		}
	})

	t.Run("pre-existing unread file warns on first write only", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		writeTestFile(t, filepath.Join(dir, "pre.txt"), "old\n")

		first := execSessionTool(t, s, "w1", "write_file", map[string]any{
			"file_path": "pre.txt",
			"content":   "first\n",
		})
		if first.IsError {
			t.Fatalf("first write_file failed: %s", first.Output)
		}
		if !strings.Contains(first.Output, "WARNING:") {
			t.Fatalf("expected unread warning on first write to pre-existing file, got: %q", first.Output)
		}

		second := execSessionTool(t, s, "w2", "write_file", map[string]any{
			"file_path": "pre.txt",
			"content":   "second\n",
		})
		if second.IsError {
			t.Fatalf("second write_file failed: %s", second.Output)
		}
		if strings.Contains(second.Output, "WARNING:") {
			t.Fatalf("unexpected repeat warning on second write_file: %q", second.Output)
		}
	})

	t.Run("failed write does not track path", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		writeTestFile(t, filepath.Join(dir, "locked.txt"), "old\n")
		local := s.currentEnv().(*execenv.LocalExecutionEnvironment)
		local.Sandbox = &sandbox.ResolvedPolicy{
			Mode:     sandbox.ModeReadOnly,
			FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{dir}},
		}

		failed := execSessionTool(t, s, "w-fail", "write_file", map[string]any{
			"file_path": "locked.txt",
			"content":   "denied\n",
		})
		if !failed.IsError {
			t.Fatalf("expected read-only write_file to fail, got: %q", failed.Output)
		}
		if s.readBeforeWriteWarning("locked.txt") == "" {
			t.Fatal("failed write_file tracked path as read")
		}
	})
}

func TestEditFileTracksReadState(t *testing.T) {
	t.Parallel()

	t.Run("first edit on unread file warns, second edit does not", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		writeTestFile(t, filepath.Join(dir, "pre.txt"), "one\ntwo\n")

		first := execSessionTool(t, s, "e1", "edit_file", map[string]any{
			"file_path": "pre.txt",
			"edits":     []any{map[string]any{"old_string": "one", "new_string": "ONE"}},
		})
		if first.IsError {
			t.Fatalf("first edit_file failed: %s", first.Output)
		}
		if !strings.Contains(first.Output, "WARNING:") {
			t.Fatalf("expected unread warning on first edit_file, got: %q", first.Output)
		}
		if s.readBeforeWriteWarning("pre.txt") != "" {
			t.Fatal("successful edit_file did not track path as known")
		}

		second := execSessionTool(t, s, "e2", "edit_file", map[string]any{
			"file_path": "pre.txt",
			"edits":     []any{map[string]any{"old_string": "two", "new_string": "TWO"}},
		})
		if second.IsError {
			t.Fatalf("second edit_file failed: %s", second.Output)
		}
		if strings.Contains(second.Output, "WARNING:") {
			t.Fatalf("unexpected repeat warning on second edit_file: %q", second.Output)
		}
	})

	t.Run("failed edit does not track path", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		writeTestFile(t, filepath.Join(dir, "pre.txt"), "one\ntwo\n")

		failed := execSessionTool(t, s, "e-fail", "edit_file", map[string]any{
			"file_path": "pre.txt",
			"edits":     []any{map[string]any{"old_string": "absent", "new_string": "X"}},
		})
		if !failed.IsError {
			t.Fatalf("expected edit_file with missing old_string to fail, got: %q", failed.Output)
		}
		if s.readBeforeWriteWarning("pre.txt") == "" {
			t.Fatal("failed edit_file tracked path as read")
		}

		next := execSessionTool(t, s, "e-ok", "edit_file", map[string]any{
			"file_path": "pre.txt",
			"edits":     []any{map[string]any{"old_string": "one", "new_string": "ONE"}},
		})
		if next.IsError {
			t.Fatalf("edit_file failed: %s", next.Output)
		}
		if !strings.Contains(next.Output, "WARNING:") {
			t.Fatalf("expected unread warning after earlier failed edit_file, got: %q", next.Output)
		}
	})
}

func TestApplyPatchTracksReadAndMismatchState(t *testing.T) {
	t.Parallel()

	t.Run("add file suppresses unread warning on subsequent update, edit, and write", func(t *testing.T) {
		t.Parallel()
		s, _ := newFileToolSession(t)

		add := execSessionTool(t, s, "p1", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Add File: created.txt\n+alpha\n+beta\n*** End Patch\n",
		})
		if add.IsError {
			t.Fatalf("apply_patch add failed: %s", add.Output)
		}
		if s.readBeforeWriteWarning("created.txt") != "" {
			t.Fatal("apply_patch Add did not track created file")
		}

		upd := execSessionTool(t, s, "p2", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: created.txt\n@@\n alpha\n-beta\n+BETA\n*** End Patch\n",
		})
		if upd.IsError {
			t.Fatalf("apply_patch update failed: %s", upd.Output)
		}
		if strings.Contains(upd.Output, "WARNING:") {
			t.Fatalf("unexpected unread warning on apply_patch update: %q", upd.Output)
		}

		ed := execSessionTool(t, s, "e1", "edit_file", map[string]any{
			"file_path": "created.txt",
			"edits":     []any{map[string]any{"old_string": "alpha", "new_string": "ALPHA"}},
		})
		if ed.IsError {
			t.Fatalf("edit_file after apply_patch failed: %s", ed.Output)
		}
		if strings.Contains(ed.Output, "WARNING:") {
			t.Fatalf("unexpected unread warning on edit_file after apply_patch Add: %q", ed.Output)
		}
	})

	t.Run("mismatch on unchanged file reports unchanged after read, write, edit, or patch", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			setup func(t *testing.T, s *Session, dir string)
		}{
			{
				name: "after_read_file",
				setup: func(t *testing.T, s *Session, dir string) {
					writeTestFile(t, filepath.Join(dir, "f.txt"), "alpha\nbeta\n")
					if res := execSessionTool(t, s, "r1", "read_file", map[string]any{"file_path": "f.txt"}); res.IsError {
						t.Fatalf("read_file: %s", res.Output)
					}
				},
			},
			{
				name: "after_write_file",
				setup: func(t *testing.T, s *Session, _ string) {
					if res := execSessionTool(t, s, "w1", "write_file", map[string]any{"file_path": "f.txt", "content": "alpha\nbeta\n"}); res.IsError {
						t.Fatalf("write_file: %s", res.Output)
					}
				},
			},
			{
				name: "after_edit_file",
				setup: func(t *testing.T, s *Session, dir string) {
					writeTestFile(t, filepath.Join(dir, "f.txt"), "alpha\nold\n")
					if res := execSessionTool(t, s, "e1", "edit_file", map[string]any{
						"file_path": "f.txt",
						"edits":     []any{map[string]any{"old_string": "old", "new_string": "beta"}},
					}); res.IsError {
						t.Fatalf("edit_file: %s", res.Output)
					}
				},
			},
			{
				name: "after_apply_patch_add",
				setup: func(t *testing.T, s *Session, _ string) {
					if res := execSessionTool(t, s, "p0", "apply_patch", map[string]any{
						"patch": "*** Begin Patch\n*** Add File: f.txt\n+alpha\n+beta\n*** End Patch\n",
					}); res.IsError {
						t.Fatalf("apply_patch add: %s", res.Output)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				s, dir := newFileToolSession(t)
				tc.setup(t, s, dir)

				res := execSessionTool(t, s, "p-miss", "apply_patch", map[string]any{
					"patch": "*** Begin Patch\n*** Update File: f.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
				})
				if state := requirePatchMismatch(t, res); state != tool.PatchFileStateUnchanged {
					t.Fatalf("FileState = %v, want PatchFileStateUnchanged (output:\n%s)", state, res.Output)
				}
				if !strings.Contains(res.Output, "the file has not changed") || strings.Contains(res.Output, "the file has changed") {
					t.Fatalf("unexpected mismatch output for unchanged file:\n%s", res.Output)
				}
			})
		}
	})

	t.Run("mismatch on externally modified file reports changed", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		path := filepath.Join(dir, "f.txt")
		writeTestFile(t, path, "alpha\nbeta\n")
		if res := execSessionTool(t, s, "r1", "read_file", map[string]any{"file_path": "f.txt"}); res.IsError {
			t.Fatalf("read_file: %s", res.Output)
		}
		// Externally modify content (different size).
		writeTestFile(t, path, "alpha\nbeta\nexternal\n")

		res := execSessionTool(t, s, "p-miss", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: f.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, res); state != tool.PatchFileStateChanged {
			t.Fatalf("FileState = %v, want PatchFileStateChanged (output:\n%s)", state, res.Output)
		}
		if !strings.Contains(res.Output, "the file has changed") {
			t.Fatalf("expected changed-file hint in output:\n%s", res.Output)
		}
	})

	t.Run("mismatch on never read or written file stays neutral", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		writeTestFile(t, filepath.Join(dir, "unseen.txt"), "alpha\nbeta\n")

		res := execSessionTool(t, s, "p-miss", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: unseen.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, res); state != tool.PatchFileStateUnknown {
			t.Fatalf("FileState = %v, want PatchFileStateUnknown", state)
		}
		if strings.Contains(res.Output, "the file has changed") || strings.Contains(res.Output, "the file has not changed") {
			t.Fatalf("expected neutral hint for unseen file, got:\n%s", res.Output)
		}
	})

	t.Run("move tracks destination and delete clears stamp", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		src := filepath.Join(dir, "src.txt")
		mtime := time.Date(2026, 8, 9, 10, 11, 12, 0, time.UTC)
		pinReadFile(t, src, "alpha\nbeta\n", mtime)

		if res := execSessionTool(t, s, "r1", "read_file", map[string]any{"file_path": "src.txt"}); res.IsError {
			t.Fatalf("read_file: %s", res.Output)
		}
		if res := execSessionTool(t, s, "p-move", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: src.txt\n*** Move to: dst.txt\n@@\n alpha\n-beta\n+BETA\n*** End Patch\n",
		}); res.IsError {
			t.Fatalf("apply_patch move: %s", res.Output)
		}
		if s.readBeforeWriteWarning("dst.txt") != "" {
			t.Fatal("apply_patch Move did not track destination")
		}

		// Unchanged mismatch on dst.txt reports unchanged.
		missDst := execSessionTool(t, s, "p-miss-dst", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: dst.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missDst); state != tool.PatchFileStateUnchanged {
			t.Fatalf("dst mismatch state = %v, want PatchFileStateUnchanged", state)
		}

		// Externally recreating src.txt with the original stamp must be Unknown (source stamp cleared).
		pinReadFile(t, src, "alpha\nbeta\n", mtime)
		missSrc := execSessionTool(t, s, "p-miss-src", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: src.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missSrc); state != tool.PatchFileStateUnknown {
			t.Fatalf("recreated src mismatch state = %v, want PatchFileStateUnknown", state)
		}

		// Deleting dst.txt clears its stamp too.
		dst := filepath.Join(dir, "dst.txt")
		dstInfo, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if res := execSessionTool(t, s, "p-del", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Delete File: dst.txt\n*** End Patch\n",
		}); res.IsError {
			t.Fatalf("apply_patch delete: %s", res.Output)
		}
		pinReadFile(t, dst, "alpha\nBETA\n", dstInfo.ModTime())
		missDeleted := execSessionTool(t, s, "p-miss-del", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: dst.txt\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missDeleted); state != tool.PatchFileStateUnknown {
			t.Fatalf("recreated deleted file mismatch state = %v, want PatchFileStateUnknown", state)
		}
	})

	t.Run("partial same-file patch mismatch reports changed and records landed write", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		path := filepath.Join(dir, "f.txt")
		writeTestFile(t, path, "alpha\nbeta\ngamma\n")
		if res := execSessionTool(t, s, "r1", "read_file", map[string]any{"file_path": "f.txt"}); res.IsError {
			t.Fatalf("read_file: %s", res.Output)
		}
		// Section 1 rewrites "alpha" -> "ALPHA" (same byte length, often same mtime
		// tick on fast filesystems); section 2 mismatches.
		partial := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: f.txt",
			"@@",
			"-alpha",
			"+ALPHA",
			"*** Update File: f.txt",
			"@@",
			"-missing",
			"+nope",
			"*** End Patch",
			"",
		}, "\n")
		res := execSessionTool(t, s, "p-partial", "apply_patch", map[string]any{"patch": partial})
		if state := requirePatchMismatch(t, res); state != tool.PatchFileStateChanged {
			t.Fatalf("partial mismatch state = %v, want PatchFileStateChanged", state)
		}
		// The follow-up mismatch without any external edit now matches section 1's landed stamp.
		after := execSessionTool(t, s, "p-after", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: f.txt\n@@\n ALPHA\n-missing\n+nope\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, after); state != tool.PatchFileStateUnchanged {
			t.Fatalf("follow-up mismatch state = %v, want PatchFileStateUnchanged", state)
		}
	})

	t.Run("failed move records committed source write and clears priorReads", func(t *testing.T) {
		t.Parallel()
		s, dir := newFileToolSession(t)
		blockedDir := filepath.Join(dir, "blocked_dir")
		if err := os.Mkdir(blockedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(dir, "src.txt")
		writeTestFile(t, src, "alpha\nbeta\n")
		if res := execSessionTool(t, s, "r-src", "read_file", map[string]any{"file_path": "src.txt"}); res.IsError {
			t.Fatalf("read_file src.txt: %s", res.Output)
		}

		// Rewrite changes byte size and then fails RenamePath onto blocked_dir.
		moveFail := execSessionTool(t, s, "p-move-fail", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: src.txt\n*** Move to: blocked_dir\n@@\n alpha\n-beta\n+BETA-EXTENDED\n*** End Patch\n",
		})
		if !moveFail.IsError {
			t.Fatalf("expected rename failure onto existing directory, got: %q", moveFail.Output)
		}
		// Destination directory must not be tracked as read or stamped.
		blockedKey := s.resolveFilePath(blockedDir)
		s.readFilesMu.RLock()
		dstRead := s.readHistory.WasRead(blockedKey)
		_, dstStamped := s.readHistory.Stamp(blockedKey)
		s.readFilesMu.RUnlock()
		if dstRead || dstStamped {
			t.Fatalf("failed move tracked destination directory: read=%v stamped=%v", dstRead, dstStamped)
		}
		// Retrying apply_patch against src.txt expecting pre-edit text must see
		// the refreshed post-write stamp (Unchanged, not Changed).
		retry := execSessionTool(t, s, "p-retry", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: src.txt\n@@\n alpha\n-beta\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, retry); state != tool.PatchFileStateUnchanged {
			t.Fatalf("retry mismatch state = %v, want PatchFileStateUnchanged", state)
		}

		// Same-size failed move with pinned mtime must still invalidate priorReads.
		mtime := time.Date(2026, 9, 10, 11, 12, 13, 0, time.UTC)
		var b strings.Builder
		for i := 1; i <= 20; i++ {
			fmt.Fprintf(&b, "line-%02d\n", i)
		}
		same := filepath.Join(dir, "same.txt")
		pinReadFile(t, same, b.String(), mtime)
		if first := repeatReadFile(t, s, "r-same-1", same, map[string]any{"offset": 1, "limit": 20}); first.UnchangedSinceTurn != nil {
			t.Fatal("first read must not be marked unchanged")
		}
		if res := execSessionTool(t, s, "p-same-move-fail", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: same.txt\n*** Move to: blocked_dir\n@@\n line-06\n-line-07\n+LINE-07\n line-08\n*** End Patch\n",
		}); !res.IsError {
			t.Fatalf("expected rename failure on same.txt, got: %q", res.Output)
		}
		if err := os.Chtimes(same, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		after := repeatReadFile(t, s, "r-same-2", same, map[string]any{"offset": 5, "limit": 6})
		if after.UnchangedSinceTurn != nil {
			t.Fatalf("failed move did not invalidate priorReads: subset read falsely marked unchanged since turn %d", *after.UnchangedSinceTurn)
		}
		if !strings.Contains(after.Output, "LINE-07") {
			t.Fatalf("subset read after failed move missing committed edit: %q", after.Output)
		}
	})

	t.Run("symlinked parent paths share tracking for write, edit, mismatch, and delete", func(t *testing.T) {
		t.Parallel()
		s, base := newFileToolSession(t)
		realDir := filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		linkFile := filepath.Join(linkDir, "file.txt")
		realFile := filepath.Join(realDir, "file.txt")

		// Create via symlinked parent.
		if res := execSessionTool(t, s, "w-link", "write_file", map[string]any{
			"file_path": linkFile,
			"content":   "alpha\nbeta\n",
		}); res.IsError {
			t.Fatalf("write_file via link: %s", res.Output)
		}

		// Patch mismatch via canonical parent must recognize the unchanged write.
		missReal := execSessionTool(t, s, "p-miss-real", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: " + realFile + "\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missReal); state != tool.PatchFileStateUnchanged {
			t.Fatalf("mismatch via real path state = %v, want PatchFileStateUnchanged", state)
		}

		// Edit via canonical parent must not emit an unread-file warning.
		ed := execSessionTool(t, s, "e-real", "edit_file", map[string]any{
			"file_path": realFile,
			"edits":     []any{map[string]any{"old_string": "beta", "new_string": "BETA-UPDATED"}},
		})
		if ed.IsError {
			t.Fatalf("edit_file via real path: %s", ed.Output)
		}
		if strings.Contains(ed.Output, "WARNING:") {
			t.Fatalf("unexpected unread warning editing via canonical parent after symlink write: %q", ed.Output)
		}

		// Patch mismatch via symlinked parent must see the refreshed stamp from the real-path edit.
		missLink := execSessionTool(t, s, "p-miss-link", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: " + linkFile + "\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missLink); state != tool.PatchFileStateUnchanged {
			t.Fatalf("mismatch via link path after real edit state = %v, want PatchFileStateUnchanged", state)
		}

		// Delete via symlinked parent must clear the shared stamp for the canonical parent too.
		info, err := os.Stat(realFile)
		if err != nil {
			t.Fatal(err)
		}
		if res := execSessionTool(t, s, "p-del-link", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Delete File: " + linkFile + "\n*** End Patch\n",
		}); res.IsError {
			t.Fatalf("delete via link path: %s", res.Output)
		}
		pinReadFile(t, realFile, "alpha\nBETA-UPDATED\n", info.ModTime())
		missAfterDel := execSessionTool(t, s, "p-miss-after-del", "apply_patch", map[string]any{
			"patch": "*** Begin Patch\n*** Update File: " + realFile + "\n@@\n alpha\n-wrong\n+gamma\n*** End Patch\n",
		})
		if state := requirePatchMismatch(t, missAfterDel); state != tool.PatchFileStateUnknown {
			t.Fatalf("mismatch via real path after link delete state = %v, want PatchFileStateUnknown", state)
		}
	})
}

func TestMemoryWriteAndEditTrackReadState(t *testing.T) {
	t.Parallel()

	t.Run("memory_write suppresses warning on subsequent memory_edit with scope isolation", func(t *testing.T) {
		t.Parallel()
		s, _ := newMemoryFileSession(t, SessionConfig{MemoryProjectID: "proj-iso"})

		// Pre-create an unread page with the same relative name in project scope.
		projEnv, err := s.openMemoryEnvironment("project")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := projEnv.WriteFile("shared.md", "---\nwhen: project fact\n---\nold-project\n"); err != nil {
			t.Fatal(err)
		}

		// Write shared.md in personal scope, then edit it in personal scope: no warning.
		if res := memoryExec(t, s, "memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "shared.md",
			"when":      "personal fact",
			"content":   "old-personal\n",
		}); res.IsError || strings.Contains(res.Output, "WARNING:") {
			t.Fatalf("personal memory_write = %+v", res)
		}
		if res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "shared.md",
			"edits":     []any{map[string]any{"old_string": "old-personal", "new_string": "new-personal"}},
		}); res.IsError || strings.Contains(res.Output, "WARNING:") {
			t.Fatalf("personal memory_edit after memory_write = %+v", res)
		}

		// Project scope must remain isolated: first memory_edit warns, second does not.
		firstProj := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "project",
			"file_path": "shared.md",
			"edits":     []any{map[string]any{"old_string": "old-project", "new_string": "mid-project"}},
		})
		if firstProj.IsError || !strings.Contains(firstProj.Output, "WARNING:") {
			t.Fatalf("first project memory_edit expected unread warning, got %+v", firstProj)
		}
		secondProj := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "project",
			"file_path": "shared.md",
			"edits":     []any{map[string]any{"old_string": "mid-project", "new_string": "new-project"}},
		})
		if secondProj.IsError || strings.Contains(secondProj.Output, "WARNING:") {
			t.Fatalf("second project memory_edit unexpected warning: %+v", secondProj)
		}
	})

	t.Run("failed memory write and edit do not track path and delete clears stamp", func(t *testing.T) {
		t.Parallel()
		s, _ := newMemoryFileSession(t, SessionConfig{MemoryProjectID: "proj-fail"})
		env, err := s.openMemoryEnvironment("personal")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.WriteFile("unread.md", "---\nwhen: existing\n---\nbody\n"); err != nil {
			t.Fatal(err)
		}
		abs := filepath.Join(env.WorkingDirectory(), "unread.md")

		// Failed memory_write (missing when) must not track.
		if res := memoryExec(t, s, "memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "unread.md",
			"when":      "",
			"content":   "new\n",
		}); !res.IsError {
			t.Fatalf("expected memory_write without when to fail: %+v", res)
		}
		if s.fileToolTracker(env).ReadBeforeWriteWarning(abs) == "" {
			t.Fatal("failed memory_write tracked unread page")
		}

		// Failed memory_edit (non-matching old_string) must not track.
		if res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "unread.md",
			"edits":     []any{map[string]any{"old_string": "absent", "new_string": "x"}},
		}); !res.IsError {
			t.Fatalf("expected memory_edit mismatch to fail: %+v", res)
		}
		if s.fileToolTracker(env).ReadBeforeWriteWarning(abs) == "" {
			t.Fatal("failed memory_edit tracked unread page")
		}

		// Successful memory_edit tracks the stamp, and memory_delete removes it.
		if res := memoryExec(t, s, "memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "unread.md",
			"edits":     []any{map[string]any{"old_string": "body", "new_string": "updated"}},
		}); res.IsError {
			t.Fatalf("memory_edit failed: %s", res.Output)
		}
		key := s.resolveFilePath(abs)
		s.readFilesMu.RLock()
		_, hasStampBeforeDelete := s.readHistory.Stamp(key)
		s.readFilesMu.RUnlock()
		if !hasStampBeforeDelete {
			t.Fatal("successful memory_edit did not record file stamp")
		}

		if res := memoryExec(t, s, "memory_delete", map[string]any{
			"scope":     "personal",
			"file_path": "unread.md",
		}); res.IsError {
			t.Fatalf("memory_delete failed: %s", res.Output)
		}
		s.readFilesMu.RLock()
		_, hasStampAfterDelete := s.readHistory.Stamp(key)
		s.readFilesMu.RUnlock()
		if hasStampAfterDelete {
			t.Fatal("memory_delete did not remove recorded file stamp")
		}
	})
}

// listdirBudget_call runs one list_dir tool call over env with an explicit
// context, the way the session dispatches it.
func listdirBudget_call(ctx context.Context, t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "c1", Name: "list_dir", Arguments: raw})
}

// listdirBudget_flat builds a directory of six one-byte files, a..f.txt, so
// every page boundary and footer count is stable and no name carries a
// standalone digit.
func listdirBudget_flat(t *testing.T) (env *execenv.LocalExecutionEnvironment, root string) {
	t.Helper()
	root = t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return execenv.NewLocalExecutionEnvironment(root), root
}

// listdirBudget_fixture pairs the listing-tool registry with a flat six-entry
// directory for list_dir tool-boundary budget checks.
func listdirBudget_fixture(t *testing.T) (*tool.Registry, *execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	env, root := listdirBudget_flat(t)
	return w3sub_shellReg(t, nil), env, root
}

// listdirBudget_body splits a rendered listing into its entry lines and its
// footer, the way formatDirListing assembles them (entries, blank line,
// footer).
func listdirBudget_body(out string) (lines []string, footer string) {
	body, footer, found := strings.Cut(out, "\n\n")
	if !found {
		return strings.Split(out, "\n"), ""
	}
	return strings.Split(body, "\n"), footer
}

// TestListDirToolSurfacesTheWalkBudgetNote pins the honest partial total: a
// page whose walk was stopped by the budget must not claim an exhaustive
// "of N" total it never computed — the model would read it as the subtree's
// size — and must say which cap the walk stopped at, the same TruncatedAt
// convention glob's budget reports through.
func TestListDirToolSurfacesTheWalkBudgetNote(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)

	res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "limit": 2.0})
	if res.IsError {
		t.Fatalf("list_dir over a six-entry directory errored: %s", res.Output)
	}
	_, footer := listdirBudget_body(res.Output)
	if !strings.Contains(footer, "list_dir(offset=2)") {
		t.Fatalf("footer must offer the next page:\n%s", footer)
	}
	if !descriptionMentions(footer, 3) {
		t.Fatalf("footer must report the walk's cap of 3 entries (page of 2 plus the one that proves more exist):\n%s", footer)
	}
	if descriptionMentions(footer, 6) {
		t.Fatalf("footer claimed an exhaustive total of 6 from a walk the budget stopped at 3:\n%s", footer)
	}
}

// TestListDirToolPagesCoherentlyUnderTheBudget pins the pagination contract
// under the budget: every page's entries are the consecutive slice of the one
// canonical listing — the same sequence an exhaustive walk produces — and a
// page whose walk completes reverts to the exact-total footer with no cap
// note.
func TestListDirToolPagesCoherentlyUnderTheBudget(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)

	full := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "limit": 1000.0})
	if full.IsError {
		t.Fatalf("list_dir control page errored: %s", full.Output)
	}
	fullLines, _ := listdirBudget_body(full.Output)
	if len(fullLines) != 6 {
		t.Fatalf("control listing has %d entry lines, want 6:\n%s", len(fullLines), full.Output)
	}

	for i, page := range []struct{ offset, limit float64 }{{0, 2}, {2, 2}, {4, 2}} {
		res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "offset": page.offset, "limit": page.limit})
		if res.IsError {
			t.Fatalf("page %d errored: %s", i, res.Output)
		}
		lines, footer := listdirBudget_body(res.Output)
		if !slices.Equal(lines, fullLines[int(page.offset):int(page.offset+page.limit)]) {
			t.Fatalf("page %d entries = %v, want the consecutive slice %v (footer: %s)", i, lines, fullLines[int(page.offset):int(page.offset+page.limit)], footer)
		}
		if i < 2 {
			if !descriptionMentions(footer, int(page.offset+page.limit)+1) {
				t.Fatalf("capped page %d must report the walk's cap of %d:\n%s", i, int(page.offset+page.limit)+1, footer)
			}
			continue
		}
		// The final page's walk completes, so its footer states the exhaustive
		// total of 6 — asserted as a count read, not footer wording — and no
		// cap to report: a wrong cap here would carry this page's own need
		// of 7.
		if !descriptionMentions(footer, 6) {
			t.Fatalf("completed page must state the exact total of 6:\n%s", footer)
		}
		if descriptionMentions(footer, 7) {
			t.Fatalf("completed page reported a walk cap it never hit:\n%s", footer)
		}
	}
}

// TestListDirToolClampsModelSuppliedDepth pins the depth bound through the
// tool: a model-supplied depth of 1000 lists exactly what the enforced
// maximum lists, and no more.
func TestListDirToolClampsModelSuppliedDepth(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	root := t.TempDir()
	dir := root
	for i := 1; i <= 24; i++ {
		dir = filepath.Join(dir, "sub")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := execenv.NewLocalExecutionEnvironment(root)

	clamped, err := env.ListDirectory(root, execenv.MaxListDirDepth)
	if err != nil {
		t.Fatalf("legacy walk at the clamp: %v", err)
	}
	deep, err := env.ListDirectory(root, 24)
	if err != nil {
		t.Fatalf("legacy walk past the clamp: %v", err)
	}

	toolOut := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "depth": 1000.0})
	if toolOut.IsError {
		t.Fatalf("list_dir at depth 1000 errored: %s", toolOut.Output)
	}
	want := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "depth": float64(execenv.MaxListDirDepth)})
	if want.IsError {
		t.Fatalf("list_dir at the clamp errored: %s", want.Output)
	}
	if toolOut.Output != want.Output {
		t.Fatalf("depth 1000 listing differs from the depth-%d listing the clamp enforces:\n%s\n---\n%s", execenv.MaxListDirDepth, toolOut.Output, want.Output)
	}
	if !descriptionMentions(toolOut.Output, len(clamped)) || descriptionMentions(toolOut.Output, len(deep)) {
		t.Fatalf("depth 1000 must list the %d entries of the clamped walk, not the %d of a full descent:\n%s", len(clamped), len(deep), toolOut.Output)
	}
}

// TestListDirToolPassesCancellationThroughToTheWalk pins the ctx wiring the
// old handler discarded: a cancelled context must abort the walk and surface
// the cancellation as the tool call's error.
func TestListDirToolPassesCancellationThroughToTheWalk(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res := listdirBudget_call(ctx, t, reg, env, map[string]any{"path": root})
	if !res.IsError || !errors.Is(res.Err, context.Canceled) {
		t.Fatalf("list_dir under a cancelled context = (isError=%t, err=%v), want the walk's context.Canceled", res.IsError, res.Err)
	}
}

// TestDefListDirDepthProseMatchesEnforcedClamp pins list_dir's advertised
// depth clamp to the constant the walk enforces: a model sizing a depth
// against the advertised maximum must not work from a wrong number, the same
// contract the limit prose pin holds.
func TestDefListDirDepthProseMatchesEnforcedClamp(t *testing.T) {
	t.Parallel()
	def := tool.DefListDir()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir properties = %T, want map[string]any", def.Parameters["properties"])
	}
	depth, ok := props["depth"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir missing depth property; got properties: %v", props)
	}
	desc, _ := depth["description"].(string)
	if !descriptionMentions(desc, execenv.MaxListDirDepth) {
		t.Errorf("list_dir depth description should state the enforced clamp of %d, got: %q", execenv.MaxListDirDepth, desc)
	}
}

// TestListDirToolStopsTheWalkAtTheRenderedCharacterBudget pins the tool-level
// half of the character contract: the walk the tool budgets must stop at the
// same rendered-size bound the footer's page enforces, so a page that fills
// the character budget well before the entry limit reports the walk's own
// stop position instead of walking on toward a page it will never render.
func TestListDirToolStopsTheWalkAtTheRenderedCharacterBudget(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	root := t.TempDir()
	// Seventy 250-character names: each renders as 266 budgeted characters,
	// so the 16k-character page fits 60 entries and the walk stops on the
	// 61st as its lookahead.
	for i := 1; i <= 70; i++ {
		name := fmt.Sprintf("long%04d%s", i, strings.Repeat("x", 242))
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := execenv.NewLocalExecutionEnvironment(root)

	res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root})
	if res.IsError {
		t.Fatalf("list_dir over long names errored: %s", res.Output)
	}
	_, footer := listdirBudget_body(res.Output)
	if !strings.Contains(footer, "list_dir(offset=60)") {
		t.Fatalf("footer must offer the next page where the rendered page cut:\n%s", footer)
	}
	if !descriptionMentions(footer, 61) {
		t.Fatalf("footer must report the walk's stop position of 61 (60 rendered entries plus the lookahead):\n%s", footer)
	}
	if descriptionMentions(footer, 70) {
		t.Fatalf("footer claimed the exhaustive total of 70 from a walk the character budget stopped at 61:\n%s", footer)
	}
}

func TestListDirToolUsesProviderWireNameInPaginationFooter(t *testing.T) {
	t.Parallel()
	env, root := listdirBudget_flat(t)
	sess := newSession(t, withDir(root), withProfile(newGeminiProfile("gemini-2.5-pro")))

	shallow := listdirBudget_call(t.Context(), t, sess.reg, env, map[string]any{"path": root, "limit": 2.0, "depth": 1.0})
	if shallow.IsError {
		t.Fatalf("list_dir on Gemini profile errored: %s", shallow.Output)
	}
	_, shallowFooter := listdirBudget_body(shallow.Output)
	if strings.Count(shallowFooter, "list_directory(offset=2)") != 1 {
		t.Fatalf("depth=1 Gemini pagination footer must carry one wire-name next-page call, got:\n%s", shallowFooter)
	}
	if strings.Contains(shallowFooter, "list_dir(") {
		t.Fatalf("Gemini pagination footer leaked canonical list_dir name:\n%s", shallowFooter)
	}

	deep := listdirBudget_call(t.Context(), t, sess.reg, env, map[string]any{"path": root, "limit": 2.0, "depth": 2.0})
	if deep.IsError {
		t.Fatalf("depth=2 list_dir on Gemini profile errored: %s", deep.Output)
	}
	_, deepFooter := listdirBudget_body(deep.Output)
	if len(deepFooter) <= len(shallowFooter) {
		t.Fatalf("depth=2 footer should add recursive guidance absent at depth=1:\ndepth=1: %s\ndepth=2: %s", shallowFooter, deepFooter)
	}
	if strings.Count(deepFooter, "list_directory(offset=2)") != 2 {
		t.Fatalf("depth=2 Gemini pagination footer must use wire name in both header and note, got:\n%s", deepFooter)
	}
	if strings.Contains(deepFooter, "list_dir(") {
		t.Fatalf("depth=2 Gemini pagination footer leaked canonical list_dir name:\n%s", deepFooter)
	}
}

// Arm-selection tests for the optional execenv budget capabilities. Each
// capability must be asserted on its own: the glob tool's budgeted arm and
// list_dir's budgeted walk are independent, so an environment that implements
// only one must still take that one while the other tool falls back. Merging
// the two into a single multi-method interface would silently drop both
// budgeted paths for such a double, which these tests catch at the tool
// boundary rather than inside execenv.

// globBudgetOnlyEnv implements execenv.GlobBudgeter and nothing else: its
// ListDirectory is the plain ExecutionEnvironment entry the fallback calls.
type globBudgetOnlyEnv struct {
	agenttest.FakeEnv
	globBudgetCalls int
	legacyListCalls int
}

func (e *globBudgetOnlyEnv) GlobWithBudget(_ context.Context, _, _ string, _ bool, _ *execenv.GlobBudget) ([]string, int, error) {
	e.globBudgetCalls++
	return nil, 0, nil
}

func (e *globBudgetOnlyEnv) ListDirectory(_ string, _ int) ([]execenv.DirEntry, error) {
	e.legacyListCalls++
	return nil, nil
}

// dirListBudgetOnlyEnv implements execenv.DirListBudgeter and nothing else:
// its Glob is the plain ExecutionEnvironment entry the fallback calls.
type dirListBudgetOnlyEnv struct {
	agenttest.FakeEnv
	plainGlobCalls  int
	listBudgetCalls int
}

func (e *dirListBudgetOnlyEnv) ListDirectoryWithBudget(_ context.Context, _ string, _ int, _ *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	e.listBudgetCalls++
	return nil, nil
}

func (e *dirListBudgetOnlyEnv) Glob(_ context.Context, _, _ string, _ ...bool) ([]string, error) {
	e.plainGlobCalls++
	return nil, nil
}

// TestGlobAndListDirBudgetsAreIndependentArms proves each budget capability
// selects its own tool arm: an environment implementing only one of them takes
// the budgeted arm for that tool and the legacy path for the other, in both
// directions.
func TestGlobAndListDirBudgetsAreIndependentArms(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)

	// GlobWithBudget only: glob is budgeted, list_dir walks the legacy path.
	globOnly := &globBudgetOnlyEnv{}
	if res := w3sub_call(t, reg, globOnly, "glob", map[string]any{"pattern": "*.go", "path": "."}); res.IsError {
		t.Fatalf("glob with a GlobBudgeter-only environment: %v", res.Output)
	}
	if res := w3sub_call(t, reg, globOnly, "list_dir", map[string]any{"path": ".", "depth": 1}); res.IsError {
		t.Fatalf("list_dir with a GlobBudgeter-only environment: %v", res.Output)
	}
	if globOnly.globBudgetCalls != 1 {
		t.Fatalf("glob called GlobWithBudget %d times, want 1: the budgeted arm must be selected on its own", globOnly.globBudgetCalls)
	}
	if globOnly.legacyListCalls != 1 {
		t.Fatalf("list_dir called the legacy ListDirectory %d times, want 1: it must not require the glob capability", globOnly.legacyListCalls)
	}

	// ListDirectoryWithBudget only: list_dir is budgeted, glob falls back.
	listOnly := &dirListBudgetOnlyEnv{}
	if res := w3sub_call(t, reg, listOnly, "glob", map[string]any{"pattern": "*.go", "path": "."}); res.IsError {
		t.Fatalf("glob with a DirListBudgeter-only environment: %v", res.Output)
	}
	if res := w3sub_call(t, reg, listOnly, "list_dir", map[string]any{"path": ".", "depth": 1}); res.IsError {
		t.Fatalf("list_dir with a DirListBudgeter-only environment: %v", res.Output)
	}
	if listOnly.plainGlobCalls != 1 {
		t.Fatalf("glob called the plain Glob %d times, want 1: it must not require the list capability", listOnly.plainGlobCalls)
	}
	if listOnly.listBudgetCalls != 1 {
		t.Fatalf("list_dir called ListDirectoryWithBudget %d times, want 1: the budgeted walk must be selected on its own", listOnly.listBudgetCalls)
	}
}

func TestS3Cov_ShellTools_ListGrepGlob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"alpha.go":     "package main\nfunc needleFn() {}\n",
		"beta.txt":     "no match here\n",
		"sub/gamma.go": "package sub\n// needleFn referenced\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newSession(t, withDir(dir))

	t.Run("list_dir", func(t *testing.T) {
		res := s3cov_exec(t, s, "list_dir", `{"path":".","depth":1}`)
		if res.IsError {
			t.Fatalf("list_dir error: %v", res.Output)
		}
		out := res.Output
		if !strings.Contains(out, "alpha.go") || !strings.Contains(out, "sub/") {
			t.Fatalf("list_dir output: %s", out)
		}
	})

	t.Run("grep", func(t *testing.T) {
		res := s3cov_exec(t, s, "grep", `{"pattern":"needleFn","path":"."}`)
		if res.IsError {
			t.Fatalf("grep error: %v", res.Output)
		}
		if !strings.Contains(res.Output, "needleFn") {
			t.Fatalf("grep output: %s", res.Output)
		}
	})

	t.Run("glob", func(t *testing.T) {
		res := s3cov_exec(t, s, "glob", `{"pattern":"**/*.go","path":"."}`)
		if res.IsError {
			t.Fatalf("glob error: %v", res.Output)
		}
		if !strings.Contains(res.Output, ".go") {
			t.Fatalf("glob output: %s", res.Output)
		}
	})
}

// TestS3Cov_GlobTool_FullyExcludedResultExplainsRatherThanEmpties proves D2 at
// the tool-registration boundary (not just execenv's Glob/GlobWithExclusions):
// a glob call whose only candidate matches all live under a gitignored
// directory must return an explanatory message through the actual "glob"
// tool's Exec, not a bare "" that a model can't distinguish from "nothing
// matched at all".
func TestS3Cov_GlobTool_FullyExcludedResultExplainsRatherThanEmpties(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"node_modules/**/*.js","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	if res.Output == "" {
		t.Fatal("expected an explanatory message for a fully-excluded glob, got a bare empty string")
	}
	if !strings.Contains(res.Output, "0 matches") || !strings.Contains(res.Output, "include_ignored") {
		t.Fatalf("expected an exclusion explanation naming include_ignored, got: %q", res.Output)
	}

	// Sanity: include_ignored=true actually finds the match, proving the
	// explanation's own suggestion works.
	res = s3cov_exec(t, s, "glob", `{"pattern":"node_modules/**/*.js","path":".","include_ignored":true}`)
	if res.IsError {
		t.Fatalf("glob include_ignored error: %v", res.Output)
	}
	if !strings.Contains(res.Output, "index.js") {
		t.Fatalf("expected include_ignored=true to find the match, got: %q", res.Output)
	}
}

// TestS3Cov_GlobTool_TruncationNoteNamesTheCapWithoutDroppingMatches proves
// the glob tool boundary surfaces GlobBudgeter's truncation (#497): when a
// glob call hits the match cap, the tool result must still contain every
// match collected before the cap tripped *and* say the listing was capped,
// so a model cannot mistake a partial result for the whole answer. A bare
// strings.Join(matches, "\n") is indistinguishable from an uncapped result,
// which is exactly the failure mode this guards against.
//
// This drives the real environment rather than a fake: GlobBudget's
// truncation accounting is only ever mutated from inside package execenv, so
// a fake outside it has no way to make a caller-supplied budget report
// truncation without actually tripping the walk. Not parallel: it lowers
// execenv's package-level match cap for its duration.
func TestS3Cov_GlobTool_TruncationNoteNamesTheCapWithoutDroppingMatches(t *testing.T) {
	dir := t.TempDir()

	const capAt = 7
	const fileCount = capAt + 3
	names := make([]string, fileCount)
	for i := range names {
		// Digit-free names: the cap-number assertion below must be satisfiable
		// only by the note, never by a filename that happens to contain the
		// cap's digits.
		names[i] = fmt.Sprintf("match%c%c.txt", 'a'+i/26, 'a'+i%26)
		if err := os.WriteFile(filepath.Join(dir, names[i]), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(execenv.SetMaxGlobMatchesForTesting(capAt))

	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"*.txt","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	// The note is a separate section after a blank line, so splitting there is
	// what tells "matches plus a note" apart from a bare match list. Asserting
	// on the whole output instead would let a match list with no note at all
	// satisfy every check below.
	matchList, note, hasNote := strings.Cut(res.Output, "\n\n")
	if !hasNote || strings.TrimSpace(note) == "" {
		t.Fatalf("truncated glob result carries no note, so a model cannot tell truncation happened: %q", res.Output)
	}
	for _, name := range names[:capAt] {
		if !strings.Contains(matchList, name) {
			t.Fatalf("truncated glob result dropped match %q: %q", name, res.Output)
		}
	}
	if !strings.Contains(note, strconv.Itoa(capAt)) {
		t.Fatalf("the truncation note does not name the cap (%d): %q", capAt, note)
	}
}

// globMarkdownMatches writes one file per name into a fresh workspace and
// returns the sorted result lines of a glob over the workspace's Markdown files.
func globMarkdownMatches(t *testing.T, names ...string) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"*.md","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	lines := strings.Split(res.Output, "\n")
	slices.Sort(lines)
	return dir, lines
}

// TestS3Cov_GlobTool_QuotesAControlCharacterPath pins the glob tool to the
// one-path-per-line naming grep uses (#4156): a matched name holding a
// newline is written as a JSON string on one line, so it never prints as two
// results neither of which names a real file.
func TestS3Cov_GlobTool_QuotesAControlCharacterPath(t *testing.T) {
	t.Parallel()
	const badName = "bad\nname.md"
	dir, lines := globMarkdownMatches(t, badName, "ok.md")
	want := []string{execenv.QuoteControlPath(filepath.Join(dir, badName)), filepath.Join(dir, "ok.md")}
	slices.Sort(want)
	if !slices.Equal(lines, want) {
		t.Fatalf("glob lines = %q, want %q", lines, want)
	}
}

// Issue #4526: a colon is ordinary in a glob path; only a grep result's
// path:line:text form needs quoting. Quoting here would turn every Windows
// drive-letter match, and any match under a colon-bearing root, into non-path
// text a model cannot pass back to read_file or apply_patch.
func TestS3Cov_GlobTool_KeepsAColonPathRaw(t *testing.T) {
	t.Parallel()
	const colonName = "a:1:b.md"
	dir, lines := globMarkdownMatches(t, colonName, "ok.md")
	want := []string{filepath.Join(dir, colonName), filepath.Join(dir, "ok.md")}
	slices.Sort(want)
	if !slices.Equal(lines, want) {
		t.Fatalf("glob lines = %q, want raw paths %q", lines, want)
	}
}

// glob surfaces an environment error from its lookup.
func TestW3Sub_RegisterShellTools_GlobError(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	res := w3sub_call(t, reg, &captureEnv{wd: "/work"}, "glob", map[string]any{
		"pattern": "*.go", "path": "/work",
	})
	if !res.IsError {
		t.Fatalf("expected a glob error, got: %q", res.Output)
	}
}
