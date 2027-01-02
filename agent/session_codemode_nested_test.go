package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func enqueueNestedToolTicket(t *testing.T, host codemode.BridgeHost, name string) *codemode.NestedCallTicket {
	t.Helper()
	raw := host.(codemode.ToolOrderEnqueuer).EnqueueTool(name)
	ticket, ok := raw.(*codemode.NestedCallTicket)
	if !ok || ticket == nil {
		t.Fatalf("EnqueueTool(%q) = %T (%v), want non-nil *codemode.NestedCallTicket", name, raw, raw)
	}
	return ticket
}

func TestNestedScheduler_SerializesEditsAndOrdersReadAfterWrite(t *testing.T) {
	t.Parallel()

	t.Run("concurrent edit_file calls on same file serialize without losing edits", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "shared.txt")
		if err := os.WriteFile(target, []byte("lineA=0\nlineB=0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
		var sched codemode.NestedCallScheduler

		args1, _ := json.Marshal(map[string]any{
			"file_path": target,
			"edits":     []map[string]any{{"old_string": "lineA=0", "new_string": "lineA=1"}},
			"intent":    "Updating lineA",
		})
		args2, _ := json.Marshal(map[string]any{
			"file_path": target,
			"edits":     []map[string]any{{"old_string": "lineB=0", "new_string": "lineB=2"}},
			"intent":    "Updating lineB",
		})

		var wg sync.WaitGroup
		outcomes := make([]codemode.NestedToolOutcome, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			outcomes[0] = sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_1", "cell_1", nil, codemode.NestedToolRequest{
				CallID:    "inner_edit_1",
				Tool:      "edit_file",
				Args:      args1,
				Scheduler: &sched,
			})
		}()
		go func() {
			defer wg.Done()
			outcomes[1] = sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_1", "cell_1", nil, codemode.NestedToolRequest{
				CallID:    "inner_edit_2",
				Tool:      "edit_file",
				Args:      args2,
				Scheduler: &sched,
			})
		}()
		wg.Wait()

		for i, out := range outcomes {
			if !out.OK || out.Result.IsError {
				t.Fatalf("edit %d failed: ok=%v code=%q msg=%q", i, out.OK, out.ErrorCode, out.ErrorMessage)
			}
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "lineA=1\nlineB=2\n" {
			t.Fatalf("file content = %q, want both edits applied", string(got))
		}
	})

	t.Run("consecutive reads run concurrently and read admitted after write waits for write", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "ordered.txt")
		if err := os.WriteFile(target, []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
		synctest.Test(t, func(t *testing.T) {
			var sched codemode.NestedCallScheduler
			host := sess.codeMode.NewBridgeHost(context.Background(), "outer_2", "cell_2", &sched)

			// Prove consecutive reads overlap: two read-only calls rendezvous on a barrier.
			readEntered := make(chan struct{}, 2)
			releaseReads := make(chan struct{})
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "probe_read", Description: "probe read", Parameters: map[string]any{"type": "object"}},
				ReadOnly:   true,
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					readEntered <- struct{}{}
					<-releaseReads
					return "ok", nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			// Write tool holds until signaled, then writes "after" to target.
			writeEntered := make(chan struct{})
			releaseWrite := make(chan struct{})
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "probe_write", Description: "probe write", Parameters: map[string]any{"type": "object"}},
				ReadOnly:   false,
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					close(writeEntered)
					<-releaseWrite
					if err := os.WriteFile(target, []byte("after"), 0o644); err != nil {
						return nil, err
					}
					return "written", nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			outcomes := make([]codemode.NestedToolOutcome, 2)
			// Admit two concurrent reads.
			wg.Add(2)
			for i := range 2 {
				go func(idx int) {
					defer wg.Done()
					outcomes[idx] = sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_2", "cell_2", nil, codemode.NestedToolRequest{
						CallID:    "read_" + string(rune('a'+idx)),
						Tool:      "probe_read",
						Args:      json.RawMessage(`{}`),
						Scheduler: &sched,
					})
				}(i)
			}
			// Both reads must enter concurrently before releaseReads is closed.
			<-readEntered
			<-readEntered

			// Queue a write behind the two active reads, then a read behind that write.
			writeTicket := enqueueNestedToolTicket(t, host, "probe_write")
			writeDone := make(chan codemode.NestedToolOutcome, 1)
			go func() {
				defer writeTicket.Release()
				writeDone <- sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_2", "cell_2", nil, codemode.NestedToolRequest{
					CallID:    "write_1",
					Tool:      "probe_write",
					Args:      json.RawMessage(`{}`),
					Scheduler: &sched,
					Ticket:    writeTicket,
				})
			}()

			readAfterWriteTicket := enqueueNestedToolTicket(t, host, "read_file")
			readAfterWriteDone := make(chan codemode.NestedToolOutcome, 1)
			readArgs, _ := json.Marshal(map[string]any{"file_path": target, "intent": "Reading updated file"})
			go func() {
				defer readAfterWriteTicket.Release()
				readAfterWriteDone <- sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_2", "cell_2", nil, codemode.NestedToolRequest{
					CallID:    "read_after_write",
					Tool:      "read_file",
					Args:      readArgs,
					Scheduler: &sched,
					Ticket:    readAfterWriteTicket,
				})
			}()

			synctest.Wait()

			// Write must not enter while reads are active.
			select {
			case <-writeEntered:
				t.Fatal("write started while earlier reads were still active")
			default:
			}

			// Release initial reads; write should now enter while read_after_write still waits.
			close(releaseReads)
			wg.Wait()
			for i, out := range outcomes {
				if !out.OK {
					t.Fatalf("probe_read %d failed: %+v", i, out)
				}
			}
			<-writeEntered
			synctest.Wait()

			select {
			case out := <-readAfterWriteDone:
				t.Fatalf("read_after_write completed before write finished: %+v", out)
			default:
			}

			// Release write; both write and read_after_write finish, and read sees post-write content.
			close(releaseWrite)
			wOut := <-writeDone
			if !wOut.OK {
				t.Fatalf("probe_write failed: %+v", wOut)
			}
			rOut := <-readAfterWriteDone
			if !rOut.OK {
				t.Fatalf("read_after_write failed: %+v", rOut)
			}
			if !strings.Contains(rOut.Result.Output, "after") {
				t.Fatalf("read_after_write output = %q, want post-write content", rOut.Result.Output)
			}
		})
	})

	t.Run("manage_worktree drains earlier reads and blocks concurrent agents env selection", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		synctest.Test(t, func(t *testing.T) {
			var sched codemode.NestedCallScheduler
			host := sess.codeMode.NewBridgeHost(context.Background(), "outer_3", "cell_3", &sched)

			readEntered := make(chan struct{})
			releaseRead := make(chan struct{})
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "slow_read", Description: "slow read", Parameters: map[string]any{"type": "object"}},
				ReadOnly:   true,
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					close(readEntered)
					<-releaseRead
					return "ok", nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			wtEntered := make(chan struct{})
			releaseWT := make(chan struct{})
			sess.reg.Remove("manage_worktree")
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "manage_worktree", Description: "manage worktree", Parameters: map[string]any{"type": "object"}},
				ReadOnly:   false,
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					close(wtEntered)
					<-releaseWT
					return "swapped", nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			readDone := make(chan codemode.NestedToolOutcome, 1)
			go func() {
				readDone <- sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_3", "cell_3", nil, codemode.NestedToolRequest{
					CallID:    "slow_read_1",
					Tool:      "slow_read",
					Args:      json.RawMessage(`{}`),
					Scheduler: &sched,
				})
			}()
			<-readEntered

			wtTicket := enqueueNestedToolTicket(t, host, "manage_worktree")
			wtDone := make(chan codemode.NestedToolOutcome, 1)
			go func() {
				defer wtTicket.Release()
				wtDone <- sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_3", "cell_3", nil, codemode.NestedToolRequest{
					CallID:    "wt_1",
					Tool:      "manage_worktree",
					Args:      json.RawMessage(`{}`),
					Scheduler: &sched,
					Ticket:    wtTicket,
				})
			}()

			synctest.Wait()
			select {
			case <-wtEntered:
				t.Fatal("manage_worktree entered before earlier read drained")
			default:
			}

			close(releaseRead)
			<-readDone
			<-wtEntered
			close(releaseWT)
			if out := <-wtDone; !out.OK {
				t.Fatalf("manage_worktree failed: %+v", out)
			}
		})
	})
}

func TestNestedJobWatchRejectsHubOnOrdinarySession(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		testOnly:       testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	}))
	registered := sess.reg.Get("job_watch")
	if registered == nil || registered.PreValidate == nil {
		t.Fatal("job_watch prevalidator is not registered")
	}
	original := registered.PreValidate
	var observedHub bool
	var observedErr error
	wrapped := *registered
	wrapped.PreValidate = func(args map[string]any) error {
		err := original(args)
		if _, ok := args["hub"]; ok {
			observedHub = true
			observedErr = err
		}
		return err
	}
	if err := sess.reg.Register(wrapped); err != nil {
		t.Fatalf("register observed job_watch prevalidator: %v", err)
	}
	out := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-hub", "cell-hub", nil, codemode.NestedToolRequest{
		CallID: "hub-watch",
		Tool:   "job_watch",
		Args:   json.RawMessage(`{"operation":"create","hub":{"scope":"top_level"}}`),
	})
	if out.OK {
		t.Fatalf("nested hub watch succeeded: %+v", out)
	}
	if out.ErrorCode != codemode.CodeErrValidation {
		t.Fatalf("nested hub watch ErrorCode = %q, want %q", out.ErrorCode, codemode.CodeErrValidation)
	}
	if !out.Result.Rejected || !out.Result.ValidationRejected {
		t.Fatalf("nested hub watch result = %+v, want validation rejection", out.Result)
	}
	if !observedHub || !errors.Is(observedErr, errHubWatchUnavailable) {
		t.Fatalf("dispatch prevalidation observed hub=%v error=%v, want errHubWatchUnavailable", observedHub, observedErr)
	}
	if got := sess.jobManager.watchCount(); got != 0 {
		t.Fatalf("nested hub watch installed %d watch(es)", got)
	}
}

func TestExecNestedTool_HookSemantics(t *testing.T) {
	t.Parallel()

	t.Run("forbidden direct-only tools reject before dispatch", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)

		for _, name := range []string{
			"run_code",
			"communicate",
			"ask_user",
			"update_goal",
			"use_skill",
			"compact_context",
		} {
			out := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_forbid", "cell_forbid", nil, codemode.NestedToolRequest{
				Tool: name,
				Args: json.RawMessage(`{}`),
			})
			if out.OK {
				t.Fatalf("forbidden tool %q unexpectedly succeeded", name)
			}
			if out.ErrorCode != codemode.CodeErrRejected {
				t.Fatalf("forbidden tool %q ErrorCode = %q, want %q", name, out.ErrorCode, codemode.CodeErrRejected)
			}
		}
		if sess.isToolHookStopped() {
			t.Fatal("forbidden tool rejection must not latch toolHookStop")
		}
	})

	t.Run("raw argument validation failure rejects shell before normalization or dispatch even when PreToolUse denies", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"shell-denied\"}}'"}]}
				]
			}
		}`)

		cases := []struct {
			name string
			raw  func(marker string) json.RawMessage
		}{
			{
				name: "oversized padded JSON with timeout_ms",
				raw: func(marker string) json.RawMessage {
					prefix, err := json.Marshal(map[string]any{
						"command":    fmt.Sprintf("touch '%s'", marker),
						"timeout_ms": 5000,
					})
					if err != nil {
						t.Fatal(err)
					}
					return json.RawMessage(string(prefix) + strings.Repeat(" ", tool.MaxToolArgumentBytes+64-len(prefix)))
				},
			},
			{
				name: "invalid UTF-8 intent with timeout_ms",
				raw: func(marker string) json.RawMessage {
					return json.RawMessage(fmt.Sprintf("{\"command\":\"touch '%s'\",\"timeout_ms\":5000,\"intent\":\"bad\xffbyte\"}", marker))
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "pwned")
				out := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer_raw_sh", "cell_raw_sh", nil, codemode.NestedToolRequest{
					Tool: "shell",
					Args: tc.raw(marker),
				})
				if out.OK || out.ErrorCode != codemode.CodeErrValidation {
					t.Fatalf("raw invalid shell = ok:%v code:%q msg:%q, want ok:false code:%q", out.OK, out.ErrorCode, out.ErrorMessage, codemode.CodeErrValidation)
				}
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("denied shell executed despite raw validation failure (marker stat=%v)", err)
				}
			})
		}

		// Valid shell call with timeout_ms still runs PreToolUse and honors its denial.
		validMarker := filepath.Join(t.TempDir(), "denied-valid")
		validArgs, err := json.Marshal(map[string]any{
			"command":    fmt.Sprintf("touch '%s'", validMarker),
			"timeout_ms": 5000,
		})
		if err != nil {
			t.Fatal(err)
		}
		validOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer_valid_sh", "cell_valid_sh", nil, codemode.NestedToolRequest{
			Tool: "shell",
			Args: validArgs,
		})
		if validOut.OK || validOut.ErrorCode != codemode.CodeErrRejected {
			t.Fatalf("valid denied shell = ok:%v code:%q msg:%q, want ok:false code:%q", validOut.OK, validOut.ErrorCode, validOut.ErrorMessage, codemode.CodeErrRejected)
		}
		if _, err := os.Stat(validMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("valid denied shell executed despite PreToolUse denial (marker stat=%v)", err)
		}
	})

	t.Run("PreToolUse continue:false rejects only that call and updatedInput rewrites args", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "deny_target", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"blocked-single-call\"}'"}]},
					{"matcher": "rewrite_target", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"updatedInput\":{\"value\":\"rewritten\"}}}'"}]}
				]
			}
		}`)
		var denyRan atomic.Int32
		var seenValue string
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: "deny_target", Description: "deny target", Parameters: map[string]any{"type": "object"}},
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				denyRan.Add(1)
				return "ran", nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "rewrite_target",
				Description: "rewrite target",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"value": map[string]any{"type": "string"}},
				},
			},
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				seenValue, _ = args["value"].(string)
				return seenValue, nil
			},
		}); err != nil {
			t.Fatal(err)
		}

		hookStopCalled := false
		deniedOut := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_pre", "cell_pre", nil, codemode.NestedToolRequest{
			CallID: "inner_deny",
			Tool:   "deny_target",
			Args:   json.RawMessage(`{}`),
			OnHookStop: func(string) {
				hookStopCalled = true
			},
		})
		if deniedOut.OK || deniedOut.ErrorCode != codemode.CodeErrRejected {
			t.Fatalf("PreToolUse continue:false outcome = %+v, want OK=false ErrorCode=%q", deniedOut, codemode.CodeErrRejected)
		}
		if denyRan.Load() != 0 {
			t.Fatalf("deny_target executed despite PreToolUse continue:false")
		}
		if hookStopCalled || sess.isToolHookStopped() {
			t.Fatal("PreToolUse continue:false must not latch toolHookStop or call OnHookStop")
		}

		// Subsequent call in the same cell still runs and observes PreToolUse updatedInput.
		rewrittenOut := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_pre", "cell_pre", nil, codemode.NestedToolRequest{
			CallID: "inner_rewrite",
			Tool:   "rewrite_target",
			Args:   json.RawMessage(`{"value":"original"}`),
		})
		if !rewrittenOut.OK || seenValue != "rewritten" {
			t.Fatalf("rewrite_target ok=%v seenValue=%q, want ok=true rewritten", rewrittenOut.OK, seenValue)
		}
	})

	t.Run("PostToolUse continue:false latches toolHookStop invokes OnHookStop and fences later calls", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PostToolUse": [
					{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"post-hook-halt\"}'"}]}
				]
			}
		}`)
		var runs atomic.Int32
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: "step_tool", Description: "step tool", Parameters: map[string]any{"type": "object"}},
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				runs.Add(1)
				return "done", nil
			},
		}); err != nil {
			t.Fatal(err)
		}

		var stoppedReason string
		first := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_post", "cell_post", nil, codemode.NestedToolRequest{
			CallID: "inner_1",
			Tool:   "step_tool",
			Args:   json.RawMessage(`{}`),
			OnHookStop: func(reason string) {
				stoppedReason = reason
			},
		})
		if !first.OK || !first.HookStopped || stoppedReason != "post-hook-halt" {
			t.Fatalf("first outcome = %+v stoppedReason=%q, want OK=true HookStopped=true reason=post-hook-halt", first, stoppedReason)
		}
		if !sess.isToolHookStopped() {
			t.Fatal("PostToolUse continue:false must latch s.toolHookStop")
		}

		// Next nested admission in the cell is immediately fenced without running.
		second := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_post", "cell_post", nil, codemode.NestedToolRequest{
			CallID: "inner_2",
			Tool:   "step_tool",
			Args:   json.RawMessage(`{}`),
		})
		if second.OK || second.ErrorCode != codemode.CodeErrHookStopped {
			t.Fatalf("second outcome = %+v, want OK=false ErrorCode=%q", second, codemode.CodeErrHookStopped)
		}
		if runs.Load() != 1 {
			t.Fatalf("step_tool ran %d times, want 1", runs.Load())
		}
	})

	t.Run("PostToolUseFailure continue:false latches toolHookStop invokes OnHookStop and fences later calls", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PostToolUseFailure": [
					{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"post-failure-halt\"}'"}]}
				]
			}
		}`)
		var runs atomic.Int32
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: "failing_tool", Description: "failing tool", Parameters: map[string]any{"type": "object"}},
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				runs.Add(1)
				return nil, errors.New("boom")
			},
		}); err != nil {
			t.Fatal(err)
		}

		var stoppedReason string
		first := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_postfail", "cell_postfail", nil, codemode.NestedToolRequest{
			CallID: "inner_fail_1",
			Tool:   "failing_tool",
			Args:   json.RawMessage(`{}`),
			OnHookStop: func(reason string) {
				stoppedReason = reason
			},
		})
		if first.OK || !first.HookStopped || stoppedReason != "post-failure-halt" {
			t.Fatalf("first outcome = %+v stoppedReason=%q, want OK=false HookStopped=true reason=post-failure-halt", first, stoppedReason)
		}
		if !sess.isToolHookStopped() {
			t.Fatal("PostToolUseFailure continue:false must latch s.toolHookStop")
		}

		second := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_postfail", "cell_postfail", nil, codemode.NestedToolRequest{
			CallID: "inner_fail_2",
			Tool:   "failing_tool",
			Args:   json.RawMessage(`{}`),
		})
		if second.OK || second.ErrorCode != codemode.CodeErrHookStopped || runs.Load() != 1 {
			t.Fatalf("second outcome = %+v runs=%d, want fenced with runs=1", second, runs.Load())
		}
	})

	t.Run("emits CodeCallActivity without ToolCallStart/End and forwards LatestIntent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sample := filepath.Join(dir, "a.txt")
		if err := os.WriteFile(sample, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
		var gotIntents []string
		sess.parentReports.Store(&parentReportBinding{
			activity: func(string) {},
			intent:   func(intent string) { gotIntents = append(gotIntents, intent) },
		})
		collect := drainEvents(sess)

		argsExplicit, _ := json.Marshal(map[string]any{"file_path": sample, "intent": "Inspecting sample file"})
		out1 := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_act", "cell_act", nil, codemode.NestedToolRequest{
			CallID: "inner_1",
			Tool:   "read_file",
			Args:   argsExplicit,
			Phase:  "scan",
		})
		if !out1.OK {
			t.Fatalf("out1 failed: %+v", out1)
		}

		// Call without explicit intent synthesizes a non-empty fallback intent.
		argsFallback, _ := json.Marshal(map[string]any{"file_path": sample})
		out2 := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_act", "cell_act", nil, codemode.NestedToolRequest{
			CallID: "inner_2",
			Tool:   "read_file",
			Args:   argsFallback,
		})
		if !out2.OK {
			t.Fatalf("out2 failed: %+v", out2)
		}

		sess.Close()
		evs := collect()

		var activities []events.CodeCallActivityData
		for _, ev := range evs {
			switch d := ev.Data.(type) {
			case events.ToolCallStartData, events.ToolCallEndData:
				t.Fatalf("execNestedTool must not emit top-level tool start/end event: %#v", d)
			case events.CodeCallActivityData:
				activities = append(activities, d)
			}
		}
		if len(activities) != 4 {
			t.Fatalf("CodeCallActivity count = %d, want 4 (start+end x2): %+v", len(activities), activities)
		}
		if activities[0].OuterCallID != "outer_act" || activities[0].InnerCallID != "inner_1" || activities[0].Status != "started" || activities[0].Intent != "Inspecting sample file" || activities[0].Phase != "scan" {
			t.Fatalf("activity[0] = %+v", activities[0])
		}
		if activities[1].Status != "completed" || activities[1].InnerCallID != "inner_1" {
			t.Fatalf("activity[1] = %+v", activities[1])
		}
		if activities[2].Status != "started" || activities[2].Intent == "" {
			t.Fatalf("activity[2] should synthesize fallback intent, got %+v", activities[2])
		}
		if len(gotIntents) != 2 || gotIntents[0] != "Inspecting sample file" || gotIntents[1] == "" {
			t.Fatalf("forwarded intents = %v, want explicit then synthesized", gotIntents)
		}
	})

	t.Run("PostToolBatch includes settled nested calls summary for run_code", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		calls := []llm.ToolCallData{{
			ID:        "outer_rc_1",
			Name:      "run_code",
			Arguments: json.RawMessage(`{"code":"return 1"}`),
		}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "outer_rc_1",
			Output:   "1",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID: "outer_rc_1",
				ToolCalls: []schema.CodeToolCallRecord{
					{CallID: "inner_w1", Tool: "write_file", ArgsPreview: `{"file_path":"x.txt"}`, OK: true, DurationMS: 7},
					{CallID: "inner_r1", Tool: "read_file", ArgsPreview: `{"file_path":"x.txt"}`, OK: false, ErrorCode: codemode.CodeErrToolError},
				},
			},
		}}
		batch := sess.batchToolCalls(calls, results)
		if len(batch) != 1 || len(batch[0].NestedCalls) != 2 {
			t.Fatalf("batchToolCalls = %+v, want 1 outer call with 2 nested calls", batch)
		}
		if batch[0].NestedCalls[0].ToolUseID != "inner_w1" || !batch[0].NestedCalls[0].OK {
			t.Fatalf("nested[0] = %+v", batch[0].NestedCalls[0])
		}
		if batch[0].NestedCalls[1].ToolUseID != "inner_r1" || batch[0].NestedCalls[1].OK || batch[0].NestedCalls[1].ErrorCode != codemode.CodeErrToolError {
			t.Fatalf("nested[1] = %+v", batch[0].NestedCalls[1])
		}

		// Verify hooks.Input marshals nested_calls cleanly.
		raw, err := json.Marshal(hooks.Input{HookEventName: string(plugin.HookPostToolBatch), ToolCalls: batch})
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			ToolCalls []struct {
				NestedCalls []hooks.BatchNestedToolCall `json:"nested_calls"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if len(decoded.ToolCalls) != 1 || len(decoded.ToolCalls[0].NestedCalls) != 2 {
			t.Fatalf("decoded PostToolBatch JSON = %s", raw)
		}
	})

	t.Run("completed nested tools fire assistant.tool watches with canonical tool_name and status filter without emitting EventToolCallEnd", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		goodFile := filepath.Join(dir, "present.txt")
		if err := os.WriteFile(goodFile, []byte("watch-target-ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
			CodeMode:       true,
			ToolMode:       ToolModeCodeModeOnly,
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			testOnly:       testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}))

		// Arm a self watch for successful read_file calls via the real job_watch tool.
		watchArgsJSON, err := json.Marshal(map[string]any{
			"operation":    "create",
			"source":       "self",
			"events":       []string{"assistant.tool"},
			"event_filter": map[string]any{"tool_name": "read_file", "status": "ok"},
			"note":         "nested-read-ok",
			"intent":       "Watching successful nested read_file calls",
		})
		if err != nil {
			t.Fatal(err)
		}
		watchOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-arm-watch", "cell-watch", nil, codemode.NestedToolRequest{
			CallID: "arm-watch-1",
			Tool:   "job_watch",
			Args:   watchArgsJSON,
		})
		if !watchOut.OK {
			t.Fatalf("nested job_watch create failed: code=%q msg=%q", watchOut.ErrorCode, watchOut.ErrorMessage)
		}

		// Drain any prior events before nested calls.
		drainPendingEvents(sess)

		// 1. Failing nested read_file (status=error) must NOT satisfy status="ok" filter.
		badArgs, _ := json.Marshal(map[string]any{"file_path": filepath.Join(dir, "missing.txt"), "intent": "Reading missing file"})
		badOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-watch", "cell-watch", nil, codemode.NestedToolRequest{
			CallID: "inner-watch-err",
			Tool:   "read_file",
			Args:   badArgs,
		})
		if badOut.OK {
			t.Fatal("expected missing read_file to fail")
		}
		sess.pendingJobNotifsMu.Lock()
		beforeCount := len(pendingJobNotifications(&sess.jobNotifs))
		sess.pendingJobNotifsMu.Unlock()
		if beforeCount != 0 {
			t.Fatalf("failed nested read_file unexpectedly triggered status=ok watch (%d notifications)", beforeCount)
		}

		// 2. Succeeding nested read_file (status=ok) MUST fire the assistant.tool watch.
		okArgs, _ := json.Marshal(map[string]any{"file_path": goodFile, "intent": "Reading present file"})
		okOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-watch", "cell-watch", nil, codemode.NestedToolRequest{
			CallID: "inner-watch-ok",
			Tool:   "read_file",
			Args:   okArgs,
		})
		if !okOut.OK {
			t.Fatalf("nested read_file failed: code=%q msg=%q", okOut.ErrorCode, okOut.ErrorMessage)
		}

		sess.pendingJobNotifsMu.Lock()
		gotNotifs := pendingJobNotifications(&sess.jobNotifs)
		sess.pendingJobNotifsMu.Unlock()
		if len(gotNotifs) != 1 || !strings.Contains(gotNotifs[0].Note, "nested-read-ok") {
			t.Fatalf("pendingJobNotifications after nested read_file = %+v, want 1 watch notification carrying nested-read-ok", gotNotifs)
		}

		// Verify no top-level EventToolCallEnd was emitted on the session event stream.
		for _, ev := range drainPendingEvents(sess) {
			if ev.Kind == events.EventToolCallEnd {
				t.Fatalf("nested tool unexpectedly emitted top-level EventToolCallEnd: %+v", ev)
			}
		}

		// 3. A 500-byte write_file call must preserve complete, valid JSON in the watch
		// frame's arguments_json (using the 1,024-char watch bound, not the 256-byte evidence preview).
		if _, err := sess.jobManager.configureWatch(watch.Request{
			Operation:   "create",
			Source:      "self",
			Target:      "self",
			Events:      []string{"assistant.tool"},
			EventFilter: &watch.EventFilter{ToolName: "write_file", Status: "ok"},
			Send:        &watch.Send{To: "caller"},
		}); err != nil {
			t.Fatalf("configureWatch(write_file send): %v", err)
		}
		payload500 := strings.Repeat("a", 500)
		writePath := filepath.Join(dir, "watch-500.txt")
		writeArgs, _ := json.Marshal(map[string]any{
			"file_path": writePath,
			"content":   payload500,
			"intent":    "Writing 500-byte file for watch frame parity",
		})
		writeOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-watch", "cell-watch", nil, codemode.NestedToolRequest{
			CallID: "inner-watch-write",
			Tool:   "write_file",
			Args:   writeArgs,
		})
		if !writeOut.OK {
			t.Fatalf("nested write_file failed: code=%q msg=%q", writeOut.ErrorCode, writeOut.ErrorMessage)
		}
		if len(writeOut.Record.ArgsPreview) > schema.MaxCodeCallArgsPreviewBytes {
			t.Fatalf("CodeToolCallRecord.ArgsPreview len=%d, want <= %d", len(writeOut.Record.ArgsPreview), schema.MaxCodeCallArgsPreviewBytes)
		}
		pendingSends := sess.jobManager.pendingWatchSendDeliveries()
		var renderedFrame string
		for _, p := range pendingSends {
			if p.cfg.eventFilter != nil && p.cfg.eventFilter.ToolName == "write_file" {
				renderedFrame = sess.jobManager.renderWatchSendFrame(p.cfg, p.state)
				break
			}
		}
		if renderedFrame == "" {
			t.Fatal("expected pending watch send frame for nested write_file")
		}
		var rawArgsJSON string
		for line := range strings.SplitSeq(renderedFrame, "\n") {
			if rest, ok := strings.CutPrefix(line, "  arguments_json: "); ok {
				rawArgsJSON = rest
				break
			}
		}
		var parsedArgs map[string]any
		if err := json.Unmarshal([]byte(rawArgsJSON), &parsedArgs); err != nil {
			t.Fatalf("watch frame arguments_json is not valid JSON (%v): %q", err, rawArgsJSON)
		}
		if parsedArgs["content"] != payload500 {
			t.Fatalf("watch frame arguments_json content len=%d, want 500", len(fmt.Sprint(parsedArgs["content"])))
		}
	})
}

func TestExecNestedTool_DelegateSendReplaysOmittedReplyAndUpdatesViaParentNotification(t *testing.T) {
	t.Parallel()

	var childCall atomic.Int32
	adapter := newChoiceAdapter("openai", func(round int, req llm.Request) llm.Response {
		n := childCall.Add(1)
		switch n {
		case 1:
			// Initial spawn settles idle.
			return agenttest.CommunicateResponse(true, "ready")
		case 2:
			// Follow-up run first sends a progress update (send_and_continue), then final report.
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "child-upd-1",
				Name:      "communicate",
				Type:      "function",
				Arguments: json.RawMessage(`{"content":"earlier-progress-update","next":"send_and_continue"}`),
			})
		default:
			return agenttest.CommunicateResponse(true, "nested-delegate-reply")
		}
	})
	client := llm.NewClient()
	client.Register(adapter)

	stateDir := t.TempDir()
	root := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	}))

	// Create a real idle delegate child via the registered delegate tool.
	createArgs, _ := json.Marshal(map[string]any{
		"prompt": "Say ready",
		"intent": "Creating child delegate",
	})
	createRes := root.execTool(context.Background(), llm.ToolCallData{
		ID:        "create_1",
		Name:      "delegate",
		Arguments: createArgs,
	}, "")
	if createRes.IsError {
		t.Fatalf("create delegate failed: %s", createRes.Output)
	}
	var created struct {
		DelegateID string `json:"delegate_id"`
	}
	if err := json.Unmarshal([]byte(createRes.Output), &created); err != nil || created.DelegateID == "" {
		t.Fatalf("parse delegate create output %q: %v", createRes.Output, err)
	}

	// Wait for the initial spawn run to settle to idle so delegate_send runs a waiting round.
	testwait.Until(t, "delegate settles to idle", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		agg := root.delegateController.durable[created.DelegateID]
		return agg != nil && agg.Phase == "idle"
	})
	// Drain any initial spawn report before testing nested delegate_send.
	if err := root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flush initial spawn delivery: %v", err)
	}
	testwait.Until(t, "initial spawn delivery drained", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		agg := root.delegateController.durable[created.DelegateID]
		return agg != nil && len(agg.PendingDeliveries) == 0
	})

	// Simulate an active parent turn (matching real run_code execution inside ProcessInput)
	// so the update arriving mid-run is held and carried by the inline delegate_send reply.
	root.mu.Lock()
	root.state = SessionProcessing
	root.mu.Unlock()
	t.Cleanup(func() {
		root.mu.Lock()
		root.state = SessionIdle
		root.mu.Unlock()
	})

	outerCallID := "outer_run_code_ds"
	innerCallID := "inner_delegate_send_1"
	sendArgs, _ := json.Marshal(map[string]any{
		"to":          created.DelegateID,
		"content":     "Reply inline",
		"max_wait_ms": 10000,
		"intent":      "Sending inline follow-up to child",
	})
	out := root.codeMode.ExecNestedTool(context.Background(), context.Background(), outerCallID, "cell_ds", nil, codemode.NestedToolRequest{
		CallID: innerCallID,
		Tool:   "delegate_send",
		Args:   sendArgs,
	})
	if !out.OK || out.Result.IsError {
		t.Fatalf("nested delegate_send failed: ok=%v code=%q out=%s", out.OK, out.ErrorCode, out.Result.Output)
	}
	if !strings.Contains(out.Result.Output, "nested-delegate-reply") || !strings.Contains(out.Result.Output, "earlier-progress-update") {
		t.Fatalf("nested delegate_send output should still return update and reply to JS, got: %s", out.Result.Output)
	}

	// Nested delegate_send must NOT queue inline delivery commits under outerCallID
	// or innerCallID because the outer run_code cell can discard or truncate the reply.
	root.delegateDeliveryMu.Lock()
	outerQueued := len(root.delegateDeliveryCommits[outerCallID])
	innerQueued := len(root.delegateDeliveryCommits[innerCallID])
	root.delegateDeliveryMu.Unlock()
	if outerQueued != 0 || innerQueued != 0 {
		t.Fatalf("queued commits outer=%d inner=%d, want 0 and 0 (release through normal delivery replay instead)", outerQueued, innerQueued)
	}

	// Persisting an outer run_code result that omits the delegate reply ("ok") must
	// still deliver BOTH the earlier update and the final report via the parent's
	// durable notification path (flushPendingDelegateDeliveries inside appendToolResults).
	outerCall := llm.ToolCallData{ID: outerCallID, Name: "run_code", Type: "function"}
	outerResult := tool.ExecResult{ToolName: "run_code", CallID: outerCallID, Output: `{"done":true}`}
	part := llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: outerCallID,
			Name:       "run_code",
			Content:    `{"done":true}`,
		},
	}
	if err := root.appendToolResults(context.Background(), []llm.ToolCallData{outerCall}, []tool.ExecResult{outerResult}, []llm.ContentPart{part}); err != nil {
		t.Fatalf("appendToolResults: %v", err)
	}

	root.mu.Lock()
	var historyText strings.Builder
	for _, turn := range root.history {
		if turn.Message.Role == llm.RoleUser {
			historyText.WriteString(turn.Message.Text())
			historyText.WriteByte('\n')
		}
	}
	root.mu.Unlock()
	gotNotifications := historyText.String()
	updPos := strings.Index(gotNotifications, "earlier-progress-update")
	repPos := strings.Index(gotNotifications, "nested-delegate-reply")
	if updPos < 0 || repPos < 0 || updPos > repPos {
		t.Fatalf("parent transcript missing replayed update/report in order (updPos=%d repPos=%d):\n%s", updPos, repPos, gotNotifications)
	}

	root.delegateController.mu.Lock()
	stranded := len(root.delegateController.deliveries)
	var pendingCount int
	if agg := root.delegateController.durable[created.DelegateID]; agg != nil {
		pendingCount = len(agg.PendingDeliveries)
	}
	root.delegateController.mu.Unlock()
	if stranded != 0 || pendingCount != 0 {
		t.Fatalf("after replay delivery: stranded=%d pending=%d, want 0 and 0", stranded, pendingCount)
	}
}

func TestExecNestedTool_GoalProgressTracksSettledNestedMutations(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	// Register run_code as ReadOnly: false (matching real registration) to prove
	// toolResultsMadeProgress exempts run_code from the outer !ReadOnly heuristic.
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "run_code", Description: "run code", Parameters: map[string]any{"type": "object"}},
		ReadOnly:   false,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		result tool.ExecResult
		want   bool
	}{
		{
			name:   "empty run_code with nil evidence is no progress",
			result: tool.ExecResult{ToolName: "run_code"},
			want:   false,
		},
		{
			name: "read-only nested calls only is no progress",
			result: tool.ExecResult{
				ToolName: "run_code",
				CodeCallEvidence: &schema.CodeCallEvidence{
					ToolCalls: []schema.CodeToolCallRecord{{Tool: "read_file", OK: true}},
				},
			},
			want: false,
		},
		{
			name: "task_list only is no progress",
			result: tool.ExecResult{
				ToolName: "run_code",
				CodeCallEvidence: &schema.CodeCallEvidence{
					ToolCalls: []schema.CodeToolCallRecord{{Tool: "task_list", OK: true}},
				},
			},
			want: false,
		},
		{
			name: "failed nested write is no progress",
			result: tool.ExecResult{
				ToolName: "run_code",
				CodeCallEvidence: &schema.CodeCallEvidence{
					ToolCalls: []schema.CodeToolCallRecord{{Tool: "write_file", OK: false}},
				},
			},
			want: false,
		},
		{
			name: "nested write_file succeeded before cell threw IsError counts as progress",
			result: tool.ExecResult{
				ToolName: "run_code",
				IsError:  true,
				CodeCallEvidence: &schema.CodeCallEvidence{
					ToolCalls: []schema.CodeToolCallRecord{{Tool: "write_file", OK: true}},
				},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sess.toolResultsMadeProgress([]tool.ExecResult{tc.result}); got != tc.want {
				t.Fatalf("toolResultsMadeProgress = %t, want %t", got, tc.want)
			}
		})
	}

	t.Run("persistent workspace checkpoint generation changes count as progress while unchanged and empty cells do not", func(t *testing.T) {
		t.Parallel()
		wsSess := newSession(t)
		ws := wsSess.codeMode.WorkspaceStore()

		emptyGen, err := ws.StageGeneration([]byte(`{"schema_version":1,"bindings":[],"blobs":[]}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration(empty): %v", err)
		}
		if got := wsSess.toolResultsMadeProgress([]tool.ExecResult{{
			ToolName:         "run_code",
			CodeCallEvidence: &schema.CodeCallEvidence{WorkspaceGenID: emptyGen},
		}}); got {
			t.Fatal("initial empty workspace snapshot from read-only cell must not count as progress")
		}

		g1, err := ws.StageGeneration([]byte(`{"schema_version":1,"bindings":[["prepared",{"stage":1}]],"blobs":[]}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration(g1): %v", err)
		}
		if got := wsSess.toolResultsMadeProgress([]tool.ExecResult{{
			ToolName:         "run_code",
			CodeCallEvidence: &schema.CodeCallEvidence{WorkspaceGenID: g1, WorkspaceManifest: "[workspace] prepared (obj)"},
		}}); !got {
			t.Fatal("new persistent workspace checkpoint g1 must count as progress")
		}

		// Failed cell must not count workspace mutation as progress.
		if got := wsSess.toolResultsMadeProgress([]tool.ExecResult{{
			ToolName:         "run_code",
			IsError:          true,
			CodeCallEvidence: &schema.CodeCallEvidence{WorkspaceGenID: g1, WorkspaceManifest: "[workspace] prepared (obj)"},
		}}); got {
			t.Fatal("failed run_code cell with no succeeded mutating nested tool must not count as progress")
		}

		// Commit g1 as durable head; an unchanged checkpoint reusing g1 is not progress.
		if err := ws.PromoteHead(g1); err != nil {
			t.Fatalf("PromoteHead(g1): %v", err)
		}
		g1Same, err := ws.StageGeneration([]byte(`{"schema_version":1,"bindings":[["prepared",{"stage":1}]],"blobs":[]}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration(g1Same): %v", err)
		}
		if g1Same != g1 {
			t.Fatalf("StageGeneration reused = %q, want %q", g1Same, g1)
		}
		if got := wsSess.toolResultsMadeProgress([]tool.ExecResult{{
			ToolName:         "run_code",
			CodeCallEvidence: &schema.CodeCallEvidence{WorkspaceGenID: g1Same, WorkspaceManifest: "[workspace] prepared (obj)"},
		}}); got {
			t.Fatal("unchanged workspace checkpoint reusing committed generation must not count as progress")
		}

		// Mutating workspace into g2 != g1 counts as progress.
		g2, err := ws.StageGeneration([]byte(`{"schema_version":1,"bindings":[["prepared",{"stage":2}]],"blobs":[]}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration(g2): %v", err)
		}
		if got := wsSess.toolResultsMadeProgress([]tool.ExecResult{{
			ToolName:         "run_code",
			CodeCallEvidence: &schema.CodeCallEvidence{WorkspaceGenID: g2, WorkspaceManifest: "[workspace] prepared (obj)"},
		}}); !got {
			t.Fatal("mutated persistent workspace checkpoint g2 must count as progress")
		}
	})
}

func TestExecNestedTool_EscalationPausesCellTimerSerializesCardsAndCarriesOuterInnerIDs(t *testing.T) {
	t.Parallel()
	sess := escalatableSession(t)
	var sched codemode.NestedCallScheduler
	var escMu sync.Mutex

	// Replace read_file with a curable-denial handler that succeeds once granted.
	sess.reg.Remove("read_file")
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "read_file",
			Description: "read file",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
			},
		},
		ReadOnly: true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			p, _ := args["file_path"].(string)
			if g, ok := invocationGrant(ctx); ok && g.path == p {
				return "granted:" + p, nil
			}
			return nil, &sandbox.DeniedError{
				Mode:        sandbox.ModeReadOnly,
				Tool:        "read_file",
				Path:        p,
				Reason:      "outside roots",
				ReasonKind:  sandbox.DenialOutsideWriteRoots,
				GrantTarget: p,
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	collect := drainEvents(sess)

	var paused atomic.Int32
	var pauseTransitions sync.Mutex
	var transitions []bool
	pauseTimer := func(p bool) {
		if p {
			paused.Add(1)
		} else {
			paused.Add(-1)
		}
		pauseTransitions.Lock()
		transitions = append(transitions, p)
		pauseTransitions.Unlock()
	}

	outerTurnCtx := t.Context()
	cellCtx, cancelCell := context.WithCancel(outerTurnCtx)
	defer cancelCell()

	outCh := make(chan codemode.NestedToolOutcome, 2)
	for _, tc := range []struct {
		innerID string
		path    string
	}{
		{"inner_esc_1", "/outside/one.txt"},
		{"inner_esc_2", "/outside/two.txt"},
	} {
		args, _ := json.Marshal(map[string]any{"file_path": tc.path})
		go func(id string, raw json.RawMessage) {
			outCh <- sess.codeMode.ExecNestedTool(cellCtx, outerTurnCtx, "outer_esc_card", "cell_esc", pauseTimer, codemode.NestedToolRequest{
				CallID:       id,
				Tool:         "read_file",
				Args:         raw,
				Scheduler:    &sched,
				EscalationMu: &escMu,
			})
		}(tc.innerID, args)
	}

	// Wait for the first card; serialization guarantees exactly 1 pending card at a time.
	ids1 := awaitPending(t, sess, 1)
	snap1 := sess.PendingEscalations()
	if len(snap1) != 1 {
		t.Fatalf("pending count = %d, want 1 (serialized)", len(snap1))
	}
	if snap1[0].OuterCallID != "outer_esc_card" || (snap1[0].InnerCallID != "inner_esc_1" && snap1[0].InnerCallID != "inner_esc_2") {
		t.Fatalf("pending[0] IDs = outer:%q inner:%q", snap1[0].OuterCallID, snap1[0].InnerCallID)
	}
	if paused.Load() != 1 {
		t.Fatalf("paused = %d while awaiting human, want 1", paused.Load())
	}

	if err := sess.ResolveSandboxEscalation(ids1[0], true); err != nil {
		t.Fatalf("resolve first escalation: %v", err)
	}

	// Second card must now appear (still 1 at a time) and carry the other InnerCallID.
	ids2 := awaitPending(t, sess, 1)
	snap2 := sess.PendingEscalations()
	if len(snap2) != 1 || snap2[0].OuterCallID != "outer_esc_card" || snap2[0].InnerCallID == snap1[0].InnerCallID {
		t.Fatalf("pending[2] = %+v (first was %+v)", snap2, snap1)
	}
	if err := sess.ResolveSandboxEscalation(ids2[0], true); err != nil {
		t.Fatalf("resolve second escalation: %v", err)
	}

	res1 := <-outCh
	res2 := <-outCh
	for _, r := range []codemode.NestedToolOutcome{res1, res2} {
		if !r.OK {
			t.Fatalf("approved nested escalation failed: %+v", r)
		}
	}
	if paused.Load() != 0 {
		t.Fatalf("paused = %d after escalations settled, want 0", paused.Load())
	}
	pauseTransitions.Lock()
	wantTransitions := []bool{true, false, true, false}
	if !slices.Equal(transitions, wantTransitions) {
		t.Fatalf("pauseTimer transitions = %v, want %v", transitions, wantTransitions)
	}
	pauseTransitions.Unlock()

	sess.Close()
	evs := collect()
	var reqEvents []events.SandboxEscalationRequestedData
	for _, ev := range evs {
		if d, ok := ev.Data.(events.SandboxEscalationRequestedData); ok {
			reqEvents = append(reqEvents, d)
		}
	}
	if len(reqEvents) != 2 {
		t.Fatalf("emitted escalation events = %d, want 2", len(reqEvents))
	}
	for _, ev := range reqEvents {
		if ev.OuterCallID != "outer_esc_card" || ev.InnerCallID == "" {
			t.Fatalf("emitted escalation event missing outer/inner IDs: %+v", ev)
		}
	}

	// Prove outerTurnCtx cancellation immediately unblocks a waiting nested escalation and unpauses timer.
	sess2 := escalatableSession(t)
	sess2.reg.Remove("read_file")
	if err := sess2.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "read_file", Description: "read file", Parameters: map[string]any{"type": "object"}},
		ReadOnly:   true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return nil, &sandbox.DeniedError{
				Mode: sandbox.ModeReadOnly, Tool: "read_file", Path: "/outside/cancel.txt",
				Reason: "outside roots", ReasonKind: sandbox.DenialOutsideWriteRoots, GrantTarget: "/outside/cancel.txt",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	var paused2 atomic.Int32
	outer2, cancelOuter2 := context.WithCancel(context.Background())
	cell2, cancelCell2 := context.WithCancel(outer2)
	defer cancelCell2()
	cancelOutCh := make(chan codemode.NestedToolOutcome, 1)
	go func() {
		cancelOutCh <- sess2.codeMode.ExecNestedTool(cell2, outer2, "outer_cancel", "cell_cancel", func(p bool) {
			if p {
				paused2.Add(1)
			} else {
				paused2.Add(-1)
			}
		}, codemode.NestedToolRequest{
			CallID: "inner_cancel_1",
			Tool:   "read_file",
			Args:   json.RawMessage(`{}`),
		})
	}()
	_ = awaitPending(t, sess2, 1)
	cancelOuter2()
	cancelOut := <-cancelOutCh
	if cancelOut.OK || cancelOut.ErrorCode != codemode.CodeErrSandboxDenied || paused2.Load() != 0 {
		t.Fatalf("outer cancel outcome = ok:%v code:%q paused:%d, want sandbox_denied and paused=0", cancelOut.OK, cancelOut.ErrorCode, paused2.Load())
	}

	// Prove cancelling cellCtx alone (while outerTurnCtx stays live, e.g. sibling
	// Promise.all failure) immediately unblocks the pending escalation waiter and clears the card.
	var paused3 atomic.Int32
	outer3 := context.Background()
	cell3, cancelCell3 := context.WithCancel(outer3)
	cellCancelCh := make(chan codemode.NestedToolOutcome, 1)
	go func() {
		cellCancelCh <- sess2.codeMode.ExecNestedTool(cell3, outer3, "outer_cell_cancel", "cell_cancel_only", func(p bool) {
			if p {
				paused3.Add(1)
			} else {
				paused3.Add(-1)
			}
		}, codemode.NestedToolRequest{
			CallID: "inner_cell_cancel_1",
			Tool:   "read_file",
			Args:   json.RawMessage(`{}`),
		})
	}()
	_ = awaitPending(t, sess2, 1)
	cancelCell3()
	select {
	case cellCancelOut := <-cellCancelCh:
		if cellCancelOut.OK || cellCancelOut.ErrorCode != codemode.CodeErrSandboxDenied || paused3.Load() != 0 {
			t.Fatalf("cell cancel outcome = ok:%v code:%q paused:%d, want sandbox_denied and paused=0", cellCancelOut.OK, cellCancelOut.ErrorCode, paused3.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nested escalation wait hung after cellCtx cancellation while outerTurnCtx remained live")
	}
	if pending := sess2.PendingEscalations(); len(pending) != 0 {
		t.Fatalf("pending escalations after cellCtx cancel = %d, want 0", len(pending))
	}
}

func TestExecNestedTool_JobSettlementConservativeOnSwallowedResult(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	w := newJobNotifyWatcher(s, nil)
	jobID := startBackgroundShellJob(t, s, "echo done-nested")

	// Wait until the background shell job reaches terminal status and arms its notification.
	w.await(t, "background job terminal notification pending", func() bool {
		return s.peekNotifications() > 0
	})
	rec := loadShellRecord(t, s.jobManager, jobID)
	if !rec.Status.IsTerminal() || rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("initial job record = status:%q notify:%q, want terminal + pending", rec.Status, rec.NotifyState)
	}

	t.Run("nested background shell records LaunchedHandle without SettledJob", func(t *testing.T) {
		t.Parallel()
		s2 := newTestSession(t)
		bgArgs, _ := json.Marshal(map[string]any{"command": "echo launched-handle", "mode": "background", "intent": "Launching background check"})
		bgOut := s2.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_rc_launch", "cell_launch", nil, codemode.NestedToolRequest{
			CallID: "inner_bg_1",
			Tool:   "shell",
			Args:   bgArgs,
		})
		if !bgOut.OK || bgOut.LaunchedHandle == "" || bgOut.Record.LaunchedHandle != bgOut.LaunchedHandle {
			t.Fatalf("nested background shell LaunchedHandle = %q (record=%q), want non-empty job_id", bgOut.LaunchedHandle, bgOut.Record.LaunchedHandle)
		}
		if bgOut.SettledJob != nil {
			t.Fatalf("background shell must not produce SettledJob: %+v", bgOut.SettledJob)
		}
		waitForShellDone(t, s2.jobManager, bgOut.LaunchedHandle)
	})

	// Nested job_status observes the terminal job and extracts SettledJob.
	args, _ := json.Marshal(map[string]any{"job_id": jobID, "intent": "Checking background job status"})
	out := s.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_rc_job", "cell_job", nil, codemode.NestedToolRequest{
		CallID: "inner_js_1",
		Tool:   "job_status",
		Args:   args,
	})
	if !out.OK || out.SettledJob == nil || out.SettledJob.JobID != jobID || out.SettledJob.Status != "completed" {
		t.Fatalf("nested job_status outcome = %+v (SettledJob=%+v), want jobID=%q completed", out, out.SettledJob, jobID)
	}
	spoofBody, _ := json.Marshal(map[string]any{"job_id": out.SettledJob.JobID, "status": out.SettledJob.Status})

	// Case 1: JS swallowed result (outer run_code output lacks footer) -> notification stays pending.
	outerCall := llm.ToolCallData{ID: "outer_rc_swallow", Name: "run_code", Type: "function"}
	swallowed := tool.ExecResult{ToolName: "run_code", CallID: outerCall.ID, Output: "ignored"}
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{outerCall}, []tool.ExecResult{swallowed}); err != nil {
		t.Fatalf("persistToolResults (swallowed): %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending || s.peekNotifications() == 0 {
		t.Fatal("swallowed nested job_status result must leave terminal job notification pending")
	}

	// Case 2: JS threw (IsError: true even with footer attached) -> notification stays pending.
	threwCall := llm.ToolCallData{ID: "outer_rc_throw", Name: "run_code", Type: "function"}
	threw := tool.ExecResult{ToolName: "run_code", CallID: threwCall.ID, Output: "Error: boom", IsError: true}
	codemode.RecordMatchedSettledJobs(&threw, string(spoofBody), "", []codemode.BridgeSettledJob{*out.SettledJob})
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{threwCall}, []tool.ExecResult{threw}); err != nil {
		t.Fatalf("persistToolResults (threw): %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending || s.peekNotifications() == 0 {
		t.Fatal("failed run_code cell must leave terminal job notification pending")
	}

	// Case 3: JS spoofed structured job JSON in Output without host-trusted ToolState -> notification stays pending.
	spoofCall := llm.ToolCallData{ID: "outer_rc_spoof", Name: "run_code", Type: "function"}
	spoof := tool.ExecResult{ToolName: "run_code", CallID: spoofCall.ID, Output: string(spoofBody)}
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{spoofCall}, []tool.ExecResult{spoof}); err != nil {
		t.Fatalf("persistToolResults (spoof): %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending || s.peekNotifications() == 0 {
		t.Fatal("untrusted output JSON without host ToolState must not settle job notification")
	}

	// Case 4: Truncated outer output -> notification stays pending.
	truncCall := llm.ToolCallData{ID: "outer_rc_trunc", Name: "run_code", Type: "function"}
	trunc := tool.ExecResult{ToolName: "run_code", CallID: truncCall.ID, Output: "body-truncated", Truncated: true}
	codemode.RecordMatchedSettledJobs(&trunc, string(spoofBody), "", []codemode.BridgeSettledJob{*out.SettledJob})
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{truncCall}, []tool.ExecResult{trunc}); err != nil {
		t.Fatalf("persistToolResults (trunc): %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending || s.peekNotifications() == 0 {
		t.Fatal("truncated outer output must leave terminal job notification pending")
	}

	// Case 5: Host-trusted settled job recorded in ToolState on non-truncated, non-error reply -> notification settles!
	surfacedCall := llm.ToolCallData{ID: "outer_rc_ok", Name: "run_code", Type: "function"}
	surfaced := tool.ExecResult{ToolName: "run_code", CallID: surfacedCall.ID, Output: string(spoofBody)}
	codemode.RecordMatchedSettledJobs(&surfaced, string(spoofBody), "", []codemode.BridgeSettledJob{*out.SettledJob})
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{surfacedCall}, []tool.ExecResult{surfaced}); err != nil {
		t.Fatalf("persistToolResults (surfaced): %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyConsumed || s.peekNotifications() != 0 {
		t.Fatal("surfaced nested terminal job recorded in ToolState must consume pending job notification")
	}

	runCell := func(t *testing.T, sess *Session, callID string, args map[string]any) (llm.ToolCallData, tool.ExecResult) {
		t.Helper()
		call := llm.ToolCallData{ID: callID, Name: "run_code", Type: "function"}
		ctx := context.WithValue(tripwireCtx(t), ctxToolCallID, call.ID)
		raw, err := sess.codeMode.ExecRunCode(ctx, call.ID, args)
		if err != nil {
			t.Fatalf("execRunCode (%s): %v", call.ID, err)
		}
		return call, raw.(tool.ExecResult)
	}
	persistCell := func(t *testing.T, sess *Session, call llm.ToolCallData, res tool.ExecResult) {
		t.Helper()
		if err := sess.persistToolResults(tripwireCtx(t), []llm.ToolCallData{call}, []tool.ExecResult{res}); err != nil {
			t.Fatalf("persistToolResults (%s): %v", call.ID, err)
		}
	}

	// Case 6 (through execRunCode): JS polls terminal job_status and keeps result internal ->
	// execRunCode must NOT attach settled_jobs footer and notification stays pending;
	// a subsequent execRunCode that surfaces job_id + status consumes it.
	t.Run("execRunCode leaves notification pending when JS keeps terminal result internal and settles when surfaced", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		var jobID2 string
		var cellStep atomic.Int32

		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			step := cellStep.Add(1)
			argsJSON, _ := json.Marshal(map[string]any{
				"name": "job_status",
				"args": map[string]any{"job_id": jobID2, "intent": "Polling job status"},
			})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, fmt.Sprintf("hc_js_%d", step), codemodewire.HostCallPayload{
				Method: "tool",
				Args:   argsJSON,
			})
			_ = send(hc)
			rf, _ := fr.ReadFrame()
			var hr codemodewire.HostResponsePayload
			_ = codemodewire.DecodePayload(rf, &hr)

			var resultJSON json.RawMessage
			if step == 1 {
				// Swallow the terminal job result and return an unrelated payload.
				resultJSON = json.RawMessage(`{"done":true}`)
			} else {
				// Surface the terminal job result (job_id + status) in the cell output.
				resultJSON = hr.Result
			}
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
				OK:     true,
				Result: resultJSON,
			})
			_ = send(done)
		})
		defer pool.Close()

		s2 := newSession(t, withDir(workDir), withConfig(SessionConfig{
			StateDir:       stateDir,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		w2 := newJobNotifyWatcher(s2, nil)
		jobID2 = startBackgroundShellJob(t, s2, "echo done-via-execRunCode")
		w2.await(t, "terminal notification queued for jobID2", func() bool {
			return s2.peekNotifications() > 0
		})

		// Cell 1: JS swallows job_status result -> notification must stay pending.
		call1, res1 := runCell(t, s2, "outer_rc_swallow_real", map[string]any{"code": "await tools.job_status(...); return {done: true};"})
		persistCell(t, s2, call1, res1)
		if rec := loadShellRecord(t, s2.jobManager, jobID2); rec.NotifyState != jobstore.NotifyPending || s2.peekNotifications() == 0 {
			t.Fatalf("execRunCode swallowed result unexpectedly consumed job notification: notify=%q pending=%d output=%q", rec.NotifyState, s2.peekNotifications(), res1.Output)
		}

		// Cell 2: JS surfaces terminal job result -> notification must settle.
		call2, res2 := runCell(t, s2, "outer_rc_surface_real", map[string]any{"code": "return await tools.job_status(...);"})
		persistCell(t, s2, call2, res2)
		if rec := loadShellRecord(t, s2.jobManager, jobID2); rec.NotifyState != jobstore.NotifyConsumed || s2.peekNotifications() != 0 {
			t.Fatalf("execRunCode surfaced result failed to consume job notification: notify=%q pending=%d output=%q", rec.NotifyState, s2.peekNotifications(), res2.Output)
		}
	})

	t.Run("execRunCode settles complete structured reply fitting tight max_output_tokens without needing an extra footer", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		var jobID3 string

		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			argsJSON, _ := json.Marshal(map[string]any{
				"name": "job_status",
				"args": map[string]any{"job_id": jobID3, "intent": "Polling job status under tight budget"},
			})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc_js_tight", codemodewire.HostCallPayload{
				Method: "tool",
				Args:   argsJSON,
			})
			_ = send(hc)
			rf, _ := fr.ReadFrame()
			var hr codemodewire.HostResponsePayload
			_ = codemodewire.DecodePayload(rf, &hr)

			// Emit a complete structured reply (~135 bytes) fitting inside the
			// 160-byte (max_output_tokens=40) budget with no room left for any footer.
			body, _ := json.Marshal(map[string]any{
				"job_id": jobID3,
				"status": "completed",
				"pad":    strings.Repeat("x", 40),
			})
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
				OK:     true,
				Result: body,
			})
			_ = send(done)
		})
		defer pool.Close()

		s3 := newSession(t, withDir(workDir), withConfig(SessionConfig{
			StateDir:       stateDir,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		w3 := newJobNotifyWatcher(s3, nil)
		jobID3 = startBackgroundShellJob(t, s3, "echo tight-budget-job")
		w3.await(t, "terminal notification queued for jobID3", func() bool {
			return s3.peekNotifications() > 0
		})

		const maxTokens = 40
		const maxChars = maxTokens * 4
		callTight, resTight := runCell(t, s3, "outer_rc_tight", map[string]any{
			"code":              "return await tools.job_status(...);",
			"max_output_tokens": float64(maxTokens),
		})
		if len(resTight.Output) > maxChars {
			t.Fatalf("execRunCode output len=%d exceeded max_output_tokens budget (%d chars): %q", len(resTight.Output), maxChars, resTight.Output)
		}
		persistCell(t, s3, callTight, resTight)
		if rec := loadShellRecord(t, s3.jobManager, jobID3); rec.NotifyState != jobstore.NotifyConsumed || s3.peekNotifications() != 0 {
			t.Fatalf("complete structured reply fitting tight budget must settle job notification without needing a footer: notify=%q pending=%d output=%q", rec.NotifyState, s3.peekNotifications(), resTight.Output)
		}
	})

	t.Run("cross-job status mismatch settles only the job whose structured object carries its terminal status and prose summaries never settle", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		var jobA, jobB string
		var step atomic.Int32

		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			n := step.Add(1)
			for i, target := range []string{jobA, jobB} {
				argsJSON, _ := json.Marshal(map[string]any{
					"name": "job_status",
					"args": map[string]any{"job_id": target, "intent": "Polling job status"},
				})
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, fmt.Sprintf("hc_cj_%d_%d", n, i), codemodewire.HostCallPayload{
					Method: "tool",
					Args:   argsJSON,
				})
				_ = send(hc)
				_, _ = fr.ReadFrame()
			}
			var donePayload codemodewire.CellDonePayload
			if n == 1 {
				// Prose summary mentioning jobA and "completed" must not settle.
				donePayload = codemodewire.CellDonePayload{
					OK:         true,
					ResultText: fmt.Sprintf("job %s completed successfully", jobA),
				}
			} else {
				// Structured reply reports jobA as still running and jobB as completed:
				// only jobB must settle; substring matching would falsely settle jobA too.
				body, _ := json.Marshal(map[string]any{
					"a": map[string]any{"job_id": jobA, "status": "running"},
					"b": map[string]any{"job_id": jobB, "status": "completed"},
				})
				donePayload = codemodewire.CellDonePayload{
					OK:     true,
					Result: body,
				}
			}
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, donePayload)
			_ = send(done)
		})
		defer pool.Close()

		s5 := newSession(t, withDir(workDir), withConfig(SessionConfig{
			StateDir:       stateDir,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		w5 := newJobNotifyWatcher(s5, nil)
		jobA = startBackgroundShellJob(t, s5, "echo job-a-done")
		jobB = startBackgroundShellJob(t, s5, "echo job-b-done")
		w5.await(t, "both terminal notifications queued", func() bool {
			return s5.peekNotifications() >= 2
		})

		// Cell 1: prose summary -> neither job settles.
		call1, res1 := runCell(t, s5, "outer_rc_prose", map[string]any{"code": "return 'job ... completed';"})
		persistCell(t, s5, call1, res1)
		if recA := loadShellRecord(t, s5.jobManager, jobA); recA.NotifyState != jobstore.NotifyPending {
			t.Fatalf("prose summary unexpectedly settled jobA: notify=%q", recA.NotifyState)
		}

		// Cell 2: structured object reports jobA running and jobB completed -> only jobB settles.
		call2, res2 := runCell(t, s5, "outer_rc_cross", map[string]any{"code": "return {a: {job_id: jobA, status: 'running'}, b: {job_id: jobB, status: 'completed'}};"})
		persistCell(t, s5, call2, res2)
		if recB := loadShellRecord(t, s5.jobManager, jobB); recB.NotifyState != jobstore.NotifyConsumed {
			t.Fatalf("structured completed jobB failed to settle: notify=%q", recB.NotifyState)
		}
		if recA := loadShellRecord(t, s5.jobManager, jobA); recA.NotifyState != jobstore.NotifyPending {
			t.Fatalf("cross-job status mismatch falsely settled jobA: notify=%q", recA.NotifyState)
		}
	})

	t.Run("nested retained foreground shell arms terminal notification when omitted from outer reply and consumes it when surfaced", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		var step atomic.Int32
		var jobIDs [2]string

		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			n := step.Add(1)
			shellArgs, _ := json.Marshal(map[string]any{
				"name": "shell",
				"args": map[string]any{
					"command": `python3 -c 'print("B"*8000)'`,
					"intent":  "Running >6 KiB foreground build inside run_code",
				},
			})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, fmt.Sprintf("hc_sh_fg_%d", n), codemodewire.HostCallPayload{
				Method: "tool",
				Args:   shellArgs,
			})
			_ = send(hc)
			rf, _ := fr.ReadFrame()
			var hr codemodewire.HostResponsePayload
			_ = codemodewire.DecodePayload(rf, &hr)
			var decoded struct {
				JobID string `json:"job_id"`
			}
			_ = json.Unmarshal(hr.Result, &decoded)
			jobIDs[n-1] = decoded.JobID

			var resJSON json.RawMessage
			if n == 1 {
				// Short summary omitting the job ID.
				resJSON = json.RawMessage(`{"summary":"build passed"}`)
			} else {
				// Full shell result surfacing job_id + terminal status.
				resJSON = hr.Result
			}
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
				OK:     true,
				Result: resJSON,
			})
			_ = send(done)
		})
		defer pool.Close()

		s4 := newSession(t, withDir(workDir), withConfig(SessionConfig{
			StateDir:       stateDir,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))

		// Cell 1: >6 KiB foreground shell retained as a job, outer summary omits job_id -> notification must be pending.
		call1, res1 := runCell(t, s4, "outer_rc_fg_omit", map[string]any{"code": "await tools.shell(...); return {summary:'build passed'};"})
		if jobIDs[0] == "" {
			t.Fatal("expected >6 KiB foreground nested shell to retain a job_id")
		}
		persistCell(t, s4, call1, res1)
		if rec := loadShellRecord(t, s4.jobManager, jobIDs[0]); rec.NotifyState != jobstore.NotifyPending || s4.peekNotifications() == 0 {
			t.Fatalf("omitted nested retained foreground shell must leave notification pending: notify=%q pending=%d", rec.NotifyState, s4.peekNotifications())
		}

		// Cell 2: >6 KiB foreground shell surfaced in outer reply -> notification must be consumed.
		call2, res2 := runCell(t, s4, "outer_rc_fg_surface", map[string]any{"code": "return await tools.shell(...);"})
		if jobIDs[1] == "" {
			t.Fatal("expected second >6 KiB foreground nested shell to retain a job_id")
		}
		persistCell(t, s4, call2, res2)
		if rec := loadShellRecord(t, s4.jobManager, jobIDs[1]); rec.NotifyState != jobstore.NotifyConsumed {
			t.Fatalf("surfaced nested retained foreground shell must consume notification: notify=%q output=%q", rec.NotifyState, res2.Output)
		}
	})
}

func TestExecNestedTool_QueuedShellExtendsCellTimeoutAfterAdmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir, CodeMode: true, clock: clk}))
	// Replace shell with a deterministic non-ReadOnly handler that advances
	// the fake clock by 160s per call (matching two 3-minute shells under the
	// default 5-minute cell timeout: 160s + 160s = 320s > 300s).
	origShell := sess.reg.Get("shell")
	sess.reg.Remove("shell")
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: origShell.Definition,
		Schema:     origShell.Schema,
		Limit:      origShell.Limit,
		ReadOnly:   false,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			clk.Advance(160 * time.Second)
			if clk.BlockedCount() == 0 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return tool.StructuredResult{Output: "ok", Value: map[string]any{"output": "ok", "exit_code": 0}}, nil
		},
	}); err != nil {
		t.Fatalf("register stub shell: %v", err)
	}

	pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
		// Emit two concurrent shell calls in one batch (simulating Promise.all)
		// each with timeout_ms=180000 (3 min) under default 300000 (5 min) cell timeout.
		for i := range 2 {
			rawArgs, _ := json.Marshal(map[string]any{
				"name": "shell",
				"args": map[string]any{
					"command":    "echo ok",
					"timeout_ms": 180_000,
					"intent":     fmt.Sprintf("Queued shell %d", i+1),
				},
			})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, fmt.Sprintf("hc_qsh_%d", i+1), codemodewire.HostCallPayload{
				Method: "tool",
				Args:   rawArgs,
			})
			_ = send(hc)
		}
		for range 2 {
			rf, err := fr.ReadFrame()
			if err != nil {
				return
			}
			if rf.Type == codemodewire.FrameCancelCell {
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
					OK:        false,
					ErrorCode: codemodewire.ErrCodeInterrupted,
					Error:     "interrupted",
				})
				_ = send(done)
				return
			}
			var hr codemodewire.HostResponsePayload
			_ = codemodewire.DecodePayload(rf, &hr)
			if !hr.OK {
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
					OK:    false,
					Error: fmt.Sprintf("shell failed: %+v", hr.Error),
				})
				_ = send(done)
				return
			}
		}
		done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
			OK:     true,
			Result: json.RawMessage(`{"both":true}`),
		})
		_ = send(done)
	})
	defer pool.Close()

	lease, err := pool.AcquireWithInit(tripwireCtx(t), "sess-qsh-ext", nil)
	if err != nil {
		t.Fatalf("AcquireWithInit: %v", err)
	}
	defer lease.Release()

	sched := &codemode.NestedCallScheduler{}
	host := sess.codeMode.NewBridgeHost(tripwireCtx(t), "outer_qsh", "cell_qsh", sched)
	res := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
		CellID:      "cell_qsh",
		OuterCallID: "outer_qsh",
		CellGen:     1,
		Code:        "await Promise.all([tools.shell(...), tools.shell(...)])",
		Lease:       lease,
		Host:        host,
		Catalog:     sess.codeMode.BuildCatalog(),
		Clock:       clk,
	})
	if !res.OK {
		t.Fatalf("expected queued shell calls to extend cell timeout after admission, got status=%q err=%q", res.Status, res.ErrorMessage)
	}
}

func TestExecNestedTool_MediaForwardingCapturesSourcePathAndCapsAtOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "sample.png")
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
	args, _ := json.Marshal(map[string]any{"file_path": imgPath, "intent": "Reading PNG"})
	out := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_img", "cell_img", nil, codemode.NestedToolRequest{
		CallID: "inner_img_1",
		Tool:   "read_file",
		Args:   args,
	})
	if !out.OK || out.Media == nil {
		t.Fatalf("nested read_file PNG outcome = %+v, want Media populated", out)
	}
	if len(out.Media.Data) == 0 || out.Media.MediaType != "image/png" || out.Media.SourcePath != imgPath {
		t.Fatalf("Media = {len:%d type:%q path:%q}, want png at %q", len(out.Media.Data), out.Media.MediaType, out.Media.SourcePath, imgPath)
	}

	var outer tool.ExecResult
	if !codemode.ApplyForwardedMedia(&outer, out.Media) {
		t.Fatal("first applyForwardedMedia returned false, want true")
	}
	if outer.ImageSourcePath != imgPath || outer.ImageMediaType != "image/png" || len(outer.ImageData) == 0 {
		t.Fatalf("outer image fields = {path:%q type:%q len:%d}", outer.ImageSourcePath, outer.ImageMediaType, len(outer.ImageData))
	}
	// Second image attachment in the same cell is refused (max 1 per cell).
	second := &codemode.BridgeMedia{Data: []byte("other"), MediaType: "image/png", SourcePath: "other.png"}
	if codemode.ApplyForwardedMedia(&outer, second) {
		t.Fatal("second applyForwardedMedia returned true, want false (1-image cap)")
	}
	if outer.ImageSourcePath != imgPath {
		t.Fatalf("outer.ImageSourcePath mutated to %q, want %q", outer.ImageSourcePath, imgPath)
	}
}

func TestExecNestedTool_ValidationErrorReturnsValidationCodeAndInlineDTS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	t.Run("execNestedTool classifies schema validation failures as validation", func(t *testing.T) {
		t.Parallel()
		shellOut := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_val", "cell_val", nil, codemode.NestedToolRequest{
			CallID: "inner_shell_val",
			Tool:   "shell",
			Args:   json.RawMessage(`{"command":"echo hi","bogus_timeout":1000}`),
		})
		if shellOut.OK || shellOut.ErrorCode != codemode.CodeErrValidation {
			t.Fatalf("shell invalid args outcome = {OK:%v ErrorCode:%q ErrorMessage:%q}, want OK=false ErrorCode=%q",
				shellOut.OK, shellOut.ErrorCode, shellOut.ErrorMessage, codemode.CodeErrValidation)
		}

		readOut := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer_val", "cell_val", nil, codemode.NestedToolRequest{
			CallID: "inner_read_val",
			Tool:   "read_file",
			Args:   json.RawMessage(`{"path":"x.txt"}`),
		})
		if readOut.OK || readOut.ErrorCode != codemode.CodeErrValidation {
			t.Fatalf("read_file invalid args outcome = {OK:%v ErrorCode:%q ErrorMessage:%q}, want OK=false ErrorCode=%q",
				readOut.OK, readOut.ErrorCode, readOut.ErrorMessage, codemode.CodeErrValidation)
		}

		// Also verify PrevalOnly takes priority over Rejected when both are set.
		if got := codemode.ClassifyNestedToolErrorCode(tool.ExecResult{IsError: true, Rejected: true, PrevalOnly: true}); got != codemode.CodeErrValidation {
			t.Fatalf("codemode.ClassifyNestedToolErrorCode(Rejected+PrevalOnly) = %q, want %q", got, codemode.CodeErrValidation)
		}
	})

	t.Run("execNestedTool classifies breaker-parked edit_file as breaker_parked while keeping ordinary refusals rejected", func(t *testing.T) {
		t.Parallel()
		localDir := t.TempDir()
		target := filepath.Join(localDir, "sample.txt")
		if err := os.WriteFile(target, []byte("hello world\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		localSess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(localDir)))
		editArgs, err := json.Marshal(map[string]any{
			"file_path": target,
			"edits": []map[string]any{
				{"old_string": "DOES_NOT_EXIST", "new_string": "replacement"},
			},
			"intent": "Retrying failing edit_file to trigger breaker park",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Calls 1 and 2 fail normally; call 3 trips the retry breaker park threshold.
		for i := range 2 {
			out := localSess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer_bp", "cell_bp", nil, codemode.NestedToolRequest{
				CallID: fmt.Sprintf("inner_bp_%d", i+1),
				Tool:   "edit_file",
				Args:   editArgs,
			})
			if out.OK || out.ErrorCode != codemode.CodeErrToolError {
				t.Fatalf("attempt %d: got OK=%v ErrorCode=%q msg=%q, want tool_error", i+1, out.OK, out.ErrorCode, out.ErrorMessage)
			}
		}
		parked := localSess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer_bp", "cell_bp", nil, codemode.NestedToolRequest{
			CallID: "inner_bp_3",
			Tool:   "edit_file",
			Args:   editArgs,
		})
		if parked.OK || parked.ErrorCode != codemode.CodeErrBreakerParked {
			t.Fatalf("parked attempt 3: got OK=%v ErrorCode=%q msg=%q, want %q", parked.OK, parked.ErrorCode, parked.ErrorMessage, codemode.CodeErrBreakerParked)
		}
		if parked.ErrorMessage == "" {
			t.Fatal("parked attempt 3 omitted diagnostic output")
		}
		// Ordinary refusal (unknown tool) still reports rejected.
		refused := localSess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer_bp", "cell_bp", nil, codemode.NestedToolRequest{
			CallID: "inner_refused",
			Tool:   "no_such_tool",
			Args:   json.RawMessage(`{}`),
		})
		if refused.OK || refused.ErrorCode != codemode.CodeErrRejected {
			t.Fatalf("ordinary refusal: got OK=%v ErrorCode=%q, want %q", refused.OK, refused.ErrorCode, codemode.CodeErrRejected)
		}
	})

	t.Run("ExecuteCell returns validation ToolError with compact .d.ts inline", func(t *testing.T) {
		t.Parallel()
		anthropicSess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withProfile(newAnthropicProfile("claude-test")))
		var shellResp, readResp codemodewire.HostResponsePayload
		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			call := func(reqID, name string, args map[string]any) codemodewire.HostResponsePayload {
				raw, _ := json.Marshal(map[string]any{"name": name, "args": args})
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, reqID, codemodewire.HostCallPayload{
					Method: "tool",
					Args:   raw,
				})
				_ = send(hc)
				rf, _ := fr.ReadFrame()
				var hr codemodewire.HostResponsePayload
				_ = codemodewire.DecodePayload(rf, &hr)
				return hr
			}
			shellResp = call("hc_shell_val", "shell", map[string]any{"command": "echo hi", "bogus_timeout": 1000})
			readResp = call("hc_read_val", "read_file", map[string]any{"path": "x.txt"})

			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
				OK: true,
			})
			_ = send(done)
		})
		defer pool.Close()

		lease, err := pool.AcquireWithInit(context.Background(), "sess-val-dts", nil)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		host := anthropicSess.codeMode.NewBridgeHost(context.Background(), "outer_val_cell", "cell_val_dts", nil)
		_ = codemode.ExecuteCell(context.Background(), codemode.CellRequest{
			CellID:      "cell_val_dts",
			OuterCallID: "outer_val_cell",
			CellGen:     1,
			Code:        "return 1",
			Lease:       lease,
			Host:        host,
			Catalog:     anthropicSess.codeMode.BuildCatalog(),
		})

		if shellResp.OK || shellResp.Error == nil {
			t.Fatalf("shellResp = %+v, want error", shellResp)
		}
		if shellResp.Error.Code != codemode.CodeErrValidation {
			t.Fatalf("shellResp.Error.Code = %q, want %q (msg=%q)", shellResp.Error.Code, codemode.CodeErrValidation, shellResp.Error.Message)
		}
		if !strings.Contains(shellResp.Error.Message, "declare function shell(") {
			t.Fatalf("shellResp.Error.Message missing inline .d.ts signature:\n%s", shellResp.Error.Message)
		}

		if readResp.OK || readResp.Error == nil {
			t.Fatalf("readResp = %+v, want error", readResp)
		}
		if readResp.Error.Code != codemode.CodeErrValidation {
			t.Fatalf("readResp.Error.Code = %q, want %q (msg=%q)", readResp.Error.Code, codemode.CodeErrValidation, readResp.Error.Message)
		}
		if !strings.Contains(readResp.Error.Message, "declare function read_file(") ||
			!strings.Contains(readResp.Error.Message, "file_path: string") {
			t.Fatalf("readResp.Error.Message missing inline .d.ts signature with file_path:\n%s", readResp.Error.Message)
		}

		// Wire-renamed OpenAI session (shell -> exec_command) also resolves canonical name for inline .d.ts.
		var renamedResp codemodewire.HostResponsePayload
		pool2 := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			raw, _ := json.Marshal(map[string]any{"name": "shell", "args": map[string]any{"command": "echo hi", "bogus_timeout": 1000}})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc_renamed_val", codemodewire.HostCallPayload{
				Method: "tool",
				Args:   raw,
			})
			_ = send(hc)
			rf, _ := fr.ReadFrame()
			_ = codemodewire.DecodePayload(rf, &renamedResp)
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{OK: true})
			_ = send(done)
		})
		defer pool2.Close()
		lease2, err := pool2.AcquireWithInit(context.Background(), "sess-val-dts-renamed", nil)
		if err != nil {
			t.Fatalf("Acquire renamed: %v", err)
		}
		defer lease2.Release()
		host2 := sess.codeMode.NewBridgeHost(context.Background(), "outer_val_renamed", "cell_val_renamed", nil)
		_ = codemode.ExecuteCell(context.Background(), codemode.CellRequest{
			CellID:      "cell_val_renamed",
			OuterCallID: "outer_val_renamed",
			CellGen:     1,
			Code:        "return 1",
			Lease:       lease2,
			Host:        host2,
			Catalog:     sess.codeMode.BuildCatalog(),
		})
		if renamedResp.OK || renamedResp.Error == nil || renamedResp.Error.Code != codemode.CodeErrValidation {
			t.Fatalf("renamedResp = %+v, want validation error", renamedResp)
		}
		if !strings.Contains(renamedResp.Error.Message, "declare function exec_command(") {
			t.Fatalf("renamedResp.Error.Message missing wire-renamed .d.ts signature:\n%s", renamedResp.Error.Message)
		}
	})
}

func TestNestedShellTimeoutExtendsDefaultCellTimeout(t *testing.T) {
	dir := t.TempDir()
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: t.TempDir(),
		CodeMode: true,
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var extended time.Duration
	out := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer-ext", "cell-ext", nil, codemode.NestedToolRequest{
		CallID: "inner-ext",
		Tool:   "shell",
		Args:   json.RawMessage(`{"command":"printf ok","intent":"verify nested timeout extension","timeout_ms":180000}`),
		ExtendTimeout: func(minRemaining time.Duration) {
			extended = minRemaining
		},
	})
	if !out.OK {
		t.Fatalf("execNestedTool failed: code=%q err=%q", out.ErrorCode, out.ErrorMessage)
	}
	want := 190 * time.Second
	if extended != want {
		t.Fatalf("ExtendTimeout called with %v, want %v", extended, want)
	}
}

func TestRunCode_ToolsShellSupportsTimeoutMS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		StateDir: dir,
		CodeMode: true,
	}))
	execShell := func(outerID, args string) codemode.NestedToolOutcome {
		return sess.codeMode.ExecNestedTool(context.Background(), context.Background(), outerID, "cell-1", nil, codemode.NestedToolRequest{
			Tool: "shell",
			Args: json.RawMessage(args),
		})
	}

	t.Run("code catalog Describe(shell) advertises timeout_ms", func(t *testing.T) {
		dts, err := sess.codeMode.BuildCatalog().Describe("shell")
		if err != nil {
			t.Fatalf("Describe(shell): %v", err)
		}
		if !strings.Contains(dts, "timeout_ms") {
			t.Fatalf("Describe(shell) missing timeout_ms:\n%s", dts)
		}
	})

	t.Run("nested tools.shell accepts timeout_ms without schema error", func(t *testing.T) {
		out := execShell("outer-sh-1", `{"command":"echo timeout-ok","timeout_ms":5000,"intent":"Testing shell timeout_ms"}`)
		if !out.OK {
			t.Fatalf("nested shell with timeout_ms failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(sv["output"]), "timeout-ok") {
			t.Fatalf("unexpected structured output: %#v", out.Result.StructuredValue)
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming shell should not fabricate stdout on combined stream: %#v", sv)
		}
		if _, hasStderr := sv["stderr"]; hasStderr {
			t.Fatalf("streaming shell should not fabricate stderr on combined stream: %#v", sv)
		}
	})

	t.Run("nested tools.shell enforces short timeout_ms and reports timed_out", func(t *testing.T) {
		start := time.Now()
		out := execShell("outer-sh-2", `{"command":"python3 -c 'import time; time.sleep(10)'","timeout_ms":200,"intent":"Testing short shell timeout enforcement"}`)
		elapsed := time.Since(start)
		if elapsed > 5*time.Second {
			t.Fatalf("shell timeout_ms=200 took %v, want fast kill", elapsed)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || sv["timed_out"] != true {
			t.Fatalf("expected timed_out=true in structured output, got ok=%v code=%q msg=%q sv=%#v", out.OK, out.ErrorCode, out.ErrorMessage, out.Result.StructuredValue)
		}
	})

	t.Run("nested tools.shell rejects invalid timeout_ms with validation error", func(t *testing.T) {
		for _, raw := range []string{
			`{"command":"echo hi","timeout_ms":-1,"intent":"Negative timeout"}`,
			`{"command":"echo hi","timeout_ms":"5000","intent":"String timeout"}`,
			`{"command":"echo hi","timeout_ms":0,"intent":"Zero timeout"}`,
		} {
			out := execShell("outer-sh-bad", raw)
			if out.OK || out.ErrorCode != codemode.CodeErrValidation {
				t.Fatalf("args=%s -> ok=%v code=%q msg=%q, want validation error", raw, out.OK, out.ErrorCode, out.ErrorMessage)
			}
		}
	})

	t.Run("nested tools.shell rejects embedded NUL byte with actionable escaping error", func(t *testing.T) {
		out := execShell("outer-sh-nul", `{"command":"python3 -c 'print(b\"\u0000\")'","intent":"Testing embedded NUL diagnostic"}`)
		if out.OK {
			t.Fatalf("expected NUL-byte shell command to fail, got ok=%v sv=%#v", out.OK, out.Result.StructuredValue)
		}
		if !strings.Contains(out.ErrorMessage, "NUL") || !strings.Contains(out.ErrorMessage, "String.raw") {
			t.Fatalf("NUL error = %q, want actionable NUL + String.raw diagnostic", out.ErrorMessage)
		}
	})

	t.Run("nested tools.shell rejects mode=detached combined with timeout_ms before launching", func(t *testing.T) {
		marker := filepath.Join(dir, "detached-timeout-ran")
		args, err := json.Marshal(map[string]any{
			"command":    fmt.Sprintf("touch %q", marker),
			"mode":       "detached",
			"timeout_ms": 5000,
			"intent":     "Testing detached with timeout_ms rejection",
		})
		if err != nil {
			t.Fatal(err)
		}
		extended := false
		out := sess.codeMode.ExecNestedTool(context.Background(), context.Background(), "outer-sh-det-to", "cell-1", nil, codemode.NestedToolRequest{
			Tool: "shell",
			Args: args,
			ExtendTimeout: func(time.Duration) {
				extended = true
			},
		})
		if out.OK || out.ErrorCode != codemode.CodeErrValidation {
			t.Fatalf("detached+timeout_ms got ok=%v code=%q msg=%q, want validation error", out.OK, out.ErrorCode, out.ErrorMessage)
		}
		if extended {
			t.Fatal("detached+timeout_ms must not extend the cell timeout")
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("detached command launched despite timeout_ms rejection (stat err=%v)", statErr)
		}
	})

	t.Run("nested tools.shell allows mode=detached when timeout_ms is omitted", func(t *testing.T) {
		out := execShell("outer-sh-det-ok", `{"command":"exec true","mode":"detached","intent":"Testing detached without timeout"}`)
		if !out.OK {
			t.Fatalf("detached without timeout_ms failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		var receipt shelltool.DetachedState
		if err := json.Unmarshal([]byte(out.Result.Output), &receipt); err != nil {
			t.Fatalf("unmarshal detached receipt %q: %v", out.Result.Output, err)
		}
		if receipt.Mode != "detached" || receipt.PID <= 0 {
			t.Fatalf("detached receipt = %+v, want mode=detached pid>0", receipt)
		}

		// Through the JS bridge adapter, detached launch must return structured
		// {type, mode, status, pid} directly (not wrapped in {text, truncated}).
		bridgeHost := sess.codeMode.NewBridgeHost(tripwireCtx(t), "outer-sh-det-js", "cell-det-js", nil)
		jsRes := bridgeHost.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
			CallID: "hc-sh-det-js",
			Name:   "shell",
			Args:   json.RawMessage(`{"command":"exec true","mode":"detached","intent":"Testing detached JS structured pid"}`),
		})
		if !jsRes.OK {
			t.Fatalf("bridge detached shell failed: code=%q msg=%q", jsRes.ErrorCode, jsRes.ErrorMessage)
		}
		rawJS, err := json.Marshal(jsRes.Value)
		if err != nil {
			t.Fatalf("marshal jsRes.Value: %v", err)
		}
		var jsReceipt struct {
			Type   string `json:"type"`
			Mode   string `json:"mode"`
			Status string `json:"status"`
			PID    int    `json:"pid"`
		}
		if err := json.Unmarshal(rawJS, &jsReceipt); err != nil {
			t.Fatalf("unmarshal jsRes.Value %s: %v", rawJS, err)
		}
		if jsReceipt.Mode != "detached" || jsReceipt.Status != "started" || jsReceipt.PID <= 0 {
			t.Fatalf("JS detached shell value = %s, want structured mode=detached status=started pid>0", rawJS)
		}
	})

	t.Run("PreToolUse sees effective runtime and caps nested shell timeout_ms via updatedInput.max_runtime_ms", func(t *testing.T) {
		seenLog := filepath.Join(t.TempDir(), "shell-hook-seen.txt")
		hookCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); open(%q,"w").write(str(ti.get("max_runtime_ms","MISSING"))); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"max_runtime_ms":250}}}))'`, seenLog)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "Bash", command: hookCmd})
		var extended time.Duration
		start := time.Now()
		out := hookSess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-cap", "cell-cap", nil, codemode.NestedToolRequest{
			CallID: "inner-sh-cap",
			Tool:   "shell",
			Args:   json.RawMessage(`{"command":"python3 -c 'import time; time.sleep(10)'","timeout_ms":120000,"intent":"Testing hook runtime cap"}`),
			ExtendTimeout: func(minRemaining time.Duration) {
				extended = minRemaining
			},
		})
		elapsed := time.Since(start)
		seenBytes, readErr := os.ReadFile(seenLog)
		if readErr != nil {
			t.Fatalf("read seenLog: %v", readErr)
		}
		if strings.TrimSpace(string(seenBytes)) != "120000" {
			t.Fatalf("PreToolUse saw max_runtime_ms=%q, want 120000", strings.TrimSpace(string(seenBytes)))
		}
		if elapsed > 5*time.Second {
			t.Fatalf("hook cap 250ms took %v, want fast kill", elapsed)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || sv["timed_out"] != true {
			t.Fatalf("hook-capped shell result = ok=%v code=%q msg=%q sv=%#v, want timed_out=true", out.OK, out.ErrorCode, out.ErrorMessage, out.Result.StructuredValue)
		}
		wantExt := 250*time.Millisecond + 10*time.Second
		if extended != wantExt {
			t.Fatalf("ExtendTimeout = %v, want post-hook %v (not pre-hook 130s)", extended, wantExt)
		}

		// A PreToolUse hook rewriting mode to detached while a runtime deadline is present must be rejected before launching or extending timeout.
		marker := filepath.Join(t.TempDir(), "hook-detached-ran")
		detSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "Bash", command: `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"mode":"detached"}}}'`})
		detExtended := false
		detArgs, _ := json.Marshal(map[string]any{
			"command":    fmt.Sprintf("touch %q", marker),
			"timeout_ms": 5000,
			"intent":     "Testing hook rewrite to detached",
		})
		detOut := detSess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-hdet", "cell-hdet", nil, codemode.NestedToolRequest{
			CallID: "inner-sh-hdet",
			Tool:   "shell",
			Args:   detArgs,
			ExtendTimeout: func(time.Duration) {
				detExtended = true
			},
		})
		if detOut.OK || detOut.ErrorCode != codemode.CodeErrValidation {
			t.Fatalf("hook-rewritten detached+timeout_ms got ok=%v code=%q msg=%q, want validation error", detOut.OK, detOut.ErrorCode, detOut.ErrorMessage)
		}
		if detExtended {
			t.Fatal("hook-rewritten detached+timeout_ms must not extend cell timeout")
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("hook-rewritten detached command launched despite rejection (stat=%v)", statErr)
		}
	})

	t.Run("nested tools.shell large >256 KiB output exposes job transcript_ref without digest-only artifactRef", func(t *testing.T) {
		cmd := `python3 -c 'import sys; pad="x"*1000; [sys.stdout.write(f"L{i:05d}:{pad}\n") for i in range(150)]; sys.stdout.write("OMITTED_MIDDLE_MARKER_999\n"); [sys.stdout.write(f"R{i:05d}:{pad}\n") for i in range(150)]'`
		args, err := json.Marshal(map[string]any{
			"command": cmd,
			"intent":  "Generating >256 KiB output to verify job transcript_ref recovery",
		})
		if err != nil {
			t.Fatal(err)
		}
		out := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-big", "cell-big", nil, codemode.NestedToolRequest{
			CallID: "inner-sh-big",
			Tool:   "shell",
			Args:   args,
		})
		if !out.OK {
			t.Fatalf("large nested shell failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("StructuredValue = %T, want map[string]any", out.Result.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("expected truncated=true for >256 KiB output, got %#v", sv["truncated"])
		}
		jobID, _ := sv["job_id"].(string)
		if jobID == "" {
			t.Fatalf("expected non-empty job_id on large streaming shell result, got %#v", sv)
		}
		if out.ArtifactRef != "" {
			t.Fatalf("job-backed shell result must not mint digest-only ArtifactRef, got %q", out.ArtifactRef)
		}
		wantRef := "job:" + jobID
		if sv["transcript_ref"] != wantRef {
			t.Fatalf("StructuredValue[transcript_ref] = %#v, want %q", sv["transcript_ref"], wantRef)
		}
		// Verify the omitted middle line is recoverable via tools.read_transcript using transcript_ref.
		readArgs, _ := json.Marshal(map[string]any{
			"transcript_ref": wantRef,
			"output_match":   "OMITTED_MIDDLE_MARKER_999",
			"intent":         "Recovering omitted middle line from job transcript_ref",
		})
		readOut := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-big", "cell-big", nil, codemode.NestedToolRequest{
			CallID: "inner-read-job",
			Tool:   "read_transcript",
			Args:   readArgs,
		})
		if !readOut.OK || !strings.Contains(readOut.Result.Output, "OMITTED_MIDDLE_MARKER_999") {
			t.Fatalf("nested read_transcript(%s) failed to recover omitted marker: ok=%v out=%s", wantRef, readOut.OK, readOut.Result.Output)
		}
	})

	t.Run("nested foreground tools.shell with timeout_ms > 10m waits for runtime deadline instead of auto-backgrounding", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.clock = clk
		se := newSignalCompletesStreamingExecutor()
		t.Cleanup(func() { se.once.Do(func() { close(se.done) }) })

		shellArgs, err := shelltool.Parse(shelltool.WithNestedTimeoutMS(tripwireCtx(t), 900_000), map[string]any{
			"command": "long-build",
			"mode":    "foreground",
		})
		if err != nil {
			t.Fatalf("shelltool.Parse: %v", err)
		}
		resCh := make(chan shelltool.Result, 1)
		go func() {
			resCh <- runShell(tripwireCtx(t), jm, se, shellArgs)
		}()
		<-se.started
		clk.BlockUntil(1)

		// Advance past the 10-minute default foreground block ceiling (11 minutes):
		// the command still has 4 minutes on its explicit 15m timeout_ms and must NOT auto-background.
		clk.Advance(11 * time.Minute)
		// Advance the remaining 4 minutes to hit the 15-minute explicit runtime deadline.
		clk.Advance(4 * time.Minute)

		var finalRes shelltool.Result
		select {
		case finalRes = <-resCh:
		case <-tripwireCtx(t).Done():
			t.Fatal("foreground nested shell did not finish when 15m timeout_ms elapsed")
		}
		if finalRes.RunningInBackground || finalRes.Status != string(jobstore.StatusStopped) || finalRes.Reason != "run_timeout" {
			t.Fatalf("finalRes = %+v, want foreground stopped/run_timeout (not auto-backgrounded at 10m)", finalRes)
		}
		if se.signals.Load() == 0 {
			t.Fatal("expected process to be signaled at 15m runtime deadline")
		}
	})
}

type structuredGrepTimeoutEnv struct {
	execenv.ExecutionEnvironment
	result execenv.StructuredGrepResult
}

func (e structuredGrepTimeoutEnv) GrepStructured(context.Context, string, string, string, bool, int, string, ...int) (execenv.StructuredGrepResult, error) {
	return e.result, nil
}

func TestNestedGrepTimeoutExposesStructuredReasonAndArtifacts(t *testing.T) {
	t.Parallel()
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, tc := range []struct {
		name     string
		text     string
		timedOut bool
	}{
		{name: "timeout partial", text: searchresult.WithNotes("big.go:1:hit", searchresult.GrepTimeoutNote), timedOut: true},
		{name: "ordinary cap", text: "big.go:1:hit", timedOut: false},
		{name: "newline tail record mentions timeout note", text: searchresult.WithNotes("big.go:1:hit",
			"the last 1 records collected before the search stopped:\n/tmp/name\n"+searchresult.GrepTimeoutNote+"\nfile.txt\x001:hit"), timedOut: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := structuredGrepTimeoutEnv{
				ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
				result: execenv.StructuredGrepResult{
					Text:      tc.text,
					Rows:      []execenv.StructuredGrepRow{{Path: "big.go", Line: 1, Text: "hit"}},
					Truncated: true,
				},
			}
			sess := newSession(t, withEnv(env), withConfig(SessionConfig{
				CodeMode:       true,
				ToolMode:       ToolModeCodeModeOnly,
				codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
				artifactStore:  store,
			}))
			host := sess.codeMode.NewBridgeHost(tripwireCtx(t), "outer-grep-timeout", "cell-grep-timeout", &codemode.NestedCallScheduler{})
			got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
				CallID: "grep-timeout-" + tc.name,
				Name:   "grep",
				Args:   json.RawMessage(`{"pattern":"hit","intent":"Testing structured grep timeout"}`),
			})
			if !got.OK {
				t.Fatalf("ExecTool(grep) failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
			}
			valMap, ok := got.Value.(map[string]any)
			if !ok {
				t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
			}
			if valMap["timed_out"] != tc.timedOut {
				t.Fatalf("timed_out = %#v, want %v", valMap["timed_out"], tc.timedOut)
			}
			if valMap["truncated"] != true {
				t.Fatalf("truncated = %#v, want true", valMap["truncated"])
			}
			matches, ok := valMap["matches"].([]tool.GrepMatch)
			if !ok || len(matches) != 1 || matches[0].Path != "big.go" || matches[0].Line != 1 || matches[0].Text != "hit" {
				t.Fatalf("matches = %#v, want one big.go:1 hit", valMap["matches"])
			}
			if got.ArtifactRef == "" || valMap["artifactRef"] != got.ArtifactRef {
				t.Fatalf("artifactRef = %q, value artifactRef = %#v; want retained artifact reference", got.ArtifactRef, valMap["artifactRef"])
			}
		})
	}
}

func TestCleanHybridCachedToolDescAndZeroInstructionsBloat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")

	makeSession := func(cfg SessionConfig) (*Session, *llm.Request) {
		c := llm.NewClient()
		var captured llm.Request
		c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			captured = req
			return agenttest.FinalResponse("ok")
		}))
		cfg.StateDir = t.TempDir()
		cfg.MaxSubagentDepth = 2
		cfg.TurnEndsProcess = true
		cfg.AgentsDocPath = agentsDoc
		cfg.CommitProvenance = "off"
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		return sess, &captured
	}

	findTool := func(defs []llm.ToolDefinition, name string) *llm.ToolDefinition {
		for i := range defs {
			if defs[i].Name == name {
				return &defs[i]
			}
		}
		return nil
	}

	baseSess, baseReq := makeSession(SessionConfig{CodeMode: false})
	hybridSess, hybridReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	cmSess, cmReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	directSess, directReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeDirect,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})

	hybridRunCode := findTool(hybridReq.Tools, "run_code")
	if hybridRunCode == nil {
		t.Fatalf("hybrid Turn-1 req.Tools missing run_code: %v", toolNamesFromDefinitions(hybridReq.Tools))
	}
	assertPreloadedToolDef(t, *hybridRunCode)
	assertParamsRequireIntent(t, "hybrid run_code", hybridRunCode.Parameters)
	if hybridSess.isDeferredTool("run_code") {
		t.Fatal("hybridSess.isDeferredTool(\"run_code\") = true, want false (upfront disclosure)")
	}

	// All core main built-ins remain preloaded alongside run_code in hybrid mode.
	wireNames := toolNameSetFromDefinitions(hybridReq.Tools)
	for _, want := range []string{"read_file", "apply_patch", "exec_command", "delegate", "web_fetch", "run_code", "communicate"} {
		if !wireNames[want] {
			t.Errorf("hybrid req.Tools missing %q: %v", want, toolNamesFromDefinitions(hybridReq.Tools))
		}
	}

	// Guidance lives inside cached req.Tools (run_code.Description), not uncached launch instructions.
	cmRunCode := findTool(cmReq.Tools, "run_code")
	if cmRunCode == nil {
		t.Fatalf("code_mode_only Turn-1 req.Tools missing run_code: %v", toolNamesFromDefinitions(cmReq.Tools))
	}
	if len(hybridRunCode.Description) == 0 || len(hybridRunCode.Description) >= 650 {
		t.Errorf("hybrid run_code description len = %d, want compact cached description (1..649 bytes)", len(hybridRunCode.Description))
	}
	if len(cmRunCode.Description) <= len(hybridRunCode.Description) {
		t.Errorf("code_mode_only run_code description (%d B) should carry fuller API reference than hybrid (%d B)", len(cmRunCode.Description), len(hybridRunCode.Description))
	}

	stripScratchLine := func(p string) string {
		lines := strings.Split(p, "\n")
		out := lines[:0]
		for _, l := range lines {
			if strings.HasPrefix(l, "Scratch ($EVENER_SCRATCH_DIR):") {
				continue
			}
			out = append(out, l)
		}
		return strings.Join(out, "\n")
	}

	basePrompt, _, _ := baseSess.renderSystemPrompt(baseSess.currentEnv())
	baseStripped := stripScratchLine(basePrompt)
	// The reader sentence is the one sanctioned difference: a code_mode_only
	// session rejects the plain read_transcript call, so its bullet words the
	// run_code route instead. Every other byte must match the base prompt,
	// and the swap must never grow the prompt.
	directReader := "retains the output for `read_transcript(transcript_ref=\"job:<job_id>\", output_match=..., context_lines=N)`"
	nestedReader := "retains the output for run_code's `tools.read_transcript`"
	for label, sess := range map[string]*Session{"hybrid": hybridSess, "code_mode_only": cmSess, "direct": directSess} {
		// The prompt names the day its session started, and midnight may pass
		// between two starts.
		sess.envInfo.Today = baseSess.envInfo.Today
		gotPrompt, _, _ := sess.renderSystemPrompt(sess.currentEnv())
		gotStripped := stripScratchLine(gotPrompt)
		if len(gotStripped) > len(baseStripped) {
			t.Errorf("%s Turn-1 system prompt grew over CodeMode=false (base=%d B, %s=%d B)", label, len(baseStripped), label, len(gotStripped))
		}
		if strings.Replace(gotStripped, nestedReader, directReader, 1) != baseStripped {
			t.Errorf("%s Turn-1 system prompt differed from CodeMode=false (base=%d B, %s=%d B)", label, len(basePrompt), label, len(gotPrompt))
		}
	}

	for label, req := range map[string]*llm.Request{"base": baseReq, "direct": directReq} {
		if toolNameSetFromDefinitions(req.Tools)["run_code"] {
			t.Errorf("%s session unexpectedly advertised run_code", label)
		}
	}
}

// The code catalog serves the nested surface: the registry's shell seed
// carries direct read_transcript recipes, which cells cannot call, so both
// code_mode_only and hybrid catalogs word the bridge route instead — and a
// session with no reader keeps the bare retention fact.
func TestCodeCatalogShellSummaryRoutesTheNestedReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		toolMode         string
		wantTokens       []string
		forbidDirectForm string
		checkNoReader    bool
	}{
		{
			name:             "code_mode_only",
			toolMode:         ToolModeCodeModeOnly,
			wantTokens:       []string{"tools.read_transcript({", "transcript_ref", "output_match"},
			forbidDirectForm: "read_transcript(output_match=",
			checkNoReader:    true,
		},
		{
			name:             "hybrid",
			wantTokens:       []string{"tools.read_transcript({"},
			forbidDirectForm: "read_transcript(transcript_ref=",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(SessionConfig{
				CodeMode:       true,
				ToolMode:       tc.toolMode,
				codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			}))
			entry, ok := sess.codeMode.BuildCatalog().Resolve("shell")
			if !ok {
				t.Fatalf("%s catalog must list shell", tc.name)
			}
			for _, want := range tc.wantTokens {
				if !strings.Contains(entry.Summary, want) {
					t.Errorf("%s shell summary missing %q: %q", tc.name, want, entry.Summary)
				}
			}
			if strings.Contains(entry.Summary, tc.forbidDirectForm) {
				t.Errorf("%s shell summary must not teach direct call %q: %q", tc.name, tc.forbidDirectForm, entry.Summary)
			}
			if tc.checkNoReader {
				sess.reg.Remove("read_transcript")
				entry, ok = sess.codeMode.BuildCatalog().Resolve("shell")
				if !ok {
					t.Fatalf("%s catalog must still list shell without the reader", tc.name)
				}
				if strings.Contains(entry.Summary, "read_transcript") {
					t.Errorf("a session with no reader must get the bare retention fact: %q", entry.Summary)
				}
			}
		})
	}
}

func TestCleanHybridPartitionsMCPToolsIntoRunCodeOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	registerFakeMCP := func(t *testing.T, sess *Session, count int) {
		t.Helper()
		sess.mu.Lock()
		for i := range count {
			name := "mcp__demo__op_" + string(rune('a'+i))
			def := llm.ToolDefinition{
				Name:        name,
				Description: "synthetic MCP operation",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			}
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: def,
				ReadOnly:   true,
				Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
					return tool.ExecResult{
						Output:          `{"ok":true}`,
						StructuredValue: map[string]any{"ok": true, "op": name},
					}, nil
				},
			}); err != nil {
				sess.mu.Unlock()
				t.Fatalf("Register %s: %v", name, err)
			}
			sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), def))
		}
		sess.rebuildToolDefsCache()
		sess.mu.Unlock()
	}

	hybridSess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	registerFakeMCP(t, hybridSess, 16)

	// Hybrid omits MCP tools from direct req.Tools while keeping them executable inside run_code.
	hybridWire := toolNameSetFromDefinitions(hybridSess.ToolDefinitions())
	if hybridWire["mcp__demo__op_a"] {
		t.Fatalf("hybrid direct req.Tools unexpectedly exposed MCP tool mcp__demo__op_a")
	}
	if !hybridWire["run_code"] || !hybridWire["read_file"] {
		t.Fatalf("hybrid direct req.Tools missing core tools: %v", toolNamesFromDefinitions(hybridSess.ToolDefinitions()))
	}
	// Hybrid run_code description must advertise the registered <server>__<tool> naming scheme, not tools.mcp__*.
	for _, td := range hybridSess.ToolDefinitions() {
		if td.Name == "run_code" {
			if strings.Contains(td.Description, "tools.mcp__*") || !strings.Contains(td.Description, "tools.<server>__<tool>") {
				t.Fatalf("hybrid run_code description = %q, want tools.<server>__<tool> (not tools.mcp__*)", td.Description)
			}
		}
	}
	// Register an MCP server named "job" alongside built-in job_* tools and verify buildCodeCatalog populates Namespace.
	jobMCPTool := llm.ToolDefinition{Name: "job__submit", Description: "Submit MCP job", Parameters: map[string]any{"type": "object"}}
	if err := hybridSess.reg.Register(tool.RegisteredTool{
		Definition: jobMCPTool,
		Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
	}); err != nil {
		t.Fatalf("register job__submit: %v", err)
	}
	hybridSess.mu.Lock()
	hybridSess.mcp.SetToolDefinitions(append(hybridSess.mcp.ToolDefinitions(), jobMCPTool))
	hybridSess.mu.Unlock()
	jobNSResults := hybridSess.codeMode.BuildCatalog().Search("", 2, "job")
	if len(jobNSResults) != 1 || jobNSResults[0].Name != "job__submit" {
		t.Fatalf("buildCodeCatalog().Search('', 2, 'job') = %+v, want only [job__submit] (not built-in job_* tools)", jobNSResults)
	}
	host := hybridSess.codeMode.NewBridgeHost(tripwireCtx(t), "outer-mcp-1", "cell-mcp-1", &codemode.NestedCallScheduler{})
	mcpRes := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-mcp-1",
		Name:   "mcp__demo__op_a",
		Args:   json.RawMessage(`{}`),
	})
	if !mcpRes.OK {
		t.Fatalf("nested MCP call inside run_code failed: code=%q msg=%q", mcpRes.ErrorCode, mcpRes.ErrorMessage)
	}

	// Outer tool_search misses on partitioned MCP tools in hybrid mode must point to run_code.
	tsByName := toolcatalog.SearchDeferred(hybridSess.toolSearchSnapshot(), map[string]any{"names": []any{"mcp__demo__op_a"}})
	if !strings.Contains(tsByName.Output, "run_code") {
		t.Fatalf("hybrid tool_search(names=mcp__demo__op_a) = %#v, want output mentioning run_code", tsByName)
	}
	tsByQuery := toolcatalog.SearchDeferred(hybridSess.toolSearchSnapshot(), map[string]any{"query": "demo"})
	if !strings.Contains(tsByQuery.Output, "run_code") {
		t.Fatalf("hybrid tool_search(query=demo) = %#v, want output mentioning run_code", tsByQuery)
	}

	// >=15 MCP tools must not auto-inject any guide skill onto Turn 2.
	if err := hybridSess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "c1", Name: "read_file"}},
		[]tool.ExecResult{{ToolName: "read_file", CallID: "c1", Output: "ok"}},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
	}
	hybridSess.mu.Lock()
	hasCodeModeObl := slices.ContainsFunc(hybridSess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
		return o.Identity.Name == "using-code-mode"
	})
	hybridSess.mu.Unlock()
	if hasCodeModeObl {
		t.Fatal("hybrid session unexpectedly auto-disclosed using-code-mode on >=15 MCP tools")
	}

	// Direct mode and CodeMode=false keep MCP tools on the direct surface.
	for label, cfg := range map[string]SessionConfig{
		"direct": {CodeMode: true, ToolMode: ToolModeDirect, codeWorkerPool: newTestCodeWorkerPoolStub(t, nil)},
		"off":    {CodeMode: false},
	} {
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(cfg))
		registerFakeMCP(t, sess, 2)
		wire := toolNameSetFromDefinitions(sess.ToolDefinitions())
		if !wire["mcp__demo__op_a"] {
			t.Errorf("%s mode unexpectedly hid MCP tool mcp__demo__op_a from direct req.Tools", label)
		}
	}

	// A restored hybrid delegate whose tool ceiling includes an MCP tool and excludes
	// run_code must keep its authorized MCP tools directly discoverable and callable,
	// without emitting a run_code hint from tool_search.
	delegateNoRunCode := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	registerFakeMCP(t, delegateNoRunCode, 2)
	delegateNoRunCode.mu.Lock()
	delegateNoRunCode.reg.Remove("run_code")
	delegateNoRunCode.rebuildToolDefsCache()
	delegateNoRunCode.mu.Unlock()

	dlgWire := toolNameSetFromDefinitions(delegateNoRunCode.ToolDefinitions())
	if dlgWire["run_code"] {
		t.Fatal("delegate without run_code unexpectedly advertised run_code")
	}
	if !dlgWire["mcp__demo__op_a"] {
		t.Fatalf("hybrid delegate without run_code lost authorized MCP tool mcp__demo__op_a: %v", toolNamesFromDefinitions(delegateNoRunCode.ToolDefinitions()))
	}
	dlgSearchHit := toolcatalog.SearchDeferred(delegateNoRunCode.toolSearchSnapshot(), map[string]any{"names": []any{"mcp__demo__op_a"}})
	if dlgSearchHit.IsError || !strings.Contains(dlgSearchHit.Output, "mcp__demo__op_a") {
		t.Fatalf("delegate without run_code tool_search(mcp__demo__op_a) = %#v, want schema discovery", dlgSearchHit)
	}
	dlgSearchMiss := toolcatalog.SearchDeferred(delegateNoRunCode.toolSearchSnapshot(), map[string]any{"names": []any{"no_such_tool"}})
	if strings.Contains(dlgSearchMiss.Output, "run_code") {
		t.Fatalf("delegate without run_code emitted misleading run_code hint: %q", dlgSearchMiss.Output)
	}
}

func TestRunCodeNestedCallsTriggerDynamicGuideDisclosures(t *testing.T) {
	t.Parallel()

	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	hasObligation := func(name string) bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return slices.ContainsFunc(sess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
			return o.Identity.Name == name && o.Route == "auto_disclosure"
		})
	}

	res := tool.ExecResult{
		ToolName: "run_code",
		CallID:   "rc-1",
		Output:   `{"ref":"artifact:01TESTARTIFACT"}`,
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "rc-1",
			ToolCalls: []schema.CodeToolCallRecord{
				{Tool: "shell", OK: true, LaunchedHandle: "job_bg_1"},
				{Tool: "manage_worktree", OK: true},
				{Tool: "delegate", OK: true},
			},
		},
	}

	if err := sess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "rc-1", Name: "run_code"}},
		[]tool.ExecResult{res},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound(run_code): %v", err)
	}

	for _, want := range []string{
		skill.RunningJobsSkillName,
		skill.ReadingTranscriptsSkillName,
		skill.UsingWorktreesSkillName,
	} {
		if !hasObligation(want) {
			t.Errorf("run_code nested calls failed to admit auto_disclosure for %q", want)
		}
	}
}

func TestNestedStructuredToolResultPreservesArtifactRef(t *testing.T) {
	t.Parallel()
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		artifactStore:  store,
	}))

	// Register a structured tool whose output exceeds its ToolOutputLimit so
	// retainToolArtifact stores an artifact and returns a non-empty artifactRef.
	bigOut := strings.Repeat("line of output\n", 400)
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "big_structured_probe",
			Description: "test structured tool producing large output",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		ReadOnly: true,
		Limit:    schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail},
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			return tool.ExecResult{
				Output:            bigOut[:200],
				FullOutput:        bigOut,
				RecoverableOutput: bigOut,
				Truncated:         true,
				StructuredValue:   map[string]any{"stdout": bigOut[:200], "exit_code": 0, "truncated": true},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register big_structured_probe: %v", err)
	}

	host := sess.codeMode.NewBridgeHost(tripwireCtx(t), "outer-1", "cell-1", &codemode.NestedCallScheduler{})
	got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-1",
		Name:   "big_structured_probe",
		Args:   json.RawMessage(`{}`),
	})
	if !got.OK {
		t.Fatalf("ExecTool failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
	}
	if got.ArtifactRef == "" {
		t.Fatal("expected non-empty ArtifactRef on oversized nested tool result")
	}
	valMap, ok := got.Value.(map[string]any)
	if !ok {
		t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
	}
	if valMap["artifactRef"] != got.ArtifactRef {
		t.Fatalf("valMap[\"artifactRef\"] = %v, want %q", valMap["artifactRef"], got.ArtifactRef)
	}
}

func TestNestedForegroundShellDoesNotTriggerRunningJobsDisclosure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	// A foreground shell whose output exceeds the inline window retains a job_id
	// even though it completes cleanly in-band; that settled foreground job must
	// not set LaunchedHandle or trigger a running-jobs auto-disclosure.
	args, _ := json.Marshal(map[string]any{"command": "seq 1 400", "intent": "Running foreground command with retained output"})
	out := sess.codeMode.ExecNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-fg-1", "cell-fg-1", nil, codemode.NestedToolRequest{
		CallID: "inner-fg-1",
		Tool:   "shell",
		Args:   args,
	})
	if !out.OK {
		t.Fatalf("nested foreground shell failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
	}
	if out.LaunchedHandle != "" || out.Record.LaunchedHandle != "" {
		t.Fatalf("settled foreground shell set LaunchedHandle=%q (record=%q), want empty", out.LaunchedHandle, out.Record.LaunchedHandle)
	}

	res := tool.ExecResult{
		ToolName: "run_code",
		CallID:   "outer-fg-1",
		Output:   "settled-fg",
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "outer-fg-1",
			ToolCalls:   []schema.CodeToolCallRecord{out.Record},
		},
	}
	if err := sess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "outer-fg-1", Name: "run_code"}},
		[]tool.ExecResult{res},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
	}
	sess.mu.Lock()
	hasRunningJobs := slices.ContainsFunc(sess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
		return o.Identity.Name == skill.RunningJobsSkillName
	})
	sess.mu.Unlock()
	if hasRunningJobs {
		t.Fatalf("settled foreground nested shell spuriously admitted %q auto-disclosure", skill.RunningJobsSkillName)
	}
}

func TestNestedShellResultOmitsDuplicateTextMirrorAtJSBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	host := sess.codeMode.NewBridgeHost(tripwireCtx(t), "outer-sh-1", "cell-sh-1", &codemode.NestedCallScheduler{})
	args, _ := json.Marshal(map[string]any{"command": "echo dedup-probe", "intent": "Probing shell return shape"})
	got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-sh-1",
		Name:   "shell",
		Args:   args,
	})
	if !got.OK {
		t.Fatalf("ExecTool(shell) failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
	}
	valMap, ok := got.Value.(map[string]any)
	if !ok {
		t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
	}
	output, _ := valMap["output"].(string)
	if !strings.Contains(output, "dedup-probe") {
		t.Fatalf("valMap[output] = %q, want output containing dedup-probe", output)
	}
	if _, hasText := valMap["text"]; hasText {
		t.Fatalf("JS bridge shell value duplicated output into enumerable \"text\" key: keys=%v", valMap)
	}
	if _, hasStdout := valMap["stdout"]; hasStdout {
		t.Fatalf("streaming shell value fabricated stdout on combined pipe: keys=%v", valMap)
	}
	if _, hasStderr := valMap["stderr"]; hasStderr {
		t.Fatalf("streaming shell value fabricated stderr on combined pipe: keys=%v", valMap)
	}
}

func TestReadFileStructuredValue_SetsNumberedFlagForHugeUnnumberedTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "huge.log")
	// Exceed execenv.ReadTotalLinesScanCap (2 MiB) so negative offset emits unnumbered tail.
	var sb strings.Builder
	padLine := strings.Repeat("x", 100) + "\n"
	for sb.Len() <= 2*1024*1024+4096 {
		sb.WriteString(padLine)
	}
	sb.WriteString("12:34:56 INFO started\n23:59:59 WARN done\n")
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)
	sess := newSession(t, withEnv(env))

	// 1. Negative offset on >2 MiB file -> unnumbered tail (numbered=false).
	tailArgs, _ := json.Marshal(map[string]any{"file_path": logPath, "offset": -2})
	tailRes := sess.reg.ExecuteCall(tripwireCtx(t), env, llm.ToolCallData{
		ID:        "rf-tail",
		Name:      "read_file",
		Arguments: tailArgs,
	})
	if tailRes.IsError {
		t.Fatalf("read_file tail failed: %s", tailRes.Output)
	}
	tailSV, ok := tailRes.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("tail StructuredValue = %T, want map[string]any", tailRes.StructuredValue)
	}
	if numbered, has := tailSV["numbered"].(bool); !has || numbered {
		t.Fatalf("tail StructuredValue[numbered] = %#v (has=%v), want false", tailSV["numbered"], has)
	}
	if tailSV["header_lines"] != 1 || tailSV["shown_lines"] != 2 {
		t.Fatalf("tail StructuredValue header_lines=%#v shown_lines=%#v, want 1 and 2", tailSV["header_lines"], tailSV["shown_lines"])
	}

	// 2. Positive offset window -> numbered lines with start_line/end_line.
	headArgs, _ := json.Marshal(map[string]any{"file_path": logPath, "offset": 1, "limit": 2})
	headRes := sess.reg.ExecuteCall(tripwireCtx(t), env, llm.ToolCallData{
		ID:        "rf-head",
		Name:      "read_file",
		Arguments: headArgs,
	})
	if headRes.IsError {
		t.Fatalf("read_file head failed: %s", headRes.Output)
	}
	headSV, ok := headRes.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("head StructuredValue = %T, want map[string]any", headRes.StructuredValue)
	}
	if numbered, has := headSV["numbered"].(bool); !has || !numbered {
		t.Fatalf("head StructuredValue[numbered] = %#v (has=%v), want true", headSV["numbered"], has)
	}
	if headSV["start_line"] != 1 || headSV["end_line"] != 2 {
		t.Fatalf("head start_line/end_line = %v/%v, want 1/2", headSV["start_line"], headSV["end_line"])
	}
}

func TestArtifactsCanonicalToolFilterEmptyOutputAndJobReaderBounds(t *testing.T) {
	t.Parallel()

	t.Run("toolFilter canonicalizes provider aliases and formats missing error with colon", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		sess.noteOuterToolResult(transparentResultsCall("c-sh1", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-sh1", "ok", false), "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "exec_command"})
		if err != nil {
			t.Fatalf("last(exec_command): %v", err)
		}
		if last["callId"] != "c-sh1" {
			t.Fatalf("last(exec_command) = %#v, want c-sh1", last)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "grep"})
		if err == nil || !strings.Contains(err.Error(), `"last:grep"`) {
			t.Fatalf("missing last:grep err = %v, want quoted \"last:grep\"", err)
		}
	})

	t.Run("cross-provider wire aliases resolve on Google and OpenAI profiles", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			profile     *provider.Profile
			captureName string
			queryAlias  string
		}{
			{
				name:        "google session resolves openai exec_command alias",
				profile:     newGeminiProfile("gemini-2.5-pro"),
				captureName: "run_shell_command",
				queryAlias:  "exec_command",
			},
			{
				name:        "openai session resolves google run_shell_command alias",
				profile:     NewOpenAIProfile("gpt-5.2"),
				captureName: "exec_command",
				queryAlias:  "run_shell_command",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sess := newSession(t,
					withProfile(tc.profile),
					withStateDir(t.TempDir()),
					withConfig(SessionConfig{
						CodeMode:       true,
						AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
						codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
					}),
				)
				_ = drainEvents(sess)
				host := sess.codeMode.NewBridgeHost(context.Background(), "outer-alias", "cell-alias", nil)

				sess.noteOuterToolResult(
					transparentResultsCall("c-cross", tc.captureName, `{}`),
					nil,
					transparentResultsExecResult("shell", "c-cross", "cross-provider-ok", false),
					"",
				)

				last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: tc.queryAlias})
				if err != nil {
					t.Fatalf("artifacts.last(%q): %v", tc.queryAlias, err)
				}
				if last["callId"] != "c-cross" || last["data"] != "cross-provider-ok" {
					t.Fatalf("artifacts.last(%q) = %#v, want c-cross", tc.queryAlias, last)
				}
				rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last:" + tc.queryAlias})
				if err != nil {
					t.Fatalf("artifacts.read(last:%s): %v", tc.queryAlias, err)
				}
				if rd["data"] != "cross-provider-ok" {
					t.Fatalf("artifacts.read(last:%s) = %#v, want cross-provider-ok", tc.queryAlias, rd)
				}
			})
		}
	})

	t.Run("empty 0-byte inline output is readable via last and read", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-empty",
			Output:     "[exit 0]",
			FullOutput: "[exit 0]",
			ToolState:  json.RawMessage(`{"type":"command","status":"completed","mode":"foreground","exit_code":0,"output":""}`),
		}
		sess.noteOuterToolResult(transparentResultsCall("c-empty", "shell", `{}`), nil, res, "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last(shell) empty: %v", err)
		}
		if v, ok := last["data"].(string); !ok || v != "" {
			t.Fatalf("last(shell) empty data = %#v (ok=%v), want empty string", last["data"], ok)
		}
		rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last"})
		if err != nil {
			t.Fatalf("read(last) empty: %v", err)
		}
		if rd["data"] != "" || rd["totalBytes"] != int64(0) || rd["eof"] != true {
			t.Fatalf("read(last) empty = %#v, want empty data, totalBytes=0, eof=true", rd)
		}
	})

	t.Run("jobRetainedReaderAt enforces ReaderAt bounds", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		jobID, _, _ := transparentResultsSeedJob(t, sess, owner, "abcdef", 1<<20)
		target, err := jobview.LocateRetainedTarget(sess.stateDir, jobID)
		if err != nil {
			t.Fatal(err)
		}
		r := codemode.NewJobRetainedReaderAt(target, 0, 6)

		buf := make([]byte, 4)
		if _, err := r.ReadAt(buf, -1); err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("ReadAt(-1) err = %v, want non-EOF negative-offset error", err)
		}
		if n, err := r.ReadAt(nil, 0); n != 0 || err != nil {
			t.Fatalf("ReadAt(empty, 0) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := r.ReadAt(buf, 6); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("ReadAt(4, 6) = (%d, %v), want (0, io.EOF)", n, err)
		}
		big := make([]byte, 10)
		if n, err := r.ReadAt(big, 4); n != 2 || !errors.Is(err, io.EOF) || string(big[:n]) != "ef" {
			t.Fatalf("ReadAt(10, 4) = (%d, %v, %q), want (2, io.EOF, \"ef\")", n, err, string(big[:n]))
		}
	})
}
