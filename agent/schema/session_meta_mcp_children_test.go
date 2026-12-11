package schema

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// TestSessionMetaRoundTripsMCPChildrenMarker pins that the nonsecret ACP MCP
// children allowlist survives a load/save cycle. A meta.json carrying the
// marker is loaded and re-saved; the persisted bytes must still carry it with
// the same values, so a resume keeps the session's curated child surfaces.
func TestSessionMetaRoundTripsMCPChildrenMarker(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	sessDir := SessionsDir(dir)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"id":"` + id + `","mcp_children_enabled":["opencode","claude"]}`)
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
	var decoded struct {
		MCPChildrenEnabled []string `json:"mcp_children_enabled"`
	}
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decode saved meta: %v", err)
	}
	if want := []string{"opencode", "claude"}; !slices.Equal(decoded.MCPChildrenEnabled, want) {
		t.Fatalf("mcp_children_enabled = %v after round trip, want %v", decoded.MCPChildrenEnabled, want)
	}
}
