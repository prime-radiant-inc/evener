package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// errNoStoredBytes refuses hydration of a turn no write recorded: without a
// range there are no bytes to restore.
var errNoStoredBytes = errors.New("turn has no stored transcript range")

// transcriptHydration memoizes the payloads decoded from recorded transcript
// lines for the turn that reads them, keyed by the range that names them. A
// recorded line is immutable (transcriptview.ReadTranscriptEntryAt), so within that window the
// memo needs no invalidation and every round after the turn's first request
// serves hydration without decoding. The processed boundary resets it, so
// between turns the session holds stubs, not bodies. The stored parts are
// shared read-only — hydrateTurn copies the part and its ToolResultData struct
// into the turn it serves, so a caller that rewrites its own hydrated turn
// cannot reach the memo.
type transcriptHydration struct {
	mu      sync.Mutex
	content map[schema.TurnStored][]llm.ContentPart
}

// hydrationLookup returns the payloads already decoded from the line range.
func (s *Session) hydrationLookup(stored schema.TurnStored) ([]llm.ContentPart, bool) {
	s.hydration.mu.Lock()
	defer s.hydration.mu.Unlock()
	content, ok := s.hydration.content[stored]
	return content, ok
}

// hydrationStore records the payloads decoded from the line range.
func (s *Session) hydrationStore(stored schema.TurnStored, content []llm.ContentPart) {
	s.hydration.mu.Lock()
	defer s.hydration.mu.Unlock()
	if s.hydration.content == nil {
		s.hydration.content = make(map[schema.TurnStored][]llm.ContentPart)
	}
	s.hydration.content[stored] = content
}

// hydrationReset releases the payloads the turn decoded. The sweep calls it
// before minting the next turn's stubs: decoded bodies are the running turn's
// working set, not resident history.
func (s *Session) hydrationReset() {
	s.hydration.mu.Lock()
	defer s.hydration.mu.Unlock()
	s.hydration.content = nil
}

// hydrateTurn restores the payload fields a stub dropped from the resident
// turn t by re-reading the exact line t.Stored names. The resident turn keeps
// its own identity and metadata — the written copy carries a placement TurnID
// and the entry model — and only the dropped payload sub-values are copied
// from the decoded entry. A line already decoded in the running turn is served
// from the memo, and a line decoded here is recorded for the turn's later
// rounds. Request preparation calls this; readers that can run between turns
// call decodeTurn.
func (s *Session) hydrateTurn(ctx context.Context, t schema.Turn) (schema.Turn, error) {
	return s.hydrateTurnWith(ctx, t, true)
}

// decodeTurn restores the payload fields a stub dropped without recording them
// in the hydration memo: a reader outside a model round (the metadata
// autosave, manual compaction) must not leave bodies resident between turns.
// A line the running turn already decoded is still served from the memo, which
// retains nothing new.
func (s *Session) decodeTurn(ctx context.Context, t schema.Turn) (schema.Turn, error) {
	return s.hydrateTurnWith(ctx, t, false)
}

func (s *Session) hydrateTurnWith(ctx context.Context, t schema.Turn, retain bool) (schema.Turn, error) {
	if t.Stored == nil {
		return schema.Turn{}, errNoStoredBytes
	}
	stored := *t.Stored
	written, ok := s.hydrationLookup(stored)
	if !ok {
		entry, err := transcriptview.ReadTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, stored.Offset, stored.Length)
		if err != nil {
			return schema.Turn{}, err
		}
		written = entry.Turn.Message.Content
		if retain {
			s.hydrationStore(stored, written)
		}
	}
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
		if hydrated, err := s.decodeTurn(context.Background(), turns[i]); err == nil {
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

// hydrateCapturedTurns hydrates the stubbed turns in a captured history slice
// for request preparation, recording each decoded line in the turn memo. It
// copies the slice only when it holds a stub, so the common all-resident path
// is one scan and the caller keeps its own slice.
func (s *Session) hydrateCapturedTurns(ctx context.Context, turns []schema.Turn) ([]schema.Turn, error) {
	return s.hydrateCapturedTurnsWith(ctx, turns, true)
}

// decodeCapturedTurns is hydrateCapturedTurns for callers that must not retain
// payloads: manual compaction and post-round strategy readers. A warm memo
// still serves the read, so the running turn pays nothing extra.
func (s *Session) decodeCapturedTurns(ctx context.Context, turns []schema.Turn) ([]schema.Turn, error) {
	return s.hydrateCapturedTurnsWith(ctx, turns, false)
}

func (s *Session) hydrateCapturedTurnsWith(ctx context.Context, turns []schema.Turn, retain bool) ([]schema.Turn, error) {
	if !slices.ContainsFunc(turns, func(t schema.Turn) bool { return t.BodyStub != nil }) {
		return turns, nil
	}
	hydrated := make([]schema.Turn, len(turns))
	copy(hydrated, turns)
	for i := range hydrated {
		if hydrated[i].BodyStub == nil {
			continue
		}
		turn, err := s.hydrateTurnWith(ctx, hydrated[i], retain)
		if err != nil {
			return nil, err
		}
		hydrated[i] = turn
	}
	return hydrated, nil
}
