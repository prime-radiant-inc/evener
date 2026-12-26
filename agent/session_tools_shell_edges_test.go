package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func callRegisteredTool(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name, args string) tool.ExecResult {
	t.Helper()
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)})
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

// A configured shell limit too small to hold the result's JSON is raised.
func TestSessionRaisesAShellOutputLimitBelowTheJSONMinimum(t *testing.T) {
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{"shell": {MaxChars: 1}}
	s := newSession(t, withConfig(cfg))
	if got := s.reg.Get("shell").Limit.MaxChars; got != shellToolResultMinJSONChars {
		t.Fatalf("shell limit = %d, want %d", got, shellToolResultMinJSONChars)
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
