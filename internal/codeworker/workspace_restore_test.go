package codeworker_test

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorkerRestoreDecodesReservedEntriesBeforeSuppressingPublish pins the
// restore order for old snapshots that carry a user binding under a reserved
// name: every serialized entry must be decoded (so circular reference ids the
// reserved entry defined resolve), and only the publish step onto
// __evener_ws__ may suppress reserved names. Skipping the reserved entry
// before decoding used to fail the whole restore with "missing circular
// reference id".
func TestWorkerRestoreDecodesReservedEntriesBeforeSuppressingPublish(t *testing.T) {
	t.Parallel()
	snapshot := json.RawMessage(`{"schema_version":1,"bindings":[["fs",{"$t":"obj","id":1,"e":[["count",1]]}],["zAlias",{"$t":"ref","id":1}]]}`)
	h := startWorker(t, "test-restore", 1)
	h.send(codemodewire.FrameInit, 0, "init-restore", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           "test-restore",
		WorkspaceSnapshot: snapshot,
	})
	f := h.readFrame()
	if f.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", f.Type)
	}
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(f, &ready); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		t.Fatalf("ready failed: code=%q err=%q, want the aliased circular object to restore (decode every entry, suppress only at publish)", ready.ErrorCode, ready.Error)
	}
	for _, e := range ready.Manifest {
		if e.Name == "fs" {
			t.Fatalf("restored manifest still publishes reserved global 'fs': %+v", ready.Manifest)
		}
	}

	done, _ := h.evalSimple(1, `return { count: load("zAlias").count, fs_dropped: workspace.keys().indexOf("fs") < 0 };`)
	if !done.OK {
		t.Fatalf("cell after restore failed: %s", done.Error)
	}
	var got struct {
		Count     int  `json:"count"`
		FsDropped bool `json:"fs_dropped"`
	}
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got.Count != 1 || !got.FsDropped {
		t.Fatalf("restored cell got %+v, want count=1 and 'fs' absent from the workspace", got)
	}
}
