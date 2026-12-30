package toolexec

import (
	"encoding/json"
	"math"
	"testing"

	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/llm"
)

func TestCommitPreparedRepairs_MarshalFailureDoesNotPartiallyCommitIssue831(t *testing.T) {
	t.Parallel()
	raw := json.RawMessage(`{"s":"raw"}`)
	res := PrepareResult{Call: llm.ToolCallData{Arguments: raw}}
	changes := []repair.Change{{Kind: repair.ChangeCoerceType, Field: "n", Detail: `"NaN"→NaN`}}
	if err := commitPreparedRepairs(&res, map[string]any{"n": math.NaN()}, changes); err == nil {
		t.Fatal("non-finite arguments unexpectedly marshaled")
	}
	if len(res.Changes) != 0 {
		t.Fatalf("marshal failure committed changes: %+v", res.Changes)
	}
	if string(res.Call.Arguments) != string(raw) {
		t.Fatalf("marshal failure changed arguments to %q, want %q", res.Call.Arguments, raw)
	}
}
