package appitempaging

import (
	"cmp"
	"fmt"

	"primeradiant.com/evener/appwire"
)

type TranscriptItemCandidate struct {
	TurnID          string
	Turn            appwire.Turn
	Item            appwire.ThreadItem
	Position        appwire.ThreadItemPosition
	HasEarlierItems bool
	HasLaterItems   bool
	// Model is the turn's latest recorded model, for cost at egress. Only the
	// transcript index fills it.
	Model string
}

type TranscriptItemWindow struct {
	Candidates  []TranscriptItemCandidate
	OlderCursor string
}

// PreserveSelectedTurnShells inserts a shell for every selected turn that has
// no projected item fragment. Existing fragments keep their order and shape;
// missing shells follow the selected turn order around them.
func PreserveSelectedTurnShells(turns []appwire.Turn, selectedTurnIDs []string) []appwire.Turn {
	if len(selectedTurnIDs) == 0 {
		return turns
	}
	order := make(map[string]int, len(selectedTurnIDs))
	for index, turnID := range selectedTurnIDs {
		if _, exists := order[turnID]; !exists {
			order[turnID] = index
		}
	}
	present := make(map[string]bool, len(turns))
	for _, turn := range turns {
		present[turn.ID] = true
	}
	merged := append([]appwire.Turn(nil), turns...)
	for _, turnID := range selectedTurnIDs {
		if present[turnID] {
			continue
		}
		at := len(merged)
		for index, turn := range merged {
			if turnOrder, selected := order[turn.ID]; selected && turnOrder > order[turnID] {
				at = index
				break
			}
		}
		merged = append(merged, appwire.Turn{})
		copy(merged[at+1:], merged[at:])
		merged[at] = appwire.Turn{ID: turnID, ItemsView: appwire.TurnItemsViewFragment}
		present[turnID] = true
	}
	return merged
}

// CandidatesFromTurns converts positioned item-mode turn fragments into the
// source-neutral chronological candidate representation used by hub paging.
func CandidatesFromTurns(turns []appwire.Turn) ([]TranscriptItemCandidate, error) {
	candidates := make([]TranscriptItemCandidate, 0)
	for turnIndex, turn := range turns {
		if turn.ID == "" {
			return nil, fmt.Errorf("item-mode response contains a turn without an id at ordinal %d", turnIndex)
		}
		for itemIndex, item := range turn.Items {
			if item.TranscriptKey == "" || item.Position == nil {
				return nil, fmt.Errorf("item-mode response turn %q contains an unpositioned item at ordinal %d", turn.ID, itemIndex)
			}
			candidates = append(candidates, TranscriptItemCandidate{
				TurnID:          turn.ID,
				Turn:            turn,
				Item:            item,
				Position:        *item.Position,
				HasEarlierItems: turn.HasEarlierItems || itemIndex > 0,
				HasLaterItems:   turn.HasLaterItems || itemIndex+1 < len(turn.Items),
			})
		}
	}
	return candidates, nil
}

// NormalizeProjectedItemCompleteness returns a candidate slice whose item
// completeness flags describe the boundaries of each contiguous turn fragment.
// The input slice is not modified; only the candidate structs are copied.
func NormalizeProjectedItemCompleteness(candidates []TranscriptItemCandidate) []TranscriptItemCandidate {
	normalized := append([]TranscriptItemCandidate(nil), candidates...)
	for start := 0; start < len(normalized); {
		end := start + 1
		for end < len(normalized) && normalized[end].TurnID == normalized[start].TurnID {
			end++
		}
		hasEarlier := normalized[start].HasEarlierItems
		hasLater := normalized[end-1].HasLaterItems
		for i := start; i < end; i++ {
			normalized[i].HasEarlierItems = false
			normalized[i].HasLaterItems = false
		}
		normalized[start].HasEarlierItems = hasEarlier
		normalized[end-1].HasLaterItems = hasLater
		start = end
	}
	return normalized
}

// HasTranscriptKeysPrefix reports whether old is an unchanged prefix of
// current. An appended transcript is compatible; a rewrite or truncation is
// not.
func HasTranscriptKeysPrefix(old, current []string) bool {
	if len(old) > len(current) {
		return false
	}
	for i, key := range old {
		if key != current[i] {
			return false
		}
	}
	return true
}

// SelectCandidates validates a chronological source and selects the nearest
// older atomic items before an exclusive boundary. The result remains
// chronological, while hasOlder reports whether another older position exists.
func SelectCandidates(candidates []TranscriptItemCandidate, before *appwire.ThreadItemPosition, limit int) ([]TranscriptItemCandidate, bool, error) {
	return SelectCandidatesForView(candidates, before, limit, "")
}

// SelectCandidatesForView selects the nearest older atomic items before an
// exclusive boundary using the requested view's default and maximum. It is the
// same selection as SelectCandidates for a legacy empty view.
func SelectCandidatesForView(candidates []TranscriptItemCandidate, before *appwire.ThreadItemPosition, limit int, itemsView string) ([]TranscriptItemCandidate, bool, error) {
	if err := validateCandidates(candidates); err != nil {
		return nil, false, err
	}
	normalized, err := appwire.NormalizeTranscriptItemLimitForView(limit, itemsView)
	if err != nil {
		return nil, false, err
	}
	hi := len(candidates)
	if before != nil {
		if err := ValidateCursorBoundary(candidates, *before); err != nil {
			return nil, false, err
		}
		hi = 0
		for hi < len(candidates) && ComparePosition(candidates[hi].Position, *before) < 0 {
			hi++
		}
	}
	lo := max(0, hi-normalized)
	selected := append([]TranscriptItemCandidate(nil), candidates[lo:hi]...)
	return selected, lo > 0, nil
}

// ValidateCandidates verifies that candidates are complete, uniquely keyed,
// and strictly chronological without selecting or regrouping them.
func ValidateCandidates(candidates []TranscriptItemCandidate) error {
	return validateCandidates(candidates)
}

// RegroupTurnFragments emits one fragment for each adjacent turn run and
// replaces the source turn's item list with only the selected candidates.
func RegroupTurnFragments(candidates []TranscriptItemCandidate) ([]appwire.Turn, error) {
	if err := validateCandidates(candidates); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return []appwire.Turn{}, nil
	}
	turns := make([]appwire.Turn, 0, len(candidates))
	for i := 0; i < len(candidates); {
		first := candidates[i]
		source := first.Turn
		source.Items = nil
		turn := appwire.CloneTurn(source)
		turn.ID = first.TurnID
		turn.ItemsView = appwire.TurnItemsViewFragment
		turn.HasEarlierItems = false
		turn.HasLaterItems = false
		j := i
		for j < len(candidates) && candidates[j].TurnID == first.TurnID {
			candidate := candidates[j]
			turn.Items = append(turn.Items, appwire.CloneThreadItem(candidate.Item))
			turn.HasEarlierItems = turn.HasEarlierItems || candidate.HasEarlierItems
			turn.HasLaterItems = turn.HasLaterItems || candidate.HasLaterItems
			j++
		}
		turns = append(turns, turn)
		i = j
	}
	return turns, nil
}

// ValidateCursorBoundary verifies that a decoded exclusive boundary still
// names a reconstructible item in the current source projection. A missing
// boundary is stale rather than a request to clamp or restart from newest.
func ValidateCursorBoundary(candidates []TranscriptItemCandidate, before appwire.ThreadItemPosition) error {
	if err := validateCandidates(candidates); err != nil {
		return err
	}
	for _, candidate := range candidates {
		if candidate.Position == before {
			return nil
		}
	}
	return appwire.TranscriptItemCursorStale()
}

// ValidateWindowCursorBoundary verifies that a continuation still names the
// same version of the item at its exclusive boundary. A missing position is a
// stale view; a reused position with new content is an item-changed conflict.
func ValidateWindowCursorBoundary(candidates []TranscriptItemCandidate, cursor WindowCursor) error {
	if err := validateCandidates(candidates); err != nil {
		return err
	}
	for _, candidate := range candidates {
		if candidate.Position != cursor.Position {
			continue
		}
		if candidate.Item.Version != cursor.ItemVersion {
			return appwire.TranscriptItemChanged(candidate.Item.Version)
		}
		return nil
	}
	return appwire.TranscriptItemCursorStale()
}

func validateCandidates(candidates []TranscriptItemCandidate) error {
	seenKeys := make(map[string]struct{}, len(candidates))
	for i, candidate := range candidates {
		if candidate.TurnID == "" {
			return fmt.Errorf("candidate %d has empty turn id", i)
		}
		if candidate.Item.TranscriptKey == "" {
			return fmt.Errorf("candidate %d has empty transcript key", i)
		}
		if candidate.Item.Position == nil {
			return fmt.Errorf("candidate %d has nil item position", i)
		}
		if *candidate.Item.Position != candidate.Position {
			return fmt.Errorf("candidate %d item position disagrees with candidate position", i)
		}
		if _, exists := seenKeys[candidate.Item.TranscriptKey]; exists {
			return fmt.Errorf("candidate %d repeats transcript key", i)
		}
		seenKeys[candidate.Item.TranscriptKey] = struct{}{}
		if i > 0 && ComparePosition(candidates[i-1].Position, candidate.Position) >= 0 {
			return fmt.Errorf("candidate positions are not strictly increasing at %d", i)
		}
	}
	return nil
}

// ComparePosition orders every part of an atomic transcript item position.
func ComparePosition(a, b appwire.ThreadItemPosition) int {
	return cmp.Or(cmp.Compare(a.Entry, b.Entry), cmp.Compare(a.Item, b.Item), cmp.Compare(a.Sub, b.Sub))
}

// CandidatesBefore returns the newest limit candidates strictly older than
// before. The result never aliases candidates, so callers can keep reading the
// original window.
func CandidatesBefore(candidates []TranscriptItemCandidate, before appwire.ThreadItemPosition, limit int) []TranscriptItemCandidate {
	older := make([]TranscriptItemCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if ComparePosition(candidate.Position, before) < 0 {
			older = append(older, candidate)
		}
	}
	if len(older) > limit {
		older = older[len(older)-limit:]
	}
	return older
}
