//go:build evenerfuzz

package acpinstall

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// FuzzReceiptDecode checks the installer's only decoded input: an
// installation's receipt. Arbitrary bytes must never panic and must decode to
// a plain string-to-string map or an error, and whatever decodes must survive
// the installer's own write-then-read round trip.
func FuzzReceiptDecode(f *testing.F) {
	f.Add([]byte(`{"@node":"9f86d081884c7d65","node_modules/pi/cli.js":"0f4e..."}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"nested":{"a":1}}`))
	f.Add([]byte(`{"dup":"a","dup":"b"}`))
	f.Add([]byte("\xff\xfe{}"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip() // Keep the fixture bounded: decode cost scales with input.
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "receipt.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		sums, err := readReceipt(dir)
		if err != nil {
			// A decode error is damage from the caller's point of view; Go's
			// decoder may leave partially decoded entries in the map, and the
			// caller discards them.
			return
		}
		round, err := json.Marshal(sums)
		if err != nil {
			t.Fatalf("decoded receipt does not re-encode: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "receipt.json"), round, 0o600); err != nil {
			t.Fatal(err)
		}
		again, err := readReceipt(dir)
		if err != nil {
			t.Fatalf("round-tripped receipt failed decode: %v", err)
		}
		if !maps.Equal(sums, again) {
			t.Fatalf("round trip changed receipts: %v -> %v", sums, again)
		}
	})
}
