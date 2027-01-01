package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func callRegisteredTool(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name, args string) tool.ExecResult {
	t.Helper()
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)})
}

func s3cov_exec(t *testing.T, s *Session, name, argsJSON string) tool.ExecResult {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c",
		Name:      name,
		Arguments: json.RawMessage(argsJSON),
	})
	return res
}

func w3sub_shellReg(t *testing.T, s *Session) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	deps := &toolDeps{cmdTimeouts: func() (int, int) { return 5000, 30000 }}
	if err := registerShellTools(reg, s, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, s, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}
	return reg
}

func w3sub_call(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c1", Name: name, Arguments: raw})
}

func TestApplyPatchRejectsMalformedPatchOnLocalEnvironment(t *testing.T) {
	reg := tool.NewRegistry()
	deps := &toolDeps{}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	result := callRegisteredTool(t, reg, execenv.NewLocalExecutionEnvironment(t.TempDir()), "apply_patch", `{"patch":"invalid"}`)
	if !result.IsError {
		t.Fatalf("malformed patch succeeded: %#v", result)
	}
}

// The shell handler rejects a negative max_runtime_ms in parseShellToolArgs
// before it ever touches the environment.
func TestW3Sub_RegisterShellTools_ParseError(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	res := w3sub_call(t, reg, &captureEnv{wd: "/work"}, "shell", map[string]any{
		"command": "echo hi", "max_runtime_ms": -5,
	})
	if !res.IsError {
		t.Fatalf("expected a parse error, got: %q", res.Output)
	}
}

// A StreamingExecutor environment with no initialized JobManager fails fast. The local execenv is a StreamingExecutor.
func TestW3Sub_RegisterShellTools_StreamingNoJobManager(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil) // nil session -> nil jobManager
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	res := w3sub_call(t, reg, env, "shell", map[string]any{"command": "echo hi"})
	if !res.IsError || !strings.Contains(res.Output, "JobManager") {
		t.Fatalf("expected an uninitialized-JobManager error, got: %q", res.Output)
	}
}

// searchEnv lists entries and records the search it was asked for.
type searchEnv struct {
	captureEnv
	entries  []execenv.DirEntry
	listed   string
	depth    int
	searched []any
}

func (e *searchEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	e.listed, e.depth = path, depth
	return e.entries, nil
}

func (e *searchEnv) Grep(_ context.Context, pattern, path, glob string, caseInsensitive bool, maxResults int, outputMode string, _ ...int) (string, error) {
	e.searched = []any{pattern, path, glob, caseInsensitive, maxResults, outputMode}
	return "matched", nil
}

func TestW3Sub_RegisterShellTools_ListDirOffsetLimit(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	for i := range 10 {
		env.entries = append(env.entries, execenv.DirEntry{Name: fmt.Sprintf("entry-%d", i), IsDir: true})
	}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "list_dir", map[string]any{
		"path": "/work", "depth": 2.0, "offset": 3.0, "limit": 5.0,
	})
	if res.IsError || env.listed != "/work" || env.depth != 2 {
		t.Fatalf("list_dir = %q (error %t) over %s at depth %d", res.Output, res.IsError, env.listed, env.depth)
	}
	for i := range 10 {
		if got, want := strings.Contains(res.Output, fmt.Sprintf("entry-%d/", i)), i >= 3 && i < 8; got != want {
			t.Errorf("entry-%d listed = %t, want %t: %q", i, got, want, res.Output)
		}
	}
}

func TestW3Sub_RegisterShellTools_GrepArgs(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "grep", map[string]any{
		"pattern": "x", "path": "/work", "case_insensitive": true, "max_results": 5.0, "output_mode": "content",
	})
	if want := []any{"x", "/work", "", true, 5, "content"}; res.IsError || !reflect.DeepEqual(env.searched, want) {
		t.Fatalf("grep = %q (error %t), searched %v, want %v", res.Output, res.IsError, env.searched, want)
	}
}
