package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// TestToolDeps_ShellTimeoutClamp drives the shell tool through registerShellTools
// with a fake toolDeps (no real *Session). It proves the seam: the handler reads
// its timeout policy from deps.cmdTimeouts and clamps an over-long request to the
// max, with the clamped value reaching the environment's ExecCommand.
func TestToolDeps_ShellTimeoutClamp(t *testing.T) {
	t.Parallel()
	// Shell has no per-call wait knob (its wait knob is `background`), so the
	// session default command timeout is the value clamped to maxTimeout.
	run := func(t *testing.T, defTimeout, maxTimeout, want int) {
		t.Helper()
		deps := &toolDeps{
			cmdTimeouts: func() (int, int) { return defTimeout, maxTimeout },
		}
		reg := tool.NewRegistry()
		if err := registerShellTools(reg, nil, deps); err != nil {
			t.Fatalf("registerShellTools: %v", err)
		}
		env := &captureEnv{wd: "/work"}
		res := reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo hi"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %q", res.Output)
		}
		if got := env.LastTimeoutMS(); got != want {
			t.Fatalf("timeout: got %d, want %d", got, want)
		}
	}

	// Default above the max is clamped to the max.
	t.Run("default clamped to max", func(t *testing.T) { run(t, 120_000, 30_000, 30_000) })
	// Default below the max is used as-is.
	t.Run("default under max", func(t *testing.T) { run(t, 5_000, 30_000, 5_000) })
}

func TestToolDeps_ReadBeforeWriteWarning(t *testing.T) {
	t.Parallel()

	write := func(readFirst bool) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if readFirst {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"b"}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("write_file: %+v", result)
		}
		return result.Output
	}

	unread, read := write(false), write(true)
	if unread == read || !strings.HasSuffix(unread, read) {
		t.Fatalf("expected a warning prefix only for the unread file: unread=%q, read=%q", unread, read)
	}
}

func TestToolDeps_WriteFileCreditsEditFile(t *testing.T) {
	t.Parallel()

	// The environment returns the same operation summaries without tool warnings.
	control := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(control.Cleanup)
	created, err := control.WriteFile("target.txt", "a")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := control.EditFile("target.txt", "a", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(priorTool string) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if priorTool == "write_file" {
			write := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"a"}`)
			if write.IsError || write.Output != created {
				t.Fatalf("creation = %q, want %q", write.Output, created)
			}
		} else if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if priorTool == "read_file" {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "edit_file", `{"file_path":"target.txt","edits":[{"old_string":"a","new_string":"b"}]}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("edit_file: %+v", result)
		}
		return result.Output
	}

	external, written, read := edit(""), edit("write_file"), edit("read_file")
	if written != edited || read != edited || external == edited || !strings.HasSuffix(external, edited) {
		t.Fatalf("edit after external write=%q, write_file=%q, read_file=%q, raw=%q", external, written, read, edited)
	}
}
