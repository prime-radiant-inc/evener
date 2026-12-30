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

// A provider that double-encodes the output object reaches the same terminal
// capture through the repair promotion, which must preserve exact integers
// too: otherwise the guarantee depends on which JSON shape the model chose.
func TestStringifiedCommunicateOutputPreservesExactIntegers(t *testing.T) {
	t.Parallel()
	decoded, err := decodeDefaultCommunicateOutputString(
		`{"message":"report","data":{"large_id":9007199254740993},"artifacts":[]}`)
	if err != nil {
		t.Fatalf("decode stringified output: %v", err)
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %#v, want an object", decoded["data"])
	}
	if got, ok := data["large_id"].(json.Number); !ok || got != json.Number("9007199254740993") {
		t.Fatalf("large_id = %#v, want json.Number 9007199254740993", data["large_id"])
	}
}
