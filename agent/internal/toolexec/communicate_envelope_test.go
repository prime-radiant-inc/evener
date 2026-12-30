package toolexec

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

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

func FuzzStringifiedCommunicateOutput(f *testing.F) {
	for _, raw := range []string{
		`{"message":"ok","id":9007199254740993}`, "{}\n", `null`, `[]`, `{} {}`, `{}x`, "{\"k\":\"\xff\"}",
		`{"data":` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + `}`,
		`{"data":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`,
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 64<<10 {
			t.Skip()
		}
		// Unmarshal requires exactly one value. RawMessage keeps number tokens
		// independent of the streaming decoder's choice of number representation.
		var fields map[string]json.RawMessage
		valid := utf8.ValidString(raw) && llm.WithinJSONDepth([]byte(raw), 64) &&
			json.Unmarshal([]byte(raw), &fields) == nil && fields != nil
		got, err := decodeDefaultCommunicateOutputString(raw)
		if (err == nil) != valid {
			t.Fatalf("accepted = %t, want %t (err = %v)", err == nil, valid, err)
		}
		if !valid {
			return
		}
		if got == nil || len(got) != len(fields) {
			t.Fatalf("decoded %d fields, want %d", len(got), len(fields))
		}
		for key, value := range fields {
			v, ok := got[key]
			if !ok {
				t.Fatalf("lost field %q", key)
			}
			if (value[0] == '-' || value[0] >= '0' && value[0] <= '9') && v != json.Number(value) {
				t.Fatalf("field %q = %v (%T), want exact number %s", key, v, v, value)
			}
		}
	})
}
