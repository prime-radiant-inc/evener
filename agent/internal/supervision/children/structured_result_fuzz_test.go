//go:build evenerfuzz

package children

import (
	"encoding/json"
	"strconv"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// Compare the decoded schema and value against integer arithmetic, including
// neighbors that collapse to the same float64.
func FuzzStructuredResultMinimum(f *testing.F) {
	const boundary int64 = 1 << 53
	f.Add(boundary, boundary+1)
	f.Add(boundary+1, boundary+1)
	f.Add(-boundary-1, -boundary)
	f.Add(int64(1), int64(0))
	f.Fuzz(func(t *testing.T, value, minimum int64) {
		schema := json.RawMessage(`{"minimum":` + strconv.FormatInt(minimum, 10) + `}`)
		raw := strconv.FormatInt(value, 10)
		var packet delegatestore.TerminalPacket
		CaptureStructuredResult(&packet, schema, json.Number(raw), true)
		if string(packet.StructuredResult) != raw || packet.StructuredResultSource != "schema" {
			t.Fatalf("retained %s from %q, want %s from schema", packet.StructuredResult, packet.StructuredResultSource, raw)
		}
		wantReason := ""
		if value < minimum {
			wantReason = "schema_validation_failed"
		}
		if packet.StructuredResultValid == nil || *packet.StructuredResultValid != (value >= minimum) || packet.StructuredResultReason != wantReason {
			t.Fatalf("%d against %s: %#v, want reason %q", value, schema, packet, wantReason)
		}
	})
}
