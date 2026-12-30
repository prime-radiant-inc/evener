// Package displaytool publishes HTML snapshots from a session's apps directory.
package displaytool

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// Tool binds display_html to the owning session and its per-call identity.
func Tool(stateDir, sessionID string, callIDFromContext func(context.Context) string) tool.RegisteredTool {
	return tool.RegisteredTool{
		ReadOnly: true,
		Definition: llm.ToolDefinition{
			Name:        "display_html",
			Description: "Show a saved version of one self-contained UTF-8 HTML file from this session’s apps directory. Use its relative path. Inline libraries, data and assets: sibling files and live URLs won’t load. Include full required copyright and permission notices. Success confirms the save, not that the page ran.",
			Parameters: map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"path": map[string]any{"type": "string", "description": "Relative .html path inside the session apps directory."}},
				"required":   []string{"path"},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			src, ok := env.(*execenv.LocalExecutionEnvironment)
			if !ok || src.AppsDir() == "" || stateDir == "" {
				return displayFailure(htmlapps.ErrOwner), nil
			}
			path, _ := args["path"].(string)
			if len(args) != 1 {
				return displayFailure(htmlapps.ErrInvalid), nil
			}
			d, err := htmlapps.Publish(ctx, stateDir, sessionID, callIDFromContext(ctx), path, src.OpenHTMLApp)
			if err != nil {
				return displayFailure(err), nil
			}
			b, _ := json.Marshal(d)
			return tool.StateResult{State: d, Output: string(b)}, nil
		},
	}
}

func displayFailure(err error) tool.StateResult {
	reason := "invalid_input"
	hint := "Use a relative .html path to a regular UTF-8 file under the apps directory, without symlinks."
	if _, denied := sandbox.AsDenied(err); denied || errors.Is(err, fs.ErrPermission) {
		reason = "denied_access"
		hint = "Choose a source readable under this session's policy."
	} else {
		switch {
		case errors.Is(err, htmlapps.ErrOwner):
			reason = "unavailable_owner"
			hint = "Use a project-bound session on its owning host."
		case errors.Is(err, fs.ErrNotExist):
			reason = "source_disappeared"
			hint = "Write the source in the apps directory before displaying it."
		case errors.Is(err, htmlapps.ErrChanged):
			reason = "source_changed"
			hint = "Retry after edits finish."
		case errors.Is(err, htmlapps.ErrOversized):
			reason = "oversized_content"
			hint = "Reduce the source to at most 1 MiB."
		case errors.Is(err, htmlapps.ErrStorage):
			reason = "storage_failure"
			hint = "Check the owning host's Git installation and storage, then retry."
		}
	}
	b, _ := json.Marshal(map[string]string{"reason": reason, "hint": hint})
	return tool.StateResult{Output: string(b), IsError: true}
}
