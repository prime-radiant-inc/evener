package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEnvironmentInfo_WorkspaceAlwaysShipsOnWire locks in that Workspace has
// no "omitempty" tag: encoding/json can never omit a struct value regardless
// of the tag, so the "workspace" key ships even for a zero-valued
// WorkspaceInfo (e.g. the synthetic EnvironmentInfo built for non-native
// sessions, which never sets Workspace at all). Consumers (session_prompts.go)
// read Workspace.Tree/Workspace.BuildInfo directly and don't distinguish an
// absent Workspace from a present-but-empty one, so the tag was already a
// no-op lie.
func TestEnvironmentInfo_WorkspaceAlwaysShipsOnWire(t *testing.T) {
	data, err := json.Marshal(EnvironmentInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"workspace":{`) {
		t.Fatalf("expected workspace key present even when unset, got %s", data)
	}
}

// TestTurn_UsageAlwaysShipsOnWire locks in that Usage has no "omitempty" tag:
// encoding/json can never omit a struct value regardless of the tag, so a
// non-assistant turn (which never sets Usage) still ships a zero-valued
// "usage" key. Nothing decodes this field by checking key presence — every
// reader (agent/internal/atif, appwire.EvenerUsageFromLLM) checks the token
// count fields themselves — so the tag was already a no-op lie.
func TestTurn_UsageAlwaysShipsOnWire(t *testing.T) {
	data, err := json.Marshal(Turn{Kind: TurnUserInput})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"usage":{`) {
		t.Fatalf("expected usage key present even on a non-assistant turn, got %s", data)
	}
}

func TestHookInfoAnnouncement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		info HookInfo
		want string
	}{
		{
			name: "all labels",
			info: HookInfo{
				Event:      "pre",
				PluginName: "myplugin",
				Matcher:    "exec_command",
				HookType:   "pre",
				ExitCode:   0,
			},
			want: "pre hook myplugin exec_command pre exit 0",
		},
		{
			name: "default event label",
			info: HookInfo{ExitCode: 1},
			want: "hook hook exit 1",
		},
		{
			name: "trim and omit empty labels",
			info: HookInfo{Event: "  post  ", PluginName: "  ", ExitCode: 2},
			want: "post hook exit 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.info.Announcement(); got != tc.want {
				t.Fatalf("Announcement() = %q, want %q", got, tc.want)
			}
		})
	}
}
