package schema

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// TestSessionMetaFieldsRoundTrip proves that each folded SessionMeta field
// round-trips through JSON and the session-meta file helpers under its
// persisted wire key and follows its zero-value omission contract.
func TestSessionMetaFieldsRoundTrip(t *testing.T) {
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	tests := []struct {
		name            string
		wireKey         string
		set             func(*SessionMeta)
		wantJSON        string
		omittedWhenZero bool
	}{
		// LastMessage persists as last_message and is absent until the session has
		// written an agent message, so an older meta and a silent session read the
		// same.
		{
			name:            "last_message round-trips and is omitted at zero",
			wireKey:         "last_message",
			set:             func(m *SessionMeta) { m.LastMessage = "Three layouts are ready for review." },
			wantJSON:        `"last_message":"Three layouts are ready for review."`,
			omittedWhenZero: true,
		},
		// LastTurnEndedAt persists as last_turn_ended_at and round-trips exactly, and
		// is absent until a turn has ended, so an older meta and a session that never
		// ran read the same.
		{
			name:            "last_turn_ended_at round-trips and is omitted at zero",
			wireKey:         "last_turn_ended_at",
			set:             func(m *SessionMeta) { m.LastTurnEndedAt = time.Date(2026, 9, 26, 12, 0, 0, 123_000_000, time.UTC) },
			wantJSON:        `"last_turn_ended_at":"2026-09-26T12:00:00.123Z"`,
			omittedWhenZero: true,
		},
		// TestSessionMetaRoundTripsMCPChildrenMarker pins that the nonsecret ACP MCP
		// children allowlist survives a load/save cycle. A meta.json carrying the
		// marker is loaded and re-saved; the persisted bytes must still carry it with
		// the same values, so a resume keeps the session's curated child surfaces.
		{
			name:            "mcp_children_enabled round-trips and is omitted at zero",
			wireKey:         "mcp_children_enabled",
			set:             func(m *SessionMeta) { m.MCPChildrenEnabled = []string{"opencode", "claude"} },
			wantJSON:        `"mcp_children_enabled":["opencode","claude"]`,
			omittedWhenZero: true,
		},
		// TestSessionMetaRoundTripsMCPToolsMarker pins that the nonsecret ACP
		// MCP-tools opt-in marker survives a load/save cycle. A meta.json carrying the
		// marker is loaded and re-saved; the persisted bytes must still carry it.
		{
			name:            "mcp_tools_enabled round-trips and is omitted at zero",
			wireKey:         "mcp_tools_enabled",
			set:             func(m *SessionMeta) { m.MCPToolsEnabled = true },
			wantJSON:        `"mcp_tools_enabled":true`,
			omittedWhenZero: true,
		},
		{
			name:            "human_note round-trips and is omitted at zero",
			wireKey:         "human_note",
			set:             func(m *SessionMeta) { m.HumanNote = "human hello" },
			wantJSON:        `"human_note":"human hello"`,
			omittedWhenZero: true,
		},
		{
			name:            "agent_note round-trips and is omitted at zero",
			wireKey:         "agent_note",
			set:             func(m *SessionMeta) { m.AgentNote = "agent hello" },
			wantJSON:        `"agent_note":"agent hello"`,
			omittedWhenZero: true,
		},
		{
			name:    "session_urls round-trips and is omitted at zero",
			wireKey: "session_urls",
			set: func(m *SessionMeta) {
				m.SessionURLs = []SessionURL{{ID: "u1", URL: "https://x.test/y", Label: "x", AddedBy: "agent"}}
			},
			wantJSON:        `"session_urls":[{"id":"u1","url":"https://x.test/y","label":"x","added_by":"agent"}]`,
			omittedWhenZero: true,
		},
		// TestSessionMeta_CumulativeUsageOmitzero proves CumulativeUsage and WorkMillis
		// marshal onto SessionMeta when set, and are both omitted (via omitzero) on a
		// zero-valued legacy SessionMeta, so old metas without these fields round-trip
		// unchanged (WS2 working-state-metrics).
		{
			name:    "cumulative_usage round-trips and is omitted at zero",
			wireKey: "cumulative_usage",
			set: func(m *SessionMeta) {
				m.CumulativeUsage = CumulativeUsage{
					InputTokens:     100,
					OutputTokens:    200,
					CacheReadTokens: 50,
					TotalTokens:     300,
				}
			},
			wantJSON:        `"cumulative_usage":{"input_tokens":100,"output_tokens":200,"cache_read_tokens":50,"total_tokens":300}`,
			omittedWhenZero: true,
		},
		{
			name:            "work_millis round-trips and is omitted at zero",
			wireKey:         "work_millis",
			set:             func(m *SessionMeta) { m.WorkMillis = 45000 },
			wantJSON:        `"work_millis":45000`,
			omittedWhenZero: true,
		},
		// TestSessionMeta_WorktreeFieldsJSONRoundTrip covers the native worktree tools
		// spec §7 "Persistence and resume" persisted fields: WorktreePath,
		// WorktreeManaged, and WorktreeRestoreRoot must survive a JSON marshal/unmarshal
		// round-trip byte-identically, since RestoreSessionFromMeta reads them straight
		// off the decoded struct.
		// TestSessionMeta_WorktreeFieldsFileRoundTrip covers the same fields through
		// the actual SaveSessionMeta/LoadSessionMeta disk path (afero-backed).
		// The non-managed / not-in-a-worktree zero value must omit all three
		// fields from the wire form (omitempty) — a resumed session with no
		// worktree history should not grow persisted cruft.
		{
			name:            "worktree_path round-trips and is omitted at zero",
			wireKey:         "worktree_path",
			set:             func(m *SessionMeta) { m.WorktreePath = "/repo/.worktrees/proj/lane-a" },
			wantJSON:        `"worktree_path":"/repo/.worktrees/proj/lane-a"`,
			omittedWhenZero: true,
		},
		{
			name:            "worktree_managed round-trips and is omitted at zero",
			wireKey:         "worktree_managed",
			set:             func(m *SessionMeta) { m.WorktreeManaged = true },
			wantJSON:        `"worktree_managed":true`,
			omittedWhenZero: true,
		},
		{
			name:            "worktree_restore_root round-trips and is omitted at zero",
			wireKey:         "worktree_restore_root",
			set:             func(m *SessionMeta) { m.WorktreeRestoreRoot = "/repo" },
			wantJSON:        `"worktree_restore_root":"/repo"`,
			omittedWhenZero: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := SessionMeta{ID: id}
			tc.set(&meta)

			data, err := json.Marshal(meta)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(data), tc.wantJSON) {
				t.Fatalf("marshal = %s, want %s", data, tc.wantJSON)
			}

			var back SessionMeta
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(back, meta) {
				t.Fatalf("round trip = %+v, want %+v", back, meta)
			}

			zeroData, err := json.Marshal(SessionMeta{ID: id})
			if err != nil {
				t.Fatalf("marshal zero: %v", err)
			}
			var zeroKeys map[string]json.RawMessage
			if err := json.Unmarshal(zeroData, &zeroKeys); err != nil {
				t.Fatalf("unmarshal zero: %v", err)
			}
			_, present := zeroKeys[tc.wireKey]
			if present == tc.omittedWhenZero {
				t.Fatalf("zero meta key %q present = %v (%s), want omitted = %v", tc.wireKey, present, zeroData, tc.omittedWhenZero)
			}

			mem := afero.NewMemMapFs()
			first := meta
			first.Revision = 1
			if err := SaveSessionMetaWithFS(mem, "/state", first); err != nil {
				t.Fatalf("save: %v", err)
			}
			loaded, err := loadSessionMetaFS(mem, "/state", first.ID)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !reflect.DeepEqual(loaded, first) {
				t.Fatalf("file round trip = %+v, want %+v", loaded, first)
			}
			if err := SaveSessionMetaWithFS(mem, "/state", loaded); err != nil {
				t.Fatalf("rewrite save: %v", err)
			}
			got, err := loadSessionMetaFS(mem, "/state", loaded.ID)
			if err != nil {
				t.Fatalf("rewrite load: %v", err)
			}
			wantRewritten := meta
			wantRewritten.Revision = 2
			if !reflect.DeepEqual(got, wantRewritten) {
				t.Fatalf("rewritten file round trip = %+v, want %+v", got, wantRewritten)
			}
			persisted, err := afero.ReadFile(mem, SessionMetaPath("/state", loaded.ID))
			if err != nil {
				t.Fatalf("read rewritten meta: %v", err)
			}
			if !strings.Contains(string(persisted), tc.wireKey) || !strings.Contains(string(persisted), tc.wantJSON) {
				t.Fatalf("rewritten meta = %s, want key %q and %s", persisted, tc.wireKey, tc.wantJSON)
			}
		})
	}
}

func TestSessionMetaSharedNotesDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSessionMeta(dir, SessionMeta{ID: "notesempty1"}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	got, err := LoadSessionMeta(dir, "notesempty1")
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got.HumanNote != "" || got.AgentNote != "" || len(got.SessionURLs) != 0 {
		t.Fatalf("defaults = %+v", got)
	}
}

// TestLoadSessionMetaIgnoresTheRetiredNoProjectPromptsKey pins that a meta
// written by a build that still had the no_project_prompts setting keeps
// loading after the setting's removal.
func TestLoadSessionMetaIgnoresTheRetiredNoProjectPromptsKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id := "retiredkey1"
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Config: ConfigSnapshot{NonInteractive: true}}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	path := SessionMetaPath(dir, id)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	config, ok := doc["config"].(map[string]any)
	if !ok {
		t.Fatalf("meta has no config object: %s", raw)
	}
	config["no_project_prompts"] = true
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if !got.Config.NonInteractive {
		t.Fatalf("config = %+v, want the rest of the meta intact", got.Config)
	}
}
