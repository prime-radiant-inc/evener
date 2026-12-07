package schema

import (
	"encoding/json"
	"os"
	"testing"
)

// TestSessionMetaRoundTripsMCPToolsMarker pins that the nonsecret ACP
// MCP-tools opt-in marker survives a load/save cycle. A meta.json carrying the
// marker is loaded and re-saved; the persisted bytes must still carry it.
func TestSessionMetaRoundTripsMCPToolsMarker(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	sessDir := SessionsDir(dir)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"id":"` + id + `","mcp_tools_enabled":true}`)
	path := SessionMetaPath(dir, id)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	meta, err := LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	if err := SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("save meta: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved meta: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decode saved meta: %v", err)
	}
	marker, ok := decoded["mcp_tools_enabled"]
	if !ok {
		t.Fatalf("mcp_tools_enabled missing from round-tripped meta")
	}
	if marker != true {
		t.Fatalf("mcp_tools_enabled = %v, want true", marker)
	}
}
