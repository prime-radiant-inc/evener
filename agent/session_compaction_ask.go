package agent

import (
	"context"
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

var errPendingAskSourceMissing = errors.New("pending ask execution absent from transcript")

// pendingAskReplaySelector streams persisted pending-ask entries without
// retaining entries before the first matching turn ID.
type pendingAskReplaySelector struct {
	ids     []string
	found   map[string]bool
	started bool
	tail    []schema.Turn
}

func newPendingAskReplaySelector(ids []string) *pendingAskReplaySelector {
	if len(ids) == 0 {
		return nil
	}
	found := make(map[string]bool, len(ids))
	for _, id := range ids {
		found[id] = false
	}
	return &pendingAskReplaySelector{
		ids:   ids,
		found: found,
	}
}

func (s *pendingAskReplaySelector) observe(ordinal uint64, turn schema.Turn) {
	if turn.OriginalOrdinal != nil {
		return
	}
	if _, wanted := s.found[turn.TurnID]; wanted {
		s.started = true
		if turn.Kind == schema.TurnAssistant {
			s.found[turn.TurnID] = true
		}
	}
	if !s.started || turn.Kind.TranscriptOnly() || turn.Kind.IsCompaction() {
		return
	}
	orig := ordinal
	turn.OriginalOrdinal = &orig
	s.tail = append(s.tail, turn)
}

func (s *pendingAskReplaySelector) finish() ([]schema.Turn, error) {
	for _, id := range s.ids {
		if !s.found[id] {
			return nil, fmt.Errorf("%w: %s", errPendingAskSourceMissing, id)
		}
	}
	return s.tail, nil
}

func selectPendingAskEntries(ctx context.Context, path, root string, ids []string) ([]schema.Turn, error) {
	sel := newPendingAskReplaySelector(ids)
	if sel == nil {
		return nil, nil
	}
	_, _, err := transcriptview.ScanTranscript(ctx, path, root, func(ordinal uint64, entry transcript.Entry) error {
		sel.observe(ordinal, entry.Turn)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read retained compaction tail: %w", err)
	}
	return sel.finish()
}
