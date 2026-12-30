package toolexec

import (
	"encoding/json"
	"testing"
)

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
