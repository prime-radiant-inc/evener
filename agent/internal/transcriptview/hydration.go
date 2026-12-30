package transcriptview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// errNoStoredBytes refuses hydration of a turn no write recorded: without a
// range there are no bytes to restore.
var errNoStoredBytes = errors.New("turn has no stored transcript range")

// Hydration is the per-session memo of payloads decoded from recorded
// transcript lines for the turn that reads them, keyed by the range that names
// them. A recorded line is immutable (ReadTranscriptEntryAt), so within that
// window the memo needs no invalidation and every round after the turn's first
// request serves hydration without decoding. Reset releases the memo at the
// processed boundary, so between turns the session holds stubs, not bodies.
// The stored parts are shared read-only: hydration copies each part and its
// ToolResultData struct into the turn it serves, so a caller that rewrites its
// own hydrated turn cannot reach the memo.
//
// The zero value is ready to use. The transcript path and its confinement root
// are passed to each read rather than captured here, so the caller resolves
// the session's current state directory for every read.
type Hydration struct {
	mu      sync.Mutex
	content map[schema.TurnStored][]llm.ContentPart
}

// Reset releases the payloads the turn decoded. The sweep calls it before
// minting the next turn's stubs: decoded bodies are the running turn's working
// set, not resident history.
func (h *Hydration) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.content = nil
}

// lookup returns the payloads already decoded from the line range.
func (h *Hydration) lookup(stored schema.TurnStored) ([]llm.ContentPart, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	content, ok := h.content[stored]
	return content, ok
}

// store records the payloads decoded from the line range.
func (h *Hydration) store(stored schema.TurnStored, content []llm.ContentPart) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.content == nil {
		h.content = make(map[schema.TurnStored][]llm.ContentPart)
	}
	h.content[stored] = content
}

// HydrateTurn restores the payload fields a stub dropped from the resident
// turn t by re-reading the exact line t.Stored names. The resident turn keeps
// its own identity and metadata — the written copy carries a placement TurnID
// and the entry model — and only the dropped payload sub-values are copied
// from the decoded entry. A line already decoded in the running turn is served
// from the memo. When retain is true a line decoded here is recorded for the
// turn's later rounds; when false the read leaves the memo unchanged, so a
// reader outside a model round (the metadata autosave, manual compaction) never
// leaves bodies resident between turns. A warm memo still serves a false read.
func (h *Hydration) HydrateTurn(ctx context.Context, path, root string, t schema.Turn, retain bool) (schema.Turn, error) {
	if t.Stored == nil {
		return schema.Turn{}, errNoStoredBytes
	}
	stored := *t.Stored
	written, ok := h.lookup(stored)
	if !ok {
		entry, err := ReadTranscriptEntryAt(ctx, path, root, stored.Offset, stored.Length)
		if err != nil {
			return schema.Turn{}, err
		}
		written = entry.Turn.Message.Content
		if retain {
			h.store(stored, written)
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

// HydrateTurns hydrates the stubbed turns in a captured history slice, calling
// HydrateTurn for each one with retain. It copies the slice only when it holds
// a stub, so the common all-resident path is one scan and the caller keeps its
// own slice. Request preparation passes true and compaction and post-round
// strategy readers pass false.
func (h *Hydration) HydrateTurns(ctx context.Context, path, root string, turns []schema.Turn, retain bool) ([]schema.Turn, error) {
	if !slices.ContainsFunc(turns, func(t schema.Turn) bool { return t.BodyStub != nil }) {
		return turns, nil
	}
	hydrated := make([]schema.Turn, len(turns))
	copy(hydrated, turns)
	for i := range hydrated {
		if hydrated[i].BodyStub == nil {
			continue
		}
		turn, err := h.HydrateTurn(ctx, path, root, hydrated[i], retain)
		if err != nil {
			return nil, err
		}
		hydrated[i] = turn
	}
	return hydrated, nil
}

// HydrateTurnsBestEffort hydrates the stubs in a captured history copy,
// leaving a turn whose record cannot be read as the stub it was. A cold reader
// holds no cancellation to propagate and no request to fail: it answers from
// the bytes a range names, or from the residue that priced them, and never
// from invented payload. It calls HydrateTurn with retain false, so newly
// decoded lines are not recorded in the memo; a warm memo still serves the read.
func (h *Hydration) HydrateTurnsBestEffort(path, root string, turns []schema.Turn) []schema.Turn {
	for i := range turns {
		if turns[i].BodyStub == nil {
			continue
		}
		if hydrated, err := h.HydrateTurn(context.Background(), path, root, turns[i], false); err == nil {
			turns[i] = hydrated
		}
	}
	return turns
}
