package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// No client qualifies for arbitrary script execution yet. Resolve the pinned
// display before reporting runner availability; never evaluate on the host.
func debugHTMLTool(owner, session string) tool.RegisteredTool {
	dimension := map[string]any{"type": "integer", "minimum": 1, "maximum": 4000}
	return tool.RegisteredTool{
		ReadOnly: true,
		Definition: llm.ToolDefinition{
			Name:        "debug_html",
			Description: "Inspect one recorded HTML snapshot. Returns an availability error if no qualified browser can run the inspection.",
			Parameters: map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"snapshot_ref", "javascript"},
				"properties": map[string]any{
					"snapshot_ref": map[string]any{"type": "string"},
					"javascript":   map[string]any{"type": "string", "description": "Body of an async function returning a JSON value."},
					"viewport":     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"width", "height"}, "properties": map[string]any{"width": dimension, "height": dimension}},
					"timeout_ms":   map[string]any{"type": "integer", "minimum": 1, "maximum": 60000},
				},
			},
		},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			fail := func(reason string) tool.StateResult {
				b, _ := json.Marshal(map[string]string{"reason": reason})
				return tool.StateResult{Output: string(b), IsError: true}
			}
			var params struct {
				SnapshotRef string  `json:"snapshot_ref"`
				Javascript  *string `json:"javascript"`
				Viewport    *struct{ Width, Height int }
				TimeoutMS   *int `json:"timeout_ms"`
			}
			raw, err := json.Marshal(args)
			if err != nil {
				return fail("invalid_input"), nil
			}
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&params) != nil || params.Javascript == nil {
				return fail("invalid_input"), nil
			}
			id, ok := strings.CutPrefix(params.SnapshotRef, "html:")
			if _, err := hex.DecodeString(id); !ok || len(id) != 64 || err != nil || strings.ToLower(id) != id {
				return fail("invalid_input"), nil
			}
			if v := params.Viewport; v != nil && (v.Width < 1 || v.Width > 4000 || v.Height < 1 || v.Height > 4000) {
				return fail("invalid_input"), nil
			}
			if n := params.TimeoutMS; n != nil && (*n < 1 || *n > 60000) {
				return fail("invalid_input"), nil
			}
			if owner == "" {
				return fail("unavailable_owner"), nil
			}
			if _, _, err := htmlapps.ReadRecorded(ctx, owner, session, id); err != nil {
				return fail("snapshot_unavailable"), nil
			}
			return fail("no_compatible_browser"), nil
		}}
}
