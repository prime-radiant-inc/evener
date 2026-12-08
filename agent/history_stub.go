package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// errNoStoredBytes refuses hydration of a turn no write recorded: without a
// range there are no bytes to restore.
var errNoStoredBytes = errors.New("turn has no stored transcript range")

// hydrateTurn restores the payload fields a stub dropped from the resident
// turn t by re-reading the exact line t.Stored names. The resident turn keeps
// its own identity and metadata — the written copy carries a placement TurnID
// and the entry model — and only the dropped payload sub-values are copied
// from the decoded entry.
func (s *Session) hydrateTurn(ctx context.Context, t schema.Turn) (schema.Turn, error) {
	if t.Stored == nil {
		return schema.Turn{}, errNoStoredBytes
	}
	entry, err := readTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, t.Stored.Offset, t.Stored.Length)
	if err != nil {
		return schema.Turn{}, err
	}
	written := entry.Turn.Message.Content
	if len(written) != len(t.Message.Content) {
		return schema.Turn{}, fmt.Errorf("hydrate turn: entry has %d parts, resident turn has %d", len(written), len(t.Message.Content))
	}
	content := make([]llm.ContentPart, len(t.Message.Content))
	for i, part := range t.Message.Content {
		source := written[i]
		if source.Kind != part.Kind {
			return schema.Turn{}, fmt.Errorf("hydrate turn: part %d kind %q does not match entry kind %q", i, part.Kind, source.Kind)
		}
		hydrated := part
		if part.ToolResult != nil {
			result := *part.ToolResult
			hydrated.ToolResult = &result
		}
		switch part.Kind {
		case llm.ContentText:
			hydrated.Text = source.Text
		case llm.ContentToolResult:
			if part.ToolResult == nil || source.ToolResult == nil {
				return schema.Turn{}, fmt.Errorf("hydrate turn: part %d tool result is missing", i)
			}
			if part.ToolResult.ToolCallID != source.ToolResult.ToolCallID {
				return schema.Turn{}, fmt.Errorf("hydrate turn: part %d names tool call %q, entry names %q", i, part.ToolResult.ToolCallID, source.ToolResult.ToolCallID)
			}
			hydrated.ToolResult.Content = source.ToolResult.Content
			hydrated.ToolResult.ToolState = source.ToolResult.ToolState
		default:
			return schema.Turn{}, fmt.Errorf("hydrate turn: part %d kind %q carries no dropped payload", i, part.Kind)
		}
		content[i] = hydrated
	}
	t.Message.Content = content
	t.BodyStub = nil
	return t, nil
}

// hydrateCapturedTurns hydrates the stubbed turns in a captured history slice.
// It copies the slice only when it holds a stub, so the common all-resident
// path is one scan and the caller keeps its own slice.
func (s *Session) hydrateCapturedTurns(ctx context.Context, turns []schema.Turn) ([]schema.Turn, error) {
	if !slices.ContainsFunc(turns, func(t schema.Turn) bool { return t.BodyStub != nil }) {
		return turns, nil
	}
	hydrated := make([]schema.Turn, len(turns))
	copy(hydrated, turns)
	for i := range hydrated {
		if hydrated[i].BodyStub == nil {
			continue
		}
		turn, err := s.hydrateTurn(ctx, hydrated[i])
		if err != nil {
			return nil, err
		}
		hydrated[i] = turn
	}
	return hydrated, nil
}
