package branch

import (
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// RecordDelegateContext records a forked delegate's inherited conversation as
// the prelude of its fresh child transcript and pins the HTML displays it
// carries. A nil context is a no-op. Otherwise each entry is written in order
// through the buffered session door, and every recorded entry gets the range
// of the seed line that carries it so the model-facing copy built afterwards
// can recover it. The recorded displays are pinned for the child without
// seeding drafts, which only eligible authoring roots get. Any failure closes
// the writer and returns the wrapped cause.
func RecordDelegateContext(tw *transcript.Writer, stateDir, parent, child string, entries []transcript.Entry) error {
	if entries == nil {
		return nil
	}
	if tw == nil {
		return errors.New("fork delegate context requires a writable child transcript")
	}
	for i, entry := range entries {
		// The inherited context is conversation only, stripped of the
		// parent's identity (DelegateConversationEntries): the fresh child
		// records it as its prelude.
		rec, err := tw.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceSession})
		if err != nil {
			_ = tw.Close()
			return fmt.Errorf("persist inherited delegate context: %w", err)
		}
		if rec.Recorded {
			// Stored is not serialized, so the seed line carries no
			// provenance; attach the write's range to the entry itself
			// and the model-facing conversion copies it onto the turn.
			entries[i].Turn.Stored = &schema.TurnStored{Offset: rec.Offset, Length: rec.Length}
		}
	}
	// The recorded displays must stay readable as this child's: pin them
	// without seeding drafts, which only eligible authoring roots get.
	if err := InheritHTMLDisplays(stateDir, parent, child, entries, false); err != nil {
		_ = tw.Close()
		return fmt.Errorf("pin inherited HTML displays: %w", err)
	}
	return nil
}

// DelegateConversationEntries copies the parent entries a forked delegate
// inherits as its conversation. Non-conversation records are dropped, fold
// copies are remapped to the child's entry coordinates, and the copied turns
// keep their conversation and content provenance without the parent's
// execution receipts.
func DelegateConversationEntries(entries []transcript.Entry) []transcript.Entry {
	out := make([]transcript.Entry, 0, len(entries))
	// position maps a parent entry's index to the index it takes among the
	// child's recorded entries. The child records out in order, so this is the
	// coordinate space a fold copy's OriginalOrdinal names below.
	position := make(map[uint64]int, len(entries))
	type foldedCopy struct{ at, original int }
	var copied []foldedCopy
	for i, entry := range entries {
		t := entry.Turn
		switch t.Kind {
		case schema.TurnHookCompleted, schema.TurnModelSwitch, schema.TurnFailure:
			continue
		}
		if !t.Kind.PublicTranscript() {
			continue // never conversation
		}
		conversation.ProjectAppsGuideCarrier(&t) // The copy below drops the skill identity.
		// Copy conversation and content provenance, without adopting the
		// parent's delivery receipts, client mutation IDs, usage, or server
		// continuation handles. Those belong to its execution, not the child.
		entry.Turn = schema.Turn{
			Kind:                 t.Kind,
			Authorship:           conversation.InheritedTranscriptAuthorship(t.Authorship),
			Message:              t.Message,
			QuietYield:           t.QuietYield,
			QuietCompanion:       t.QuietCompanion,
			Timestamp:            t.Timestamp,
			SteeringSource:       t.SteeringSource,
			SteeringKind:         t.SteeringKind,
			ResponseProvider:     t.ResponseProvider,
			ResponseModel:        t.ResponseModel,
			ResponseRequestModel: t.ResponseRequestModel,
			ResponseProtocol:     t.ResponseProtocol,
			ResponseFinishReason: t.ResponseFinishReason,
		}
		position[uint64(i)] = len(out)
		if t.OriginalOrdinal != nil {
			copied = append(copied, foldedCopy{at: len(out), original: int(*t.OriginalOrdinal)})
		}
		out = append(out, entry)
	}
	// Preserve the replay relationship across the fork. A copy inherited
	// together with its original still names that original, in the child's own
	// entry coordinates, so the child's public view holds the inherited turn
	// once while the post-marker record its resume anchors on stays in the
	// file. A copy whose original was not inherited keeps no ordinal: it is the
	// child's only record of that content, and the inherited prelude records it
	// as conversation, so it renders once as any other inherited turn does.
	for _, folded := range copied {
		if original, ok := position[uint64(folded.original)]; ok {
			ordinal := uint64(original)
			out[folded.at].Turn.OriginalOrdinal = &ordinal
		}
	}
	return out
}

// CompletedDelegateContext cuts before an unfinished assistant tool round.
// In particular the call creating this delegate has no result yet, and cannot
// be inherited as a pending action for the child to resume or repair.
func CompletedDelegateContext(entries []transcript.Entry) []transcript.Entry {
	pending := make(map[string]bool)
	roundStart := 0
	for i, entry := range entries {
		t := entry.Turn
		switch t.Kind {
		case schema.TurnAssistant:
			clear(pending)
			roundStart = i
			for _, call := range conversation.AssistantToolCalls(t.Message) {
				pending[call.ID] = true
			}
		case schema.TurnTool, schema.TurnToolResults:
			for _, part := range t.Message.Content {
				if part.ToolResult != nil {
					delete(pending, part.ToolResult.ToolCallID)
				}
			}
		case schema.TurnSteering, schema.TurnHookCompleted, schema.TurnAttentionResolution, schema.TurnModelSwitch:
			// Settings and telemetry can change while tools are executing.
		default:
			if t.Kind.TranscriptOnly() {
				continue // recorded while tools run, and not conversation
			}
			clear(pending)
		}
	}
	if len(pending) != 0 {
		return entries[:roundStart]
	}
	return entries
}
