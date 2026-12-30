package htmlapps

import (
	"context"
	"encoding/json"
	"os"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// ReadRecorded requires both a session pin and a matching successful runtime
// result in that session's own retained history. Orphan pins are not visible.
func ReadRecorded(ctx context.Context, root, session, id string) (Display, []byte, error) {
	d, source, err := Read(ctx, root, session, id)
	if err != nil {
		return Display{}, nil, err
	}
	f, err := transcript.OpenHistory(schema.SessionTranscriptPath(root, session))
	if err != nil {
		return Display{}, nil, err
	}
	defer func() { _ = f.Close() }()
	found := false
	record, err := transcript.Scan(ctx, f, transcript.DefaultMaxLineBytes, func(_ []byte, e transcript.Entry) error {
		t := e.Turn
		if (t.Kind != schema.TurnTool && t.Kind != schema.TurnToolResults) || t.Message.Role != llm.RoleTool {
			return nil
		}
		for _, p := range t.Message.Content {
			r := p.ToolResult
			if p.Kind != llm.ContentToolResult || r == nil || r.IsError || r.PrevalOnly || r.ToolCallID == "" || r.Name != "display_html" {
				continue
			}
			var result Display
			if json.Unmarshal(r.ToolState, &result) == nil && result == d {
				found = true
			}
		}
		return nil
	})
	if err != nil {
		return Display{}, nil, err
	}
	if record.Header.SessionID != session || !found {
		return Display{}, nil, os.ErrNotExist
	}
	return d, source, nil
}
