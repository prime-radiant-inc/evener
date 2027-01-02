//go:build evenerfuzz

package delegatetree

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// FuzzStoppedRunPacketAndPreparedFinish exercises JSON metadata decoding on
// arbitrary byte slices so malformed or null metadata never panics or drops
// stopped restamping.
func FuzzStoppedRunPacketAndPreparedFinish(f *testing.F) {
	f.Add([]byte(`{"outcome":"completed","scratch_path":"/tmp/s"}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{`))
	f.Add([]byte(`{"outcome":"exhausted","exhaustion_budget":"turns","exhaustion_limit":2,"resumable":false}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		stopped := StoppedRunPacket(delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Metadata: json.RawMessage(raw),
		})
		if stopped.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("stopped kind = %q, want %q", stopped.Kind, delegatestore.PacketTerminalError)
		}
		var meta TerminalPacketMetadata
		if err := json.Unmarshal(stopped.Metadata, &meta); err != nil {
			t.Fatalf("stopped metadata invalid JSON: %v (%q)", err, stopped.Metadata)
		}
		if meta.Outcome != delegatestore.OutcomeStopped || meta.Reason != delegatestore.ReasonStoppedByParent {
			t.Fatalf("stopped metadata = %+v, want stopped/stopped_by_parent", meta)
		}
		_ = PreparedFinish(delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketTerminalError,
			Metadata: json.RawMessage(raw),
		})
	})
}
