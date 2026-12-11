package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

// countFitTurnEncodings swaps the fitter's turn encoder for one that counts
// how many turns it encodes. A fit that measures the same turn again pays for
// it again, so the count is the fit's repeated encoding cost.
func countFitTurnEncodings(t *testing.T) func() int {
	t.Helper()
	original := transcriptTurnMarshal
	encoded := 0
	transcriptTurnMarshal = func(value any) ([]byte, error) {
		switch typed := value.(type) {
		case appwire.Turn:
			encoded++
		case []appwire.Turn:
			encoded += len(typed)
		}
		return json.Marshal(value)
	}
	t.Cleanup(func() { transcriptTurnMarshal = original })
	return func() int { return encoded }
}

// turnPerItemFixture builds one item per turn, so every probe window of the
// item-page fit is a whole-turn suffix and a turn is encoded at most once when
// its size is reused.
func turnPerItemFixture(turns, textBytes int) transcriptItemCandidateResult {
	candidates := make([]appitempaging.TranscriptItemCandidate, 0, turns)
	for i := range turns {
		turnID := fmt.Sprintf("turn-%03d", i)
		position := appwire.ThreadItemPosition{Entry: uint64(i)}
		item := appwire.ThreadItem{
			Type:          "agentMessage",
			ID:            fmt.Sprintf("item-%03d", i),
			TranscriptKey: fmt.Sprintf("key-%03d", i),
			Position:      &position,
			Version:       1,
			Text:          strings.Repeat("x", textBytes),
			Status:        appwire.TurnStatusCompleted,
		}
		candidates = append(candidates, appitempaging.TranscriptItemCandidate{
			TurnID:   turnID,
			Turn:     appwire.Turn{ID: turnID, Status: appwire.TurnStatusCompleted},
			Item:     item,
			Position: position,
		})
	}
	return transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity:   appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "fit-cache", ProjectionVersion: 1},
		Exhausted:  true,
	}
}

// TestTranscriptItemPageReusesTurnSizesAcrossProbes pins the item-page fit to
// one encoding per selected turn. The fixture's newest page overruns the soft
// target, so the binary search probes several suffixes; re-encoding every
// probed window would encode each selected turn many times.
func TestTranscriptItemPageReusesTurnSizesAcrossProbes(t *testing.T) {
	const (
		turns     = 64
		itemLimit = 40
		textBytes = 28 << 10
	)
	encodedTurns := countFitTurnEncodings(t)
	got, err := packThreadReadItemCandidates(turnPerItemFixture(turns, textBytes), nil, itemLimit)
	if err != nil {
		t.Fatalf("pack item page: %v", err)
	}
	if len(flattenTestItems(got.Thread.Turns)) == 0 {
		t.Fatal("packed page is empty")
	}
	if gotEncoded, want := encodedTurns(), itemLimit; gotEncoded != want {
		t.Fatalf("fit encoded %d turns, want one encoding per selected turn (%d)", gotEncoded, want)
	}
}

// TestTranscriptItemPageCachedSizesMatchTheLinearOracle runs every fixture
// shape through the caching fit and the retired uncached linear fit and
// compares the served bytes.
func TestTranscriptItemPageCachedSizesMatchTheLinearOracle(t *testing.T) {
	enrich := func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		response.Thread.ID = "01DOC"
		for i := range response.Thread.Turns {
			// Per-turn enrichment after the window was built, like the cost
			// stamp the serving hub adds.
			response.Thread.Turns[i].Cost = "$0.00"
		}
		return response, nil
	}
	tests := []struct {
		name    string
		fixture transcriptItemCandidateResult
		limit   int
	}{
		{name: "empty", fixture: outlinePackFixture(0, 1), limit: appwire.OutlineTranscriptItemPageLimit},
		{name: "single item", fixture: outlinePackFixture(1, 1), limit: appwire.OutlineTranscriptItemPageLimit},
		{name: "page boundary exact", fixture: outlinePackFixture(24, 1), limit: 24},
		{name: "multi turn page", fixture: outlinePackFixture(120, 10), limit: 60},
		{name: "expansion prefix", fixture: outlinePackFixture(1200, 10), limit: appwire.OutlineTranscriptItemPageLimit},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := packThreadReadItemCandidatesWithOptions(test.fixture, enrich, packItemCandidatesOptions{
				requestedLimit: test.limit,
				itemsView:      appwire.ItemsViewOutline,
			})
			if err != nil {
				t.Fatalf("cached pack: %v", err)
			}
			want, err := linearPackOutline(t, test.fixture, enrich, test.limit, nil)
			if err != nil {
				t.Fatalf("linear pack: %v", err)
			}
			gotJSON, err := json.Marshal(got.Thread.Turns)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(want.Thread.Turns)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantJSON) || got.OlderCursor != want.OlderCursor {
				t.Fatalf("cached page differs from the linear fit: items=%d/%d older=%q/%q",
					len(flattenTestItems(got.Thread.Turns)), len(flattenTestItems(want.Thread.Turns)),
					got.OlderCursor, want.OlderCursor)
			}
		})
	}
}

// TestTranscriptTurnSizesMatchTheArrayEncoding pins the per-turn sum to the
// exact length encoding/json gives the array, across the escape and omission
// shapes the transcript uses.
func TestTranscriptTurnSizesMatchTheArrayEncoding(t *testing.T) {
	position := appwire.ThreadItemPosition{Entry: 7, Item: 2, Sub: 1}
	turns := []appwire.Turn{
		{ID: "turn-empty", Status: appwire.TurnStatusCompleted},
		{ID: "turn-escape", ItemsView: appwire.TurnItemsViewFragment, Status: appwire.TurnStatusCompleted, Items: []appwire.ThreadItem{{
			Type: "agentMessage", ID: "item-escape", TranscriptKey: "key-escape", Position: &position,
			Text: "<tag>&\"quoted\"\u2028\u00e9", Raw: json.RawMessage(`{"nested":[1,2,{"k":"<&>"}]}`),
		}}},
		{ID: "turn-images", Status: appwire.TurnStatusFailed, Error: &appwire.TurnError{Message: "boom"},
			Items: []appwire.ThreadItem{{
				Type: "userMessage", ID: "item-images", TranscriptKey: "key-images", Position: &position,
				Images:       []appwire.InputItem{{Type: "image", URL: "/doc/image?session=01DOC&path=a.png"}},
				OutputImages: []appwire.OutputImage{{Source: "tool", URL: "/doc/image?session=01DOC&path=b.png"}},
			}}},
	}
	cache := &transcriptTurnSizeCache{}
	keys := []transcriptItemTurnKey{
		{turnID: "turn-empty"},
		{turnID: "turn-escape", first: position, last: position},
		{turnID: "turn-images", first: position, last: position},
	}
	got, err := transcriptTurnsSize(cache, turns, keys)
	if err != nil {
		t.Fatalf("measure turns: %v", err)
	}
	want, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	if got != len(want) {
		t.Fatalf("cached turn sum = %d, array encoding = %d", got, len(want))
	}
	empty, err := transcriptTurnsSize(cache, nil, nil)
	if err != nil || empty != len("[]") {
		t.Fatalf("empty page size = %d, %v, want %d", empty, err, len("[]"))
	}
	// A turn the fit cannot key falls back to the whole-page encoding, so it
	// still measures exactly what encoding/json would produce.
	fallback, err := transcriptItemTurnsSize(cache, []appwire.Turn{{ID: "turn-unpositioned"}}, false)
	unkeyed, marshalErr := json.Marshal([]appwire.Turn{{ID: "turn-unpositioned"}})
	if err != nil || marshalErr != nil || fallback != len(unkeyed) {
		t.Fatalf("unkeyed page size = %d, %v, want %d", fallback, err, len(unkeyed))
	}
}
