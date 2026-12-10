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

// linearPackOutline is the longest-fit oracle the binary search must match: it
// walks selectedStart upward exactly as the pre-binary-search packer did.
func linearPackOutline(
	t *testing.T,
	result transcriptItemCandidateResult,
	enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error),
	itemLimit int,
	canonicalize func([]appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error),
) (appwire.ThreadReadResponse, error) {
	t.Helper()
	candidates := append([]appitempaging.TranscriptItemCandidate(nil), result.Candidates.Candidates...)
	if canonicalize != nil {
		var err error
		candidates, err = canonicalize(candidates)
		if err != nil {
			return appwire.ThreadReadResponse{}, err
		}
	}
	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(itemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(candidates, nil, itemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	hasOlder = hasOlder || !result.Exhausted
	selectedStart := len(candidates) - len(selected)
	buildPage := func(items []appitempaging.TranscriptItemCandidate, stampLimit int) (appwire.ThreadReadResponse, int, bool, error) {
		page := append([]appitempaging.TranscriptItemCandidate(nil), items...)
		for i := range page {
			page[i].Item = boundTranscriptItemStamp(page[i].Item, stampLimit)
		}
		retainedLists := pageCarriesCallLists(page)
		older := hasOlder || selectedStart > 0
		olderCursor, cursorErr := packedOlderCursor(result, page[0].Position, older)
		if cursorErr != nil {
			return appwire.ThreadReadResponse{}, 0, false, cursorErr
		}
		page = appitempaging.NormalizeProjectedItemCompleteness(page)
		turns, regroupErr := appitempaging.RegroupTurnFragments(page)
		if regroupErr != nil {
			return appwire.ThreadReadResponse{}, 0, false, regroupErr
		}
		response := appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: turns}, OlderCursor: olderCursor}
		if enrich != nil {
			var enrichErr error
			response, enrichErr = enrich(response)
			if enrichErr != nil {
				return appwire.ThreadReadResponse{}, 0, false, enrichErr
			}
		}
		encoded, marshalErr := json.Marshal(response.Thread.Turns)
		if marshalErr != nil {
			return appwire.ThreadReadResponse{}, 0, false, marshalErr
		}
		return response, len(encoded), retainedLists, nil
	}
	for {
		window := candidates[selectedStart:]
		if len(window) == 0 {
			response := appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: []appwire.Turn{}}}
			if enrich != nil {
				var err error
				response, err = enrich(response)
				if err != nil {
					return appwire.ThreadReadResponse{}, err
				}
			}
			return response, nil
		}
		response, size, retainedLists, buildErr := buildPage(window, transcriptReadStampLimitBytes)
		if buildErr != nil {
			return appwire.ThreadReadResponse{}, buildErr
		}
		if size <= transcriptRPCResultSoftLimit {
			return response, nil
		}
		var stripped appwire.ThreadReadResponse
		strippedBuilt := false
		if retainedLists {
			omitted, omittedSize, _, omittedErr := buildPage(window, 0)
			if omittedErr != nil {
				return appwire.ThreadReadResponse{}, omittedErr
			}
			if omittedSize <= transcriptRPCResultSoftLimit {
				return omitted, nil
			}
			stripped, strippedBuilt = omitted, true
		}
		if len(window) == 1 {
			if strippedBuilt {
				return stripped, nil
			}
			return response, nil
		}
		selectedStart++
	}
}

func outlinePackFixture(count, turnSize int) transcriptItemCandidateResult {
	candidates := make([]appitempaging.TranscriptItemCandidate, 0, count)
	for i := range count {
		turnID := fmt.Sprintf("turn-%03d", i/turnSize)
		position := appwire.ThreadItemPosition{Entry: uint64(i), Item: 0}
		item := appwire.ThreadItem{
			Type:          "agentMessage",
			ID:            fmt.Sprintf("item-%04d", i),
			TranscriptKey: fmt.Sprintf("key-%04d", i),
			Position:      &position,
			Version:       1,
			Text:          strings.Repeat("x", 1200),
			Status:        appwire.TurnStatusCompleted,
			OutputImages:  []appwire.OutputImage{{URL: fmt.Sprintf("/doc/image?session=01DOC&path=before-%d.png", i)}},
		}
		if i%7 == 0 {
			calls := make([]appwire.PendingAskCall, 96)
			for callIndex := range calls {
				calls[callIndex] = appwire.PendingAskCall{TurnID: turnID, CallID: strings.Repeat("q", 96)}
			}
			item.Observation = &appwire.SessionObservationMetadata{
				TurnID:           turnID,
				ResolvedAskCalls: calls,
			}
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
		Identity:   appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "outline-fit", ProjectionVersion: 1},
		Exhausted:  true,
	}
}

func TestOutlinePackBinarySearchMatchesLinearOracleAndEnrichesOnce(t *testing.T) {
	result := outlinePackFixture(1200, 10)
	canonicalizeCalls := 0
	canonicalize := func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
		canonicalizeCalls++
		stamped := append([]appitempaging.TranscriptItemCandidate(nil), candidates...)
		for index := range stamped {
			// A mutable image route: a probe that re-enriched would leave a
			// different URL on the served page than the first canonical pass.
			stamped[index].Item.OutputImages = []appwire.OutputImage{{
				URL: fmt.Sprintf("/doc/image?session=01DOC&path=canonical-%d-call-%d.png", index, canonicalizeCalls),
			}}
		}
		return stamped, nil
	}
	enrich := func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		response.Thread.ID = "01DOC"
		response.Thread.SessionID = "01DOC"
		return response, nil
	}

	got, err := packThreadReadItemCandidatesWithOptions(result, enrich, packItemCandidatesOptions{
		requestedLimit:         appwire.OutlineTranscriptItemPageLimit,
		itemsView:              appwire.ItemsViewOutline,
		canonicalizeCandidates: canonicalize,
	})
	if err != nil {
		t.Fatalf("binary-search pack: %v", err)
	}
	if canonicalizeCalls != 1 {
		t.Fatalf("canonicalize calls = %d, want exactly 1 (frozen enrichment)", canonicalizeCalls)
	}

	canonicalizeCalls = 0
	want, err := linearPackOutline(t, result, enrich, appwire.OutlineTranscriptItemPageLimit, canonicalize)
	if err != nil {
		t.Fatalf("linear oracle pack: %v", err)
	}
	if canonicalizeCalls != 1 {
		t.Fatalf("oracle canonicalize calls = %d, want exactly 1", canonicalizeCalls)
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
		t.Fatalf("binary-search page differs from linear oracle: items=%d/%d older=%q/%q",
			len(flattenTestItems(got.Thread.Turns)), len(flattenTestItems(want.Thread.Turns)), got.OlderCursor, want.OlderCursor)
	}
	items := flattenTestItems(got.Thread.Turns)
	if len(items) == 0 || len(items) == 1200 {
		t.Fatalf("trimmed item count = %d, want a partial outline page", len(items))
	}
	for _, item := range items {
		if len(item.OutputImages) != 1 || !strings.Contains(item.OutputImages[0].URL, "call-1") {
			t.Fatalf("item %s image route = %#v, want the frozen canonical route", item.ID, item.OutputImages)
		}
	}
}

func TestOutlinePackStripsCallListsBeforeDroppingItems(t *testing.T) {
	// Every item alone carries a call list large enough that the newest window
	// overruns the soft target; the stripped page must fit without costing the
	// reader any items.
	result := outlinePackFixture(60, 6)
	for index := range result.Candidates.Candidates {
		candidate := &result.Candidates.Candidates[index]
		candidate.Item.OutputImages = nil
		candidate.Item.Text = strings.Repeat("x", 4096)
		calls := make([]appwire.PendingAskCall, 200)
		for callIndex := range calls {
			calls[callIndex] = appwire.PendingAskCall{TurnID: candidate.TurnID, CallID: strings.Repeat("q", 96)}
		}
		candidate.Item.Observation = &appwire.SessionObservationMetadata{TurnID: candidate.TurnID, ResolvedAskCalls: calls}
	}
	got, err := packThreadReadItemCandidatesWithOptions(result, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		return response, nil
	}, packItemCandidatesOptions{requestedLimit: 60, itemsView: appwire.ItemsViewOutline})
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	items := flattenTestItems(got.Thread.Turns)
	if len(items) != 60 {
		t.Fatalf("stripped page item count = %d, want all 60 retained", len(items))
	}
	for _, item := range items {
		if item.Observation != nil && len(item.Observation.ResolvedAskCalls) != 0 {
			t.Fatalf("item %s kept a call list after stripping", item.ID)
		}
	}
}
