package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

func TestPackTranscriptItemPageCapsAtLimitAndRequestedLimit(t *testing.T) {
	tests := []struct {
		name           string
		incarnation    string
		sourceCount    int
		requestedLimit int
		wantCount      int
		wantFirstID    string
		wantLastID     string
		wantPosition   appwire.ThreadItemPosition
	}{
		{
			name:           "default page limit",
			incarnation:    "incarnation-1",
			sourceCount:    45,
			requestedLimit: 0,
			wantCount:      appwire.TranscriptItemPageLimit,
			wantFirstID:    "item-05",
			wantLastID:     "item-44",
			wantPosition:   appwire.ThreadItemPosition{Entry: 5, Item: 0},
		},
		{
			name:           "smaller requested limit",
			incarnation:    "requested-limit",
			sourceCount:    45,
			requestedLimit: 3,
			wantCount:      3,
			wantFirstID:    "item-42",
			wantLastID:     "item-44",
			wantPosition:   appwire.ThreadItemPosition{Entry: 42, Item: 0},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: test.incarnation, ProjectionVersion: 1}
			window := appitempaging.TranscriptItemWindow{Candidates: testItemCandidates(test.sourceCount)}
			var err error
			window.OlderCursor, err = appitempaging.EncodeCursor(identity, window.Candidates[0].Position)
			if err != nil {
				t.Fatalf("source cursor: %v", err)
			}
			got, err := packThreadReadItemCandidates(transcriptItemCandidateResult{
				Candidates: window,
				Identity:   identity,
				Exhausted:  false,
			}, nil, test.requestedLimit)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			items := flattenTestItems(got.Thread.Turns)
			if len(items) != test.wantCount {
				t.Fatalf("item count = %d, want %d", len(items), test.wantCount)
			}
			if got, want := items[0].ID, test.wantFirstID; got != want {
				t.Fatalf("first item = %q, want %q", got, want)
			}
			if got, want := items[len(items)-1].ID, test.wantLastID; got != want {
				t.Fatalf("last item = %q, want %q", got, want)
			}
			if got.OlderCursor == "" || got.OlderCursor == "source-cursor" {
				t.Fatalf("older cursor = %q, want a rebased opaque cursor", got.OlderCursor)
			}
			position, err := appitempaging.DecodeCursor(got.OlderCursor, identity)
			if err != nil {
				t.Fatalf("decode older cursor: %v", err)
			}
			if position != test.wantPosition {
				t.Fatalf("cursor position = %+v, want %+v", position, test.wantPosition)
			}
		})
	}
}

func TestPackTranscriptItemPageCountLimit(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-1", ProjectionVersion: 1}
	sourceCount := appwire.TranscriptItemPageLimit + 5
	window := appitempaging.TranscriptItemWindow{Candidates: testItemCandidates(sourceCount)}
	var err error
	window.OlderCursor, err = appitempaging.EncodeCursor(identity, window.Candidates[0].Position)
	if err != nil {
		t.Fatalf("source cursor: %v", err)
	}
	got, err := packThreadReadItemCandidates(transcriptItemCandidateResult{
		Candidates: window,
		Identity:   identity,
		Exhausted:  false,
	}, nil)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	items := flattenTestItems(got.Thread.Turns)
	if len(items) != appwire.TranscriptItemPageLimit {
		t.Fatalf("item count = %d, want %d", len(items), appwire.TranscriptItemPageLimit)
	}
	if got, want := items[0].ID, fmt.Sprintf("item-%02d", sourceCount-appwire.TranscriptItemPageLimit); got != want {
		t.Fatalf("first item = %q, want %q", got, want)
	}
	if got, want := items[len(items)-1].ID, fmt.Sprintf("item-%02d", sourceCount-1); got != want {
		t.Fatalf("last item = %q, want %q", got, want)
	}
	if got.OlderCursor == "" || got.OlderCursor == "source-cursor" {
		t.Fatalf("older cursor = %q, want a rebased opaque cursor", got.OlderCursor)
	}
	position, err := appitempaging.DecodeCursor(got.OlderCursor, identity)
	if err != nil {
		t.Fatalf("decode older cursor: %v", err)
	}
	if position != (appwire.ThreadItemPosition{Entry: 5, Item: 0}) {
		t.Fatalf("cursor position = %+v, want entry 5 item 0", position)
	}
}

func TestPackTranscriptItemPageHonorsSmallerRequestedLimit(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "requested-limit", ProjectionVersion: 1}
	result := testWindowCandidateResult(testItemCandidates(45))
	result.Identity = identity
	got, err := packThreadReadItemCandidates(result, nil, 3)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if got := len(flattenTestItems(got.Thread.Turns)); got != 3 {
		t.Fatalf("item count = %d, want requested limit 3", got)
	}
}

func TestPackTranscriptItemPageSoftLimit(t *testing.T) {
	t.Run("enrichment can trim an otherwise fitting page", func(t *testing.T) {
		identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-2", ProjectionVersion: 1}
		candidates := testItemCandidates(2)
		result := testWindowCandidateResult(candidates)
		result.Identity = identity
		withoutEnrichment, err := packThreadReadItemCandidates(result, nil)
		if err != nil {
			t.Fatalf("baseline pack: %v", err)
		}
		baseline, err := json.Marshal(withoutEnrichment)
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline) >= transcriptRPCResultSoftLimit {
			t.Fatalf("baseline unexpectedly reaches soft limit: %d", len(baseline))
		}

		got, err := packThreadReadItemCandidates(result, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
			for ti := range response.Thread.Turns {
				for ii := range response.Thread.Turns[ti].Items {
					response.Thread.Turns[ti].Items[ii].OutputImages = []appwire.OutputImage{{URL: strings.Repeat("u", transcriptRPCResultSoftLimit)}}
				}
			}
			return response, nil
		})
		if err != nil {
			t.Fatalf("enriched pack: %v", err)
		}
		if got.OlderCursor == "" {
			t.Fatal("enrichment-trimmed page has no cursor")
		}
		if len(flattenTestItems(got.Thread.Turns)) != 1 {
			t.Fatalf("enrichment-trimmed item count = %d, want 1", len(flattenTestItems(got.Thread.Turns)))
		}
	})

	t.Run("exactly one MiB is accepted", func(t *testing.T) {
		identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-3", ProjectionVersion: 1}
		candidate := testItemCandidates(1)[0]
		payloadLength := findTextLengthForResultSize(t, candidate, transcriptRPCResultSoftLimit)
		candidate.Item.Text = strings.Repeat("x", payloadLength)
		result := testWindowCandidateResult([]appitempaging.TranscriptItemCandidate{candidate})
		result.Identity = identity
		got, err := packThreadReadItemCandidates(result, nil)
		if err != nil {
			t.Fatalf("exact-limit pack: %v", err)
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) != transcriptRPCResultSoftLimit {
			t.Fatalf("result bytes = %d, want %d", len(encoded), transcriptRPCResultSoftLimit)
		}
	})

	t.Run("one oversized item is retained", func(t *testing.T) {
		identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-4", ProjectionVersion: 1}
		candidates := testItemCandidates(1)
		candidates[0].Item.Text = strings.Repeat("x", transcriptRPCResultSoftLimit)
		result := testWindowCandidateResult(candidates)
		result.Identity = identity
		got, err := packThreadReadItemCandidates(result, nil)
		if err != nil {
			t.Fatalf("oversized pack: %v", err)
		}
		if len(flattenTestItems(got.Thread.Turns)) != 1 {
			t.Fatal("oversized item was dropped")
		}
	})
}

func TestPackTranscriptItemPageTurnsListUsesSameRules(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-5", ProjectionVersion: 1}
	result := testWindowCandidateResult(testItemCandidates(45))
	result.Identity = identity
	read, err := packThreadReadItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("read pack: %v", err)
	}
	list, err := packThreadTurnsItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("list pack: %v", err)
	}
	if got := flattenTestItems(read.Thread.Turns); len(got) != len(flattenTestItems(list.Data)) {
		t.Fatalf("read/list item counts differ: %d/%d", len(got), len(flattenTestItems(list.Data)))
	}
	for i, item := range flattenTestItems(list.Data) {
		if item.ID != flattenTestItems(read.Thread.Turns)[i].ID {
			t.Fatalf("item %d differs: read=%q list=%q", i, flattenTestItems(read.Thread.Turns)[i].ID, item.ID)
		}
	}
}

// TestPackTranscriptItemPageIgnoresFixedEnvelopeInSoftLimit pins the soft
// limit's decision basis: it bounds the transcript CONTENT the packer can
// actually shrink by dropping items — not the fixed thread envelope (delegate
// statuses, task aggregates) that enrich grafts onto the response and that no
// number of drops can remove. A delegate-heavy past session carries megabytes
// of envelope; measuring it made the packer strip every window to a single
// item (denying the webui its initial scrollback page) while re-marshaling the
// whole envelope once per dropped item.
func TestPackTranscriptItemPageIgnoresFixedEnvelopeInSoftLimit(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-envelope", ProjectionVersion: 1}
	candidates := testItemCandidates(appwire.TranscriptItemPageLimit)
	result := testWindowCandidateResult(candidates)
	result.Identity = identity
	got, err := packThreadReadItemCandidates(result, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		// The grafted envelope is fixed no matter which items the packer keeps.
		response.Thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{
			Delegates: []appwire.EvenerDelegateInfo{{
				Task: strings.Repeat("d", transcriptRPCResultSoftLimit),
			}},
		}
		return response, nil
	})
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if got := len(flattenTestItems(got.Thread.Turns)); got != appwire.TranscriptItemPageLimit {
		t.Fatalf("item count = %d, want the full %d-item page: a fixed envelope the packer cannot shrink must not drive item drops", got, appwire.TranscriptItemPageLimit)
	}
	if got.OlderCursor != "" {
		t.Fatalf("older cursor = %q, want none for an exhausted page", got.OlderCursor)
	}
}

func TestPackTranscriptItemWrappersValidateFinalResponses(t *testing.T) {
	tests := []struct {
		name       string
		mutateRead func(*appwire.ThreadReadResponse)
		mutateList func(*appwire.ThreadTurnsListResponse)
	}{
		{
			name: "valid",
		},
		{
			name: "full items view",
			mutateRead: func(response *appwire.ThreadReadResponse) {
				response.Thread.Turns[0].ItemsView = appwire.TurnItemsViewFull
			},
			mutateList: func(response *appwire.ThreadTurnsListResponse) {
				response.Data[0].ItemsView = appwire.TurnItemsViewFull
			},
		},
		{
			name: "empty transcript key",
			mutateRead: func(response *appwire.ThreadReadResponse) {
				response.Thread.Turns[0].Items[0].TranscriptKey = ""
			},
			mutateList: func(response *appwire.ThreadTurnsListResponse) {
				response.Data[0].Items[0].TranscriptKey = ""
			},
		},
		{
			name: "nil position",
			mutateRead: func(response *appwire.ThreadReadResponse) {
				response.Thread.Turns[0].Items[0].Position = nil
			},
			mutateList: func(response *appwire.ThreadTurnsListResponse) {
				response.Data[0].Items[0].Position = nil
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name+" read", func(t *testing.T) {
			result := testWindowCandidateResult(testItemCandidates(1))
			result.Identity = appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "wrapper-validation", ProjectionVersion: 1}
			_, err := packThreadReadItemCandidates(result, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
				if test.mutateRead != nil {
					test.mutateRead(&response)
				}
				return response, nil
			})
			if test.name == "valid" {
				if err != nil {
					t.Fatalf("valid read pack: %v", err)
				}
				return
			}
			assertInvalidItemResponseError(t, err)
		})
		t.Run(test.name+" list", func(t *testing.T) {
			result := testWindowCandidateResult(testItemCandidates(1))
			result.Identity = appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "wrapper-validation", ProjectionVersion: 1}
			_, err := packThreadTurnsItemCandidates(result, func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
				if test.mutateList != nil {
					test.mutateList(&response)
				}
				return response, nil
			})
			if test.name == "valid" {
				if err != nil {
					t.Fatalf("valid list pack: %v", err)
				}
				return
			}
			assertInvalidItemResponseError(t, err)
		})
	}
}

func assertInvalidItemResponseError(t *testing.T, err error) {
	t.Helper()
	wireErr, ok := errors.AsType[appwire.WireError](err)
	if !ok || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error = %T %v, want invalid params", err, err)
	}
}

func TestPackTranscriptItemPageRejectsOpaqueCursorWithoutIdentity(t *testing.T) {
	const secret = "opaque-legacy-cursor-secret"
	_, err := packThreadReadItemCandidates(transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: testItemCandidates(41), OlderCursor: secret},
		Exhausted:  false,
	}, nil)
	if err == nil {
		t.Fatal("zero-identity opaque cursor was accepted")
	}
	if _, ok := errors.AsType[appwire.WireError](err); ok {
		t.Fatalf("zero-identity opaque cursor returned stale wire error: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("zero-identity opaque cursor leaked secret: %v", err)
	}
}

func TestPackTranscriptItemPageDoesNotMarshalInternalCandidateState(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "incarnation-6", ProjectionVersion: 1}
	result := testWindowCandidateResult(testItemCandidates(1))
	result.Identity = identity
	got, err := packThreadReadItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"Candidates", "Identity", "Exhausted", "incarnation-6"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("public result leaked %q: %s", forbidden, encoded)
		}
	}
}

func TestPackTranscriptItemWindowFiltersAndBoundsBodies(t *testing.T) {
	candidates := testWindowTurnCandidates("turn-1", []appwire.ThreadItem{
		{Type: "agentMessage", ID: "agent", Text: strings.Repeat("a", transcriptWindowDefaultMessageBytes+1), Version: 1},
		{Type: "userMessage", ID: "user", Text: "user", Version: 2},
		{Type: "steering", ID: "user-steering", Text: "visible", Source: "user", Version: 3},
		{Type: "steering", ID: "system-steering", Text: "hidden", Version: 4},
		{Type: "commandExecution", ID: "tool", Output: strings.Repeat("o", transcriptWindowDefaultPreviewBytes+1), Version: 5},
		{Type: "reasoning", ID: "reasoning", Text: "hidden", Version: 6},
	})
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1},
		ItemTypes:  []string{"messages"},
	})

	read, err := packThreadReadWindowItemCandidates(testWindowCandidateResult(candidates), nil, options)
	if err != nil {
		t.Fatalf("pack messages window: %v", err)
	}
	items := flattenTestItems(read.Thread.Turns)
	if got, want := testItemIDs(items), []string{"agent", "user", "user-steering"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("item ids = %v, want %v", got, want)
	}
	if got := len(items[0].Text); got != transcriptWindowDefaultMessageBytes {
		t.Fatalf("bounded agent text bytes = %d, want %d", got, transcriptWindowDefaultMessageBytes)
	}
	if !items[0].Truncated || items[0].TruncatedBytes != transcriptWindowDefaultMessageBytes+1 || items[0].FetchCursor != "fetch-agent" {
		t.Fatalf("bounded agent label = %+v", items[0])
	}
	elision := read.Thread.Turns[0].Elision
	if elision == nil {
		t.Fatal("filtered turn has no aggregate elision")
	}
	wantExcluded := map[string]int{"steering": 1, "commandExecution": 1, "reasoning": 1}
	if !reflect.DeepEqual(elision.ExcludedByType, wantExcluded) {
		t.Fatalf("excluded populations = %v, want %v", elision.ExcludedByType, wantExcluded)
	}
	if elision.TypeExcludedRecovery != appwire.ThreadElisionRecoveryWiderItemTypes {
		t.Fatalf("type recovery = %q", elision.TypeExcludedRecovery)
	}

	options.Params.ItemTypes = []string{"commandExecution"}
	list, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(candidates), nil, options)
	if err != nil {
		t.Fatalf("pack tool window: %v", err)
	}
	toolItems := flattenTestItems(list.Data)
	if got, want := testItemIDs(toolItems), []string{"tool"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tool item ids = %v, want %v", got, want)
	}
	if got := len(toolItems[0].Output); got != transcriptWindowDefaultPreviewBytes {
		t.Fatalf("bounded tool output bytes = %d, want %d", got, transcriptWindowDefaultPreviewBytes)
	}
	if !toolItems[0].Truncated || toolItems[0].TruncatedBytes != transcriptWindowDefaultPreviewBytes+1 || toolItems[0].FetchCursor != "fetch-tool" {
		t.Fatalf("bounded tool label = %+v", toolItems[0])
	}
}

// TestPackTranscriptItemPageOmitsOversizedResolvedAskStamp covers the default
// Manager read: no turn window, so the page takes the item-limit path. A
// 4,000-call stamp is metadata the item-dropping loop cannot shrink, because
// one reply carries it whole, so before the bound the page exceeded the
// Manager cap and the whole read was refused at any item limit.
func TestPackTranscriptItemPageOmitsOversizedResolvedAskStamp(t *testing.T) {
	const callCount = 4000
	const (
		answerTurn   = "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607"
		questionTurn = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	)
	// Real turn and call ids are UUID-width, which is what makes this stamp
	// larger than a whole Manager page. Short ids would understate the page and
	// let the test pass for the wrong reason.
	calls := pendingAskCalls(callCount, questionTurn)
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: "[answers]\nDeploy? = yes",
		Observation: &appwire.SessionObservationMetadata{
			Ref:                    "local:thread",
			TurnID:                 answerTurn,
			AnswerToTurnIDs:        []string{questionTurn},
			ResolvedAskCalls:       calls,
			ResolvedAskLegacyCount: 2,
		},
		Version: 1,
	}
	candidates := testWindowTurnCandidates(answerTurn, []appwire.ThreadItem{reply})
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "stamp-limit", ProjectionVersion: 1}

	result := testWindowCandidateResult(candidates)
	result.Identity = identity
	read, err := packThreadReadItemCandidates(result, nil, 1)
	if err != nil {
		t.Fatalf("pack default read with a %d-call stamp: %v", callCount, err)
	}
	encoded, err := json.Marshal(read)
	if err != nil {
		t.Fatalf("marshal packed page: %v", err)
	}
	if len(encoded) > managerReadMaxJSONBytes {
		t.Fatalf("packed page encoded to %d bytes, Manager cap %d", len(encoded), managerReadMaxJSONBytes)
	}
	items := flattenTestItems(read.Thread.Turns)
	if len(items) != 1 {
		t.Fatalf("served item count = %d, want 1", len(items))
	}
	if items[0].Text != reply.Text {
		t.Fatalf("bounded read rewrote the reply text: %q", items[0].Text)
	}
	if items[0].Observation == nil {
		t.Fatal("bounded read dropped the whole observation")
	}
	if got := items[0].Observation.ResolvedAskCalls; len(got) != 0 {
		t.Fatalf("bounded read served %d stamp calls, want the stamp omitted as a unit", len(got))
	}
	if got, want := items[0].Observation.AnswerToTurnIDs, []string{questionTurn}; !reflect.DeepEqual(got, want) {
		t.Fatalf("bounded read turn links = %v, want %v", got, want)
	}
	if got := items[0].Observation.ResolvedAskLegacyCount; got != 2 {
		t.Fatalf("bounded read legacy count = %d, want 2", got)
	}
	// The canonical item keeps the full stamp: bounding a read must not rewrite
	// the projection every other read serves.
	if got := len(candidates[0].Item.Observation.ResolvedAskCalls); got != callCount {
		t.Fatalf("canonical candidate stamp = %d calls, want %d", got, callCount)
	}
}

// TestPackTranscriptItemPageOmitsSmallStampsBeforeDroppingAnItem covers the
// page the per-item bound cannot see either, one tier below the cap: several
// replies each carry a call list UNDER the 8 KiB per-item limit, and together
// they push the item page past the 1 MiB soft limit. Dropping the oldest item
// would make the reader fetch another page to see content that fits, so the
// lists go first and every item is served.
func TestPackTranscriptItemPageOmitsSmallStampsBeforeDroppingAnItem(t *testing.T) {
	// The page maximum, so the stamps add up as far as the protocol allows.
	const itemCount = appwire.TranscriptItemPageLimit
	// A call list under the per-item limit, repeated per reply. The ids are
	// UUID-width so the size is realistic: 60 calls encodes to roughly 6 KiB,
	// which passes the per-item bound and still adds up across 40 replies.
	calls := pendingAskCalls(60, "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809")
	// Bodies alone stay under the 1 MiB soft limit; 40 of them plus 40 stamps
	// do not. The sizes are chosen so the page crosses the limit only WITH the
	// call lists, which is the state that must not cost the reader an item.
	const bodyLength = 22_500
	items := make([]appwire.ThreadItem, itemCount)
	for i := range items {
		items[i] = appwire.ThreadItem{
			Type: "userMessage",
			ID:   fmt.Sprintf("reply-%02d", i),
			Text: fmt.Sprintf("[answers]\nDeploy? = yes %02d %s", i, strings.Repeat("x", bodyLength)),
			Observation: &appwire.SessionObservationMetadata{
				Ref:              "local:thread",
				TurnID:           "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607",
				AnswerToTurnIDs:  []string{"1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"},
				ResolvedAskCalls: calls,
			},
			Version: 1,
		}
	}
	candidates := testWindowTurnCandidates("0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607", items)
	// The candidates must be big enough to cross the soft limit with their
	// stamps and small enough to fit without them, or this case proves nothing.
	result := testWindowCandidateResult(candidates)
	result.Identity = appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "small-stamps", ProjectionVersion: 1}
	read, err := packThreadReadItemCandidates(result, nil, itemCount)
	if err != nil {
		t.Fatalf("pack item page with %d sub-limit stamps: %v", itemCount, err)
	}
	served := flattenTestItems(read.Thread.Turns)
	if len(served) != itemCount {
		t.Fatalf("served %d items, want all %d: the page fits without its call lists", len(served), itemCount)
	}
	for i := range served {
		if got := len(served[i].Observation.ResolvedAskCalls); got != 0 {
			t.Fatalf("served item %d kept %d stamp calls, want the call lists omitted as a unit", i, got)
		}
		if len(served[i].Observation.AnswerToTurnIDs) == 0 {
			t.Fatalf("served item %d lost its turn links", i)
		}
		if served[i].Text != items[i].Text {
			t.Fatalf("served item %d text = %q, want %q", i, served[i].Text, items[i].Text)
		}
	}
	// The canonical items keep their full stamps.
	if got := len(candidates[0].Item.Observation.ResolvedAskCalls); got != len(calls) {
		t.Fatalf("canonical candidate stamp = %d calls, want %d", got, len(calls))
	}
}

// TestPackTranscriptItemPageKeepsCallListsUnderBudget is the other half of the
// bound: a page that fits keeps its call pairs exactly. Every stripping rule
// here is size-triggered, and the projection and cache tests bypass this packer,
// so without this case an ordinary read that quietly dropped a small call list
// would pass every test in the tree.
func TestPackTranscriptItemPageKeepsCallListsUnderBudget(t *testing.T) {
	calls := []appwire.PendingAskCall{
		{TurnID: "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809", CallID: "2b3c4d5e-6f70-4182-a3b4-000000000001"},
		{TurnID: "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809", CallID: "2b3c4d5e-6f70-4182-a3b4-000000000002"},
	}
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: "[answers]\nDeploy? = yes",
		Observation: &appwire.SessionObservationMetadata{
			Ref:                    "local:thread",
			TurnID:                 "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607",
			AnswerToTurnIDs:        []string{"1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"},
			ResolvedAskCalls:       calls,
			ResolvedAskLegacyCount: 1,
		},
		Version: 1,
	}
	candidates := testWindowTurnCandidates("0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607", []appwire.ThreadItem{reply})
	result := testWindowCandidateResult(candidates)
	result.Identity = appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "under-budget", ProjectionVersion: 1}
	read, err := packThreadReadItemCandidates(result, nil, 1)
	if err != nil {
		t.Fatalf("pack under-budget item page: %v", err)
	}
	served := flattenTestItems(read.Thread.Turns)
	if len(served) != 1 {
		t.Fatalf("served item count = %d, want 1", len(served))
	}
	observation := served[0].Observation
	if observation == nil {
		t.Fatal("under-budget read dropped the whole observation")
	}
	if !reflect.DeepEqual(observation.ResolvedAskCalls, calls) {
		t.Fatalf("under-budget read call pairs = %+v, want the exact captured pairs %+v", observation.ResolvedAskCalls, calls)
	}
	if observation.ResolvedAskLegacyCount != 1 {
		t.Fatalf("under-budget read legacy count = %d, want 1", observation.ResolvedAskLegacyCount)
	}
}

// TestFitManagerReadUnderCapDropsStampAtThePageCap covers the case the
// per-item bound cannot see: a reply that is itself almost the whole Manager
// cap, plus a stamp small enough to pass the per-item check. The page fits the
// content soft limit and still busts the cap once the envelope is added, so the
// read must rebuild with the call list off rather than return nothing at all.
//
// The measurement is taken on the completed SessionOperationResponse, because
// that object - not the intermediate ThreadReadResponse - is what
// managerReadWithinCap enforces.
func TestFitManagerReadUnderCapDropsStampAtThePageCap(t *testing.T) {
	const (
		answerTurn   = "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607"
		questionTurn = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	)
	// 80 calls at UUID width is roughly 7.7 KiB of stamp: under the per-item
	// limit, and enough to push an otherwise near-cap reply over the top.
	calls := pendingAskCalls(80, questionTurn)
	stampBytes, err := json.Marshal(calls)
	if err != nil {
		t.Fatalf("marshal stamp: %v", err)
	}
	if len(stampBytes) > transcriptReadStampLimitBytes {
		t.Fatalf("fixture stamp = %d bytes, want under the per-item limit %d", len(stampBytes), transcriptReadStampLimitBytes)
	}
	// Size the reply so the completed response exceeds the cap WITH the stamp
	// and fits once the stamp is dropped.
	const envelopeMargin = 4096
	textBytes := managerReadMaxJSONBytes - len(stampBytes)/2 - envelopeMargin
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: strings.Repeat("pasted ", textBytes/7+1)[:textBytes],
		Observation: &appwire.SessionObservationMetadata{
			Ref:                    "local:thread",
			TurnID:                 answerTurn,
			AnswerToTurnIDs:        []string{questionTurn},
			ResolvedAskCalls:       calls,
			ResolvedAskLegacyCount: 1,
		},
		Version: 1,
	}
	// A Manager transcript read arrives as Turns, not Read: Invoke rejects
	// Read.IncludeTurns (appwire/session_tools.go), so a Read-shaped fixture
	// would exercise a response the RPC cannot produce.
	cursor := "next-page"
	response := appwire.SessionOperationResponse{
		Turns: &appwire.ThreadHistoryTurnsListResponse{
			Data:       []appwire.Turn{{ID: answerTurn, Items: []appwire.ThreadItem{reply}}},
			NextCursor: cursor,
		},
	}
	before, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal near-cap response: %v", err)
	}
	if len(before) <= managerReadMaxJSONBytes {
		t.Fatalf("fixture response = %d bytes, want over the Manager cap %d before the fallback", len(before), managerReadMaxJSONBytes)
	}
	fit, fitErr := managerReadFitUnderCap(response)
	if fitErr != nil {
		t.Fatalf("fitted response refused: %v", fitErr)
	}
	after, err := json.Marshal(fit)
	if err != nil {
		t.Fatalf("marshal fitted response: %v", err)
	}
	if len(after) > managerReadMaxJSONBytes {
		t.Fatalf("fitted response = %d bytes, Manager cap %d", len(after), managerReadMaxJSONBytes)
	}
	if err := managerReadWithinCap(fit); err != nil {
		t.Fatalf("fitted response refused by the cap check: %v", err)
	}
	if fit.Turns == nil {
		t.Fatal("fallback dropped the turns page")
	}
	if fit.Turns.NextCursor != cursor {
		t.Fatalf("fallback dropped the paging cursor: %q", fit.Turns.NextCursor)
	}
	items := flattenTestItems(fit.Turns.Data)
	if len(items) != 1 {
		t.Fatalf("served item count = %d, want 1", len(items))
	}
	if items[0].Text != reply.Text {
		t.Fatalf("fallback must keep the reply text, got %d of %d bytes", len(items[0].Text), len(reply.Text))
	}
	if items[0].Observation == nil {
		t.Fatal("fallback dropped the whole observation")
	}
	if got := len(items[0].Observation.ResolvedAskCalls); got != 0 {
		t.Fatalf("served %d stamp calls, want the call list dropped for the cap", got)
	}
	if got, want := items[0].Observation.AnswerToTurnIDs, []string{questionTurn}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fallback turn links = %v, want %v", got, want)
	}
	if got := items[0].Observation.ResolvedAskLegacyCount; got != 1 {
		t.Fatalf("fallback legacy count = %d, want 1", got)
	}
	// The input response keeps its full stamp: fitting a read must not rewrite
	// the projection every other read serves.
	if got := len(response.Turns.Data[0].Items[0].Observation.ResolvedAskCalls); got != len(calls) {
		t.Fatalf("input response stamp = %d calls, want %d", got, len(calls))
	}
}

// TestPackTranscriptWindowDropsStampBeforeTheReply covers a turn whose budget
// overflow comes from optional metadata rather than from the reply. A stamp
// passes the per-item bound and still pushes the turn over its window budget;
// body trimming cannot shrink it, so eliding bodies first would demand a fetch
// for the reader's own message while keeping a call list nobody asked for.
func TestPackTranscriptWindowDropsStampBeforeTheReply(t *testing.T) {
	const (
		turnID     = "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607"
		questionID = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	)
	calls := pendingAskCalls(80, questionID)
	stampBytes, err := json.Marshal(calls)
	if err != nil {
		t.Fatalf("marshal stamp: %v", err)
	}
	if len(stampBytes) > transcriptReadStampLimitBytes {
		t.Fatalf("fixture stamp = %d bytes, want under the per-item limit %d", len(stampBytes), transcriptReadStampLimitBytes)
	}
	// A 12 KiB reply fits a 16 KiB budget; the stamp is what overflows it.
	text := strings.Repeat("pasted ", 12<<10/7+1)[:12<<10]
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: text,
		Observation: &appwire.SessionObservationMetadata{
			Ref:                    "local:thread",
			TurnID:                 turnID,
			AnswerToTurnIDs:        []string{questionID},
			ResolvedAskCalls:       calls,
			ResolvedAskLegacyCount: 2,
		},
		Version: 1,
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: turnID},
		WindowBudgetBytes: 16 << 10,
		MessageBytes:      16 << 10,
	})
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates(turnID, []appwire.ThreadItem{reply})), nil, options)
	if err != nil {
		t.Fatalf("pack turn-window read: %v", err)
	}
	items := flattenTestItems(got.Data)
	if len(items) != 1 {
		t.Fatalf("served item count = %d, want 1", len(items))
	}
	if items[0].Text != text {
		t.Fatalf("the reply was elided for %d of %d bytes: metadata displaced the body", len(items[0].Text), len(text))
	}
	if items[0].Truncated {
		t.Fatal("the reply was marked truncated though dropping the stamp would have fit it")
	}
	if items[0].Observation == nil {
		t.Fatal("bounded turn dropped the whole observation")
	}
	if got := len(items[0].Observation.ResolvedAskCalls); got != 0 {
		t.Fatalf("served %d stamp calls, want the call list dropped as a unit", got)
	}
	if got, want := items[0].Observation.AnswerToTurnIDs, []string{questionID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("turn links = %v, want %v", got, want)
	}
	if got := items[0].Observation.ResolvedAskLegacyCount; got != 2 {
		t.Fatalf("legacy count = %d, want 2", got)
	}
}

// TestPackTranscriptWindowFitsBodiesAgainstTheStampFreeTurn covers the case
// where dropping the stamp alone is not enough: a turn still over budget
// without its call list. The body loop must then measure the stamp-free turn,
// or it charges the reply for metadata that is no longer going to be served
// and elides text that would otherwise fit beside the later message.
func TestPackTranscriptWindowFitsBodiesAgainstTheStampFreeTurn(t *testing.T) {
	const (
		turnID     = "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607"
		questionID = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	)
	calls := pendingAskCalls(80, questionID)
	replyText := strings.Repeat("pasted ", 10<<10/7+1)[:10<<10]
	laterText := strings.Repeat("later ", 7<<10/6+1)[:7<<10]
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: replyText,
		Observation: &appwire.SessionObservationMetadata{
			Ref:                    "local:thread",
			TurnID:                 turnID,
			AnswerToTurnIDs:        []string{questionID},
			ResolvedAskCalls:       calls,
			ResolvedAskLegacyCount: 0,
		},
		Version: 1,
	}
	later := appwire.ThreadItem{Type: "agentMessage", ID: "later", Text: laterText, Version: 2}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: turnID},
		WindowBudgetBytes: 16 << 10,
		MessageBytes:      16 << 10,
	})
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates(turnID, []appwire.ThreadItem{reply, later})), nil, options)
	if err != nil {
		t.Fatalf("pack turn-window read: %v", err)
	}
	items := flattenTestItems(got.Data)
	if len(items) != 2 {
		t.Fatalf("served item count = %d, want 2", len(items))
	}
	// The reply fits once the stamp is gone, so it must arrive whole.
	if items[0].Text != replyText {
		t.Fatalf("reply elided to %d of %d bytes: the body loop measured the stamped turn", len(items[0].Text), len(replyText))
	}
	if got := len(items[0].Observation.ResolvedAskCalls); got != 0 {
		t.Fatalf("served %d stamp calls, want the call list dropped as a unit", got)
	}
	if got, want := items[0].Observation.AnswerToTurnIDs, []string{questionID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("turn links = %v, want %v", got, want)
	}
}

// TestPackTranscriptWindowOmitStampsBeforeWithholdingATurn covers the page
// budget rather than the turn budget: each turn fits on its own, the combined
// window does not, and the only thing over the line is one turn's optional
// call list. Withholding the older turn would send the reader to a
// continuation for a message that fits once the list is gone.
func TestPackTranscriptWindowOmitStampsBeforeWithholdingATurn(t *testing.T) {
	const (
		olderTurn  = "0f1c2b3a-4d5e-4f60-8a91-b2c3d4e5f607"
		answerTurn = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	)
	calls := pendingAskCalls(80, answerTurn)
	olderText := strings.Repeat("older ", 5<<10/6+1)[:5<<10]
	replyText := strings.Repeat("pasted ", 7<<10/7+1)[:7<<10]
	older := appwire.ThreadItem{Type: "userMessage", ID: "older", Text: olderText, Version: 1}
	reply := appwire.ThreadItem{
		Type: "userMessage",
		ID:   "answer",
		Text: replyText,
		Observation: &appwire.SessionObservationMetadata{
			Ref:              "local:thread",
			TurnID:           answerTurn,
			AnswerToTurnIDs:  []string{answerTurn},
			ResolvedAskCalls: calls,
		},
		Version: 2,
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 2},
		WindowBudgetBytes: 16 << 10,
		MessageBytes:      16 << 10,
	})
	olderCandidates := testWindowTurnCandidates(olderTurn, []appwire.ThreadItem{older})
	replyCandidates := testWindowTurnCandidates(answerTurn, []appwire.ThreadItem{reply})
	renumberCandidates(replyCandidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: 1, Item: uint32(i)}
	})
	candidates := testWindowCandidateResult(append(olderCandidates, replyCandidates...))
	got, err := packThreadTurnsWindowItemCandidates(candidates, nil, options)
	if err != nil {
		t.Fatalf("pack two-turn window: %v", err)
	}
	// Both turns are served: neither message was withheld for a call list.
	if len(got.Data) != 2 {
		t.Fatalf("served turns = %d, want 2", len(got.Data))
	}
	if ids := testItemIDs(flattenTestItems(got.Data)); !reflect.DeepEqual(ids, []string{"older", "answer"}) {
		t.Fatalf("served items = %v, want both messages", ids)
	}
	items := flattenTestItems(got.Data)
	if items[0].Text != olderText {
		t.Fatalf("older message cut to %d of %d bytes", len(items[0].Text), len(olderText))
	}
	if items[1].Text != replyText {
		t.Fatalf("reply cut to %d of %d bytes", len(items[1].Text), len(replyText))
	}
	if got := len(items[1].Observation.ResolvedAskCalls); got != 0 {
		t.Fatalf("served %d stamp calls, want the list omitted to keep both turns", got)
	}
}

// TestPackTranscriptWindowStrippedPageRespectsItsFollowUps constructs the three
// sizes the page-level strip branch has to reconcile. With the call lists the
// page is over its window budget, so the branch is reached. Without them it
// fits that budget. Its recovery follow-ups echo the request once per
// cursor-bearing turn, and with a long ref those alone carry the envelope past
// the 256 KiB response cap. The budget is a content measure and does not see
// them, so returning the stripped page on the budget test hands the Manager a
// page the final cap refuses - with the call lists already gone, and without
// ever trying the smaller window that would have fitted.
//
// The ref is the lever precisely because it is echoed by each follow-up and by
// nothing in the page content, so the three sizes can be chosen independently.
func TestPackTranscriptWindowStrippedPageRespectsItsFollowUps(t *testing.T) {
	const (
		turnCount = 2
		itemCount = 11
		itemBytes = 10000
		callCount = 60
	)
	bookkeeping := strings.Repeat("r", 30000)
	var candidates []appitempaging.TranscriptItemCandidate
	for t := range turnCount {
		turnID := fmt.Sprintf("turn-%02d", t)
		calls := make([]appwire.PendingAskCall, callCount)
		for i := range calls {
			calls[i] = appwire.PendingAskCall{TurnID: turnID, CallID: fmt.Sprintf("2b3c4d5e-6f70-4182-%04d%04x", t, i)}
		}
		items := make([]appwire.ThreadItem, itemCount)
		for j := range items {
			items[j] = appwire.ThreadItem{
				Type: "agentMessage",
				ID:   fmt.Sprintf("%s-i%02d", turnID, j),
				Text: strings.Repeat("b", itemBytes),
				Observation: &appwire.SessionObservationMetadata{
					Ref:              "local:thread",
					TurnID:           turnID,
					AnswerToTurnIDs:  []string{turnID},
					ResolvedAskCalls: calls,
				},
				Version: uint64(j + 1),
			}
		}
		turn := appwire.Turn{ID: turnID, Status: appwire.TurnStatusCompleted}
		for j := range items {
			position := appwire.ThreadItemPosition{Entry: uint64(t), Item: uint32(j)}
			items[j].Position = &position
			items[j].Status = appwire.TurnStatusCompleted
			items[j].TranscriptKey = "key-" + items[j].ID
			candidates = append(candidates, appitempaging.TranscriptItemCandidate{TurnID: turnID, Turn: turn, Item: items[j], Position: position})
		}
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: turnCount},
		WindowBudgetBytes: transcriptWindowMaximumContentBudget,
		MessageBytes:      itemBytes * 2,
	})
	configureTranscriptWindowResponseFit(&options, appwire.ThreadTurnsListParams{Ref: bookkeeping, ItemLimit: appwire.TranscriptItemPageLimit})
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(candidates), nil, options)
	if err != nil {
		t.Fatalf("pack over-budget window: %v", err)
	}
	versioned := appwire.HistoryTurnsResponse(got)
	served, err := json.Marshal(appwire.SessionOperationResponse{
		Turns:     &versioned,
		FollowUps: transcriptReadFollowUps(appwire.ThreadTurnsListParams{Ref: bookkeeping}, got),
	})
	if err != nil {
		t.Fatalf("marshal served page: %v", err)
	}
	if len(served) > managerReadMaxJSONBytes {
		t.Fatalf("served page = %d bytes, Manager cap %d: the Manager gets no page at all", len(served), managerReadMaxJSONBytes)
	}
	// Bodies survive what is served; only optional metadata or whole withheld
	// turns may go.
	for _, turn := range got.Data {
		for _, item := range turn.Items {
			if len(item.Text) != itemBytes {
				t.Fatalf("served item %s at %d of %d bytes: the body was elided, not the metadata", item.ID, len(item.Text), itemBytes)
			}
		}
	}
	// Whatever was withheld stays recoverable.
	if got.Window != nil && got.Window.WithheldTurns > 0 && got.Window.ContinuationCursor == "" {
		t.Fatal("withheld turns without a continuation cursor: the reader cannot recover")
	}
}

func TestPackTranscriptItemWindowCapsFiftyItemTurnInOrder(t *testing.T) {
	items := make([]appwire.ThreadItem, 50)
	for i := range items {
		items[i] = appwire.ThreadItem{Type: "agentMessage", ID: fmt.Sprintf("item-%02d", i), Text: "x", Version: uint64(i + 1)}
	}
	var continuations []transcriptWindowContinuation
	options := testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-50"}})
	options.MintContinuationCursor = captureContinuationCursor(t, &continuations, "continue-turn-50")
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-50", items)), nil, options)
	if err != nil {
		t.Fatalf("pack 50-item turn: %v", err)
	}
	wantIDs := make([]string, transcriptWindowDefaultItemLimit)
	for i := range wantIDs {
		wantIDs[i] = fmt.Sprintf("item-%02d", i)
	}
	if ids := testItemIDs(flattenTestItems(got.Data)); !reflect.DeepEqual(ids, wantIDs) {
		t.Fatalf("served item ids = %v, want %v", ids, wantIDs)
	}
	elision := got.Data[0].Elision
	if elision == nil || elision.CapWithheld != 40 || elision.ContinuationCursor != "continue-turn-50" || elision.CapWithheldRecovery != appwire.ThreadElisionRecoveryContinuation {
		t.Fatalf("cap elision = %+v", elision)
	}
	if len(continuations) != 1 || continuations[0].Direction != transcriptWindowContinuationForward || continuations[0].TurnID != "turn-50" || continuations[0].Position != (appwire.ThreadItemPosition{Entry: 10}) {
		t.Fatalf("continuations = %+v, want first withheld item", continuations)
	}
}

func TestPackTranscriptItemWindowGroupsInterleavedLogicalTurn(t *testing.T) {
	turnA := testWindowTurnCandidates("turn-a", []appwire.ThreadItem{
		{Type: "agentMessage", ID: "a-1", Text: "first", Version: 1},
		{Type: "agentMessage", ID: "a-2", Text: "second", Version: 1},
	})
	turnB := testWindowTurnCandidates("turn-b", []appwire.ThreadItem{
		{Type: "agentMessage", ID: "b-1", Text: "middle", Version: 1},
	})
	candidates := []appitempaging.TranscriptItemCandidate{turnA[0], turnB[0], turnA[1]}
	renumberCandidates(candidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(i)}
	})
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-a", "turn-b"}
	options := testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 2}})
	options.ItemLimit = 1

	got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack interleaved logical turn: %v", err)
	}
	if len(got.Data) != 2 || got.Data[0].ID != "turn-a" || got.Data[1].ID != "turn-b" {
		t.Fatalf("packed logical turns = %+v, want turn-a then turn-b once each", got.Data)
	}
	if ids := testItemIDs(got.Data[0].Items); !reflect.DeepEqual(ids, []string{"a-1"}) {
		t.Fatalf("turn-a item ids = %v, want first capped item", ids)
	}
	if elision := got.Data[0].Elision; elision == nil || elision.CapWithheld != 1 || elision.ContinuationCursor == "" {
		t.Fatalf("turn-a elision = %+v, want one withheld item and continuation", elision)
	}
	if got.Window == nil || got.Window.ServedTurns != 2 {
		t.Fatalf("window metadata = %+v, want two served logical turns", got.Window)
	}
}

func TestTranscriptWindowContinuationKeepsInterleavedCapWithinLogicalTurn(t *testing.T) {
	turnA := testWindowTurnCandidates("turn-a", []appwire.ThreadItem{
		{Type: "agentMessage", ID: "a-1", Text: "first", Version: 1},
		{Type: "agentMessage", ID: "a-2", Text: "second", Version: 1},
		{Type: "agentMessage", ID: "a-3", Text: "third", Version: 1},
	})
	turnB := testWindowTurnCandidates("turn-b", []appwire.ThreadItem{
		{Type: "agentMessage", ID: "b-1", Text: "middle", Version: 1},
	})
	candidates := []appitempaging.TranscriptItemCandidate{turnA[0], turnA[1], turnB[0], turnA[2]}
	renumberCandidates(candidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(i)}
	})
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-a", "turn-b"}
	params := appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 2}}
	options := transcriptWindowOptionsFor(
		result, params, 1, transcriptWindowAppliedByServingDaemon,
		appitempaging.FetchCursorOriginServingDaemon,
	)

	initial, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack initial interleaved window: %v", err)
	}
	if got, want := testItemIDs(flattenTestItems(initial.Data)), []string{"a-1", "b-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initial item ids = %v, want %v", got, want)
	}
	cursor := initial.Data[0].Elision.ContinuationCursor
	identity := transcriptWindowCursorIdentity(result.Identity, params, 1)
	decoded, err := appitempaging.DecodeWindowCursor(cursor, identity, appitempaging.WindowCursorDirectionForward)
	if err != nil {
		t.Fatalf("decode interleaved cap continuation: %v", err)
	}
	if decoded.AnchorTurnID != "turn-a" || decoded.Position != turnA[1].Position || decoded.ItemVersion != turnA[1].Item.Version || decoded.EmptyRangeDigest != "" {
		t.Fatalf("forward continuation proof = %+v, want first withheld turn-a item", decoded)
	}
	var continuedIDs []string
	for cursor != "" {
		continued, err := spendTranscriptWindowCursor(result, params, 1, cursor)
		if err != nil {
			t.Fatalf("spend interleaved cap continuation: %v", err)
		}
		page, err := packThreadTurnsWindowItemCandidates(continued, nil, transcriptWindowOptionsFor(
			continued, params, 1, transcriptWindowAppliedByServingDaemon,
			appitempaging.FetchCursorOriginServingDaemon,
		))
		if err != nil {
			t.Fatalf("pack interleaved cap continuation: %v", err)
		}
		if len(page.Data) != 1 || page.Data[0].ID != "turn-a" {
			t.Fatalf("continued logical turns = %+v, want only turn-a", page.Data)
		}
		continuedIDs = append(continuedIDs, testItemIDs(page.Data[0].Items)...)
		cursor = ""
		if page.Data[0].Elision != nil {
			cursor = page.Data[0].Elision.ContinuationCursor
		}
	}
	if want := []string{"a-2", "a-3"}; !reflect.DeepEqual(continuedIDs, want) {
		t.Fatalf("continued item ids = %v, want %v without replaying turn-b", continuedIDs, want)
	}
}

func TestTranscriptWindowBackwardContinuationKeepsInterleavedLogicalTurn(t *testing.T) {
	turnA := testWindowTurnCandidates("turn-a", []appwire.ThreadItem{
		{Type: "reasoning", ID: "a-1", Text: strings.Repeat("a", 6_000), Version: 1},
		{Type: "reasoning", ID: "a-2", Text: strings.Repeat("b", 6_000), Version: 1},
	})
	turnC := testWindowTurnCandidates("turn-c", []appwire.ThreadItem{
		{Type: "reasoning", ID: "c-1", Text: strings.Repeat("c", 10_000), Version: 1},
	})
	candidates := []appitempaging.TranscriptItemCandidate{turnA[0], turnC[0], turnA[1]}
	renumberCandidates(candidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(i)}
	})
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-a", "turn-b", "turn-c"}
	result.TurnShells = []appwire.Turn{
		{ID: "turn-a", Status: appwire.TurnStatusCompleted},
		{ID: "turn-b", Status: appwire.TurnStatusCompleted},
		{ID: "turn-c", Status: appwire.TurnStatusCompleted},
	}
	params := appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 3}, WindowBudgetBytes: 1,
	}
	options := transcriptWindowOptionsFor(
		result, params, transcriptWindowDefaultItemLimit, transcriptWindowAppliedByServingDaemon,
		appitempaging.FetchCursorOriginServingDaemon,
	)

	initial, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack interleaved budget window: %v", err)
	}
	if got, want := testItemIDs(flattenTestItems(initial.Data)), []string{"c-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initial item ids = %v, want %v", got, want)
	}
	if initial.Window == nil || initial.Window.ContinuationCursor == "" {
		t.Fatalf("initial window = %+v, want backward continuation", initial.Window)
	}
	identity := transcriptWindowCursorIdentity(result.Identity, params, transcriptWindowDefaultItemLimit)
	decoded, err := appitempaging.DecodeWindowCursor(initial.Window.ContinuationCursor, identity, appitempaging.WindowCursorDirectionBackward)
	if err != nil {
		t.Fatalf("decode interleaved budget continuation: %v", err)
	}
	if decoded.ResumeWindow == nil || decoded.ResumeWindow.Before == nil || decoded.ResumeWindow.Before.TurnID != "turn-b" {
		t.Fatalf("resume window = %+v, want before empty turn-b", decoded.ResumeWindow)
	}
	if decoded.AnchorTurnID != "turn-c" || decoded.Position != candidates[1].Position || decoded.ItemVersion != candidates[1].Item.Version || decoded.EmptyRangeDigest != "" {
		t.Fatalf("backward continuation proof = %+v, want positioned turn-c anchor", decoded)
	}
	continued, err := spendTranscriptWindowCursor(result, params, transcriptWindowDefaultItemLimit, initial.Window.ContinuationCursor)
	if err != nil {
		t.Fatalf("spend interleaved budget continuation: %v", err)
	}
	continuedIDs := testCandidateIDs(continued.Candidates.Candidates)
	if want := []string{"a-1", "a-2"}; !reflect.DeepEqual(continuedIDs, want) {
		t.Fatalf("continued item ids = %v, want complete logical turn %v", continuedIDs, want)
	}
	if !reflect.DeepEqual(continued.TurnIDs, []string{"turn-a", "turn-b"}) {
		t.Fatalf("continued turn ids = %v, want turn-a plus empty turn-b", continued.TurnIDs)
	}
}

func TestTranscriptWindowForwardContinuationExcludesInterleavedServedTurn(t *testing.T) {
	candidates := testInterleavedLogicalTurnCandidates()
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-a", "turn-b"}
	params := appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Since: "turn-before-a", Limit: 2}, WindowBudgetBytes: 1,
	}
	options := transcriptWindowOptionsFor(
		result, params, transcriptWindowDefaultItemLimit, transcriptWindowAppliedByServingDaemon,
		appitempaging.FetchCursorOriginServingDaemon,
	)

	initial, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack interleaved forward budget window: %v", err)
	}
	if got, want := testItemIDs(flattenTestItems(initial.Data)), []string{"a-1", "a-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initial item ids = %v, want %v", got, want)
	}
	if initial.Window == nil || initial.Window.ContinuationCursor == "" {
		t.Fatalf("initial window = %+v, want forward continuation", initial.Window)
	}
	continued, err := spendTranscriptWindowCursor(result, params, transcriptWindowDefaultItemLimit, initial.Window.ContinuationCursor)
	if err != nil {
		t.Fatalf("spend interleaved forward continuation: %v", err)
	}
	continuedIDs := testCandidateIDs(continued.Candidates.Candidates)
	if want := []string{"b-1"}; !reflect.DeepEqual(continuedIDs, want) {
		t.Fatalf("continued item ids = %v, want withheld logical turn %v", continuedIDs, want)
	}
	if !reflect.DeepEqual(continued.TurnIDs, []string{"turn-b"}) {
		t.Fatalf("continued turn ids = %v, want turn-b", continued.TurnIDs)
	}
}

func testInterleavedLogicalTurnCandidates() []appitempaging.TranscriptItemCandidate {
	turnA := testWindowTurnCandidates("turn-a", []appwire.ThreadItem{
		{Type: "reasoning", ID: "a-1", Text: strings.Repeat("a", 6_000), Version: 1},
		{Type: "reasoning", ID: "a-2", Text: strings.Repeat("b", 6_000), Version: 1},
	})
	turnB := testWindowTurnCandidates("turn-b", []appwire.ThreadItem{
		{Type: "reasoning", ID: "b-1", Text: strings.Repeat("c", 10_000), Version: 1},
	})
	candidates := []appitempaging.TranscriptItemCandidate{turnA[0], turnB[0], turnA[1]}
	renumberCandidates(candidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(i)}
	})
	return candidates
}

func TestPackTranscriptItemWindowRequiresTurnWindow(t *testing.T) {
	_, err := packThreadTurnsWindowItemCandidates(
		testWindowCandidateResult(testWindowTurnCandidates("turn-1", []appwire.ThreadItem{{Type: "agentMessage", ID: "item-1", Text: "x", Version: 1}})),
		nil,
		testWindowPackOptions(appwire.ThreadWindowParams{}),
	)
	assertInvalidItemResponseError(t, err)
}

func TestPackTranscriptItemWindowSharesCursorLineLimitAcrossTruncationAndElision(t *testing.T) {
	items := make([]appwire.ThreadItem, 0, 12)
	for i := range 11 {
		items = append(items, appwire.ThreadItem{Type: "agentMessage", ID: fmt.Sprintf("message-%02d", i), Text: "truncate", Version: uint64(i + 1)})
	}
	items = append(items, appwire.ThreadItem{Type: "reasoning", ID: "elided-beyond-limit", Text: strings.Repeat("s", transcriptWindowBudgetFloorBytes*2), Version: 12})
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: "turn-k"},
		MessageBytes:      4,
		WindowBudgetBytes: 1,
	})
	options.ItemLimit = appwire.TranscriptItemPageLimit
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-k", items)), nil, options)
	if err != nil {
		t.Fatalf("pack cursor-bound turn: %v", err)
	}
	served := flattenTestItems(got.Data)
	if got, want := len(served), 11; got != want {
		t.Fatalf("served lines = %d, want %d", got, want)
	}
	cursorLines := 0
	for _, item := range served {
		if item.FetchCursor != "" {
			cursorLines++
		}
	}
	if cursorLines != transcriptWindowCursorLineLimit {
		t.Fatalf("cursor-bearing lines = %d, want %d", cursorLines, transcriptWindowCursorLineLimit)
	}
	if got := served[len(served)-1]; got.ID != "message-10" || !got.Truncated || got.FetchCursor != "" {
		t.Fatalf("labeled cursorless truncation line = %+v", got)
	}
	elision := got.Data[0].Elision
	if elision == nil || elision.TruncatedBeyondCursorLimit != 1 || elision.TruncatedBeyondCursorLimitRecovery != appwire.ThreadElisionRecoveryWiderByteBound || elision.ElidedBeyondCursorLimit != 1 || elision.ElidedBeyondCursorLimitRecovery != appwire.ThreadElisionRecoveryContinuation {
		t.Fatalf("cursor overflow elision = %+v", elision)
	}
}

func TestPackTranscriptItemWindowWithholdsTheSuffixAfterCursorElision(t *testing.T) {
	items := make([]appwire.ThreadItem, 0, 12)
	for i := range 10 {
		items = append(items, appwire.ThreadItem{Type: "agentMessage", ID: fmt.Sprintf("message-%02d", i), Text: "truncate", Version: uint64(i + 1)})
	}
	items = append(items,
		appwire.ThreadItem{Type: "reasoning", ID: "elided-beyond-limit", Text: strings.Repeat("s", transcriptWindowBudgetFloorBytes*2), Version: 11},
		appwire.ThreadItem{Type: "agentMessage", ID: "after-elision", Text: "small", Version: 12},
	)
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: "turn-k"},
		MessageBytes:      4,
		WindowBudgetBytes: 1,
	})
	options.ItemLimit = appwire.TranscriptItemPageLimit
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-k", items)), nil, options)
	if err != nil {
		t.Fatalf("pack cursor-bound turn: %v", err)
	}
	for _, item := range flattenTestItems(got.Data) {
		if item.ID == "after-elision" {
			t.Fatal("a page served an item after the position its continuation resumes at, so the next page replays it")
		}
	}
	elision := got.Data[0].Elision
	if elision == nil || elision.ElidedBeyondCursorLimit != 2 || elision.ContinuationCursor == "" {
		t.Fatalf("cursor overflow elision = %+v, want the elided item and its suffix withheld with a continuation", elision)
	}
}

func TestPackTranscriptItemWindowRecoversCapWithheldItemsByReread(t *testing.T) {
	tests := []struct {
		name            string
		turnID          string
		items           []appwire.ThreadItem
		itemTypes       []string
		wantCapWithheld int
	}{
		{
			name:   "in-flight message withheld",
			turnID: "turn-live",
			items: []appwire.ThreadItem{
				{Type: "agentMessage", ID: "settled", Text: "settled", Version: 1},
				{Type: "agentMessage", ID: "streaming", Text: "streaming"},
			},
			itemTypes:       []string{"messages"},
			wantCapWithheld: 1,
		},
		{
			name:   "running tool with queued message withheld",
			turnID: "turn-batch",
			items: []appwire.ThreadItem{
				{Type: "agentMessage", ID: "settled", Text: "settled", Version: 1},
				{Type: "commandExecution", ID: "running", Text: "running"},
				{Type: "agentMessage", ID: "queued", Text: "queued", Version: 3},
			},
			itemTypes:       []string{"messages", "commandExecution"},
			wantCapWithheld: 2,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := testWindowPackOptions(appwire.ThreadWindowParams{
				TurnWindow: &appwire.ThreadTurnWindow{Turn: test.turnID},
				ItemTypes:  test.itemTypes,
			})
			options.ItemLimit = 1

			got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates(test.turnID, test.items)), nil, options)
			if err != nil {
				t.Fatalf("cap-withheld item: %v", err)
			}
			if len(got.Data) != 1 || len(got.Data[0].Items) != 1 || got.Data[0].Items[0].ID != "settled" {
				t.Fatalf("cap-withheld page = %+v, want the settled item only", got.Data)
			}
			elision := got.Data[0].Elision
			if elision == nil || elision.CapWithheld != test.wantCapWithheld {
				t.Fatalf("cap-withheld elision = %+v, want %d withheld items", elision, test.wantCapWithheld)
			}
			if elision.CapWithheldRecovery != appwire.ThreadElisionRecoveryRereadSettled || elision.ContinuationCursor != "" {
				t.Fatalf("recovery = %q cursor = %q, want reread-after-settle without a continuation",
					elision.CapWithheldRecovery, elision.ContinuationCursor)
			}
		})
	}
}

func TestPackTranscriptItemWindowRecoversWithheldInFlightItemByReread(t *testing.T) {
	items := []appwire.ThreadItem{
		{Type: "agentMessage", ID: "settled", Text: "settled", Version: 1},
		{Type: "agentMessage", ID: "streaming", Text: "streaming"},
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-live"},
		ItemTypes:  []string{"messages"},
	})
	options.ItemLimit = 1

	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-live", items)), nil, options)
	if err != nil {
		t.Fatalf("cap-withheld in-flight item: %v", err)
	}
	if len(got.Data) != 1 || len(got.Data[0].Items) != 1 || got.Data[0].Items[0].ID != "settled" {
		t.Fatalf("cap-withheld page = %+v, want the settled item only", got.Data)
	}
	elision := got.Data[0].Elision
	if elision == nil || elision.CapWithheld != 1 {
		t.Fatalf("cap-withheld elision = %+v", elision)
	}
	if elision.CapWithheldRecovery != appwire.ThreadElisionRecoveryRereadSettled || elision.ContinuationCursor != "" {
		t.Fatalf("in-flight recovery = %+v, want the settled reread without a cursor", elision)
	}
}

func TestPackTranscriptItemWindowKeepsRereadRecoveryWhenAWithheldToolRuns(t *testing.T) {
	items := []appwire.ThreadItem{
		{Type: "agentMessage", ID: "settled", Text: "settled", Version: 1},
		{Type: "commandExecution", ID: "running", Text: "running"},
		{Type: "agentMessage", ID: "queued", Text: "queued", Version: 3},
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-batch"},
		ItemTypes:  []string{"messages", "commandExecution"},
	})
	options.ItemLimit = 1

	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-batch", items)), nil, options)
	if err != nil {
		t.Fatalf("cap-withheld tool suffix: %v", err)
	}
	if len(got.Data) != 1 || len(got.Data[0].Items) != 1 || got.Data[0].Items[0].ID != "settled" {
		t.Fatalf("cap-withheld page = %+v, want the settled item only", got.Data)
	}
	elision := got.Data[0].Elision
	if elision == nil || elision.CapWithheld != 2 {
		t.Fatalf("cap-withheld elision = %+v, want both withheld items counted", elision)
	}
	if elision.CapWithheldRecovery != appwire.ThreadElisionRecoveryRereadSettled || elision.ContinuationCursor != "" {
		t.Fatalf("recovery = %q cursor = %q, want reread-after-settle with no continuation past the running tool",
			elision.CapWithheldRecovery, elision.ContinuationCursor)
	}
}

func TestTranscriptWindowContinuationRejectsChangedBoundaryItem(t *testing.T) {
	for _, test := range []struct {
		name          string
		items         []appwire.ThreadItem
		params        appwire.ThreadWindowParams
		itemLimit     int
		boundaryIndex int
	}{
		{
			name: "cap withheld",
			items: func() []appwire.ThreadItem {
				items := make([]appwire.ThreadItem, 12)
				for index := range items {
					items[index] = appwire.ThreadItem{Type: "agentMessage", ID: fmt.Sprintf("cap-%02d", index), Text: "x", Version: 1}
				}
				return items
			}(),
			params:        appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-fence"}},
			itemLimit:     transcriptWindowDefaultItemLimit,
			boundaryIndex: transcriptWindowDefaultItemLimit,
		},
		{
			name: "beyond cursor line limit",
			items: func() []appwire.ThreadItem {
				items := make([]appwire.ThreadItem, 12)
				for index := range 11 {
					items[index] = appwire.ThreadItem{Type: "agentMessage", ID: fmt.Sprintf("message-%02d", index), Text: "truncate", Version: 1}
				}
				items[11] = appwire.ThreadItem{Type: "reasoning", ID: "elided-beyond-limit", Text: strings.Repeat("s", transcriptWindowBudgetFloorBytes*2), Version: 1}
				return items
			}(),
			params: appwire.ThreadWindowParams{
				TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-fence"}, MessageBytes: 4, WindowBudgetBytes: 1,
			},
			itemLimit:     appwire.TranscriptItemPageLimit,
			boundaryIndex: 11,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidates := testWindowTurnCandidates("turn-fence", test.items)
			result := testWindowCandidateResult(candidates)
			options := transcriptWindowOptionsFor(result, test.params, test.itemLimit, transcriptWindowAppliedByServingDaemon, appitempaging.FetchCursorOriginServingDaemon)
			packed, err := packThreadTurnsWindowItemCandidates(result, nil, options)
			if err != nil {
				t.Fatalf("pack version 1 window: %v", err)
			}
			if len(packed.Data) != 1 || packed.Data[0].Elision == nil || packed.Data[0].Elision.ContinuationCursor == "" {
				t.Fatalf("version 1 elision = %+v, want continuation", packed.Data)
			}

			changed := append([]appitempaging.TranscriptItemCandidate(nil), candidates...)
			changed[test.boundaryIndex].Item.Version = 2
			result.Candidates.Candidates = changed
			_, err = spendTranscriptWindowCursor(result, test.params, test.itemLimit, packed.Data[0].Elision.ContinuationCursor)
			wire, ok := errors.AsType[appwire.WireError](err)
			if !ok {
				t.Fatalf("changed continuation error = %T %v, want typed item-changed", err, err)
			}
			data, ok := wire.Data.(appwire.TranscriptItemChangedErrorData)
			if !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemChanged || data.NewVersion != 2 {
				t.Fatalf("changed continuation error = %+v, want item-changed version 2", wire)
			}
		})
	}
}

func TestPackTranscriptItemWindowBudgetMeasuresEncodedTurnsAndTrimsByMode(t *testing.T) {
	candidates := make([]appitempaging.TranscriptItemCandidate, 0, 3)
	for i := 1; i <= 3; i++ {
		candidates = append(candidates, testWindowTurnCandidates(fmt.Sprintf("turn-%d", i), []appwire.ThreadItem{{
			Type: "reasoning", ID: fmt.Sprintf("item-%d", i), Text: strings.Repeat(string(rune('a'+i)), 10_000), Version: uint64(i),
		}})...)
	}
	renumberCandidates(candidates, func(i int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(i)}
	})

	tests := []struct {
		name         string
		window       *appwire.ThreadTurnWindow
		wantIDs      []string
		wantTrimmed  string
		wantFirst    string
		wantLast     string
		wantServed   string
		wantDir      transcriptWindowContinuationDirection
		wantPosition appwire.ThreadItemPosition
	}{
		{name: "latest drops oldest", window: &appwire.ThreadTurnWindow{Latest: 3}, wantIDs: []string{"item-3"}, wantTrimmed: "oldest", wantFirst: "turn-1", wantLast: "turn-2", wantServed: "turn-3", wantDir: transcriptWindowContinuationBackward, wantPosition: appwire.ThreadItemPosition{Entry: 2}},
		{name: "since drops newest", window: &appwire.ThreadTurnWindow{Since: "turn-0", Limit: 3}, wantIDs: []string{"item-1"}, wantTrimmed: "newest", wantFirst: "turn-2", wantLast: "turn-3", wantServed: "turn-1", wantDir: transcriptWindowContinuationForward, wantPosition: appwire.ThreadItemPosition{Entry: 1}},
		{name: "before drops oldest", window: &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn-4", Limit: 3}}, wantIDs: []string{"item-3"}, wantTrimmed: "oldest", wantFirst: "turn-1", wantLast: "turn-2", wantServed: "turn-3", wantDir: transcriptWindowContinuationBackward, wantPosition: appwire.ThreadItemPosition{Entry: 2}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var continuation transcriptWindowContinuation
			options := testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: test.window, WindowBudgetBytes: 1})
			options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")
			got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(candidates), nil, options)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			if ids := testItemIDs(flattenTestItems(got.Data)); !reflect.DeepEqual(ids, test.wantIDs) {
				t.Fatalf("served ids = %v, want %v", ids, test.wantIDs)
			}
			if got.Window == nil {
				t.Fatal("window result is nil")
			}
			if got.Window.EffectiveBudgetBytes != transcriptWindowBudgetFloorBytes || got.Window.ServedTurns != 1 || got.Window.WithheldTurns != 2 || got.Window.FirstServedTurnID != test.wantServed || got.Window.LastServedTurnID != test.wantServed || got.Window.TrimmedEnd != test.wantTrimmed || got.Window.FirstWithheldTurnID != test.wantFirst || got.Window.LastWithheldTurnID != test.wantLast || got.Window.ContinuationCursor != "window-continuation" {
				t.Fatalf("window result = %+v", *got.Window)
			}
			if continuation.Direction != test.wantDir || continuation.TurnID != test.wantFirst || continuation.Position != test.wantPosition {
				t.Fatalf("continuation request = %+v", continuation)
			}
			encodedTurns, err := json.Marshal(got.Data)
			if err != nil {
				t.Fatal(err)
			}
			if len(encodedTurns) > got.Window.EffectiveBudgetBytes {
				t.Fatalf("encoded window content = %d bytes, effective budget = %d", len(encodedTurns), got.Window.EffectiveBudgetBytes)
			}
			encodedResponse, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if len(encodedResponse) > managerReadMaxJSONBytes {
				t.Fatalf("encoded response = %d bytes, outer cap = %d", len(encodedResponse), managerReadMaxJSONBytes)
			}
		})
	}

	defaultBudget, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(candidates[:1]), nil, testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}}))
	if err != nil {
		t.Fatalf("pack default budget: %v", err)
	}
	if defaultBudget.Window == nil || defaultBudget.Window.EffectiveBudgetBytes != transcriptWindowDefaultBudgetBytes {
		t.Fatalf("default window result = %+v", defaultBudget.Window)
	}
	maximumBudgetOptions := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 1},
		WindowBudgetBytes: managerReadMaxJSONBytes,
	})
	maximumBudget, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(candidates[:1]), nil, maximumBudgetOptions)
	if err != nil {
		t.Fatalf("pack maximum budget: %v", err)
	}
	if maximumBudget.Window == nil || maximumBudget.Window.EffectiveBudgetBytes != managerReadMaxJSONBytes-transcriptWindowMeasuredEnvelopeMarginBytes {
		t.Fatalf("maximum window result = %+v", maximumBudget.Window)
	}
}

func TestPackTranscriptItemWindowPlacesEmptyBoundaryTurn(t *testing.T) {
	tests := []struct {
		name              string
		firstTurnID       string
		firstItemID       string
		firstText         string
		secondTurnID      string
		secondItemID      string
		secondText        string
		turnIDs           []string
		window            *appwire.ThreadTurnWindow
		wantServedTurnIDs []string
		wantFirstWithheld string
		wantLastWithheld  string
		wantDirection     transcriptWindowContinuationDirection
		wantPosition      appwire.ThreadItemPosition
	}{
		{
			name:              "empty middle turn stays served with backward continuation",
			firstTurnID:       "turn-1",
			firstItemID:       "item-1",
			firstText:         "a",
			secondTurnID:      "turn-3",
			secondItemID:      "item-3",
			secondText:        "c",
			turnIDs:           []string{"turn-1", "turn-2", "turn-3"},
			window:            &appwire.ThreadTurnWindow{Latest: 3},
			wantServedTurnIDs: []string{"turn-2", "turn-3"},
			wantFirstWithheld: "turn-1",
			wantLastWithheld:  "turn-1",
			wantDirection:     transcriptWindowContinuationBackward,
			wantPosition:      appwire.ThreadItemPosition{Entry: 1},
		},
		{
			name:              "trailing empty turn withheld with forward continuation",
			firstTurnID:       "turn-1",
			firstItemID:       "item-1",
			firstText:         "a",
			secondTurnID:      "turn-2",
			secondItemID:      "item-2",
			secondText:        "b",
			turnIDs:           []string{"turn-1", "turn-2", "turn-3"},
			window:            &appwire.ThreadTurnWindow{Since: "turn-0", Limit: 3},
			wantServedTurnIDs: []string{"turn-1"},
			wantFirstWithheld: "turn-2",
			wantLastWithheld:  "turn-3",
			wantDirection:     transcriptWindowContinuationForward,
			wantPosition:      appwire.ThreadItemPosition{Entry: 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidates := append(
				testWindowTurnCandidates(test.firstTurnID, []appwire.ThreadItem{{
					Type: "reasoning", ID: test.firstItemID, Text: strings.Repeat(test.firstText, 10_000), Version: 1,
				}}),
				testWindowTurnCandidates(test.secondTurnID, []appwire.ThreadItem{{
					Type: "reasoning", ID: test.secondItemID, Text: strings.Repeat(test.secondText, 10_000), Version: 1,
				}})...,
			)
			renumberCandidates(candidates, func(index int) appwire.ThreadItemPosition {
				return appwire.ThreadItemPosition{Entry: uint64(index)}
			})
			result := testWindowCandidateResult(candidates)
			result.TurnIDs = test.turnIDs
			var continuation transcriptWindowContinuation
			options := testWindowPackOptions(appwire.ThreadWindowParams{
				TurnWindow:        test.window,
				WindowBudgetBytes: 1,
			})
			options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")

			got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			servedTurnIDs := make([]string, len(got.Data))
			for index := range got.Data {
				servedTurnIDs[index] = got.Data[index].ID
			}
			if !reflect.DeepEqual(servedTurnIDs, test.wantServedTurnIDs) {
				t.Fatalf("served turns = %v, want %v", servedTurnIDs, test.wantServedTurnIDs)
			}
			if got.Window == nil || got.Window.FirstWithheldTurnID != test.wantFirstWithheld || got.Window.LastWithheldTurnID != test.wantLastWithheld {
				t.Fatalf("window result = %+v, want withheld %q..%q", got.Window, test.wantFirstWithheld, test.wantLastWithheld)
			}
			if continuation.Direction != test.wantDirection || continuation.Position != test.wantPosition {
				t.Fatalf("continuation = %+v, want direction %q at %+v", continuation, test.wantDirection, test.wantPosition)
			}
		})
	}
}

func TestPackTranscriptItemWindowKeepsEmptyBoundaryOnServedPage(t *testing.T) {
	candidates := append(
		testWindowTurnCandidates("turn-1", []appwire.ThreadItem{{
			Type: "reasoning", ID: "item-1", Text: strings.Repeat("a", 10_000), Version: 1,
		}}),
		testWindowTurnCandidates("turn-3", []appwire.ThreadItem{{
			Type: "reasoning", ID: "item-3", Text: strings.Repeat("c", 10_000), Version: 1,
		}})...,
	)
	renumberCandidates(candidates, func(index int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(index)}
	})
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-1", "turn-2", "turn-3"}
	var continuation transcriptWindowContinuation
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 3},
		WindowBudgetBytes: 1,
	})
	options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")

	got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	servedTurnIDs := make([]string, len(got.Data))
	for index := range got.Data {
		servedTurnIDs[index] = got.Data[index].ID
	}
	if !reflect.DeepEqual(servedTurnIDs, []string{"turn-2", "turn-3"}) {
		t.Fatalf("served turns = %v, want empty turn with newest positioned turn", servedTurnIDs)
	}
	if got.Window == nil || got.Window.FirstWithheldTurnID != "turn-1" || got.Window.LastWithheldTurnID != "turn-1" {
		t.Fatalf("window result = %+v, want only oldest positioned turn withheld", got.Window)
	}
	if continuation.Direction != transcriptWindowContinuationBackward || continuation.Position != (appwire.ThreadItemPosition{Entry: 1}) {
		t.Fatalf("continuation = %+v, want boundary at first served item", continuation)
	}
}

func TestPackTranscriptItemWindowMovesTrailingEmptyTurnWithForwardContinuation(t *testing.T) {
	candidates := append(
		testWindowTurnCandidates("turn-1", []appwire.ThreadItem{{
			Type: "reasoning", ID: "item-1", Text: strings.Repeat("a", 10_000), Version: 1,
		}}),
		testWindowTurnCandidates("turn-2", []appwire.ThreadItem{{
			Type: "reasoning", ID: "item-2", Text: strings.Repeat("b", 10_000), Version: 1,
		}})...,
	)
	renumberCandidates(candidates, func(index int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(index)}
	})
	result := testWindowCandidateResult(candidates)
	result.TurnIDs = []string{"turn-1", "turn-2", "turn-3"}
	var continuation transcriptWindowContinuation
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Since: "turn-0", Limit: 3},
		WindowBudgetBytes: 1,
	})
	options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")

	got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	servedTurnIDs := make([]string, len(got.Data))
	for index := range got.Data {
		servedTurnIDs[index] = got.Data[index].ID
	}
	if !reflect.DeepEqual(servedTurnIDs, []string{"turn-1"}) {
		t.Fatalf("served turns = %v, want oldest positioned turn", servedTurnIDs)
	}
	if got.Window == nil || got.Window.FirstWithheldTurnID != "turn-2" || got.Window.LastWithheldTurnID != "turn-3" {
		t.Fatalf("window result = %+v, want trailing empty turn on withheld page", got.Window)
	}
	if continuation.Direction != transcriptWindowContinuationForward || continuation.Position != (appwire.ThreadItemPosition{Entry: 1}) {
		t.Fatalf("continuation = %+v, want boundary at first withheld item", continuation)
	}
}

func TestPackTranscriptWindowAllEmptyBudgetContinuationUsesDigest(t *testing.T) {
	const shellCount = 200
	shells := make([]appwire.Turn, shellCount)
	turnIDs := make([]string, shellCount)
	for index := range shells {
		turnID := fmt.Sprintf("turn-empty-%03d", index)
		turnIDs[index] = turnID
		shells[index] = appwire.Turn{
			ID: turnID, ItemsView: appwire.TurnItemsViewFragment,
			Status: strings.Repeat("settled-", 16), Version: uint64(index + 1),
		}
	}
	result := testWindowCandidateResult(nil)
	result.TurnIDs = turnIDs
	result.TurnShells = shells
	params := appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Since: "turn-before-empty", Limit: shellCount},
		WindowBudgetBytes: 1,
	}
	options := transcriptWindowOptionsFor(
		result, params, transcriptWindowDefaultItemLimit, transcriptWindowAppliedByServingDaemon,
		appitempaging.FetchCursorOriginServingDaemon,
	)

	got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack all-empty budget window: %v", err)
	}
	if len(got.Data) == 0 || len(got.Data) >= len(shells) {
		t.Fatalf("served empty turns = %d, want a nonempty bounded prefix of %d", len(got.Data), len(shells))
	}
	for index := range got.Data {
		if got.Data[index].ID != turnIDs[index] {
			t.Fatalf("served turn %d = %q, want ordered prefix %q", index, got.Data[index].ID, turnIDs[index])
		}
	}
	if got.Window == nil || got.Window.ContinuationCursor == "" {
		t.Fatalf("all-empty window = %+v, want continuation", got.Window)
	}
	if len(got.Window.ContinuationCursor) > 4096 {
		t.Fatalf("all-empty cursor length = %d, maximum 4096", len(got.Window.ContinuationCursor))
	}
	identity := transcriptWindowCursorIdentity(result.Identity, params, transcriptWindowDefaultItemLimit)
	cursor, err := appitempaging.DecodeWindowCursor(got.Window.ContinuationCursor, identity, appitempaging.WindowCursorDirectionForward)
	if err != nil {
		t.Fatalf("decode all-empty continuation: %v", err)
	}
	if cursor.EmptyRangeDigest == "" || cursor.AnchorTurnID != "" || cursor.Position != (appwire.ThreadItemPosition{}) || cursor.ItemVersion != 0 {
		t.Fatalf("all-empty continuation proof = %+v, want digest only", cursor)
	}

	digest, err := emptyTranscriptWindowDigest(result)
	if err != nil {
		t.Fatalf("digest all-empty result: %v", err)
	}
	changed := result
	changed.TurnShells = append([]appwire.Turn(nil), result.TurnShells...)
	changed.TurnShells[0].Status += "changed"
	changedDigest, err := emptyTranscriptWindowDigest(changed)
	if err != nil {
		t.Fatalf("digest changed all-empty result: %v", err)
	}
	if changedDigest == digest {
		t.Fatal("all-empty digest did not change with shell state")
	}
}

// testPartialTransferCandidates builds four delivered turns sized so the
// packer serves three of them under the budget floor.
func testPartialTransferCandidates() []appitempaging.TranscriptItemCandidate {
	var candidates []appitempaging.TranscriptItemCandidate
	for index := 1; index <= 4; index++ {
		turnID := fmt.Sprintf("turn-%02d", index)
		candidates = append(candidates, testWindowTurnCandidates(turnID, []appwire.ThreadItem{{
			Type: "agentMessage", ID: turnID + "-message", Text: strings.Repeat("x", 4_500), Version: 1,
		}})...)
	}
	renumberCandidates(candidates, func(index int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: uint64(index + 1)}
	})
	return candidates
}

// testPartialTransferResult is a transfer that delivered four of twelve
// selected turns: eight turns remain upstream, undelivered.
func testPartialTransferResult() transcriptItemCandidateResult {
	result := testWindowCandidateResult(testPartialTransferCandidates())
	result.Exhausted = false
	result.WithheldTurns = 8
	result.FirstWithheldTurnID = "upstream-first"
	result.LastWithheldTurnID = "upstream-last"
	return result
}

func TestPackTranscriptWindowResumesUnservedTurnsAfterPartialTransfer(t *testing.T) {
	tests := []struct {
		name              string
		window            *appwire.ThreadTurnWindow
		windowBudgetBytes int
		wantServedTurns   int
		wantWithheldTurns int
		wantFirstWithheld string
		wantLastWithheld  string
		wantDirection     transcriptWindowContinuationDirection
		wantResumeID      string
		wantResumeLimit   int
	}{
		{
			name:              "latest with one-byte budget",
			window:            &appwire.ThreadTurnWindow{Latest: 12},
			windowBudgetBytes: 1,
			wantServedTurns:   3,
			wantWithheldTurns: 9,
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "turn-01",
			wantDirection:     transcriptWindowContinuationBackward,
			wantResumeID:      "turn-02",
			wantResumeLimit:   9,
		},
		{
			name:              "since with one-byte budget",
			window:            &appwire.ThreadTurnWindow{Since: "turn-seed", Limit: 12},
			windowBudgetBytes: 1,
			wantServedTurns:   3,
			wantWithheldTurns: 9,
			wantFirstWithheld: "turn-04",
			wantLastWithheld:  "upstream-last",
			wantDirection:     transcriptWindowContinuationForward,
			wantResumeID:      "turn-03",
			wantResumeLimit:   9,
		},
		{
			name:              "before with one-byte budget",
			window:            &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn-after", Limit: 12}},
			windowBudgetBytes: 1,
			wantServedTurns:   3,
			wantWithheldTurns: 9,
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "turn-01",
			wantDirection:     transcriptWindowContinuationBackward,
			wantResumeID:      "turn-02",
			wantResumeLimit:   9,
		},
		{
			name:              "since with default budget",
			window:            &appwire.ThreadTurnWindow{Since: "turn-seed", Limit: 12},
			windowBudgetBytes: transcriptWindowDefaultBudgetBytes,
			wantServedTurns:   4,
			wantWithheldTurns: 8,
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "upstream-last",
			wantDirection:     transcriptWindowContinuationForward,
			wantResumeID:      "turn-04",
			wantResumeLimit:   8,
		},
		{
			name:              "latest with default budget",
			window:            &appwire.ThreadTurnWindow{Latest: 12},
			windowBudgetBytes: transcriptWindowDefaultBudgetBytes,
			wantServedTurns:   4,
			wantWithheldTurns: 8,
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "upstream-last",
			wantDirection:     transcriptWindowContinuationBackward,
			wantResumeID:      "turn-01",
			wantResumeLimit:   8,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var continuation transcriptWindowContinuation
			options := testWindowPackOptions(appwire.ThreadWindowParams{
				TurnWindow: test.window, WindowBudgetBytes: test.windowBudgetBytes,
			})
			options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")
			got, err := packThreadTurnsWindowItemCandidates(testPartialTransferResult(), nil, options)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			if ids := turnIDsFromTurns(got.Data); len(ids) != test.wantServedTurns {
				t.Fatalf("served turns = %v, want %d delivered turns", ids, test.wantServedTurns)
			}
			if got.Window == nil || got.Window.WithheldTurns != test.wantWithheldTurns || got.Window.ContinuationCursor == "" {
				t.Fatalf("window result = %+v, want %d withheld turns with a continuation", got.Window, test.wantWithheldTurns)
			}
			if got.Window.FirstWithheldTurnID != test.wantFirstWithheld || got.Window.LastWithheldTurnID != test.wantLastWithheld {
				t.Fatalf("reported withheld turns = %q..%q, want %q..%q",
					got.Window.FirstWithheldTurnID, got.Window.LastWithheldTurnID, test.wantFirstWithheld, test.wantLastWithheld)
			}
			if continuation.Direction != test.wantDirection {
				t.Fatalf("continuation direction = %q, want %q", continuation.Direction, test.wantDirection)
			}
			if continuation.ResumeWindow == nil {
				t.Fatal("continuation has no resume window")
			}
			if test.wantDirection == transcriptWindowContinuationForward {
				if continuation.ResumeWindow.Since != test.wantResumeID || continuation.ResumeWindow.Limit != test.wantResumeLimit {
					t.Fatalf("forward resume window = %+v, want since %q limit %d",
						continuation.ResumeWindow, test.wantResumeID, test.wantResumeLimit)
				}
			} else {
				if continuation.ResumeWindow.Before == nil ||
					continuation.ResumeWindow.Before.TurnID != test.wantResumeID ||
					continuation.ResumeWindow.Before.Limit != test.wantResumeLimit {
					t.Fatalf("backward resume window = %+v, want before %q limit %d",
						continuation.ResumeWindow, test.wantResumeID, test.wantResumeLimit)
				}
			}
		})
	}
}

func TestPackTranscriptWindowResumesEveryUnservedTurnAfterPartialTransfer(t *testing.T) {
	tests := []struct {
		name              string
		window            *appwire.ThreadTurnWindow
		wantDirection     transcriptWindowContinuationDirection
		wantResume        func(*appwire.ThreadTurnWindow) (string, int)
		wantFirstWithheld string
		wantLastWithheld  string
	}{
		{
			name:          "latest",
			window:        &appwire.ThreadTurnWindow{Latest: 12},
			wantDirection: transcriptWindowContinuationBackward,
			wantResume: func(resume *appwire.ThreadTurnWindow) (string, int) {
				return resume.Before.TurnID, resume.Before.Limit
			},
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "turn-01",
		},
		{
			name:          "since",
			window:        &appwire.ThreadTurnWindow{Since: "turn-seed", Limit: 12},
			wantDirection: transcriptWindowContinuationForward,
			wantResume: func(resume *appwire.ThreadTurnWindow) (string, int) {
				return resume.Since, resume.Limit
			},
			wantFirstWithheld: "turn-04",
			wantLastWithheld:  "upstream-last",
		},
		{
			name:          "before",
			window:        &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn-after", Limit: 12}},
			wantDirection: transcriptWindowContinuationBackward,
			wantResume: func(resume *appwire.ThreadTurnWindow) (string, int) {
				return resume.Before.TurnID, resume.Before.Limit
			},
			wantFirstWithheld: "upstream-first",
			wantLastWithheld:  "turn-01",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var continuation transcriptWindowContinuation
			options := testWindowPackOptions(appwire.ThreadWindowParams{
				TurnWindow: test.window, WindowBudgetBytes: 1,
			})
			options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")
			got, err := packThreadTurnsWindowItemCandidates(testPartialTransferResult(), nil, options)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			if ids := turnIDsFromTurns(got.Data); len(ids) != 3 {
				t.Fatalf("served turns = %v, want three of the four delivered turns", ids)
			}
			if got.Window == nil || got.Window.WithheldTurns != 9 {
				t.Fatalf("window result = %+v, want the one locally withheld turn plus eight upstream", got.Window)
			}
			if got.Window.ContinuationCursor == "" {
				t.Fatal("partial transfer minted no continuation")
			}
			if got.Window.FirstWithheldTurnID != test.wantFirstWithheld || got.Window.LastWithheldTurnID != test.wantLastWithheld {
				t.Fatalf("reported withheld turns = %q..%q, want %q..%q",
					got.Window.FirstWithheldTurnID, got.Window.LastWithheldTurnID, test.wantFirstWithheld, test.wantLastWithheld)
			}
			if continuation.Direction != test.wantDirection {
				t.Fatalf("continuation direction = %q, want %q", continuation.Direction, test.wantDirection)
			}
			if continuation.ResumeWindow == nil {
				t.Fatal("continuation has no resume window")
			}
			if test.wantDirection == transcriptWindowContinuationForward {
				if continuation.ResumeWindow.Since == "" {
					t.Fatalf("forward resume window = %+v, want a since selector", continuation.ResumeWindow)
				}
			} else if continuation.ResumeWindow.Before == nil {
				t.Fatalf("backward resume window = %+v, want a before selector", continuation.ResumeWindow)
			}
			if turnID, limit := test.wantResume(continuation.ResumeWindow); limit != 9 {
				t.Fatalf("resume window %q limit = %d, want every unserved turn (9)", turnID, limit)
			}
		})
	}
}

func TestPackTranscriptWindowResumesUpstreamTurnsWhenAllDeliveredTurnServed(t *testing.T) {
	tests := []struct {
		name          string
		window        *appwire.ThreadTurnWindow
		wantDirection transcriptWindowContinuationDirection
		wantResumeID  string
		wantLimit     int
	}{
		{
			name:          "since",
			window:        &appwire.ThreadTurnWindow{Since: "turn-seed", Limit: 12},
			wantDirection: transcriptWindowContinuationForward,
			wantResumeID:  "turn-04",
			wantLimit:     8,
		},
		{
			name:          "latest",
			window:        &appwire.ThreadTurnWindow{Latest: 12},
			wantDirection: transcriptWindowContinuationBackward,
			wantResumeID:  "turn-01",
			wantLimit:     8,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var continuation transcriptWindowContinuation
			options := testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: test.window})
			options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")
			got, err := packThreadTurnsWindowItemCandidates(testPartialTransferResult(), nil, options)
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			if ids := turnIDsFromTurns(got.Data); len(ids) != 4 {
				t.Fatalf("served turns = %v, want every delivered turn", ids)
			}
			if got.Window == nil || got.Window.WithheldTurns != 8 || got.Window.ContinuationCursor == "" {
				t.Fatalf("window result = %+v, want the eight upstream turns withheld with a continuation", got.Window)
			}
			if got.Window.FirstWithheldTurnID != "upstream-first" || got.Window.LastWithheldTurnID != "upstream-last" {
				t.Fatalf("reported withheld turns = %q..%q, want the upstream boundaries",
					got.Window.FirstWithheldTurnID, got.Window.LastWithheldTurnID)
			}
			if continuation.Direction != test.wantDirection {
				t.Fatalf("continuation direction = %q, want %q", continuation.Direction, test.wantDirection)
			}
			if continuation.ResumeWindow == nil {
				t.Fatal("continuation has no resume window")
			}
			if test.wantDirection == transcriptWindowContinuationForward {
				if continuation.ResumeWindow.Since != test.wantResumeID || continuation.ResumeWindow.Limit != test.wantLimit {
					t.Fatalf("forward resume window = %+v, want since %q limit %d",
						continuation.ResumeWindow, test.wantResumeID, test.wantLimit)
				}
			} else {
				if continuation.ResumeWindow.Before == nil ||
					continuation.ResumeWindow.Before.TurnID != test.wantResumeID ||
					continuation.ResumeWindow.Before.Limit != test.wantLimit {
					t.Fatalf("backward resume window = %+v, want before %q limit %d",
						continuation.ResumeWindow, test.wantResumeID, test.wantLimit)
				}
			}
		})
	}
}

func TestPackTranscriptItemWindowAnchorsEmptyOldestServedTurn(t *testing.T) {
	filled := testWindowTurnCandidates("turn-filled", []appwire.ThreadItem{{
		Type: "agentMessage", ID: "item-filled", Text: "visible", Version: 7,
	}})
	renumberCandidates(filled, func(int) appwire.ThreadItemPosition {
		return appwire.ThreadItemPosition{Entry: 1}
	})

	result := testWindowCandidateResult(filled)
	result.TurnIDs = []string{"turn-empty", "turn-filled"}
	result.TurnShells = []appwire.Turn{
		{ID: "turn-empty", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFragment},
		filled[0].Turn,
	}
	result.Exhausted = false
	result.WithheldTurns = 5
	result.FirstWithheldTurnID = "upstream-first"
	result.LastWithheldTurnID = "upstream-last"

	var continuation transcriptWindowContinuation
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 7},
	})
	options.MintContinuationCursor = captureContinuationCursor(t, &continuation, "window-continuation")
	got, err := packThreadTurnsWindowItemCandidates(result, nil, options)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if got.Window == nil || got.Window.WithheldTurns != 5 || got.Window.ContinuationCursor == "" {
		t.Fatalf("window result = %+v, want the five upstream turns withheld with a continuation", got.Window)
	}
	if continuation.Direction != transcriptWindowContinuationBackward {
		t.Fatalf("continuation direction = %q, want backward", continuation.Direction)
	}
	if continuation.AnchorTurnID != "turn-filled" || continuation.Position != (appwire.ThreadItemPosition{Entry: 1}) || continuation.Version != 7 {
		t.Fatalf("continuation anchor = %+v at %+v version %d, want the positioned turn after the empty shell",
			continuation.AnchorTurnID, continuation.Position, continuation.Version)
	}
	if continuation.ResumeWindow == nil || continuation.ResumeWindow.Before == nil ||
		continuation.ResumeWindow.Before.TurnID != "turn-empty" || continuation.ResumeWindow.Before.Limit != 5 {
		t.Fatalf("resume window = %+v, want before the empty oldest served turn with the five upstream turns", continuation.ResumeWindow)
	}
}

func TestPackTranscriptItemWindowBudgetsEnrichedImages(t *testing.T) {
	candidates := testWindowCandidateResult(testWindowTurnCandidates("turn-image", []appwire.ThreadItem{{
		Type: "commandExecution", ID: "item-image", Version: 1, Output: "created image",
	}}))
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: "turn-image"},
		WindowBudgetBytes: 1,
	})
	options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
		candidates[0].Item.OutputImages = []appwire.OutputImage{{URL: strings.Repeat("u", transcriptWindowBudgetFloorBytes)}}
		return candidates, nil
	}
	got, err := packThreadTurnsWindowItemCandidates(candidates, nil, options)
	if err != nil {
		t.Fatalf("pack enriched image: %v", err)
	}
	encoded, err := json.Marshal(got.Data)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > got.Window.EffectiveBudgetBytes {
		t.Fatalf("encoded enriched window content = %d bytes, effective budget = %d", len(encoded), got.Window.EffectiveBudgetBytes)
	}
}

func TestCanonicalizeTranscriptItemCandidatesOwnsNestedImageState(t *testing.T) {
	candidates := testWindowTurnCandidates("turn-image", []appwire.ThreadItem{{
		Type: "commandExecution", ID: "item-image", Version: 1,
		OutputImages: []appwire.OutputImage{{URL: "source-route"}},
	}})

	canonical, err := canonicalizeTranscriptItemCandidatesWith(appwire.Thread{}, candidates, func(thread appwire.Thread) appwire.Thread {
		thread.Turns[0].Items[0].OutputImages[0].URL = "canonical-route"
		return thread
	})
	if err != nil {
		t.Fatalf("canonicalize candidates: %v", err)
	}
	if got := canonical[0].Item.OutputImages[0].URL; got != "canonical-route" {
		t.Fatalf("canonical image route = %q", got)
	}
	if got := candidates[0].Item.OutputImages[0].URL; got != "source-route" {
		t.Fatalf("source image route was mutated to %q", got)
	}
}

func TestSpendTranscriptWindowCursorKeepsTheRequestedViewAndDirection(t *testing.T) {
	candidates := testItemCandidates(5)
	for index := range candidates {
		candidates[index].Item.Version = 1
	}
	result := testWindowCandidateResult(candidates)
	params := appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"messages"}}
	identity := result.Identity
	identity.Incarnation = params.ViewIncarnation(identity.Incarnation, transcriptWindowDefaultItemLimit)

	forward, err := appitempaging.EncodeWindowCursor(identity, appitempaging.WindowCursorDirectionForward, appitempaging.WindowCursor{
		AnchorTurnID: "turn-1", Position: candidates[2].Position, ItemVersion: candidates[2].Item.Version,
		ResumeWindow: &appwire.ThreadTurnWindow{Turn: "turn-forward"},
	})
	if err != nil {
		t.Fatal(err)
	}
	forwardPage, err := spendTranscriptWindowCursor(result, params, transcriptWindowDefaultItemLimit, forward)
	if err != nil {
		t.Fatalf("spend forward cursor: %v", err)
	}
	if got := testCandidateIDs(forwardPage.Candidates.Candidates); !reflect.DeepEqual(got, []string{"item-02", "item-03", "item-04"}) {
		t.Fatalf("forward continuation = %v, want first withheld item through newest", got)
	}

	backward, err := appitempaging.EncodeWindowCursor(identity, appitempaging.WindowCursorDirectionBackward, appitempaging.WindowCursor{
		AnchorTurnID: "turn-1", Position: candidates[3].Position, ItemVersion: candidates[3].Item.Version,
		ResumeWindow: &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn-boundary", Limit: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	backwardPage, err := spendTranscriptWindowCursor(result, params, transcriptWindowDefaultItemLimit, backward)
	if err != nil {
		t.Fatalf("spend backward cursor: %v", err)
	}
	if got := testCandidateIDs(backwardPage.Candidates.Candidates); !reflect.DeepEqual(got, []string{"item-00", "item-01", "item-02"}) {
		t.Fatalf("backward continuation = %v, want items strictly older than served boundary", got)
	}

	otherView := params
	otherView.ItemTypes = []string{"reasoning"}
	if _, err := spendTranscriptWindowCursor(result, otherView, transcriptWindowDefaultItemLimit, forward); !errors.Is(err, appwire.TranscriptItemCursorStale()) {
		t.Fatalf("cross-view cursor error = %v, want stale", err)
	}
}

func TestPackTranscriptItemWindowAlwaysServesOneBoundedFragment(t *testing.T) {
	items := []appwire.ThreadItem{
		{Type: "reasoning", ID: "settled", Text: strings.Repeat("x", transcriptWindowBudgetFloorBytes*2), Version: 1},
		{Type: "reasoning", ID: "in-flight", Text: strings.Repeat("y", transcriptWindowBudgetFloorBytes*2)},
	}
	options := testWindowPackOptions(appwire.ThreadWindowParams{
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: "turn-large"},
		WindowBudgetBytes: 1,
	})
	got, err := packThreadTurnsWindowItemCandidates(testWindowCandidateResult(testWindowTurnCandidates("turn-large", items)), nil, options)
	if err != nil {
		t.Fatalf("pack oversized turn: %v", err)
	}
	if len(got.Data) != 1 {
		t.Fatalf("served turn fragments = %d, want 1", len(got.Data))
	}
	served := flattenTestItems(got.Data)
	if len(served) != 2 {
		t.Fatalf("served item lines = %d, want 2", len(served))
	}
	if settled := served[0]; settled.Text != "" || !settled.Truncated || settled.TruncatedBytes != transcriptWindowBudgetFloorBytes*2 || settled.FetchCursor != "fetch-settled" || settled.InFlight {
		t.Fatalf("settled bodyless line = %+v", settled)
	}
	if inFlight := served[1]; inFlight.Text != "" || !inFlight.Truncated || inFlight.TruncatedBytes != transcriptWindowBudgetFloorBytes*2 || inFlight.FetchCursor != "" || !inFlight.InFlight {
		t.Fatalf("in-flight bodyless line = %+v", inFlight)
	}
	encoded, err := json.Marshal(got.Data)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > got.Window.EffectiveBudgetBytes {
		t.Fatalf("bodyless fragment = %d bytes, effective budget = %d", len(encoded), got.Window.EffectiveBudgetBytes)
	}
}

func TestPackTranscriptItemLegacyWrappersKeepExactBytes(t *testing.T) {
	candidates := testItemCandidates(45)
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "legacy-parity", ProjectionVersion: 1}
	result := testWindowCandidateResult(candidates)
	result.Identity = identity
	selected := append([]appitempaging.TranscriptItemCandidate(nil), candidates[5:]...)
	selected = appitempaging.NormalizeProjectedItemCompleteness(selected)
	wantTurns, err := appitempaging.RegroupTurnFragments(selected)
	if err != nil {
		t.Fatal(err)
	}
	wantCursor, err := appitempaging.EncodeCursor(identity, candidates[5].Position)
	if err != nil {
		t.Fatal(err)
	}
	wantRead, err := json.Marshal(appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: wantTurns}, OlderCursor: wantCursor})
	if err != nil {
		t.Fatal(err)
	}
	wantList, err := json.Marshal(appwire.ThreadTurnsListResponse{Data: wantTurns, NextCursor: wantCursor})
	if err != nil {
		t.Fatal(err)
	}
	read, err := packThreadReadItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("pack legacy read: %v", err)
	}
	list, err := packThreadTurnsItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("pack legacy list: %v", err)
	}
	gotRead, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	gotList, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotRead, wantRead) {
		t.Fatalf("legacy read bytes changed:\n got %s\nwant %s", gotRead, wantRead)
	}
	if !bytes.Equal(gotList, wantList) {
		t.Fatalf("legacy list bytes changed:\n got %s\nwant %s", gotList, wantList)
	}
}

func testWindowCandidateResult(candidates []appitempaging.TranscriptItemCandidate) transcriptItemCandidateResult {
	return transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity:   appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "window", ProjectionVersion: 1},
		Exhausted:  true,
	}
}

func testWindowTurnCandidates(turnID string, items []appwire.ThreadItem) []appitempaging.TranscriptItemCandidate {
	turn := appwire.Turn{ID: turnID, Status: appwire.TurnStatusCompleted}
	candidates := make([]appitempaging.TranscriptItemCandidate, len(items))
	for i := range items {
		position := appwire.ThreadItemPosition{Entry: uint64(i), Item: 0}
		if len(items[i].TranscriptKey) == 0 {
			items[i].TranscriptKey = "key-" + items[i].ID
		}
		items[i].Position = &position
		items[i].Status = appwire.TurnStatusCompleted
		candidates[i] = appitempaging.TranscriptItemCandidate{TurnID: turnID, Turn: turn, Item: items[i], Position: position}
	}
	return candidates
}

func testWindowPackOptions(params appwire.ThreadWindowParams) transcriptWindowPackOptions {
	return transcriptWindowPackOptions{
		Params:               params,
		AppliedBy:            "saved-index",
		turnSizes:            &transcriptWindowTurnSizeCache{},
		contentSizes:         &transcriptWindowTurnSizeCache{},
		strippedContentSizes: &transcriptWindowTurnSizeCache{},
		MintFetchCursor: func(candidate appitempaging.TranscriptItemCandidate, _ string) (string, error) {
			return "fetch-" + candidate.Item.ID, nil
		},
		MintContinuationCursor: func(request transcriptWindowContinuation) (string, error) {
			return "continue-" + request.TurnID, nil
		},
	}
}

func testItemIDs(items []appwire.ThreadItem) []string {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	return ids
}

func testCandidateIDs(candidates []appitempaging.TranscriptItemCandidate) []string {
	ids := make([]string, len(candidates))
	for i := range candidates {
		ids[i] = candidates[i].Item.ID
	}
	return ids
}

func testItemCandidates(count int) []appitempaging.TranscriptItemCandidate {
	turn := appwire.Turn{ID: "turn-1", Status: appwire.TurnStatusCompleted}
	candidates := make([]appitempaging.TranscriptItemCandidate, count)
	for i := range candidates {
		position := appwire.ThreadItemPosition{Entry: uint64(i), Item: 0}
		item := appwire.ThreadItem{
			Type:          "agentMessage",
			ID:            fmt.Sprintf("item-%02d", i),
			TranscriptKey: fmt.Sprintf("key-%02d", i),
			Position:      &position,
			Text:          fmt.Sprintf("text-%02d", i),
			Status:        appwire.TurnStatusCompleted,
		}
		candidates[i] = appitempaging.TranscriptItemCandidate{
			TurnID:   turn.ID,
			Turn:     turn,
			Item:     item,
			Position: position,
		}
	}
	return candidates
}

func flattenTestItems(turns []appwire.Turn) []appwire.ThreadItem {
	var items []appwire.ThreadItem
	for _, turn := range turns {
		items = append(items, turn.Items...)
	}
	return items
}

func findTextLengthForResultSize(t *testing.T, candidate appitempaging.TranscriptItemCandidate, want int) int {
	t.Helper()
	low, high := 0, want
	for low <= high {
		middle := low + (high-low)/2
		candidate.Item.Text = strings.Repeat("x", middle)
		result := testWindowCandidateResult([]appitempaging.TranscriptItemCandidate{candidate})
		result.Identity = appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "size-search", ProjectionVersion: 1}
		response, err := packThreadReadItemCandidates(result, nil)
		if err != nil {
			t.Fatalf("size search pack: %v", err)
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) < want {
			low = middle + 1
			continue
		}
		if len(encoded) > want {
			high = middle - 1
			continue
		}
		return middle
	}
	t.Fatalf("could not construct a result of exactly %d bytes", want)
	return 0
}

func TestReadOverlayMergesRunningToolIntoItsRecordedItem(t *testing.T) {
	position := appwire.ThreadItemPosition{Entry: 7, Item: 1}
	recorded := appwire.ThreadItem{
		ID: "tool-call", Type: "commandExecution", TurnID: "turn_1", TranscriptKey: "call-1",
		ToolName: "shell", Status: appwire.TurnStatusCompleted, Output: "settled output",
		Position: &position, Version: 4,
	}
	turn := appwire.Turn{ID: "turn_1", Status: appwire.TurnStatusInProgress, ItemsView: appwire.TurnItemsViewFull}
	result := transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: []appitempaging.TranscriptItemCandidate{{
			TurnID: "turn_1", Turn: turn, Item: recorded, Position: position,
		}}},
	}
	live := appwire.ThreadItem{
		ID: "tool-call", Type: "commandExecution", TurnID: "turn_1", ToolName: "shell", Output: "live output",
	}
	response := appwire.ThreadReadResponse{
		Thread: appwire.Thread{ID: "thread", Turns: []appwire.Turn{turn}},
		Overlay: []appwire.OverlayItem{{
			Key: "tool:call-1", Kind: appwire.OverlayTool, TurnID: "turn_1", HistoryKey: "call-1", Item: live,
		}},
	}

	merged, err := appendReadOverlayCandidates(result, response)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Candidates.Candidates) != 1 {
		t.Fatalf("candidates = %d, want the running tool merged into its recorded item", len(merged.Candidates.Candidates))
	}
	item := merged.Candidates.Candidates[0].Item
	if item.Output != "live output" {
		t.Fatalf("merged item output = %q, want the live output", item.Output)
	}
	if item.Version != 0 || item.FetchCursor != "" {
		t.Fatalf("merged item version = %d, cursor = %q, want a non-fetchable live item", item.Version, item.FetchCursor)
	}
	if item.Position == nil || *item.Position != position {
		t.Fatalf("merged item position = %+v, want the recorded position %+v", item.Position, position)
	}
}

// TestPackTranscriptItemPageServesStrippedCopyForTheNearestItem pins the last
// branch of the item-page fit: one item alone over the soft target is always
// served, and when a stripped copy of it has already been built the serve must
// use that copy rather than the larger stamped one. Returning the stamped
// response discarded a build that had been paid for and shipped optional
// metadata on a page that was over budget anyway (#6323).
func TestPackTranscriptItemPageServesStrippedCopyForTheNearestItem(t *testing.T) {
	identity := appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "nearest-stripped", ProjectionVersion: 1}
	const questionTurn = "1a2b3c4d-5e6f-4071-92a3-b4c5d6e7f809"
	calls := pendingAskCalls(80, questionTurn)
	// One item whose body alone exceeds the soft target, so stripping the call
	// list cannot make the page fit. That is the branch that serves the nearest
	// item even over budget.
	candidates := testItemCandidates(1)
	candidates[0].Item.Text = strings.Repeat("pasted ", transcriptRPCResultSoftLimit/7+1)[:transcriptRPCResultSoftLimit]
	candidates[0].Item.Observation = &appwire.SessionObservationMetadata{
		Ref:                    "local:thread",
		TurnID:                 candidates[0].TurnID,
		AnswerToTurnIDs:        []string{questionTurn},
		ResolvedAskCalls:       calls,
		ResolvedAskLegacyCount: 2,
	}
	result := testWindowCandidateResult(candidates)
	result.Identity = identity
	got, err := packThreadReadItemCandidates(result, nil)
	if err != nil {
		t.Fatalf("pack single-item page: %v", err)
	}
	items := flattenTestItems(got.Thread.Turns)
	if len(items) != 1 {
		t.Fatalf("served item count = %d, want the nearest item retained", len(items))
	}
	if items[0].Observation == nil {
		t.Fatal("served item lost its observation")
	}
	// The body is kept on both branches, so the call list is what distinguishes
	// them: only the stripped copy has dropped it.
	if gotCalls := len(items[0].Observation.ResolvedAskCalls); gotCalls != 0 {
		t.Fatalf("served nearest item kept %d call-list entries: the stripped copy was built and then discarded", gotCalls)
	}
	if gotLinks, want := items[0].Observation.AnswerToTurnIDs, []string{questionTurn}; !reflect.DeepEqual(gotLinks, want) {
		t.Fatalf("served turn links = %v, want %v", gotLinks, want)
	}
	if gotCount := items[0].Observation.ResolvedAskLegacyCount; gotCount != 2 {
		t.Fatalf("served legacy count = %d, want 2", gotCount)
	}
	if items[0].Text == "" {
		t.Fatal("served nearest item lost its body")
	}
}

func TestMessagesWindowExcludesDisplayOnlyTurnItems(t *testing.T) {
	raw := json.RawMessage(`{"version":1,"display_id":"id"}`)
	candidates := testWindowTurnCandidates("turn", []appwire.ThreadItem{{ID: "d", Type: "commandExecution", Version: 1, ToolName: "display_html", Status: appwire.TurnStatusCompleted, Raw: raw, ArgumentsJSON: `{"path":"a.html"}`}})
	options := testWindowPackOptions(appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"messages"}})
	read, err := packThreadReadWindowItemCandidates(testWindowCandidateResult(candidates), nil, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Thread.Turns) != 1 || len(read.Thread.Turns[0].Items) != 0 {
		t.Fatalf("turns = %+v", read.Thread.Turns)
	}
	if e := read.Thread.Turns[0].Elision; e == nil || e.ExcludedByType["commandExecution"] != 1 {
		t.Fatalf("elision = %+v", e)
	}
}

func TestPackTranscriptItemWindowDisplaySelection(t *testing.T) {
	raw := json.RawMessage(`{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html"}`)
	items := []appwire.ThreadItem{
		{Type: "userMessage", ID: "user", Text: "u1", Version: 1},
		{Type: "commandExecution", ID: "preview", ToolName: "display_html", CallID: "call", Status: appwire.TurnStatusCompleted, Raw: raw, ArgumentsJSON: `{"path":"a.html"}`, Output: "result", Version: 2},
		{Type: "agentMessage", ID: "assistant", Text: "a1", Version: 3},
	}
	result := testWindowCandidateResult(testWindowTurnCandidates("turn", items))
	t.Run("chat", func(t *testing.T) {
		no := false
		chat := appwire.ThreadContentParams{IncludeToolCalls: &no, IncludeToolCallIntents: &no, IncludeThinking: &no, IncludeSystemMessages: &no}
		got := chat.Selection().Items(items)
		if !reflect.DeepEqual(testItemIDs(got), []string{"user", "preview", "assistant"}) || !bytes.Equal(got[1].Raw, raw) || got[1].ArgumentsJSON != "" || got[1].Output != "" {
			t.Fatalf("chat items = %+v", got)
		}
	})
	for _, tc := range []struct {
		selector string
		wantIDs  []string
	}{
		{"messages", []string{"user", "assistant"}},
		{"commandExecution", []string{"preview"}},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			params := appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{tc.selector}}
			options := transcriptWindowOptionsFor(result, params, 2, transcriptWindowAppliedBySavedIndex, appitempaging.FetchCursorOriginSavedIndex)
			read, err := packThreadReadWindowItemCandidates(result, nil, options)
			if err != nil {
				t.Fatal(err)
			}
			if len(read.Thread.Turns) != 1 {
				t.Fatalf("turns = %d, want 1", len(read.Thread.Turns))
			}
			turn := read.Thread.Turns[0]
			if got := testItemIDs(turn.Items); !reflect.DeepEqual(got, tc.wantIDs) {
				t.Errorf("item IDs = %v, want %v", got, tc.wantIDs)
			} else if tc.selector == "messages" && (turn.Items[0].Text != items[0].Text || turn.Items[1].Text != items[2].Text) {
				t.Errorf("message bodies = %+v", turn.Items)
			} else if tc.selector == "commandExecution" {
				if got := turn.Items[0]; !bytes.Equal(got.Raw, raw) || got.ArgumentsJSON != items[1].ArgumentsJSON || got.Output != items[1].Output {
					t.Errorf("command = %+v", got)
				}
			}
			page := appwire.ThreadTurnsListResponse{Data: read.Thread.Turns, Window: read.Window, NextCursor: read.OlderCursor}
			followUps := transcriptReadFollowUps(appwire.ThreadTurnsListParams{ThreadWindowParams: params, ItemLimit: 2, Ref: result.Identity.ThreadRef}, page)
			if e := turn.Elision; e == nil {
				t.Error("missing type exclusions")
			} else if e.CapWithheld != 0 || e.ContinuationCursor != "" || len(followUps) != 0 {
				t.Errorf("capWithheld=%d continuation=%t followUps=%d, want none", e.CapWithheld, e.ContinuationCursor != "", len(followUps))
			}
		})
	}
}
