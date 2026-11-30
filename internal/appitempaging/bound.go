package appitempaging

import (
	"encoding/json"

	"primeradiant.com/evener/appwire"
)

// HistoryItemsFetchBytes is the soft uncompressed byte budget one items/fetch
// response carries. The first item is always returned, even alone over budget,
// so a reader can always expand the row it asked for.
const HistoryItemsFetchBytes = 2 << 20

// BoundHistoryItems applies the items/fetch byte budget to the full items
// named, keeping the first item even when it alone exceeds the budget.
// Positions left out for the budget are reported so the client can ask for
// them in a later fetch.
func BoundHistoryItems(candidates []TranscriptItemCandidate) ([]appwire.ThreadItem, []appwire.ThreadItemPosition, error) {
	items := make([]appwire.ThreadItem, 0, len(candidates))
	var remaining []appwire.ThreadItemPosition
	bytesUsed := 0
	for index, candidate := range candidates {
		encoded, err := json.Marshal(candidate.Item)
		if err != nil {
			return nil, nil, err
		}
		if index > 0 && bytesUsed+len(encoded) > HistoryItemsFetchBytes {
			remaining = append(remaining, candidate.Position)
			continue
		}
		items = append(items, candidate.Item)
		bytesUsed += len(encoded)
	}
	return items, remaining, nil
}
