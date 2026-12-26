package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func callRegisteredTool(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name, args string) tool.ExecResult {
	t.Helper()
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)})
}

func TestApplyPatchRefusesEnvironmentWithoutFileMutation(t *testing.T) {
	reg := tool.NewRegistry()
	if err := registerShellTools(reg, nil, &toolDeps{}); err != nil {
		t.Fatal(err)
	}
	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}
	if _, ok := any(env).(execenv.FileMutator); ok {
		t.Fatal("fixture environment unexpectedly supports file mutation")
	}
	result := callRegisteredTool(t, reg, env, "apply_patch", `{"patch":"*** Begin Patch\n*** End Patch"}`)
	if !result.IsError {
		t.Fatalf("apply_patch on an environment without file mutation succeeded: %#v", result)
	}
}

func TestApplyPatchRejectsMalformedPatchOnLocalEnvironment(t *testing.T) {
	reg := tool.NewRegistry()
	if err := registerShellTools(reg, nil, &toolDeps{}); err != nil {
		t.Fatal(err)
	}
	result := callRegisteredTool(t, reg, execenv.NewLocalExecutionEnvironment(t.TempDir()), "apply_patch", `{"patch":"invalid"}`)
	if !result.IsError {
		t.Fatalf("malformed patch succeeded: %#v", result)
	}
}

func TestShellToolResultLimitIsRaisedToTheJSONMinimum(t *testing.T) {
	enforceShellToolJSONLimit(nil)
	if got := shellToolResultMaxChars(nil); got != shellToolResultDefaultMaxChars {
		t.Fatalf("nil registry limit = %d, want the default %d", got, shellToolResultDefaultMaxChars)
	}
	empty := tool.NewRegistry()
	enforceShellToolJSONLimit(empty)
	if got := shellToolResultMaxChars(empty); got != shellToolResultDefaultMaxChars {
		t.Fatalf("registry without shell limit = %d, want the default %d", got, shellToolResultDefaultMaxChars)
	}

	low := tool.NewRegistry()
	if err := low.Register(tool.RegisteredTool{
		Definition: tool.DefShell(),
		Limit:      schema.ToolOutputLimit{MaxChars: 1},
		Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "", nil },
	}); err != nil {
		t.Fatal(err)
	}
	if got := shellToolResultMaxChars(low); got != shellToolResultMinJSONChars {
		t.Fatalf("limit below the JSON minimum reported as %d, want %d", got, shellToolResultMinJSONChars)
	}
	enforceShellToolJSONLimit(low)
	if got := low.Get("shell").Limit.MaxChars; got != shellToolResultMinJSONChars {
		t.Fatalf("registered shell limit after enforcement = %d, want %d", got, shellToolResultMinJSONChars)
	}
}

func TestShellTimeoutPolicyKeepsExplicitTimeoutWithoutPolicy(t *testing.T) {
	args := shellArgs{BlockTimeoutMS: 20}
	if got := applyShellTimeoutPolicy(nil, args); got.BlockTimeoutMS != 20 {
		t.Fatalf("nil deps changed the timeout: %#v", got)
	}
	if got := applyShellTimeoutPolicy(&toolDeps{}, args); got.BlockTimeoutMS != 20 {
		t.Fatalf("deps without a policy changed the timeout: %#v", got)
	}
	deps := &toolDeps{cmdTimeouts: func() (int, int) { return 10, 30 }}
	if got := applyShellTimeoutPolicy(deps, args); got.BlockTimeoutMS != 20 {
		t.Fatalf("explicit timeout under the cap was changed: %#v", got)
	}
}

func TestOutputWindowStatusReportsEvictionOverTruncation(t *testing.T) {
	for _, tc := range []struct {
		dropped   int64
		truncated bool
		want      string
	}{
		{dropped: 1, truncated: true, want: "evicted"},
		{dropped: 1, truncated: false, want: "evicted"},
		{dropped: 0, truncated: true, want: "windowed"},
		{dropped: 0, truncated: false, want: "all_retained"},
	} {
		if got := outputWindowStatus(10, tc.dropped, tc.truncated); got != tc.want {
			t.Errorf("outputWindowStatus(dropped=%d, truncated=%v) = %q, want %q", tc.dropped, tc.truncated, got, tc.want)
		}
	}
}

func TestShellStringPtrOrNilDropsEmptyStrings(t *testing.T) {
	if shellStringPtrOrNil("") != nil {
		t.Fatal("empty string was retained")
	}
	if got := shellStringPtrOrNil("x"); got == nil || *got != "x" {
		t.Fatalf("non-empty string = %v", got)
	}
}

// A single entry larger than the listing budget is still returned, so a caller
// paging by offset always moves past it.
func TestPaginateDirEntriesReturnsAnEntryLargerThanTheBudget(t *testing.T) {
	entries := []execenv.DirEntry{{Name: strings.Repeat("x", listDirCharBudget)}, {Name: "tail"}}
	got := paginateDirEntries(".", entries, 0, 0)
	if got.Returned != 1 || !got.Truncated || got.Entries[0].Name != entries[0].Name {
		t.Fatalf("page returned %d entries, truncated %v, want the oversized entry alone", got.Returned, got.Truncated)
	}
}
