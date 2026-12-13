package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"primeradiant.com/evener/appwire"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// Only a recorded snapshot may be sent to the bound browser task owner.
func debugHTMLTool(s *Session) tool.RegisteredTool {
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
			snapshotRef := ""
			fail := func(reason string) tool.StateResult {
				b, _ := json.Marshal(appwire.HTMLDebugResult{SnapshotRef: snapshotRef, Reason: reason})
				return tool.StateResult{Output: string(b), IsError: true}
			}
			var params struct {
				SnapshotRef string  `json:"snapshot_ref"`
				Javascript  *string `json:"javascript"`
				Viewport    *appwire.HTMLDebugViewport
				TimeoutMS   *int `json:"timeout_ms"`
			}
			raw, err := json.Marshal(args)
			if err != nil {
				return fail("invalid_input"), nil
			}
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&params) != nil || params.Javascript == nil || len(*params.Javascript) > 65536 {
				return fail("invalid_input"), nil
			}
			id, ok := strings.CutPrefix(params.SnapshotRef, "html:")
			if _, err := hex.DecodeString(id); !ok || len(id) != 64 || err != nil || strings.ToLower(id) != id {
				return fail("invalid_input"), nil
			}
			snapshotRef = params.SnapshotRef
			if v := params.Viewport; v != nil && (v.Width < 1 || v.Width > 4000 || v.Height < 1 || v.Height > 4000) {
				return fail("invalid_input"), nil
			}
			if n := params.TimeoutMS; n != nil && (*n < 1 || *n > 60000) {
				return fail("invalid_input"), nil
			}
			if s.stateDir == "" {
				return fail("unavailable_owner"), nil
			}
			if _, _, err := htmlapps.ReadRecorded(ctx, s.stateDir, s.id, id); err != nil {
				return fail("snapshot_unavailable"), nil
			}
			client := s.waitForHubClient(ctx, 0)
			if client == nil {
				return fail("browser_unavailable"), nil
			}
			v := appwire.HTMLDebugViewport{Width: 1280, Height: 800}
			if params.Viewport != nil {
				v = *params.Viewport
			}
			timeout := 15000
			if params.TimeoutMS != nil {
				timeout = *params.TimeoutMS
			}
			deadline := time.Now().Add(time.Duration(timeout) * time.Millisecond)
			call, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			response, e := client.Invoke(call, appwire.SessionOperationRequest{HTMLDebug: &appwire.HTMLDebugRequest{CallID: callIDFromContext(ctx), SnapshotRef: params.SnapshotRef, Javascript: *params.Javascript, Viewport: v, DeadlineMS: deadline.UnixMilli()}})
			if e != nil || response.HTMLDebug == nil {
				if ctx.Err() != nil {
					return fail("cancelled"), nil
				}
				if call.Err() != nil {
					return fail("timeout"), nil
				}
				return fail("interrupted"), nil
			}
			b, _ := json.Marshal(response.HTMLDebug)
			return tool.StateResult{Output: string(b), IsError: !response.HTMLDebug.OK}, nil
		}}
}
