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

// windowCacheFixture builds turns of one item each (or itemsPerTurn items)
// whose bodies exceed the window's message bound, so the fit mints fetch
// cursors and probes several trim windows.
func windowCacheFixture(turns, itemsPerTurn, textBytes int) transcriptItemCandidateResult {
	candidates := make([]appitempaging.TranscriptItemCandidate, 0, turns*itemsPerTurn)
	for turnIndex := range turns {
		turnID := fmt.Sprintf("turn-%03d", turnIndex)
		shell := appwire.Turn{ID: turnID, Status: appwire.TurnStatusCompleted}
		for itemIndex := range itemsPerTurn {
			absolute := turnIndex*itemsPerTurn + itemIndex
			position := appwire.ThreadItemPosition{Entry: uint64(absolute)}
			item := appwire.ThreadItem{
				Type:          "agentMessage",
				ID:            fmt.Sprintf("item-%03d-%02d", turnIndex, itemIndex),
				TranscriptKey: fmt.Sprintf("key-%03d-%02d", turnIndex, itemIndex),
				Position:      &position,
				Version:       1,
				Status:        appwire.TurnStatusCompleted,
				Text:          strings.Repeat("x", textBytes),
			}
			candidates = append(candidates, appitempaging.TranscriptItemCandidate{
				TurnID: turnID, Turn: shell, Item: item, Position: position,
			})
		}
	}
	return transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity:   appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "window-cache", ProjectionVersion: 1},
		Exhausted:  true,
	}
}

func windowCacheParams(turns int, forward bool) appwire.ThreadWindowParams {
	window := &appwire.ThreadTurnWindow{Latest: turns}
	if forward {
		window = &appwire.ThreadTurnWindow{Since: "turn-000", Limit: turns}
	}
	return appwire.ThreadWindowParams{TurnWindow: window, WindowBudgetBytes: 1}
}

// windowCacheOptions builds the production-faithful option set: the constructor
// creates the per-fit size caches, and a store-backed owner assigns retained
// tokens. A fixed store prefix keeps two runs in one test byte-comparable.
func windowCacheOptions(result transcriptItemCandidateResult, params appwire.ThreadWindowParams, storeBacked bool) (transcriptWindowPackOptions, *transcriptCanonicalStore) {
	options := transcriptWindowOptionsFor(result, params, 10, transcriptWindowAppliedBySavedIndex, appitempaging.FetchCursorOriginSavedIndex)
	if !storeBacked {
		return options, nil
	}
	operations := &sessionOperations{}
	operations.retainCanonicalWindowOptions(&options)
	store := operations.canonicalItemStore()
	store.prefix = "0123456789abcdef"
	return options, store
}

type windowMarshalCounts struct {
	turnMarshals  int
	sliceMarshals int
	turnBytes     int
	sliceBytes    int
}

// countWindowMarshals swaps the window encoder for one that counts single-turn
// and whole-page encodings. restore must run before the test exits.
func countWindowMarshals(t *testing.T) (*windowMarshalCounts, func()) {
	t.Helper()
	original := transcriptWindowMarshal
	counts := &windowMarshalCounts{}
	transcriptWindowMarshal = func(value any) ([]byte, error) {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		switch typed := value.(type) {
		case appwire.Turn:
			counts.turnMarshals++
			counts.turnBytes += len(encoded)
		case []appwire.Turn:
			if len(typed) > 1 {
				counts.sliceMarshals++
				counts.sliceBytes += len(encoded)
			} else {
				counts.turnMarshals++
				counts.turnBytes += len(encoded)
			}
		}
		return encoded, nil
	}
	return counts, func() { transcriptWindowMarshal = original }
}

// TestTranscriptWindowFitReusesTurnSizesAcrossProbes pins the window fit to one
// whole-page encoding only on the uncached reference path. The cached fit must
// measure no full page at all: it encodes each distinct turn state once, so a
// window whose trim probes keep most turns does not re-encode them.
func TestTranscriptWindowFitReusesTurnSizesAcrossProbes(t *testing.T) {
	const turns = 12
	result := windowCacheFixture(turns, 1, 16<<10)
	params := windowCacheParams(turns, false)

	options, _ := windowCacheOptions(result, params, false)
	cachedCounts, restoreCached := countWindowMarshals(t)
	cached, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	restoreCached()
	if err != nil {
		t.Fatalf("cached pack: %v", err)
	}

	uncachedOptions := options
	uncachedOptions.turnSizes, uncachedOptions.contentSizes, uncachedOptions.strippedContentSizes = nil, nil, nil
	uncachedCounts, restoreUncached := countWindowMarshals(t)
	uncached, err := packThreadTurnsWindowItemCandidates(result, nil, uncachedOptions)
	restoreUncached()
	if err != nil {
		t.Fatalf("uncached pack: %v", err)
	}

	if uncachedCounts.sliceMarshals < 2 {
		t.Fatalf("uncached fixture encoded %d whole pages, want several trim probes", uncachedCounts.sliceMarshals)
	}
	if cachedCounts.sliceMarshals != 0 {
		t.Fatalf("cached fit encoded %d whole pages, want per-turn sizes only", cachedCounts.sliceMarshals)
	}
	if cachedCounts.turnBytes*2 >= uncachedCounts.turnBytes {
		t.Fatalf("cached fit encoded %d turn bytes, uncached %d; want bodyless shape keys instead of whole turns",
			cachedCounts.turnBytes, uncachedCounts.turnBytes)
	}
	cachedBytes, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	uncachedBytes, err := json.Marshal(uncached)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cachedBytes, uncachedBytes) {
		t.Fatalf("cached fit served different bytes: cached %d, uncached %d", len(cachedBytes), len(uncachedBytes))
	}
}

// TestTranscriptWindowCachedFitMatchesUncachedFit is the byte-identity oracle:
// every fixture shape runs through the cached fit and the uncached full-decode
// fit, and the served responses must match byte for byte.
func TestTranscriptWindowCachedFitMatchesUncachedFit(t *testing.T) {
	tests := []struct {
		name        string
		turns       int
		items       int
		textBytes   int
		storeBacked bool
		forward     bool
		structured  bool
		cost        bool
		// evictAt forces one retained-store eviction during that enrich
		// iteration, so tokens are reminted between trim probes.
		evictAt int
	}{
		{name: "multi turn page", turns: 30, items: 1, textBytes: 400, storeBacked: true},
		{name: "truncated cursors", turns: 12, items: 1, textBytes: 16 << 10, storeBacked: true},
		{name: "truncated tokens evicted", turns: 12, items: 1, textBytes: 16 << 10, storeBacked: true, evictAt: 3},
		{name: "multi item turns", turns: 8, items: 10, textBytes: 400, storeBacked: true},
		{name: "structured follow-ups", turns: 8, items: 10, textBytes: 400, storeBacked: true, structured: true},
		{name: "cost enriched", turns: 12, items: 1, textBytes: 16 << 10, storeBacked: true, cost: true},
		{name: "forward trim", turns: 12, items: 1, textBytes: 16 << 10, storeBacked: true, forward: true},
		{name: "deterministic tokens", turns: 12, items: 1, textBytes: 16 << 10},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			run := func(cached bool) []byte {
				result := windowCacheFixture(test.turns, test.items, test.textBytes)
				params := windowCacheParams(test.turns, test.forward)
				options, store := windowCacheOptions(result, params, test.storeBacked)
				if !cached {
					options.turnSizes, options.contentSizes, options.strippedContentSizes = nil, nil, nil
				}
				if test.structured {
					configureTranscriptWindowResponseFit(&options, appwire.ThreadTurnsListParams{Ref: "local:thread"})
				}
				iteration := 0
				enrich := func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
					iteration++
					if test.cost {
						for i := range response.Data {
							response.Data[i].Cost = "~$0.12"
						}
					}
					if store != nil && test.evictAt > 0 && iteration == test.evictAt {
						store.mu.Lock()
						limit := store.maxBytes
						store.maxBytes = 0
						store.mu.Unlock()
						store.putOwned("evict-all", []byte("x"))
						store.mu.Lock()
						store.maxBytes = limit
						store.mu.Unlock()
					}
					return response, nil
				}
				got, err := packThreadTurnsWindowItemCandidates(result, enrich, options)
				if err != nil {
					t.Fatalf("cached=%v pack: %v", cached, err)
				}
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				return encoded
			}
			cachedBytes := run(true)
			uncachedBytes := run(false)
			if !bytes.Equal(cachedBytes, uncachedBytes) {
				t.Fatalf("cached fit served different bytes: cached %d, uncached %d", len(cachedBytes), len(uncachedBytes))
			}
		})
	}
}

// windowCacheTestTurn carries one of each state field the fit varies, so a
// mutation of any one of them must miss the cache.
func windowCacheTestTurn() appwire.Turn {
	first := appwire.ThreadItemPosition{Entry: 4}
	second := appwire.ThreadItemPosition{Entry: 5}
	return appwire.Turn{
		ID:        "turn-cache",
		Status:    appwire.TurnStatusCompleted,
		ItemsView: appwire.TurnItemsViewFragment,
		Items: []appwire.ThreadItem{
			{
				Type: "agentMessage", ID: "item-a", Position: &first, Version: 1, Text: "reply",
				Truncated: true, TruncatedBytes: 9, FetchCursor: "fetch-a",
				Observation: &appwire.SessionObservationMetadata{ResolvedAskCalls: []appwire.PendingAskCall{{CallID: "c1"}}},
			},
			{Type: "commandExecution", ID: "item-b", Position: &second, Version: 2, Output: "output"},
		},
	}
}

// TestTranscriptWindowTurnSizeCacheMatchesFullDecode pins every cached length to
// encoding/json and proves each state field the fit varies invalidates the
// entry: a cache that ignored one would return the stale length and perform no
// encoding, so both assertions fail together.
func TestTranscriptWindowTurnSizeCacheMatchesFullDecode(t *testing.T) {
	base := windowCacheTestTurn()
	counts, restore := countWindowMarshals(t)
	defer restore()
	cache := &transcriptWindowTurnSizeCache{}
	baseSize, err := cache.turnSize(base)
	if err != nil {
		t.Fatalf("measure base turn: %v", err)
	}
	encodedBase, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	// A miss encodes the turn once; the recorded state allocates no encoding.
	if baseSize != len(encodedBase) || counts.turnMarshals != 1 {
		t.Fatalf("first measure = %d (%d encodes), want %d (one encode)", baseSize, counts.turnMarshals, len(encodedBase))
	}
	again, err := cache.turnSize(base)
	// A hit returns the recorded length without encoding the turn.
	if err != nil || again != baseSize || counts.turnMarshals != 1 {
		t.Fatalf("repeat measure = %d, %v (%d encodes), want %d with no further encoding", again, err, counts.turnMarshals, baseSize)
	}

	mutations := []struct {
		name   string
		mutate func(*appwire.Turn)
	}{
		{name: "second item gains a cursor", mutate: func(turn *appwire.Turn) { turn.Items[1].FetchCursor = "fetch-b" }},
		{name: "cursor changes", mutate: func(turn *appwire.Turn) { turn.Items[0].FetchCursor = "fetch-changed" }},
		{name: "truncated flag", mutate: func(turn *appwire.Turn) { turn.Items[1].Truncated = true }},
		{name: "in flight", mutate: func(turn *appwire.Turn) { turn.Items[0].InFlight = true }},
		{name: "body removed", mutate: func(turn *appwire.Turn) { turn.Items[0].Text = "" }},
		{name: "output removed", mutate: func(turn *appwire.Turn) { turn.Items[1].Output = "" }},
		{name: "stamp omitted", mutate: func(turn *appwire.Turn) { turn.Items[0].Observation = nil }},
		{name: "continuation cursor", mutate: func(turn *appwire.Turn) {
			turn.Elision = &appwire.ThreadTurnElision{ContinuationCursor: "cont-b"}
		}},
		{name: "truncated beyond cursor limit", mutate: func(turn *appwire.Turn) {
			turn.Elision = &appwire.ThreadTurnElision{TruncatedBeyondCursorLimit: 2}
		}},
		{name: "item withheld", mutate: func(turn *appwire.Turn) { turn.Items = turn.Items[:1] }},
		{name: "turn id", mutate: func(turn *appwire.Turn) { turn.ID = "turn-other" }},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			mutated := base
			mutated.Items = append([]appwire.ThreadItem(nil), base.Items...)
			mutation.mutate(&mutated)
			encoded, err := json.Marshal(mutated)
			if err != nil {
				t.Fatal(err)
			}
			before := counts.turnMarshals
			size, err := cache.turnSize(mutated)
			if err != nil {
				t.Fatalf("measure mutated turn: %v", err)
			}
			if counts.turnMarshals != before+1 {
				t.Fatalf("mutation reused a stale size; encoded %d turns, want one", counts.turnMarshals-before)
			}
			if size != len(encoded) {
				t.Fatalf("mutation size = %d, full decode = %d", size, len(encoded))
			}
		})
	}
}

// TestTranscriptWindowTurnSizesMatchArrayEncoding pins the helpers to the exact
// array encoding, cached and uncached.
func TestTranscriptWindowTurnSizesMatchArrayEncoding(t *testing.T) {
	turn := windowCacheTestTurn()
	cache := &transcriptWindowTurnSizeCache{}
	cachedTurnSize, err := transcriptWindowTurnEncodedSize(cache, turn)
	if err != nil {
		t.Fatalf("cached turn size: %v", err)
	}
	uncachedTurnSize, err := transcriptWindowTurnEncodedSize(nil, turn)
	if err != nil {
		t.Fatalf("uncached turn size: %v", err)
	}
	encodedArray, err := json.Marshal([]appwire.Turn{turn})
	if err != nil {
		t.Fatal(err)
	}
	if cachedTurnSize != len(encodedArray) || uncachedTurnSize != len(encodedArray) {
		t.Fatalf("turn size = %d cached / %d uncached, array encoding = %d", cachedTurnSize, uncachedTurnSize, len(encodedArray))
	}
	turns := []appwire.Turn{turn, {ID: "turn-empty", Status: appwire.TurnStatusCompleted}}
	cachedPageSize, err := transcriptWindowTurnsContentSize(cache, turns)
	if err != nil {
		t.Fatalf("cached page size: %v", err)
	}
	uncachedPageSize, err := transcriptWindowTurnsContentSize(nil, turns)
	if err != nil {
		t.Fatalf("uncached page size: %v", err)
	}
	encodedPage, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	if cachedPageSize != len(encodedPage) || uncachedPageSize != len(encodedPage) {
		t.Fatalf("page size = %d cached / %d uncached, array encoding = %d", cachedPageSize, uncachedPageSize, len(encodedPage))
	}
}
