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
	snapshot := json.RawMessage(`{"schema_version":1,"bindings":[["tools",{"$t":"obj","id":1,"e":[["count",1]]}],["zAlias",{"$t":"ref","id":1}]]}`)
	h := startWorker(t, "test-restore", 1)
	ready := h.sendInit(codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           "test-restore",
		BootstrapJS:       "globalThis.tools = { builtIn: true };",
		WorkspaceSnapshot: snapshot,
	}, nil)
	for _, e := range ready.Manifest {
		if e.Name == "tools" {
			t.Fatalf("restored manifest still publishes reserved global 'tools': %+v", ready.Manifest)
		}
	}

	done, _ := h.evalSimple(1, `return { count: load("zAlias").count, tools_dropped: workspace.keys().indexOf("tools") < 0 };`)
	if !done.OK {
		t.Fatalf("cell after restore failed: %s", done.Error)
	}
	var got struct {
		Count        int  `json:"count"`
		ToolsDropped bool `json:"tools_dropped"`
	}
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got.Count != 1 || !got.ToolsDropped {
		t.Fatalf("restored cell got %+v, want count=1 and 'tools' absent from the workspace", got)
	}
}
