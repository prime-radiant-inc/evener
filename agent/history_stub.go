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

// hydrateCapturedTurnsBestEffort hydrates the stubs in a captured history copy,
// leaving a turn whose record cannot be read as the stub it was. A cold reader
// holds no cancellation to propagate and no request to fail: it answers from the
// bytes a range names, or from the residue that priced them, and never from
// invented payload.
func (s *Session) hydrateCapturedTurnsBestEffort(turns []schema.Turn) []schema.Turn {
	for i := range turns {
		if turns[i].BodyStub == nil {
			continue
		}
		if hydrated, err := s.hydrateTurn(context.Background(), turns[i]); err == nil {
			turns[i] = hydrated
		}
	}
	return turns
}

// hydrateResidentTurns copies the resident turns a structural predicate matches
// and hydrates the copies outside the session lock. A reader that needs payloads
// captures the turns it will read instead of reading the transcript under s.mu.
func (s *Session) hydrateResidentTurns(match func(schema.Turn) bool) []schema.Turn {
	s.mu.Lock()
	var matched []schema.Turn
	for _, turn := range s.history {
		if match(turn) {
			matched = append(matched, turn)
		}
	}
	s.mu.Unlock()
	return s.hydrateCapturedTurnsBestEffort(matched)
}

// hydrateResidentTurn is hydrateResidentTurns for a reader that needs one turn:
// the first resident match, or the newest when newest is set.
func (s *Session) hydrateResidentTurn(newest bool, match func(schema.Turn) bool) (schema.Turn, bool) {
	s.mu.Lock()
	index := -1
	for offset := range len(s.history) {
		i := offset
		if newest {
			i = len(s.history) - 1 - offset
		}
		if match(s.history[i]) {
			index = i
			break
		}
	}
	if index < 0 {
		s.mu.Unlock()
		return schema.Turn{}, false
	}
	turn := s.history[index]
	s.mu.Unlock()
	return s.hydrateCapturedTurnsBestEffort([]schema.Turn{turn})[0], true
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
